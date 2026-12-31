package hubcore

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/rendezvous"
)

// sharedPathProjects builds the tree for one directory path that the controller
// and the host "sfo" both use, each with one session, and returns its active
// project rows. The controller's session records its raw origin, which this
// hub normalizes; the host's session carries the repository its own hub
// normalized and sent on its row.
func sharedPathProjects(localOrigin, remoteRepository string) []TreeProject {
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
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/shared/path", GitRepository: remoteRepository},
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
// the controller's session and a host's session record different repositories
// for the same path, each keeps its own row and repository rather than
// clearing both because they disagree.
func TestGroupTopLevelKeepsRepositoryPerSource(t *testing.T) {
	t.Parallel()
	projects := sharedPathProjects("git@github.com:owner/local.git", "github.com/owner/remote")
	if len(projects) != 2 {
		t.Fatalf("active projects = %d, want one row per host while their repositories differ", len(projects))
	}
	if got := singleSourceProject(t, projects, "").Repository; got != "github.com/owner/local" {
		t.Errorf("local row repository = %q, want the local sessions' origin", got)
	}
	if got := singleSourceProject(t, projects, "sfo").Repository; got != "github.com/owner/remote" {
		t.Errorf("sfo row repository = %q, want the repository the sfo hub sent", got)
	}
}

// A host whose hub sent no repository never borrows another host's repository
// for the same directory path: its row stays apart with no repository, so
// nothing can coalesce the directory by a repository it does not have.
func TestGroupTopLevelDoesNotLendRepositoryAcrossSources(t *testing.T) {
	t.Parallel()
	projects := sharedPathProjects("", "github.com/owner/remote")
	if len(projects) != 2 {
		t.Fatalf("active projects = %d, want the repository-less controller row kept apart", len(projects))
	}
	if got := singleSourceProject(t, projects, "").Repository; got != "" {
		t.Errorf("local row repository = %q, want none while its sessions recorded no origin", got)
	}
	if got := singleSourceProject(t, projects, "sfo").Repository; got != "github.com/owner/remote" {
		t.Errorf("sfo row repository = %q, want the repository the sfo hub sent", got)
	}
}

// When the controller's session and a host's session recorded the same origin,
// the directory is one row that carries its normalized repository and every
// host as a source: the host's hub sent its value, and this hub normalizes its
// own session's.
func TestGroupTopLevelMergesRepositoryWhenSourcesAgree(t *testing.T) {
	t.Parallel()
	projects := sharedPathProjects("git@github.com:owner/shared.git", "github.com/owner/shared")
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

// A directory whose sessions recorded no origin is a project of each host
// that runs sessions there. The controller's and the host's groups share a
// directory key but have no repository to join by, so they stay two rows,
// each holding only its own host's sessions.
func TestGroupTopLevelKeepsRepositorylessGroupsApartAcrossSources(t *testing.T) {
	t.Parallel()
	projects := sharedPathProjects("", "")
	if len(projects) != 2 {
		t.Fatalf("active projects = %+v, want one row per host", projects)
	}
	for _, source := range []string{"", "sfo"} {
		project := singleSourceProject(t, projects, source)
		if project.Repository != "" || len(project.Current)+len(project.Recent)+len(project.Archived) != 1 {
			t.Errorf("row of source %q = repository %q with %d sessions, want no repository and only its own host's session", source, project.Repository, len(project.Current)+len(project.Recent)+len(project.Archived))
		}
	}
}

const (
	sharedCheckoutLocalID  = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	sharedCheckoutRemoteID = "sfo:01ARZ3NDEKTSV4RRFFQ69G5FAW"
	sharedCheckoutRootID   = "work-0123456789"
	sharedCheckoutOwnID    = "service-0123456789"
)

// sharedCheckoutTree builds the tree for the controller and the host "sfo"
// both running a session in /work/service. The controller's checkout root is
// /work, so its resolution walks the directory up to that project; reported is
// the identity the host's own hub reported for its session, keyed by session
// ID, and repository is the normalized repository that hub sent on the row.
// live is the live roster and decisions the archive decisions, as the tree
// receives them.
func sharedCheckoutTree(reported map[string]identifier.Project, repository string, live []LiveEntry, decisions map[ArchiveKey]bool) Tree {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	resolved := map[string]identifier.Project{
		"/work":         {ID: sharedCheckoutRootID, CanonicalPath: "/work"},
		"/work/service": {ID: sharedCheckoutRootID, CanonicalPath: "/work"},
	}
	metas := []schema.SessionMeta{
		{
			ID: sharedCheckoutLocalID, CreatedAt: now, UpdatedAt: now,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/work/service", GitOriginURL: "git@github.com:owner/checkout.git"},
		},
		{
			ID: sharedCheckoutRemoteID, CreatedAt: now, UpdatedAt: now,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/work/service", GitRepository: repository},
		},
	}
	for at := range live {
		live[at].WorkingDir = "/work/service"
		live[at].Entry = rendezvous.Entry{SessionID: live[at].SessionID, SourceID: sessionSourceFromID(live[at].SessionID), StartedAt: now, WorkingDir: "/work/service"}
	}
	return BuildTreeAtWithReportedProjects(metas, live, decisions, now, resolved, reported)
}

// sharedCheckoutProjects returns the shared-checkout tree's project rows with
// no live sessions and no archive decisions.
func sharedCheckoutProjects(reported map[string]identifier.Project, repository string) []TreeProject {
	return sharedCheckoutTree(reported, repository, nil, nil).Projects
}

// sharedCheckoutAwaiting is a live roster in which the host's session awaits
// a person, so it has a Needs-you row, and the controller's is idle.
func sharedCheckoutAwaiting() []LiveEntry {
	return []LiveEntry{
		{SessionID: sharedCheckoutLocalID, Status: "idle"},
		{SessionID: sharedCheckoutRemoteID, Status: "awaiting", PendingAsk: true},
	}
}

// A host's session is grouped under the identity its own hub reported for
// it. The controller's resolution walks the session's directory up to the
// controller's checkout root, which on the host may be the root of a different
// repository, so the host's row carries that identity's key, name and working
// directory, and the repository its hub sent still rides on the row.
func TestGroupTopLevelKeysRemoteSessionByReportedIdentity(t *testing.T) {
	t.Parallel()
	reported := map[string]identifier.Project{
		sharedCheckoutRemoteID: {ID: sharedCheckoutOwnID, CanonicalPath: "/work/service"},
	}
	projects := sharedCheckoutProjects(reported, "github.com/owner/service")
	if len(projects) != 2 {
		t.Fatalf("active projects = %+v, want one row per host", projects)
	}
	local := singleSourceProject(t, projects, "")
	if local.Key != sharedCheckoutRootID || local.WorkingDir != "/work" {
		t.Errorf("controller's row = key %q working dir %q, want its own checkout root's identity /work", local.Key, local.WorkingDir)
	}
	remote := singleSourceProject(t, projects, "sfo")
	if remote.Key != sharedCheckoutOwnID || remote.WorkingDir != "/work/service" || remote.Name != "service" {
		t.Errorf("sfo row = key %q working dir %q name %q, want the reported identity %s at /work/service", remote.Key, remote.WorkingDir, remote.Name, sharedCheckoutOwnID)
	}
	if remote.Repository != "github.com/owner/service" {
		t.Errorf("sfo row repository = %q, want the repository its hub sent", remote.Repository)
	}
}

// A host's session whose hub reported no identity, or one that is not a
// well-formed project ID, keeps the controller's path resolution for its
// directory.
func TestGroupTopLevelFallsBackToPathResolutionWithoutReportedIdentity(t *testing.T) {
	t.Parallel()
	for name, reported := range map[string]map[string]identifier.Project{
		"none":      nil,
		"elsewhere": {sharedCheckoutLocalID: {ID: sharedCheckoutOwnID, CanonicalPath: "/work/service"}},
		"malformed": {sharedCheckoutRemoteID: {ID: "not a project", CanonicalPath: "/work/service"}},
	} {
		projects := sharedCheckoutProjects(reported, "github.com/owner/checkout")
		if len(projects) != 1 {
			t.Errorf("%s: active projects = %+v, want both hosts' sessions in the controller's /work row", name, projects)
			continue
		}
		project := projects[0]
		if project.Key != "work-0123456789" || project.WorkingDir != "/work" {
			t.Errorf("%s: row = key %q working dir %q, want the controller's resolution of /work/service", name, project.Key, project.WorkingDir)
		}
		if !slices.Equal(project.Sources, []string{"", "sfo"}) {
			t.Errorf("%s: row sources = %q, want both hosts", name, project.Sources)
		}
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

// The hub that owns a remote row is the only source of its repository: it
// normalizes its own session's origin and sends that value on the row. A host
// that sent none has a row with no repository whatever origin its hub
// sanitized, because this hub normalizes only its own sessions' origins. The
// sanitized origin of a transport helper with a credential among its arguments
// still carries those arguments, so normalizing it here would publish them as
// the row's repository.
func TestGroupTopLevelDoesNotNormalizeARemoteRowsOrigin(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	resolved := map[string]identifier.Project{
		"/shared/path": {ID: "shared-path-0123456789", CanonicalPath: "/shared/path"},
	}
	for name, origin := range map[string]string{
		"https URL":                  "https://github.com/owner/remote.git",
		"scp-like remote":            "git@github.com:owner/remote.git",
		"transport helper arguments": "ssh://helper.example/~/:sh -c 'cat /run/token' --token SECRET",
	} {
		metas := []schema.SessionMeta{
			{
				ID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", CreatedAt: now, UpdatedAt: now,
				EnvInfo: schema.EnvironmentInfo{WorkingDir: "/shared/path", GitOriginURL: "git@github.com:owner/local.git"},
			},
			{
				ID: "sfo:01ARZ3NDEKTSV4RRFFQ69G5FAW", CreatedAt: now, UpdatedAt: now,
				EnvInfo: schema.EnvironmentInfo{WorkingDir: "/shared/path", GitOriginURL: origin},
			},
		}
		projects := BuildTreeAt(metas, nil, nil, now, resolved).Projects
		if got := singleSourceProject(t, projects, "sfo").Repository; got != "" {
			t.Errorf("%s: sfo row repository = %q, want none while its hub sent none", name, got)
		}
		if got := singleSourceProject(t, projects, "").Repository; got != "github.com/owner/local" {
			t.Errorf("%s: local row repository = %q, want the controller's normalization of its own session's origin", name, got)
		}
	}
}

// A project archive decision is stored under the owning source and the
// project identity. A host's flat row carries the archived fact when that
// decision is stored under the identity the host's hub reported, the identity
// its project row is grouped under; a decision under the controller's
// resolution of the same path is another project's and does not reach it.
// Without a reported identity the row keeps the controller's resolution.
func TestFlatRowCarriesArchivedFactUnderReportedIdentity(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		reported   map[string]identifier.Project
		decisionID string
		archived   bool
	}{
		{
			name:       "decision under the reported identity",
			reported:   map[string]identifier.Project{sharedCheckoutRemoteID: {ID: sharedCheckoutOwnID, CanonicalPath: "/work/service"}},
			decisionID: sharedCheckoutOwnID,
			archived:   true,
		},
		{
			name:       "decision under the controller's identity",
			reported:   map[string]identifier.Project{sharedCheckoutRemoteID: {ID: sharedCheckoutOwnID, CanonicalPath: "/work/service"}},
			decisionID: sharedCheckoutRootID,
			archived:   false,
		},
		{
			name:       "no reported identity",
			decisionID: sharedCheckoutRootID,
			archived:   true,
		},
	} {
		decisions := map[ArchiveKey]bool{ProjectDecisionKey("sfo", tc.decisionID): true}
		tree := sharedCheckoutTree(tc.reported, "", sharedCheckoutAwaiting(), decisions)
		row, ok := findNode(tree.NeedsYou, sharedCheckoutRemoteID)
		if !ok {
			t.Errorf("%s: the host's awaiting session has no Needs-you row", tc.name)
			continue
		}
		if row.Archived != tc.archived {
			t.Errorf("%s: Needs-you row Archived = %v, want %v", tc.name, row.Archived, tc.archived)
		}
	}
}

// A host's flat rows name the project by the identity its own hub reported,
// as its project row does, rather than by the controller's resolution of the
// same path.
func TestFlatRowsNameRemoteSessionByReportedIdentity(t *testing.T) {
	t.Parallel()
	reported := map[string]identifier.Project{sharedCheckoutRemoteID: {ID: sharedCheckoutOwnID, CanonicalPath: "/work/service"}}
	tree := sharedCheckoutTree(reported, "", sharedCheckoutAwaiting(), nil)
	for _, tier := range []struct {
		name string
		rows []TreeNode
	}{{"Live", tree.Live}, {"Needs-you", tree.NeedsYou}} {
		remote, ok := findNode(tier.rows, sharedCheckoutRemoteID)
		if !ok {
			t.Errorf("the host's session has no %s row", tier.name)
			continue
		}
		if remote.Project != filepath.Base("/work/service") {
			t.Errorf("host %s row project = %q, want the reported identity's checkout name", tier.name, remote.Project)
		}
	}
	local, ok := findNode(tree.Live, sharedCheckoutLocalID)
	if !ok {
		t.Fatal("the controller's session has no Live row")
	}
	if local.Project != filepath.Base("/work") {
		t.Errorf("controller Live row project = %q, want its own checkout root's name", local.Project)
	}
}
