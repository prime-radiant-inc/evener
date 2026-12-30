//go:build evenerfuzz

package transcriptsearch

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
