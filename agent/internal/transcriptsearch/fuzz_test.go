//go:build evenerfuzz

package transcriptsearch

import (
	"os"
	"path/filepath"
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

const (
	// trenderLegacyBucket is a pure-hex name with no '-' separator, so
	// ValidateProjectID rejects it — exercising the empty-ref path.
	trenderLegacyBucket   = "0123456789abcdef"
	trenderCurrentSession = "02wMz5TxvEMoJEDTDGOTil"
	trenderLocalSession   = "02wMz5Txv2enqVTitaig6F"
	trenderSharedSession  = "02wMz5Txv733WHFsVy66SR"
	trenderMissingSession = "02wMz5TxvBRJC3228LTWod"
)

// A valid, fixed session ID lets the seed reach the legacy bucket even
// though its directory name is not a valid project ID.
const trenderLegacySession = "034UFS34rc5EKcH0qp1gaT"

// FuzzResolveTranscript checks that every successful lookup except the
// current-session shortcut names a real file. Only legacy buckets may
// return a path without a usable transcript ref.
func FuzzResolveTranscript(f *testing.F) {
	seeds := []string{
		"", "current",
		"local:" + trenderSharedSession, "local:" + trenderLocalSession,
		"proj:" + selectorCurrentProject + ":" + trenderSharedSession,
		"proj:" + selectorOtherProject + ":" + trenderSharedSession,
		trenderSharedSession, trenderLocalSession, trenderMissingSession,
		trenderLegacySession,
		"proj:" + selectorCurrentProject + ":" + trenderMissingSession,
		"local:" + trenderMissingSession,
		"../etc/passwd", "a/b", `a\b`, "bad token", "..",
		"proj:onlyone:" + trenderSharedSession, "proj::" + trenderSharedSession,
		"proj:" + selectorCurrentProject + ":", "local:",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, selector string) {
		base := t.TempDir()
		// The shared session lives in both valid project buckets (ambiguous by bare
		// ID); the local session lives only in the current bucket. The legacy
		// session lives only in the legacy-named bucket.
		currentStateDir := filepath.Join(base, "evener", "projects", selectorCurrentProject)
		writeSelectorTranscript(t, currentStateDir, trenderSharedSession)
		writeSelectorTranscript(t, currentStateDir, trenderLocalSession)
		writeSelectorTranscript(t, filepath.Join(base, "evener", "projects", selectorOtherProject), trenderSharedSession)
		writeSelectorTranscript(t, filepath.Join(base, "evener", "projects", trenderLegacyBucket), trenderLegacySession)

		path, ref, err := Resolve(selector, currentStateDir, trenderCurrentSession)
		if err != nil {
			return // resolution error is a valid outcome; no-panic floor proven
		}
		if selector == "" || selector == "current" {
			return // current session: stat intentionally skipped, no existence claim
		}
		// An empty ref is legitimate when the match is in a legacy-named
		// bucket whose name ValidateProjectID rejects (bucketref.RefFor suppresses
		// the ref). For all other matches the ref must be non-empty.
		if ref == "" {
			// The only path to an empty ref with nil error is a bare-id
			// match in a legacy-named sibling bucket.
			if !strings.Contains(path, trenderLegacyBucket) {
				t.Fatalf("Resolve returned empty ref with nil error for non-legacy match (selector=%q, path=%q)", selector, path)
			}
		}
		if _, statErr := os.Stat(path); statErr != nil {
			t.Fatalf("Resolve returned a non-existent path for selector=%q: path=%q err=%v",
				selector, path, statErr)
		}
	})
}
