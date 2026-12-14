// Package ebay is the app's one door to eBay: an application token from the
// OAuth client-credentials grant, the Browse API's item_summary/search, and
// its getItem for one item's description and details.
// See docs/design.md, "eBay integration".
//
// Endpoints never import the HTTP client directly. They take a Searcher, as
// they take a narrow Store, so tests hand them the fake in package ebaytest.
package ebay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Hosts. Sandbox listings are test data, useful only to prove credentials.
const (
	ProductionBase = "https://api.ebay.com"
	SandboxBase    = "https://api.sandbox.ebay.com"
)

// Scope is the one OAuth scope the Browse API's search needs.
const Scope = "https://api.ebay.com/oauth/api_scope"

// Limits.
const (
	// PageSize is the most items one search request returns.
	PageSize = 200
	// DefaultMaxItems is how many items a Search fetches when the query does
	// not say: one full page.
	DefaultMaxItems = 200
	// MaxItems caps a single Search, to keep one run from eating the day's
	// call quota.
	MaxItems = 1000
)

var (
	// ErrNotConfigured is returned by FromEnv, and by a nil-config client,
	// when it has no way to get a token. The app still runs without one.
	ErrNotConfigured = errors.New("eBay is not configured: set EBAY_TOKEN_URL to its Sprites connector (or, off a sprite, EBAY_CLIENT_ID and EBAY_CLIENT_SECRET)")
	// ErrRateLimited is eBay refusing for quota (HTTP 429).
	ErrRateLimited = errors.New("eBay rate limit reached; try again later")
	// ErrNoItem is eBay answering 404 for an item: it does not exist, or
	// it has ended or been removed.
	ErrNoItem = errors.New("eBay has no such item; it may have ended or been removed")
	// ErrBadItemID is an item id that is neither eBay's v1|…|… form, a bare
	// legacy number, nor a listing URL.
	ErrBadItemID = errors.New("not an eBay item id: give v1|<number>|<number>, the bare item number, or the listing's ebay.com/itm/ URL")
)

// Searcher is what an endpoint needs from eBay.
type Searcher interface {
	Search(ctx context.Context, q Query) (Result, error)
}

// KeyFetcher fetches the public key eBay signs its notifications with, by
// the key id a notification names.
type KeyFetcher interface {
	PublicKey(ctx context.Context, kid string) (string, error)
}

// ItemGetter fetches one item in full: its description and item details,
// which search results do not carry.
type ItemGetter interface {
	Item(ctx context.Context, ref ItemRef, marketplace string) (ItemDetail, error)
}

// API is everything the app asks of eBay. *Client implements it; each
// endpoint narrows it to the part it calls.
type API interface {
	Searcher
	KeyFetcher
	ItemGetter
}

// Query is one search, in the app's terms. Prices are cents of Currency,
// and 0 means no limit; an empty set means any.
type Query struct {
	Keywords      string
	CategoryIDs   []string
	Conditions    []string // NEW, USED, UNSPECIFIED
	BuyingOptions []string // FIXED_PRICE, AUCTION, BEST_OFFER
	MinPriceCents int64
	MaxPriceCents int64
	Currency      string // default USD
	Marketplace   string // default EBAY_US
	// MaxItems bounds how many items to fetch across pages: 0 is
	// DefaultMaxItems, and anything above MaxItems is MaxItems.
	MaxItems int
}

// Item is one listing as the app stores it.
type Item struct {
	ItemID            string
	Title             string
	URL               string
	ImageURL          string
	Seller            string
	SellerFeedbackPct *float64
	Condition         string
	BuyingOptions     []string
	// PriceCents is the Buy It Now price, or the current bid for an auction
	// with no Buy It Now.
	PriceCents int64
	// ShippingCents is the first shipping option's cost; nil when eBay did
	// not give one (calculated shipping, say).
	ShippingCents *int64
	Currency      string
	EndsAt        *time.Time
	// Marketplace is the one it was found on, from the query.
	Marketplace string
	// Raw is the item summary exactly as eBay sent it.
	Raw json.RawMessage
}

// TotalCents is price plus shipping, counting unknown shipping as 0.
func (it Item) TotalCents() int64 {
	if it.ShippingCents == nil {
		return it.PriceCents
	}
	return it.PriceCents + *it.ShippingCents
}

// Result is a search's items, de-duplicated, in eBay's order, and how many
// eBay said matched in all (summed across categories).
type Result struct {
	Items []Item
	Total int
}

// APIError is an error response from eBay.
type APIError struct {
	Status   int
	Messages []string
}

func (e *APIError) Error() string {
	msg := strings.Join(e.Messages, "; ")
	if msg == "" {
		msg = http.StatusText(e.Status)
	}
	return fmt.Sprintf("eBay returned %d: %s", e.Status, msg)
}

// -----------------------------------------------------------------------------
// Client
// -----------------------------------------------------------------------------

// Config is what a Client needs: BaseURL, and a way to get an application
// token. On a sprite that is TokenURL alone, a Sprites connector that adds
// the keyset as HTTP Basic on its way to eBay's token endpoint, so the
// secret never reaches the app (docs/configuration.md). Off a sprite, where
// there is no gateway, it is ClientID and ClientSecret.
type Config struct {
	ClientID     string
	ClientSecret string
	// BaseURL is ProductionBase, SandboxBase, or a fake's URL in tests.
	BaseURL string
	// TokenURL defaults to BaseURL's token endpoint.
	TokenURL string
	// HTTP defaults to a client with a 30 second timeout.
	HTTP *http.Client
}

// Client is the HTTP Searcher. It is safe for concurrent use.
type Client struct {
	cfg Config
	now func() time.Time

	mu      sync.Mutex
	token   string
	expires time.Time

	keysMu sync.Mutex
	keys   map[string]cachedKey
}

type cachedKey struct {
	pem     string
	expires time.Time
}

// keyTTL is how long a notification key is cached. eBay's guidance is to
// cache them rather than fetch one per notification, and it sends many.
const keyTTL = time.Hour

// New builds a Client on cfg.
func New(cfg Config) *Client {
	if cfg.BaseURL == "" {
		cfg.BaseURL = ProductionBase
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	if cfg.TokenURL == "" && cfg.ClientSecret != "" {
		cfg.TokenURL = cfg.BaseURL + "/identity/v1/oauth2/token"
	}
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{Timeout: 30 * time.Second}
	}
	return &Client{cfg: cfg, now: time.Now}
}

// FromEnv builds a Client from EBAY_TOKEN_URL (a Sprites connector), or
// EBAY_CLIENT_ID and EBAY_CLIENT_SECRET off a sprite, and EBAY_ENV
// ("sandbox" for the sandbox; anything else is production), or
// EBAY_API_BASE to point it somewhere else entirely. It returns
// ErrNotConfigured when it has no way to get a token.
func FromEnv() (*Client, error) {
	id, secret, tokenURL := os.Getenv("EBAY_CLIENT_ID"), os.Getenv("EBAY_CLIENT_SECRET"), os.Getenv("EBAY_TOKEN_URL")
	if tokenURL == "" && (id == "" || secret == "") {
		return nil, ErrNotConfigured
	}
	base := ProductionBase
	if os.Getenv("EBAY_ENV") == "sandbox" {
		base = SandboxBase
	}
	if b := os.Getenv("EBAY_API_BASE"); b != "" {
		base = b
	}
	return New(Config{ClientID: id, ClientSecret: secret, BaseURL: base, TokenURL: tokenURL}), nil
}

// Search runs q, paging until it has q.MaxItems or eBay runs out. eBay
// takes one category per request, so a query with several runs once per
// category and merges the results, keeping the first sighting of an item.
func (c *Client) Search(ctx context.Context, q Query) (Result, error) {
	if !c.configured() {
		return Result{}, ErrNotConfigured
	}
	q = normalize(q)
	cats := q.CategoryIDs
	if len(cats) == 0 {
		cats = []string{""}
	}
	var res Result
	seen := map[string]bool{}
	for _, cat := range cats {
		items, total, err := c.searchCategory(ctx, q, cat, q.MaxItems-len(res.Items))
		if err != nil {
			return Result{}, err
		}
		res.Total += total
		for _, it := range items {
			if !seen[it.ItemID] {
				seen[it.ItemID] = true
				res.Items = append(res.Items, it)
			}
		}
		if len(res.Items) >= q.MaxItems {
			break
		}
	}
	if res.Items == nil {
		res.Items = []Item{}
	}
	return res, nil
}

func (c *Client) searchCategory(ctx context.Context, q Query, category string, want int) ([]Item, int, error) {
	var out []Item
	total := 0
	for offset := 0; len(out) < want; {
		limit := min(PageSize, want-len(out))
		page, err := c.page(ctx, q, category, offset, limit)
		if err != nil {
			return nil, 0, err
		}
		total = page.Total
		for _, raw := range page.ItemSummaries {
			it, err := toItem(raw)
			if err != nil {
				return nil, 0, err
			}
			it.Marketplace = q.Marketplace
			out = append(out, it)
		}
		offset += len(page.ItemSummaries)
		if len(page.ItemSummaries) == 0 || page.Next == "" || offset >= total {
			break
		}
	}
	return out, total, nil
}

// searchPage is the part of eBay's search response the client reads.
type searchPage struct {
	Total         int               `json:"total"`
	Next          string            `json:"next"`
	ItemSummaries []json.RawMessage `json:"itemSummaries"`
}

// page fetches one page. A 401 means the cached token went stale early, so
// it drops the token and tries once more.
func (c *Client) page(ctx context.Context, q Query, category string, offset, limit int) (searchPage, error) {
	v := url.Values{}
	v.Set("q", q.Keywords)
	if category != "" {
		v.Set("category_ids", category)
	}
	v.Set("filter", Filter(q))
	v.Set("limit", strconv.Itoa(limit))
	v.Set("offset", strconv.Itoa(offset))
	endpoint := c.cfg.BaseURL + "/buy/browse/v1/item_summary/search?" + v.Encode()

	for attempt := 0; ; attempt++ {
		token, err := c.accessToken(ctx)
		if err != nil {
			return searchPage{}, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return searchPage{}, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-EBAY-C-MARKETPLACE-ID", q.Marketplace)
		req.Header.Set("Accept", "application/json")
		resp, err := c.cfg.HTTP.Do(req)
		if err != nil {
			return searchPage{}, fmt.Errorf("eBay search: %w", err)
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			resp.Body.Close()
			c.dropToken(token)
			continue
		}
		var p searchPage
		err = decode(resp, &p)
		return p, err
	}
}

// configured reports whether c can get a token: from a connector, or with
// a keyset it holds.
func (c *Client) configured() bool {
	return c != nil && c.cfg.TokenURL != "" && (c.cfg.ClientSecret == "" || c.cfg.ClientID != "")
}

// accessToken returns a cached application token, minting a new one when
// there is none or it is within a few minutes of expiring.
func (c *Client) accessToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && c.now().Before(c.expires) {
		return c.token, nil
	}
	form := url.Values{"grant_type": {"client_credentials"}, "scope": {Scope}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	// With no secret here, TokenURL is a connector that adds it.
	if c.cfg.ClientSecret != "" {
		req.SetBasicAuth(c.cfg.ClientID, c.cfg.ClientSecret)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.cfg.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("eBay token: %w", err)
	}
	var tok struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := decode(resp, &tok); err != nil {
		return "", fmt.Errorf("eBay token: %w", err)
	}
	if tok.AccessToken == "" {
		return "", errors.New("eBay token: response had no access_token")
	}
	// Refresh five minutes early, so a token never expires mid-run.
	life := time.Duration(tok.ExpiresIn)*time.Second - 5*time.Minute
	c.token, c.expires = tok.AccessToken, c.now().Add(max(life, 0))
	return c.token, nil
}

// PublicKey returns the PEM public key eBay's Notification API serves for
// kid, from a cache of an hour. eBay may send it as one line, without the
// line breaks PEM usually has.
func (c *Client) PublicKey(ctx context.Context, kid string) (string, error) {
	if !c.configured() {
		return "", ErrNotConfigured
	}
	if kid == "" || strings.ContainsAny(kid, "/?#") {
		return "", fmt.Errorf("eBay public key: bad key id %q", kid)
	}
	c.keysMu.Lock()
	k, ok := c.keys[kid]
	c.keysMu.Unlock()
	if ok && c.now().Before(k.expires) {
		return k.pem, nil
	}
	endpoint := c.cfg.BaseURL + "/commerce/notification/v1/public_key/" + url.PathEscape(kid)
	for attempt := 0; ; attempt++ {
		token, err := c.accessToken(ctx)
		if err != nil {
			return "", err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/json")
		resp, err := c.cfg.HTTP.Do(req)
		if err != nil {
			return "", fmt.Errorf("eBay public key: %w", err)
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			resp.Body.Close()
			c.dropToken(token)
			continue
		}
		var body struct {
			Key string `json:"key"`
		}
		if err := decode(resp, &body); err != nil {
			return "", err
		}
		if body.Key == "" {
			return "", errors.New("eBay public key: response had no key")
		}
		c.keysMu.Lock()
		if c.keys == nil {
			c.keys = map[string]cachedKey{}
		}
		c.keys[kid] = cachedKey{pem: body.Key, expires: c.now().Add(keyTTL)}
		c.keysMu.Unlock()
		return body.Key, nil
	}
}

// dropToken forgets token, unless another request already replaced it.
func (c *Client) dropToken(token string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token == token {
		c.token = ""
	}
}

// decode reads a JSON response into out, or turns an error response into
// ErrRateLimited or an *APIError carrying eBay's messages.
func decode(resp *http.Response, out any) error {
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		return ErrRateLimited
	}
	if resp.StatusCode/100 != 2 {
		var body struct {
			Errors []struct {
				Message     string `json:"message"`
				LongMessage string `json:"longMessage"`
			} `json:"errors"`
			// The token endpoint answers in OAuth's shape instead.
			Error            string `json:"error"`
			ErrorDescription string `json:"error_description"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&body)
		e := &APIError{Status: resp.StatusCode}
		for _, m := range body.Errors {
			msg := m.LongMessage
			if msg == "" {
				msg = m.Message
			}
			e.Messages = append(e.Messages, msg)
		}
		if body.Error != "" {
			e.Messages = append(e.Messages, strings.TrimSpace(body.Error+" "+body.ErrorDescription))
		}
		return e
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("eBay response: %w", err)
	}
	return nil
}

// -----------------------------------------------------------------------------
// One item
// -----------------------------------------------------------------------------

// ItemRef names one item, in one of the two ways the Browse API takes:
// RESTID is the v1|…|… id search results carry, and LegacyID the bare item
// number in a listing's URL. Exactly one is set.
type ItemRef struct {
	RESTID   string
	LegacyID string
}

func (r ItemRef) String() string {
	if r.RESTID != "" {
		return r.RESTID
	}
	return r.LegacyID
}

// ParseItemID reads an item id as search results give it (v1|257880716780|0),
// as a bare item number (257880716780), or as a listing URL
// (https://www.ebay.com/itm/257880716780?…, with or without a title slug
// before the number). Anything else is ErrBadItemID.
func ParseItemID(s string) (ItemRef, error) {
	s = strings.TrimSpace(s)
	if parts := strings.Split(s, "|"); len(parts) == 3 && parts[0] == "v1" && digits(parts[1]) && digits(parts[2]) {
		return ItemRef{RESTID: s}, nil
	}
	if digits(s) {
		return ItemRef{LegacyID: s}, nil
	}
	if u, err := url.Parse(s); err == nil && strings.Contains(u.Host, "ebay.") {
		segs := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(segs) >= 2 && segs[0] == "itm" && digits(segs[len(segs)-1]) {
			return ItemRef{LegacyID: segs[len(segs)-1]}, nil
		}
	}
	return ItemRef{}, ErrBadItemID
}

func digits(s string) bool {
	return s != "" && len(s) <= 20 && strings.Trim(s, "0123456789") == ""
}

// Aspect is one of eBay's item details ("item specifics"), such as
// Length: Long (More Than 60").
type Aspect struct {
	Name  string
	Value string
}

// ItemDetail is one item from getItem: the summary fields search returns,
// plus what only the item itself carries.
type ItemDetail struct {
	Item
	LegacyItemID string
	// Description is the seller's description, HTML as eBay sent it.
	Description          string
	ShortDescription     string
	ConditionDescription string
	Aspects              []Aspect
	// Availability is the first estimatedAvailabilityStatus (IN_STOCK,
	// LIMITED_STOCK or OUT_OF_STOCK), empty when eBay gave none.
	Availability string
	// BidCount is set for an auction.
	BidCount *int
}

// detail is the part of getItem's response that search's summary lacks.
type detail struct {
	LegacyItemID         string `json:"legacyItemId"`
	Description          string `json:"description"`
	ShortDescription     string `json:"shortDescription"`
	ConditionDescription string `json:"conditionDescription"`
	LocalizedAspects     []struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	} `json:"localizedAspects"`
	EstimatedAvailabilities []struct {
		Status string `json:"estimatedAvailabilityStatus"`
	} `json:"estimatedAvailabilities"`
	BidCount *int `json:"bidCount"`
}

// Item fetches one item with getItem (a v1 id) or getItemByLegacyId (a bare
// number). eBay's 404 is ErrNoItem.
func (c *Client) Item(ctx context.Context, ref ItemRef, marketplace string) (ItemDetail, error) {
	if !c.configured() {
		return ItemDetail{}, ErrNotConfigured
	}
	if marketplace == "" {
		marketplace = "EBAY_US"
	}
	var endpoint string
	switch {
	case ref.RESTID != "":
		endpoint = c.cfg.BaseURL + "/buy/browse/v1/item/" + url.PathEscape(ref.RESTID)
	case ref.LegacyID != "":
		endpoint = c.cfg.BaseURL + "/buy/browse/v1/item/get_item_by_legacy_id?" + url.Values{"legacy_item_id": {ref.LegacyID}}.Encode()
	default:
		return ItemDetail{}, ErrBadItemID
	}
	for attempt := 0; ; attempt++ {
		token, err := c.accessToken(ctx)
		if err != nil {
			return ItemDetail{}, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return ItemDetail{}, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-EBAY-C-MARKETPLACE-ID", marketplace)
		req.Header.Set("Accept", "application/json")
		resp, err := c.cfg.HTTP.Do(req)
		if err != nil {
			return ItemDetail{}, fmt.Errorf("eBay item: %w", err)
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			resp.Body.Close()
			c.dropToken(token)
			continue
		}
		var raw json.RawMessage
		if err := decode(resp, &raw); err != nil {
			var apiErr *APIError
			if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
				return ItemDetail{}, fmt.Errorf("%w (%s): %w", ErrNoItem, ref, err)
			}
			return ItemDetail{}, err
		}
		d, err := toDetail(raw)
		if err != nil {
			return ItemDetail{}, err
		}
		d.Marketplace = marketplace
		return d, nil
	}
}

func toDetail(raw json.RawMessage) (ItemDetail, error) {
	// An item that has sold out or ended may come back with no price, so
	// a missing price is not an error here, as it is in search results.
	it, err := mapItem(raw, false)
	if err != nil {
		return ItemDetail{}, err
	}
	var d detail
	if err := json.Unmarshal(raw, &d); err != nil {
		return ItemDetail{}, fmt.Errorf("eBay item: %w", err)
	}
	out := ItemDetail{
		Item: it, LegacyItemID: d.LegacyItemID, Description: d.Description, ShortDescription: d.ShortDescription,
		ConditionDescription: d.ConditionDescription, BidCount: d.BidCount, Aspects: []Aspect{},
	}
	for _, a := range d.LocalizedAspects {
		out.Aspects = append(out.Aspects, Aspect{Name: a.Name, Value: a.Value})
	}
	if len(d.EstimatedAvailabilities) > 0 {
		out.Availability = d.EstimatedAvailabilities[0].Status
	}
	return out, nil
}

// -----------------------------------------------------------------------------
// Query to filter
// -----------------------------------------------------------------------------

func normalize(q Query) Query {
	if q.Currency == "" {
		q.Currency = "USD"
	}
	if q.Marketplace == "" {
		q.Marketplace = "EBAY_US"
	}
	switch {
	case q.MaxItems <= 0:
		q.MaxItems = DefaultMaxItems
	case q.MaxItems > MaxItems:
		q.MaxItems = MaxItems
	}
	return q
}

// Filter is q's Browse API filter parameter, e.g.
// "buyingOptions:{AUCTION|FIXED_PRICE},conditions:{USED},price:[10.00..200.00],priceCurrency:USD".
//
// An empty BuyingOptions is sent as every option, not left out: left out,
// eBay returns only fixed-price listings, and "any" here has to include
// auctions.
func Filter(q Query) string {
	q = normalize(q)
	opts := q.BuyingOptions
	if len(opts) == 0 {
		opts = []string{"AUCTION", "BEST_OFFER", "FIXED_PRICE"}
	}
	parts := []string{"buyingOptions:{" + strings.Join(sorted(opts), "|") + "}"}
	if len(q.Conditions) > 0 {
		parts = append(parts, "conditions:{"+strings.Join(sorted(q.Conditions), "|")+"}")
	}
	if q.MinPriceCents > 0 || q.MaxPriceCents > 0 {
		lo, hi := "", ""
		if q.MinPriceCents > 0 {
			lo = Decimal(q.MinPriceCents)
		}
		if q.MaxPriceCents > 0 {
			hi = Decimal(q.MaxPriceCents)
		}
		r := lo + ".." + hi
		if hi == "" {
			r = lo // eBay reads [10] as "10 or more"
		}
		parts = append(parts, "price:["+r+"]", "priceCurrency:"+q.Currency)
	}
	return strings.Join(parts, ",")
}

func sorted(vs []string) []string {
	out := slices.Clone(vs)
	slices.Sort(out)
	return slices.Compact(out)
}

// -----------------------------------------------------------------------------
// Response to Item
// -----------------------------------------------------------------------------

type amount struct {
	Value    string `json:"value"`
	Currency string `json:"currency"`
}

// summary is the part of an item summary the app copies into columns. The
// whole thing is kept in Item.Raw.
type summary struct {
	ItemID     string `json:"itemId"`
	Title      string `json:"title"`
	ItemWebURL string `json:"itemWebUrl"`
	Image      struct {
		ImageURL string `json:"imageUrl"`
	} `json:"image"`
	Seller struct {
		Username           string `json:"username"`
		FeedbackPercentage string `json:"feedbackPercentage"`
	} `json:"seller"`
	Condition       string   `json:"condition"`
	BuyingOptions   []string `json:"buyingOptions"`
	Price           *amount  `json:"price"`
	CurrentBidPrice *amount  `json:"currentBidPrice"`
	ShippingOptions []struct {
		ShippingCost *amount `json:"shippingCost"`
	} `json:"shippingOptions"`
	ItemEndDate string `json:"itemEndDate"`
}

func toItem(raw json.RawMessage) (Item, error) {
	return mapItem(raw, true)
}

// mapItem copies raw's summary fields into an Item. Without needPrice, an
// item with no price maps with a price of 0.
func mapItem(raw json.RawMessage, needPrice bool) (Item, error) {
	var s summary
	if err := json.Unmarshal(raw, &s); err != nil {
		return Item{}, fmt.Errorf("eBay item: %w", err)
	}
	if s.ItemID == "" {
		return Item{}, errors.New("eBay item: no itemId")
	}
	price := s.Price
	if price == nil || price.Value == "" {
		price = s.CurrentBidPrice
	}
	var cents int64
	switch {
	case price != nil && price.Value != "":
		c, err := Cents(price.Value)
		if err != nil {
			return Item{}, fmt.Errorf("eBay item %s: price: %w", s.ItemID, err)
		}
		cents = c
	case needPrice:
		return Item{}, fmt.Errorf("eBay item %s: no price", s.ItemID)
	default:
		price = &amount{}
	}
	it := Item{
		ItemID:        s.ItemID,
		Title:         s.Title,
		URL:           s.ItemWebURL,
		ImageURL:      s.Image.ImageURL,
		Seller:        s.Seller.Username,
		Condition:     s.Condition,
		BuyingOptions: s.BuyingOptions,
		PriceCents:    cents,
		Currency:      price.Currency,
		Raw:           raw,
	}
	if it.BuyingOptions == nil {
		it.BuyingOptions = []string{}
	}
	if pct, err := strconv.ParseFloat(s.Seller.FeedbackPercentage, 64); err == nil {
		it.SellerFeedbackPct = &pct
	}
	if len(s.ShippingOptions) > 0 && s.ShippingOptions[0].ShippingCost != nil && s.ShippingOptions[0].ShippingCost.Value != "" {
		ship, err := Cents(s.ShippingOptions[0].ShippingCost.Value)
		if err != nil {
			return Item{}, fmt.Errorf("eBay item %s: shipping: %w", s.ItemID, err)
		}
		it.ShippingCents = &ship
	}
	if s.ItemEndDate != "" {
		if t, err := time.Parse(time.RFC3339, s.ItemEndDate); err == nil {
			it.EndsAt = &t
		}
	}
	return it, nil
}

// Cents parses one of eBay's decimal amounts ("12.5", "1234.00") into
// cents, rounding half up past two places. It never goes through a float.
func Cents(s string) (int64, error) {
	s = strings.ReplaceAll(strings.TrimSpace(s), ",", "")
	if s == "" || s == "." {
		return 0, fmt.Errorf("%q is not an amount", s)
	}
	whole, frac, _ := strings.Cut(s, ".")
	if whole == "" {
		whole = "0"
	}
	w, err := strconv.ParseInt(whole, 10, 64)
	if err != nil || w < 0 || strings.Trim(frac, "0123456789") != "" {
		return 0, fmt.Errorf("%q is not an amount", s)
	}
	round := len(frac) > 2 && frac[2] >= '5'
	frac = (frac + "00")[:2]
	f, err := strconv.ParseInt(frac, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%q is not an amount", s)
	}
	c := w*100 + f
	if round {
		c++
	}
	return c, nil
}

// Decimal is cents as eBay writes amounts: "12.50".
func Decimal(cents int64) string {
	return fmt.Sprintf("%d.%02d", cents/100, cents%100)
}
