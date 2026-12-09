package hub

import (
	"context"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/appwire"
)

// TestThreadListLiveMergeSkipsSavedRowConstruction proves the live-row merge
// never pays for the saved row's construction. Every live row's saved entry
// would otherwise run the full construction — including this seam's
// persisted-note file read — for fields the merge discards (#4692's list-path
// twin). The saved-only rows beyond the live set keep the full construction
// and its note read: only those may reach the seam.
func TestThreadListLiveMergeSkipsSavedRowConstruction(t *testing.T) {
	const liveRows, savedOnlyRows = 3, 2
	cfg := benchThreadListHub(t, liveRows, savedOnlyRows)

	previous := readPersistedHumanNote
	var reads atomic.Int32
	readPersistedHumanNote = func(stateDir, sessionID string) (string, bool, error) {
		reads.Add(1)
		return previous(stateDir, sessionID)
	}
	t.Cleanup(func() { readPersistedHumanNote = previous })

	sources := newHubSourceRegistry(cfg)
	if _, err := hubThreadList(context.Background(), cfg, sources, appwire.ThreadListParams{SourceIDs: []string{"local"}, IncludeSubagents: true}); err != nil {
		t.Fatalf("hubThreadList: %v", err)
	}
	if got := reads.Load(); got != savedOnlyRows {
		t.Fatalf("persisted-note reads = %d, want %d (only the saved-only rows construct; the %d live merges must not)", got, savedOnlyRows, liveRows)
	}
}
