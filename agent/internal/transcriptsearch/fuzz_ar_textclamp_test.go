//go:build evenerfuzz

package transcriptsearch

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func FuzzArMakeSnippet(f *testing.F) {
	seeds := []struct {
		text, query string
		width       uint16
	}{
		{"the quick brown fox jumps over the lazy dog", "brown", 20},
		{"no match here at all", "zzz", 20},
		{"", "x", 10},
		{"match\nacross\nlines\nquery\nhere", "query", 15},
		{strings.Repeat("word ", 5000) + "needle" + strings.Repeat(" word", 5000), "needle", 200},
		{"UNICODE 世界 needle 🌍 tail", "needle", 12},
		{"edge", "", 5},
	}
	for _, s := range seeds {
		f.Add(s.text, s.query, s.width)
	}

	f.Fuzz(func(t *testing.T, text, query string, width16 uint16) {
		width := int(width16)%10000 + 1 // real call site uses snippetWidth=200; keep positive
		out := makeSnippet(text, query, width)

		if strings.ContainsAny(out, "\n\r") {
			t.Fatalf("makeSnippet produced a multi-line result: %q", out)
		}
		if n := utf8.RuneCountInString(out); n > width+2 {
			t.Fatalf("makeSnippet exceeded width+2: %d > %d (width=%d)", n, width+2, width)
		}
		if utf8.ValidString(text) && utf8.ValidString(query) && !utf8.ValidString(out) {
			t.Fatalf("makeSnippet emitted invalid UTF-8 from valid input")
		}
		if out2 := makeSnippet(text, query, width); out != out2 {
			t.Fatalf("makeSnippet non-deterministic")
		}
	})
}
