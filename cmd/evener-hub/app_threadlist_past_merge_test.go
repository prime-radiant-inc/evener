package hub

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"reflect"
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

// The index answers a saved row's text search against the full prompt, so
// thread/list must not repeat a literal phrase filter over the bounded title:
// the newest index match takes the page.
func TestThreadListPastSearchTrustsTheIndexMatchOrder(t *testing.T) {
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
	if len(response.Data) != 1 || response.Data[0].ID != newerID {
		t.Fatalf("thread list ids = %v, want the newest index match %s", threadListIDsOf(response.Data), newerID)
	}
}

func threadListIDsOf(threads []appwire.Thread) []string {
	ids := make([]string, 0, len(threads))
	for _, thread := range threads {
		ids = append(ids, thread.ID)
	}
	return ids
}

// The past search returns one ordered match sequence. The page is cut from that
// one sequence without another search: a limit of two over five matches must
// run Search once, and the page keeps the single-call order.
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
	if got, want := threadListIDsOf(response.Data), []string{ids[0], ids[1]}; !slices.Equal(got, want) {
		t.Fatalf("thread list ids = %v, want the first matches in sequence order %v", got, want)
	}
}

// pastIndexFixture saves one indexed session and returns its index, state
// directory and id.
func pastIndexFixture(t *testing.T) (*hubcore.PastIndex, string, string) {
	t.Helper()
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-0123456789")
	id := "02wMz5Txv1C3Hut0M8GCeB"
	meta := schema.SessionMeta{
		ID: id, Name: "Past title", ProfileID: "openai", Model: "gpt-5",
		CreatedAt: time.Unix(1_700_000_000, 0), UpdatedAt: time.Unix(1_700_000_100, 0),
		EnvInfo: schema.EnvironmentInfo{WorkingDir: filepath.Join(root, "work")}, TurnCount: 3,
	}
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}
	past := closeOnCleanup(t, hubcore.NewPastIndex(filepath.Join(root, "projects", "*")))
	if _, err := past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	return past, stateDir, id
}

func TestMergePastMetadataFillsOnlyWhatTheLiveRowLacks(t *testing.T) {
	past, _, id := pastIndexFixture(t)
	cfg := hubcore.WebConfig{Past: past}
	ctx := context.Background()

	live := appwire.Thread{ID: id, Preview: id, Path: ".", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle}}
	got, err := mergePastMetadataForList(ctx, cfg, "local", live)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "Past title" || got.CWD == "" || got.Evener.Ref != "local:"+id {
		t.Fatalf("thin live row merged to %+v, want the saved name, working directory and ref", got)
	}

	full := appwire.Thread{ID: id, SessionID: "keep", Preview: "kept preview", Name: "keep", ModelProvider: "keep", Path: "keep", CWD: "keep", Source: "local", Evener: appwire.EvenerThread{Ref: "local:" + id, Profile: "keep"}}
	got, err = mergePastMetadataForList(ctx, cfg, "local", full)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "keep" || got.CWD != "keep" || got.Preview != "kept preview" || got.Evener.Profile != "keep" {
		t.Fatalf("a complete live row was overwritten: %+v", got)
	}

	got, err = mergePastMetadataForList(ctx, cfg, "local", appwire.Thread{SessionID: id})
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != id || got.Name != "Past title" {
		t.Fatalf("row known only by session id merged to %+v, want the saved id and name", got)
	}
}

func TestMergePastMetadataLeavesRowsWithoutALocalSavedSessionUntouched(t *testing.T) {
	past, _, id := pastIndexFixture(t)
	live := appwire.Thread{ID: id, Preview: id, Path: ".", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle}}
	for _, tc := range []struct {
		name     string
		cfg      hubcore.WebConfig
		sourceID string
		live     appwire.Thread
	}{
		{"no past index", hubcore.WebConfig{}, "local", live},
		{"remote source", hubcore.WebConfig{Past: past}, "remote", live},
		{"unknown id", hubcore.WebConfig{Past: past}, "local", appwire.Thread{ID: "missing"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := mergePastMetadataForList(context.Background(), tc.cfg, tc.sourceID, tc.live)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.live) {
				t.Fatalf("merged = %+v, want the live row unchanged: %+v", got, tc.live)
			}
		})
	}
}

func TestLiveThreadCanMergeLocalPastOnlyForLocalRows(t *testing.T) {
	for _, tc := range []struct {
		name   string
		thread appwire.Thread
		want   bool
	}{
		{"no source information", appwire.Thread{}, true},
		{"local source", appwire.Thread{Source: "local"}, true},
		{"remote source", appwire.Thread{Source: "remote"}, false},
		{"local ref", appwire.Thread{Evener: appwire.EvenerThread{Ref: "local:x"}}, true},
		{"remote ref", appwire.Thread{Evener: appwire.EvenerThread{Ref: "remote:x"}}, false},
		{"unparseable ref", appwire.Thread{Evener: appwire.EvenerThread{Ref: "bad"}}, false},
		{"ref wins over source", appwire.Thread{Source: "remote", Evener: appwire.EvenerThread{Ref: "local:x"}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := liveThreadCanMergeLocalPast(tc.thread); got != tc.want {
				t.Fatalf("liveThreadCanMergeLocalPast = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestHubThreadListMergesSavedTitleIntoALiveRowAndFiltersBySource(t *testing.T) {
	past, _, id := pastIndexFixture(t)
	cfg := hubcore.WebConfig{Past: past}
	live := appwire.Thread{ID: id, Preview: id, Source: "local", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle}}
	registry := appsource.NewRegistry()
	registry.Add(&scriptedAppSource{id: "local", thread: live})

	resp, err := hubThreadList(context.Background(), cfg, registry, appwire.ThreadListParams{SearchTerm: "past", Statuses: []string{"idle"}, SourceIDs: []string{"local"}, Limit: 1})
	if err != nil || len(resp.Data) != 1 || resp.Data[0].Name != "Past title" {
		t.Fatalf("search for the saved title = %+v, %v, want the one live row carrying it", resp, err)
	}
	resp, err = hubThreadList(context.Background(), cfg, registry, appwire.ThreadListParams{SourceIDs: []string{"other"}})
	if err != nil || len(resp.Data) != 0 {
		t.Fatalf("list of an unrelated source = %+v, %v, want no rows", resp, err)
	}
}
