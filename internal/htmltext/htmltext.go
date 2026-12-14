// Package htmltext turns a seller's HTML item description into plain text
// a model can read: tags, scripts and styles gone, blocks on their own
// lines, entities decoded, whitespace collapsed.
package htmltext

import (
	"strings"
	"unicode/utf8"

	"golang.org/x/net/html"
)

// skipped elements contribute no text.
var skipped = map[string]bool{
	"script": true, "style": true, "head": true, "title": true, "noscript": true,
	"template": true, "svg": true, "iframe": true, "object": true, "select": true,
}

// blocks start and end a line.
var blocks = map[string]bool{
	"p": true, "div": true, "br": true, "tr": true, "table": true, "ul": true, "ol": true,
	"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
	"section": true, "article": true, "header": true, "footer": true, "main": true, "aside": true, "nav": true,
	"blockquote": true, "pre": true, "hr": true, "dl": true, "dt": true, "dd": true, "center": true,
	"form": true, "fieldset": true, "address": true, "figure": true, "figcaption": true, "body": true,
}

// paragraphs leave a blank line after them; other blocks only end a line.
var paragraphs = map[string]bool{
	"p": true, "h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
	"table": true, "ul": true, "ol": true, "blockquote": true, "pre": true,
}

// para marks a paragraph break until tidy turns it into a blank line.
const para = "\x00"

// Text is s, an HTML fragment or document, as plain text.
func Text(s string) string {
	var b strings.Builder
	z := html.NewTokenizer(strings.NewReader(s))
	skip, pre := 0, 0
	for {
		switch z.Next() {
		case html.ErrorToken:
			return tidy(b.String())
		case html.StartTagToken, html.SelfClosingTagToken:
			name, _ := z.TagName()
			tag := string(name)
			if skipped[tag] {
				if t := z.Token(); t.Type == html.StartTagToken {
					skip++
				}
				continue
			}
			switch {
			case tag == "li":
				b.WriteString("\n- ")
			case tag == "td" || tag == "th":
				b.WriteString(" ")
			case blocks[tag]:
				b.WriteString("\n")
			}
			if tag == "pre" {
				pre++
			}
		case html.EndTagToken:
			name, _ := z.TagName()
			tag := string(name)
			if skipped[tag] {
				if skip > 0 {
					skip--
				}
				continue
			}
			switch {
			case paragraphs[tag]:
				b.WriteString("\n" + para + "\n")
			case blocks[tag] || tag == "li":
				b.WriteString("\n")
			}
			if tag == "pre" && pre > 0 {
				pre--
			}
		case html.TextToken:
			if skip > 0 {
				continue
			}
			t := strings.ReplaceAll(string(z.Text()), " ", " ")
			if pre == 0 {
				// One space for every run of whitespace, leading and trailing
				// included, so words in neighbouring tags stay apart; tidy
				// collapses the doubles.
				t = collapse(t)
			}
			b.WriteString(t)
		}
	}
}

func collapse(t string) string {
	f := strings.Join(strings.Fields(t), " ")
	if f == "" {
		if t == "" {
			return ""
		}
		return " "
	}
	if isSpace(t[0]) {
		f = " " + f
	}
	if isSpace(t[len(t)-1]) {
		f += " "
	}
	return f
}

func isSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' }

// tidy trims every line, collapses runs of spaces, drops empty lines, and
// leaves one blank line where a paragraph ended.
func tidy(s string) string {
	var out []string
	blank := false
	for _, line := range strings.Split(s, "\n") {
		line = strings.Join(strings.Fields(line), " ")
		if line == para {
			blank = len(out) > 0
			continue
		}
		line = strings.ReplaceAll(line, para, "")
		if line == "" || line == "-" {
			continue
		}
		if blank {
			out = append(out, "")
			blank = false
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// Cap is s cut to at most n runes, at the last line or word break before
// the limit when there is one, and whether it was cut.
func Cap(s string, n int) (string, bool) {
	if utf8.RuneCountInString(s) <= n {
		return s, false
	}
	cut := s
	i := 0
	for pos := range s {
		if i == n {
			cut = s[:pos]
			break
		}
		i++
	}
	if j := strings.LastIndexAny(cut, "\n "); j > len(cut)/2 {
		cut = cut[:j]
	}
	return strings.TrimRight(cut, " \n") + " …", true
}
