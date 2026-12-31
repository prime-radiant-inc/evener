package hub

import (
	"context"
	"encoding/json"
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

func TestArchiveDecisionsFlowIntoTree(t *testing.T) {
	// Verify that an ArchiveStore decision actually changes where a project lands
	// in the tree — i.e. the real integration path flows through BuildTreeAt.
	now := time.Unix(1_700_000_000, 0)
	dir := t.TempDir()
	projectDir := filepath.Join(dir, "alpha")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	project, err := identifier.ResolveProject(projectDir)
	if err != nil {
		t.Fatal(err)
	}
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
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	project, err := identifier.ResolveProject(projectDir)
	if err != nil {
		t.Fatal(err)
	}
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
	if err := os.MkdirAll(service, 0o755); err != nil {
		t.Fatal(err)
	}
	controller, err := identifier.ResolveProject(service)
	if err != nil {
		t.Fatal(err)
	}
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
	if err := os.MkdirAll(service, 0o755); err != nil {
		t.Fatal(err)
	}
	controller, err := identifier.ResolveProject(service)
	if err != nil {
		t.Fatal(err)
	}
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
	if err := os.MkdirAll(service, 0o755); err != nil {
		t.Fatal(err)
	}
	controller, err := identifier.ResolveProject(service)
	if err != nil {
		t.Fatal(err)
	}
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
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	project, err := identifier.ResolveProject(projectDir)
	if err != nil {
		t.Fatal(err)
	}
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
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	project, err := identifier.ResolveProject(projectDir)
	if err != nil {
		t.Fatal(err)
	}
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
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	project, err := identifier.ResolveProject(projectDir)
	if err != nil {
		t.Fatal(err)
	}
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
