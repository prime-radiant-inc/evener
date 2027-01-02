package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	agentsandbox "primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/rendezvous"
)

func TestHubArchiveSetAppWirePersistsSessionDecision(t *testing.T) {
	store := closeOnCleanup(t, hubcore.NewArchiveStore(filepath.Join(t.TempDir(), "archive.db")))
	var attentionPokes int
	web := NewWebServer(testWebConfig(t, hubcore.WebConfig{
		Archive:       store,
		PokeAttention: func() { attentionPokes++ },
	}))

	response, err := dispatchArchiveSet(t, web, appwire.ArchiveParams{
		Kind:     appwire.ArchiveTargetSession,
		ID:       "session-1",
		Archived: true,
	})
	if err != nil {
		t.Fatalf("dispatch archive set: %v", err)
	}
	if !response.OK {
		t.Fatalf("response = %+v, want success", response)
	}
	if attentionPokes != 1 {
		t.Fatalf("attention pokes = %d, want 1", attentionPokes)
	}
	decisions, err := store.Decisions()
	if err != nil {
		t.Fatal(err)
	}
	if !decisions[hubcore.ArchiveKey{Kind: "session", ID: "session-1"}] {
		t.Fatalf("session archive decision not persisted: %v", decisions)
	}
}

// An archive decision is durable before its navigation receipt is built. When
// the forced refresh exhausts its deadline, the mutation must report the
// committed decision and defer the receipt instead of failing: a 503 would
// invite a retry of a mutation that already applied.
func TestArchiveSetDefersNavigationReceiptWhenRefreshTimesOut(t *testing.T) {
	store := closeOnCleanup(t, hubcore.NewArchiveStore(filepath.Join(t.TempDir(), "archive.db")))
	var attentionPokes int
	cfg := testWebConfig(t, hubcore.WebConfig{
		Archive:       store,
		PokeAttention: func() { attentionPokes++ },
	})
	navigation := newChurningNavigationService(t)
	// Production wires this hook in hub_startup: the durable decision arms the
	// rebuild that publishes the deferred receipt.
	store.SetOnChange(func(hubcore.ArchiveKey) { navigation.Invalidate(navigationChangeHint{AllLoadedProjects: true}) })

	response, err := archiveSet(context.Background(), cfg, nil, navigation, appwire.ArchiveParams{
		Kind:     appwire.ArchiveTargetSession,
		ID:       "session-1",
		Archived: true,
	})
	if err != nil {
		t.Fatalf("archive of a persisted decision failed: %v", err)
	}
	if !response.OK {
		t.Fatalf("response = %+v, want OK for a persisted decision", response)
	}
	if !response.NavigationDeferred {
		t.Fatalf("response = %+v, want NavigationDeferred for a timed-out receipt", response)
	}
	assertDeferredNavigationReceipt(t, navigation, response.Navigation)
	wire, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(wire), `"navigationDeferred":true`) || strings.Contains(string(wire), `"generation_id":""`) {
		t.Fatalf("deferred response wire shape = %s, want the live generation and navigationDeferred", wire)
	}
	if attentionPokes != 1 {
		t.Fatalf("attention pokes = %d, want 1 for an applied decision", attentionPokes)
	}
	decisions, err := store.Decisions()
	if err != nil {
		t.Fatal(err)
	}
	if !decisions[hubcore.ArchiveKey{Kind: "session", ID: "session-1"}] {
		t.Fatalf("session archive decision not persisted: %v", decisions)
	}
}

// churningNavigationSource moves its revision on every capture, so a build
// restarts until its deadline. It reproduces a fleet whose source changes
// faster than a navigation build can commit.
type churningNavigationSource struct {
	*testNavigationSource
	passes int
}

func (s *churningNavigationSource) Capture(ctx context.Context, generation string, now time.Time) (navigationSourceSnapshot, error) {
	s.passes++
	s.changeTitle(fmt.Sprintf("churn %d", s.passes))
	return s.testNavigationSource.Capture(ctx, generation, now)
}

// newChurningNavigationService builds a navigation service whose source moves
// on every capture, so a forced build restarts until its deadline.
func newChurningNavigationService(t *testing.T) *NavigationService {
	t.Helper()
	source := &churningNavigationSource{testNavigationSource: newTestNavigationSource(time.Unix(1_700_000_000, 0).UTC())}
	return newTestNavigationService(t, source.testNavigationSource, func(cfg *navigationServiceConfig) {
		cfg.Source = source
		cfg.BuildTimeout = 20 * time.Millisecond
	})
}

// assertDeferredNavigationReceipt pins the shared deferred-receipt contract:
// the live generation with no targets, and the deferred flag set.
func assertDeferredNavigationReceipt(t *testing.T, navigation *NavigationService, mutation appwire.NavigationMutation) {
	t.Helper()
	if !mutation.Deferred {
		t.Fatalf("mutation = %+v, want a deferred receipt", mutation)
	}
	if got, want := mutation.GenerationID, navigation.Capability().GenerationID; got != want {
		t.Fatalf("deferred navigation generation = %q, want the live %q", got, want)
	}
	if len(mutation.Targets) != 0 {
		t.Fatalf("deferred navigation targets = %+v, want none", mutation.Targets)
	}
}

func TestHubArchiveSetAppWireValidatesAndUnarchivesProject(t *testing.T) {
	root := t.TempDir()
	projectDir := filepath.Join(root, "project")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	project, err := identifier.ResolveProject(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	store := closeOnCleanup(t, hubcore.NewArchiveStore(filepath.Join(root, "archive.db")))
	web := NewWebServer(testWebConfig(t, hubcore.WebConfig{
		Archive: store,
	}))
	params := appwire.ArchiveParams{
		Kind:       appwire.ArchiveTargetProject,
		ID:         project.ID,
		WorkingDir: project.CanonicalPath,
		Archived:   true,
	}
	if _, err := dispatchArchiveSet(t, web, params); err != nil {
		t.Fatalf("archive project: %v", err)
	}
	params.Archived = false
	if _, err := dispatchArchiveSet(t, web, params); err != nil {
		t.Fatalf("unarchive project: %v", err)
	}

	decisions, err := store.Decisions()
	if err != nil {
		t.Fatal(err)
	}
	if decisions[hubcore.ArchiveKey{Kind: "project", ID: project.ID}] {
		t.Fatalf("project decision remains archived: %v", decisions)
	}
}

func TestHubArchiveSetAppWireRejectsProjectPathMismatch(t *testing.T) {
	root := t.TempDir()
	projectDir := filepath.Join(root, "project")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	project, err := identifier.ResolveProject(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	web := NewWebServer(testWebConfig(t, hubcore.WebConfig{
		Archive: closeOnCleanup(t, hubcore.NewArchiveStore(filepath.Join(root, "archive.db"))),
	}))

	_, err = dispatchArchiveSet(t, web, appwire.ArchiveParams{
		Kind:       appwire.ArchiveTargetProject,
		ID:         project.ID,
		WorkingDir: filepath.Join(root, "different"),
		Archived:   true,
	})
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) {
		t.Fatalf("error = %v, want AppWire error", err)
	}
	if wireErr.Code != appwire.CodeInvalidParams {
		t.Fatalf("error code = %d, want %d (%v)", wireErr.Code, appwire.CodeInvalidParams, wireErr)
	}
}

func dispatchArchiveSet(t *testing.T, web *WebServer, params appwire.ArchiveParams) (appwire.ArchiveResponse, error) {
	t.Helper()
	return dispatchAppwire[appwire.ArchiveResponse](context.Background(), t, web.appRPC.Router(), appwire.MethodEvenerArchiveSet, params)
}

// idleTimeoutRecordingDaemon runs one fixture daemon that records every
// evener/daemon/idle-timeout/set request it receives, answering with the
// resident lifecycle, or refusing the change when fail is set.
func idleTimeoutRecordingDaemon(t *testing.T, entry *rendezvous.Entry, fail bool) *idleTimeoutRecorder {
	t.Helper()
	return idleTimeoutFixtureDaemon(t, entry, func(appwire.DaemonIdleTimeoutSetParams) (appwire.DaemonIdleTimeoutSetResponse, error) {
		if fail {
			return appwire.DaemonIdleTimeoutSetResponse{}, appwire.Unavailable("fixture refuses the deadline change")
		}
		return appwire.DaemonIdleTimeoutSetResponse{Lifecycle: *residentLifecycleForTest()}, nil
	})
}

// idleTimeoutRecorder collects the requests one fixture daemon has answered.
// Handler writes and test reads both go through its lock: concurrent
// connections make an unlocked read of the collected slice a data race even
// when the dispatch's own roundtrip looks synchronized.
type idleTimeoutRecorder struct {
	mu  sync.Mutex
	got []appwire.DaemonIdleTimeoutSetParams
}

func (r *idleTimeoutRecorder) record(params appwire.DaemonIdleTimeoutSetParams) {
	r.mu.Lock()
	r.got = append(r.got, params)
	r.mu.Unlock()
}

// recorded returns a copy of every recorded request under the lock.
func (r *idleTimeoutRecorder) recorded() []appwire.DaemonIdleTimeoutSetParams {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]appwire.DaemonIdleTimeoutSetParams(nil), r.got...)
}

// idleTimeoutFixtureDaemon runs one fixture daemon serving
// evener/daemon/idle-timeout/set through handle, recording every request it
// receives, and points entry at the fixture's endpoint.
func idleTimeoutFixtureDaemon(t *testing.T, entry *rendezvous.Entry, handle func(params appwire.DaemonIdleTimeoutSetParams) (appwire.DaemonIdleTimeoutSetResponse, error)) *idleTimeoutRecorder {
	t.Helper()
	rec := &idleTimeoutRecorder{}
	daemon := appserver.NewServer(appserver.ServerConfig{ServerName: "daemon", SourceID: "local"})
	appserver.HandleTyped(daemon.Router(), appwire.MethodEvenerDaemonIdleTimeoutSet, func(_ context.Context, params appwire.DaemonIdleTimeoutSetParams) (appwire.DaemonIdleTimeoutSetResponse, error) {
		rec.record(params)
		return handle(params)
	})
	daemonHTTP := httptest.NewServer(http.HandlerFunc(daemon.ServeWebSocket))
	t.Cleanup(daemonHTTP.Close)
	entry.Endpoint = "ws" + daemonHTTP.URL[len("http"):]
	return rec
}

// archiveTestHub builds a hub over resident roster entries and returns the
// server pair plus the archive store, mirroring the daemon-action fixtures.
func archiveTestHub(t *testing.T, entries ...rendezvous.Entry) (*httptest.Server, *WebServer, *hubcore.ArchiveStore) {
	t.Helper()
	return archiveTestHubOver(t, hubcore.WebConfig{DaemonIdleTimeout: 5 * time.Minute}, entries...)
}

// archiveTestHubOver is archiveTestHub with the rest of the Hub's configuration
// varying per test. Every probe reports its entry's session as idle.
func archiveTestHubOver(t *testing.T, cfg hubcore.WebConfig, entries ...rendezvous.Entry) (*httptest.Server, *WebServer, *hubcore.ArchiveStore) {
	t.Helper()
	cfg.RunDir = t.TempDir()
	for _, entry := range entries {
		writeRendezvous(t, cfg.RunDir, entry)
	}
	prober := forceStopProberFunc(func(e rendezvous.Entry) hubcore.ProbeResult {
		return hubcore.ProbeResult{OK: true, SessionID: e.SessionID, Status: appwire.ThreadStatusIdle}
	})
	cfg.Roster = hubcore.NewRoster(cfg.RunDir, prober).SetProcessAlive(func(int) bool { return true })
	cfg.Roster.Refresh()
	cfg.Archive = closeOnCleanup(t, hubcore.NewArchiveStore(filepath.Join(t.TempDir(), "archive.db")))
	hub, web := newHubRPCTestServerWithWeb(t, testWebConfig(t, cfg))
	t.Cleanup(hub.Close)
	return hub, web, cfg.Archive
}

func assertSessionArchived(t *testing.T, archive *hubcore.ArchiveStore, sessionID string, archived bool) {
	t.Helper()
	decisions, err := archive.Decisions()
	if err != nil {
		t.Fatal(err)
	}
	if decisions[hubcore.ArchiveKey{Kind: "session", ID: sessionID}] != archived {
		t.Fatalf("session %s archive decision = %v, want archived=%v", sessionID, decisions, archived)
	}
}

// TestArchiveSetRetargetsResidentDaemonIdleDeadline proves an explicit session
// archive decision reaches the session's resident daemon: archiving shortens
// its automatic idle-retirement deadline to the archived-session constant and
// unarchiving restores the Hub's configured timeout. The forwarded identity is
// the exact ownership fingerprint, so a replacement daemon refuses it.
func TestArchiveSetRetargetsResidentDaemonIdleDeadline(t *testing.T) {
	entry := residentEntryForTest(t, 4501)
	rec := idleTimeoutRecordingDaemon(t, &entry, false)
	_, web, archive := archiveTestHub(t, entry)

	if _, err := dispatchArchiveSet(t, web, appwire.ArchiveParams{
		Kind: appwire.ArchiveTargetSession, ID: entry.SessionID, Archived: true,
	}); err != nil {
		t.Fatalf("archive session: %v", err)
	}
	assertSessionArchived(t, archive, entry.SessionID, true)
	got := rec.recorded()
	if len(got) != 1 {
		t.Fatalf("resident daemon received %d idle-timeout sets, want 1", len(got))
	}
	if set := got[0]; set.TimeoutMillis != 60000 {
		t.Fatalf("archive TimeoutMillis = %d, want 60000", set.TimeoutMillis)
	} else if set.Identity.Generation != rendezvous.OwnershipFingerprint(entry) {
		t.Fatalf("forwarded identity generation = %q, want the exact ownership fingerprint", set.Identity.Generation)
	}

	if _, err := dispatchArchiveSet(t, web, appwire.ArchiveParams{
		Kind: appwire.ArchiveTargetSession, ID: entry.SessionID, Archived: false,
	}); err != nil {
		t.Fatalf("unarchive session: %v", err)
	}
	assertSessionArchived(t, archive, entry.SessionID, false)
	got = rec.recorded()
	if len(got) != 2 {
		t.Fatalf("resident daemon received %d idle-timeout sets after unarchive, want 2", len(got))
	}
	if set := got[1]; set.TimeoutMillis != (5 * time.Minute).Milliseconds() {
		t.Fatalf("unarchive TimeoutMillis = %d, want the configured 300000", set.TimeoutMillis)
	}
}

// TestArchiveSetNeverLengthensShorterConfiguredDeadline proves the archived
// deadline is an upper bound, never an extension: a Hub configured with a
// sub-minute daemon idle timeout archives to that shorter timeout, not to the
// one-minute constant.
func TestArchiveSetNeverLengthensShorterConfiguredDeadline(t *testing.T) {
	entry := residentEntryForTest(t, 4507)
	rec := idleTimeoutRecordingDaemon(t, &entry, false)
	_, web, archive := archiveTestHubOver(t, hubcore.WebConfig{DaemonIdleTimeout: 30 * time.Second}, entry)

	for i, archived := range []bool{true, false} {
		if _, err := dispatchArchiveSet(t, web, appwire.ArchiveParams{
			Kind: appwire.ArchiveTargetSession, ID: entry.SessionID, Archived: archived,
		}); err != nil {
			t.Fatal(err)
		}
		assertSessionArchived(t, archive, entry.SessionID, archived)
		got := rec.recorded()
		if len(got) != i+1 || got[i].TimeoutMillis != (30*time.Second).Milliseconds() {
			t.Fatalf("daemon received %+v, want unchanged 30s timeout", got)
		}
		if got[i].Archived != archived {
			t.Fatalf("daemon received %+v, want archived=%t", got[i], archived)
		}
	}
}

func TestHubDoesNotExposeDaemonArchivePolicy(t *testing.T) {
	entry := residentEntryForTest(t, 4507)
	rec := idleTimeoutRecordingDaemon(t, &entry, false)
	_, web, _ := archiveTestHub(t, entry)
	_, err := dispatchAppwire[appwire.DaemonIdleTimeoutSetResponse](t.Context(), t, web.appRPC.Router(), appwire.MethodEvenerDaemonIdleTimeoutSet, appwire.DaemonIdleTimeoutSetParams{
		Identity: daemonIdentity(entry), TimeoutMillis: 1, Archived: true,
	})
	requireWireError(t, err, appwire.CodeMethodNotFound)
	if got := rec.recorded(); len(got) != 0 {
		t.Fatalf("daemon received client policy %+v", got)
	}
}

// TestArchiveSetWithoutResidentDaemonPersistsDecision proves the nudge is
// best-effort: a session with no resident daemon archives fine, because the
// common archived session has nothing running to retarget.
func TestArchiveSetWithoutResidentDaemonPersistsDecision(t *testing.T) {
	archive := closeOnCleanup(t, hubcore.NewArchiveStore(filepath.Join(t.TempDir(), "archive.db")))
	hub, web := newHubRPCTestServerWithWeb(t, testWebConfig(t, hubcore.WebConfig{
		Archive:           archive,
		DaemonIdleTimeout: time.Hour,
	}))
	t.Cleanup(hub.Close)
	sessionID := hubtest.SessionID(t)

	if _, err := dispatchArchiveSet(t, web, appwire.ArchiveParams{
		Kind: appwire.ArchiveTargetSession, ID: sessionID, Archived: true,
	}); err != nil {
		t.Fatalf("archive session with no resident daemon: %v", err)
	}
	assertSessionArchived(t, archive, sessionID, true)
}

// Archiving a session removes its scratch tree, through the reconcile the
// archive kicks; unarchiving removes nothing.
func TestArchiveSetRemovesTheSessionsScratchTree(t *testing.T) {
	tmp := testfs.CanonicalTempDir(t)
	t.Setenv("TMPDIR", tmp)
	archive := closeOnCleanup(t, hubcore.NewArchiveStore(filepath.Join(t.TempDir(), "archive.db")))
	sessionID := hubtest.SessionID(t)
	projects := t.TempDir()
	project, err := identifier.ResolveProject(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeSessionUpdatedAt(t, filepath.Join(projects, project.ID), sessionID, project.CanonicalPath, time.Now())
	past := newRebuiltPastIndex(t, filepath.Join(projects, "*"))
	cfg := testWebConfig(t, hubcore.WebConfig{Archive: archive, Past: past})
	cfg.ScratchReconcile = func() { reconcileArchivedScratch(t.Context(), cfg.Past, cfg.Archive, cfg.Roster, time.Now()) }
	web := NewWebServer(cfg)

	tree := mintEndedScratchTree(t, sessionID, "CHILD1")
	if _, err := dispatchArchiveSet(t, web, appwire.ArchiveParams{
		Kind: appwire.ArchiveTargetSession, ID: sessionID, Archived: false,
	}); err != nil {
		t.Fatalf("unarchive: %v", err)
	}
	if _, err := os.Stat(tree); err != nil {
		t.Fatalf("unarchiving removed the scratch tree: %v", err)
	}

	if _, err := dispatchArchiveSet(t, web, appwire.ArchiveParams{
		Kind: appwire.ArchiveTargetSession, ID: "local:" + sessionID, Archived: true,
	}); err != nil {
		t.Fatalf("archive: %v", err)
	}
	if _, err := os.Lstat(tree); !os.IsNotExist(err) {
		t.Errorf("archiving left the session's scratch tree %s: %v", tree, err)
	}
}

// The reconcile removes the scratch of every session the rail files as
// archived, by any rule: an explicit decision, age, or an archived project.
// A recent session, an explicitly unarchived old one, and a live archived one
// keep theirs, as does one the hub does not know. An older scratch tree follows
// the same rules.
func TestReconcileArchivedScratchFollowsEveryArchiveRule(t *testing.T) {
	for layout, mint := range map[string]func(t *testing.T, id string) string{
		"current": func(t *testing.T, id string) string { return mintEndedScratchTree(t, id, "CHILD1") },
		"older": func(t *testing.T, id string) string {
			tree := filepath.Join(os.TempDir(), "evener-scratch-"+id)
			if err := os.MkdirAll(filepath.Join(tree, "CHILD1"), 0o700); err != nil {
				t.Fatal(err)
			}
			return tree
		},
	} {
		t.Run(layout, func(t *testing.T) { testReconcileFollowsEveryArchiveRule(t, mint) })
	}
}

func testReconcileFollowsEveryArchiveRule(t *testing.T, mint func(t *testing.T, id string) string) {
	t.Helper()
	tmp := testfs.CanonicalTempDir(t)
	t.Setenv("TMPDIR", tmp)
	root := t.TempDir()
	projectDir := filepath.Join(root, "project")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	project, err := identifier.ResolveProject(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	otherDir := filepath.Join(root, "other")
	if err := os.MkdirAll(otherDir, 0o755); err != nil {
		t.Fatal(err)
	}
	other, err := identifier.ResolveProject(otherDir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	old := now.Add(-30 * 24 * time.Hour)
	type session struct {
		project     identifier.Project
		updated     time.Time
		decision    *bool
		live, keeps bool
		unknown     bool
	}
	sessions := map[string]session{
		"recent":              {project: project, updated: now, keeps: true},
		"explicitly archived": {project: project, updated: now, decision: new(true)},
		"aged out":            {project: project, updated: old},
		"unarchived old":      {project: project, updated: old, decision: new(false), keeps: true},
		"archived project":    {project: other, updated: now},
		"live and archived":   {project: project, updated: now, decision: new(true), live: true, keeps: true},
		"unknown to the hub":  {decision: new(true), unknown: true, keeps: true},
	}
	archive := closeOnCleanup(t, hubcore.NewArchiveStore(filepath.Join(t.TempDir(), "archive.db")))
	if err := archive.Set("", "project", other.ID, true, now); err != nil {
		t.Fatal(err)
	}
	trees := map[string]string{}
	ids := map[string]string{}
	runDir := t.TempDir()
	for name, s := range sessions {
		id := hubtest.SessionID(t)
		ids[name] = id
		if !s.unknown {
			stateDir := filepath.Join(root, "projects", s.project.ID)
			writeSessionUpdatedAt(t, stateDir, id, s.project.CanonicalPath, s.updated)
		}
		if s.decision != nil {
			if err := archive.Set("", "session", id, *s.decision, now); err != nil {
				t.Fatal(err)
			}
		}
		if s.live {
			daemon := startAliasRecoveryDaemon(t, id, id)
			writeRendezvous(t, runDir, daemon.entry)
		}
		trees[name] = mint(t, id)
	}
	past := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	roster := hubcore.NewRoster(runDir, &hubcore.StatusProber{})
	roster.Refresh()
	if _, ok := roster.Find(ids["live and archived"]); !ok {
		t.Fatal("the live session was not confirmed into the roster")
	}

	reconcileArchivedScratch(t.Context(), past, archive, roster, now)

	for name, s := range sessions {
		_, err := os.Lstat(trees[name])
		if s.keeps && err != nil {
			t.Errorf("%s: the reconcile removed the scratch tree: %v", name, err)
		}
		if !s.keeps && !os.IsNotExist(err) {
			t.Errorf("%s: the reconcile left the scratch tree %s: %v", name, trees[name], err)
		}
	}
}

// An archive, of a session or a project, removes nothing on the request path:
// it kicks the reconcile, which also skips a session whose daemon still runs.
// Unarchiving kicks nothing.
func TestArchiveSetKicksTheScratchReconcile(t *testing.T) {
	workingDir := t.TempDir()
	project, err := identifier.ResolveProject(workingDir)
	if err != nil {
		t.Fatal(err)
	}
	kicks := 0
	web := NewWebServer(testWebConfig(t, hubcore.WebConfig{
		Archive:          closeOnCleanup(t, hubcore.NewArchiveStore(filepath.Join(t.TempDir(), "archive.db"))),
		ScratchReconcile: func() { kicks++ },
	}))
	sessionID := hubtest.SessionID(t)
	for _, archived := range []bool{false, true} {
		if _, err := dispatchArchiveSet(t, web, appwire.ArchiveParams{
			Kind: appwire.ArchiveTargetProject, ID: project.ID, WorkingDir: workingDir, Archived: archived,
		}); err != nil {
			t.Fatalf("archive project (archived=%t): %v", archived, err)
		}
		if _, err := dispatchArchiveSet(t, web, appwire.ArchiveParams{
			Kind: appwire.ArchiveTargetSession, ID: sessionID, Archived: archived,
		}); err != nil {
			t.Fatalf("archive session (archived=%t): %v", archived, err)
		}
	}
	if kicks != 2 {
		t.Errorf("reconcile kicks = %d, want 2 (the two archives, not the unarchives)", kicks)
	}
}

// A daemon started with its own TMPDIR keeps its scratch where the hub's temp
// dir does not reach; the meta records that dir, and the reconcile looks there.
func TestReconcileFindsAnArchivedTreeInTheDaemonsTempDir(t *testing.T) {
	hubTmp := testfs.CanonicalTempDir(t)
	daemonTmp := testfs.CanonicalTempDir(t)
	sessionID := hubtest.SessionID(t)
	projects := t.TempDir()
	project, err := identifier.ResolveProject(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	meta := schema.SessionMeta{ID: sessionID, CreatedAt: time.Now(), UpdatedAt: time.Now(),
		EnvInfo: schema.EnvironmentInfo{WorkingDir: project.CanonicalPath}, ScratchTempDir: daemonTmp}
	if err := schema.SaveSessionMeta(filepath.Join(projects, project.ID), meta); err != nil {
		t.Fatal(err)
	}
	past := newRebuiltPastIndex(t, filepath.Join(projects, "*"))
	archive := closeOnCleanup(t, hubcore.NewArchiveStore(filepath.Join(t.TempDir(), "archive.db")))
	if err := archive.Set("", "session", sessionID, true, time.Now()); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", daemonTmp)
	tree := mintEndedScratchTree(t, sessionID)
	t.Setenv("TMPDIR", hubTmp)

	reconcileArchivedScratch(t.Context(), past, archive, nil, time.Now())

	if _, err := os.Lstat(tree); !os.IsNotExist(err) {
		t.Errorf("the reconcile left the archived tree %s in the daemon's temp dir: %v", tree, err)
	}
}

// A sandboxed session can keep its scratch in a world temp base instead of the
// temp dir. The reconcile looks in every one, whatever the meta recorded.
func TestReconcileFindsAnArchivedTreeInAFallbackBase(t *testing.T) {
	hubTmp, fallback := testfs.CanonicalTempDir(t), testfs.CanonicalTempDir(t)
	if err := os.Chmod(fallback, 0o777|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	sessionID := hubtest.SessionID(t)
	projects := t.TempDir()
	project, err := identifier.ResolveProject(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeSessionUpdatedAt(t, filepath.Join(projects, project.ID), sessionID, project.CanonicalPath, time.Now())
	past := newRebuiltPastIndex(t, filepath.Join(projects, "*"))
	archive := closeOnCleanup(t, hubcore.NewArchiveStore(filepath.Join(t.TempDir(), "archive.db")))
	if err := archive.Set("", "session", sessionID, true, time.Now()); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", fallback)
	tree := mintEndedScratchTree(t, sessionID, "CHILD1")
	t.Setenv("TMPDIR", hubTmp)
	t.Cleanup(agentsandbox.SetWorldTempBasesForTesting([]string{fallback}))

	reconcileArchivedScratch(t.Context(), past, archive, nil, time.Now())

	if _, err := os.Lstat(tree); !os.IsNotExist(err) {
		t.Errorf("the reconcile left the archived tree %s in a fallback base: %v", tree, err)
	}
}

// The reconciler's own goroutine serves a kick: an archived session's tree
// goes once Run picks the kick up.
func TestScratchReconcilerRunServesAKick(t *testing.T) {
	tmp := testfs.CanonicalTempDir(t)
	t.Setenv("TMPDIR", tmp)
	sessionID := hubtest.SessionID(t)
	projects := t.TempDir()
	project, err := identifier.ResolveProject(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeSessionUpdatedAt(t, filepath.Join(projects, project.ID), sessionID, project.CanonicalPath, time.Now())
	past := newRebuiltPastIndex(t, filepath.Join(projects, "*"))
	archive := closeOnCleanup(t, hubcore.NewArchiveStore(filepath.Join(t.TempDir(), "archive.db")))
	if err := archive.Set("", "session", sessionID, true, time.Now()); err != nil {
		t.Fatal(err)
	}
	tree := mintEndedScratchTree(t, sessionID)
	reconciler := newScratchReconciler(past, archive, nil)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); reconciler.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })

	reconciler.Kick()
	testwait.Until(t, "the kicked reconcile to remove the archived session's scratch tree", func() bool {
		_, err := os.Lstat(tree)
		return os.IsNotExist(err)
	})
}

// A session archived while its daemon was still running keeps its scratch
// until that daemon exits; the roster seeing it go is what removes the tree.
// A daemon whose session is not archived leaves its scratch alone.
func TestDaemonExitRemovesOnlyAnArchivedSessionsScratchTree(t *testing.T) {
	for _, archived := range []bool{true, false} {
		t.Run(fmt.Sprintf("archived=%t", archived), func(t *testing.T) {
			tmp := testfs.CanonicalTempDir(t)
			t.Setenv("TMPDIR", tmp)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			sessionID := hubtest.SessionID(t)
			daemon := startAliasRecoveryDaemon(t, sessionID, sessionID)
			runDir := t.TempDir()
			writeRendezvous(t, runDir, daemon.entry)
			roster := hubcore.NewRoster(runDir, &hubcore.StatusProber{})
			roster.Refresh()
			if _, ok := roster.Find(sessionID); !ok {
				t.Fatalf("the daemon %q was not confirmed into the roster", sessionID)
			}
			archive := closeOnCleanup(t, hubcore.NewArchiveStore(filepath.Join(t.TempDir(), "archive.db")))
			if err := archive.Set("", "session", sessionID, archived, time.Now()); err != nil {
				t.Fatal(err)
			}
			projects := t.TempDir()
			project, err := identifier.ResolveProject(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			writeSessionUpdatedAt(t, filepath.Join(projects, project.ID), sessionID, project.CanonicalPath, time.Now())
			past := closeOnCleanup(t, hubcore.NewPastIndex(filepath.Join(projects, "*")))
			if _, err := past.Rebuild(); err != nil {
				t.Fatal(err)
			}
			cfg := hubcore.WebConfig{Roster: roster, Archive: archive, Past: past}
			cfg.ScratchReconcile = func() { reconcileArchivedScratch(t.Context(), cfg.Past, cfg.Archive, cfg.Roster, time.Now()) }
			newHubSourceRegistry(cfg)
			tree := mintEndedScratchTree(t, sessionID, "CHILD1")

			if err := daemon.Kill(); err != nil {
				t.Fatal(err)
			}
			if err := daemon.Wait(ctx); err != nil {
				t.Fatal(err)
			}
			roster.Refresh()

			_, statErr := os.Lstat(tree)
			if archived && !os.IsNotExist(statErr) {
				t.Errorf("the archived session's daemon exited and its scratch tree %s stayed: %v", tree, statErr)
			}
			if !archived && statErr != nil {
				t.Errorf("an unarchived session's daemon exit removed its scratch tree: %v", statErr)
			}
		})
	}
}

// TestArchiveSetSkipsIdleTimeoutForOlderProtocolDaemon proves the nudge never
// reaches a peer that cannot speak the current protocol: an older daemon keeps
// its configured deadline and the archive decision still persists.
func TestArchiveSetSkipsIdleTimeoutForOlderProtocolDaemon(t *testing.T) {
	entry := residentEntryForTest(t, 4502)
	entry.Protocol = "evener-appwire-v3"
	rec := idleTimeoutRecordingDaemon(t, &entry, false)
	_, web, archive := archiveTestHub(t, entry)

	if _, err := dispatchArchiveSet(t, web, appwire.ArchiveParams{
		Kind: appwire.ArchiveTargetSession, ID: entry.SessionID, Archived: true,
	}); err != nil {
		t.Fatalf("archive session: %v", err)
	}
	assertSessionArchived(t, archive, entry.SessionID, true)
	if got := rec.recorded(); len(got) != 0 {
		t.Fatalf("older-protocol daemon received %d idle-timeout sets, want 0", len(got))
	}
}

// The row of a cleared conversation keeps the ID of the session that opened it,
// so a decision on that ID is about the daemon that serves the conversation now,
// whether it lived through the clear or was started since. One on the session
// that daemon serves reaches it too. No other conversation's daemon hears of it.
func TestArchiveSetRetargetsTheDaemonOfAClearedConversation(t *testing.T) {
	for name, tc := range map[string]struct{ resumed, onReplacement bool }{
		"cleared while served":   {},
		"resumed since":          {resumed: true},
		"on the current session": {resumed: true, onReplacement: true},
	} {
		t.Run(name, func(t *testing.T) {
			entry := residentEntryForTest(t, 4512)
			decided := entry.SessionID
			entry.SessionID = hubtest.SessionID(t)
			if tc.resumed {
				entry.ThreadID = entry.SessionID
			}
			if tc.onReplacement {
				decided = entry.SessionID
			}
			rec := idleTimeoutRecordingDaemon(t, &entry, false)
			other := residentEntryForTest(t, 4513)
			otherRec := idleTimeoutRecordingDaemon(t, &other, false)
			_, web, archive := archiveTestHub(t, entry, other)

			for sets, want := range []struct {
				archived bool
				timeout  time.Duration
			}{{true, time.Minute}, {false, 5 * time.Minute}} {
				if _, err := dispatchArchiveSet(t, web, appwire.ArchiveParams{
					Kind: appwire.ArchiveTargetSession, ID: decided, Archived: want.archived,
				}); err != nil {
					t.Fatalf("archive=%t: %v", want.archived, err)
				}
				assertSessionArchived(t, archive, decided, want.archived)
				got := rec.recorded()
				if len(got) != sets+1 {
					t.Fatalf("archive=%t: the conversation's daemon received %d idle-timeout sets, want %d", want.archived, len(got), sets+1)
				}
				if set := got[sets]; set.TimeoutMillis != want.timeout.Milliseconds() || set.Identity.Generation != rendezvous.OwnershipFingerprint(entry) {
					t.Fatalf("archive=%t: the conversation's daemon received %+v, want %v for its own identity", want.archived, set, want.timeout)
				}
			}
			if got := otherRec.recorded(); len(got) != 0 {
				t.Fatalf("another conversation's daemon received %d idle-timeout sets", len(got))
			}
		})
	}
}

// A daemon of a session that was replaced can still be ending, alone or beside
// the one that serves the conversation now. A decision on the conversation is not
// about it; one on the session it serves is.
func TestArchiveSetTellsAConversationsDaemonsApart(t *testing.T) {
	// Sessions are numbered in the order they answered for the conversation. The
	// first opened it, the last answers now.
	const opened, replaced, current = 0, 1, 3
	for name, tc := range map[string]struct {
		daemons []int
		decided int
		reached []int
	}{
		"the opened session's daemon alone":       {daemons: []int{opened}, decided: opened},
		"the opened session's daemon and today's": {daemons: []int{opened, current}, decided: opened, reached: []int{current}},
		"a replaced session's daemon and today's": {daemons: []int{replaced, current}, decided: opened, reached: []int{current}},
		"a decision on the current session":       {daemons: []int{opened, current}, decided: current, reached: []int{current}},
		"a decision on a replaced session":        {daemons: []int{replaced, current}, decided: replaced, reached: []int{replaced}},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, _, _, sessions := threeTimesClearedFixture(t)
			cfg.DaemonIdleTimeout = time.Hour
			var entries []rendezvous.Entry
			recorders := map[int]*idleTimeoutRecorder{}
			for _, session := range tc.daemons {
				entry := residentEntryForTest(t, 4520+session)
				entry.ThreadID, entry.SessionID, entry.WorkspaceRef = sessions[session], sessions[session], localAppRef(sessions[opened])
				recorders[session] = idleTimeoutRecordingDaemon(t, &entry, false)
				entries = append(entries, entry)
			}
			_, web, _ := archiveTestHubOver(t, cfg, entries...)

			if _, err := dispatchArchiveSet(t, web, appwire.ArchiveParams{
				Kind: appwire.ArchiveTargetSession, ID: sessions[tc.decided], Archived: true,
			}); err != nil {
				t.Fatal(err)
			}
			var reached []int
			for _, session := range tc.daemons {
				if len(recorders[session].recorded()) != 0 {
					reached = append(reached, session)
				}
			}
			if !slices.Equal(reached, tc.reached) {
				t.Errorf("the decision reached the daemons of sessions %v, want %v", reached, tc.reached)
			}
		})
	}
}

// TestArchiveSetProjectDecisionNeverTouchesDaemons proves a project archive
// decision, which covers many sessions, never retargets a resident daemon:
// shortening is the session decision's behavior alone.
func TestArchiveSetProjectDecisionNeverTouchesDaemons(t *testing.T) {
	entry := residentEntryForTest(t, 4503)
	rec := idleTimeoutRecordingDaemon(t, &entry, false)
	_, web, archive := archiveTestHub(t, entry)
	project, err := identifier.ResolveProject(entry.WorkingDir)
	if err != nil {
		t.Fatalf("resolve project: %v", err)
	}

	if _, err := dispatchArchiveSet(t, web, appwire.ArchiveParams{
		Kind: appwire.ArchiveTargetProject, ID: project.ID, WorkingDir: entry.WorkingDir, Archived: true,
	}); err != nil {
		t.Fatalf("archive project: %v", err)
	}
	decisions, err := archive.Decisions()
	if err != nil {
		t.Fatal(err)
	}
	if !decisions[hubcore.ArchiveKey{Kind: "project", ID: project.ID}] {
		t.Fatalf("project archive decision not persisted: %v", decisions)
	}
	if got := rec.recorded(); len(got) != 0 {
		t.Fatalf("project archive retargeted a daemon %d times, want 0", len(got))
	}
}

// TestArchiveSetPersistsWhenIdleTimeoutNudgeFails proves the daemon nudge is
// subordinate to the decision: a daemon that refuses (or a peer lost mid-race)
// never fails the archive response or the persisted decision.
func TestArchiveSetPersistsWhenIdleTimeoutNudgeFails(t *testing.T) {
	entry := residentEntryForTest(t, 4504)
	idleTimeoutRecordingDaemon(t, &entry, true)
	_, web, archive := archiveTestHub(t, entry)

	if _, err := dispatchArchiveSet(t, web, appwire.ArchiveParams{
		Kind: appwire.ArchiveTargetSession, ID: entry.SessionID, Archived: true,
	}); err != nil {
		t.Fatalf("archive session over a refusing daemon: %v", err)
	}
	assertSessionArchived(t, archive, entry.SessionID, true)
}

// TestArchiveSetBoundedWhenDaemonNudgeWedges proves the best-effort nudge is
// time-bounded: a daemon that accepts the connection but never answers cannot
// hang the archive response, and the decision still persists once the bound
// expires.
func TestArchiveSetBoundedWhenDaemonNudgeWedges(t *testing.T) {
	orig := archivedDaemonNudgeTimeout
	archivedDaemonNudgeTimeout = 100 * time.Millisecond
	t.Cleanup(func() { archivedDaemonNudgeTimeout = orig })

	entry := residentEntryForTest(t, 4505)
	released := make(chan struct{})
	t.Cleanup(func() { close(released) })
	daemon := appserver.NewServer(appserver.ServerConfig{ServerName: "daemon", SourceID: "local"})
	appserver.HandleTyped(daemon.Router(), appwire.MethodEvenerDaemonIdleTimeoutSet, func(context.Context, appwire.DaemonIdleTimeoutSetParams) (appwire.DaemonIdleTimeoutSetResponse, error) {
		<-released
		return appwire.DaemonIdleTimeoutSetResponse{}, nil
	})
	daemonHTTP := httptest.NewServer(http.HandlerFunc(daemon.ServeWebSocket))
	t.Cleanup(daemonHTTP.Close)
	entry.Endpoint = "ws" + daemonHTTP.URL[len("http"):]
	_, web, archive := archiveTestHub(t, entry)

	type archiveOutcome struct {
		resp appwire.ArchiveResponse
		err  error
	}
	done := make(chan archiveOutcome, 1)
	go func() {
		raw, err := json.Marshal(appwire.ArchiveParams{Kind: appwire.ArchiveTargetSession, ID: entry.SessionID, Archived: true})
		if err != nil {
			done <- archiveOutcome{err: err}
			return
		}
		result, err := web.appRPC.Router().Dispatch(context.Background(), appwire.Request{
			ID:     appwire.NewIntID(1),
			Method: appwire.MethodEvenerArchiveSet,
			Params: raw,
		})
		resp, _ := result.(appwire.ArchiveResponse)
		done <- archiveOutcome{resp: resp, err: err}
	}()
	select {
	case out := <-done:
		if out.err != nil {
			t.Fatalf("archive session: %v", out.err)
		}
		if !out.resp.OK {
			t.Fatalf("archive response = %+v, want OK", out.resp)
		}
	case <-time.After(3 * time.Second): // TRIPWIRE: the bound is 100ms; a wedge past 3s means the nudge is unbounded.
		t.Fatal("archive response wedged behind the unresponsive daemon nudge")
	}
	assertSessionArchived(t, archive, entry.SessionID, true)
}

// TestArchiveSetSerializesConcurrentDecisions proves the durable decision and
// its daemon nudge are serialized per session: two connections racing archive
// and unarchive land their nudges in the order the decisions persisted, so the
// last durable decision is also the last deadline the daemon applied.
func TestArchiveSetSerializesConcurrentDecisions(t *testing.T) {
	entry := residentEntryForTest(t, 4506)
	entered := make(chan appwire.DaemonIdleTimeoutSetParams, 1)
	releaseFirst := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
	t.Cleanup(release)
	rec := idleTimeoutFixtureDaemon(t, &entry, func(params appwire.DaemonIdleTimeoutSetParams) (appwire.DaemonIdleTimeoutSetResponse, error) {
		// The first request parks until released; later ones answer at once.
		select {
		case entered <- params:
			<-releaseFirst
		default:
		}
		return appwire.DaemonIdleTimeoutSetResponse{Lifecycle: *residentLifecycleForTest()}, nil
	})
	_, web, archive := archiveTestHub(t, entry)
	dispatch := func(params appwire.ArchiveParams) (appwire.ArchiveResponse, error) {
		raw, err := json.Marshal(params)
		if err != nil {
			return appwire.ArchiveResponse{}, err
		}
		result, err := web.appRPC.Router().Dispatch(context.Background(), appwire.Request{
			ID:     appwire.NewIntID(1),
			Method: appwire.MethodEvenerArchiveSet,
			Params: raw,
		})
		if err != nil {
			return appwire.ArchiveResponse{}, err
		}
		resp, _ := result.(appwire.ArchiveResponse)
		return resp, nil
	}

	type outcome struct {
		resp appwire.ArchiveResponse
		err  error
	}
	archiveDone := make(chan outcome, 1)
	go func() {
		resp, err := dispatch(appwire.ArchiveParams{Kind: appwire.ArchiveTargetSession, ID: entry.SessionID, Archived: true})
		archiveDone <- outcome{resp: resp, err: err}
	}()
	// The archive decision has persisted and its nudge is parked in the daemon.
	if parked := <-entered; parked.TimeoutMillis != 60000 {
		t.Fatalf("first nudge = %d ms, want the archived 60000", parked.TimeoutMillis)
	}
	unarchiveDone := make(chan outcome, 1)
	go func() {
		resp, err := dispatch(appwire.ArchiveParams{Kind: appwire.ArchiveTargetSession, ID: entry.SessionID, Archived: false})
		unarchiveDone <- outcome{resp: resp, err: err}
	}()
	select {
	case <-unarchiveDone:
		t.Fatal("unarchive completed while the archive decision still held the session")
	case <-time.After(200 * time.Millisecond): // TRIPWIRE: the archive holds the session's alias; the unarchive must queue behind it.
	}
	release()

	for name, done := range map[string]chan outcome{"archive": archiveDone, "unarchive": unarchiveDone} {
		select {
		case out := <-done:
			if out.err != nil {
				t.Fatalf("%s: %v", name, out.err)
			}
			if !out.resp.OK {
				t.Fatalf("%s response = %+v, want OK", name, out.resp)
			}
		case <-time.After(10 * time.Second): // TRIPWIRE: both dispatches are released by close(releaseFirst).
			t.Fatalf("%s never completed after release", name)
		}
	}
	assertSessionArchived(t, archive, entry.SessionID, false)
	want := []int64{60000, (5 * time.Minute).Milliseconds()}
	var applied []int64
	for _, set := range rec.recorded() {
		applied = append(applied, set.TimeoutMillis)
	}
	if !slices.Equal(applied, want) {
		t.Fatalf("daemon applied deadlines %v, want persist order %v", applied, want)
	}
}

// A remote project's working directory does not exist on the controller, so the
// archive must not resolve it against the controller's filesystem. Each host's
// decision is keyed by its own source, distinct from the controller key.
func TestHubArchiveSetAppWireKeysNonLocalProjectBySource(t *testing.T) {
	store := closeOnCleanup(t, hubcore.NewArchiveStore(filepath.Join(t.TempDir(), "archive.db")))
	web := NewWebServer(testWebConfig(t, hubcore.WebConfig{
		Archive:          store,
		RemoteHosts:      []hostreg.Host{{Name: "host-a"}, {Name: "host-b"}},
		RemoteHostClient: unusedRemoteHostClient,
	}))
	projectID := identifier.ProjectFromCanonicalPath("/srv/remote/project").ID

	for _, host := range []string{"host-a", "host-b"} {
		if _, err := dispatchArchiveSet(t, web, appwire.ArchiveParams{
			Kind:     appwire.ArchiveTargetProject,
			ID:       projectID,
			Source:   host,
			Archived: true,
		}); err != nil {
			t.Fatalf("archive remote project on %s: %v", host, err)
		}
	}

	decisions, err := store.Decisions()
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"host-a", "host-b"} {
		if !decisions[hubcore.ArchiveKey{Kind: "project", ID: projectID, Source: host}] {
			t.Fatalf("decision for %s not persisted under its own source: %v", host, decisions)
		}
	}
	if decisions[hubcore.ArchiveKey{Kind: "project", ID: projectID}] {
		t.Fatalf("remote decision leaked onto the controller key: %v", decisions)
	}
}

// The optional non-local WorkingDir is cross-checked against the identity the
// host already reported, never resolved locally: a mismatched path is rejected
// with the same message the local path uses.
func TestHubArchiveSetAppWireCrossChecksRemoteWorkingDir(t *testing.T) {
	cache := &hubcore.RemoteThreadCache{}
	projectID := identifier.ProjectFromCanonicalPath("/srv/remote/project").ID
	cache.Store(hubcore.RemoteThreadSnapshot{
		Threads: []appwire.Thread{{
			ID:          "t1",
			SessionID:   "t1",
			Source:      "host-a",
			ProjectID:   projectID,
			ProjectPath: "/srv/remote/project",
		}},
	}, nil)
	web := NewWebServer(testWebConfig(t, hubcore.WebConfig{
		Archive:           closeOnCleanup(t, hubcore.NewArchiveStore(filepath.Join(t.TempDir(), "archive.db"))),
		RemoteThreadCache: cache,
		RemoteHosts:       []hostreg.Host{{Name: "host-a"}},
		RemoteHostClient:  unusedRemoteHostClient,
	}))

	if _, err := dispatchArchiveSet(t, web, appwire.ArchiveParams{
		Kind:       appwire.ArchiveTargetProject,
		ID:         projectID,
		Source:     "host-a",
		WorkingDir: "/srv/remote/project",
		Archived:   true,
	}); err != nil {
		t.Fatalf("archive remote project with the reported path: %v", err)
	}

	_, err := dispatchArchiveSet(t, web, appwire.ArchiveParams{
		Kind:       appwire.ArchiveTargetProject,
		ID:         projectID,
		Source:     "host-a",
		WorkingDir: "/srv/elsewhere",
		Archived:   true,
	})
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeInvalidParams {
		t.Fatalf("error = %v, want InvalidParams for a mismatched remote workingDir", err)
	}

}

// A non-local archive source must name a configured host. An unknown source
// would persist a successful but permanently inert decision row that no read
// path addresses.
func TestHubArchiveSetAppWireRejectsUnknownSource(t *testing.T) {
	store := closeOnCleanup(t, hubcore.NewArchiveStore(filepath.Join(t.TempDir(), "archive.db")))
	web := NewWebServer(testWebConfig(t, hubcore.WebConfig{
		Archive:          store,
		RemoteHosts:      []hostreg.Host{{Name: "host-a"}},
		RemoteHostClient: unusedRemoteHostClient,
	}))
	projectID := identifier.ProjectFromCanonicalPath("/srv/remote/project").ID

	_, err := dispatchArchiveSet(t, web, appwire.ArchiveParams{
		Kind:     appwire.ArchiveTargetProject,
		ID:       projectID,
		Source:   "host-b",
		Archived: true,
	})
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeInvalidParams || !errors.Is(err, errUnknownDecisionSource) {
		t.Fatalf("error = %v, want InvalidParams for an unknown source", err)
	}

	decisions, err := store.Decisions()
	if err != nil {
		t.Fatal(err)
	}
	if len(decisions) != 0 {
		t.Fatalf("unknown source wrote a decision: %v", decisions)
	}

	// A whitespace variant still names the configured host: normalization trims
	// it before validation and keying.
	if _, err := dispatchArchiveSet(t, web, appwire.ArchiveParams{
		Kind:     appwire.ArchiveTargetProject,
		ID:       projectID,
		Source:   "  host-a  ",
		Archived: true,
	}); err != nil {
		t.Fatalf("archive with a padded configured source: %v", err)
	}
	decisions, err = store.Decisions()
	if err != nil {
		t.Fatal(err)
	}
	if !decisions[hubcore.ArchiveKey{Kind: "project", ID: projectID, Source: "host-a"}] {
		t.Fatalf("padded source did not normalize to host-a: %v", decisions)
	}
}

// A configured host is only a registered source when the hub wired a remote
// client: newHubSourceRegistry skips cfg.RemoteHosts entirely when
// RemoteHostClient is nil, so accepting its name here would persist a decision
// no source, and no navigation row, can ever address. The same request against a
// wired hub succeeds.
func TestHubArchiveSetRejectsConfiguredHostWithoutRemoteClient(t *testing.T) {
	store := closeOnCleanup(t, hubcore.NewArchiveStore(filepath.Join(t.TempDir(), "archive.db")))
	projectID := identifier.ProjectFromCanonicalPath("/srv/remote/project").ID
	params := appwire.ArchiveParams{
		Kind:     appwire.ArchiveTargetProject,
		ID:       projectID,
		Source:   "host-a",
		Archived: true,
	}

	unwired := NewWebServer(testWebConfig(t, hubcore.WebConfig{
		Archive:     store,
		RemoteHosts: []hostreg.Host{{Name: "host-a"}},
	}))
	_, err := dispatchArchiveSet(t, unwired, params)
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeInvalidParams || !errors.Is(err, errUnknownDecisionSource) {
		t.Fatalf("error = %v, want InvalidParams for an unregistered source", err)
	}

	wired := NewWebServer(testWebConfig(t, hubcore.WebConfig{
		Archive:          store,
		RemoteHosts:      []hostreg.Host{{Name: "host-a"}},
		RemoteHostClient: unusedRemoteHostClient,
	}))
	if _, err := dispatchArchiveSet(t, wired, params); err != nil {
		t.Fatalf("archive against a wired hub: %v", err)
	}
}

// A session archive carries no source dimension: the session ID is already its
// host-qualified ref, so a non-local source must be rejected instead of
// silently writing an inert controller-key row.
func TestHubArchiveSetAppWireRejectsSessionSource(t *testing.T) {
	store := closeOnCleanup(t, hubcore.NewArchiveStore(filepath.Join(t.TempDir(), "archive.db")))
	web := NewWebServer(testWebConfig(t, hubcore.WebConfig{
		Archive:     store,
		RemoteHosts: []hostreg.Host{{Name: "host-a"}},
	}))
	_, err := dispatchArchiveSet(t, web, appwire.ArchiveParams{
		Kind:     appwire.ArchiveTargetSession,
		ID:       "session-1",
		Source:   "host-a",
		Archived: true,
	})
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeInvalidParams {
		t.Fatalf("error = %v, want InvalidParams for a session source", err)
	}

}

// A "local:thread" ref addresses the controller's own row. Both spellings must
// land on the single key the local rows and every stored local decision use, so
// a client that sends the canonical ref neither misses the row nor splits the
// decision into a second inert key.
func TestHubArchiveSetAppWireNormalizesLocalSessionRef(t *testing.T) {
	store := closeOnCleanup(t, hubcore.NewArchiveStore(filepath.Join(t.TempDir(), "archive.db")))
	web := NewWebServer(testWebConfig(t, hubcore.WebConfig{
		Archive: store,
	}))

	if _, err := dispatchArchiveSet(t, web, appwire.ArchiveParams{
		Kind:     appwire.ArchiveTargetSession,
		ID:       "  local:session-1  ",
		Archived: true,
	}); err != nil {
		t.Fatalf("archive local session by ref: %v", err)
	}
	decisions, err := store.Decisions()
	if err != nil {
		t.Fatal(err)
	}
	if !decisions[hubcore.ArchiveKey{Kind: "session", ID: "session-1"}] {
		t.Fatalf("local ref did not normalize onto the bare session key: %v", decisions)
	}
	if decisions[hubcore.ArchiveKey{Kind: "session", ID: "local:session-1"}] {
		t.Fatalf("local ref was stored under a spelling no local row is read by: %v", decisions)
	}

	// The bare spelling unarchives the row the ref spelling archived.
	if _, err := dispatchArchiveSet(t, web, appwire.ArchiveParams{
		Kind:     appwire.ArchiveTargetSession,
		ID:       "session-1",
		Archived: false,
	}); err != nil {
		t.Fatalf("unarchive bare session id: %v", err)
	}
	decisions, err = store.Decisions()
	if err != nil {
		t.Fatal(err)
	}
	if decisions[hubcore.ArchiveKey{Kind: "session", ID: "session-1"}] {
		t.Fatalf("bare-ID unarchive did not clear the decision the ref set: %v", decisions)
	}
}

// A remote session's tree row carries its canonical ref as the node ID, and the
// Live tier filters on exactly that identity. Archiving the ref must therefore
// clear the host's row: the bare session ID the rail sends today is the local
// identity and reaches no remote row.
func TestHubArchiveSetAppWireArchivesRemoteSessionByRef(t *testing.T) {
	cache := &hubcore.RemoteThreadCache{}
	projectID := identifier.ProjectFromCanonicalPath("/srv/remote/project").ID
	// A current timestamp keeps the row in the Current tier: an age-based
	// auto-archive would clear it from the Live tier for reasons of its own.
	now := time.Now().Unix()
	cache.Store(hubcore.RemoteThreadSnapshot{
		Threads: []appwire.Thread{{
			ID:          "t1",
			SessionID:   "t1",
			Source:      "host-a",
			CWD:         "/srv/remote/project",
			ProjectID:   projectID,
			ProjectPath: "/srv/remote/project",
			CreatedAt:   now,
			UpdatedAt:   now,
			Status:      appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
			Evener:      appwire.EvenerThread{Ref: "host-a:t1"},
		}},
	}, nil)
	store := closeOnCleanup(t, hubcore.NewArchiveStore(filepath.Join(t.TempDir(), "archive.db")))
	web := NewWebServer(testWebConfig(t, hubcore.WebConfig{
		Archive:           store,
		RemoteThreadCache: cache,
		RemoteHosts:       []hostreg.Host{{Name: "host-a"}},
		RemoteHostClient:  unusedRemoteHostClient,
	}))
	liveTree := func(t *testing.T) hubcore.Tree {
		t.Helper()
		metas, live, projects := web.navigationTreeInputs(context.Background())
		decisions, err := store.Decisions()
		if err != nil {
			t.Fatal(err)
		}
		return hubcore.BuildTree(metas, live, decisions, hubcore.SessionProjects{Local: projects, ByPath: projects})
	}

	if live := liveTree(t).Live; len(live) != 1 || live[0].ID != "host-a:t1" {
		t.Fatalf("live = %#v, want host-a's remote row before the archive", live)
	}
	if _, err := dispatchArchiveSet(t, web, appwire.ArchiveParams{
		Kind:     appwire.ArchiveTargetSession,
		ID:       "host-a:t1",
		Archived: true,
	}); err != nil {
		t.Fatalf("archive remote session by ref: %v", err)
	}
	decisions, err := store.Decisions()
	if err != nil {
		t.Fatal(err)
	}
	if !decisions[hubcore.ArchiveKey{Kind: "session", ID: "host-a:t1"}] {
		t.Fatalf("remote session decision not keyed by its ref: %v", decisions)
	}
	if live := liveTree(t).Live; len(live) != 0 {
		t.Fatalf("live = %#v, want the archived remote row cleared from the Live tier", live)
	}
}

// TestValidateDecisionSourcePrefersLiveRegistry pins the round-2 medium: an
// archive or favorite decision may name a host added at runtime, because the
// live registry — not only the configured entries — is the authority a
// decision source validates against. The configured entries remain the
// fallback when no registry is threaded.
func TestValidateDecisionSourcePrefersLiveRegistry(t *testing.T) {
	reg, err := hostreg.New([]hostreg.Host{{Name: "m4", SSH: "m4.example"}})
	if err != nil {
		t.Fatalf("hostreg.New: %v", err)
	}
	if err := reg.Add(hostreg.Host{Name: "side", SSH: "s.example"}); err != nil {
		t.Fatalf("reg.Add: %v", err)
	}
	refuse := func(context.Context, string) (*appwire.Client, error) {
		return nil, errors.New("test dial refused")
	}
	cfg := hubcore.WebConfig{RemoteHostClient: refuse, RemoteHostRegistry: reg}
	if err := validateDecisionSource(cfg, "side"); err != nil {
		t.Fatalf("validateDecisionSource(side) = %v, want nil: a runtime-added host is a valid decision source", err)
	}
	if err := validateDecisionSource(cfg, "m4"); err != nil {
		t.Fatalf("validateDecisionSource(m4) = %v, want nil", err)
	}
	if err := validateDecisionSource(cfg, "ghost"); err == nil {
		t.Fatal("validateDecisionSource(ghost) accepted, want refusal")
	} else {
		assertWireCode(t, err, appwire.CodeInvalidParams)
	}
	fallback := hubcore.WebConfig{RemoteHostClient: refuse, RemoteHosts: []hostreg.Host{{Name: "m4"}}}
	if err := validateDecisionSource(fallback, "m4"); err != nil {
		t.Fatalf("validateDecisionSource(m4, fallback) = %v, want nil", err)
	}
	if err := validateDecisionSource(fallback, "side"); err == nil {
		t.Fatal("validateDecisionSource(side, fallback) accepted, want refusal: without a registry the configured entries are the set")
	}
	if err := validateDecisionSource(hubcore.WebConfig{}, "m4"); err == nil {
		t.Fatal("validateDecisionSource(m4, no client) accepted, want refusal: no remote source can exist")
	}
}

// A hub without a navigation service (an embedder or a test wiring) still
// persists its decisions. The handler must acknowledge the durable archive
// rather than returning Unavailable after the write; with no navigation
// surface there is also no rebuild to claim as deferred.
func TestArchiveSetAcknowledgesAPersistedDecisionWithoutNavigation(t *testing.T) {
	store := closeOnCleanup(t, hubcore.NewArchiveStore(filepath.Join(t.TempDir(), "archive.db")))
	attentionPokes := 0
	cfg := testWebConfig(t, hubcore.WebConfig{
		Archive:       store,
		PokeAttention: func() { attentionPokes++ },
	})

	response, err := archiveSet(context.Background(), cfg, nil, nil, appwire.ArchiveParams{
		Kind:     appwire.ArchiveTargetSession,
		ID:       "session-1",
		Archived: true,
	})
	if err != nil {
		t.Fatalf("archive of a persisted decision failed without navigation: %v", err)
	}
	if !response.OK {
		t.Fatalf("response = %+v, want OK for a persisted decision", response)
	}
	if response.Navigation.Deferred || response.NavigationDeferred {
		t.Fatalf("response = %+v, want no deferred claim without a navigation service", response)
	}
	decisions, err := store.Decisions()
	if err != nil {
		t.Fatal(err)
	}
	if !decisions[hubcore.ArchiveKey{Kind: "session", ID: "session-1"}] {
		t.Fatalf("session archive decision not persisted: %v", decisions)
	}
	if attentionPokes != 1 {
		t.Fatalf("attention pokes = %d, want 1 for an applied decision", attentionPokes)
	}
}
