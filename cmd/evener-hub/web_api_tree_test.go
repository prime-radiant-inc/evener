package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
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
	tree := hubBuildNavigationTree(nil, live, map[hubcore.ArchiveKey]bool{}, projects)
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

func TestNavigationTreeGroupsRemoteRowByAdvertisedProjectPath(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		wantLive     int
	}{
		{"active row", appwire.ThreadStatusActive, 1},
		{"saved notLoaded row", appwire.ThreadStatusNotLoaded, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			homeDir := filepath.Join(root, "remote-project-a")
			runtimeDir, runtimeProject := navProjectDir(t, root, "project-b")
			homeProject := identifier.ProjectFromCanonicalPath(homeDir)
			if homeProject.ID == runtimeProject.ID {
				t.Fatalf("fixture projects share ID %q", homeProject.ID)
			}
			thread := navRemoteThread("remote-thread", runtimeDir, "")
			thread.ProjectID, thread.ProjectPath, thread.Status.Type = homeProject.ID, homeProject.CanonicalPath, tc.status
			web := newTestWebServerWithConfig(t, hubcore.WebConfig{RemoteThreadCache: navRemoteCache(thread)})
			snapshot := web.navigationSnapshot(t.Context())
			if len(snapshot.live) != tc.wantLive {
				t.Fatalf("remote live entries = %+v, want %d", snapshot.live, tc.wantLive)
			}
			if len(snapshot.metas) != 1 || snapshot.metas[0].ProjectDir != homeProject.CanonicalPath || snapshot.metas[0].EnvInfo.WorkingDir != runtimeDir {
				t.Fatalf("navigation metas = %+v, want remote %q at %q", snapshot.metas, homeProject.CanonicalPath, runtimeDir)
			}
			if tc.wantLive == 1 && (snapshot.live[0].Project != homeProject || snapshot.live[0].WorkingDir != runtimeDir) {
				t.Errorf("remote live = %+v, want %+v at %q", snapshot.live[0], homeProject, runtimeDir)
			}
			tree := hubBuildNavigationTree(snapshot.metas, snapshot.live, map[hubcore.ArchiveKey]bool{}, snapshot.projects)
			if len(tree.Projects) != 1 || tree.Projects[0].Key != homeProject.ID || tree.Projects[0].WorkingDir != homeProject.CanonicalPath {
				t.Fatalf("tree projects = %+v, want advertised project (%q,%q)", tree.Projects, homeProject.ID, homeProject.CanonicalPath)
			}
		})
	}
}

func TestNavigationTreeGroupsRemoteRowByAdvertisedProjectIDWithoutPath(t *testing.T) {
	root := t.TempDir()
	runtimeDir, runtimeProject := navProjectDir(t, root, "runtime-checkout")
	homeProject := identifier.Project{ID: "aaa-removed-home-0000000000"}
	now := time.Now().UTC()
	localID := identifier.MustNewSessionID()
	past, _, _ := seedPastProjectState(t, "runtime-local", localID, schema.SessionMeta{
		CreatedAt: now, UpdatedAt: now, OriginalPrompt: "runtime session",
		ProjectDir: runtimeDir, EnvInfo: schema.EnvironmentInfo{WorkingDir: runtimeDir},
	}, func(string, string) {})
	thread := navRemoteThread("remote-thread", runtimeDir, "")
	thread.ProjectID, thread.ProjectPath = homeProject.ID, ""
	web := newTestWebServerWithConfig(t, hubcore.WebConfig{Past: past, RemoteThreadCache: navRemoteCache(thread)})
	snapshot := web.navigationSnapshot(t.Context())
	var remoteMeta schema.SessionMeta
	for _, meta := range snapshot.metas {
		if meta.ID == "remote:remote-thread" {
			remoteMeta = meta
		}
	}
	if remoteMeta.ID == "" || remoteMeta.ProjectDir != "" || remoteMeta.EnvInfo.WorkingDir != runtimeDir {
		t.Fatalf("remote meta = %+v, want runtime %q with no project path", remoteMeta, runtimeDir)
	}
	if len(snapshot.live) != 1 || snapshot.live[0].Project.ID != homeProject.ID || snapshot.live[0].WorkingDir != runtimeDir {
		t.Fatalf("live entries = %+v, want advertised project %q at runtime dir %q", snapshot.live, homeProject.ID, runtimeDir)
	}
	tree := hubBuildNavigationTree(snapshot.metas, snapshot.live, nil, snapshot.projects)
	byKey := map[string]hubcore.TreeProject{}
	for _, project := range tree.Projects {
		byKey[project.Key] = project
	}
	home, homeOK := byKey[homeProject.ID]
	runtimeProjection, runtimeOK := byKey[runtimeProject.ID]
	if !homeOK || !runtimeOK {
		t.Fatalf("tree projects = %+v, want advertised %q and runtime %q", tree.Projects, homeProject.ID, runtimeProject.ID)
	}
	if home.WorkingDir != "" || len(home.Current) != 1 || home.Current[0].ID != "remote:remote-thread" {
		t.Fatalf("advertised project = %+v, want runtime row %q with no project path", home, "remote:remote-thread")
	}
	if len(runtimeProjection.Current) != 1 || runtimeProjection.Current[0].ID != localID {
		t.Fatalf("runtime project sessions = %+v, want local session %q", runtimeProjection.Current, localID)
	}
}

func TestNavigationRemoteSavedProjectWithoutPathKeepsFavoriteAuthority(t *testing.T) {
	root := t.TempDir()
	runtimeDir, _ := navProjectDir(t, root, "runtime-checkout")
	homeProject := identifier.Project{ID: "aaa-removed-home-0000000000"}
	thread := navRemoteThread("remote-thread", runtimeDir, "")
	thread.ProjectID, thread.ProjectPath, thread.Status.Type = homeProject.ID, "", appwire.ThreadStatusNotLoaded
	web := newTestWebServerWithConfig(t, hubcore.WebConfig{RemoteThreadCache: navRemoteCache(thread)})
	snapshot := web.navigationSnapshot(t.Context())
	authority, _ := web.favoriteAuthorityForReferences(snapshot, nil)
	decision := hubcore.ArchiveKey{Kind: "project", ID: homeProject.ID, Source: "remote"}
	classified := hubcore.ClassifyFavoriteDecisions(map[hubcore.ArchiveKey]bool{decision: true}, authority)
	if classified.Classifications[decision].State != hubcore.FavoriteDecisionValid {
		t.Fatalf("remote saved project favorite = %+v, want valid authority %+v", classified.Classifications[decision], authority.Projects)
	}
	tree := hubBuildNavigationTree(snapshot.metas, snapshot.live, nil, snapshot.projects)
	var savedProject *hubcore.TreeProject
	for i := range tree.Projects {
		if tree.Projects[i].Key == homeProject.ID {
			savedProject = &tree.Projects[i]
		}
	}
	if savedProject == nil || savedProject.WorkingDir != "" {
		t.Fatalf("tree projects = %+v, want %q with empty launch path", tree.Projects, homeProject.ID)
	}
	inputs := navigationBuildInputsFromTreeSnapshot("generation", 1, hubcore.Tree{}, nil, hubapi.AttentionSummary{}, nil, nil, projectFavoritePresentation(classified.Presentation), nil, nil, nil)
	if !projectFavoriteForSources(inputs.ProjectFavorite, *savedProject) {
		t.Fatalf("favorite presentation = %v, want remote project %q", inputs.ProjectFavorite, homeProject.ID)
	}
}

func TestNavigationTreeKeepsRemoteProjectOffRuntimeCWD(t *testing.T) {
	now := time.Now()
	root := t.TempDir()
	betaDir, betaProject := navProjectDir(t, root, "beta-checkout")
	alphaProject := identifier.Project{ID: "aaa-alpha-0000000000", CanonicalPath: filepath.Join(root, "remote-alpha")}
	localBetaSession := identifier.MustNewSessionID()
	past, _, _ := seedPastProjectState(t, "beta", localBetaSession, schema.SessionMeta{
		CreatedAt: now, UpdatedAt: now, OriginalPrompt: "ordinary beta session",
		ProjectDir: betaDir, EnvInfo: schema.EnvironmentInfo{WorkingDir: betaDir},
	}, func(string, string) {})
	thread := navRemoteThread("remote-alpha", betaDir, "")
	thread.ProjectID, thread.ProjectPath = alphaProject.ID, alphaProject.CanonicalPath
	web := newTestWebServerWithConfig(t, hubcore.WebConfig{Past: past, RemoteThreadCache: navRemoteCache(thread)})
	snapshot := web.navigationSnapshot(t.Context())
	if len(snapshot.live) != 1 || snapshot.live[0].Project != alphaProject || snapshot.live[0].WorkingDir != betaDir {
		t.Fatalf("live entries = %+v, want one %+v at %q", snapshot.live, alphaProject, betaDir)
	}
	tree := hubBuildNavigationTree(snapshot.metas, snapshot.live, map[hubcore.ArchiveKey]bool{}, snapshot.projects)
	byKey := map[string]hubcore.TreeProject{}
	for _, project := range tree.Projects {
		byKey[project.Key] = project
	}
	alpha, alphaOK := byKey[alphaProject.ID]
	beta, betaOK := byKey[betaProject.ID]
	if !alphaOK || !betaOK {
		t.Fatalf("tree projects = %+v, want alpha %q and beta %q", tree.Projects, alphaProject.ID, betaProject.ID)
	}
	if len(alpha.Current) != 1 || alpha.Current[0].ID != "remote:remote-alpha" {
		t.Fatalf("alpha sessions = %+v, want only the remote alpha row", alpha.Current)
	}
	if len(beta.Current) != 1 || beta.Current[0].ID != localBetaSession {
		t.Fatalf("beta sessions = %+v, want only the ordinary beta session %q", beta.Current, localBetaSession)
	}
}

func TestNavigationLiveEntryStampsIndexedHomeProject(t *testing.T) {
	root := t.TempDir()
	projectADir, projectA := navProjectDir(t, root, "project-a")
	_, projectB := navProjectDir(t, root, "project-b")
	if projectA.ID == projectB.ID {
		t.Fatalf("fixture projects share ID %q", projectA.ID)
	}
	sessionID := identifier.MustNewSessionID()
	past, _, stateDir := seedPastProjectState(t, "resumed", sessionID, schema.SessionMeta{
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(), OriginalPrompt: "resumed session",
		ProjectDir: projectADir, EnvInfo: schema.EnvironmentInfo{WorkingDir: projectB.CanonicalPath},
	}, func(string, string) {})
	roster := hubcore.NewRosterWithEntries(hubcore.LiveEntry{
		Entry:     rendezvous.Entry{PID: 42, SourceID: appwire.LocalSourceID, ThreadID: sessionID, SessionID: sessionID, WorkspaceRef: appwire.LocalRef(sessionID).String(), WorkingDir: projectB.CanonicalPath, StateDir: stateDir},
		SessionID: sessionID, Status: appwire.ThreadStatusAwaiting, PendingAsk: true,
	})
	web := newTestWebServerWithConfig(t, hubcore.WebConfig{Past: past, Roster: roster})
	snapshot := web.navigationSnapshot(t.Context())
	if len(snapshot.live) != 1 || snapshot.live[0].Project != projectA || snapshot.live[0].WorkingDir != projectB.CanonicalPath {
		t.Fatalf("live entries = %+v, want project %+v at runtime dir %q", snapshot.live, projectA, projectB.CanonicalPath)
	}
	activeTree := hubBuildNavigationTree(snapshot.metas, snapshot.live, nil, snapshot.projects)
	if len(activeTree.Live) != 1 || len(activeTree.NeedsYou) != 1 {
		t.Fatalf("active tree = live %d needs-you %d, want 1 and 1 before archiving A", len(activeTree.Live), len(activeTree.NeedsYou))
	}
	decisions := map[hubcore.ArchiveKey]bool{{Kind: "project", ID: projectA.ID}: true}
	archivedTree := hubBuildNavigationTree(snapshot.metas, snapshot.live, decisions, snapshot.projects)
	if len(archivedTree.Live) != 0 || len(archivedTree.NeedsYou) != 0 ||
		!slices.ContainsFunc(archivedTree.ArchivedProjects, func(p hubcore.TreeProject) bool { return p.Key == projectA.ID }) {
		t.Fatalf("archived tree = live %+v needs-you %+v archived %+v, want project A %q archived", archivedTree.Live, archivedTree.NeedsYou, archivedTree.ArchivedProjects, projectA.ID)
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

func (s *WebServer) navigationTreeInputs(ctx context.Context) ([]schema.SessionMeta, []hubcore.LiveEntry, map[string]identifier.Project) {
	snapshot := s.navigationSnapshot(ctx)
	return snapshot.metas, snapshot.live, snapshot.projects
}
