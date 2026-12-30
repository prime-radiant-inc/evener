package hubcore

import (
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
)

// sharedPathProjects builds the tree for one directory path that the controller
// and the host "sfo" both use, each with one session recording the given
// origin, and returns its active project rows.
func sharedPathProjects(localOrigin, remoteOrigin string) []TreeProject {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	resolved := map[string]identifier.Project{
		"/shared/path": {ID: "shared-path-0123456789", CanonicalPath: "/shared/path"},
	}
	metas := []schema.SessionMeta{
		{
			ID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", CreatedAt: now, UpdatedAt: now,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/shared/path", GitOriginURL: localOrigin},
		},
		{
			ID: "sfo:01ARZ3NDEKTSV4RRFFQ69G5FAW", CreatedAt: now, UpdatedAt: now,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/shared/path", GitOriginURL: remoteOrigin},
		},
	}
	return BuildTreeAt(metas, nil, nil, now, resolved).Projects
}

// singleSourceProject returns the one row whose sessions all come from source.
func singleSourceProject(t *testing.T, projects []TreeProject, source string) TreeProject {
	t.Helper()
	for _, project := range projects {
		if sources := project.Sources; len(sources) == 1 && sources[0] == source {
			return project
		}
	}
	t.Fatalf("no row owned only by source %q among %+v", source, projects)
	return TreeProject{}
}

// A directory's repository is decided among the sessions of one source: when
// two hosts record different origins for the same path, each host's sessions
// keep their own row and origin rather than clearing both because they
// disagree.
func TestGroupTopLevelKeepsRepositoryPerSource(t *testing.T) {
	t.Parallel()
	projects := sharedPathProjects("git@github.com:owner/local.git", "git@github.com:owner/remote.git")
	if len(projects) != 2 {
		t.Fatalf("active projects = %d, want one row per host while their origins differ", len(projects))
	}
	if got := singleSourceProject(t, projects, "").Repository; got != "github.com/owner/local" {
		t.Errorf("local row repository = %q, want the local sessions' origin", got)
	}
	if got := singleSourceProject(t, projects, "sfo").Repository; got != "github.com/owner/remote" {
		t.Errorf("sfo row repository = %q, want the sfo sessions' origin", got)
	}
}

// A host whose sessions recorded no origin never borrows another host's origin
// for the same directory path: its row stays apart with no repository, so
// nothing can coalesce the directory by an origin it does not have.
func TestGroupTopLevelDoesNotLendRepositoryAcrossSources(t *testing.T) {
	t.Parallel()
	projects := sharedPathProjects("", "git@github.com:owner/remote.git")
	if len(projects) != 2 {
		t.Fatalf("active projects = %d, want the origin-less host's row kept apart", len(projects))
	}
	if got := singleSourceProject(t, projects, "").Repository; got != "" {
		t.Errorf("local row repository = %q, want none while its sessions recorded no origin", got)
	}
	if got := singleSourceProject(t, projects, "sfo").Repository; got != "github.com/owner/remote" {
		t.Errorf("sfo row repository = %q, want the sfo sessions' origin", got)
	}
}

// When every host's sessions recorded the same origin, the directory is one
// row that carries it as its repository and every host as a source.
func TestGroupTopLevelMergesRepositoryWhenSourcesAgree(t *testing.T) {
	t.Parallel()
	projects := sharedPathProjects("git@github.com:owner/shared.git", "https://github.com/owner/shared.git")
	if len(projects) != 1 {
		t.Fatalf("active projects = %d, want the one row both hosts share", len(projects))
	}
	project := projects[0]
	if project.Repository != "github.com/owner/shared" {
		t.Errorf("row repository = %q, want the origin every host recorded", project.Repository)
	}
	if !slices.Equal(project.Sources, []string{"", "sfo"}) {
		t.Errorf("row sources = %q, want both hosts", project.Sources)
	}
}

// A remote row's repository is the one its own hub normalized and sent on the
// row, read from GitRepository as given. Its origin URL may be empty because
// that hub's sanitizer could not link the raw origin (a short host with a
// home-relative path), so the controller must not look to the origin for it.
func TestGroupTopLevelReadsRemoteRepositoryFromOwner(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	resolved := map[string]identifier.Project{
		"/shared/path": {ID: "shared-path-0123456789", CanonicalPath: "/shared/path"},
	}
	metas := []schema.SessionMeta{
		{
			ID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", CreatedAt: now, UpdatedAt: now,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/shared/path", GitOriginURL: "gitbox:repos/tool.git"},
		},
		{
			ID: "sfo:01ARZ3NDEKTSV4RRFFQ69G5FAW", CreatedAt: now, UpdatedAt: now,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/shared/path", GitRepository: "gitbox/~/repos/tool"},
		},
	}
	projects := BuildTreeAt(metas, nil, nil, now, resolved).Projects
	if len(projects) != 1 {
		t.Fatalf("active projects = %+v, want the one row both hosts share", projects)
	}
	project := projects[0]
	if project.Repository != "gitbox/~/repos/tool" {
		t.Errorf("row repository = %q, want the owner's normalized value", project.Repository)
	}
	if !slices.Equal(project.Sources, []string{"", "sfo"}) {
		t.Errorf("row sources = %q, want both hosts", project.Sources)
	}
}
