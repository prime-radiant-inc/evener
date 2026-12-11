package hubcore

import (
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
)

// An index with no state glob has nothing to scan: Rebuild reports no change
// and Find resolves nothing.
func TestPastIndexWithoutStateGlobIsEmpty(t *testing.T) {
	idx := closeOnCleanup(t, NewPastIndex(""))
	changed, err := idx.Rebuild()
	if err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	if changed {
		t.Fatal("Rebuild with no state glob reported a change")
	}
	if _, ok := idx.Find(hubtest.SessionID(t)); ok {
		t.Fatal("Find resolved a session with no state glob")
	}
}

func TestPastIndexFindRejectsAnInvalidID(t *testing.T) {
	idx := closeOnCleanup(t, NewPastIndex(""))
	// Seed the cache with the invalid key. If validation moves behind the cache
	// lookup, this fixture makes the test fail instead of reaching the same
	// false result through an empty index.
	idx.byID["not-a-valid-ulid"] = NewPastEntryFromMeta(schema.SessionMeta{ID: "not-a-valid-ulid"}, "")
	if _, ok := idx.Find("not-a-valid-ulid"); ok {
		t.Fatal("Find admitted an invalid ID already present in the cache")
	}
}

func TestPastIndexRecentModelsWithoutALimitIsEmpty(t *testing.T) {
	if got := NewPastIndex("").RecentModels(0); got != nil {
		t.Fatalf("RecentModels(0) = %v, want nil", got)
	}
}

func TestPastIndexMergeSearchResultsOfNothingIsEmpty(t *testing.T) {
	if got := NewPastIndex("").pastEntriesInIndexOrder(nil, 1, 0); got != nil {
		t.Fatalf("pastEntriesInIndexOrder(nil) = %v, want nil", got)
	}
}

// A project with no sessions directory has nothing the index could have
// skipped, so it reports no skips.
func TestReportUnlistedMetasWithoutASessionsDir(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "projects", "project-x-0123456789")
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatal(err)
	}
	idx := closeOnCleanup(t, NewPastIndex(filepath.Join(root, "projects", "*")))
	out := captureSkipReport(t, func() {
		if _, err := idx.Rebuild(); err != nil {
			t.Fatalf("Rebuild: %v", err)
		}
	})
	if out != "" {
		t.Fatalf("a project with no sessions directory reported a skip:\n%s", out)
	}
	if !idx.RebuildCoveredTree() {
		t.Fatal("a project with no sessions directory left the tree uncovered")
	}
}
