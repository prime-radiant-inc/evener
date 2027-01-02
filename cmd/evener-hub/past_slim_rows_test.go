package hub

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/appserver"
)

// pastMetaLoadRecorder counts how many detail reads each session incurred.
// WebSocket-served tests record from the server's request goroutine and assert
// from the test goroutine, so every access goes through mu.
type pastMetaLoadRecorder struct {
	mu     sync.Mutex
	counts map[string]int
}

// Count returns the loads recorded for one session.
func (r *pastMetaLoadRecorder) Count(id string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.counts[id]
}

// Snapshot copies the per-session counts for diagnostics.
func (r *pastMetaLoadRecorder) Snapshot() map[string]int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return maps.Clone(r.counts)
}

// recordPastMetaLoads routes both hub-side meta loads through the real loader
// while recording how many detail reads each session incurred: the PastIndex
// seam and the scratch resolver's disk read.
func recordPastMetaLoads(t *testing.T) *pastMetaLoadRecorder {
	t.Helper()
	recorder := &pastMetaLoadRecorder{counts: map[string]int{}}
	count := func(stateDir, id string) (schema.SessionMeta, error) {
		recorder.mu.Lock()
		recorder.counts[id]++
		recorder.mu.Unlock()
		return schema.LoadSessionMeta(stateDir, id)
	}
	restore := hubcore.SetSessionMetaLoaderForTest(count)
	t.Cleanup(restore)
	restoreScratch := setScratchMetaLoaderForTest(count)
	t.Cleanup(restoreScratch)
	return recorder
}

// setScratchMetaLoaderForTest replaces the loader the scratch resolver uses and
// returns a restore func.
func setScratchMetaLoaderForTest(fn func(stateDir, id string) (schema.SessionMeta, error)) (restore func()) {
	previous := loadSessionMetaForScratch
	loadSessionMetaForScratch = fn
	return func() { loadSessionMetaForScratch = previous }
}

func totalPastMetaLoads(loaded *pastMetaLoadRecorder) int {
	total := 0
	for _, n := range loaded.Snapshot() {
		total += n
	}
	return total
}

// slimRosterFixture seeds total saved sessions in one project and returns an
// owner that answers discovery over them.
func slimRosterFixture(t *testing.T, total int) (*sessionOperations, string) {
	t.Helper()
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-slim-roster-0000000000")
	base := time.Unix(1700000000, 0).UTC()
	for n := range total {
		id := hubtest.SessionID(t)
		seedPastJournal(t, stateDir, id, "", schema.SessionMeta{
			Name:      fmt.Sprintf("saved session %d", n),
			CreatedAt: base.Add(time.Duration(n) * time.Minute),
			UpdatedAt: base.Add(time.Duration(n) * time.Minute),
		})
	}
	cfg := testWebConfig(t, hubcore.WebConfig{Past: newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))})
	server := appserver.NewServer(appserver.ServerConfig{})
	sources := appsource.NewRegistry()
	owner := &sessionOperations{cfg: cfg, sources: sources, server: server, relays: newHubRelay(server, cfg, sources)}
	return owner, stateDir
}

// The discovery roster is ordered and paged on resident rows: a page of k rows
// decodes only those k sessions, not one per saved session.
func TestDiscoveryRosterDoesNotLoadEveryMeta(t *testing.T) {
	const roster, page = 12, 3
	owner, _ := slimRosterFixture(t, roster)
	loaded := recordPastMetaLoads(t)

	result, err := owner.discover(context.Background(), appwire.ManagerView{Manager: true}, appwire.ThreadListParams{Limit: page})
	if err != nil {
		t.Fatalf("discovery: %v", err)
	}
	if got := len(result.Threads.Data); got != page {
		t.Fatalf("discovery page rows = %d, want %d", got, page)
	}
	if got := len(loaded.Snapshot()); got != page {
		t.Fatalf("discovery decoded %d saved sessions (%v), want only the %d rows it returned, never one per roster row (%d)", got, loaded.Snapshot(), page, roster)
	}
	for _, thread := range result.Threads.Data {
		if loaded.Count(thread.ID) != 1 {
			t.Fatalf("returned row %s decoded %d meta.json files, want exactly 1", thread.ID, loaded.Count(thread.ID))
		}
	}
}

// The background refresh needs every saved row for navigation and project
// membership. Only ordinary thread/list needs the full detail of its page.
func TestRemoteRefreshUsesResidentSavedRows(t *testing.T) {
	const total = 101
	peer := testWebConfig(t, benchThreadListHub(t, 0, total))
	saved := peer.Past.All()
	oldest := saved[total-1]
	writeReflectedHumanNoteSnapshot(t, oldest.StateDir, oldest.Row().ID, "note", oldest.Row().ID)
	loaded := recordPastMetaLoads(t)
	previous := readPersistedHumanNote
	var notes atomic.Int32
	readPersistedHumanNote = func(stateDir, sessionID string) (string, bool, error) {
		notes.Add(1)
		return previous(stateDir, sessionID)
	}
	t.Cleanup(func() { readPersistedHumanNote = previous })

	controller, source := coldPeerController(t, peer, newExitedLocalRegistry())
	web := NewWebServer(testWebConfig(t, hubcore.WebConfig{}))
	web.sources = controller.sources
	got := web.refreshRemoteThreadSnapshot(t.Context())
	if !got.complete || len(got.threads) != total {
		t.Fatalf("refresh complete = %v, rows = %d, want all %d", got.complete, len(got.threads), total)
	}
	for i, thread := range got.threads {
		row := saved[i].Row()
		if thread.Evener.Ref != "peer:"+row.ID || thread.CWD != row.WorkingDir || thread.Name == "" ||
			thread.ProjectID == "" || thread.Status.Type != appwire.ThreadStatusNotLoaded || !thread.Evener.Capabilities.Rename {
			t.Fatalf("refresh lost navigation facts for saved row %d (%s)", i, row.ID)
		}
	}
	if meta, note := totalPastMetaLoads(loaded), notes.Load(); meta != 0 || note != 0 {
		t.Errorf("refresh read %d meta.json and %d human notes for %d saved rows, want no detail reads", meta, note, total)
	}

	full, err := source.ListThreads(t.Context(), appwire.ThreadListParams{IncludeSubagents: true, Limit: discoveryRosterLimit})
	if err != nil {
		t.Fatal(err)
	}
	if len(full.Data) != total || full.Data[total-1].Evener.HumanNote != oldest.Row().ID {
		t.Fatalf("ordinary thread/list lost detail for the last saved row %s", oldest.Row().ID)
	}
}

// Discovery filters and pagination read the same resident-row projection: a
// status filter keeps exactly the saved rows whose daemon state matches, and
// the source filter paginates identically to the unfiltered read.
func TestDiscoveryFiltersRunOnRows(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-slim-filter-0000000000")
	base := time.Unix(1700000000, 0).UTC()
	const (
		rootA    = "02wMz5Txv1C3Hut0M8GCeA"
		delegate = "02wMz5Txv1C3Hut0M8GCeB"
		rootB    = "02wMz5Txv1C3Hut0M8GCeC"
	)
	seedPastJournal(t, stateDir, rootA, "", schema.SessionMeta{CreatedAt: base, UpdatedAt: base})
	seedPastJournal(t, stateDir, delegate, "", schema.SessionMeta{
		IsSubagent:           true,
		ParentSessionID:      rootA,
		JobTreeRootSessionID: rootA,
		CreatedAt:            base.Add(time.Minute),
		UpdatedAt:            base.Add(time.Minute),
	})
	seedPastJournal(t, stateDir, rootB, "", schema.SessionMeta{CreatedAt: base.Add(2 * time.Minute), UpdatedAt: base.Add(2 * time.Minute)})
	cfg := testWebConfig(t, hubcore.WebConfig{
		Past: newRebuiltPastIndex(t, filepath.Join(root, "projects", "*")),
		Roster: hubcore.NewRosterWithEntries(hubcore.LiveEntry{
			PID: 1, SessionID: delegate, Status: appwire.ThreadStatusRestartRequired,
		}),
	})
	server := appserver.NewServer(appserver.ServerConfig{})
	sources := appsource.NewRegistry()
	sources.Add(&scriptedAppSource{id: appwire.LocalSourceID, thread: appwire.Thread{
		ID: "live-local-source", Source: appwire.LocalSourceID, CreatedAt: base.Add(-time.Hour).Unix(), UpdatedAt: base.Add(-time.Hour).Unix(),
	}})
	owner := &sessionOperations{cfg: cfg, sources: sources, server: server, relays: newHubRelay(server, cfg, sources)}

	first, err := owner.discover(context.Background(), appwire.ManagerView{Manager: true}, appwire.ThreadListParams{Limit: 2})
	if err != nil {
		t.Fatalf("unfiltered discovery: %v", err)
	}
	if got := discoveryIDs(first.Threads.Data); len(got) != 2 || got[0] != rootB || got[1] != delegate {
		t.Fatalf("unfiltered page = %v, want [%s %s]", got, rootB, delegate)
	}
	if first.Threads.NextCursor == "" {
		t.Fatal("unfiltered page has no continuation cursor")
	}
	if got := first.Threads.Data[1].Status.Type; got != appwire.ThreadStatusRestartRequired {
		t.Fatalf("saved delegate status = %q, want %q from its daemon row", got, appwire.ThreadStatusRestartRequired)
	}

	statusFiltered, err := owner.discover(context.Background(), appwire.ManagerView{Manager: true}, appwire.ThreadListParams{Limit: 2, Statuses: []string{appwire.ThreadStatusRestartRequired}})
	if err != nil {
		t.Fatalf("status-filtered discovery: %v", err)
	}
	if got := discoveryIDs(statusFiltered.Threads.Data); len(got) != 1 || got[0] != delegate {
		t.Fatalf("status-filtered page = %v, want [%s]", got, delegate)
	}

	sourceFiltered, err := owner.discover(context.Background(), appwire.ManagerView{Manager: true}, appwire.ThreadListParams{Limit: 2, SourceIDs: []string{appwire.LocalSourceID}})
	if err != nil {
		t.Fatalf("source-filtered discovery: %v", err)
	}
	if got, want := discoveryIDs(sourceFiltered.Threads.Data), discoveryIDs(first.Threads.Data); fmt.Sprint(got) != fmt.Sprint(want) || sourceFiltered.Threads.NextCursor != first.Threads.NextCursor {
		t.Fatalf("source-filtered page = %v cursor %q, want %v cursor %q", got, sourceFiltered.Threads.NextCursor, want, first.Threads.NextCursor)
	}
}

func discoveryIDs(threads []appwire.Thread) []string {
	ids := make([]string, len(threads))
	for n, thread := range threads {
		ids[n] = thread.ID
	}
	return ids
}

// A saved row whose meta.json disappeared still appears on the list page: its
// resident row answers identity, project, and title, so one unreadable file
// must not cost the caller every other row.
func TestListPageDegradesARowWhoseMetaIsUnreadable(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-slim-unreadable-0000000000")
	base := time.Unix(1700000000, 0).UTC()
	const (
		healthy = "02wMz5Txv1C3Hut0M8GCeB"
		broken  = "02wMz5Txv1C3Hut0M8GCeC"
	)
	seedPastJournal(t, stateDir, healthy, "", schema.SessionMeta{
		Name: "healthy", CreatedAt: base, UpdatedAt: base,
		EnvInfo: schema.EnvironmentInfo{WorkingDir: "/project/healthy"},
	})
	seedPastJournal(t, stateDir, broken, "", schema.SessionMeta{
		Name: "broken", CreatedAt: base.Add(time.Minute), UpdatedAt: base.Add(time.Minute),
		EnvInfo: schema.EnvironmentInfo{WorkingDir: "/project/broken"},
	})
	cfg := testWebConfig(t, hubcore.WebConfig{Past: newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))})
	if err := os.Remove(filepath.Join(stateDir, "sessions", broken+schema.SessionMetaSuffix)); err != nil {
		t.Fatal(err)
	}

	response, err := hubThreadListWithSourceTimeout(context.Background(), cfg, appsource.NewRegistry(), appwire.ThreadListParams{Limit: 10}, time.Second)
	if err != nil {
		t.Fatalf("list with an unreadable saved row: %v", err)
	}
	if got := discoveryIDs(response.Data); len(got) != 2 {
		t.Fatalf("list rows = %v, want both saved rows", got)
	}
	for _, thread := range response.Data {
		if thread.ID != broken {
			continue
		}
		if thread.Name != "broken" || thread.CWD != "/project/broken" {
			t.Fatalf("degraded row = %+v, want the resident row's title and project", thread)
		}
	}
}

// A transcript target list answers every saved delegate from its resident row:
// the only detail load is the requested root's own read.
func TestTranscriptTargetsReadNoMetas(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-slim-targets-0000000000")
	base := time.Unix(1700000000, 0).UTC()
	const rootID = "02wMz5Txv1C3Hut0M8GCeA"
	seedPastJournal(t, stateDir, rootID, "", schema.SessionMeta{Name: "root", CreatedAt: base, UpdatedAt: base})
	const delegates = 6
	delegateIDs := make([]string, 0, delegates)
	for n := range delegates {
		id := hubtest.SessionID(t)
		delegateIDs = append(delegateIDs, id)
		seedPastJournal(t, stateDir, id, "", schema.SessionMeta{
			Name:                 fmt.Sprintf("delegate %d", n),
			OriginalPrompt:       fmt.Sprintf("prompt %d", n),
			IsSubagent:           true,
			ParentSessionID:      rootID,
			JobTreeRootSessionID: rootID,
			CreatedAt:            base.Add(time.Duration(n+1) * time.Minute),
			UpdatedAt:            base.Add(time.Duration(n+1) * time.Minute),
		})
	}
	cfg := testWebConfig(t, hubcore.WebConfig{Past: newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))})
	loaded := recordPastMetaLoads(t)

	targets, err := hubThreadTranscriptList(context.Background(), cfg, appsource.NewRegistry(), appwire.ThreadTranscriptListParams{Ref: "local:" + rootID})
	if err != nil {
		t.Fatalf("transcript list: %v", err)
	}
	if got := len(targets.Data); got != delegates+1 {
		t.Fatalf("transcript targets = %d, want %d", got, delegates+1)
	}
	for _, id := range delegateIDs {
		if n := loaded.Count(id); n != 0 {
			t.Fatalf("delegate %s loaded %d metas, want 0: a named or prompted saved target is answered from its resident row", id, n)
		}
	}
	if got := totalPastMetaLoads(loaded); got >= delegates {
		t.Fatalf("detail loads = %d, want fewer than the %d saved delegates: only the requested root's own read loads detail", got, delegates)
	}
}

// A saved-session rename publishes the committed revision into the index: the
// row serves the saved name and revision without waiting for a sweep.
func TestRenamePublishesTheCommittedRevision(t *testing.T) {
	fixture := newEndedRenameFixture(t, "project-slim-rename-0123456789")
	past := closeOnCleanup(t, hubcore.NewPastIndex(filepath.Join(filepath.Dir(fixture.stateDir), "*")))
	if _, err := past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	cfg := hubcore.WebConfig{Past: past, Roster: hubcore.NewRosterWithEntries()}
	before, ok := past.Find(fixture.original.ID)
	if !ok {
		t.Fatal("rename fixture missing from the rebuilt index")
	}
	ref := appwire.Ref{SourceID: appwire.LocalSourceID, ThreadID: fixture.original.ID}
	params := appwire.ThreadNameSetParams{Ref: ref.String(), Name: "renamed"}

	if _, err := mutateThreadName(t.Context(), cfg, appsource.NewRegistry(), ref, params, 0); err != nil {
		t.Fatalf("rename: %v", err)
	}

	after, ok := past.Find(fixture.original.ID)
	if !ok {
		t.Fatal("renamed session disappeared from the index")
	}
	if after.Row().Name != "renamed" {
		t.Fatalf("indexed name = %q, want the committed rename", after.Row().Name)
	}
	if after.Row().Revision <= before.Row().Revision {
		t.Fatalf("indexed revision = %d, want it advanced past the pre-rename %d", after.Row().Revision, before.Row().Revision)
	}
	meta, err := after.MetaFor()
	if err != nil {
		t.Fatalf("MetaFor after rename: %v", err)
	}
	if meta.Name != "renamed" {
		t.Fatalf("committed meta name = %q, want renamed", meta.Name)
	}
}

// A discovery page answers the same canonical project identity as thread/list
// for the same saved session: filling the page's detail must not drop the
// roster's annotation.
func TestDiscoveryPageKeepsProjectIdentity(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-slim-project-0000000000")
	base := time.Unix(1700000000, 0).UTC()
	const id = "02wMz5Txv1C3Hut0M8GCeA"
	cwd := t.TempDir()
	seedPastJournal(t, stateDir, id, "", schema.SessionMeta{
		Name:      "with project",
		CreatedAt: base,
		UpdatedAt: base,
		EnvInfo:   schema.EnvironmentInfo{WorkingDir: cwd},
	})
	cfg := testWebConfig(t, hubcore.WebConfig{Past: newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))})
	server := appserver.NewServer(appserver.ServerConfig{})
	sources := appsource.NewRegistry()
	owner := &sessionOperations{cfg: cfg, sources: sources, server: server, relays: newHubRelay(server, cfg, sources)}

	discovered, err := owner.discover(context.Background(), appwire.ManagerView{Manager: true}, appwire.ThreadListParams{Limit: 10})
	if err != nil {
		t.Fatalf("discovery: %v", err)
	}
	if got := len(discovered.Threads.Data); got != 1 {
		t.Fatalf("discovery rows = %d, want 1", got)
	}
	want, err := identifier.ResolveProject(cwd)
	if err != nil {
		t.Fatalf("ResolveProject(%q): %v", cwd, err)
	}
	if discovered.Threads.Data[0].ProjectID != want.ID || discovered.Threads.Data[0].ProjectPath != want.CanonicalPath {
		t.Fatalf("discovery project identity = (%q, %q), want (%q, %q)",
			discovered.Threads.Data[0].ProjectID, discovered.Threads.Data[0].ProjectPath, want.ID, want.CanonicalPath)
	}
}

// A live row whose session is also indexed costs no meta.json decode: the
// status filter that drops it runs on a resident-row projection, so only the
// returned page pays for detail.
func TestFilteredLiveRowCostsNoDetailLoad(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-slim-live-0000000000")
	base := time.Unix(1700000000, 0).UTC()
	const liveID, savedID = "02wMz5Txv1C3Hut0M8GCeA", "02wMz5Txv1C3Hut0M8GCeB"
	seedPastJournal(t, stateDir, liveID, "", schema.SessionMeta{CreatedAt: base, UpdatedAt: base})
	seedPastJournal(t, stateDir, savedID, "", schema.SessionMeta{CreatedAt: base.Add(time.Minute), UpdatedAt: base.Add(time.Minute)})
	cfg := testWebConfig(t, hubcore.WebConfig{Past: newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))})
	server := appserver.NewServer(appserver.ServerConfig{})
	sources := appsource.NewRegistry()
	sources.Add(&scriptedAppSource{id: appwire.LocalSourceID, thread: appwire.Thread{
		ID:        liveID,
		SessionID: liveID,
		Source:    appwire.LocalSourceID,
		Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
		CreatedAt: base.Unix(),
		UpdatedAt: base.Unix(),
		Evener:    appwire.EvenerThread{Ref: appwire.Ref{SourceID: appwire.LocalSourceID, ThreadID: liveID}.String()},
	}})
	owner := &sessionOperations{cfg: cfg, sources: sources, server: server, relays: newHubRelay(server, cfg, sources)}

	loaded := recordPastMetaLoads(t)
	result, err := owner.discover(context.Background(), appwire.ManagerView{Manager: true}, appwire.ThreadListParams{Limit: 10, Statuses: []string{appwire.ThreadStatusNotLoaded}})
	if err != nil {
		t.Fatalf("discovery: %v", err)
	}
	if got := discoveryIDs(result.Threads.Data); len(got) != 1 || got[0] != savedID {
		t.Fatalf("filtered page = %v, want [%s]", got, savedID)
	}
	if got := loaded.Count(liveID); got != 0 {
		t.Fatalf("detail loads for the filtered-out live row = %d, want 0 (all loads: %v)", got, loaded.Snapshot())
	}
	if got := loaded.Count(savedID); got == 0 {
		t.Fatalf("returned row paid no detail load (all loads: %v)", loaded)
	}
}

// A saved single-thread read decodes the session's meta.json exactly once:
// the summary projection, the skill catalog, and the derived-totals cut all
// share the one revision the read handler loaded.
// The metadata a saved read decodes is the only copy anything downstream may
// use: the delegate-status projection resolves its activity root from it, so a
// session with a delegate journal must not reopen meta.json. The hook keeps
// answering after the file is corrupted, so a second on-disk decode — the one
// the agent package used to perform for the delegate journal's root — fails.
func TestSavedThreadReadLoadsTheMetaOnce(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-slim-read-0000000000")
	savedID := hubtest.SessionID(t)
	childID := hubtest.SessionID(t)
	base := time.Unix(1700000000, 0).UTC()
	seedPastJournal(t, stateDir, savedID, "", schema.SessionMeta{Name: "saved read", CreatedAt: base, UpdatedAt: base})
	seedPastDelegateJournal(t, stateDir, savedID, childID)
	cfg := testWebConfig(t, hubcore.WebConfig{Past: newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))})
	decoded, err := schema.LoadSessionMeta(stateDir, savedID)
	if err != nil {
		t.Fatalf("capture meta: %v", err)
	}
	loaded := &pastMetaLoadRecorder{counts: map[string]int{}}
	restore := hubcore.SetSessionMetaLoaderForTest(func(stateDir, id string) (schema.SessionMeta, error) {
		loaded.mu.Lock()
		loaded.counts[id]++
		loaded.mu.Unlock()
		if id == savedID {
			return decoded, nil
		}
		return schema.LoadSessionMeta(stateDir, id)
	})
	t.Cleanup(restore)
	if err := os.WriteFile(schema.SessionMetaPath(stateDir, savedID), []byte("{not json"), 0o600); err != nil {
		t.Fatalf("corrupt meta: %v", err)
	}

	thread, ok, err := pastThreadForRead(context.Background(), cfg, appwire.ThreadReadParams{Ref: "local:" + savedID, IncludeTurns: true})
	if err != nil || !ok {
		t.Fatalf("saved read with delegate journal: ok=%v err=%v", ok, err)
	}
	if thread.ID != savedID {
		t.Fatalf("read thread = %q, want %q", thread.ID, savedID)
	}
	if thread.Evener.Diagnostics == nil || len(thread.Evener.Diagnostics.Delegates) != 1 {
		t.Fatalf("delegate journal did not reach the read projection: %+v", thread.Evener.Diagnostics)
	}
	if got := loaded.Count(savedID); got != 1 {
		t.Fatalf("saved read decoded %s's meta %d times, want exactly 1: the summary, skill catalog, totals cut, and delegate-status root share one load (all loads: %v)", savedID, got, loaded.Snapshot())
	}
}

// seedPastDelegateJournal writes one delegate-created record for childID under
// rootID, the shape the activity scanner folds into a stable delegate row.
func seedPastDelegateJournal(t *testing.T, stateDir, rootID, childID string) {
	t.Helper()
	path := schema.SessionDelegateJournalPath(stateDir, rootID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	line := fmt.Sprintf("{\"version\":1}\n{\"events\":[{\"kind\":\"delegate_created\",\"seq\":1,\"delegate_id\":%q,\"created\":{\"descriptor\":{\"child_session_id\":%q,\"transcript_ref\":\"local:%s\",\"owner_session_id\":%q,\"task\":\"probe\",\"agent_type\":\"default\",\"tool_name_ceiling\":[\"communicate\"]}}}]}\n",
		childID, childID, childID, rootID)
	if err := os.WriteFile(path, []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The roots pass runs on the page that survives paging: a live-source row the
// page omits resolves nothing, so its retained meta.json is not decoded for a
// caller who never sees the row.
func TestListResolvesRootsOnlyForTheReturnedPage(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-slim-page-0000000000")
	base := time.Unix(1700000000, 0).UTC()
	const newerID = "02wMz5Txv1C3Hut0M8GCeC"
	const olderID = "02wMz5Txv1C3Hut0M8GCeD"
	seedPastJournal(t, stateDir, newerID, "", schema.SessionMeta{CreatedAt: base, UpdatedAt: base})
	seedPastJournal(t, stateDir, olderID, "", schema.SessionMeta{CreatedAt: base.Add(-time.Minute), UpdatedAt: base.Add(-time.Minute)})
	cfg := testWebConfig(t, hubcore.WebConfig{Past: newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))})
	sources := appsource.NewRegistry()
	sources.Add(&discoveryPageSource{scriptedAppSource: &scriptedAppSource{id: appwire.LocalSourceID}, rows: []appwire.Thread{
		discoveryRow(newerID, base.Unix(), base.Unix(), nil),
		discoveryRow(olderID, base.Add(-time.Minute).Unix(), base.Add(-time.Minute).Unix(), nil),
	}})
	loaded := recordPastMetaLoads(t)

	response, err := hubThreadListWithSourceTimeout(context.Background(), cfg, sources, appwire.ThreadListParams{Limit: 1}, time.Second)
	if err != nil {
		t.Fatalf("thread list: %v", err)
	}
	if len(response.Data) != 1 || response.Data[0].ID != newerID {
		t.Fatalf("page = %+v, want one row for %s", response.Data, newerID)
	}
	if got := loaded.Count(olderID); got != 0 {
		t.Fatalf("omitted row decoded its meta %d times, want 0 (all loads: %v)", got, loaded.Snapshot())
	}
	if got := loaded.Count(newerID); got == 0 {
		t.Fatalf("returned row resolved no roots from its meta (all loads: %v)", loaded)
	}
}
