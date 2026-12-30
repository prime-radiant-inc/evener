package hub

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/daemonprocess"
	"primeradiant.com/evener/rendezvous"
)

type renameNavigationSource struct {
	*scriptedAppSource
	onRename func(string)
	got      appwire.ThreadNameSetParams
}

func (s *renameNavigationSource) SetThreadName(_ context.Context, params appwire.ThreadNameSetParams) error {
	s.got = params
	s.thread.Name = params.Name
	if s.onRename != nil {
		s.onRename(params.Name)
	}
	return nil
}

func dispatchThreadNameSet(t *testing.T, server *appserver.Server, params appwire.ThreadNameSetParams) error {
	t.Helper()
	_, err := dispatchAppwire[appwire.EmptyResponse](t.Context(), t, server.Router(), appwire.MethodEvenerThreadNameSet, params)
	return err
}

func drainRenamePublications(t *testing.T, navigation *NavigationService) []appwire.NavigationInvalidatedPayload {
	t.Helper()
	// completeThreadNameMutation only Invalidate(s) the hint; the service's
	// Start loop consumes it through refreshPending. Drive that exact path.
	navigation.refreshPending(t.Context())
	return navigation.DrainPublications()
}

// endedRenameFixture is the shared environment for renaming an ended session:
// the session meta on disk under a project state dir, a past index over it, and
// a navigation service plus app server whose tree points at that project.
// Renames dispatched through the server update the on-disk meta and feed title
// changes into the navigation source.
type endedRenameFixture struct {
	stateDir   string
	original   schema.SessionMeta
	projectKey string
	source     *testNavigationSource
	navigation *NavigationService
	server     *appserver.Server
}

func newEndedRenameFixture(t *testing.T, projectDir string) endedRenameFixture {
	t.Helper()
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", projectDir)
	original := schema.SessionMeta{
		ID:         "02wMz5Txv1C3Hut0M8GCeB",
		Name:       "old",
		NameSource: "generated",
		UpdatedAt:  time.Unix(1_700_000_000, 0).UTC(),
		EnvInfo:    schema.EnvironmentInfo{WorkingDir: "/preserve"},
	}
	if err := schema.SaveSessionMeta(stateDir, original); err != nil {
		t.Fatal(err)
	}
	past := closeOnCleanup(t, hubcore.NewPastIndexWithDB(filepath.Join(root, "projects", "*"), filepath.Join(root, "index.db")))
	if _, err := past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	source := newTestNavigationSource(time.Unix(1_700_000_000, 0).UTC())
	projectKey := filepath.Base(stateDir)
	source.inputs.Tree.Projects[0].Key = projectKey
	source.inputs.Tree.Projects[0].Name = projectKey
	source.inputs.Tree.Projects[0].Current[0].Project = projectKey
	navigation := newTestNavigationService(t, source)
	if _, err := navigation.readV3(t.Context(), navigationResourceKey{Kind: navigationResourceManifest}, nil); err != nil {
		t.Fatal(err)
	}
	oldSave := saveSessionMetaForRename
	saveSessionMetaForRename = func(dir string, meta schema.SessionMeta) error {
		source.changeTitle(meta.Name)
		return oldSave(dir, meta)
	}
	t.Cleanup(func() { saveSessionMetaForRename = oldSave })
	registry := appsource.NewRegistry()
	server := newHubAppServerWithNavigation(hubcore.WebConfig{Past: past, Roster: hubcore.NewRosterWithEntries()}, registry, navigation, nil)
	return endedRenameFixture{
		stateDir:   stateDir,
		original:   original,
		projectKey: projectKey,
		source:     source,
		navigation: navigation,
		server:     server,
	}
}

func TestAppWireNavigationRenameConvergesLiveAndEnded(t *testing.T) {
	t.Run("live changed and repeat no-op", func(t *testing.T) {
		source := newTestNavigationSource(time.Unix(1_700_000_000, 0).UTC())
		live := &renameNavigationSource{scriptedAppSource: &scriptedAppSource{
			id: "local",
			thread: appwire.Thread{ID: "live-rename", Evener: appwire.EvenerThread{
				Ref:          "local:live-rename",
				Capabilities: appwire.ThreadCapabilities{Rename: true},
			}},
		}, onRename: source.changeTitle}
		registry := appsource.NewRegistry()
		registry.Add(live)
		navigation := newTestNavigationService(t, source)
		if _, err := navigation.readV3(t.Context(), navigationResourceKey{Kind: navigationResourceManifest}, nil); err != nil {
			t.Fatal(err)
		}
		server := newHubAppServerWithNavigation(hubcore.WebConfig{Past: hubcore.NewPastIndex("")}, registry, navigation, nil)

		if err := dispatchThreadNameSet(t, server, appwire.ThreadNameSetParams{Ref: "local:live-rename", Name: "  renamed-live  "}); err != nil {
			t.Fatalf("thread name set: %v", err)
		}
		assertRenameTargets(t, drainRenamePublications(t, navigation), []appwire.NavigationInvalidationTarget{{Kind: appwire.NavigationTargetProject, ProjectKey: "p1"}, {Kind: appwire.NavigationTargetAllLoadedProjects}})
		if live.got.Ref != "local:live-rename" || live.got.Name != "renamed-live" {
			t.Fatalf("SetThreadName params=%+v", live.got)
		}

		if err := dispatchThreadNameSet(t, server, appwire.ThreadNameSetParams{Ref: "local:live-rename", Name: "renamed-live"}); err != nil {
			t.Fatalf("repeat thread name set: %v", err)
		}
		if events := drainRenamePublications(t, navigation); len(events) != 0 {
			t.Fatalf("repeat rename published events=%+v", events)
		}
	})

	t.Run("ended changed and repeat no-op", func(t *testing.T) {
		fixture := newEndedRenameFixture(t, "project-0123456789")

		if err := dispatchThreadNameSet(t, fixture.server, appwire.ThreadNameSetParams{Ref: "local:" + fixture.original.ID, Name: "  renamed-ended  "}); err != nil {
			t.Fatalf("thread name set: %v", err)
		}
		assertRenameTargets(t, drainRenamePublications(t, fixture.navigation), []appwire.NavigationInvalidationTarget{{Kind: appwire.NavigationTargetProject, ProjectKey: fixture.projectKey}})
		got, err := schema.LoadSessionMeta(fixture.stateDir, fixture.original.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Name != "renamed-ended" || got.NameSource != "user" || got.ID != fixture.original.ID || !reflect.DeepEqual(got.EnvInfo, fixture.original.EnvInfo) {
			t.Fatalf("renamed meta=%+v, preserved original=%+v", got, fixture.original)
		}

		if err := dispatchThreadNameSet(t, fixture.server, appwire.ThreadNameSetParams{Ref: "local:" + fixture.original.ID, Name: "renamed-ended"}); err != nil {
			t.Fatalf("repeat thread name set: %v", err)
		}
		if events := drainRenamePublications(t, fixture.navigation); len(events) != 0 {
			t.Fatalf("repeat ended rename published events=%+v", events)
		}
	})
}

func TestAppWireRenameValidatesRefAndName(t *testing.T) {
	server := newHubAppServerWithNavigation(hubcore.WebConfig{Past: hubcore.NewPastIndex("")}, appsource.NewRegistry(), nil, nil)
	for _, tc := range []struct {
		name   string
		params appwire.ThreadNameSetParams
	}{
		{name: "invalid ref", params: appwire.ThreadNameSetParams{Ref: "missing-ref", Name: "name"}},
		{name: "empty normalized name", params: appwire.ThreadNameSetParams{Ref: "local:session", Name: "  \t"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := dispatchThreadNameSet(t, server, tc.params)
			var wire appwire.WireError
			if !errors.As(err, &wire) || wire.Code != appwire.CodeInvalidParams {
				t.Fatalf("error=%v, want invalid params", err)
			}
		})
	}
}

func TestAppWireRenameReturnsBeforeNavigationRebuildCompletes(t *testing.T) {
	fixture := newEndedRenameFixture(t, "project-async-rename-0123456789")
	// From here on, every capture blocks until released: a navigation rebuild
	// that never completes on its own. The rename RPC must still return.
	fixture.source.entered = make(chan struct{})
	fixture.source.release = make(chan struct{})

	var dispatchErr error
	returned := make(chan struct{})
	go func() {
		dispatchErr = dispatchThreadNameSet(t, fixture.server, appwire.ThreadNameSetParams{Ref: "local:" + fixture.original.ID, Name: "renamed-async"})
		close(returned)
	}()
	waitNavigationSignal(t, returned, "rename RPC to return")
	if dispatchErr != nil {
		t.Fatalf("thread name set: %v", dispatchErr)
	}
	// The rename must be durably committed before the RPC returned.
	meta, err := schema.LoadSessionMeta(fixture.stateDir, fixture.original.ID)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Name != "renamed-async" || meta.NameSource != "user" {
		t.Fatalf("renamed meta=%+v", meta)
	}
	// The rebuild the rename kicked off is still pending, and any capture it
	// triggers is stuck on the gate. Drive it the way the scheduler would
	// (refreshPending) and only then let the capture finish.
	var publications []appwire.NavigationInvalidatedPayload
	committed := make(chan struct{})
	go func() {
		publications = drainRenamePublications(t, fixture.navigation)
		close(committed)
	}()
	waitNavigationSignal(t, fixture.source.entered, "pending rename hint to start a rebuild")
	close(fixture.source.release)
	waitNavigationSignal(t, committed, "pending rename hint to commit an invalidation")
	assertRenameTargets(t, publications, []appwire.NavigationInvalidationTarget{{Kind: appwire.NavigationTargetProject, ProjectKey: fixture.projectKey}})
}

func TestNavigationRemoteRenameFollowsThreadCapability(t *testing.T) {
	rename := appwire.EvenerThread{Capabilities: appwire.ThreadCapabilities{Rename: true}}
	projection := remoteNavigationProjection(t, []appwire.Thread{
		{ID: "live", Source: "host-a", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive}, Evener: rename},
		{ID: "saved", Source: "host-a", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusNotLoaded}, Evener: rename},
		{ID: "live", Source: "host-b", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive}},
	})
	for ref, want := range map[string]bool{"host-a:live": true, "host-a:saved": true, "host-b:live": false} {
		if got := navigationProjectedSummary(t, projection, ref).Rename; got != want {
			t.Errorf("%s: Rename = %v, want %v", ref, got, want)
		}
	}
}

func TestAppWireRenameKeepsNonLocalRefSeparateFromMatchingLocalSession(t *testing.T) {
	const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-local-0123456789")
	localMeta := schema.SessionMeta{ID: sessionID, Name: "local name", UpdatedAt: time.Unix(1_700_000_000, 0).UTC()}
	if err := schema.SaveSessionMeta(stateDir, localMeta); err != nil {
		t.Fatal(err)
	}
	past := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))

	remote := &renameNavigationSource{scriptedAppSource: &scriptedAppSource{
		id: "remote",
		thread: appwire.Thread{ID: sessionID, Evener: appwire.EvenerThread{
			Ref:          "remote:" + sessionID,
			Capabilities: appwire.ThreadCapabilities{Rename: true},
		}},
	}}
	registry := appsource.NewRegistry()
	registry.Add(remote)
	server := newHubAppServerWithNavigation(hubcore.WebConfig{Past: past}, registry, nil, nil)

	originalLoad := loadSessionMetaForRename
	loadSessionMetaForRename = func(string, string) (schema.SessionMeta, error) {
		return schema.SessionMeta{}, errors.New("local metadata unavailable")
	}
	t.Cleanup(func() { loadSessionMetaForRename = originalLoad })

	if err := dispatchThreadNameSet(t, server, appwire.ThreadNameSetParams{Ref: "remote:" + sessionID, Name: "remote name"}); err != nil {
		t.Fatalf("thread name set: %v", err)
	}
	if remote.got.Ref != "remote:"+sessionID || remote.got.Name != "remote name" {
		t.Fatalf("SetThreadName params=%+v", remote.got)
	}
	entry, ok := past.Find(sessionID)
	if !ok {
		t.Fatalf("local past session %q not found", sessionID)
	}
	if entry.Row().Name != localMeta.Name {
		t.Fatalf("local past name=%q, want preserved %q", entry.Row().Name, localMeta.Name)
	}
}

func TestAppWireRenameReportsEndedMetadataFailures(t *testing.T) {
	const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-rename-failure-0123456789")
	meta := schema.SessionMeta{ID: sessionID, Name: "old", UpdatedAt: time.Unix(1_700_000_000, 0).UTC()}
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}
	past := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	server := newHubAppServerWithNavigation(hubcore.WebConfig{Past: past}, appsource.NewRegistry(), nil, nil)

	originalLoad := loadSessionMetaForRename
	originalSave := saveSessionMetaForRename
	t.Cleanup(func() {
		loadSessionMetaForRename = originalLoad
		saveSessionMetaForRename = originalSave
	})

	loadSessionMetaForRename = func(string, string) (schema.SessionMeta, error) {
		return schema.SessionMeta{}, errors.New("read failed")
	}
	err := dispatchThreadNameSet(t, server, appwire.ThreadNameSetParams{Ref: "local:" + sessionID, Name: "new"})
	assertInternalRenameError(t, err, "load meta: read failed")

	loadSessionMetaForRename = originalLoad
	saveSessionMetaForRename = func(string, schema.SessionMeta) error {
		return errors.New("write failed")
	}
	err = dispatchThreadNameSet(t, server, appwire.ThreadNameSetParams{Ref: "local:" + sessionID, Name: "new"})
	assertInternalRenameError(t, err, "save meta: write failed")
}

func assertInternalRenameError(t *testing.T, err error, message string) {
	t.Helper()
	var wire appwire.WireError
	if !errors.As(err, &wire) || wire.Code != appwire.CodeInternalError || wire.Message != message {
		t.Fatalf("error=%v, want internal error %q", err, message)
	}
}

func TestAppWireRenameDoesNotEditMetaWhenEndedSessionBecomesLive(t *testing.T) {
	const sessionID = "02wMz5Txv2enqVTitaig6F"
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-rename-race-0123456789")
	original := schema.SessionMeta{
		ID:        sessionID,
		Name:      "old",
		UpdatedAt: time.Unix(1_700_000_000, 0).UTC(),
		EnvInfo:   schema.EnvironmentInfo{WorkingDir: stateDir},
	}
	if err := schema.SaveSessionMeta(stateDir, original); err != nil {
		t.Fatal(err)
	}
	past := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))

	runDir := t.TempDir()
	roster := hubcore.NewRoster(runDir, fakeProber{sessionID: sessionID, status: appwire.ThreadStatusIdle})
	registry := appsource.NewRegistry()
	registry.Add(&scriptedAppSource{
		id: "local",
		thread: appwire.Thread{ID: sessionID, Evener: appwire.EvenerThread{
			Ref:          "local:" + sessionID,
			Capabilities: appwire.ThreadCapabilities{Rename: true},
		}},
	})
	server := newHubAppServerWithNavigation(hubcore.WebConfig{Past: past, Roster: roster}, registry, nil, nil)

	originalLoad := loadSessionMetaForRename
	loadSessionMetaForRename = func(dir, id string) (schema.SessionMeta, error) {
		meta, err := originalLoad(dir, id)
		writeRendezvous(t, runDir, rendezvous.Entry{
			PID:        91,
			Address:    "127.0.0.1:4591",
			SessionID:  sessionID,
			WorkingDir: stateDir,
		})
		roster.Refresh()
		return meta, err
	}
	t.Cleanup(func() { loadSessionMetaForRename = originalLoad })

	err := dispatchThreadNameSet(t, server, appwire.ThreadNameSetParams{Ref: "local:" + sessionID, Name: "new"})
	if err == nil {
		t.Fatal("thread name set succeeded after the session became live")
	}
	meta, loadErr := schema.LoadSessionMeta(stateDir, sessionID)
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if meta.Name != original.Name {
		t.Fatalf("meta name=%q, want preserved %q", meta.Name, original.Name)
	}
}

func assertRenameTargets(t *testing.T, events []appwire.NavigationInvalidatedPayload, wantTargets []appwire.NavigationInvalidationTarget) {
	t.Helper()
	if len(events) != 1 {
		t.Fatalf("typed events=%d, want 1: %+v", len(events), events)
	}
	if len(events[0].Targets) != len(wantTargets) {
		t.Fatalf("rename target count=%d, want %d: %+v", len(events[0].Targets), len(wantTargets), events[0].Targets)
	}
	for i, want := range wantTargets {
		got := events[0].Targets[i]
		if got.Kind != want.Kind || got.ProjectKey != want.ProjectKey {
			t.Fatalf("rename target[%d]=%+v, want kind/key=%+v", i, got, want)
		}
		if got.Kind == appwire.NavigationTargetProject && got.Revision == 0 {
			t.Fatalf("rename project target[%d] has no revision: %+v", i, got)
		}
		if got.Kind == appwire.NavigationTargetAllLoadedProjects && got.Revision != 0 {
			t.Fatalf("rename wildcard target[%d] revision=%d, want 0", i, got.Revision)
		}
	}
}

func TestRenameLiveWorkspaceAliasReachesDaemon(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-0123456789")
	const savedID = "02wMz5Txv1C3Hut0M8GCeB"
	const instanceID = "02wMz5Txv1C3Hut0M8GCeC"
	if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{ID: savedID, Name: "saved name"}); err != nil {
		t.Fatal(err)
	}
	past := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	if _, ok := past.Find(savedID); !ok {
		t.Fatal("saved session missing from index")
	}
	live := &renameNavigationSource{scriptedAppSource: &scriptedAppSource{id: "local", thread: appwire.Thread{ID: instanceID, Evener: appwire.EvenerThread{Ref: "local:" + savedID, Capabilities: appwire.ThreadCapabilities{Rename: true}}}}}
	sources := appsource.NewRegistry()
	sources.Add(live)
	runDir := t.TempDir()
	writeRendezvous(t, runDir, rendezvous.Entry{PID: os.Getpid(), Protocol: appwire.ProtocolVersion, ThreadID: instanceID, SessionID: instanceID, WorkspaceRef: "local:" + savedID})
	cfg := hubcore.WebConfig{Past: past, Roster: hubcore.NewRoster(runDir, nil)}
	server := newHubAppServerWithNavigation(cfg, sources, nil, nil)
	if err := dispatchThreadNameSet(t, server, appwire.ThreadNameSetParams{Ref: "local:" + savedID, Name: "new name"}); err != nil {
		t.Fatal(err)
	}
	if live.got.Name != "new name" || live.got.Ref != "local:"+savedID {
		t.Fatalf("daemon rename=%+v", live.got)
	}
	meta, err := schema.LoadSessionMeta(stateDir, savedID)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Name != "saved name" {
		t.Fatalf("hub bypassed daemon and wrote metadata: %q", meta.Name)
	}
}

func TestLiveRenameRejectsRecoveryAdmission(t *testing.T) {
	for _, unread := range []bool{false, true} {
		t.Run(strconv.FormatBool(unread), func(t *testing.T) {
			cfg := hubcore.WebConfig{ResumeLocks: hubcore.NewResumeLocks()}
			live := &renameNavigationSource{scriptedAppSource: &scriptedAppSource{id: "local", thread: appwire.Thread{ID: "owner", Name: "replacement", Evener: appwire.EvenerThread{Ref: "local:owner", Capabilities: appwire.ThreadCapabilities{Rename: true}}}}}
			registry := appsource.NewRegistry()
			registry.Add(live)
			server := newHubAppServer(cfg, registry)
			params := appwire.ThreadNameSetParams{Ref: "local:owner", Name: "stale"}
			message := appwire.RequestMessage(appwire.NewIntID(1), appwire.MethodEvenerThreadNameSet, params)
			ctx := t.Context()
			if unread {
				ctx = admitSessionConnection(ctx, cfg)
			} else {
				ctx = admitSessionRecovery(ctx, cfg, message)
			}
			finish := cfg.ResumeLocks.BeginForceStop([]string{"owner"})
			if _, err := cfg.ResumeLocks.PersistForceStop([]string{"owner"}, "owner", daemonprocess.Target{}); err != nil {
				t.Fatal(err)
			}
			finish.Finish(true)
			if err := cfg.ResumeLocks.ExplicitResumeCompleted("owner", cfg.ResumeLocks.RecoveryState("owner").Epoch); err != nil {
				t.Fatal(err)
			}
			if unread {
				ctx = admitSessionRecovery(ctx, cfg, message)
			}
			if _, err := exactDispatch(ctx, t, server, appwire.MethodEvenerThreadNameSet, params); !isSessionRecoveryAdmissionError(err) || live.thread.Name != "replacement" {
				t.Fatalf("stale rename changed replacement: err=%v name=%q", err, live.thread.Name)
			}
			fresh := admitSessionRecovery(admitSessionConnection(t.Context(), cfg), cfg, message)
			params.Name = "fresh"
			if _, err := exactDispatch(fresh, t, server, appwire.MethodEvenerThreadNameSet, params); err != nil || live.thread.Name != "fresh" {
				t.Fatalf("fresh rename failed: err=%v name=%q", err, live.thread.Name)
			}
		})
	}
}

func TestSavedRenameRemainsAvailableAfterRecovery(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "project-0123456789")
	if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{ID: "02wMz5Txv1C3Hut0M8GCeB", Name: "before"}); err != nil {
		t.Fatal(err)
	}
	past := closeOnCleanup(t, hubcore.NewPastIndexWithDB(stateDir, filepath.Join(root, "index.db")))
	if _, err := past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	cfg := hubcore.WebConfig{Past: past, ResumeLocks: hubcore.NewResumeLocks()}
	ctx := admitSessionConnection(t.Context(), cfg)
	finish := cfg.ResumeLocks.BeginForceStop([]string{"02wMz5Txv1C3Hut0M8GCeB"})
	if _, err := cfg.ResumeLocks.PersistForceStop([]string{"02wMz5Txv1C3Hut0M8GCeB"}, "02wMz5Txv1C3Hut0M8GCeB", daemonprocess.Target{}); err != nil {
		t.Fatal(err)
	}
	finish.Finish(true)
	server := newHubAppServer(cfg, appsource.NewRegistry())
	if _, err := exactDispatch(ctx, t, server, appwire.MethodEvenerThreadNameSet, appwire.ThreadNameSetParams{Ref: "local:02wMz5Txv1C3Hut0M8GCeB", Name: "saved"}); err != nil {
		t.Fatal(err)
	}
	meta, err := schema.LoadSessionMeta(stateDir, "02wMz5Txv1C3Hut0M8GCeB")
	if err != nil || meta.Name != "saved" {
		t.Fatalf("saved rename: meta=%+v err=%v", meta, err)
	}
	if !cfg.ResumeLocks.RecoveryState("02wMz5Txv1C3Hut0M8GCeB").ResumeRequired {
		t.Fatal("rename cleared explicit resume requirement")
	}
}

// A saved-session rename names the project bucket that owns the session, which
// is the key navigation change hints use for that project's resources.
func TestRenameEndedSessionHintsItsOwnProject(t *testing.T) {
	fixture := newEndedRenameFixture(t, "project-x-0123456789")
	past := closeOnCleanup(t, hubcore.NewPastIndexWithDB(filepath.Join(filepath.Dir(fixture.stateDir), "*"), filepath.Join(t.TempDir(), "index.db")))
	if _, err := past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	cfg := hubcore.WebConfig{Past: past, Roster: hubcore.NewRosterWithEntries()}
	ref := appwire.Ref{SourceID: "local", ThreadID: fixture.original.ID}
	params := appwire.ThreadNameSetParams{Ref: ref.String(), Name: "new"}

	mutation, err := mutateThreadName(t.Context(), cfg, appsource.NewRegistry(), ref, params, 0)
	if err != nil {
		t.Fatal(err)
	}
	if mutation.projectKey != "project-x-0123456789" {
		t.Fatalf("hint project key = %q, want %q", mutation.projectKey, "project-x-0123456789")
	}
}

// Nothing but the hub can tell an open pane that a stopped session was
// renamed: no daemon exists to announce it. Every client that reads the
// session gets the same frame a live daemon would send, whether it is
// connected to the owning hub or reads through a controller, and the last
// frame names the title the metadata ends up with.
func TestAppWireRenameOfStoppedSessionReachesEverySubscriber(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	fixture := newEndedRenameFixture(t, "project-subscribers-0123456789")
	localRef := "local:" + fixture.original.ID
	connect := func(server *appserver.Server) *appwire.Client {
		t.Helper()
		transport, err := server.NewInProcessTransport(ctx)
		if err != nil {
			t.Fatal(err)
		}
		client := appwire.NewClient(transport)
		client.Start(ctx)
		t.Cleanup(func() { _ = client.Close() })
		if _, err := client.Initialize(ctx, appwire.InitializeParams{}); err != nil {
			t.Fatal(err)
		}
		return client
	}
	peerClient := connect(fixture.server)
	controllerSources := appsource.NewRegistry()
	controllerSources.Add(appsource.NewRemoteHubSource("peer", nil, func(context.Context, string) (*appwire.Client, error) {
		return peerClient, nil
	}))
	controllerHub := newHubAppServer(hubcore.WebConfig{}, controllerSources)
	defer controllerHub.Shutdown(ctx)

	renamer := connect(fixture.server)
	readers := []struct {
		name, ref string
		client    *appwire.Client
	}{
		{name: "the client that renames", ref: localRef, client: renamer},
		{name: "another client", ref: localRef, client: connect(fixture.server)},
		{name: "a client of a controller", ref: "peer:" + fixture.original.ID, client: connect(controllerHub)},
	}
	for _, reader := range readers {
		if _, err := reader.client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: reader.ref, Subscribe: true}); err != nil {
			t.Fatalf("%s: subscribed read: %v", reader.name, err)
		}
	}

	titles := []string{"first title", "second title"}
	for _, title := range titles {
		if err := renamer.Request(ctx, appwire.MethodEvenerThreadNameSet, appwire.ThreadNameSetParams{Ref: localRef, Name: title}, &appwire.EmptyResponse{}); err != nil {
			t.Fatalf("rename: %v", err)
		}
	}

	for _, reader := range readers {
		for _, title := range titles {
			got := awaitThreadNameChanged(ctx, t, reader.name, reader.client)
			want := appwire.ThreadNameChangedParams{ThreadID: fixture.original.ID, Ref: reader.ref, Name: title, Source: "user"}
			if got != want {
				t.Errorf("%s: name change = %+v, want %+v", reader.name, got, want)
			}
		}
	}
	meta, err := schema.LoadSessionMeta(fixture.stateDir, fixture.original.ID)
	if err != nil {
		t.Fatal(err)
	}
	if last := titles[len(titles)-1]; meta.Name != last {
		t.Errorf("saved title = %q, want the last announced %q", meta.Name, last)
	}
}

func awaitThreadNameChanged(ctx context.Context, t *testing.T, reader string, client *appwire.Client) appwire.ThreadNameChangedParams {
	t.Helper()
	for {
		select {
		case notification, ok := <-client.Notifications():
			if !ok {
				t.Fatalf("%s: connection closed before a name change arrived", reader)
			}
			if notification.Method != appwire.NotifyThreadNameChanged {
				continue
			}
			var params appwire.ThreadNameChangedParams
			if err := json.Unmarshal(notification.Params, &params); err != nil {
				t.Fatal(err)
			}
			return params
		case <-ctx.Done():
			t.Fatalf("%s: no name change arrived", reader)
		}
	}
}
