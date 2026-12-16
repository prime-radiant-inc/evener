package hub

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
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
		Revision:     1,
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
