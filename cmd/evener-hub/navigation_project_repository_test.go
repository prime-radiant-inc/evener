package hub

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/hubapi"
	"primeradiant.com/evener/identifier"
)

const (
	repositoryTestLocalID  = "local-evener-0123456789"
	repositoryTestRemoteID = "remote-evener-0123456789"
)

func TestNavigationProjectionCoalescesSameRepositoryAcrossHosts(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	const (
		localSession  = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
		remoteSession = "host-a:01ARZ3NDEKTSV4RRFFQ69G5FAW"
	)
	metas := []schema.SessionMeta{
		{
			ID: localSession, CreatedAt: now, UpdatedAt: now,
			EnvInfo: schema.EnvironmentInfo{
				WorkingDir:   "/local/evener",
				GitOriginURL: "git@github.com:Prime-Radiant/Evener.git",
			},
		},
		{
			ID: remoteSession, CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Hour),
			EnvInfo: schema.EnvironmentInfo{
				WorkingDir:   "/remote/evener-mirror",
				GitOriginURL: "https://github.com/prime-radiant/evener.git",
			},
		},
	}
	resolved := map[string]identifier.Project{
		"/local/evener":         {ID: repositoryTestLocalID, CanonicalPath: "/local/evener"},
		"/remote/evener-mirror": {ID: repositoryTestRemoteID, CanonicalPath: "/remote/evener-mirror"},
	}
	tree := hubcore.BuildTreeAt(metas, nil, nil, now, resolved)
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{
		GenerationID: "00112233445566778899aabbccddeeff",
		Revision:     0,
		Tree:         tree,
		ProjectFavorite: map[string]bool{
			"host-a\x00" + repositoryTestRemoteID: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := projection.CatalogPage(navigationResourceProjects, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Projects) != 1 {
		t.Fatalf("active project count = %d, want one coalesced repository project", len(catalog.Projects))
	}
	summary := catalog.Projects[0]
	wantKey := identifier.RepositoryProjectIDForScope("github.com/prime-radiant/evener", string(navigationResourceProjects))
	if summary.Key != wantKey {
		t.Fatalf("coalesced key = %q, want repository key %q", summary.Key, wantKey)
	}
	if summary.Name != "evener" || summary.WorkingDir != "/local/evener" {
		t.Fatalf("coalesced identity = %q %q, want the local member's name and path", summary.Name, summary.WorkingDir)
	}
	if summary.SessionCount != 2 || !summary.Favorite {
		t.Fatalf("summary count=%d favorite=%v, want both sessions and favorite from the remote member", summary.SessionCount, summary.Favorite)
	}
	if !reflect.DeepEqual([]string(summary.Sources), []string{"local", "host-a"}) {
		t.Fatalf("sources = %v, want local and host-a", summary.Sources)
	}
	wantMembers := []hubapi.NavigationProjectMember{
		{Key: repositoryTestLocalID, Source: "local", WorkingDir: "/local/evener"},
		{Key: repositoryTestRemoteID, Source: "host-a", WorkingDir: "/remote/evener-mirror"},
	}
	if !reflect.DeepEqual([]hubapi.NavigationProjectMember(summary.Members), wantMembers) {
		t.Fatalf("members = %+v, want %+v", summary.Members, wantMembers)
	}

	resource, ok := projection.Project(navigationResourceProjects, wantKey, "")
	if !ok {
		t.Fatal("coalesced project detail is missing")
	}
	gotSessions := map[string]bool{}
	for _, row := range resource.Current.Sessions {
		gotSessions[row.SessionID] = true
	}
	if !gotSessions[localSession] || !gotSessions["01ARZ3NDEKTSV4RRFFQ69G5FAW"] {
		t.Fatalf("coalesced project rows = %v, want both members' sessions", gotSessions)
	}
	location, ok := projection.locations["host-a:01ARZ3NDEKTSV4RRFFQ69G5FAW"]
	if !ok {
		t.Fatalf("remote session location missing; have %v", projection.locations)
	}
	if location.ProjectKey != wantKey || location.Catalog != string(navigationResourceProjects) {
		t.Fatalf("remote location = key %q catalog %q, want coalesced key in projects", location.ProjectKey, location.Catalog)
	}
}

func navProjectDir(t *testing.T, root, name string) (string, identifier.Project) {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	project, err := identifier.ResolveProject(dir)
	if err != nil {
		t.Fatal(err)
	}
	return dir, project
}

func navRemoteThread(id, cwd, origin string) appwire.Thread {
	project := identifier.ProjectFromCanonicalPath(cwd)
	return appwire.Thread{
		ID: id, Source: "remote", CWD: cwd, ProjectID: project.ID, ProjectPath: project.CanonicalPath,
		CreatedAt: time.Now().UTC().Unix(), UpdatedAt: time.Now().UTC().Unix(), Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
		GitInfo: &appwire.GitInfo{OriginURL: origin}, Evener: appwire.EvenerThread{Ref: "remote:" + id},
	}
}

func navRemoteCache(threads ...appwire.Thread) *hubcore.RemoteThreadCache {
	cache := &hubcore.RemoteThreadCache{}
	cache.Store(remoteThreadSnapshotForTest(threads, true), nil)
	return cache
}

func navProjects(t *testing.T, cfg hubcore.WebConfig) (hubcore.Tree, map[string]hubapi.NavigationProjectSummary) {
	t.Helper()
	web := newTestWebServerWithConfig(t, cfg)
	snapshot := web.navigationSnapshot(t.Context())
	tree := hubBuildNavigationTree(snapshot.metas, snapshot.live, map[hubcore.ArchiveKey]bool{}, snapshot.projects)
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{GenerationID: "00112233445566778899aabbccddeeff", Tree: tree})
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := projection.CatalogPage(navigationResourceProjects, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	byKey := make(map[string]hubapi.NavigationProjectSummary, len(catalog.Projects))
	for _, project := range catalog.Projects {
		byKey[project.Key] = project
	}
	return tree, byKey
}

func listedThreadByID(t *testing.T, cfg hubcore.WebConfig, id string) appwire.Thread {
	t.Helper()
	listed, err := hubThreadList(t.Context(), cfg, appsource.NewRegistry(), appwire.ThreadListParams{})
	if err != nil {
		t.Fatalf("hubThreadList: %v", err)
	}
	for _, row := range listed.Data {
		if row.ID == id {
			return row
		}
	}
	t.Fatalf("thread list omitted %q: %+v", id, listed.Data)
	return appwire.Thread{}
}

func assertNavigationProjectKeys(t *testing.T, projects map[string]hubapi.NavigationProjectSummary, want ...string) {
	t.Helper()
	if len(projects) != len(want) {
		t.Fatalf("projects = %v, want keys %v", projects, want)
	}
	for _, key := range want {
		if _, ok := projects[key]; !ok {
			t.Fatalf("projects = %v, missing key %q", projects, key)
		}
	}
}

func TestNavigationProjectionUsesRuntimeOriginOnlyForRecordedHome(t *testing.T) {
	t.Parallel()
	const originB = "git@github.com:owner/runtime-repo.git"
	now := time.Now().UTC()
	t.Run("explicit dir in another repo", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		projectA, projectAInfo := navProjectDir(t, root, "project-a")
		projectB, projectBInfo := navProjectDir(t, root, "project-b")
		localSession := identifier.MustNewSessionID()
		past, _, _ := seedPastProjectState(t, "resumed-dir", localSession, schema.SessionMeta{
			CreatedAt: now, UpdatedAt: now, OriginalPrompt: "work in A from B",
			ProjectDir: projectA, EnvInfo: schema.EnvironmentInfo{WorkingDir: projectB, GitOriginURL: originB},
		}, func(string, string) {})
		remote := identifier.ProjectFromCanonicalPath("/remote/project-b")
		tree, projects := navProjects(t, hubcore.WebConfig{Past: past, RemoteThreadCache: navRemoteCache(navRemoteThread("remote-thread", "/remote/project-b", originB))})
		for _, project := range tree.Projects {
			if project.Key == projectAInfo.ID && project.Repository != "" {
				t.Fatalf("project A repository = %q, want runtime B origin ignored", project.Repository)
			}
		}
		assertNavigationProjectKeys(t, projects, projectAInfo.ID, remote.ID)
		if _, ok := projects[projectBInfo.ID]; ok {
			t.Fatalf("projects = %v, unexpected local B key %q", projects, projectBInfo.ID)
		}
	})
	t.Run("same repo worktree keeps origin", func(t *testing.T) {
		t.Parallel()
		main, worktree := gittest.NewLinkedWorktree(t)
		localSession := identifier.MustNewSessionID()
		past, _, _ := seedPastProjectState(t, "worktree-origin", localSession, schema.SessionMeta{
			CreatedAt: now, UpdatedAt: now, OriginalPrompt: "work in a linked worktree",
			ProjectDir: main, WorktreePath: worktree, WorktreeManaged: true, WorktreeRestoreRoot: main,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: worktree, GitOriginURL: originB},
		}, func(string, string) {})
		_, projects := navProjects(t, hubcore.WebConfig{Past: past, RemoteThreadCache: navRemoteCache(navRemoteThread("remote-thread", "/remote/worktree-owner", originB))})
		assertNavigationProjectKeys(t, projects, identifier.RepositoryProjectIDForScope("github.com/owner/runtime-repo", string(navigationResourceProjects)))
	})
}

func TestRemovedManagedWorktreeKeepsOriginByRecordedLaneProject(t *testing.T) {
	t.Parallel()
	const originB = "git@github.com:owner/runtime-repo.git"
	now := time.Now().UTC()
	root := t.TempDir()
	main, mainInfo := navProjectDir(t, root, "project-a")
	lane := filepath.Join(root, "state", "worktrees", mainInfo.ID, "lane")
	missingLaneSession := identifier.MustNewSessionID()
	past, _, _ := seedPastProjectState(t, "removed-lane-origin", missingLaneSession, schema.SessionMeta{
		CreatedAt: now, UpdatedAt: now, OriginalPrompt: "work in a managed lane that was later removed",
		ProjectDir: main, WorktreePath: lane, WorktreeManaged: true, WorktreeRestoreRoot: main,
		EnvInfo: schema.EnvironmentInfo{WorkingDir: lane, GitBranch: "main", GitOriginURL: originB},
	}, func(string, string) {})
	if row := listedThreadByID(t, hubcore.WebConfig{Past: past}, missingLaneSession); row.GitInfo == nil || row.GitInfo.OriginURL == "" {
		t.Fatalf("missing managed lane git info = %+v, want origin kept", row.GitInfo)
	}
	_, projects := navProjects(t, hubcore.WebConfig{Past: past, RemoteThreadCache: navRemoteCache(navRemoteThread("remote-thread", "/remote/project-a", originB))})
	assertNavigationProjectKeys(t, projects, identifier.RepositoryProjectIDForScope("github.com/owner/runtime-repo", string(navigationResourceProjects)))
	otherProject := identifier.ProjectFromCanonicalPath("/remote/other-project")
	otherLane := filepath.Join(root, "state", "worktrees", otherProject.ID, "lane")
	for _, tc := range []struct {
		name string
		meta schema.SessionMeta
	}{
		{"unrelated missing runtime", schema.SessionMeta{ProjectDir: main, EnvInfo: schema.EnvironmentInfo{WorkingDir: filepath.Join(root, "removed-unrelated"), GitBranch: "main", GitOriginURL: originB}}},
		{"mismatched managed lane project", schema.SessionMeta{ProjectDir: main, WorktreePath: otherLane, WorktreeManaged: true, EnvInfo: schema.EnvironmentInfo{WorkingDir: otherLane, GitBranch: "main", GitOriginURL: originB}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			meta := tc.meta
			meta.CreatedAt, meta.UpdatedAt, meta.OriginalPrompt = now, now, "runtime origin should stay excluded"
			sessionID := identifier.MustNewSessionID()
			past, _, _ := seedPastProjectState(t, "removed-lane-mismatch", sessionID, meta, func(string, string) {})
			if row := listedThreadByID(t, hubcore.WebConfig{Past: past}, sessionID); row.GitInfo == nil || row.GitInfo.Branch != "main" || row.GitInfo.OriginURL != "" {
				t.Fatalf("listed git info = %+v, want branch preserved and origin excluded", row.GitInfo)
			}
			tree, _ := navProjects(t, hubcore.WebConfig{Past: past})
			for _, project := range tree.Projects {
				if project.Key == mainInfo.ID && project.Repository != "" {
					t.Fatalf("project repository = %q, want runtime origin excluded", project.Repository)
				}
			}
		})
	}
}

func TestNavigationEndedSessionsDoNotProbeRuntimePaths(t *testing.T) {
	t.Parallel()
	const origin = "git@github.com:owner/recorded-repo.git"
	const runtimeOrigin = "git@github.com:owner/blocked-runtime-repo.git"
	now := time.Now().UTC()
	mainCheckout, _ := gittest.NewLinkedWorktree(t)
	project, err := identifier.ResolveProject(mainCheckout)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	projectsRoot := filepath.Join(root, "projects")
	stateDir := filepath.Join(projectsRoot, project.ID)
	blockedRuntime := filepath.Join(t.TempDir(), "stalled-mount-lane")
	legacyID, separatedID := identifier.MustNewSessionID(), identifier.MustNewSessionID()
	for _, meta := range []schema.SessionMeta{
		{
			ID: legacyID, CreatedAt: now, UpdatedAt: now,
			WorktreePath: blockedRuntime, WorktreeManaged: true, WorktreeRestoreRoot: mainCheckout,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: blockedRuntime, GitOriginURL: origin},
		},
		{
			ID: separatedID, CreatedAt: now, UpdatedAt: now,
			ProjectDir: mainCheckout,
			EnvInfo:    schema.EnvironmentInfo{WorkingDir: blockedRuntime, GitOriginURL: runtimeOrigin},
		},
	} {
		if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
			t.Fatal(err)
		}
	}
	past := newRebuiltPastIndex(t, filepath.Join(projectsRoot, "*"))
	cache := hubcore.NewProjectMapCache()
	var probes []string
	cache.SetResolverForTest(func(path string) (identifier.Project, error) {
		probes = append(probes, path)
		if path == blockedRuntime {
			return identifier.Project{}, fmt.Errorf("blocked runtime mount")
		}
		return identifier.ResolveProject(path)
	})
	tree, _ := navProjects(t, hubcore.WebConfig{Past: past, ProjectMapCache: cache})
	for _, path := range probes {
		if path == blockedRuntime {
			t.Fatalf("navigation probed ended session runtime path %q; probes=%v", path, probes)
		}
	}
	if len(probes) == 0 {
		t.Fatal("resolver seam was not called; fixture did not exercise project resolution")
	}
	var grouped *hubcore.TreeProject
	for i := range tree.Projects {
		if tree.Projects[i].Key == project.ID {
			grouped = &tree.Projects[i]
			break
		}
	}
	if grouped == nil {
		t.Fatalf("projects = %+v, want recorded home project %q", tree.Projects, project.ID)
	}
	got := map[string]bool{}
	for _, row := range grouped.Current {
		got[row.ID] = true
	}
	if !got[legacyID] || !got[separatedID] {
		t.Fatalf("grouped sessions = %v, want both %s and %s", got, legacyID, separatedID)
	}
	if want := identifier.NormalizeRepository(origin); grouped.Repository != want {
		t.Fatalf("grouped repository = %q, want legacy saved origin %q", grouped.Repository, want)
	}
}

func TestFleetGroupingIgnoresOwningHubRuntimeOriginForResumedDir(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	projectA, projectAInfo := navProjectDir(t, root, "project-a")
	projectB, projectBInfo := navProjectDir(t, root, "project-b")
	const originB = "git@github.com:owner/runtime-repo-b.git"
	owningPast, ownedSessionID, _ := seedPastProjectState(t, "owning-a", "", schema.SessionMeta{
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(), OriginalPrompt: "resumed project A in B",
		ProjectDir: projectA, EnvInfo: schema.EnvironmentInfo{WorkingDir: projectB, GitBranch: "main", GitOriginURL: originB},
	}, func(string, string) {})
	owningCfg := hubcore.WebConfig{Past: owningPast}
	listedRow := listedThreadByID(t, owningCfg, ownedSessionID)
	if listedRow.CWD != projectB || listedRow.GitInfo == nil || listedRow.GitInfo.Branch != "main" || listedRow.GitInfo.OriginURL != "" {
		t.Fatalf("listed row = cwd %q git %+v, want runtime CWD and branch preserved with origin omitted", listedRow.CWD, listedRow.GitInfo)
	}
	read, ok, err := pastThreadForRead(t.Context(), owningCfg, appwire.ThreadReadParams{Ref: "local:" + ownedSessionID})
	if err != nil || !ok || read.GitInfo == nil || read.GitInfo.OriginURL != originB {
		t.Fatalf("owning hub read = (%t, %v) git %+v, want runtime origin %q preserved", ok, err, read.GitInfo, originB)
	}
	controllerPast, localBSessionID, _ := seedPastProjectState(t, "local-b", "", schema.SessionMeta{
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(), OriginalPrompt: "ordinary project B",
		ProjectDir: projectB, EnvInfo: schema.EnvironmentInfo{WorkingDir: projectB, GitOriginURL: originB},
	}, func(string, string) {})
	remoteRow := listedRow
	remoteRow.Source, remoteRow.Evener.Ref = "host", "host:"+ownedSessionID
	_, projects := navProjects(t, hubcore.WebConfig{Past: controllerPast, RemoteThreadCache: navRemoteCache(remoteRow)})
	assertNavigationProjectKeys(t, projects, projectAInfo.ID, projectBInfo.ID)
	if projects[projectBInfo.ID].SessionCount != 1 {
		t.Fatalf("project B = %+v, want only local B %q", projects[projectBInfo.ID], localBSessionID)
	}
}

func TestNavigationProjectionKeepsUnrelatedSameRepositoryProjectsSeparate(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	metas := []schema.SessionMeta{
		{
			ID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", CreatedAt: now, UpdatedAt: now,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/local/one", GitOriginURL: "https://github.com/owner/repo.git"},
		},
		{
			ID: "01ARZ3NDEKTSV4RRFFQ69G5FAW", CreatedAt: now, UpdatedAt: now,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/local/two", GitOriginURL: "git@github.com:owner/repo.git"},
		},
		{
			ID: "01ARZ3NDEKTSV4RRFFQ69G5FAX", CreatedAt: now, UpdatedAt: now,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/local/three"},
		},
	}
	resolved := map[string]identifier.Project{
		"/local/one":   {ID: "local-one-0123456789", CanonicalPath: "/local/one"},
		"/local/two":   {ID: "local-two-0123456789", CanonicalPath: "/local/two"},
		"/local/three": {ID: "local-three-0123456789", CanonicalPath: "/local/three"},
	}
	tree := hubcore.BuildTreeAt(metas, nil, nil, now, resolved)
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{
		GenerationID: "00112233445566778899aabbccddeeff",
		Revision:     1,
		Tree:         tree,
	})
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := projection.CatalogPage(navigationResourceProjects, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Projects) != 3 {
		t.Fatalf("active project count = %d, want one-host duplicates and origin-less projects kept separate", len(catalog.Projects))
	}
	for _, project := range catalog.Projects {
		if len(project.Members) != 0 {
			t.Fatalf("uncoalesced project %q carries members %+v", project.Key, project.Members)
		}
	}
}

func TestNavigationRepositoryKeysStaySeparateAcrossProjectsAndArchivedCatalogs(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	old := now.Add(-30 * 24 * time.Hour)
	origin := "https://github.com/owner/shared-repo.git"
	metas := []schema.SessionMeta{
		{
			ID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", CreatedAt: now, UpdatedAt: now,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/local/active", GitOriginURL: origin},
		},
		{
			ID: "host-a:01ARZ3NDEKTSV4RRFFQ69G5FAW", CreatedAt: now, UpdatedAt: now,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/remote/active", GitOriginURL: origin},
		},
		{
			ID: "01ARZ3NDEKTSV4RRFFQ69G5FAX", CreatedAt: old, UpdatedAt: old,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/local/old", GitOriginURL: origin},
		},
		{
			ID: "host-a:01ARZ3NDEKTSV4RRFFQ69G5FAY", CreatedAt: old, UpdatedAt: old,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/remote/old", GitOriginURL: origin},
		},
	}
	resolved := map[string]identifier.Project{
		"/local/active":  {ID: "active-local-0123456789", CanonicalPath: "/local/active"},
		"/remote/active": {ID: "active-remote-0123456789", CanonicalPath: "/remote/active"},
		"/local/old":     {ID: "old-local-0123456789", CanonicalPath: "/local/old"},
		"/remote/old":    {ID: "old-remote-0123456789", CanonicalPath: "/remote/old"},
	}
	tree := hubcore.BuildTreeAt(metas, nil, nil, now, resolved)
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{
		GenerationID: "00112233445566778899aabbccddeeff",
		Revision:     1,
		Tree:         tree,
	})
	if err != nil {
		t.Fatal(err)
	}
	active, err := projection.CatalogPage(navigationResourceProjects, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	archived, err := projection.CatalogPage(navigationResourceArchivedProjects, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(active.Projects) != 1 || len(archived.Projects) != 1 {
		t.Fatalf("catalog counts = %d/%d, want one coalesced row in each", len(active.Projects), len(archived.Projects))
	}
	activeKey, archivedKey := active.Projects[0].Key, archived.Projects[0].Key
	if activeKey == archivedKey {
		t.Fatalf("active and archived coalesced rows share key %q", activeKey)
	}
	if activeKey != identifier.RepositoryProjectIDForScope("github.com/owner/shared-repo", string(navigationResourceProjects)) ||
		archivedKey != identifier.RepositoryProjectIDForScope("github.com/owner/shared-repo", string(navigationResourceArchivedProjects)) {
		t.Fatalf("keys = %q/%q, want catalog-scoped repository keys", activeKey, archivedKey)
	}
	archivedLocation, ok := projection.locations["host-a:01ARZ3NDEKTSV4RRFFQ69G5FAY"]
	if !ok || archivedLocation.ProjectKey != archivedKey || archivedLocation.Catalog != string(navigationResourceArchivedProjects) {
		t.Fatalf("archived location = %+v, want key %q in archived catalog", archivedLocation, archivedKey)
	}
	resource, ok := projection.Project(navigationResourceArchivedProjects, archivedKey, "")
	if !ok || len(resource.Current.Sessions)+len(resource.Recent.Sessions) != 0 {
		t.Fatalf("archived project read = %+v (ok=%v), want no active rows", resource, ok)
	}
	archivedRows, _ := projection.projects[archivedKey].TierRows("archived")
	if len(archivedRows) != 2 {
		t.Fatalf("archived coalesced rows = %d, want both archived members", len(archivedRows))
	}
}

func TestNavigationProjectionDoesNotCoalesceNoProjectRepository(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	const origin = "https://github.com/owner/shared.git"
	metas := []schema.SessionMeta{
		{
			ID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", CreatedAt: now, UpdatedAt: now,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/local/resolved", GitOriginURL: origin},
		},
		{
			ID: "host-a:01ARZ3NDEKTSV4RRFFQ69G5FAW", CreatedAt: now, UpdatedAt: now,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/remote/unresolved", GitOriginURL: origin},
		},
	}
	resolved := map[string]identifier.Project{
		"/local/resolved": {ID: "local-resolved-0123456789", CanonicalPath: "/local/resolved"},
	}
	tree := hubcore.BuildTreeAt(metas, nil, nil, now, resolved)
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{
		GenerationID: "00112233445566778899aabbccddeeff",
		Revision:     1,
		Tree:         tree,
	})
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := projection.CatalogPage(navigationResourceProjects, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Projects) != 2 {
		t.Fatalf("active project count = %d, want resolved and no-project rows kept separate", len(catalog.Projects))
	}
	for _, summary := range catalog.Projects {
		if len(summary.Members) != 0 {
			t.Fatalf("project %q coalesced no-project members: %+v", summary.Key, summary.Members)
		}
	}
}

func TestNavigationCoalescingPreservesNoProjectRowBeforeResolvedRepositoryProjects(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	old := now.Add(-30 * 24 * time.Hour)
	const origin = "https://github.com/owner/shared.git"
	const (
		noProjectSession = "host-a:01ARZ3NDEKTSV4RRFFQ69G5FAV"
		localSession     = "01ARZ3NDEKTSV4RRFFQ69G5FAW"
		remoteSession    = "host-b:01ARZ3NDEKTSV4RRFFQ69G5FAX"
	)
	metas := []schema.SessionMeta{
		{
			ID: noProjectSession, CreatedAt: old, UpdatedAt: old,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/a-unresolved", GitOriginURL: origin},
		},
		{
			ID: localSession, CreatedAt: old, UpdatedAt: old,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/local/z-checkout", GitOriginURL: origin},
		},
		{
			ID: remoteSession, CreatedAt: old, UpdatedAt: old,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/srv/z-other", GitOriginURL: origin},
		},
	}
	resolved := map[string]identifier.Project{
		"/local/z-checkout": {ID: "local-z-checkout-0123456789", CanonicalPath: "/local/z-checkout"},
		"/srv/z-other":      {ID: "remote-z-other-0123456789", CanonicalPath: "/srv/z-other"},
	}
	tree := hubcore.BuildTreeAt(metas, nil, nil, now, resolved)
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{
		GenerationID: "00112233445566778899aabbccddeeff",
		Revision:     1,
		Tree:         tree,
	})
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := projection.CatalogPage(navigationResourceArchivedProjects, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Projects) != 2 {
		t.Fatalf("archived project count = %d, want no-project plus one coalesced repository row", len(catalog.Projects))
	}
	byKey := map[string]hubapi.NavigationProjectSummary{}
	for _, summary := range catalog.Projects {
		byKey[summary.Key] = summary
	}
	noProject, ok := byKey["no-project"]
	if !ok || len(noProject.Members) != 0 || noProject.SessionCount != 1 {
		t.Fatalf("no-project row = %+v (present=%v), want its own single-session row", noProject, ok)
	}
	syntheticKey := identifier.RepositoryProjectIDForScope("github.com/owner/shared", string(navigationResourceArchivedProjects))
	coalesced, ok := byKey[syntheticKey]
	if !ok || coalesced.SessionCount != 2 || len(coalesced.Members) != 2 {
		t.Fatalf("coalesced row = %+v (present=%v), want two resolved members", coalesced, ok)
	}
	location, ok := projection.locations[noProjectSession]
	if !ok || location.ProjectKey != "no-project" || location.Catalog != string(navigationResourceArchivedProjects) {
		t.Fatalf("no-project location = %+v, want its own archived project key", location)
	}
	page, err := projection.ArchivedList(t.Context(), navigationArchivedListRequest{
		Hint: navigationResourceArchivedProjects, ProjectKey: "no-project", Limit: 50,
	})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 1 || len(page.Sessions) != 1 || page.Sessions[0].Ref != noProjectSession {
		t.Fatalf("no-project archived page = %+v, want its saved session", page)
	}
}

func TestNavigationProjectionLeavesOversizeRepositoryCoalescingSeparate(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	const count = 200
	projects := make([]hubcore.TreeProject, 0, count)
	for i := range count {
		sources := []string{""}
		if i%2 == 1 {
			sources = []string{"host-a"}
		}
		projects = append(projects, hubcore.TreeProject{
			Key: fmt.Sprintf("big-%010d", i), Name: "big", Repository: "github.com/owner/big",
			WorkingDir: "/repo/" + strings.Repeat("a", 4000), Sources: sources,
			Current: []hubcore.TreeNode{{
				ID: fmt.Sprintf("local:s%03d", i), Title: "s", Project: "big", Kind: "session", State: "idle", UpdatedAt: now,
			}},
		})
	}
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{
		GenerationID: "00112233445566778899aabbccddeeff",
		Revision:     1,
		Tree:         hubcore.Tree{Projects: projects},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := len(projection.catalogs[navigationResourceProjects]); got != count {
		t.Fatalf("active project count = %d, want %d separate rows when the merged row exceeds the catalog budget", got, count)
	}
	page, err := projection.CatalogPage(navigationResourceProjects, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Projects) == 0 || page.Remaining == 0 {
		t.Fatalf("first catalog page = %d rows, remaining %d; want rows and paging progress", len(page.Projects), page.Remaining)
	}
}

func TestNavigationArchivedListServesCoalescedRepositoryMembers(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	old := now.Add(-30 * 24 * time.Hour)
	const (
		localSession  = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
		remoteSession = "host-a:01ARZ3NDEKTSV4RRFFQ69G5FAW"
	)
	metas := []schema.SessionMeta{
		{
			ID: localSession, CreatedAt: old, UpdatedAt: old,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/local/evener", GitOriginURL: "https://github.com/owner/evener.git"},
		},
		{
			ID: remoteSession, CreatedAt: old, UpdatedAt: old,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/remote/evener", GitOriginURL: "git@github.com:owner/evener.git"},
		},
	}
	resolved := map[string]identifier.Project{
		"/local/evener":  {ID: repositoryTestLocalID, CanonicalPath: "/local/evener"},
		"/remote/evener": {ID: repositoryTestRemoteID, CanonicalPath: "/remote/evener"},
	}
	tree := hubcore.BuildTreeAt(metas, nil, nil, now, resolved)
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{
		GenerationID: "00112233445566778899aabbccddeeff",
		Revision:     1,
		Tree:         tree,
	})
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := projection.CatalogPage(navigationResourceArchivedProjects, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Projects) != 1 {
		t.Fatalf("archived project count = %d, want one coalesced repository project", len(catalog.Projects))
	}
	wantKey := identifier.RepositoryProjectIDForScope("github.com/owner/evener", string(navigationResourceArchivedProjects))
	if wantKey == identifier.RepositoryProjectIDForScope("github.com/owner/evener", string(navigationResourceProjects)) {
		t.Fatal("archived repository key must not share an active project key")
	}
	if catalog.Projects[0].Key != wantKey || len(catalog.Projects[0].Members) != 2 {
		t.Fatalf("archived coalesced summary = %+v, want repository key with two members", catalog.Projects[0])
	}
	page, err := projection.ArchivedList(t.Context(), navigationArchivedListRequest{
		Hint:       navigationResourceArchivedProjects,
		ProjectKey: wantKey,
		Limit:      50,
	})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 2 || len(page.Sessions) != 2 {
		t.Fatalf("coalesced archived list total=%d rows=%d, want both members' archived sessions", page.Total, len(page.Sessions))
	}
}
