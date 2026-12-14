package htmltext_test

import (
	"strings"
	"testing"

	"github.com/KevinMcHugh/mr-ebay/internal/htmltext"
)

func TestText(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"plain", "Length: 63 inches", "Length: 63 inches"},
		{"blocks", "<div>Length: 63 inches</div><div>Width: 3&nbsp;inches</div>", "Length: 63 inches\nWidth: 3 inches"},
		{"br", "Length: 63<br>Width: 3<br/>", "Length: 63\nWidth: 3"},
		{"inline", "<p>55% <b>wool</b>, 45%<i> cotton</i></p>", "55% wool, 45% cotton"},
		{"entities", "<p>Fish &amp; chips &lt;3 &quot;mint&quot;</p>", `Fish & chips <3 "mint"`},
		{"list", "<ul><li>One</li><li>Two</li></ul>", "- One\n- Two"},
		{"table", "<table><tr><td>Length</td><td>63 in</td></tr><tr><td>Width</td><td>3 in</td></tr></table>", "Length 63 in\nWidth 3 in"},
		{"scripts and styles", "<html><head><title>T</title><style>p{color:red}</style></head><body><script>alert(1)</script><p>Real</p><noscript>no</noscript></body></html>", "Real"},
		{"blank lines", "<p>A</p><p></p><p></p><p>B</p>\n\n\n<div>   </div>", "A\n\nB"},
		{"whitespace", "  lots   of\n\tspace  ", "lots of space"},
		{"pre", "<pre>a   b\nc</pre>", "a b\nc"},
	} {
		if got := htmltext.Text(tc.in); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestCap(t *testing.T) {
	if s, cut := htmltext.Cap("short", 10); s != "short" || cut {
		t.Fatalf("%q %v", s, cut)
	}
	s, cut := htmltext.Cap("one two three four five", 12)
	if !cut || s != "one two …" {
		t.Fatalf("%q %v", s, cut)
	}
	long := strings.Repeat("é", 50)
	s, cut = htmltext.Cap(long, 10)
	if !cut || s != strings.Repeat("é", 10)+" …" {
		t.Fatalf("%q", s)
	}
}
