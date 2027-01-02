package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
	"primeradiant.com/evener/hubapi"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
)

func buildTreeAtResolved(metas []schema.SessionMeta, live []hubcore.LiveEntry, decisions map[hubcore.ArchiveKey]bool, now time.Time) hubcore.Tree {
	return hubcore.BuildTreeAt(metas, live, decisions, now, hubcore.ResolveProjectMap(metas, live))
}

// Navigation captures resolve projects through the server's cache: a warm
// capture does a fraction of a cold one's resolution work while returning the
// same identities. The cold capture is counted with a MemStats delta because
// AllocsPerRun's warm-up run would itself populate the cache, and the server
// is built through NewWebServer without an injected cache, so the default the
// constructor owes every navigation capture is exercised here too.
func TestNavigationWarmCapturesResolveThroughTheProjectMapCache(t *testing.T) {
	root := t.TempDir()
	const repos = 8
	repoPaths := make([]string, repos)
	for i := range repos {
		repoPaths[i] = filepath.Join(root, fmt.Sprintf("repo-%02d", i))
		if err := os.MkdirAll(filepath.Join(repoPaths[i], ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stateDir := filepath.Join(root, "projects", "nav-cache-0000000000")
	now := time.Unix(1700000000, 0).UTC()
	metas := make([]schema.SessionMeta, repos)
	for i, path := range repoPaths {
		metas[i] = schema.SessionMeta{
			ID:        identifier.EncodeUUID(uuid.Must(uuid.NewV7())),
			CreatedAt: now, UpdatedAt: now,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: path},
		}
		if err := schema.SaveSessionMeta(stateDir, metas[i]); err != nil {
			t.Fatal(err)
		}
	}
	cfg := hubcore.WebConfig{Past: newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))}
	web := NewWebServer(cfg)
	ctx := context.Background()

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	web.navigationSnapshotInputs(ctx)
	runtime.ReadMemStats(&after)
	cold := after.Mallocs - before.Mallocs

	warm := testing.AllocsPerRun(20, func() { web.navigationSnapshotInputs(ctx) })

	snapshot := web.navigationSnapshotInputs(ctx)
	reference := hubcore.ResolveProjectMap(metas, nil)
	for path, want := range reference {
		got, ok := snapshot.projects[path]
		if !ok || got.ID != want.ID || got.CanonicalPath != want.CanonicalPath {
			t.Fatalf("warm capture projects[%q] = %#v, want the fresh resolution %#v", path, got, want)
		}
	}
	if len(reference) != repos {
		t.Fatalf("reference resolution produced %d projects, want %d; the fixture stopped exercising the capture path", len(reference), repos)
	}
	if 2*warm >= float64(cold) {
		t.Fatalf("warm capture made %.0f allocations against %d cold, want under half; the capture path is not using its cache", warm, cold)
	}
}

// A project favorite is stored under (source, project ID). The navigation
// projection must keep that source dimension: registering every favorite under
// its bare ID would let one host's favorite decorate another host's project.
func TestProjectFavoritePresentationIsSourceQualified(t *testing.T) {
	presentation := map[hubcore.ArchiveKey]bool{
		{Kind: "project", ID: "shared", Source: "host-a"}: true,
		{Kind: "project", ID: "mine", Source: ""}:         true,
	}
	inputs := navigationBuildInputsFromTreeSnapshot("generation", 1, hubcore.Tree{}, nil, hubapi.AttentionSummary{}, nil, nil, projectFavoritePresentation(presentation), nil, nil, nil)

	if !inputs.ProjectFavorite[projectFavoriteKey("host-a", "shared")] {
		t.Fatalf("remote favorite not registered under its source: %v", inputs.ProjectFavorite)
	}
	if inputs.ProjectFavorite["shared"] {
		t.Fatalf("remote favorite leaked onto the bare project key: %v", inputs.ProjectFavorite)
	}
	if !inputs.ProjectFavorite["mine"] {
		t.Fatalf("controller favorite not registered under the bare key: %v", inputs.ProjectFavorite)
	}
	if !projectFavoriteForSources(inputs.ProjectFavorite, hubcore.TreeProject{Key: "shared", Sources: []string{"host-a"}}) {
		t.Fatal("project owned by host-a did not resolve its favorite")
	}
	if projectFavoriteForSources(inputs.ProjectFavorite, hubcore.TreeProject{Key: "shared", Sources: []string{"host-b"}}) {
		t.Fatal("project owned by host-b inherited host-a's favorite")
	}
}

// The rail sends no source on a project favorite, so the decision is stored
// under the controller key. When the project is owned by one remote host the
// classifier resolves that bare decision to the host's authority; the
// presentation must then register under the host-qualified key the project row
// reads, or the favorite returns OK:true but no star ever appears.
func TestProjectFavoriteBareDecisionResolvesRemoteProject(t *testing.T) {
	const projectID = "remote-project"
	bare := hubcore.ArchiveKey{Kind: "project", ID: projectID}
	authority := hubcore.FavoriteAuthority{Projects: []hubcore.FavoriteProjectAuthority{
		{ID: projectID, Source: "host-a", Quality: hubcore.FavoriteAuthorityComplete, ClaimKey: "/srv/a\x00host-a"},
	}}
	classified := hubcore.ClassifyFavoriteDecisions(map[hubcore.ArchiveKey]bool{bare: true}, authority)
	inputs := navigationBuildInputsFromTreeSnapshot("generation", 1, hubcore.Tree{}, nil, hubapi.AttentionSummary{}, nil, nil,
		projectFavoritePresentation(classified.Presentation), nil, nil, nil)

	if !projectFavoriteForSources(inputs.ProjectFavorite, hubcore.TreeProject{Key: projectID, Sources: []string{"host-a"}}) {
		t.Fatalf("bare remote favorite did not present on the project: %v", inputs.ProjectFavorite)
	}
}

func resolveTestProjectDir(t *testing.T, dir string) identifier.Project {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	project, err := identifier.ResolveProject(dir)
	if err != nil {
		t.Fatal(err)
	}
	return project
}

func TestArchiveDecisionsFlowIntoTree(t *testing.T) {
	// Verify that an ArchiveStore decision actually changes where a project lands
	// in the tree — i.e. the real integration path flows through BuildTreeAt.
	now := time.Unix(1_700_000_000, 0)
	dir := t.TempDir()
	projectDir := filepath.Join(dir, "alpha")
	project := resolveTestProjectDir(t, projectDir)
	store := closeOnCleanup(t, hubcore.NewArchiveStore(filepath.Join(dir, "index.db")))
	// Manually archive the canonical project even though it has a fresh session.
	if err := store.Set("", "project", project.ID, true, now); err != nil {
		t.Fatal(err)
	}
	decisions, err := store.Decisions()
	if err != nil {
		t.Fatalf("Decisions() error: %v", err)
	}
	// A fresh session for "alpha" — without the decision it would be in Projects.
	metas := []schema.SessionMeta{{
		ID:        "01ALPHA",
		UpdatedAt: now.Add(-time.Hour),
		CreatedAt: now.Add(-time.Hour),
		EnvInfo:   schema.EnvironmentInfo{WorkingDir: project.CanonicalPath},
	}}
	tree := buildTreeAtResolved(metas, nil, decisions, now)
	// The manual-archive decision must push alpha out of Projects and into ArchivedProjects.
	for _, p := range tree.Projects {
		if p.Name == "alpha" {
			t.Fatalf("alpha should not be in Projects after manual archive; got %v", tree.Projects)
		}
	}
	found := false
	for _, p := range tree.ArchivedProjects {
		if p.Name == "alpha" {
			found = true
		}
	}
	if !found {
		t.Fatalf("alpha should be in ArchivedProjects after manual archive; got %v", tree.ArchivedProjects)
	}
}

func TestArchiveDecisionsFlowIntoTreeForSession(t *testing.T) {
	// A decision on a session ID should affect that session's tier while leaving
	// the containing project active when another non-archived session exists.
	now := time.Unix(1_700_000_001, 0)
	dir := t.TempDir()
	projectDir := filepath.Join(dir, "alpha")
	project := resolveTestProjectDir(t, projectDir)
	metas := []schema.SessionMeta{
		{
			ID:        "01ALP1",
			CreatedAt: now.Add(-time.Hour),
			UpdatedAt: now.Add(-time.Hour),
			EnvInfo:   schema.EnvironmentInfo{WorkingDir: project.CanonicalPath},
		},
		{
			ID:        "01ALP2",
			CreatedAt: now.Add(-2 * time.Hour),
			UpdatedAt: now.Add(-2 * time.Hour),
			EnvInfo:   schema.EnvironmentInfo{WorkingDir: project.CanonicalPath},
		},
	}
	decisions := map[hubcore.ArchiveKey]bool{
		{Kind: "session", ID: "01ALP1"}: true,
	}
	tree := buildTreeAtResolved(metas, nil, decisions, now)
	if len(tree.Projects) != 1 {
		t.Fatalf("len(projects)=%d, want 1", len(tree.Projects))
	}
	if tree.Projects[0].Key != project.ID {
		t.Fatalf("unexpected project key = %q, want %q", tree.Projects[0].Key, project.ID)
	}
	if len(tree.Projects[0].Current) != 1 || tree.Projects[0].Current[0].ID != "01ALP2" {
		t.Fatalf("active session tier mismatch: current=%v", tree.Projects[0].Current)
	}
	if len(tree.Projects[0].Archived) != 1 || tree.Projects[0].Archived[0].ID != "01ALP1" {
		t.Fatalf("archived session tier mismatch: archived=%v", tree.Projects[0].Archived)
	}
	if len(tree.ArchivedProjects) != 0 {
		t.Fatalf("archived project should stay active with a live companion: archivedProjects=%v", tree.ArchivedProjects)
	}
}

// A host reports its own project for a session in a directory the controller
// resolves into its own checkout. Archiving the host's project, a decision
// stored under the host and the identity it reported, clears that session
// from Live, from Needs you and from the attention count: the live entry
// carries the identity the host reported, not the controller's resolution of
// the same path.
func TestNavigationArchivingAHostsProjectClearsItsLiveSession(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	// The resolver canonicalizes the temp root (/var is /private/var on
	// macOS), so the checkout is built under the canonical path the project
	// identities are derived from.
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	checkout := filepath.Join(root, "work")
	if err := os.MkdirAll(filepath.Join(checkout, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	service := filepath.Join(checkout, "z-service")
	controller := resolveTestProjectDir(t, service)
	if controller.CanonicalPath != checkout {
		t.Fatalf("the controller resolves %s to %s, want its checkout %s", service, controller.CanonicalPath, checkout)
	}
	// The host reports this directory as the root of its own project. Its ID is
	// one the host could derive from a path; it sorts after the controller's so
	// the path-keyed candidate is the controller's checkout, as in the review
	// when the host's directory lies inside that checkout.
	host := identifier.Project{ID: "zzzz-host-service-0123456789", CanonicalPath: service}
	const ref = "host-a:th_1"
	cache := &hubcore.RemoteThreadCache{}
	cache.Store(remoteThreadSnapshotForTest([]appwire.Thread{{
		ID: "th_1", Source: "host-a", CWD: service, ProjectID: host.ID, ProjectPath: service,
		CreatedAt: now.Unix(), UpdatedAt: now.Unix(),
		Status: appwire.ThreadStatus{Type: appwire.ThreadStatusAwaiting},
		Evener: appwire.EvenerThread{Ref: ref, AskPending: true},
	}}, true), nil)
	registry := appsource.NewRegistry()
	registry.Add(&offlineStubSource{scriptedAppSource: &scriptedAppSource{id: "host-a"}, online: true})
	store := closeOnCleanup(t, hubcore.NewArchiveStore(filepath.Join(root, "archive.db")))
	// The session is explicitly unarchived, so its presence in Live and Needs
	// you does not depend on how far the fixture's timestamp has aged; only the
	// host's project decision may clear it.
	if err := store.Set("", "session", "host-a:th_1", false, now); err != nil {
		t.Fatal(err)
	}
	web := NewWebServer(hubcore.WebConfig{RemoteThreadCache: cache, Archive: store})
	web.sources = registry
	// The path-keyed candidate is the controller's checkout, as it is in
	// production when the host's directory lies inside that checkout; the
	// host's own identity is what the live entry must then carry.
	if got := web.navigationSnapshotInputs(t.Context()).projects[service]; got.ID != controller.ID {
		t.Fatalf("the path-keyed project for the host's directory = %q, want the controller's checkout %q", got.ID, controller.ID)
	}
	capture := func() navigationSourceSnapshot {
		t.Helper()
		captured, err := (webNavigationSource{web: web}).Capture(t.Context(), "generation", now)
		if err != nil {
			t.Fatal(err)
		}
		return captured
	}
	inTier := func(rows []hubcore.TreeNode) bool {
		for _, row := range rows {
			if row.ID == ref {
				return true
			}
		}
		return false
	}
	before := capture()
	if !inTier(before.Inputs.Tree.Live) || !inTier(before.Inputs.Tree.NeedsYou) || before.Inputs.AttentionSummary.NeedsYou != 1 {
		t.Fatalf("before the decision: live=%v needs-you=%v attention=%+v, want the host's session awaiting in every one", inTier(before.Inputs.Tree.Live), inTier(before.Inputs.Tree.NeedsYou), before.Inputs.AttentionSummary)
	}
	if err := store.Set("host-a", "project", host.ID, true, now); err != nil {
		t.Fatal(err)
	}
	after := capture()
	if inTier(after.Inputs.Tree.Live) || inTier(after.Inputs.Tree.NeedsYou) || after.Inputs.AttentionSummary.NeedsYou != 0 {
		t.Fatalf("after archiving the host's project: live=%v needs-you=%v attention=%+v, want the session cleared from all three", inTier(after.Inputs.Tree.Live), inTier(after.Inputs.Tree.NeedsYou), after.Inputs.AttentionSummary)
	}
}

// A host's reported identity for a path is a candidate for that path only
// among the host's own sessions. The controller's session in the same path
// keeps the controller's resolution of it, even when the host's candidate for
// the path sorts ahead of the controller's, and the host's session is keyed
// by the identity it reported.
func TestNavigationControllerSessionKeepsItsOwnResolutionOfAHostSharedPath(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	checkout := filepath.Join(root, "work")
	if err := os.MkdirAll(filepath.Join(checkout, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	service := filepath.Join(checkout, "service")
	controller := resolveTestProjectDir(t, service)
	const localID = webTestSessionID
	stateDir := filepath.Join(root, "projects", "local-0123456789")
	writeSession(t, stateDir, localID, service)
	meta, err := schema.LoadSessionMeta(stateDir, localID)
	if err != nil {
		t.Fatal(err)
	}
	meta.CreatedAt, meta.UpdatedAt = now, now
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}
	past := closeOnCleanup(t, hubcore.NewPastIndex(filepath.Join(root, "projects", "*")))
	if _, err := past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	if files, err := schema.ListSessionMetaFiles(stateDir); err != nil || len(files) != 1 || !files[0].Eligible {
		t.Fatalf("meta files = %+v (err %v)", files, err)
	}
	// The host reports this path as its own worktree of another repository, under
	// an ID that sorts before any path-derived readable, so the path's selected
	// candidate is the host's rather than the controller's checkout.
	host := identifier.Project{ID: "0-0000000000", CanonicalPath: "/opt/service"}
	const remoteID = "host-a:th_1"
	cache := &hubcore.RemoteThreadCache{}
	cache.Store(remoteThreadSnapshotForTest([]appwire.Thread{{
		ID: "th_1", Source: "host-a", CWD: service, ProjectID: host.ID, ProjectPath: host.CanonicalPath,
		CreatedAt: now.Unix(), UpdatedAt: now.Unix(), Evener: appwire.EvenerThread{Ref: remoteID},
	}}, true), nil)
	registry := appsource.NewRegistry()
	registry.Add(&offlineStubSource{scriptedAppSource: &scriptedAppSource{id: "host-a"}, online: true})
	web := NewWebServer(hubcore.WebConfig{Past: past, RemoteThreadCache: cache})
	web.sources = registry
	if got := web.navigationSnapshotInputs(t.Context()).projects[service]; got.ID != host.ID {
		t.Fatalf("the path-keyed candidate for %s = %q, want the host's reported %q ahead of the controller's %q", service, got.ID, host.ID, controller.ID)
	}
	captured, err := (webNavigationSource{web: web}).Capture(t.Context(), "generation", now)
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]hubcore.TreeProject{}
	for _, row := range append(captured.Inputs.Tree.Projects, captured.Inputs.Tree.ArchivedProjects...) {
		rows[row.Key] = row
	}
	local, ok := rows[controller.ID]
	if !ok || local.WorkingDir != checkout || !slices.Contains(local.Sources, "") || len(local.Sources) != 1 {
		t.Fatalf("controller's row = %+v, want its own key %q at %s held only by the controller among %+v", local, controller.ID, checkout, rows)
	}
	remote, ok := rows[host.ID]
	if !ok || remote.WorkingDir != host.CanonicalPath || !slices.Equal(remote.Sources, []string{"host-a"}) {
		t.Fatalf("host's row = %+v, want the reported identity %q at %s held by host-a among %+v", remote, host.ID, host.CanonicalPath, rows)
	}
}

// A project favorite is stored under the source and project ID of the row it
// was set on. A host that reports a working directory as the root of its own
// project, while the controller's session there resolves to the controller's
// checkout, gives that directory two resolutions; each row's favorite is
// claimed by its own source's sessions, so the host's favorite, stored under the
// host and the identity it reported, is still presented after the next capture.
func TestFavoriteHostProjectStaysFavoritedWhenItsRootDiffersFromTheControllers(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	checkout := filepath.Join(root, "work")
	if err := os.MkdirAll(filepath.Join(checkout, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	service := filepath.Join(checkout, "service")
	controller := resolveTestProjectDir(t, service)
	const localID = webTestSessionID
	stateDir := filepath.Join(root, "projects", "local-0123456789")
	writeSession(t, stateDir, localID, service)
	meta, err := schema.LoadSessionMeta(stateDir, localID)
	if err != nil {
		t.Fatal(err)
	}
	meta.CreatedAt, meta.UpdatedAt = now, now
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}
	past := closeOnCleanup(t, hubcore.NewPastIndex(filepath.Join(root, "projects", "*")))
	if _, err := past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	// The host's ID sorts before the controller's, so the path's selected
	// candidate is the host's rather than the controller's checkout.
	host := identifier.Project{ID: "0-0000000000", CanonicalPath: "/opt/service"}
	const remoteID = "host-a:th_1"
	cache := &hubcore.RemoteThreadCache{}
	cache.Store(remoteThreadSnapshotForTest([]appwire.Thread{{
		ID: "th_1", Source: "host-a", CWD: service, ProjectID: host.ID, ProjectPath: host.CanonicalPath,
		CreatedAt: now.Unix(), UpdatedAt: now.Unix(), Evener: appwire.EvenerThread{Ref: remoteID},
	}}, true), nil)
	registry := appsource.NewRegistry()
	registry.Add(&offlineStubSource{scriptedAppSource: &scriptedAppSource{id: "host-a"}, online: true})
	favorites := closeOnCleanup(t, hubcore.NewFavoriteStore(filepath.Join(root, "favorites.db")))
	web := NewWebServer(hubcore.WebConfig{Past: past, RemoteThreadCache: cache, Favorite: favorites})
	web.sources = registry
	ctx := t.Context()
	snapshot := web.navigationSnapshotInputs(ctx)
	if got := snapshot.projects[service]; got.ID != host.ID {
		t.Fatalf("the path-keyed candidate for %s = %q, want the host's reported %q ahead of the controller's %q", service, got.ID, host.ID, controller.ID)
	}
	rows := map[string]identifier.Project{
		"":       snapshot.sessionProjects().For(localID, service),
		"host-a": snapshot.sessionProjects().For(remoteID, service),
	}
	if rows[""].ID != controller.ID || rows["host-a"].ID != host.ID {
		t.Fatalf("the two sessions' projects = controller %q, host %q; want the controller's own %q and the host's reported %q", rows[""].ID, rows["host-a"].ID, controller.ID, host.ID)
	}
	for source, project := range rows {
		if err := favorites.Set(source, "project", project.ID, true, now); err != nil {
			t.Fatal(err)
		}
	}
	captured, err := (webNavigationSource{web: web}).Capture(ctx, "generation", now)
	if err != nil {
		t.Fatal(err)
	}
	for source, project := range rows {
		if !captured.Inputs.ProjectFavorite[projectFavoriteKey(source, project.ID)] {
			t.Errorf("the favorite of the %q row %q is not presented after the capture: %v", source, project.ID, captured.Inputs.ProjectFavorite)
		}
	}
}

func TestArchiveDecisionsHelperNilSafe(t *testing.T) {
	// A WebServer whose cfg.Archive is nil must return an empty map, never panic.
	s := &WebServer{cfg: hubcore.WebConfig{}}
	got := s.archiveDecisions()
	if got == nil {
		t.Fatal("archiveDecisions() returned nil; want empty map")
	}
	if len(got) != 0 {
		t.Fatalf("archiveDecisions() returned %v; want empty map", got)
	}
}

func TestArchiveDecisionsHelperWithStore(t *testing.T) {
	dir := t.TempDir()
	projectDir := filepath.Join(dir, "beta")
	project := resolveTestProjectDir(t, projectDir)
	store := closeOnCleanup(t, hubcore.NewArchiveStore(filepath.Join(dir, "index.db")))
	if err := store.Set("", "project", project.ID, true, time.Unix(1_700_000_000, 0)); err != nil {
		t.Fatal(err)
	}
	s := &WebServer{cfg: hubcore.WebConfig{Archive: store}}
	got := s.archiveDecisions()
	if !got[hubcore.ArchiveKey{Kind: "project", ID: project.ID}] {
		t.Fatalf("archiveDecisions() missing expected decision; got %v", got)
	}
}

func TestLiveSessionGroupsBeforePastIndex(t *testing.T) {
	projectDir := filepath.Join(t.TempDir(), "foo")
	project := resolveTestProjectDir(t, projectDir)
	roster := hubcore.NewRosterWithEntries(
		hubcore.LiveEntry{Entry: rendezvous.Entry{SessionID: "01L", WorkingDir: project.CanonicalPath}, SessionID: "01L", Status: "active"},
	)
	web := newTestWebServerWithConfig(t, hubcore.WebConfig{Past: hubcore.NewPastIndex(""), Roster: roster})
	_, live, projects := web.navigationTreeInputs(context.Background())
	tree := hubBuildNavigationTree(nil, live, map[hubcore.ArchiveKey]bool{}, hubcore.SessionProjects{Local: projects, ByPath: projects})
	if len(tree.Projects) != 1 {
		t.Fatalf("projects = %d, want 1: %+v", len(tree.Projects), tree.Projects)
	}
	if tree.Projects[0].Key != project.ID {
		t.Fatalf("project key = %q, want canonical ID %q", tree.Projects[0].Key, project.ID)
	}
	if sessions := tree.Projects[0].Current; len(sessions) != 1 || sessions[0].ID != "01L" {
		t.Fatalf("current sessions = %+v, want the live session", sessions)
	}
	lazy, ok := hubcore.BuildProjectTreeAt(nil, live, map[hubcore.ArchiveKey]bool{}, time.Now(), project.ID)
	if !ok {
		t.Fatalf("lazy project lookup did not find live project %q", project.ID)
	}
	if sessions := lazy.Current; len(sessions) != 1 || sessions[0].ID != "01L" {
		t.Fatalf("lazy current sessions = %+v, want the live session", sessions)
	}
}

func TestNavigationTreeInputsUsesRemoteCarriedProject(t *testing.T) {
	projectDir := filepath.Join(t.TempDir(), "remote-project")
	project := resolveTestProjectDir(t, projectDir)
	cache := &hubcore.RemoteThreadCache{}
	cache.Store(remoteThreadSnapshotForTest([]appwire.Thread{{
		ID:          "remote-thread",
		Source:      "remote",
		CWD:         filepath.Join(project.CanonicalPath, "linked-worktree"),
		ProjectID:   project.ID,
		ProjectPath: project.CanonicalPath,
		Status:      appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
	}}, true), nil)
	web := newTestWebServerWithConfig(t, hubcore.WebConfig{RemoteThreadCache: cache})

	_, live, _ := web.navigationTreeInputs(t.Context())
	if len(live) != 1 {
		t.Fatalf("live entries = %d, want 1", len(live))
	}
	if live[0].Project != project {
		t.Fatalf("remote carried project = %+v, want %+v", live[0].Project, project)
	}
}

func TestRemoteIdleNavigationPreservesWhetherSessionHasRun(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "remote-history-0000000000")
	now := time.Unix(1_700_000_000, 0).UTC()
	fixtures := []struct {
		id                 string
		turnCount          int
		acceptedInputTurns int
		wantDormant        bool
	}{
		{turnCount: 2},
		{acceptedInputTurns: 1},
		{wantDormant: true},
	}
	for i := range fixtures {
		id, err := identifier.NewSessionID()
		if err != nil {
			t.Fatal(err)
		}
		fixtures[i].id = id
		if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{
			ID:                 id,
			CreatedAt:          now,
			UpdatedAt:          now,
			TurnCount:          fixtures[i].turnCount,
			AcceptedInputTurns: fixtures[i].acceptedInputTurns,
		}); err != nil {
			t.Fatalf("save %s: %v", id, err)
		}
	}
	cfg := hubcore.WebConfig{Past: newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))}
	listed := make([]appwire.Thread, 0, len(fixtures))
	for _, fixture := range fixtures {
		thread, err := mergePastMetadataForList(t.Context(), cfg, "local", appwire.Thread{
			ID:        fixture.id,
			SessionID: fixture.id,
			Source:    "local",
			Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
			Evener:    appwire.EvenerThread{Ref: "local:" + fixture.id},
		})
		if err != nil {
			t.Fatalf("merge %s: %v", fixture.id, err)
		}
		thread.Source = "remote"
		thread.Evener.Ref = "remote:" + fixture.id
		listed = append(listed, thread)
	}
	// Remote hosts cross a real JSON boundary before their rows enter the cache.
	wire, err := json.Marshal(listed)
	if err != nil {
		t.Fatal(err)
	}
	var received []appwire.Thread
	if err := json.Unmarshal(wire, &received); err != nil {
		t.Fatal(err)
	}
	cache := &hubcore.RemoteThreadCache{}
	cache.Store(hubcore.RemoteThreadSnapshot{Threads: received, Complete: true}, nil)
	web := newTestWebServerWithConfig(t, hubcore.WebConfig{RemoteThreadCache: cache})
	metas, live, _ := web.navigationTreeInputs(t.Context())
	tree := buildTreeAtResolved(metas, live, nil, now)

	got := make(map[string][]bool)
	for _, row := range tree.Live {
		got[row.ID] = append(got[row.ID], row.Dormant)
	}
	for _, project := range tree.Projects {
		for _, row := range project.Current {
			got[row.ID] = append(got[row.ID], row.Dormant)
		}
	}
	for _, fixture := range fixtures {
		ref := "remote:" + fixture.id
		rows := got[ref]
		if len(rows) != 2 {
			t.Errorf("%s appears in %d merged idle navigation rows, want live and project rows", ref, len(rows))
		}
		for _, dormant := range rows {
			if dormant != fixture.wantDormant {
				t.Errorf("%s dormant = %v, want %v", ref, dormant, fixture.wantDormant)
			}
		}
	}
}

func (s *WebServer) navigationTreeInputs(ctx context.Context) ([]schema.SessionMeta, []hubcore.LiveEntry, map[string]identifier.Project) {
	snapshot := s.navigationSnapshot(ctx)
	return snapshot.metas, snapshot.live, snapshot.projects
}

// A remote source in the registry feeds the navigation tree inputs, the
// remote thread snapshot (with a ref on every row) and the source manifest.
func TestRemoteRegistrySourceFeedsNavigationInputsAndThreadSnapshot(t *testing.T) {
	stamp := int64(1_700_000_000)
	thread := appwire.Thread{
		ID: "thread-1", SessionID: "thread-1", Source: "remote", Name: "remote title",
		CWD: "/work/project", ModelProvider: "provider/model", CreatedAt: stamp - 10, UpdatedAt: stamp,
		Status: appwire.ThreadStatus{Type: "active"},
		Turns:  []appwire.Turn{{ID: "turn-1", Status: appwire.TurnStatusCompleted}},
		Evener: appwire.EvenerThread{Ref: "remote:thread-1", ActiveTurnID: "turn-2",
			Capabilities: appwire.ThreadCapabilities{Send: true, Steer: true, Interrupt: true, Clear: true, Shutdown: true, Queue: true},
			Usage:        &appwire.EvenerUsage{InputTokens: 2, OutputTokens: 3, TotalTokens: 5}},
	}
	web := newTestWebServerWithConfig(t, hubcore.WebConfig{})
	registry := appsource.NewRegistry()
	registry.Add(&scriptedAppSource{id: "remote", thread: thread})
	web.sources = registry

	metas, live, _ := web.navigationTreeInputs(t.Context())
	if len(metas) != 1 || len(live) != 1 {
		t.Fatalf("navigation inputs: metas=%d live=%d, want one of each for the remote thread", len(metas), len(live))
	}
	threads := web.refreshRemoteThreadSnapshot(t.Context()).threads
	if len(threads) != 1 || threads[0].ID != "thread-1" || threads[0].Evener.Ref != "remote:thread-1" {
		t.Fatalf("remote thread snapshot = %+v, want the remote thread with its ref", threads)
	}
	var manifest []string
	for _, source := range web.apiTreeSources() {
		manifest = append(manifest, source.ID)
	}
	if !slices.Equal(manifest, []string{"local", "remote"}) {
		t.Fatalf("source manifest = %v, want local and remote", manifest)
	}
}

func TestMergeFavoriteAuthorityQuality(t *testing.T) {
	const (
		complete   = hubcore.FavoriteAuthorityComplete
		incomplete = hubcore.FavoriteAuthorityIncomplete
		ambiguous  = hubcore.FavoriteAuthorityAmbiguous
	)
	var zero hubcore.FavoriteAuthorityQuality
	for _, tc := range []struct {
		name        string
		left, right hubcore.FavoriteAuthorityQuality
		want        hubcore.FavoriteAuthorityQuality
	}{
		{"ambiguous beats complete on the right", complete, ambiguous, ambiguous},
		{"ambiguous beats incomplete on the right", incomplete, ambiguous, ambiguous},
		{"ambiguous beats ambiguous", ambiguous, ambiguous, ambiguous},
		{"ambiguous beats complete on the left", ambiguous, complete, ambiguous},
		{"ambiguous beats incomplete on the left", ambiguous, incomplete, ambiguous},
		{"incomplete beats complete on the right", incomplete, complete, incomplete},
		{"incomplete beats complete on the left", complete, incomplete, incomplete},
		{"both complete stays complete", complete, complete, complete},
		{"an unset quality is incomplete", zero, zero, incomplete},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := mergeFavoriteAuthorityQuality(tc.left, tc.right); got != tc.want {
				t.Fatalf("merge(%v, %v) = %v, want %v", tc.left, tc.right, got, tc.want)
			}
		})
	}
}

func TestFavoriteProjectSourceClaim(t *testing.T) {
	snap := navigationSnapshot{remoteOwnership: map[string]favoriteRemoteOwnership{
		"remote1:s1": {sourceID: "remote1", complete: true},
		"remote2:s2": {sourceID: "", complete: false},
	}}
	for id, want := range map[string]string{
		"remote1:s1": "remote1",
		"remote2:s2": "remote-incomplete",
		"local:s1":   "local",
	} {
		if got := favoriteProjectSourceClaim(id, snap); got != want {
			t.Errorf("claim(%q) = %q, want %q", id, got, want)
		}
	}
}

// A favorite is only complete when its authority is: a remote one needs
// complete ownership that names the ref's own source, and that source's
// complete snapshot has to contain the thread.
func TestFavoriteSessionSourceQuality(t *testing.T) {
	const (
		complete   = hubcore.FavoriteAuthorityComplete
		incomplete = hubcore.FavoriteAuthorityIncomplete
	)
	owned := func(sourceID string, complete bool) map[string]favoriteRemoteOwnership {
		return map[string]favoriteRemoteOwnership{"remote1:s1": {sourceID: sourceID, complete: complete}}
	}
	source := func(complete bool, threads ...appwire.Thread) map[string]hubcore.RemoteSourceSnapshot {
		return map[string]hubcore.RemoteSourceSnapshot{"remote1": {Complete: complete, Threads: threads}}
	}
	thread := func(id, src string) appwire.Thread {
		return appwire.Thread{ID: id, Source: src, Evener: appwire.EvenerThread{Ref: "remote1:" + id}}
	}
	for _, tc := range []struct {
		name      string
		id        string
		ownership map[string]favoriteRemoteOwnership
		sources   map[string]hubcore.RemoteSourceSnapshot
		failed    map[string]struct{}
		want      hubcore.FavoriteAuthorityQuality
	}{
		{name: "empty id", id: "", want: incomplete},
		{name: "id whose source failed to load", id: "remote1:s1", failed: map[string]struct{}{"remote1:s1": {}}, want: incomplete},
		{name: "local id", id: "local:s1", want: complete},
		{name: "remote with incomplete ownership", id: "remote1:s1", ownership: owned("remote1", false), sources: source(true, thread("s1", "remote1")), want: incomplete},
		{name: "remote id that is not a ref", id: "not-a-ref", ownership: map[string]favoriteRemoteOwnership{"not-a-ref": {sourceID: "remote1", complete: true}}, want: incomplete},
		{name: "ownership names another source", id: "remote1:s1", ownership: owned("remote2", true), sources: source(true, thread("s1", "remote1")), want: incomplete},
		{name: "source not in the snapshot", id: "remote1:s1", ownership: owned("remote1", true), sources: map[string]hubcore.RemoteSourceSnapshot{}, want: incomplete},
		{name: "source snapshot incomplete", id: "remote1:s1", ownership: owned("remote1", true), sources: source(false, thread("s1", "remote1")), want: incomplete},
		{name: "snapshot has the thread", id: "remote1:s1", ownership: owned("remote1", true), sources: source(true, thread("s1", "remote1")), want: complete},
		{name: "snapshot lacks the thread", id: "remote1:s1", ownership: owned("remote1", true), sources: source(true, thread("other", "remote1")), want: incomplete},
		{name: "snapshot thread belongs to another source", id: "remote1:s1", ownership: owned("remote1", true), sources: source(true, thread("s1", "other")), want: incomplete},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := favoriteSessionSourceQuality(tc.id, tc.ownership, favoriteRemoteMembers(tc.sources), tc.failed); got != tc.want {
				t.Fatalf("quality = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestFavoriteSessionAliases(t *testing.T) {
	const id = "02wMz5Txv1C3Hut0M8GCeB"
	for _, tc := range []struct {
		name string
		in   string
		want []string
	}{
		{"local ref", "local:" + id, []string{"local:" + id, id}},
		{"bare id", id, []string{id, "local:" + id}},
		{"remote ref", "remote1:s1", []string{"remote1:s1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := favoriteSessionAliases(tc.in); !slices.Equal(got, tc.want) {
				t.Fatalf("aliases = %v, want exact ordered aliases %v", got, tc.want)
			}
		})
	}
}

func TestAddNavigationProjectCandidate(t *testing.T) {
	t.Run("a path or project id that is empty adds nothing", func(t *testing.T) {
		candidates := map[string]map[string]identifier.Project{}
		addNavigationProjectCandidate(candidates, "", identifier.Project{ID: "p1"})
		addNavigationProjectCandidate(candidates, "/path", identifier.Project{})
		if len(candidates) != 0 {
			t.Fatalf("candidates = %#v, want none", candidates)
		}
	})
	t.Run("a project is keyed by id and canonical path under its path", func(t *testing.T) {
		candidates := map[string]map[string]identifier.Project{}
		project := identifier.Project{ID: "p1", CanonicalPath: "/path"}
		addNavigationProjectCandidate(candidates, "/path", project)
		want := map[string]map[string]identifier.Project{"/path": {"p1\x00/path": project}}
		if !reflect.DeepEqual(candidates, want) {
			t.Fatalf("candidates = %#v, want %#v", candidates, want)
		}
	})
}

func TestSelectNavigationProjects(t *testing.T) {
	a := identifier.Project{ID: "a", CanonicalPath: "/path"}
	b := identifier.Project{ID: "b", CanonicalPath: "/path"}
	t.Run("two identities on one path select the first by key", func(t *testing.T) {
		projects := selectNavigationProjects(map[string]map[string]identifier.Project{
			"/path": {"b\x00/path": b, "a\x00/path": a},
		})
		if want := map[string]identifier.Project{"/path": a}; !reflect.DeepEqual(projects, want) {
			t.Fatalf("projects = %#v, want %#v", projects, want)
		}
	})
	t.Run("a path without candidates selects nothing", func(t *testing.T) {
		if projects := selectNavigationProjects(map[string]map[string]identifier.Project{"/path": {}}); len(projects) != 0 {
			t.Fatalf("projects=%#v, want empty", projects)
		}
	})
}

// The local source is always listed and always labeled, with the host's own
// name when the server knows it.
func TestAPITreeSourcesLabelsTheLocalSource(t *testing.T) {
	for _, hostName := range []string{"magic-kingdom", ""} {
		web := NewWebServer(hubcore.WebConfig{HubAddr: "127.0.0.1:9180", LocalHostName: hostName})
		sources := web.apiTreeSources()
		if len(sources) != 1 {
			t.Fatalf("host %q: sources = %#v, want only the local source", hostName, sources)
		}
		local := sources[0]
		if local.ID != "local" || local.Kind != "local" || !local.Online || !local.ThreadStartIdempotency {
			t.Fatalf("host %q: local source = %#v", hostName, local)
		}
		if strings.TrimSpace(local.Label) == "" || !strings.Contains(local.Label, hostName) {
			t.Fatalf("host %q: local label = %q, want a non-blank label naming the host", hostName, local.Label)
		}
	}
}

// Sessions that ran inside worktrees which have since been deleted must stay
// in their original project: the past index already recorded each meta under
// the canonical project's state dir, so a dead working directory is not a
// reason to mint a phantom "no-project" group named after the worktree leaf.
// Two distinct dead lanes of the SAME project make the failure mode visible
// pre-fix: two archived stubs sharing Key "no-project", which the rail then
// hydrates from a single navigation project-read detail — the
// replicated archived rows this regression test guards.
func TestAPITreeDeletedWorktreeSessionsStayInOriginalProject(t *testing.T) {
	root := t.TempDir()
	main := filepath.Join(root, "evener")
	if err := os.MkdirAll(main, 0o755); err != nil {
		t.Fatal(err)
	}
	// Neither lane ever exists on disk during the tree build: both worktrees
	// were removed after their sessions ended.
	deadA := filepath.Join(main, ".claude", "worktrees", "webui-workspace-shell")
	deadB := filepath.Join(root, "state", "worktrees", "scratchpad")
	mainProject, err := identifier.ResolveProject(main)
	if err != nil {
		t.Fatal(err)
	}

	stateRoot := t.TempDir()
	projectDir := filepath.Join(stateRoot, mainProject.ID)
	old := time.Now().Add(-20 * 24 * time.Hour) // auto-archived
	seed := func(workingDir string, age time.Duration) string {
		id := hubtest.SessionID(t)
		meta := schema.SessionMeta{
			ID:        id,
			CreatedAt: old.Add(-age),
			UpdatedAt: old.Add(-age),
			EnvInfo:   schema.EnvironmentInfo{WorkingDir: workingDir},
		}
		if err := schema.SaveSessionMeta(projectDir, meta); err != nil {
			t.Fatal(err)
		}
		return id
	}
	seed(main, 2*time.Hour)
	seed(deadA, time.Hour)
	seed(deadB, 0)

	past := newRebuiltPastIndex(t, filepath.Join(stateRoot, "*"))
	web := newTestWebServerWithConfig(t, hubcore.WebConfig{Past: past, RemoteThreadCache: &hubcore.RemoteThreadCache{}})
	snapshot := web.navigationSnapshotInputs(t.Context())
	tree := hubBuildNavigationTree(snapshot.metas, snapshot.live, map[hubcore.ArchiveKey]bool{}, snapshot.sessionProjects())

	if len(tree.Projects) != 0 {
		t.Fatalf("all sessions archived, want no active projects, got %+v", tree.Projects)
	}
	if len(tree.ArchivedProjects) != 1 {
		t.Fatalf("want the three sessions in ONE archived project, got %d: %+v", len(tree.ArchivedProjects), tree.ArchivedProjects)
	}
	p := tree.ArchivedProjects[0]
	if p.Key != mainProject.ID {
		t.Errorf("Key = %q, want canonical %q", p.Key, mainProject.ID)
	}
	if p.Name != "evener" {
		t.Errorf("Name = %q, want the original project's name %q, not a worktree leaf", p.Name, "evener")
	}
	if got := p.TotalSessionCount(); got != 3 {
		t.Errorf("TotalSessionCount = %d, want 3", got)
	}
}

func TestProjectDeletionOwnershipErrorWrappedMessage(t *testing.T) {
	inner := errors.New("some failure")
	e := projectDeletionOwnershipError{Err: inner}
	if e.Error() != "some failure" {
		t.Fatalf("wrapped error should delegate, got %q", e.Error())
	}
	if !errors.Is(e, inner) {
		t.Fatal("Unwrap should return the inner error")
	}
}

func TestProjectDeletionOwnershipErrorUnwrapNil(t *testing.T) {
	e := projectDeletionOwnershipError{Live: true}
	if e.Unwrap() != nil {
		t.Fatal("Unwrap on Live-only error should return nil")
	}
}

func TestProjectDeletionStateDirFromMap(t *testing.T) {
	s := &WebServer{}
	got := s.projectDeletionStateDir("", "proj", "thread1", map[string]string{"thread1": "/custom/state"})
	if got != "/custom/state" {
		t.Fatalf("expected /custom/state, got %q", got)
	}
}

func TestProjectDeletionStateDirFromConfig(t *testing.T) {
	s := &WebServer{cfg: hubcore.WebConfig{StateDir: "/data"}}
	got := s.projectDeletionStateDir("", "proj", "thread1", nil)
	if got != filepath.Join("/data", "projects", "proj") { //nolint:gocritic // test needs absolute path
		t.Fatalf("expected /data/projects/proj, got %q", got)
	}
}

func TestProjectDeletionStateDirEmptyWhenNoConfig(t *testing.T) {
	s := &WebServer{}
	got := s.projectDeletionStateDir("", "proj", "thread1", nil)
	if got != "" {
		t.Fatalf("expected empty, got %q", got)
	}
}

func TestRemoveProjectSessionDaemonLogNoRunDir(t *testing.T) {
	if err := removeProjectSessionDaemonLog("", "session-abc"); err != nil {
		t.Fatalf("empty runDir should be no-op, got %v", err)
	}
}

func TestRemoveProjectSessionDaemonLogMissingFile(t *testing.T) {
	dir := t.TempDir()
	if err := removeProjectSessionDaemonLog(dir, webTestSessionID); err != nil {
		t.Fatalf("missing daemon log should not error, got %v", err)
	}
}

func TestRemoveProjectSessionDaemonLogRemovesFile(t *testing.T) {
	dir := t.TempDir()
	logDir := filepath.Join(dir, daemonLogDirName)
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(logDir, daemonLogName(webTestSessionID))
	if err := os.WriteFile(logPath, []byte("log"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := removeProjectSessionDaemonLog(dir, webTestSessionID); err != nil {
		t.Fatalf("remove failed: %v", err)
	}
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Fatal("daemon log should be removed")
	}
}

func TestRemoveProjectSessionRendezvousNoRunDir(t *testing.T) {
	if err := removeProjectSessionRendezvous("", "s1"); err != nil {
		t.Fatalf("empty runDir should be no-op, got %v", err)
	}
}

func TestRemoveProjectSessionRendezvousEmptyDir(t *testing.T) {
	dir := t.TempDir()
	if err := removeProjectSessionRendezvous(dir, "s1"); err != nil {
		t.Fatalf("empty rendezvous dir should not error, got %v", err)
	}
}

func TestRemoveProjectSessionRendezvousRemovesEntry(t *testing.T) {
	dir := t.TempDir()
	entry := rendezvous.Entry{PID: 12345, SessionID: "s1", ThreadID: "s1"}
	if _, err := rendezvous.Write(dir, entry); err != nil {
		t.Fatalf("rendezvous.Write: %v", err)
	}
	entries, err := rendezvous.List(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 entry, got %v %v", entries, err)
	}
	if err := removeProjectSessionRendezvous(dir, "s1"); err != nil {
		t.Fatalf("remove failed: %v", err)
	}
	entries, err = rendezvous.List(dir)
	if err != nil {
		t.Fatalf("list after remove: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected 0 entries after removal, got %d", len(entries))
	}
}

func TestRemoveFlatProjectSessionArtifactsInvalidID(t *testing.T) {
	if err := removeFlatProjectSessionArtifacts("/tmp", "invalid session id"); err == nil {
		t.Fatal("invalid session ID should error")
	}
}

func TestRemoveFlatProjectSessionArtifactsMissingDir(t *testing.T) {
	if err := removeFlatProjectSessionArtifacts(filepath.Join(t.TempDir(), "nonexistent"), webTestSessionID); err != nil {
		t.Fatalf("missing dir should not error, got %v", err)
	}
}

func TestRemoveFlatProjectSessionArtifactsRemovesFlatFiles(t *testing.T) {
	dir := t.TempDir()
	for _, suffix := range []string{".meta.json", ".transcript.jsonl", ".log.jsonl"} {
		if err := os.WriteFile(filepath.Join(dir, webTestSessionID+suffix), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, webTestSessionID+".api.jsonl"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, webTestSessionID), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := removeFlatProjectSessionArtifacts(dir, webTestSessionID); err != nil {
		t.Fatalf("remove failed: %v", err)
	}

	for _, suffix := range []string{".meta.json", ".transcript.jsonl", ".log.jsonl"} {
		if _, err := os.Stat(filepath.Join(dir, webTestSessionID+suffix)); !os.IsNotExist(err) {
			t.Fatalf("flat artifact %s should be removed", suffix)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, webTestSessionID+".api.jsonl")); err != nil {
		t.Fatalf(".api.jsonl should NOT be removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, webTestSessionID)); err != nil {
		t.Fatalf("subdirectory should NOT be removed: %v", err)
	}
}

// A session a live daemon owns, or whose API log another process holds, is
// skipped as live whatever ownership error rode along; any other ownership
// failure is not a live skip.
func TestOwnershipSkipClassifiesLiveOwners(t *testing.T) {
	t.Parallel()
	probeFailed := errors.New("ownership probe failed")
	for _, tc := range []struct {
		name     string
		err      projectDeletionOwnershipError
		wantLive bool
	}{
		{name: "live owner", err: projectDeletionOwnershipError{ThreadID: "s1", Live: true}, wantLive: true},
		{name: "live owner with a probe error", err: projectDeletionOwnershipError{ThreadID: "s1", Live: true, Err: probeFailed}, wantLive: true},
		{name: "API log held", err: projectDeletionOwnershipError{ThreadID: "s1", Err: fmt.Errorf("open: %w", llm.ErrAPILogTargetLocked)}, wantLive: true},
		{name: "other failure", err: projectDeletionOwnershipError{ThreadID: "s1", Err: probeFailed}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			skip := ownershipSkip("s1", &tc.err)
			if skip.ID != "s1" {
				t.Fatalf("skip = %+v, want session s1", skip)
			}
			if live := skip.Kind == appwire.SkipKindLive; live != tc.wantLive {
				t.Fatalf("skip = %+v, live = %v, want %v", skip, live, tc.wantLive)
			}
			if !tc.wantLive && !strings.Contains(skip.Reason, probeFailed.Error()) {
				t.Fatalf("skip = %+v, want the ownership failure as its reason", skip)
			}
		})
	}
}

func TestScrubSessionDecisionsNoStores(t *testing.T) {
	s := &WebServer{}
	errs := s.scrubSessionDecisions("s1")
	if len(errs) != 0 {
		t.Fatalf("no stores should produce no errors, got %v", errs)
	}
}

// A scrub that cannot clear one of the hub's stores reports it instead of
// claiming the session's traces are gone. A database path under a regular file
// cannot be opened, and a closed search index cannot be written.
func TestScrubSessionDecisionsReportsEachStoreItCannotClear(t *testing.T) {
	t.Parallel()
	blocker := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	unreachable := filepath.Join(blocker, "index.db")
	search, err := hubcore.OpenMessageSearch(filepath.Join(t.TempDir(), "search.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := search.Close(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		cfg  hubcore.WebConfig
	}{
		{name: "archive", cfg: hubcore.WebConfig{Archive: closeOnCleanup(t, hubcore.NewArchiveStore(unreachable))}},
		{name: "favorite", cfg: hubcore.WebConfig{Favorite: closeOnCleanup(t, hubcore.NewFavoriteStore(unreachable))}},
		{name: "seen marker", cfg: hubcore.WebConfig{SessionSeen: closeOnCleanup(t, hubcore.NewSessionSeenStore(unreachable))}},
		{name: "message search", cfg: hubcore.WebConfig{MessageSearch: search}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &WebServer{cfg: tc.cfg}
			if errs := s.scrubSessionDecisions("s1"); len(errs) == 0 {
				t.Fatal("scrubbing a store that cannot be cleared reported no error")
			}
		})
	}
}

func TestArchiveNavigationSessionPublication(t *testing.T) {
	for _, tc := range []struct {
		name, ref                          string
		hookFirst, pendingBroad, wantBroad bool
		noDelta                            bool
	}{
		{name: "local receipt", ref: "local:root"},
		{name: "remote broadcast first", ref: "host-a:root", hookFirst: true},
		{name: "independent broad change", ref: "local:root", pendingBroad: true, wantBroad: true},
		{name: "unknown without a change", ref: "local:unknown", noDelta: true},
		{name: "unknown broadcast first", ref: "local:unknown", hookFirst: true, wantBroad: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := newAttentionPokeFixture(t)
			project, err := identifier.ResolveProject(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			r.past.SeedForTest([]schema.SessionMeta{{ID: "root", UpdatedAt: now, CreatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: project.CanonicalPath}}})
			r.remoteCache.Store(remoteThreadSnapshotForTest([]appwire.Thread{{
				ID: "root", Source: "host-a", CWD: project.CanonicalPath, ProjectID: project.ID, ProjectPath: project.CanonicalPath,
				Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive}, UpdatedAt: now.Unix(),
			}}, true), nil)
			web := newTestWebServerWithConfig(t, hubcore.WebConfig{Archive: r.archive, Past: r.past, RemoteThreadCache: r.remoteCache, Inputs: r.inputs})
			r.wireNavigationInvalidation(web)
			known := tc.ref
			if tc.ref == "local:unknown" {
				known = "local:root"
			}
			before := remoteLocationData(t, remoteLocationRead(t, web, known, nil))
			if before.ProjectKey == "" || before.Session.Archived {
				t.Fatalf("initial placement = %+v", before)
			}
			if tc.pendingBroad {
				web.navigation.Invalidate(navigationChangeHint{AllLoadedProjects: true})
			}
			cfg := web.cfg
			if tc.hookFirst {
				// Run the scheduler after persistence and before the handler's own refresh.
				cfg.ScratchReconcile = func() {
					if known != tc.ref {
						if err := r.archive.Set("", "session", "root", true, now); err != nil {
							t.Fatal(err)
						}
					}
					web.navigation.refreshPending(t.Context())
				}
			}
			response, err := archiveSet(t.Context(), cfg, web.sources, web.navigation, appwire.ArchiveParams{Kind: appwire.ArchiveTargetSession, ID: tc.ref, Archived: true})
			if err != nil || !response.OK || response.NavigationDeferred {
				t.Fatalf("response=%+v err=%v", response, err)
			}
			web.navigation.refreshPending(t.Context())
			events := web.navigation.DrainPublications()
			if tc.noDelta {
				if len(response.Navigation.Targets) != 0 || len(events) != 0 {
					t.Fatalf("absent session receipt=%+v events=%+v", response.Navigation, events)
				}
				return
			}
			if len(events) != 1 || !hasNavigationTarget(events[0].Targets, appwire.NavigationTargetProject, before.ProjectKey) {
				t.Fatalf("publications=%+v, want one update for %s", events, before.ProjectKey)
			}
			broad := slices.ContainsFunc(events[0].Targets, func(target appwire.NavigationInvalidationTarget) bool {
				return target.Kind == appwire.NavigationTargetAllLoadedProjects
			})
			if broad != tc.wantBroad || (len(response.Navigation.Targets) == 0) != tc.hookFirst ||
				(!tc.hookFirst && !slices.Equal(response.Navigation.Targets, events[0].Targets)) {
				t.Fatalf("receipt=%+v publication=%+v", response.Navigation, events[0])
			}
			if !remoteLocationData(t, remoteLocationRead(t, web, known, nil)).Session.Archived {
				t.Fatal("archive did not change the session placement")
			}
		})
	}
}

func TestAppWireArchiveNavigationTicketConvergesWithPublisherBroadcast(t *testing.T) {
	root := t.TempDir()
	projectDir := filepath.Join(root, "project")
	project := resolveTestProjectDir(t, projectDir)
	source := newTestNavigationSource(time.Unix(1_700_000_000, 0).UTC())
	source.mu.Lock()
	source.inputs.Tree.Projects[0].Key = project.ID
	source.mu.Unlock()
	r, _ := newAttentionPokeFixture(t)
	web := newTestWebServerWithConfig(t, hubcore.WebConfig{Archive: r.archive})
	web.navigation = newTestNavigationService(t, source)
	r.wireNavigationInvalidation(web)
	web.appRPC = newHubAppServerWithNavigation(web.cfg, web.sources, web.navigation, web.resolveTopLevelSessionRef)

	// Prime the retained snapshot, then make the real archive handler observe
	// a changed navigation source. No scheduler or wall-clock synchronization
	// is involved: Refresh owns the ticket and publication atomically.
	if _, err := web.navigation.readV3(t.Context(), navigationResourceKey{Kind: navigationResourceManifest}, nil); err != nil {
		t.Fatal(err)
	}
	recorder := &navigationPublisherRecorder{seen: make(chan struct{}, 2)}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		runNavigationPublisher(ctx, web.navigation, recorder)
		close(done)
	}()
	source.changeTitle("changed")
	response, err := dispatchArchiveSet(t, web, appwire.ArchiveParams{
		Kind:       appwire.ArchiveTargetProject,
		ID:         project.ID,
		WorkingDir: project.CanonicalPath,
		Archived:   true,
	})
	if err != nil {
		t.Fatalf("archive project: %v", err)
	}
	waitNavigationSignal(t, recorder.seen, "archive navigation broadcast")
	methods, payloads := recorder.snapshot()
	if len(methods) != 1 || methods[0] != appwire.NotifyEvenerNavigationInvalidated || len(payloads) != 1 {
		t.Fatalf("broadcasts=%v payloads=%+v, want one navigation frame", methods, payloads)
	}
	publication := payloads[0]
	responseTargets := append([]appwire.NavigationInvalidationTarget(nil), response.Navigation.Targets...)
	if publication.GenerationID != response.Navigation.GenerationID || !reflect.DeepEqual(responseTargets, publication.Targets) {
		t.Fatalf("response navigation=%+v broadcast=%+v", response.Navigation, publication)
	}
	if len(publication.Targets) != 1 || publication.Targets[0].Kind != appwire.NavigationTargetProject || publication.Targets[0].ProjectKey != project.ID {
		t.Fatalf("publication targets=%+v", publication.Targets)
	}
	if publication.Targets[0].Revision == 0 {
		t.Fatalf("scoped archive target has zero revision: %+v", publication.Targets[0])
	}
	if replay := web.navigation.DrainPublications(); len(replay) != 0 {
		t.Fatalf("publisher replayed events: %+v", replay)
	}
	cancel()
	waitNavigationSignal(t, done, "navigation publisher shutdown")
}

func TestAppWireArchiveNavigationNoOpAndUnknownProjectSemantics(t *testing.T) {
	source := newTestNavigationSource(time.Unix(1_700_000_000, 0).UTC())
	dir := t.TempDir()
	web := newTestWebServerWithConfig(t, hubcore.WebConfig{
		Favorite: closeOnCleanup(t, hubcore.NewFavoriteStore(dir+"/favorites.db")),
		Archive:  closeOnCleanup(t, hubcore.NewArchiveStore(dir+"/archive.db")),
	})
	web.navigation = newTestNavigationService(t, source)
	web.appRPC = newHubAppServerWithNavigation(web.cfg, web.sources, web.navigation, web.resolveTopLevelSessionRef)
	if _, err := web.navigation.readV3(t.Context(), navigationResourceKey{Kind: navigationResourceManifest}, nil); err != nil {
		t.Fatal(err)
	}
	initialGeneration := web.navigation.Capability().GenerationID

	// The first request changes the favorite store but not navigation. This is
	// the R39 no-op contract: an independent refresh flight returns empty and
	// emits no typed invalidation.
	first, err := dispatchFavoriteSet(t, web.appRPC, appwire.FavoriteSetParams{Kind: "project", ID: "p1", Favorited: true})
	if err != nil {
		t.Fatalf("first favorite: %v", err)
	}
	if first.Navigation.GenerationID != initialGeneration || len(first.Navigation.Targets) != 0 || len(web.navigation.DrainPublications()) != 0 {
		t.Fatalf("no-op response/events: response=%+v events=%+v", first.Navigation, web.navigation.DrainPublications())
	}
	repeated, err := dispatchFavoriteSet(t, web.appRPC, appwire.FavoriteSetParams{Kind: "project", ID: "p1", Favorited: true})
	if err != nil {
		t.Fatalf("repeat favorite: %v", err)
	}
	if repeated.Navigation.GenerationID != initialGeneration || len(repeated.Navigation.Targets) != 0 || len(web.navigation.DrainPublications()) != 0 {
		t.Fatalf("repeat favorite response/events: response=%+v events=%+v", repeated.Navigation, web.navigation.DrainPublications())
	}

	// Unknown sessions use the handler's unscoped hint. The
	// source still has a real p1 semantic change, so commitTargets may retain
	// both the precise project and the wildcard target; requiring wildcard
	// alone would incorrectly weaken the target assertion.
	source.changeTitle("unknown-session-check")
	response, err := dispatchArchiveSet(t, web, appwire.ArchiveParams{
		Kind:     appwire.ArchiveTargetSession,
		ID:       "unknown-session",
		Archived: true,
	})
	if err != nil {
		t.Fatalf("archive session: %v", err)
	}
	if !response.OK {
		t.Fatalf("unknown response = %+v, want success", response)
	}
	published := web.navigation.DrainPublications()
	responseTargets := append([]appwire.NavigationInvalidationTarget(nil), response.Navigation.Targets...)
	if len(published) != 1 || response.Navigation.GenerationID != published[0].GenerationID || !reflect.DeepEqual(responseTargets, published[0].Targets) {
		t.Fatalf("unknown convergence response=%+v publication=%+v", response.Navigation, published)
	}
	if len(published[0].Targets) != 2 {
		t.Fatalf("unknown session targets=%+v, want exactly project then wildcard", published[0].Targets)
	}
	projectTarget, wildcardTarget := published[0].Targets[0], published[0].Targets[1]
	if projectTarget.Kind != appwire.NavigationTargetProject || projectTarget.ProjectKey != "p1" || projectTarget.Revision == 0 {
		t.Fatalf("first unknown-session target=%+v, want p1 with nonzero revision", projectTarget)
	}
	if wildcardTarget.Kind != appwire.NavigationTargetAllLoadedProjects || wildcardTarget.Revision != 0 {
		t.Fatalf("second unknown-session target=%+v, want all_loaded_projects revision 0", wildcardTarget)
	}

	// Repeating the same AppWire request without another source change is
	// an independent no-op flight: the successful response remains R39-empty
	// and no second typed event is published.
	repeat, err := dispatchArchiveSet(t, web, appwire.ArchiveParams{
		Kind:     appwire.ArchiveTargetSession,
		ID:       "unknown-session",
		Archived: true,
	})
	if err != nil {
		t.Fatalf("repeat archive session: %v", err)
	}
	if repeat.Navigation.GenerationID != response.Navigation.GenerationID || len(repeat.Navigation.Targets) != 0 {
		t.Fatalf("repeat response targets=%+v, want empty", repeat.Navigation.Targets)
	}
	if events := web.navigation.DrainPublications(); len(events) != 0 {
		t.Fatalf("repeat published events=%+v, want empty", events)
	}
}

func assertDeleteNavigation(t *testing.T, web *WebServer, response appwire.ProjectDeleteResponse, kind appwire.NavigationTargetKind, projectKey string) {
	t.Helper()
	events := web.navigation.DrainPublications()
	if len(events) != 1 {
		t.Fatalf("typed navigation events=%d, want one: %+v", len(events), events)
	}
	responseTargets := response.Navigation.Targets
	if response.Navigation.GenerationID != events[0].GenerationID || !reflect.DeepEqual(responseTargets, events[0].Targets) {
		t.Fatalf("response navigation=%+v, publication=%+v", response.Navigation, events[0])
	}
	if len(events[0].Targets) != 1 || events[0].Targets[0].Kind != kind || events[0].Targets[0].ProjectKey != projectKey {
		t.Fatalf("targets=%+v, want one %s target for %q", events[0].Targets, kind, projectKey)
	}
	if events[0].Targets[0].Revision == 0 {
		t.Fatalf("scoped target has zero revision: %+v", events[0].Targets[0])
	}
	if replay := web.navigation.DrainPublications(); len(replay) != 0 {
		t.Fatalf("second typed event=%+v", replay)
	}
}

func TestDeleteNavigationConvergence(t *testing.T) {
	t.Run("project full partial resumed and no-op", func(t *testing.T) {
		root := t.TempDir()
		projectDir := filepath.Join(root, "project")
		project := resolveTestProjectDir(t, projectDir)
		stateDir := filepath.Join(root, "projects", project.ID)
		for _, id := range projectDeleteCanonicalSessionIDs[:2] {
			writeSession(t, stateDir, id, project.CanonicalPath)
		}
		past := closeOnCleanup(t, hubcore.NewPastIndexWithDB(filepath.Join(root, "projects", "*"), filepath.Join(root, "index.db")))
		if _, err := past.Rebuild(); err != nil {
			t.Fatal(err)
		}
		archive := closeOnCleanup(t, hubcore.NewArchiveStore(filepath.Join(root, "index.db")))
		favorite := closeOnCleanup(t, hubcore.NewFavoriteStore(filepath.Join(root, "index.db")))
		web := newTestWebServerWithConfig(t, hubcore.WebConfig{StateDir: root, Past: past, Archive: archive, Favorite: favorite, Roster: hubcore.NewRosterWithEntries()})
		source := newTestNavigationSource(time.Unix(1_700_000_000, 0).UTC())
		source.mu.Lock()
		source.inputs.Tree.Projects[0].Key = project.ID
		source.mu.Unlock()
		web.navigation = newTestNavigationService(t, source)
		if _, err := web.navigation.readV3(t.Context(), navigationResourceKey{Kind: navigationResourceManifest}, nil); err != nil {
			t.Fatal(err)
		}
		source.changeTitle("project-full")
		full, err := dispatchProjectDelete(t, web, appwire.ProjectDeleteParams{
			Key:        project.ID,
			WorkingDir: project.CanonicalPath,
		})
		if err != nil {
			t.Fatalf("full delete: %v", err)
		}
		if len(full.Deleted) != 2 || len(full.Skipped) != 0 {
			t.Fatalf("full response=%+v", full)
		}
		assertDeleteNavigation(t, web, full, appwire.NavigationTargetProject, project.ID)

	})

	t.Run("project empty no-op", func(t *testing.T) {
		root := t.TempDir()
		projectDir := filepath.Join(root, "empty-project")
		project := resolveTestProjectDir(t, projectDir)
		stateDir := filepath.Join(root, "projects", project.ID)
		writeSession(t, stateDir, webTestSessionID, project.CanonicalPath)
		past := closeOnCleanup(t, hubcore.NewPastIndex(filepath.Join(root, "projects", "*")))
		if _, err := past.Rebuild(); err != nil {
			t.Fatal(err)
		}
		oldRemove := removeProjectSessionFile
		removeProjectSessionFile = func(path string) error {
			if strings.Contains(path, webTestSessionID) {
				return errors.New("injected no-op cleanup failure")
			}
			return oldRemove(path)
		}
		t.Cleanup(func() { removeProjectSessionFile = oldRemove })
		web := newTestWebServerWithConfig(t, hubcore.WebConfig{Past: past, Roster: hubcore.NewRosterWithEntries()})
		source := newTestNavigationSource(time.Unix(1_700_000_000, 0).UTC())
		source.mu.Lock()
		source.inputs.Tree.Projects[0].Key = project.ID
		source.mu.Unlock()
		web.navigation = newTestNavigationService(t, source)
		if _, err := web.navigation.readV3(t.Context(), navigationResourceKey{Kind: navigationResourceManifest}, nil); err != nil {
			t.Fatal(err)
		}
		noop, err := dispatchProjectDelete(t, web, appwire.ProjectDeleteParams{
			Key:        project.ID,
			WorkingDir: project.CanonicalPath,
		})
		if err != nil {
			t.Fatalf("no-op delete: %v", err)
		}
		if len(noop.Deleted) != 0 || len(noop.Skipped) != 1 || noop.Skipped[0].ID != webTestSessionID || len(noop.Navigation.Targets) != 0 || len(web.navigation.DrainPublications()) != 0 {
			t.Fatalf("no-op response/events=%+v", noop)
		}
		capability := web.navigation.Capability()
		if capability == nil || noop.Navigation.GenerationID != capability.GenerationID {
			t.Fatalf("no-op generation=%q capability=%+v", noop.Navigation.GenerationID, capability)
		}
	})

	t.Run("project partial", func(t *testing.T) {
		root := t.TempDir()
		projectDir := filepath.Join(root, "project")
		project := resolveTestProjectDir(t, projectDir)
		stateDir := filepath.Join(root, "projects", project.ID)
		for _, id := range projectDeleteCanonicalSessionIDs[:2] {
			writeSession(t, stateDir, id, project.CanonicalPath)
		}
		past := closeOnCleanup(t, hubcore.NewPastIndex(filepath.Join(root, "projects", "*")))
		if _, err := past.Rebuild(); err != nil {
			t.Fatal(err)
		}
		oldRemove := removeProjectSessionFile
		removeProjectSessionFile = func(path string) error {
			if strings.Contains(path, projectDeleteCanonicalSessionIDs[1]) {
				return errors.New("injected partial cleanup failure")
			}
			return oldRemove(path)
		}
		t.Cleanup(func() { removeProjectSessionFile = oldRemove })
		web := newTestWebServerWithConfig(t, hubcore.WebConfig{StateDir: root, Past: past, Roster: hubcore.NewRosterWithEntries()})
		source := newTestNavigationSource(time.Unix(1_700_000_000, 0).UTC())
		source.mu.Lock()
		source.inputs.Tree.Projects[0].Key = project.ID
		source.mu.Unlock()
		web.navigation = newTestNavigationService(t, source)
		if _, err := web.navigation.readV3(t.Context(), navigationResourceKey{Kind: navigationResourceManifest}, nil); err != nil {
			t.Fatal(err)
		}
		source.changeTitle("partial")
		response, err := dispatchProjectDelete(t, web, appwire.ProjectDeleteParams{
			Key:        project.ID,
			WorkingDir: project.CanonicalPath,
		})
		if err != nil {
			t.Fatalf("partial delete: %v", err)
		}
		if len(response.Deleted) != 1 || len(response.Skipped) != 1 {
			t.Fatalf("partial response=%+v", response)
		}
		assertDeleteNavigation(t, web, response, appwire.NavigationTargetProject, project.ID)
	})

	t.Run("project resumed request", func(t *testing.T) {
		root := t.TempDir()
		projectDir := filepath.Join(root, "work")
		project := resolveTestProjectDir(t, projectDir)
		stateDir := filepath.Join(root, "projects", project.ID)
		writeSession(t, stateDir, webTestSessionID, project.CanonicalPath)
		past := closeOnCleanup(t, hubcore.NewPastIndex(filepath.Join(root, "projects", "*")))
		if _, err := past.Rebuild(); err != nil {
			t.Fatal(err)
		}
		oldRemoveDir := removeProjectSessionDir
		removeProjectSessionDir = func(string) error { return errors.New("injected resume fence") }
		t.Cleanup(func() { removeProjectSessionDir = oldRemoveDir })
		web := newTestWebServerWithConfig(t, hubcore.WebConfig{HubStateRoot: root, StateDir: root, Past: past, Roster: hubcore.NewRosterWithEntries()})
		source := newTestNavigationSource(time.Unix(1_700_000_000, 0).UTC())
		source.mu.Lock()
		source.inputs.Tree.Projects[0].Key = project.ID
		source.mu.Unlock()
		web.navigation = newTestNavigationService(t, source)
		if _, err := web.navigation.readV3(t.Context(), navigationResourceKey{Kind: navigationResourceManifest}, nil); err != nil {
			t.Fatal(err)
		}
		params := appwire.ProjectDeleteParams{Key: project.ID, WorkingDir: project.CanonicalPath}
		source.changeTitle("resume-first")
		firstResponse, err := dispatchProjectDelete(t, web, params)
		if err != nil {
			t.Fatalf("first resumed delete: %v", err)
		}
		if len(firstResponse.Deleted) != 0 || len(firstResponse.Navigation.Targets) != 0 || len(web.navigation.DrainPublications()) != 0 {
			t.Fatalf("first resumed response/events=%+v", firstResponse)
		}
		capability := web.navigation.Capability()
		if capability == nil || firstResponse.Navigation.GenerationID != capability.GenerationID {
			t.Fatalf("first resumed generation=%q capability=%+v", firstResponse.Navigation.GenerationID, capability)
		}
		removeProjectSessionDir = oldRemoveDir
		if _, err := past.Rebuild(); err != nil {
			t.Fatal(err)
		}
		// The resumed request completes durable directory cleanup and reports the
		// session as newly deleted, so it publishes the converged project target.
		source.changeTitle("resume-second")
		resumed, err := dispatchProjectDelete(t, web, params)
		if err != nil {
			t.Fatalf("resumed delete: %v", err)
		}
		if len(resumed.Deleted) != 1 {
			t.Fatalf("resumed response/events=%+v", resumed)
		}
		assertDeleteNavigation(t, web, resumed, appwire.NavigationTargetProject, project.ID)
	})

	t.Run("session changed repeated and no-op", func(t *testing.T) {
		root := t.TempDir()
		stateDir := filepath.Join(root, "projects", "session-delete-0123456789")
		projectDir := filepath.Join(root, "project")
		project := resolveTestProjectDir(t, projectDir)
		writeSession(t, stateDir, webTestSessionID, project.CanonicalPath)
		past := closeOnCleanup(t, hubcore.NewPastIndex(filepath.Join(root, "projects", "*")))
		if _, err := past.Rebuild(); err != nil {
			t.Fatal(err)
		}
		web := newTestWebServerWithConfig(t, hubcore.WebConfig{Past: past, Roster: hubcore.NewRosterWithEntries()})
		source := newTestNavigationSource(time.Unix(1_700_000_000, 0).UTC())
		source.changeTitle("session-baseline")
		source.mu.Lock()
		source.inputs.Tree.Projects[0].Key = filepath.Base(stateDir)
		source.mu.Unlock()
		web.navigation = newTestNavigationService(t, source)
		if _, err := web.navigation.readV3(t.Context(), navigationResourceKey{Kind: navigationResourceManifest}, nil); err != nil {
			t.Fatal(err)
		}
		source.changeTitle("session-changed")
		decoded := mustDeleteSession(t, web, webTestSessionID)
		if len(decoded.Deleted) != 1 {
			t.Fatalf("changed response=%+v", decoded)
		}
		events := web.navigation.DrainPublications()
		decodedTargets := decoded.Navigation.Targets
		if len(events) != 1 || decoded.Navigation.GenerationID != events[0].GenerationID || !reflect.DeepEqual(decodedTargets, events[0].Targets) {
			t.Fatalf("session convergence=%+v events=%+v", decoded.Navigation, events)
		}
		if len(events[0].Targets) != 1 || events[0].Targets[0].Kind != appwire.NavigationTargetProject || events[0].Targets[0].ProjectKey != filepath.Base(stateDir) {
			t.Fatalf("session targets=%+v", events[0].Targets)
		}
		if events[0].Targets[0].Revision == 0 {
			t.Fatalf("session scoped target has zero revision: %+v", events[0].Targets[0])
		}
		changedGeneration := decoded.Navigation.GenerationID
		repeat := mustDeleteSession(t, web, webTestSessionID)
		if len(repeat.Deleted) != 0 || len(repeat.Navigation.Targets) != 0 || repeat.Navigation.GenerationID != changedGeneration || len(web.navigation.DrainPublications()) != 0 {
			t.Fatalf("session repeat=%+v", repeat)
		}
	})
}

// TestAppThreadTreeEntries_ForkedRemoteThreadStampsDivergenceTurn pins issue
// #152: a remote thread with a ParentRef (forked) must not leave DivergenceTurn
// at zero. The kata 96cp invariant is ParentSessionID != "" implies DivergenceTurn
// >= 1 (every fork writer validates divergenceTurn >= 1; a zero with a parent
// implies a spawned delegate). A hub-synthesized meta with ParentSessionID set
// and DivergenceTurn 0 would be misclassified as a delegate by any consumer
// applying the invariant.
func TestAppThreadTreeEntries_ForkedRemoteThreadStampsDivergenceTurn(t *testing.T) {
	thread := appwire.Thread{
		Source:    "remote",
		ID:        "child-thread-1",
		SessionID: "child-session-1",
		Evener: appwire.EvenerThread{
			Ref:       "remote:child-thread-1",
			ParentRef: "remote:parent-thread-1",
		},
	}
	meta, _, ok := appThreadTreeEntries(thread)
	if !ok {
		t.Fatalf("appThreadTreeEntries returned ok=false for a thread with a valid ref")
	}
	if meta.ParentSessionID == "" {
		t.Fatalf("ParentSessionID is empty; the thread's ParentRef did not resolve (setup error)")
	}
	if meta.DivergenceTurn == 0 {
		t.Fatalf("issue #152: DivergenceTurn is 0 while ParentSessionID=%q is set; "+
			"the kata 96cp invariant (ParentSessionID != \"\" implies DivergenceTurn >= 1, i.e. a fork not a delegate) "+
			"is violated. A hub-synthesized meta with a parent and zero divergence would be "+
			"misclassified as a delegate by any consumer applying the invariant.", meta.ParentSessionID)
	}
	if meta.DivergenceTurn != 1 {
		t.Fatalf("DivergenceTurn=%d; the stamp must be exactly 1 — the true divergence turn is "+
			"unknowable from remote thread metadata, so 1 (the minimum legal fork turn) is the "+
			"deliberate marker value, and any other value would masquerade as real turn data",
			meta.DivergenceTurn)
	}
}

// TestAppThreadTreeEntries_SubagentKeepsDivergenceTurnZero pins the stamp's
// gate: a remote delegate (Kind "subagent") keeps DivergenceTurn 0 even though
// its ParentRef sets ParentSessionID. Parent-set-with-zero-divergence IS the
// delegate signal the 96cp invariant encodes; stamping a delegate would
// misclassify it as a fork — the same bug issue #152 fixes, mirrored.
func TestAppThreadTreeEntries_SubagentKeepsDivergenceTurnZero(t *testing.T) {
	thread := appwire.Thread{
		Source:    "remote",
		ID:        "delegate-thread-1",
		SessionID: "delegate-session-1",
		Evener: appwire.EvenerThread{
			Ref:       "remote:delegate-thread-1",
			ParentRef: "remote:parent-thread-1",
			Kind:      "subagent",
		},
	}
	meta, _, ok := appThreadTreeEntries(thread)
	if !ok {
		t.Fatalf("appThreadTreeEntries returned ok=false for a thread with a valid ref")
	}
	if !meta.IsSubagent || meta.ParentSessionID == "" {
		t.Fatalf("setup error: want a subagent with a parent, got IsSubagent=%v ParentSessionID=%q",
			meta.IsSubagent, meta.ParentSessionID)
	}
	if meta.DivergenceTurn != 0 {
		t.Fatalf("DivergenceTurn=%d on a delegate; must stay 0 — a stamped delegate would be "+
			"misclassified as a fork by any consumer applying the 96cp invariant", meta.DivergenceTurn)
	}
}

// TestAppThreadTreeEntries_NoParentLeavesDivergenceTurnZero pins the flip
// side: a thread with no ParentRef must leave DivergenceTurn at zero (it's not
// a fork).
func TestAppThreadTreeEntries_NoParentLeavesDivergenceTurnZero(t *testing.T) {
	thread := appwire.Thread{
		Source:    "remote",
		ID:        "standalone-thread",
		SessionID: "standalone-session",
		Evener: appwire.EvenerThread{
			Ref: "remote:standalone-thread",
		},
	}
	meta, _, ok := appThreadTreeEntries(thread)
	if !ok {
		t.Fatalf("appThreadTreeEntries returned ok=false for a thread with a valid ref")
	}
	if meta.ParentSessionID != "" {
		t.Fatalf("ParentSessionID=%q should be empty for a thread with no ParentRef", meta.ParentSessionID)
	}
	if meta.DivergenceTurn != 0 {
		t.Fatalf("DivergenceTurn=%d should be 0 for a thread with no parent (not a fork)", meta.DivergenceTurn)
	}
}

// TestAppThreadTreeEntries_CopiesManagerRole pins issue #8279's saved remote
// half: a remote thread's Manager bit must reach the synthesized metadata, or
// an ended or offline host's last-known row loses the badge its live row
// showed.
func TestAppThreadTreeEntries_CopiesManagerRole(t *testing.T) {
	thread := appwire.Thread{
		Source:    "remote",
		ID:        "manager-thread-1",
		SessionID: "manager-session-1",
		Evener: appwire.EvenerThread{
			Ref:            "remote:manager-thread-1",
			Manager:        true,
			ProjectManager: true,
		},
	}
	meta, live, ok := appThreadTreeEntries(thread)
	if !ok {
		t.Fatalf("appThreadTreeEntries returned ok=false for a thread with a valid ref")
	}
	if !meta.Manager || !meta.ProjectManager || !live.Manager || !live.ProjectManager {
		t.Fatal("remote Manager lost its role in the saved or live projection")
	}
}

// TestAppThreadTreeEntries_CopiesGitRepository pins the repository identity a
// remote row's saved meta carries: the owning hub's normalized value from the
// row, copied as given, so the tree never derives one from the row's origin
// URL (which the owner's sanitizer may have left empty).
func TestAppThreadTreeEntries_CopiesGitRepository(t *testing.T) {
	thread := appwire.Thread{
		Source:    "remote",
		ID:        "repository-thread-1",
		SessionID: "repository-session-1",
		Evener:    appwire.EvenerThread{Ref: "remote:repository-thread-1"},
		GitInfo:   &appwire.GitInfo{Repository: "gitbox/~/repos/tool"},
	}
	meta, _, ok := appThreadTreeEntries(thread)
	if !ok {
		t.Fatal("appThreadTreeEntries returned ok=false for a thread with a valid ref")
	}
	if meta.EnvInfo.GitRepository != "gitbox/~/repos/tool" || meta.EnvInfo.GitOriginURL != "" {
		t.Fatalf("tree meta git = repository %q origin %q, want the row's repository and no origin",
			meta.EnvInfo.GitRepository, meta.EnvInfo.GitOriginURL)
	}
}

func TestAppThreadTreeEntriesPreserveRemoteLineageAndKind(t *testing.T) {
	meta, _, ok := appThreadTreeEntries(appwire.Thread{
		ID:     "child",
		Source: "remote",
		Evener: appwire.EvenerThread{
			Ref:       "remote:child",
			ParentRef: "remote:parent",
			Kind:      "subagent",
		},
	})
	if !ok {
		t.Fatal("appThreadTreeEntries rejected remote subagent")
	}
	if meta.ID != "remote:child" || meta.ParentSessionID != "remote:parent" || !meta.IsSubagent {
		t.Fatalf("remote subagent metadata = %+v", meta)
	}
}

// A remote host's session carries its unanswered question and its blocked
// escalation cards into the live entry, as a local session's probe does, so
// its rows show them and the approval promotes it into NeedsYou.
func TestAppThreadTreeEntriesCarryRemoteAskAndApproval(t *testing.T) {
	cards := []appwire.SandboxEscalationRequested{
		{ThreadID: "thread-remote", Ref: "remote:thread-remote", EscalationID: "esc_1", Tool: "write_file", Kind: "file_tool", DeniedPath: "/srv/docs/a.md"},
		{ThreadID: "thread-remote", Ref: "remote:thread-remote", EscalationID: "esc_2", Tool: "edit_file", Kind: "file_tool", DeniedPath: "/srv/docs/b.md"},
	}
	_, entry, ok := appThreadTreeEntries(appwire.Thread{
		ID:     "thread-remote",
		Source: "remote",
		Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
		Evener: appwire.EvenerThread{Ref: "remote:thread-remote", AskPending: true, PendingEscalations: cards},
	})
	if !ok {
		t.Fatal("appThreadTreeEntries rejected a valid remote thread")
	}
	if !entry.PendingAsk {
		t.Fatalf("entry = %+v, want the remote question carried", entry)
	}
	if !entry.PendingEscalation || !slices.Equal(entry.PendingEscalations, cards) {
		t.Fatalf("entry flag %v, cards %+v; want the flag and both cards in raise order", entry.PendingEscalation, entry.PendingEscalations)
	}

	_, quiet, ok := appThreadTreeEntries(appwire.Thread{
		ID:     "thread-quiet",
		Source: "remote",
		Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
		Evener: appwire.EvenerThread{Ref: "remote:thread-quiet"},
	})
	if !ok {
		t.Fatal("appThreadTreeEntries rejected a valid remote thread")
	}
	if quiet.PendingAsk || quiet.PendingEscalation || len(quiet.PendingEscalations) != 0 {
		t.Fatalf("entry = %+v, want no question and no approval on a working remote row", quiet)
	}
}

// A remote row's live entry carries the same thread-row facts a local probe
// does — the ask flag, cards, jobs, watches, turn end and tasks, and the row
// summary fields beside them — because both read the one shared reader (#2638).
// Before that reader, the remote tree built these fields by hand and dropped
// the ones below it did not list.
func TestAppThreadTreeEntriesCarryTheSharedThreadRowFacts(t *testing.T) {
	ended := time.Date(2026, 9, 29, 10, 0, 0, 0, time.UTC)
	tally := appwire.SubagentTally{Running: 1, Failed: 1, Done: 2}
	activity := &appwire.ThreadActivity{Minutes: []int{1, 2, 3}, LastActivityAt: ended.UnixMilli()}
	tasks := &appwire.TaskAggregate{Total: 3, Done: 1, Current: &appwire.TaskSummary{ID: 2, Description: "Resume the migration"}}
	question := &appwire.PendingQuestion{Question: "keep or drop?", Options: []string{"keep", "drop"}, Count: 1}
	failure := &appwire.ThreadFailure{Title: "Provider error"}
	thread := appwire.Thread{
		ID: "thread-remote", Source: "remote", ModelProvider: "gpt-5.6",
		Status: appwire.ThreadStatus{Type: appwire.ThreadStatusAwaiting},
		Evener: appwire.EvenerThread{
			Ref:             "remote:thread-remote",
			AskPending:      true,
			PendingQuestion: question,
			Failure:         failure,
			Profile:         "codex-jesse-fsck.com",
			LastMessage:     "the opening line",
			Tasks:           tasks,
			Activity:        activity,
			Subagents:       &tally,
			LastTurnEndedAt: ended.UnixMilli(),
			Diagnostics: &appwire.EvenerDiagnostics{
				Jobs: []appwire.EvenerJobInfo{
					{JobID: "job-live", JobType: "shell", Status: "running"},
					{JobID: "job-done", JobType: "shell", Status: "completed"},
				},
				Watches: []appwire.EvenerWatchInfo{{ID: "watch-a", Source: "timer"}},
			},
		},
	}
	_, entry, ok := appThreadTreeEntries(thread)
	if !ok {
		t.Fatal("appThreadTreeEntries rejected a valid remote thread")
	}
	if entry.Status != appwire.ThreadStatusAwaiting {
		t.Errorf("entry status = %q, want %q", entry.Status, appwire.ThreadStatusAwaiting)
	}
	if !entry.PendingAsk || entry.PendingQuestion == nil || entry.PendingQuestion.Question != "keep or drop?" {
		t.Errorf("entry ask = %v/%+v, want the row's pending question", entry.PendingAsk, entry.PendingQuestion)
	}
	if entry.Failure == nil || entry.Failure.Title != "Provider error" {
		t.Errorf("entry failure = %+v, want the row's failure", entry.Failure)
	}
	if got := entry.RunningJobs; len(got) != 1 || got[0].JobID != "job-live" {
		t.Errorf("entry running jobs = %+v, want only job-live", got)
	}
	if got := entry.CompletedJobs; len(got) != 1 || got[0].JobID != "job-done" {
		t.Errorf("entry completed jobs = %+v, want only job-done", got)
	}
	if len(entry.Watches) != 1 || entry.Watches[0].ID != "watch-a" {
		t.Errorf("entry watches = %+v, want watch-a", entry.Watches)
	}
	if entry.Subagents != tally {
		t.Errorf("entry subagents = %+v, want %+v", entry.Subagents, tally)
	}
	if !entry.LastTurnEndedAt.Equal(ended) {
		t.Errorf("entry turn end = %v, want %v", entry.LastTurnEndedAt, ended)
	}
	if entry.Tasks == nil || entry.Tasks.Total != 3 {
		t.Errorf("entry tasks = %+v, want the row's task progress", entry.Tasks)
	}
	if entry.Activity == nil || len(entry.Activity.Minutes) != 3 {
		t.Errorf("entry activity = %+v, want the row's sample", entry.Activity)
	}
	if entry.Profile != "codex-jesse-fsck.com" || entry.LastMessage != "the opening line" || entry.CurrentModel != "gpt-5.6" {
		t.Errorf("entry profile/model/message = %q/%q/%q, want the row's", entry.Profile, entry.CurrentModel, entry.LastMessage)
	}
	// Only a local probe reads capabilities; the remote row keeps the tree's own
	// projection for that.
	if entry.CapabilitiesKnown {
		t.Errorf("entry capabilities = %v, want the remote row's own (none)", entry.CapabilitiesKnown)
	}
}

// An older daemon omits the watches field entirely, and a probe that listed
// nothing carries no diagnostics. Both must project an empty watch list onto
// the tree entry rather than failing the thread.
func TestAppThreadTreeEntryWithoutWatchesYieldsEmptyList(t *testing.T) {
	for _, tc := range []struct {
		name string
		diag *appwire.EvenerDiagnostics
	}{
		{name: "nil diagnostics", diag: nil},
		{name: "diagnostics without watches", diag: &appwire.EvenerDiagnostics{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, entry, ok := appThreadTreeEntries(appwire.Thread{
				ID:     "thread-empty",
				Source: "remote",
				Evener: appwire.EvenerThread{Ref: "remote:thread-empty", Diagnostics: tc.diag},
			})
			if !ok {
				t.Fatal("appThreadTreeEntries rejected a valid remote thread")
			}
			if len(entry.Watches) != 0 {
				t.Fatalf("entry.Watches = %+v, want empty when diagnostics omit Watches", entry.Watches)
			}
		})
	}
}

// A watch is reported by the session's own daemon. Two sessions that can both
// see a receiver watch each carry their own diagnostics rows; the entry must
// never aggregate the other session's rows, or a rollup would double count.
func TestAppThreadTreeEntryCarriesOnlyItsOwnWatches(t *testing.T) {
	threadA := appwire.Thread{
		ID:     "thread-a",
		Source: "remote",
		Evener: appwire.EvenerThread{
			Ref: "remote:thread-a",
			Diagnostics: &appwire.EvenerDiagnostics{Watches: []appwire.EvenerWatchInfo{
				{ID: "watch-a", Source: "timer", Note: "owner watch"},
			}},
		},
	}
	threadB := appwire.Thread{
		ID:     "thread-b",
		Source: "remote",
		Evener: appwire.EvenerThread{
			Ref: "remote:thread-b",
			Diagnostics: &appwire.EvenerDiagnostics{Watches: []appwire.EvenerWatchInfo{
				{ID: "watch-b", Source: "output", Note: "receiver watch"},
			}},
		},
	}

	_, entryA, okA := appThreadTreeEntries(threadA)
	_, entryB, okB := appThreadTreeEntries(threadB)
	if !okA || !okB {
		t.Fatalf("entries rejected: a=%v b=%v", okA, okB)
	}
	if len(entryA.Watches) != 1 || entryA.Watches[0].ID != "watch-a" {
		t.Fatalf("session A watches = %+v, want only watch-a", entryA.Watches)
	}
	if len(entryB.Watches) != 1 || entryB.Watches[0].ID != "watch-b" {
		t.Fatalf("session B watches = %+v, want only watch-b", entryB.Watches)
	}
	for _, watch := range entryB.Watches {
		if watch.ID == "watch-a" {
			t.Fatalf("session B carries session A's watch: %+v", entryB.Watches)
		}
	}
}

func TestUniqueStrings(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		in   []string
		want []string
	}{
		{name: "nil", in: nil, want: nil},
		{name: "empty", in: []string{}, want: nil},
		{name: "empty values dropped", in: []string{"", "a", "", "b", ""}, want: []string{"a", "b"}},
		{name: "duplicates dropped in first-seen order", in: []string{"a", "b", "a", "c", "b"}, want: []string{"a", "b", "c"}},
		{name: "all unique", in: []string{"x", "y", "z"}, want: []string{"x", "y", "z"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := uniqueStrings(tc.in); !slices.Equal(got, tc.want) {
				t.Fatalf("uniqueStrings(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestFavoriteRemoteThreadRef(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		thread appwire.Thread
		want   appwire.Ref
		wantOK bool
	}{
		{
			name:   "evener ref",
			thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: "remote:session1"}},
			want:   appwire.Ref{SourceID: "remote", ThreadID: "session1"},
			wantOK: true,
		},
		{
			name:   "evener ref wins over source and id",
			thread: appwire.Thread{ID: "other", Source: "elsewhere", Evener: appwire.EvenerThread{Ref: "remote:session1"}},
			want:   appwire.Ref{SourceID: "remote", ThreadID: "session1"},
			wantOK: true,
		},
		{
			name:   "an unparseable evener ref does not fall back to source and id",
			thread: appwire.Thread{ID: "thread-1", Source: "remote", Evener: appwire.EvenerThread{Ref: "not-a-valid-ref-format"}},
		},
		{
			name:   "source and id without an evener ref",
			thread: appwire.Thread{ID: "thread-1", Source: "remote"},
			want:   appwire.Ref{SourceID: "remote", ThreadID: "thread-1"},
			wantOK: true,
		},
		{
			name:   "blank evener ref falls back to source and id",
			thread: appwire.Thread{ID: "thread-1", Source: "remote", Evener: appwire.EvenerThread{Ref: "  "}},
			want:   appwire.Ref{SourceID: "remote", ThreadID: "thread-1"},
			wantOK: true,
		},
		{
			name:   "no identity",
			thread: appwire.Thread{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := favoriteRemoteThreadRef(tc.thread)
			if ok != tc.wantOK || got != tc.want {
				t.Fatalf("favoriteRemoteThreadRef = %+v, %v, want %+v, %v", got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

// Each remote ref maps to the one source that owns it and whether that claim
// is complete. A ref claimed twice by one source is incomplete; a ref claimed
// by two sources has no owner.
func TestFavoriteRemoteOwnerships(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		threads []appwire.Thread
		want    map[string]favoriteRemoteOwnership
	}{
		{
			name:    "local threads are not remote",
			threads: []appwire.Thread{{ID: "t1", Source: "local", Evener: appwire.EvenerThread{Ref: "local:s1"}}},
			want:    map[string]favoriteRemoteOwnership{},
		},
		{
			name:    "one remote thread",
			threads: []appwire.Thread{{ID: "t1", Source: "remote1", Evener: appwire.EvenerThread{Ref: "remote1:s1"}}},
			want:    map[string]favoriteRemoteOwnership{"remote1:s1": {sourceID: "remote1", complete: true}},
		},
		{
			name:    "blank source takes the ref's source",
			threads: []appwire.Thread{{ID: "t1", Evener: appwire.EvenerThread{Ref: "remote1:s1"}}},
			want:    map[string]favoriteRemoteOwnership{"remote1:s1": {sourceID: "remote1", complete: true}},
		},
		{
			name: "different refs from different sources stay separate",
			threads: []appwire.Thread{
				{ID: "t1", Source: "remote1", Evener: appwire.EvenerThread{Ref: "remote1:s1"}},
				{ID: "t2", Source: "remote2", Evener: appwire.EvenerThread{Ref: "remote2:s1"}},
			},
			want: map[string]favoriteRemoteOwnership{
				"remote1:s1": {sourceID: "remote1", complete: true},
				"remote2:s1": {sourceID: "remote2", complete: true},
			},
		},
		{
			name: "the same ref from two sources has no owner",
			threads: []appwire.Thread{
				{ID: "t1", Source: "remote1", Evener: appwire.EvenerThread{Ref: "remote1:s1"}},
				{ID: "t2", Source: "remote2", Evener: appwire.EvenerThread{Ref: "remote1:s1"}},
			},
			want: map[string]favoriteRemoteOwnership{"remote1:s1": {}},
		},
		{
			name: "the same ref twice from one source is incomplete",
			threads: []appwire.Thread{
				{ID: "t1", Source: "remote1", Evener: appwire.EvenerThread{Ref: "remote1:s1"}},
				{ID: "t2", Source: "remote1", Evener: appwire.EvenerThread{Ref: "remote1:s1"}},
			},
			want: map[string]favoriteRemoteOwnership{"remote1:s1": {sourceID: "remote1"}},
		},
		{
			name:    "a ref naming another source than the thread's is incomplete",
			threads: []appwire.Thread{{ID: "t1", Source: "remote1", Evener: appwire.EvenerThread{Ref: "remote2:s1"}}},
			want:    map[string]favoriteRemoteOwnership{"remote2:s1": {sourceID: "remote1"}},
		},
		{
			name:    "an unparseable evener ref is incomplete",
			threads: []appwire.Thread{{ID: "s1", Source: "remote1", Evener: appwire.EvenerThread{Ref: "not-a-valid-ref-format"}}},
			want:    map[string]favoriteRemoteOwnership{"remote1:s1": {sourceID: "remote1"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := favoriteRemoteOwnerships(tc.threads)
			if len(got) != len(tc.want) {
				t.Fatalf("favoriteRemoteOwnerships = %+v, want %+v", got, tc.want)
			}
			for ref, want := range tc.want {
				if got[ref] != want {
					t.Fatalf("ownership of %q = %+v, want %+v (all: %+v)", ref, got[ref], want, got)
				}
			}
		})
	}
}

// uncomparableAppSource is a registered source whose dynamic type has no
// comparable identity: a struct carrying a slice. Comparing two interface
// values that hold it panics, and a Source is free to be a value type like
// this one.
type uncomparableAppSource struct {
	*scriptedAppSource
	tags []string
}

// With no generation store the retention fence trusts the source instance, and
// a registered source whose dynamic type cannot be compared must not turn that
// trust into a panic on a tree read: the fence reports "not the same
// instance", which drops the stale retention instead of publishing rows under
// an identity it cannot verify. Pointer sources — every one this hub registers
// itself — keep comparing by address.
func TestLastGoodRegistrationOwnedHandlesAnUncomparableSource(t *testing.T) {
	reg := appsource.NewRegistry()
	value := uncomparableAppSource{
		scriptedAppSource: &scriptedAppSource{id: "alpha"},
		tags:              []string{"one"},
	}
	reg.Add(value)
	web := &WebServer{sources: reg}

	if web.lastGoodRegistrationOwned(value, 0, false) {
		t.Fatal("an uncomparable source compared as its own instance")
	}

	ptr := &scriptedAppSource{id: "beta"}
	reg.Add(ptr)
	if !web.lastGoodRegistrationOwned(ptr, 0, false) {
		t.Fatal("a registered pointer source did not compare as its own instance")
	}
	if web.lastGoodRegistrationOwned(&scriptedAppSource{id: "beta"}, 0, false) {
		t.Fatal("another instance of the registered pointer source compared as it")
	}
}

type stubThreadLister struct {
	id    string
	resp  appwire.ThreadListResponse
	err   error
	calls int
}

func (s *stubThreadLister) ID() string { return s.id }

func (s *stubThreadLister) ListThreads(context.Context, appwire.ThreadListParams) (appwire.ThreadListResponse, error) {
	s.calls++
	return s.resp, s.err
}

func threadIDs(threads []appwire.Thread) []string {
	out := make([]string, 0, len(threads))
	for _, t := range threads {
		out = append(out, t.ID)
	}
	return out
}

func TestListThreadsWithFallbackRetainsLastGood(t *testing.T) {
	s := &WebServer{cfg: hubcore.WebConfig{}}
	lister := &stubThreadLister{
		id:   "remote",
		resp: appwire.ThreadListResponse{Data: []appwire.Thread{{ID: "th_1"}, {ID: "th_2"}}},
	}

	// First call succeeds and is cached.
	got := s.listThreadsWithFallback(context.Background(), lister)
	if want := []string{"th_1", "th_2"}; !equalStrings(threadIDs(got), want) {
		t.Fatalf("first list = %v, want %v", threadIDs(got), want)
	}

	// A transient error must not blank the source — last-known-good is retained.
	lister.resp = appwire.ThreadListResponse{}
	lister.err = errors.New("dial timeout")
	got = s.listThreadsWithFallback(context.Background(), lister)
	if want := []string{"th_1", "th_2"}; !equalStrings(threadIDs(got), want) {
		t.Fatalf("error list = %v, want retained %v", threadIDs(got), want)
	}

	// A successful empty list does clear the cache — a genuinely-gone source
	// ages out rather than lingering forever.
	lister.err = nil
	lister.resp = appwire.ThreadListResponse{Data: nil}
	got = s.listThreadsWithFallback(context.Background(), lister)
	if len(got) != 0 {
		t.Fatalf("empty success list = %v, want empty", threadIDs(got))
	}

	// And after clearing, an error returns empty (nothing to retain).
	lister.err = errors.New("dial timeout")
	got = s.listThreadsWithFallback(context.Background(), lister)
	if len(got) != 0 {
		t.Fatalf("error after clear = %v, want empty", threadIDs(got))
	}
}

func TestListThreadsWithFallbackInitialCallErrorsEmpty(t *testing.T) {
	s := &WebServer{cfg: hubcore.WebConfig{}}
	lister := &stubThreadLister{id: "remote", err: errors.New("down")}
	got := s.listThreadsWithFallback(context.Background(), lister)
	if len(got) != 0 {
		t.Fatalf("first-call error = %v, want empty", threadIDs(got))
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
