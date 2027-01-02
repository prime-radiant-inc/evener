package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
	"primeradiant.com/evener/hubapi"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/rendezvous"
)

const (
	repositoryTestLocalID  = "local-evener-0123456789"
	repositoryTestRemoteID = "remote-evener-0123456789"
)

func mustBuildNavProjection(t *testing.T, generationID string, revision uint64, tree hubcore.Tree) navigationProjection {
	t.Helper()
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{
		GenerationID: generationID,
		Revision:     revision,
		Tree:         tree,
	})
	if err != nil {
		t.Fatal(err)
	}
	return projection
}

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
		// The host's row carries the repository its own hub normalized.
		{
			ID: remoteSession, CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Hour),
			EnvInfo: schema.EnvironmentInfo{
				WorkingDir:    "/remote/evener-mirror",
				GitRepository: "github.com/prime-radiant/evener",
			},
		},
	}
	resolved := map[string]identifier.Project{
		"/local/evener":         {ID: repositoryTestLocalID, CanonicalPath: "/local/evener"},
		"/remote/evener-mirror": {ID: repositoryTestRemoteID, CanonicalPath: "/remote/evener-mirror"},
	}
	live := []hubcore.LiveEntry{{SessionID: remoteSession, Status: "idle", Manager: true, ProjectManager: true}}
	tree := hubcore.BuildTreeAt(metas, live, nil, now, resolved)
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{
		GenerationID: "00112233445566778899aabbccddeeff",
		Revision:     0,
		Tree:         tree,
		Live:         map[string]bool{remoteSession: true},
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
	if got := resource.Current.Sessions[0].SessionID; got != "01ARZ3NDEKTSV4RRFFQ69G5FAW" {
		t.Fatalf("coalesced project first row = %q, want the live remote Project Manager", got)
	}
	location, ok := projection.locations["host-a:01ARZ3NDEKTSV4RRFFQ69G5FAW"]
	if !ok {
		t.Fatalf("remote session location missing; have %v", projection.locations)
	}
	if location.ProjectKey != wantKey || location.Catalog != string(navigationResourceProjects) {
		t.Fatalf("remote location = key %q catalog %q, want coalesced key in projects", location.ProjectKey, location.Catalog)
	}
}

// Two clones of one repository on one host and a directory that recorded no
// origin stay separate rows with no member list, and each project page lists
// only its own session.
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
	projection := mustBuildNavProjection(t, "00112233445566778899aabbccddeeff", 1, tree)
	catalog, err := projection.CatalogPage(navigationResourceProjects, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Projects) != 3 {
		t.Fatalf("active project count = %d, want one-host duplicates and origin-less projects kept separate", len(catalog.Projects))
	}
	sessionByDir := map[string]string{
		"/local/one": "01ARZ3NDEKTSV4RRFFQ69G5FAV", "/local/two": "01ARZ3NDEKTSV4RRFFQ69G5FAW", "/local/three": "01ARZ3NDEKTSV4RRFFQ69G5FAX",
	}
	for _, project := range catalog.Projects {
		if len(project.Members) != 0 {
			t.Fatalf("uncoalesced project %q carries members %+v", project.Key, project.Members)
		}
		resource, ok := projection.Project(navigationResourceProjects, project.Key, "")
		sessions := resource.Current.Sessions
		if !ok || len(sessions) != 1 || sessions[0].SessionID != sessionByDir[project.WorkingDir] {
			t.Fatalf("project %q page lists %+v, want only its own session %q", project.Key, sessions, sessionByDir[project.WorkingDir])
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
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/remote/active", GitRepository: "github.com/owner/shared-repo"},
		},
		{
			ID: "01ARZ3NDEKTSV4RRFFQ69G5FAX", CreatedAt: old, UpdatedAt: old,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/local/old", GitOriginURL: origin},
		},
		{
			ID: "host-a:01ARZ3NDEKTSV4RRFFQ69G5FAY", CreatedAt: old, UpdatedAt: old,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/remote/old", GitRepository: "github.com/owner/shared-repo"},
		},
	}
	resolved := map[string]identifier.Project{
		"/local/active":  {ID: "active-local-0123456789", CanonicalPath: "/local/active"},
		"/remote/active": {ID: "active-remote-0123456789", CanonicalPath: "/remote/active"},
		"/local/old":     {ID: "old-local-0123456789", CanonicalPath: "/local/old"},
		"/remote/old":    {ID: "old-remote-0123456789", CanonicalPath: "/remote/old"},
	}
	tree := hubcore.BuildTreeAt(metas, nil, nil, now, resolved)
	projection := mustBuildNavProjection(t, "00112233445566778899aabbccddeeff", 1, tree)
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
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/remote/unresolved", GitRepository: "github.com/owner/shared"},
		},
	}
	resolved := map[string]identifier.Project{
		"/local/resolved": {ID: "local-resolved-0123456789", CanonicalPath: "/local/resolved"},
	}
	tree := hubcore.BuildTreeAt(metas, nil, nil, now, resolved)
	projection := mustBuildNavProjection(t, "00112233445566778899aabbccddeeff", 1, tree)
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
		if summary.Key == "no-project" && summary.Repository != "" {
			t.Fatalf("no-project row carries repository %q, want none: its key addresses no project", summary.Repository)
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
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/a-unresolved", GitRepository: "github.com/owner/shared"},
		},
		{
			ID: localSession, CreatedAt: old, UpdatedAt: old,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/local/z-checkout", GitOriginURL: origin},
		},
		{
			ID: remoteSession, CreatedAt: old, UpdatedAt: old,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/srv/z-other", GitRepository: "github.com/owner/shared"},
		},
	}
	resolved := map[string]identifier.Project{
		"/local/z-checkout": {ID: "local-z-checkout-0123456789", CanonicalPath: "/local/z-checkout"},
		"/srv/z-other":      {ID: "remote-z-other-0123456789", CanonicalPath: "/srv/z-other"},
	}
	tree := hubcore.BuildTreeAt(metas, nil, nil, now, resolved)
	projection := mustBuildNavProjection(t, "00112233445566778899aabbccddeeff", 1, tree)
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
	projection := mustBuildNavProjection(t, "00112233445566778899aabbccddeeff", 1, hubcore.Tree{Projects: projects})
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
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/remote/evener", GitRepository: "github.com/owner/evener"},
		},
	}
	resolved := map[string]identifier.Project{
		"/local/evener":  {ID: repositoryTestLocalID, CanonicalPath: "/local/evener"},
		"/remote/evener": {ID: repositoryTestRemoteID, CanonicalPath: "/remote/evener"},
	}
	tree := hubcore.BuildTreeAt(metas, nil, nil, now, resolved)
	projection := mustBuildNavProjection(t, "00112233445566778899aabbccddeeff", 1, tree)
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

// repositoryRailSession is one session of the repository rail tests: host ""
// is the controller's own, origin is the git origin the session recorded, and
// repository is the owning hub's normalized identity on a remote row's meta.
// The controller's session carries its raw origin alone, which the controller
// normalizes; a host's session carries the repository its own hub normalized
// from its origin, which the rail tests derive the way that hub does, and a
// session with neither sends no repository. root is the checkout root the
// controller's resolution walks dir up to (dir resolves to itself when it is
// empty), and reported is the project identity the session's own hub reported
// for it, which the controller's resolution does not stand in for. A stale
// session has been idle for a month, which files its project row under
// archived.
type repositoryRailSession struct {
	host       string
	dir        string
	root       string
	reported   *identifier.Project
	origin     string
	repository string
	stale      bool
}

// repositoryRailRow is one projects-catalog row beside the session IDs its
// project page lists.
type repositoryRailRow struct {
	summary  hubapi.NavigationProjectSummary
	sessions []string
}

func repositoryRailSessionID(at int) string {
	return fmt.Sprintf("01ARZ3NDEKTSV4RRFFQ6%06d", at)
}

func repositoryRailProjectKey(dir string) string {
	return strings.ReplaceAll(strings.TrimPrefix(dir, "/"), "/", "-") + "-0123456789"
}

// repositoryRailRows builds the navigation projection for the sessions, each
// directory resolving to a project of its own or up to its root, a session with
// a reported identity grouped under it, and reads back every row of the
// projects and archived-projects catalogs with the sessions its project page
// lists.
func repositoryRailRows(t *testing.T, sessions ...repositoryRailSession) []repositoryRailRow {
	t.Helper()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	metas := make([]schema.SessionMeta, 0, len(sessions))
	resolved := map[string]identifier.Project{}
	reported := map[string]identifier.Project{}
	for at, session := range sessions {
		ref := repositoryRailSessionID(at)
		if session.host != "" {
			ref = session.host + ":" + ref
		}
		activity := now
		if session.stale {
			activity = now.Add(-30 * 24 * time.Hour)
		}
		repository := session.repository
		if session.host != "" && repository == "" {
			repository = identifier.NormalizeRepository(session.origin)
		}
		metas = append(metas, schema.SessionMeta{
			ID: ref, CreatedAt: activity, UpdatedAt: activity,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: session.dir, GitOriginURL: session.origin, GitRepository: repository},
		})
		// The controller resolves each directory once, on its own: a directory
		// a session names a root for resolves up to it, and any other resolves
		// to itself. A host's session of the same directory does not change that.
		if _, resolvedAlready := resolved[session.dir]; !resolvedAlready {
			resolved[session.dir] = identifier.Project{ID: repositoryRailProjectKey(session.dir), CanonicalPath: session.dir}
		}
		if session.root != "" {
			resolved[session.dir] = identifier.Project{ID: repositoryRailProjectKey(session.root), CanonicalPath: session.root}
		}
		if session.reported != nil {
			reported[ref] = *session.reported
		}
	}
	tree := hubcore.BuildTreeAtWithReportedProjects(metas, nil, nil, now, resolved, reported)
	projection := mustBuildNavProjection(t, "00112233445566778899aabbccddeeff", 1, tree)
	var rows []repositoryRailRow
	for _, kind := range []navigationResourceKind{navigationResourceProjects, navigationResourceArchivedProjects} {
		catalog, err := projection.CatalogPage(kind, 0, 100)
		if err != nil {
			t.Fatal(err)
		}
		for _, summary := range catalog.Projects {
			resource, ok := projection.Project(kind, summary.Key, "")
			if !ok {
				t.Fatalf("project %q is in the %s catalog but has no project page", summary.Key, kind)
			}
			row := repositoryRailRow{summary: summary}
			for _, tier := range []hubapi.NavigationTier{resource.Current, resource.Recent, resource.Archived} {
				for _, session := range tier.Sessions {
					row.sessions = append(row.sessions, session.SessionID)
				}
			}
			rows = append(rows, row)
		}
	}
	return rows
}

func repositoryRailRowByRepository(t *testing.T, rows []repositoryRailRow, repository string) repositoryRailRow {
	t.Helper()
	for _, row := range rows {
		if row.summary.Repository == repository {
			return row
		}
	}
	t.Fatalf("no row carries repository %q among %+v", repository, rows)
	return repositoryRailRow{}
}

func repositoryRailRowByKey(t *testing.T, rows []repositoryRailRow, key string) repositoryRailRow {
	t.Helper()
	for _, row := range rows {
		if row.summary.Key == key {
			return row
		}
	}
	t.Fatalf("no row carries key %q among %+v", key, rows)
	return repositoryRailRow{}
}

// repositoryRailAssertEverySessionOnce fails unless the rows' project pages
// list each of the count sessions exactly once.
func repositoryRailAssertEverySessionOnce(t *testing.T, rows []repositoryRailRow, count int) {
	t.Helper()
	want := make([]string, 0, count)
	for at := range count {
		want = append(want, repositoryRailSessionID(at))
	}
	var listed []string
	for _, row := range rows {
		listed = append(listed, row.sessions...)
	}
	slices.Sort(listed)
	if !slices.Equal(listed, want) {
		t.Fatalf("sessions listed across the %d project pages = %v, want each of %v exactly once", len(rows), listed, want)
	}
}

// The index is built from the rows the tree emits, each still holding its own
// sources' sessions, before anything folds them by path. A directory whose
// hosts recorded different repositories keeps one row per repository, and the
// repository one of them shares with another host's directory coalesces with
// it under the repository key; the host whose repository no other host shares
// stays a row of its own under a key of its own.
func TestCoalescingGroupsThroughRepositoryIndex(t *testing.T) {
	t.Parallel()
	rows := repositoryRailRows(t,
		repositoryRailSession{dir: "/work", origin: "git@github.com:owner/a.git"},
		repositoryRailSession{host: "host-a", dir: "/work", origin: "git@github.com:owner/b.git"},
		repositoryRailSession{host: "host-a", dir: "/q", origin: "https://github.com/owner/a.git"},
	)
	if len(rows) != 2 {
		t.Fatalf("catalog rows = %d, want the coalesced repository row and the host's own row", len(rows))
	}
	coalesced := repositoryRailRowByRepository(t, rows, "github.com/owner/a")
	if want := identifier.RepositoryProjectIDForScope("github.com/owner/a", string(navigationResourceProjects)); coalesced.summary.Key != want {
		t.Fatalf("coalesced key = %q, want the repository key %q", coalesced.summary.Key, want)
	}
	wantMembers := hubapi.NavigationArray[hubapi.NavigationProjectMember]{
		{Key: repositoryRailProjectKey("/work"), Source: "local", WorkingDir: "/work"},
		{Key: repositoryRailProjectKey("/q"), Source: "host-a", WorkingDir: "/q"},
	}
	if !reflect.DeepEqual(coalesced.summary.Members, wantMembers) {
		t.Fatalf("coalesced members = %+v, want %+v", coalesced.summary.Members, wantMembers)
	}
	if want := []string{repositoryRailSessionID(0), repositoryRailSessionID(2)}; !slices.Equal(coalesced.sessions, want) {
		t.Fatalf("coalesced page lists %v, want the local /work and host /q sessions %v", coalesced.sessions, want)
	}
	lone := repositoryRailRowByRepository(t, rows, "github.com/owner/b")
	// The host's /work row shared its directory key with the controller's row
	// before that row coalesced into the repository row, so it keeps the key
	// scoped by its repository and that directory, and lists itself as its
	// member, whatever catalog the controller's row ends up in.
	if lone.summary.Key == coalesced.summary.Key {
		t.Fatalf("host /work row = key %q members %+v, want its own row under a key of its own", lone.summary.Key, lone.summary.Members)
	}
	wantKey := identifier.RepositoryProjectIDForScope("github.com/owner/b", string(navigationResourceProjects)+"\x00"+repositoryRailProjectKey("/work"))
	if lone.summary.Key != wantKey {
		t.Fatalf("host /work row key = %q, want the key scoped by its repository and directory %q", lone.summary.Key, wantKey)
	}
	wantLoneMembers := hubapi.NavigationArray[hubapi.NavigationProjectMember]{
		{Key: repositoryRailProjectKey("/work"), Source: "host-a", WorkingDir: "/work"},
	}
	if !reflect.DeepEqual(lone.summary.Members, wantLoneMembers) {
		t.Fatalf("host /work row members = %+v, want itself as its only member %+v", lone.summary.Members, wantLoneMembers)
	}
	if want := []string{repositoryRailSessionID(1)}; !slices.Equal(lone.sessions, want) {
		t.Fatalf("host /work page lists %v, want only its own session %v", lone.sessions, want)
	}
	repositoryRailAssertEverySessionOnce(t, rows, 3)
}

// A remote row's meta carries the repository its own hub normalized, which
// is what production sends in place of an origin the hub could link. The rail
// still coalesces the controller's row with the host row that shares the
// repository.
func TestCoalescingReadsTheRemoteRowsRepositoryFromItsMeta(t *testing.T) {
	t.Parallel()
	rows := repositoryRailRows(t,
		repositoryRailSession{dir: "/work", origin: "git@github.com:owner/a.git"},
		repositoryRailSession{host: "host-a", dir: "/q", repository: "github.com/owner/a"},
	)
	if len(rows) != 1 {
		t.Fatalf("catalog rows = %+v, want one row coalesced by the host's repository", rows)
	}
	summary := rows[0].summary
	wantKey := identifier.RepositoryProjectIDForScope("github.com/owner/a", string(navigationResourceProjects))
	if summary.Key != wantKey {
		t.Fatalf("coalesced key = %q, want the repository key %q", summary.Key, wantKey)
	}
	wantMembers := hubapi.NavigationArray[hubapi.NavigationProjectMember]{
		{Key: repositoryRailProjectKey("/work"), Source: "local", WorkingDir: "/work"},
		{Key: repositoryRailProjectKey("/q"), Source: "host-a", WorkingDir: "/q"},
	}
	if !reflect.DeepEqual(summary.Members, wantMembers) {
		t.Fatalf("coalesced members = %+v, want %+v", summary.Members, wantMembers)
	}
	if want := []string{repositoryRailSessionID(0), repositoryRailSessionID(1)}; !slices.Equal(rows[0].sessions, want) {
		t.Fatalf("coalesced page lists %v, want both sessions %v", rows[0].sessions, want)
	}
	repositoryRailAssertEverySessionOnce(t, rows, 2)
}

// A host whose own hub could not identify its session's origin sends no
// repository, while the sanitized origin it does send can still carry a
// transport helper's arguments. The controller reads a remote row's repository
// only from what its hub sent, so those arguments never reach a catalog row's
// repository.
func TestNavigationRemoteRowWithoutRepositoryKeepsItsOriginOutOfTheCatalog(t *testing.T) {
	t.Parallel()
	const rawOrigin = "helper.v2::sh -c 'cat /run/token' --token SECRET"
	origin := sanitizeGitRemote(rawOrigin)
	if origin == "" {
		t.Fatal("the fixture's origin sanitizes to nothing, so it no longer stands for a credential the owning hub refused to identify")
	}
	if repository := identifier.NormalizeRepository(rawOrigin); repository != "" {
		t.Fatalf("the fixture's raw origin normalizes to %q, so the owning hub would have sent a repository", repository)
	}
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	metas := []schema.SessionMeta{
		{
			ID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", CreatedAt: now, UpdatedAt: now,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/local/evener", GitOriginURL: "git@github.com:Prime-Radiant/Evener.git"},
		},
		{
			ID: "host-a:01ARZ3NDEKTSV4RRFFQ69G5FAW", CreatedAt: now, UpdatedAt: now,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/remote/evener-mirror", GitOriginURL: origin},
		},
	}
	resolved := map[string]identifier.Project{
		"/local/evener":         {ID: repositoryTestLocalID, CanonicalPath: "/local/evener"},
		"/remote/evener-mirror": {ID: repositoryTestRemoteID, CanonicalPath: "/remote/evener-mirror"},
	}
	tree := hubcore.BuildTreeAt(metas, nil, nil, now, resolved)
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{
		GenerationID: "00112233445566778899aabbccddeeff",
		Tree:         tree,
	})
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := projection.CatalogPage(navigationResourceProjects, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var local, host hubapi.NavigationProjectSummary
	for _, summary := range catalog.Projects {
		if slices.Contains([]string(summary.Sources), "host-a") {
			host = summary
		} else {
			local = summary
		}
	}
	if host.Key == "" || local.Key == "" {
		t.Fatalf("catalog rows = %+v, want the controller's row and the host's row kept apart", catalog.Projects)
	}
	if host.Repository != "" {
		t.Fatalf("host row repository = %q, want none: its hub sent none, and the sanitized origin carries the helper's arguments", host.Repository)
	}
	if local.Repository != "github.com/prime-radiant/evener" {
		t.Fatalf("controller row repository = %q, want its own normalization of its session's origin", local.Repository)
	}
}

// Two hosts whose sessions in one directory recorded repositories that no
// other row shares stay two rows. Each takes a display key of its own that
// names its repository, catalog and directory, and lists itself as its only
// member, so a project action still addresses its source and directory.
func TestRowsSharingAPathKeepDistinctKeysWhenTheirRepositoriesDiffer(t *testing.T) {
	t.Parallel()
	rows := repositoryRailRows(t,
		repositoryRailSession{host: "host-a", dir: "/work", origin: "git@github.com:owner/b.git"},
		repositoryRailSession{host: "host-b", dir: "/work", origin: "git@github.com:owner/c.git"},
	)
	if len(rows) != 2 || rows[0].summary.Key == rows[1].summary.Key {
		t.Fatalf("catalog rows = %+v, want two rows with distinct keys", rows)
	}
	for _, want := range []struct {
		host, repository string
		session          int
	}{
		{host: "host-a", repository: "github.com/owner/b", session: 0},
		{host: "host-b", repository: "github.com/owner/c", session: 1},
	} {
		row := repositoryRailRowByRepository(t, rows, want.repository)
		wantKey := identifier.RepositoryProjectIDForScope(want.repository, string(navigationResourceProjects)+"\x00"+repositoryRailProjectKey("/work"))
		if row.summary.Key != wantKey {
			t.Fatalf("%s row key = %q, want the key scoped by its repository and directory %q", want.host, row.summary.Key, wantKey)
		}
		wantMembers := hubapi.NavigationArray[hubapi.NavigationProjectMember]{
			{Key: repositoryRailProjectKey("/work"), Source: want.host, WorkingDir: "/work"},
		}
		if !reflect.DeepEqual(row.summary.Members, wantMembers) {
			t.Fatalf("%s row members = %+v, want its own source and directory key %+v", want.host, row.summary.Members, wantMembers)
		}
		if wantSessions := []string{repositoryRailSessionID(want.session)}; !slices.Equal(row.sessions, wantSessions) {
			t.Fatalf("%s row page lists %v, want only its own session %v", want.host, row.sessions, wantSessions)
		}
	}
	repositoryRailAssertEverySessionOnce(t, rows, 2)
}

// The controller's own row in a directory its hosts disagree about keeps its
// directory key: a client holding the bare key, such as a saved location or
// per-key UI state, must still find the controller's own project there. The
// bare key cannot address a remote row, so the host's row alone takes the key
// scoped by its repository and directory and lists itself as its only member.
func TestRowsSharingAPathKeepTheControllersDirectoryKey(t *testing.T) {
	t.Parallel()
	rows := repositoryRailRows(t,
		repositoryRailSession{dir: "/work", origin: "git@github.com:owner/a.git"},
		repositoryRailSession{host: "host-a", dir: "/work", origin: "git@github.com:owner/b.git"},
	)
	if len(rows) != 2 {
		t.Fatalf("catalog rows = %+v, want the controller's row and the host's row", rows)
	}
	local := repositoryRailRowByKey(t, rows, repositoryRailProjectKey("/work"))
	if local.summary.Repository != "github.com/owner/a" || len(local.summary.Members) != 0 {
		t.Fatalf("controller's row = %+v, want its repository under its directory key with no member list", local.summary)
	}
	if want := []string{repositoryRailSessionID(0)}; !slices.Equal(local.sessions, want) {
		t.Fatalf("controller's page lists %v, want only its own session %v", local.sessions, want)
	}
	host := repositoryRailRowByRepository(t, rows, "github.com/owner/b")
	wantKey := identifier.RepositoryProjectIDForScope("github.com/owner/b", string(navigationResourceProjects)+"\x00"+repositoryRailProjectKey("/work"))
	if host.summary.Key != wantKey {
		t.Fatalf("host row key = %q, want the key scoped by its repository and directory %q", host.summary.Key, wantKey)
	}
	wantMembers := hubapi.NavigationArray[hubapi.NavigationProjectMember]{
		{Key: repositoryRailProjectKey("/work"), Source: "host-a", WorkingDir: "/work"},
	}
	if !reflect.DeepEqual(host.summary.Members, wantMembers) {
		t.Fatalf("host row members = %+v, want itself as its only member %+v", host.summary.Members, wantMembers)
	}
	if want := []string{repositoryRailSessionID(1)}; !slices.Equal(host.sessions, want) {
		t.Fatalf("host row page lists %v, want only its own session %v", host.sessions, want)
	}
	repositoryRailAssertEverySessionOnce(t, rows, 2)
}

// A host row that recorded no repository in the controller's own directory
// stays apart from the controller's row there: the fold must not merge them
// into one row that carries neither repository. The host's row takes a key
// scoped by the catalog, its directory key and its sources, and lists itself
// as its only member.
func TestRowsSharingAPathKeepARepositorylessHostRowApart(t *testing.T) {
	t.Parallel()
	rows := repositoryRailRows(t,
		repositoryRailSession{dir: "/work", origin: "git@github.com:owner/a.git"},
		repositoryRailSession{host: "host-a", dir: "/work"},
	)
	if len(rows) != 2 {
		t.Fatalf("catalog rows = %+v, want the controller's row and the host's row", rows)
	}
	local := repositoryRailRowByKey(t, rows, repositoryRailProjectKey("/work"))
	if local.summary.Repository != "github.com/owner/a" || len(local.summary.Members) != 0 {
		t.Fatalf("controller's row = %+v, want its repository under its directory key with no member list", local.summary)
	}
	if want := []string{repositoryRailSessionID(0)}; !slices.Equal(local.sessions, want) {
		t.Fatalf("controller's page lists %v, want only its own session %v", local.sessions, want)
	}
	host := repositoryRailRowByRepository(t, rows, "")
	wantKey := identifier.SourceProjectIDForScope(repositoryRailProjectKey("/work"), []string{"host-a"}, string(navigationResourceProjects))
	if host.summary.Key == local.summary.Key || host.summary.Key != wantKey {
		t.Fatalf("host row key = %q, want the key scoped by its directory key and sources %q, distinct from the controller's %q", host.summary.Key, wantKey, local.summary.Key)
	}
	wantMembers := hubapi.NavigationArray[hubapi.NavigationProjectMember]{
		{Key: repositoryRailProjectKey("/work"), Source: "host-a", WorkingDir: "/work"},
	}
	if !reflect.DeepEqual(host.summary.Members, wantMembers) {
		t.Fatalf("host row members = %+v, want itself as its only member %+v", host.summary.Members, wantMembers)
	}
	if want := []string{repositoryRailSessionID(1)}; !slices.Equal(host.sessions, want) {
		t.Fatalf("host row page lists %v, want only its own session %v", host.sessions, want)
	}
	repositoryRailAssertEverySessionOnce(t, rows, 2)
}

// A directory whose sessions recorded no origin is a project of each host that
// runs sessions there: the controller's row keeps the directory key, and the
// host's row takes a key scoped by its source and lists itself as its member,
// so each project page lists only its own host's session.
func TestRowsSharingAPathWithoutRepositoriesStayApart(t *testing.T) {
	t.Parallel()
	rows := repositoryRailRows(t,
		repositoryRailSession{dir: "/work"},
		repositoryRailSession{host: "host-a", dir: "/work"},
	)
	if len(rows) != 2 {
		t.Fatalf("catalog rows = %+v, want the controller's row and the host's row", rows)
	}
	local := repositoryRailRowByKey(t, rows, repositoryRailProjectKey("/work"))
	if local.summary.Repository != "" || len(local.summary.Members) != 0 {
		t.Fatalf("controller's row = %+v, want no repository under its directory key with no member list", local.summary)
	}
	if want := []string{repositoryRailSessionID(0)}; !slices.Equal(local.sessions, want) {
		t.Fatalf("controller's page lists %v, want only its own session %v", local.sessions, want)
	}
	var host repositoryRailRow
	for _, row := range rows {
		if row.summary.Key != local.summary.Key {
			host = row
		}
	}
	wantKey := identifier.SourceProjectIDForScope(repositoryRailProjectKey("/work"), []string{"host-a"}, string(navigationResourceProjects))
	if host.summary.Key != wantKey {
		t.Fatalf("host row key = %q, want the key scoped by its directory key and sources %q", host.summary.Key, wantKey)
	}
	wantMembers := hubapi.NavigationArray[hubapi.NavigationProjectMember]{
		{Key: repositoryRailProjectKey("/work"), Source: "host-a", WorkingDir: "/work"},
	}
	if !reflect.DeepEqual(host.summary.Members, wantMembers) {
		t.Fatalf("host row members = %+v, want itself as its only member %+v", host.summary.Members, wantMembers)
	}
	if want := []string{repositoryRailSessionID(1)}; !slices.Equal(host.sessions, want) {
		t.Fatalf("host row page lists %v, want only its own session %v", host.sessions, want)
	}
	repositoryRailAssertEverySessionOnce(t, rows, 2)
}

// A split row's key does not depend on which catalog the controller's
// same-path row is in. The host's row takes the same key whether that row is
// active or archived, so the bare directory key never comes to address the
// host's row alone.
func TestSplitRowKeepsItsKeyWhenTheControllersRowMovesToArchived(t *testing.T) {
	t.Parallel()
	sessions := []repositoryRailSession{
		{dir: "/work", origin: "git@github.com:owner/a.git"},
		{host: "host-a", dir: "/work", origin: "git@github.com:owner/b.git"},
	}
	active := repositoryRailRowByRepository(t, repositoryRailRows(t, sessions...), "github.com/owner/b")
	sessions[0].stale = true
	archived := repositoryRailRowByRepository(t, repositoryRailRows(t, sessions...), "github.com/owner/b")
	wantKey := identifier.RepositoryProjectIDForScope("github.com/owner/b", string(navigationResourceProjects)+"\x00"+repositoryRailProjectKey("/work"))
	if active.summary.Key != wantKey || archived.summary.Key != wantKey {
		t.Fatalf("host row key with the controller's row active = %q, archived = %q, want the key scoped by its repository and directory %q in both", active.summary.Key, archived.summary.Key, wantKey)
	}
	wantMembers := hubapi.NavigationArray[hubapi.NavigationProjectMember]{
		{Key: repositoryRailProjectKey("/work"), Source: "host-a", WorkingDir: "/work"},
	}
	if !reflect.DeepEqual(archived.summary.Members, wantMembers) {
		t.Fatalf("host row beside the archived controller row lists members %+v, want itself as its only member %+v", archived.summary.Members, wantMembers)
	}
	if want := []string{repositoryRailSessionID(1)}; !slices.Equal(archived.sessions, want) {
		t.Fatalf("host row beside the archived controller row lists %v, want only its own session %v", archived.sessions, want)
	}
}

// A host's row in a directory the controller's row shares keeps its key when
// the controller's row coalesces away. An archived clone of the controller's
// repository on the host folds the controller's archived row into the
// repository row, so counting the rows that still hold the directory key
// after coalescing would leave the host's row alone under the controller's
// bare key, and a client holding that key would open the host's repository.
// The directory key is counted before any row coalesces, so the host's row
// takes the same key and member list as while the controller's row is active.
func TestSplitRowKeepsItsKeyWhenTheControllersRowCoalescesAway(t *testing.T) {
	t.Parallel()
	sessions := []repositoryRailSession{
		{dir: "/work", origin: "git@github.com:owner/a.git"},
		{host: "host-a", dir: "/work", origin: "git@github.com:owner/b.git"},
		{host: "host-a", dir: "/q", repository: "github.com/owner/a", stale: true},
	}
	activeRows := repositoryRailRows(t, sessions...)
	active := repositoryRailRowByRepository(t, activeRows, "github.com/owner/b")
	// The archived clone's session is served by the archived list, not by a
	// navigation project page; the other two are listed once each.
	repositoryRailAssertEverySessionOnce(t, activeRows, 2)
	sessions[0].stale = true
	archivedRows := repositoryRailRows(t, sessions...)
	if len(archivedRows) != 2 {
		t.Fatalf("catalog rows = %+v, want the host's repository b row and the repository a row", archivedRows)
	}
	archived := repositoryRailRowByRepository(t, archivedRows, "github.com/owner/b")
	wantKey := identifier.RepositoryProjectIDForScope("github.com/owner/b", string(navigationResourceProjects)+"\x00"+repositoryRailProjectKey("/work"))
	if active.summary.Key != wantKey || archived.summary.Key != wantKey {
		t.Fatalf("host row key with the controller's row active = %q, coalesced into the archived clone = %q, want the key scoped by its repository and directory %q in both", active.summary.Key, archived.summary.Key, wantKey)
	}
	wantMembers := hubapi.NavigationArray[hubapi.NavigationProjectMember]{
		{Key: repositoryRailProjectKey("/work"), Source: "host-a", WorkingDir: "/work"},
	}
	if !reflect.DeepEqual(archived.summary.Members, wantMembers) {
		t.Fatalf("host row beside the coalesced controller row lists members %+v, want itself as its only member %+v", archived.summary.Members, wantMembers)
	}
	if want := []string{repositoryRailSessionID(1)}; !slices.Equal(archived.sessions, want) {
		t.Fatalf("host row beside the coalesced controller row lists %v, want only its own session %v", archived.sessions, want)
	}
	// The controller's archived row joined the host's archived clone under the
	// repository's archived key as one project of both clones. Navigation
	// carries an archived project's session count, not its session list.
	coalesced := repositoryRailRowByRepository(t, archivedRows, "github.com/owner/a")
	if want := identifier.RepositoryProjectIDForScope("github.com/owner/a", string(navigationResourceArchivedProjects)); coalesced.summary.Key != want {
		t.Fatalf("archived repository row key = %q, want the repository's archived key %q", coalesced.summary.Key, want)
	}
	if coalesced.summary.SessionCount != 2 || !slices.Equal([]string(coalesced.summary.Sources), []string{"local", "host-a"}) {
		t.Fatalf("archived repository row counts %d sessions from %v, want both clones' sessions from local and host-a", coalesced.summary.SessionCount, []string(coalesced.summary.Sources))
	}
	wantCloneMembers := hubapi.NavigationArray[hubapi.NavigationProjectMember]{
		{Key: repositoryRailProjectKey("/work"), Source: "local", WorkingDir: "/work"},
		{Key: repositoryRailProjectKey("/q"), Source: "host-a", WorkingDir: "/q"},
	}
	if !reflect.DeepEqual(coalesced.summary.Members, wantCloneMembers) {
		t.Fatalf("archived repository row members = %+v, want each clone %+v", coalesced.summary.Members, wantCloneMembers)
	}
}

// One repository can split more than one directory. A host's split row takes a
// display key naming its directory as well as its repository, so two rows of
// one repository in two directories never share a key and never fold into one
// row; the controller's own row in each directory keeps its directory key.
func TestSplitRowsOfOneRepositoryInTwoDirectoriesKeepDistinctKeys(t *testing.T) {
	t.Parallel()
	rows := repositoryRailRows(t,
		repositoryRailSession{dir: "/work", origin: "git@github.com:owner/a.git"},
		repositoryRailSession{host: "host-a", dir: "/work", origin: "git@github.com:owner/b.git"},
		repositoryRailSession{dir: "/other", origin: "git@github.com:owner/c.git"},
		repositoryRailSession{host: "host-a", dir: "/other", origin: "git@github.com:owner/b.git"},
	)
	if len(rows) != 4 {
		t.Fatalf("catalog rows = %d, want one row per directory and repository", len(rows))
	}
	keys := map[string]bool{}
	for _, row := range rows {
		if keys[row.summary.Key] {
			t.Fatalf("two rows share key %q", row.summary.Key)
		}
		keys[row.summary.Key] = true
	}
	for _, want := range []struct {
		repository, dir, source string
		key                     string
		session                 int
	}{
		{repository: "github.com/owner/a", dir: "/work", source: "local", session: 0},
		{repository: "github.com/owner/b", dir: "/work", source: "host-a", session: 1},
		{repository: "github.com/owner/c", dir: "/other", source: "local", session: 2},
		{repository: "github.com/owner/b", dir: "/other", source: "host-a", session: 3},
	} {
		var row *repositoryRailRow
		for at := range rows {
			if rows[at].summary.Repository == want.repository && rows[at].summary.WorkingDir == want.dir {
				row = &rows[at]
			}
		}
		if row == nil {
			t.Fatalf("no row for repository %q in %s among %+v", want.repository, want.dir, rows)
		}
		wantMembers := hubapi.NavigationArray[hubapi.NavigationProjectMember]{
			{Key: repositoryRailProjectKey(want.dir), Source: want.source, WorkingDir: want.dir},
		}
		want.key = identifier.RepositoryProjectIDForScope(want.repository, string(navigationResourceProjects)+"\x00"+repositoryRailProjectKey(want.dir))
		if want.source == "local" {
			wantMembers, want.key = nil, repositoryRailProjectKey(want.dir)
		}
		if !slices.Equal(row.summary.Members, wantMembers) {
			t.Fatalf("%s row of repository %q lists members %+v, want %+v", want.dir, want.repository, row.summary.Members, wantMembers)
		}
		if row.summary.Key != want.key {
			t.Fatalf("%s row of repository %q has key %q, want %q", want.dir, want.repository, row.summary.Key, want.key)
		}
		if wantSessions := []string{repositoryRailSessionID(want.session)}; !slices.Equal(row.sessions, wantSessions) {
			t.Fatalf("%s row of repository %q lists %v, want only its own session %v", want.dir, want.repository, row.sessions, wantSessions)
		}
	}
	repositoryRailAssertEverySessionOnce(t, rows, 4)
}

// A split row the tree folded from two hosts lists both hosts' members in
// source order, so a project action reaches each host's own project.
func TestSplitRowFoldedFromTwoHostsListsEachHostAsAMember(t *testing.T) {
	t.Parallel()
	rows := repositoryRailRows(t,
		repositoryRailSession{host: "host-a", dir: "/work", origin: "git@github.com:owner/a.git"},
		repositoryRailSession{host: "host-b", dir: "/work", origin: "https://github.com/owner/a.git"},
		repositoryRailSession{host: "host-c", dir: "/work", origin: "git@github.com:owner/b.git"},
	)
	if len(rows) != 2 {
		t.Fatalf("catalog rows = %+v, want one row per repository", rows)
	}
	row := repositoryRailRowByRepository(t, rows, "github.com/owner/a")
	wantKey := identifier.RepositoryProjectIDForScope("github.com/owner/a", string(navigationResourceProjects)+"\x00"+repositoryRailProjectKey("/work"))
	if row.summary.Key != wantKey {
		t.Fatalf("folded row key = %q, want the key scoped by its repository and directory %q", row.summary.Key, wantKey)
	}
	wantMembers := hubapi.NavigationArray[hubapi.NavigationProjectMember]{
		{Key: repositoryRailProjectKey("/work"), Source: "host-a", WorkingDir: "/work"},
		{Key: repositoryRailProjectKey("/work"), Source: "host-b", WorkingDir: "/work"},
	}
	if !reflect.DeepEqual(row.summary.Members, wantMembers) {
		t.Fatalf("folded row members = %+v, want each host once in source order %+v", row.summary.Members, wantMembers)
	}
	if want := []string{repositoryRailSessionID(0), repositoryRailSessionID(1)}; !slices.Equal(row.sessions, want) {
		t.Fatalf("folded row page lists %v, want both hosts' sessions %v", row.sessions, want)
	}
	repositoryRailAssertEverySessionOnce(t, rows, 3)
}

// The controller and two hosts all run sessions in /work/service. The
// controller's checkout root is /work, while each host's hub reported
// /work/service as the root of its own repository: each host's row is keyed
// and launched by the identity its hub reported, never by the controller's
// resolution of the same path. The hosts recorded different repositories, so
// each row lists its own host as the member of the reported identity, with
// that identity's key and the directory the host reported.
func TestRemoteRowsCarryTheirOwnReportedIdentity(t *testing.T) {
	t.Parallel()
	service := identifier.Project{ID: repositoryRailProjectKey("/work/service"), CanonicalPath: "/work/service"}
	rows := repositoryRailRows(t,
		repositoryRailSession{dir: "/work/service", root: "/work", origin: "git@github.com:owner/checkout.git"},
		repositoryRailSession{host: "host-a", dir: "/work/service", repository: "github.com/owner/service", reported: &service},
		repositoryRailSession{host: "host-b", dir: "/work/service", repository: "github.com/owner/other", reported: &service},
	)
	if len(rows) != 3 {
		t.Fatalf("catalog rows = %+v, want the controller's row and one row per host", rows)
	}
	local := repositoryRailRowByRepository(t, rows, "github.com/owner/checkout")
	if local.summary.Key != repositoryRailProjectKey("/work") || local.summary.WorkingDir != "/work" {
		t.Fatalf("controller's row = key %q working dir %q, want its own checkout root's identity at /work", local.summary.Key, local.summary.WorkingDir)
	}
	if want := []string{repositoryRailSessionID(0)}; !slices.Equal(local.sessions, want) {
		t.Fatalf("controller's page lists %v, want only its own session %v", local.sessions, want)
	}
	for _, want := range []struct {
		host, repository string
		session          int
	}{
		{host: "host-a", repository: "github.com/owner/service", session: 1},
		{host: "host-b", repository: "github.com/owner/other", session: 2},
	} {
		row := repositoryRailRowByRepository(t, rows, want.repository)
		wantKey := identifier.RepositoryProjectIDForScope(want.repository, string(navigationResourceProjects)+"\x00"+service.ID)
		if row.summary.Key != wantKey || row.summary.WorkingDir != "/work/service" {
			t.Fatalf("%s row = key %q working dir %q, want the key scoped by its repository and the reported identity %q at /work/service", want.host, row.summary.Key, row.summary.WorkingDir, wantKey)
		}
		wantMembers := hubapi.NavigationArray[hubapi.NavigationProjectMember]{
			{Key: service.ID, Source: want.host, WorkingDir: "/work/service"},
		}
		if !reflect.DeepEqual(row.summary.Members, wantMembers) {
			t.Fatalf("%s row members = %+v, want itself under the reported identity's key and directory %+v", want.host, row.summary.Members, wantMembers)
		}
		if wantSessions := []string{repositoryRailSessionID(want.session)}; !slices.Equal(row.sessions, wantSessions) {
			t.Fatalf("%s row page lists %v, want only its own session %v", want.host, row.sessions, wantSessions)
		}
	}
	repositoryRailAssertEverySessionOnce(t, rows, 3)
}

// A host's clone of the controller's repository still coalesces with the
// controller's row when the two hosts resolve the same directory to different
// roots: each member carries its own host's key and directory, so a launch from
// the member opens that host's checkout.
func TestClonesOfOneRepositoryCoalesceAcrossDifferentRoots(t *testing.T) {
	t.Parallel()
	service := identifier.Project{ID: repositoryRailProjectKey("/work/service"), CanonicalPath: "/work/service"}
	rows := repositoryRailRows(t,
		repositoryRailSession{dir: "/work/service", root: "/work", origin: "git@github.com:owner/service.git"},
		repositoryRailSession{host: "host-a", dir: "/work/service", repository: "github.com/owner/service", reported: &service},
	)
	if len(rows) != 1 {
		t.Fatalf("catalog rows = %+v, want the two clones coalesced by repository", rows)
	}
	row := rows[0]
	wantKey := identifier.RepositoryProjectIDForScope("github.com/owner/service", string(navigationResourceProjects))
	if row.summary.Key != wantKey {
		t.Fatalf("coalesced key = %q, want the repository key %q", row.summary.Key, wantKey)
	}
	wantMembers := hubapi.NavigationArray[hubapi.NavigationProjectMember]{
		{Key: repositoryRailProjectKey("/work"), Source: "local", WorkingDir: "/work"},
		{Key: service.ID, Source: "host-a", WorkingDir: "/work/service"},
	}
	if !reflect.DeepEqual(row.summary.Members, wantMembers) {
		t.Fatalf("coalesced members = %+v, want each host's own identity %+v", row.summary.Members, wantMembers)
	}
	if want := []string{repositoryRailSessionID(0), repositoryRailSessionID(1)}; !slices.Equal(row.sessions, want) {
		t.Fatalf("coalesced page lists %v, want both clones' sessions %v", row.sessions, want)
	}
}

// A row's summary carries the repository its project recorded and omits the
// field when the project recorded none.
func TestProjectSummaryCarriesRepository(t *testing.T) {
	t.Parallel()
	rows := repositoryRailRows(t,
		repositoryRailSession{dir: "/work", origin: "git@github.com:owner/a.git"},
		repositoryRailSession{host: "host-a", dir: "/work", origin: "git@github.com:owner/b.git"},
		repositoryRailSession{host: "host-a", dir: "/q", origin: "https://github.com/owner/a.git"},
		repositoryRailSession{dir: "/plain"},
	)
	if got := repositoryRailRowByRepository(t, rows, "github.com/owner/a").summary.Key; got != identifier.RepositoryProjectIDForScope("github.com/owner/a", string(navigationResourceProjects)) {
		t.Fatalf("the row carrying repository a has key %q, want the coalesced row", got)
	}
	repositoryRailRowByRepository(t, rows, "github.com/owner/b")
	plain := repositoryRailRowByKey(t, rows, repositoryRailProjectKey("/plain"))
	if plain.summary.Repository != "" {
		t.Fatalf("a project that recorded no origin carries repository %q, want none", plain.summary.Repository)
	}
	repositoryRailAssertEverySessionOnce(t, rows, 4)
}

// navigationCatalogSourceWithThreads is a scripted remote source that serves
// more than one thread. A real attached host does exactly this, and the two
// threads are what make the duplicate-key shape reachable: each thread whose
// working directory resolves to no controller-local project and carries no
// carried project identity becomes its own tree group, and every one of those
// groups presents the shared "no-project" wire key.
type navigationCatalogSourceWithThreads struct {
	*scriptedAppSource
	threads []appwire.Thread
}

func (s *navigationCatalogSourceWithThreads) ListThreads(context.Context, appwire.ThreadListParams) (appwire.ThreadListResponse, error) {
	return appwire.ThreadListResponse{Data: s.threads}, nil
}

// A host that is merely attached must not be able to fail the catalog reads.
// The tree groups sessions by canonical project identity, but the project's
// wire Key is an *address*, not a unique row id: sessions whose working
// directory resolves to no project (and that carry no carried identity) all
// group under the shared "no-project" key while keeping their own grouping
// path. Two such groups - or two of any tree projects that present one Key -
// become two catalog rows, and two rows with one Key collapse onto a single
// entity key. The navigation graph then fails its schema check with the
// "graph" category, which is the live failure in issue #2123: the manifest
// read succeeded while archived_projects answered an internal error.
func TestNavigationCatalogGraphStaysValidWithASecondSource(t *testing.T) {
	// Both working directories are host-side paths the controller cannot
	// resolve, and neither thread carries a carried project identity, so each
	// thread mints its own tree group that presents Key "no-project".
	threads := []appwire.Thread{
		{ID: "remote-one", SessionID: "remote-one", Source: "host-a", CWD: "/host-a/only/one",
			Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle}},
		{ID: "remote-two", SessionID: "remote-two", Source: "host-a", CWD: "/host-a/only/two",
			Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle}},
	}
	base := time.Unix(1_700_000_000, 0).UTC()
	web := NewWebServer(hubcore.WebConfig{HubAddr: "127.0.0.1:9180", Past: hubcore.NewPastIndex("")})
	registry := appsource.NewRegistry()
	registry.Add(&navigationCatalogSourceWithThreads{scriptedAppSource: &scriptedAppSource{id: "host-a"}, threads: threads})
	web.sources = registry

	service := newNavigationService(navigationServiceConfig{
		Source:     webNavigationSource{web: web},
		Generation: func() (string, error) { return "00112233445566778899aabbccddeeff", nil },
		Now:        func() time.Time { return base },
	})
	for _, kind := range []navigationResourceKind{
		navigationResourceManifest,
		navigationResourceProjects,
		navigationResourceArchivedProjects,
		navigationResourceTestRuns,
	} {
		result, err := service.readV3(t.Context(), navigationResourceKey{Kind: kind, Limit: 100}, nil)
		if err != nil {
			t.Fatalf("%s read with an attached host: %v", kind, err)
		}
		if result.Response.Status != "ok" || len(result.Response.Data) == 0 {
			t.Fatalf("%s response = %+v", kind, result.Response)
		}
	}
}

// The catalog's graph shape is exactly what the schema wants: one resource-root
// container whose children are the catalog's entity keys, one entity per
// project key. The duplicate groups collapse to a single addressable row, so
// the client can never hydrate one row's Key from another group's detail.
func TestNavigationCatalogGraphCollapsesDuplicateProjectKeys(t *testing.T) {
	generation := "00112233445566778899aabbccddeeff"
	duplicate := func(isArchived bool) []hubcore.TreeProject {
		return []hubcore.TreeProject{
			{Key: "no-project", Name: "one", IsArchived: isArchived,
				Current: []hubcore.TreeNode{{ID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", Title: "one", Project: "one", Kind: "session", State: "idle"}}},
			{Key: "no-project", Name: "two", IsArchived: isArchived,
				Current: []hubcore.TreeNode{{ID: "01ARZ3NDEKTSV4RRFFQ69G5FAW", Title: "two", Project: "two", Kind: "session", State: "idle"}}},
		}
	}
	catalogs := map[navigationResourceKind][]hubcore.TreeProject{
		navigationResourceProjects:         duplicate(false),
		navigationResourceArchivedProjects: duplicate(true),
	}
	for kind, projects := range catalogs {
		t.Run(string(kind), func(t *testing.T) {
			tree := hubcore.Tree{}
			switch kind {
			case navigationResourceProjects:
				tree.Projects = projects
			case navigationResourceArchivedProjects:
				tree.ArchivedProjects = projects
			}
			projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{GenerationID: generation, Revision: 1, Tree: tree})
			if err != nil {
				t.Fatal(err)
			}
			resource, err := projection.CatalogPage(kind, 0, 100)
			if err != nil {
				t.Fatal(err)
			}
			if got := len(resource.Projects); got != 1 {
				t.Fatalf("catalog rows = %d, want one row per project key", got)
			}
			snapshot, err := normalizeNavigationResource(navigationResourceKey{Kind: kind, Limit: 100}, resource)
			if err != nil {
				t.Fatalf("catalog snapshot failed schema validation: %v", err)
			}
			if len(snapshot.Entities) != 1 || len(snapshot.Containers) != 1 {
				t.Fatalf("shape = %d entities, %d containers; want 1 and 1", len(snapshot.Entities), len(snapshot.Containers))
			}
			root := snapshot.Containers[0]
			if root.Owner.Kind != "resource_root" || root.Owner.Slot != "projects" || len(root.Children) != 1 || root.Children[0] != snapshot.Entities[0].Key {
				t.Fatalf("root = %+v, entities = %+v", root, snapshot.Entities)
			}
			var summary hubapi.NavigationProjectSummary
			if err := json.Unmarshal(snapshot.Entities[0].Value, &summary); err != nil {
				t.Fatal(err)
			}
			if summary.Key != "no-project" {
				t.Fatalf("entity key = %q, want the collapsed no-project address", summary.Key)
			}
			// The collapse must MERGE, not discard. The retained row addresses one
			// project, and that project owns every session from every tree group
			// that shared its Key: the buckets are the sole input to the project
			// map, the manifest counts, and the location index, so a dropped group
			// loses its sessions from the project entry and from a location lookup
			// by ref.
			project, ok := projection.Project("", "no-project", "")
			if !ok {
				t.Fatal("collapsed catalog row has no project entry")
			}
			ids := navigationProjectSessionIDs(t, project)
			for _, want := range []string{"01ARZ3NDEKTSV4RRFFQ69G5FAV", "01ARZ3NDEKTSV4RRFFQ69G5FAW"} {
				if !ids[want] {
					t.Errorf("merged project sessions = %v, missing %q: the collapse dropped a group's sessions", ids, want)
				}
			}
			if summary.SessionCount != 2 {
				t.Errorf("catalog row session count = %d, want 2 (both groups)", summary.SessionCount)
			}
			// A merged group's session must still resolve through the location
			// index. Read it the way the live path does - projection.Resource on a
			// location key - so a dropped session surfaces as the "not found" shape
			// rather than as a silently empty location.
			for _, id := range []string{"01ARZ3NDEKTSV4RRFFQ69G5FAV", "01ARZ3NDEKTSV4RRFFQ69G5FAW"} {
				ref := appwire.LocalRef(id).String()
				object, _, err := projection.Resource(navigationResourceKey{Kind: navigationResourceLocation, ID: ref})
				if err != nil {
					t.Errorf("location read for merged session %q: %v", id, err)
					continue
				}
				location, ok := object.(hubapi.NavigationSessionLocation)
				if !ok {
					t.Errorf("location read for %q returned %T", id, object)
					continue
				}
				if location.ProjectKey != "no-project" || location.Session == nil || location.Session.SessionID != id {
					t.Fatalf("location for %q = %+v", id, location)
				}
			}
		})
	}
}

// A Key present in two different buckets keeps a row in each catalog. Each
// catalog page is validated on its own, so a cross-bucket repeat cannot produce
// the duplicate-entity-key error; collapsing across buckets would instead empty
// an unrelated catalog. This test pins that each bucket keeps its own row and
// that both rows' sessions stay indexed.
func TestNavigationCatalogGraphKeepsDuplicateKeyPerBucket(t *testing.T) {
	generation := "00112233445566778899aabbccddeeff"
	active := hubcore.TreeProject{Key: "no-project", Name: "active", Current: []hubcore.TreeNode{
		{ID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", Title: "one", Project: "one", Kind: "session", State: "idle"},
	}}
	archived := hubcore.TreeProject{Key: "no-project", Name: "archived", IsArchived: true, Current: []hubcore.TreeNode{
		{ID: "01ARZ3NDEKTSV4RRFFQ69G5FAW", Title: "two", Project: "two", Kind: "session", State: "idle"},
	}}
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{
		GenerationID: generation, Revision: 1,
		Tree: hubcore.Tree{Projects: []hubcore.TreeProject{active}, ArchivedProjects: []hubcore.TreeProject{archived}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []navigationResourceKind{navigationResourceProjects, navigationResourceArchivedProjects} {
		resource, err := projection.CatalogPage(kind, 0, 100)
		if err != nil {
			t.Fatal(err)
		}
		if len(resource.Projects) != 1 {
			t.Fatalf("%s rows = %d, want one row for the bucket's own group", kind, len(resource.Projects))
		}
		snapshot, err := normalizeNavigationResource(navigationResourceKey{Kind: kind, Limit: 100}, resource)
		if err != nil {
			t.Fatalf("%s snapshot failed schema validation: %v", kind, err)
		}
		if len(snapshot.Entities) != 1 || resource.Projects[0].Key != "no-project" {
			t.Fatalf("%s shape = %d entities, row key %q", kind, len(snapshot.Entities), resource.Projects[0].Key)
		}
	}
	// Both buckets' rows point at the shared Key, and a read of it names the
	// first catalog holding it; the location index must still carry every
	// session of every catalog.
	for _, id := range []string{"01ARZ3NDEKTSV4RRFFQ69G5FAV", "01ARZ3NDEKTSV4RRFFQ69G5FAW"} {
		ref := appwire.LocalRef(id).String()
		object, _, err := projection.Resource(navigationResourceKey{Kind: navigationResourceLocation, ID: ref})
		if err != nil {
			t.Errorf("location read for merged session %q: %v", id, err)
			continue
		}
		location, ok := object.(hubapi.NavigationSessionLocation)
		if !ok || location.Session == nil || location.Session.SessionID != id {
			t.Fatalf("location for %q = %T %+v", id, object, location)
		}
	}
}

// navigationProjectSessionIDs collects the session ids a project resource
// exposes across its tiers, so a merge assertion can name the sessions that
// survived instead of merely counting them.
func navigationProjectSessionIDs(t *testing.T, resource hubapi.NavigationProjectResource) map[string]bool {
	t.Helper()
	ids := make(map[string]bool)
	tiers := []hubapi.NavigationArray[hubapi.NavigationSessionSummary]{
		resource.Current.Sessions,
		resource.Recent.Sessions,
		resource.Archived.Sessions,
	}
	for _, tier := range tiers {
		for _, session := range tier {
			ids[session.SessionID] = true
		}
	}
	return ids
}

// navigationMergeGraphID renders a two-digit row suffix without pulling fmt into
// this test file (which imports no formatter).
func navigationMergeGraphID(n int) string {
	return string(rune('0'+n/10)) + string(rune('0'+n%10))
}

// The catalog merge must not only keep every group's sessions; it must describe
// them the way a tree-built project does. hubcore caps a tree-built project's
// public tier at maxSidebarSessionsPerTier and reports the rows beyond it as the
// per-tier overflow (More*), and its tiers are globally newest-created-first. A
// merged row colliding on one Key must match: two groups that each exceed the
// cap collapse to a project whose current overflow is the number of rows beyond
// the cap, whose retained tier keeps every row so paging still reaches them, and
// whose rows stay ordered by creation across both groups rather than in
// group-append order.
func TestNavigationCatalogGraphMergeCapsTiersAndKeepsCreationOrder(t *testing.T) {
	generation := "00112233445566778899aabbccddeeff"
	const capacity = hubcore.SidebarSessionPageSize
	base := time.Unix(1_700_000_000, 0).UTC()
	// capacity+5 current rows per group: each group overflows the cap on its
	// own, so neither group's own MoreCurrent is set, yet the merged project
	// overflows it. The "a" rows are two hours older than the "b" rows, so the
	// newest-created session overall lives in the SECOND group and only a global
	// re-sort lifts it above the whole first group.
	group := func(prefix string, offset time.Duration) []hubcore.TreeNode {
		rows := make([]hubcore.TreeNode, capacity+5)
		for index := range rows {
			updated := base.Add(-offset - time.Duration(index)*time.Minute)
			id := prefix + "-" + navigationMergeGraphID(index)
			rows[index] = hubcore.TreeNode{
				ID:        id,
				Title:     id,
				Project:   prefix,
				Kind:      "session",
				State:     "idle",
				CreatedAt: updated,
				UpdatedAt: updated,
			}
		}
		return rows
	}
	first := hubcore.TreeProject{Key: "no-project", Name: "one", Current: group("a", 2*time.Hour)}
	second := hubcore.TreeProject{Key: "no-project", Name: "two", Current: group("b", 0)}
	total := len(first.Current) + len(second.Current)
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{
		GenerationID: generation, Revision: 1,
		Tree: hubcore.Tree{Projects: []hubcore.TreeProject{first, second}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// The merged row states the overflow a tree-built project with the same
	// sessions would: rows beyond the cap, not the sum of the groups' own
	// (zero) overflow counts. The retained tier keeps every row, because
	// TierRows falls back to it once the merge cannot carry hubcore's private
	// slices forward.
	merged := projection.projects["no-project"]
	if len(merged.Current) != total {
		t.Errorf("merged current tier = %d rows, want all %d retained for TierRows", len(merged.Current), total)
	}
	if merged.MoreCurrent != total-capacity {
		t.Errorf("merged MoreCurrent = %d, want %d (total %d minus the kept cap)", merged.MoreCurrent, total-capacity, total)
	}
	if merged.MoreRecent != 0 || merged.MoreArchived != 0 {
		t.Errorf("merged MoreRecent/MoreArchived = %d/%d, want 0/0", merged.MoreRecent, merged.MoreArchived)
	}

	// The catalog row a client reads carries the same shape: every session
	// counted and the overflow beyond the cap stated.
	catalog, err := projection.CatalogPage(navigationResourceProjects, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Projects) != 1 {
		t.Fatalf("catalog rows = %d, want one row per project key", len(catalog.Projects))
	}
	if summary := catalog.Projects[0]; summary.SessionCount != total || summary.MoreCurrent != total-capacity {
		t.Errorf("catalog summary = %d sessions, %d more current; want %d and %d", summary.SessionCount, summary.MoreCurrent, total, total-capacity)
	}

	// The retained rows are globally newest-created-first: the newest session
	// of the second group sorts ahead of every row of the older first group.
	// Appending group one before group two would leave "a-00" first.
	if merged.Current[0].ID != "b-00" {
		t.Errorf("merged current[0] = %q, want the newest row across both groups (b-00); tiers kept group-append order", merged.Current[0].ID)
	}

	// The project detail serves the same order, caps the initial page at the
	// public tier, and pages through the retained rows beyond the cap instead of
	// losing them to the merge.
	project, ok := projection.Project("", "no-project", "")
	if !ok {
		t.Fatal("merged project missing from the project map")
	}
	if len(project.Current.Sessions) != capacity || project.Current.Sessions[0].SessionID != "b-00" {
		t.Errorf("project current page = %d rows starting %q, want %d starting b-00", len(project.Current.Sessions), project.Current.Sessions[0].SessionID, capacity)
	}
	if project.Current.Remaining != total-capacity {
		t.Errorf("project current remaining = %d, want %d", project.Current.Remaining, total-capacity)
	}
	page, err := projection.ProjectPage("", "no-project", "current", capacity, capacity, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Sessions) != capacity || page.Sessions[0].SessionID != "b-50" || page.Remaining != total-2*capacity {
		t.Errorf("project page at offset %d = %d rows starting %q, %d remaining; want %d starting b-50, %d remaining", capacity, len(page.Sessions), page.Sessions[0].SessionID, page.Remaining, capacity, total-2*capacity)
	}

	// A session that only the retained union reaches keeps its location, so a
	// direct lookup still resolves it after the merge.
	last := "a-54"
	ref := appwire.LocalRef(last).String()
	object, _, err := projection.Resource(navigationResourceKey{Kind: navigationResourceLocation, ID: ref})
	if err != nil {
		t.Fatalf("location for beyond-cap session %q: %v", last, err)
	}
	location, ok := object.(hubapi.NavigationSessionLocation)
	if !ok || location.Session == nil || location.Session.SessionID != last {
		t.Fatalf("location for %q = %T %+v", last, object, location)
	}
}

// A project-level mutation (delete, archive, favorite) is addressed by
// (source, project ID) or refused, so the summary a client acts on must carry
// the project's owning sources. The controller's own source is spelled "local"
// on the wire, a controller-only project omits the field (the same default the
// empty decision-key list applies), and a merged project keeps "local" next to
// every host name so a caller can tell it apart from a remote-only project and
// refuse a single-owner mutation instead of guessing.
func TestProjectSummaryCarriesOwningSources(t *testing.T) {
	cases := []struct {
		name    string
		sources []string
		want    []string
	}{
		{name: "controller only", sources: []string{""}},
		{name: "no recorded sources", sources: nil},
		{name: "remote host", sources: []string{"host-a"}, want: []string{"host-a"}},
		{name: "merged controller and host", sources: []string{"", "host-a"}, want: []string{"local", "host-a"}},
		{name: "merged hosts", sources: []string{"host-a", "host-b"}, want: []string{"host-a", "host-b"}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			summary := navigationProjection{}.projectSummary(hubcore.TreeProject{Key: "p", Name: "Project", Sources: testCase.sources})
			if !slices.Equal([]string(summary.Sources), testCase.want) {
				t.Fatalf("summary.Sources = %#v, want %#v", []string(summary.Sources), testCase.want)
			}
			if !navigationProjectSummaryValid(summary) {
				t.Fatalf("projected summary failed its own schema validation: %#v", summary)
			}
			raw, err := json.Marshal(summary)
			if err != nil {
				t.Fatalf("marshal summary: %v", err)
			}
			if len(testCase.want) == 0 {
				if bytes.Contains(raw, []byte(`"sources"`)) {
					t.Fatalf("controller-only project emitted a sources field: %s", raw)
				}
				return
			}
			wantJSON, err := json.Marshal(testCase.want)
			if err != nil {
				t.Fatalf("marshal want: %v", err)
			}
			if !bytes.Contains(raw, append([]byte(`"sources":`), wantJSON...)) {
				t.Fatalf("summary %s does not carry sources %s", raw, wantJSON)
			}
		})
	}
}

func TestNavigationPreservesKnownFavoritesDuringOwnershipFailure(t *testing.T) {
	runDir := t.TempDir()
	id := hubtest.SessionID(t)
	writeRendezvous(t, runDir, rendezvous.Entry{PID: os.Getpid(), SessionID: id, ThreadID: id, WorkingDir: t.TempDir()})
	roster := hubcore.NewRoster(runDir, fakeProber{sessionID: id, status: "idle"})
	roster.Refresh()
	favorites := closeOnCleanup(t, hubcore.NewFavoriteStore(filepath.Join(t.TempDir(), "index.db")))
	if err := favorites.Set("", "session", id, true, time.Now()); err != nil {
		t.Fatal(err)
	}
	unresolved := hubtest.SessionID(t)
	if err := favorites.Set("", "session", unresolved, true, time.Now()); err != nil {
		t.Fatal(err)
	}
	web := NewWebServer(hubcore.WebConfig{Roster: roster, Favorite: favorites})
	source := webNavigationSource{web: web}
	check := func(rename bool) {
		t.Helper()
		snapshot, err := source.Capture(t.Context(), "generation", time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if len(snapshot.Inputs.LiveEntries) != 1 || snapshot.Inputs.LiveEntries[0].SessionID != id {
			t.Fatalf("known live row lost: %+v", snapshot.Inputs.LiveEntries)
		}
		if !snapshot.Inputs.SessionFavorite[id] {
			t.Fatal("known favorite lost")
		}
		if got := snapshot.Inputs.Renameable[id]; got != rename {
			t.Fatalf("rename=%v want=%v", got, rename)
		}
	}
	check(true)
	bad := filepath.Join(runDir, "424242.json")
	if err := os.WriteFile(bad, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	roster.Refresh()
	if roster.OwnershipError() == nil || roster.DaemonOwnershipAbsent() {
		t.Fatal("incomplete discovery claimed absent ownership")
	}
	check(false)
	decisions, err := favorites.Favorites()
	if err != nil || !decisions[hubcore.ArchiveKey{Kind: "session", ID: id}] || !decisions[hubcore.ArchiveKey{Kind: "session", ID: unresolved}] {
		t.Fatalf("favorite decision changed: %v %v", decisions, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := source.Capture(ctx, "generation", time.Now()); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel error=%v", err)
	}
	if err := os.Remove(bad); err != nil {
		t.Fatal(err)
	}
	roster.Refresh()
	if roster.OwnershipError() != nil {
		t.Fatal(roster.OwnershipError())
	}
	check(true)
}

func TestNavigationRowsOfferRenameOnlyWhereTheOwnerAcceptsIt(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-0123456789")
	now := time.Unix(1_700_000_000, 0).UTC()
	native := schema.SessionMeta{ID: hubtest.SessionID(t), Name: "native", UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/w"}}
	foreign := schema.SessionMeta{ID: hubtest.SessionID(t), Name: "foreign", ACPHarness: "codex", UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/w"}}
	for _, meta := range []schema.SessionMeta{native, foreign} {
		if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
			t.Fatal(err)
		}
	}
	past := closeOnCleanup(t, hubcore.NewPastIndexWithDB(filepath.Join(root, "projects", "*"), filepath.Join(root, "index.db")))
	if _, err := past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	web := NewWebServer(hubcore.WebConfig{Past: past, Roster: hubcore.NewRosterWithEntries()})
	snapshot, err := (webNavigationSource{web: web}).Capture(t.Context(), "generation", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if got := snapshot.Inputs.Renameable[native.ID]; !got {
		t.Errorf("native saved row rename = %t, want true", got)
	}
	if got := snapshot.Inputs.Renameable[foreign.ID]; got {
		t.Errorf("foreign-harness saved row rename = %t, want false: the archive and the live owner both refuse the mutation", got)
	}
}

func assertNavigationOwnershipReadOnly(t *testing.T, web *WebServer) {
	t.Helper()
	snapshot, err := (webNavigationSource{web: web}).Capture(t.Context(), "generation", time.Now())
	if err != nil {
		t.Fatalf("navigation read unavailable during ownership uncertainty: %v", err)
	}
	for id, renameable := range snapshot.Inputs.Renameable {
		if isLocalRouteID(id) && renameable {
			t.Errorf("local rename enabled during ownership uncertainty: %s", id)
		}
	}
}

// rootsOnlyWeb is a hub whose past index holds a root, its subagent and
// grandchild, and an orphan subagent, with the root and both subagents live and
// every subagent awaiting the user.
func rootsOnlyWeb(t *testing.T) (*WebServer, *hubcore.PinSectionStore) {
	t.Helper()
	now := timeNowForTest()
	pins := closeOnCleanup(t, hubcore.NewPinSectionStore(filepath.Join(t.TempDir(), "pins.db")))
	root := liveForPinTest("01ROOT", "01CHILD")
	root.Status = appwire.ThreadStatusIdle
	child := liveForPinTest("01CHILD", "01GRAND")
	child.Status = appwire.ThreadStatusAwaiting
	child.PendingAsk = true
	orphan := liveForPinTest("01ORPHAN")
	orphan.Status = appwire.ThreadStatusAwaiting
	web := NewWebServer(hubcore.WebConfig{
		Past:        hubcore.NewPastIndex(""),
		PinSections: pins,
		Roster:      hubcore.NewRosterWithEntries(root, child, orphan),
	})
	web.injectMetasForTest([]schema.SessionMeta{
		{ID: "01ROOT", UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/work/p"}},
		{ID: "01CHILD", ParentSessionID: "01ROOT", IsSubagent: true, UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/work/p"}},
		{ID: "01GRAND", ParentSessionID: "01CHILD", IsSubagent: true, UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/work/p"}},
		{ID: "01ORPHAN", ParentSessionID: "01GONE", IsSubagent: true, UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/work/p"}},
	})
	section, _, err := pins.CreateOrReuseAndAssign("Research", "", "01ROOT", now)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"01CHILD", "01ORPHAN"} {
		if _, _, err := pins.Assign(section.ID, "", id, now); err != nil {
			t.Fatal(err)
		}
	}
	return web, pins
}

// No navigation section, project page or pin page carries a subagent row, and
// a subagent's own attention never reaches Needs you.
func TestNavigationListsRootsOnly(t *testing.T) {
	web, pins := rootsOnlyWeb(t)
	snapshot, err := (webNavigationSource{web: web}).Capture(t.Context(), "generation", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	projection, err := buildNavigationProjection(t.Context(), snapshot.Inputs)
	if err != nil {
		t.Fatal(err)
	}
	sections, err := pins.Sections()
	if err != nil || len(sections) != 1 {
		t.Fatalf("pin sections = %+v, %v", sections, err)
	}
	pinPage, ok := projection.PinSectionPage(sections[0].ID, 0, 0)
	if !ok {
		t.Fatal("pin section page missing")
	}
	pages := map[string]hubapi.NavigationSectionResource{
		"live":      projection.LivePage(0, 0),
		"needs you": projection.NeedsYouPage(0, 0),
		"pin":       pinPage,
	}
	for _, project := range snapshot.Inputs.Tree.Projects {
		for _, tier := range []string{"current", "recent", "archived"} {
			page, err := projection.ProjectPage("", project.Key, tier, 0, 0, "")
			if err != nil {
				t.Fatal(err)
			}
			pages["project "+project.Key+" "+tier] = hubapi.NavigationSectionResource{Sessions: page.Sessions}
		}
	}
	subagents := []string{"01CHILD", "01GRAND", "01ORPHAN"}
	var visit func(name string, rows []hubapi.NavigationSessionSummary)
	visit = func(name string, rows []hubapi.NavigationSessionSummary) {
		for _, row := range rows {
			if slices.Contains(subagents, row.SessionID) || row.Kind == "subagent" {
				t.Errorf("%s carries subagent row %s", name, row.SessionID)
			}
			visit(name, row.Children)
		}
	}
	for name, page := range pages {
		visit(name, page.Sessions)
	}
	if got := pages["pin"].Sessions; len(got) != 1 || got[0].SessionID != "01ROOT" {
		t.Errorf("pin rows = %+v, want only the root", got)
	}
	if got := pages["needs you"].Sessions; len(got) != 0 {
		t.Errorf("needs you = %+v, want none: only the top-level agent can need the user", got)
	}
	if snapshot.Inputs.AttentionSummary.NeedsYou != 0 {
		t.Errorf("attention summary = %+v, want no needs-you", snapshot.Inputs.AttentionSummary)
	}
}

// A subagent has no row, so its location resolves by alias to its root's row,
// and an orphan's location is gone.
func TestNavigationSubagentLocationResolvesByAlias(t *testing.T) {
	web, _ := rootsOnlyWeb(t)
	location := func(id string) hubapi.NavigationSessionLocation {
		t.Helper()
		key := navigationResourceKey{Kind: navigationResourceLocation, ID: "local:" + id}
		_, versioned, projection, err := web.navigation.versionedCore(t.Context(), key)
		if err != nil {
			t.Fatalf("location %s: %v", id, err)
		}
		object, _, err := projection.Resource(versioned)
		if err != nil {
			t.Fatal(err)
		}
		return object.(hubapi.NavigationSessionLocation)
	}
	root := location("01ROOT")
	for _, id := range []string{"01CHILD", "01GRAND"} {
		got := location(id)
		if got.TopLevel || got.TopLevelRef != root.Ref || got.ProjectKey != root.ProjectKey {
			t.Errorf("location of %s = %+v, want it routed to root %s", id, got, root.Ref)
		}
	}
	key := navigationResourceKey{Kind: navigationResourceLocation, ID: "local:01ORPHAN"}
	response, err := web.navigation.readV3(t.Context(), key, nil)
	if err != nil {
		t.Fatal(err)
	}
	if response.Response.Status != "gone" {
		t.Errorf("orphan location = %+v, want gone", response.Response)
	}
}

// delegateLink records that a session spawned a child; parentDelegateID names
// the delegate the spawn happened under, empty for a direct child of the root.
type delegateLink struct{ childID, parentDelegateID string }

// writeDelegateDescriptors writes the root-owned delegate journal a daemon
// keeps, one descriptor per link, each under delegate id "dlg_<child>".
func writeDelegateDescriptors(t *testing.T, stateDir, rootID string, links ...delegateLink) {
	t.Helper()
	path := filepath.Join(stateDir, "sessions", rootID, "delegates.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	var events []map[string]any
	for i, link := range links {
		descriptor := map[string]any{"child_session_id": link.childID, "transcript_ref": "local:" + link.childID, "owner_session_id": rootID, "parent_delegate_id": link.parentDelegateID, "task": "sentinel", "agent_type": "explorer", "tool_name_ceiling": []string{"communicate"}, "resumable": true, "config": map[string]any{}}
		events = append(events, map[string]any{"kind": "delegate_created", "seq": i + 1, "delegate_id": "dlg_" + link.childID, "created": map[string]any{"descriptor": descriptor}})
	}
	batch, err := json.Marshal(map[string]any{"events": events})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(append([]byte("{\"version\":1}\n"), batch...), '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Under a restart-required daemon, a fork continuation and a job-tree root keep
// their restart_required state, including one reachable only through a
// subagent. The subagents themselves produce no row and no ownership error,
// even without a delegate descriptor.
func TestNavigationRestartRequired_ForkAndJobTreeRootsKeepState(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "upgrade-0000000000")
	daemonID := buildRPCParentSession(t, stateDir)
	forkID, subID, bareSubID, viaSubID := mustSessionID(t), mustSessionID(t), mustSessionID(t), mustSessionID(t)
	save := func(id, parent string, subagent bool) {
		writer, err := transcript.NewWriter(filepath.Join(stateDir, "sessions", id+".transcript.jsonl"), transcript.Header{SessionID: id, ParentSessionID: parent, ProfileID: "openai", Model: "gpt-5"})
		if err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{ID: id, ParentSessionID: parent, IsSubagent: subagent, JobTreeRootSessionID: daemonID, ProfileID: "openai", Model: "gpt-5"}); err != nil {
			t.Fatal(err)
		}
	}
	save(forkID, daemonID, false)
	save(subID, daemonID, true)
	save(bareSubID, daemonID, true)
	save(viaSubID, subID, false)
	writeDelegateDescriptors(t, stateDir, daemonID, delegateLink{childID: forkID}, delegateLink{childID: subID}, delegateLink{childID: viaSubID, parentDelegateID: "dlg_" + subID})

	past := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	runDir := t.TempDir()
	writeRendezvous(t, runDir, rendezvous.Entry{PID: 1001, Protocol: "evener-appwire-v3", ThreadID: daemonID, SessionID: daemonID, Endpoint: protocolMismatchPeer(t)})
	roster := liveClaimRoster(runDir, &hubcore.StatusProber{})
	roster.Refresh()

	web := &WebServer{cfg: hubcore.WebConfig{Past: past, Roster: roster}}
	snapshot := web.navigationSnapshotInputs(t.Context())

	restartRequired := func(id string) bool {
		return slices.ContainsFunc(snapshot.live, func(entry hubcore.LiveEntry) bool {
			return entry.SessionID == id && entry.Status == appwire.ThreadStatusRestartRequired
		})
	}
	for name, id := range map[string]string{"fork continuation": forkID, "job-tree root under a subagent": viaSubID} {
		if !restartRequired(id) {
			t.Errorf("%s %s lost its restart_required state", name, id)
		}
	}
	for _, id := range []string{subID, bareSubID} {
		if slices.ContainsFunc(snapshot.live, func(entry hubcore.LiveEntry) bool { return entry.SessionID == id }) {
			t.Errorf("subagent %s produced a live entry", id)
		}
	}
	if snapshot.ownershipErr != nil {
		t.Errorf("ownership error = %v, want none: a subagent's ownership is never verified", snapshot.ownershipErr)
	}
}

// deletingSession returns the navigation row and location for a past session,
// asserting the project listing and the deep link agree on the delete scope.
func deletingSession(t *testing.T, projection navigationProjection, ref string) hubapi.NavigationSessionSummary {
	t.Helper()
	location, ok := projection.Location(ref)
	if !ok || location.Session == nil {
		t.Fatalf("no location for %q", ref)
	}
	project, ok := projection.Project("", location.ProjectKey, "")
	if !ok {
		t.Fatalf("no project %q for %q", location.ProjectKey, ref)
	}
	rows := append(append([]hubapi.NavigationSessionSummary{}, project.Current.Sessions...), project.Recent.Sessions...)
	for _, row := range rows {
		if row.Ref == ref {
			return row
		}
	}
	t.Fatalf("project %q does not list %q", location.ProjectKey, ref)
	return hubapi.NavigationSessionSummary{}
}

// A single-session delete expands to the whole tree only for an ACP root with
// delegated children. Every other row deletes just itself: an ACP root without
// children, a native root (its native subagents are retained), and an ACP child.
func TestNavigationDeletesChildrenScope(t *testing.T) {
	now := time.Now()
	delegated := func(id string, parent string) schema.SessionMeta {
		return schema.SessionMeta{ID: id, IsSubagent: true, ParentSessionID: parent, JobTreeRootSessionID: parent, ACPHarness: "fixture", CreatedAt: now, UpdatedAt: now}
	}
	past := hubcore.NewPastIndex("")
	past.SeedForTest([]schema.SessionMeta{
		{ID: "acp-root", ACPHarness: "fixture", CreatedAt: now, UpdatedAt: now},
		delegated("acp-child", "acp-root"),
		{ID: "acp-alone", ACPHarness: "fixture", CreatedAt: now, UpdatedAt: now},
		{ID: "native-root", CreatedAt: now, UpdatedAt: now},
		{ID: "native-child", IsSubagent: true, ParentSessionID: "native-root", CreatedAt: now, UpdatedAt: now},
	})
	web := NewWebServer(hubcore.WebConfig{Past: past})
	captured, err := (webNavigationSource{web: web}).Capture(t.Context(), "generation", now)
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}
	projection, err := buildNavigationProjection(t.Context(), captured.Inputs)
	if err != nil {
		t.Fatalf("buildNavigationProjection: %v", err)
	}

	for _, fixture := range []struct {
		ref  string
		want bool
	}{
		{ref: "local:acp-root", want: true},
		{ref: "local:acp-alone", want: false},
		{ref: "local:native-root", want: false},
	} {
		listed := deletingSession(t, projection, fixture.ref)
		location, _ := projection.Location(fixture.ref)
		for name, got := range map[string]bool{"listing": listed.DeletesChildren, "location": location.Session.DeletesChildren} {
			if got != fixture.want {
				t.Errorf("%s %s deletes_children = %v, want %v", name, fixture.ref, got, fixture.want)
			}
		}
	}

	// A delegate never gets a top-level row of its own, so pin its exclusion
	// where the delete scope is decided.
	if ids := deletedSessionChildIDs(past.All()); ids["acp-child"] || ids["native-child"] {
		t.Errorf("a delegate is marked as deleting children: %v", ids)
	}
}

// A session id never contains ':', so a ref with more than one colon names no
// session and must not parse into a host plus a colon-bearing session id.
func TestNavigationRefRejectsColonInSessionID(t *testing.T) {
	for _, id := range []string{"local:a:b", "host:a:b:c"} {
		if ref, err := navigationRef(id); err == nil {
			t.Fatalf("navigationRef(%q) = %+v, want error", id, ref)
		}
	}
}

func TestNavigationRefAcceptsBareAndQualifiedIDs(t *testing.T) {
	for id, want := range map[string]string{"abc": "local:abc", "local:abc": "local:abc", "host-1:abc": "host-1:abc"} {
		ref, err := navigationRef(id)
		if err != nil || ref.String() != want {
			t.Fatalf("navigationRef(%q) = %q, %v; want %q", id, ref.String(), err, want)
		}
	}
}

// A requested id matches a session when the strings are equal, when both name
// the same ref (a bare id is the local ref), or when a bare request names the
// thread of a local ref.
func TestSessionRefMatchesID(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		requested string
		actual    string
		want      bool
	}{
		{name: "identical strings", requested: "local:s1", actual: "local:s1", want: true},
		{name: "local ref against the bare id", requested: "local:abc", actual: "abc", want: true},
		{name: "bare id against the local ref", requested: "abc", actual: "local:abc", want: true},
		{name: "different local sessions", requested: "local:s1", actual: "local:s2", want: false},
		{name: "bare id against a remote ref", requested: "abc", actual: "remote:abc", want: false},
		{name: "remote ref against the bare id", requested: "remote:abc", actual: "abc", want: false},
		{name: "same thread on different sources", requested: "remote1:abc", actual: "remote2:abc", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := sessionRefMatchesID(tc.requested, tc.actual); got != tc.want {
				t.Fatalf("sessionRefMatchesID(%q, %q) = %v, want %v", tc.requested, tc.actual, got, tc.want)
			}
		})
	}
}
