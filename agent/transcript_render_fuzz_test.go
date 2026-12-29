//go:build evenerfuzz

package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	trenderCurrentProject = "project-a-0123456789"
	trenderOtherProject   = "project-b-0123456789"
	// trenderLegacyBucket is a pure-hex name with no '-' separator, so
	// ValidateProjectID rejects it — exercising the empty-ref path.
	trenderLegacyBucket   = "0123456789abcdef"
	trenderCurrentSession = "02wMz5TxvEMoJEDTDGOTil"
	trenderLocalSession   = "02wMz5Txv2enqVTitaig6F"
	trenderSharedSession  = "02wMz5Txv733WHFsVy66SR"
	trenderRemoteSession  = "02wMz5Txv5aIxgf9yVdd0N"
	trenderMissingSession = "02wMz5TxvBRJC3228LTWod"
	trenderParentSession  = "02wMz5TxvCu3kdckfnw0Gh"
)

// trenderLegacySession lives only in the legacy-named bucket; a bare-id
// lookup for it resolves to the legacy bucket with an empty ref. It is a
// fixed 22-char base62 literal (a valid UUIDv7 payload that passes
// ValidateSessionID) so the fuzz seed corpus is deterministic. The prior
// const literal was 21 chars — one short of the 22-char base62 width
// ValidateSessionID requires — so the seed was rejected before bucket
// resolution and the empty-ref/legacy-bucket oracle branch was dead.
const trenderLegacySession = "034UFS34rc5EKcH0qp1gaT"

// FuzzResolveTranscript drives resolveTranscript over a fuzzed selector against a
// real bucket-layout sandbox. Oracles:
//   - never panics on any selector (traversal, malformed refs, arbitrary bytes);
//   - CONSISTENT POST-STATE: whenever it succeeds for anything other than the
//     current-session shortcut ("" / "current"), the returned path exists on
//     disk. The returned ref is non-empty EXCEPT when the match is in a
//     legacy-named bucket whose name fails ValidateProjectID — refFor
//     suppresses the ref for such buckets, so an empty ref with a valid path
//     is a legitimate outcome. (The current-session case is documented to
//     skip the stat, so it is excluded from the existence claim.)
func FuzzResolveTranscript(f *testing.F) {
	seeds := []string{
		"", "current",
		"local:" + trenderSharedSession, "local:" + trenderLocalSession,
		"proj:" + trenderCurrentProject + ":" + trenderSharedSession,
		"proj:" + trenderOtherProject + ":" + trenderSharedSession,
		trenderSharedSession, trenderLocalSession, trenderMissingSession,
		trenderLegacySession,
		"proj:" + trenderCurrentProject + ":" + trenderMissingSession,
		"local:" + trenderMissingSession,
		"../etc/passwd", "a/b", `a\b`, "bad token", "..",
		"proj:onlyone:" + trenderSharedSession, "proj::" + trenderSharedSession,
		"proj:" + trenderCurrentProject + ":", "local:",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, selector string) {
		base := t.TempDir()
		// The shared session lives in both valid project buckets (ambiguous by bare
		// ID); the local session lives only in the current bucket. The legacy
		// session lives only in the legacy-named bucket (refFor returns "" for it).
		currentStateDir := filepath.Join(base, "evener", "projects", trenderCurrentProject)
		trender_makeTranscript(t, currentStateDir, trenderSharedSession)
		trender_makeTranscript(t, currentStateDir, trenderLocalSession)
		trender_makeTranscript(t, filepath.Join(base, "evener", "projects", trenderOtherProject), trenderSharedSession)
		trender_makeTranscript(t, filepath.Join(base, "evener", "projects", trenderLegacyBucket), trenderLegacySession)

		path, ref, err := resolveTranscript(selector, currentStateDir, trenderCurrentSession)
		if err != nil {
			return // resolution error is a valid outcome; no-panic floor proven
		}
		if selector == "" || selector == "current" {
			return // current session: stat intentionally skipped, no existence claim
		}
		// An empty ref is legitimate when the match is in a legacy-named
		// bucket whose name ValidateProjectID rejects (refFor suppresses
		// the ref). For all other matches the ref must be non-empty.
		if ref == "" {
			// The only path to an empty ref with nil error is a bare-id
			// match in a legacy-named sibling bucket.
			if !strings.Contains(path, trenderLegacyBucket) {
				t.Fatalf("resolveTranscript returned empty ref with nil error for non-legacy match (selector=%q, path=%q)", selector, path)
			}
		}
		if _, statErr := os.Stat(path); statErr != nil {
			t.Fatalf("resolveTranscript returned a non-existent path for selector=%q: path=%q err=%v",
				selector, path, statErr)
		}
	})
}

// trender_makeTranscript writes a minimal valid transcript file for sessionID in
// bucketDir's sessions subdir, creating the directory tree as needed.
func trender_makeTranscript(t *testing.T, bucketDir, sessionID string) {
	t.Helper()
	p := transcriptPath(bucketDir, sessionID)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir sessions: %v", err)
	}
	if err := os.WriteFile(p, []byte(`{"kind":"header","format_version":2,"session_id":"`+sessionID+`"}`+"\n"), 0o644); err != nil {
		t.Fatalf("write transcript: %v", err)
	}
}
