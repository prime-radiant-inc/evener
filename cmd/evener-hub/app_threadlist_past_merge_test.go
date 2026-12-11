package hub

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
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

// The past search returns the newest candidates first, but thread/list's
// literal phrase filter can reject one. That rejected row must not consume the
// caller's limit: a limit of 1 still reaches the older row whose name contains
// the exact phrase.
func TestThreadListPastSearchAppliesLiteralFilterBeforeLimit(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "projects", "project-search-0000000000")
	if err := os.MkdirAll(filepath.Join(project, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	olderID, err := identifier.NewSessionID()
	if err != nil {
		t.Fatal(err)
	}
	newerID, err := identifier.NewSessionID()
	if err != nil {
		t.Fatal(err)
	}
	base := time.Unix(1_700_000_000, 0).UTC()
	if err := schema.SaveSessionMeta(project, schema.SessionMeta{
		ID: olderID, Name: "Auth cleanup", CreatedAt: base, UpdatedAt: base,
	}); err != nil {
		t.Fatal(err)
	}
	if err := schema.SaveSessionMeta(project, schema.SessionMeta{
		ID: newerID, Name: "Preauthorization migration and cleanup",
		CreatedAt: base.Add(time.Second), UpdatedAt: base.Add(time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	idx := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	cfg := hubcore.WebConfig{Past: idx}
	response, err := hubThreadList(context.Background(), cfg, appsource.NewRegistry(), appwire.ThreadListParams{
		SearchTerm: "auth cleanup", Limit: 1,
	})
	if err != nil {
		t.Fatalf("hubThreadList: %v", err)
	}
	if len(response.Data) != 1 || response.Data[0].ID != olderID {
		t.Fatalf("thread list ids = %v, want the exact-phrase row %s", threadListIDsOf(response.Data), olderID)
	}
}

func threadListIDsOf(threads []appwire.Thread) []string {
	ids := make([]string, 0, len(threads))
	for _, thread := range threads {
		ids = append(ids, thread.ID)
	}
	return ids
}

// The past search returns one ordered match sequence, and thread/list's literal
// phrase filter can reject rows the per-term search admitted. Every rejected
// candidate must come from that one sequence without another search: three
// candidate pages feed a limit of two here, so a per-page fetch would run
// Search three times. The admitted page keeps the single-call order.
func TestThreadListPastSearchFetchesTheMatchSequenceOnce(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "projects", "project-search-0000000000")
	if err := os.MkdirAll(filepath.Join(project, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	names := []string{
		"Preauthorization migration and cleanup", // newest; per-term match only
		"Auth migration; cleanup notes",          // per-term match only
		"Auth cleanup first",                     // the phrase filter admits
		"Preauthenticated cleanup window",        // per-term match only
		"Auth cleanup third",                     // the phrase filter admits
	}
	ids := make([]string, len(names))
	base := time.Unix(1_700_000_000, 0).UTC()
	for n, name := range names {
		id, err := identifier.NewSessionID()
		if err != nil {
			t.Fatal(err)
		}
		ids[n] = id
		stamp := base.Add(-time.Duration(n) * time.Second)
		if err := schema.SaveSessionMeta(project, schema.SessionMeta{
			ID: id, Name: name, CreatedAt: stamp, UpdatedAt: stamp,
		}); err != nil {
			t.Fatal(err)
		}
	}
	idx := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	var sequence []string
	for _, entry := range idx.Search("auth cleanup", math.MaxInt, 0) {
		sequence = append(sequence, entry.Row().ID)
	}
	if !slices.Equal(sequence, ids) {
		t.Fatalf("search sequence = %v, want the newest-first rows %v", sequence, ids)
	}
	var offsets []int
	idx.SetSearchProbeForTest(func(_, offset int) { offsets = append(offsets, offset) })
	response, err := hubThreadList(context.Background(), hubcore.WebConfig{Past: idx}, appsource.NewRegistry(), appwire.ThreadListParams{
		SearchTerm: "auth cleanup", Limit: 2,
	})
	if err != nil {
		t.Fatalf("hubThreadList: %v", err)
	}
	if len(offsets) != 1 {
		t.Fatalf("past searches = %d (offsets %v), want one fetch for the whole match sequence", len(offsets), offsets)
	}
	if got, want := threadListIDsOf(response.Data), []string{ids[2], ids[4]}; !slices.Equal(got, want) {
		t.Fatalf("thread list ids = %v, want the phrase rows in sequence order %v", got, want)
	}
}
