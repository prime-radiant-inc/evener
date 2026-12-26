package hubcore

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/rendezvous"
)

func TestBuildTreeCanonicalProjectAggregation(t *testing.T) {
	root := t.TempDir()
	main := filepath.Join(root, "shared")
	initHubTestRepo(t, main)
	linked := filepath.Join(root, "linked")
	runHubTestGit(t, main, "worktree", "add", "-q", linked, "-b", "feature")
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(linked, alias); err != nil {
		t.Fatal(err)
	}
	clone := filepath.Join(root, "other", "shared")
	if err := os.MkdirAll(filepath.Dir(clone), 0o755); err != nil {
		t.Fatal(err)
	}
	runHubTestGit(t, root, "clone", "-q", main, clone)
	now := time.Unix(1_700_000_000, 0)
	paths := []string{main, linked, alias, clone}
	metas := make([]schema.SessionMeta, 0, len(paths))
	for i, path := range paths {
		metas = append(metas, schema.SessionMeta{
			ID: fmt.Sprintf("canonical-%d", i), CreatedAt: now, UpdatedAt: now,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: path},
		})
	}
	tree := buildTreeAtResolved(metas, nil, nil, now)
	if len(tree.Projects) != 2 {
		t.Fatalf("projects=%d, want shared main/worktree/symlink plus distinct clone: %+v", len(tree.Projects), tree)
	}
	for _, project := range tree.Projects {
		if err := identifier.ValidateProjectID(project.Key); err != nil {
			t.Fatalf("project key %q is not canonical: %v", project.Key, err)
		}
		if project.WorkingDir == main && len(allSessions(project)) != 3 {
			t.Fatalf("shared project sessions=%d, want 3: %+v", len(allSessions(project)), project)
		}
	}
}

func TestBuildTreeClearReplacementUsesStableWorkspaceRef(t *testing.T) {
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	metas := []schema.SessionMeta{{
		ID:             "old-instance",
		CreatedAt:      now,
		UpdatedAt:      now,
		OriginalPrompt: "old prompt",
		EnvInfo:        schema.EnvironmentInfo{WorkingDir: "/workspace"},
	}}
	live := []LiveEntry{{
		Entry: rendezvous.Entry{
			SourceID:     "local",
			SessionID:    "new-instance",
			WorkspaceRef: "local:old-instance",
			WorkingDir:   "/workspace",
		},
		SessionID: "new-instance",
		Status:    appwire.ThreadStatusIdle,
	}}
	projects := map[string]identifier.Project{
		"/workspace": {ID: "project", CanonicalPath: "/workspace"},
	}

	tree := BuildTreeAt(metas, live, nil, now, projects)
	if len(tree.Live) != 1 || tree.Live[0].ID != "new-instance" || tree.Live[0].Ref != "local:old-instance" {
		t.Fatalf("live replacement = %#v, want new instance with stable ref", tree.Live)
	}
	if len(tree.Projects) != 1 {
		t.Fatalf("projects = %#v, want one project", tree.Projects)
	}
	sessions := allSessions(tree.Projects[0])
	if len(sessions) != 1 || sessions[0].ID != "new-instance" || sessions[0].Ref != "local:old-instance" {
		t.Fatalf("project replacement = %#v, want only new instance with stable ref", sessions)
	}
	if sessions[0].Title == "old prompt" {
		t.Fatalf("project replacement inherited retired title: %#v", sessions[0])
	}

	live[0].probedName = "replacement-name"
	tree = BuildTreeAt(metas, live, nil, now, nil)
	if len(tree.Projects) != 1 {
		t.Fatalf("unresolved replacement projects = %#v, want the live replacement to retain its project row", tree.Projects)
	}
	sessions = allSessions(tree.Projects[0])
	if len(sessions) != 1 || sessions[0].ID != "new-instance" {
		t.Fatalf("unresolved project replacement = %#v, want only new instance", sessions)
	}
	if sessions[0].Title != live[0].probedName || tree.Live[0].Title != live[0].probedName {
		t.Fatalf("unindexed replacement titles: project=%q live=%q", sessions[0].Title, tree.Live[0].Title)
	}
}

// The replacement keeps the conversation's one row after its daemon has ended:
// the saved record names the conversation, and the session that was cleared does
// not come back beside it or in its place.
func TestBuildTreeEndedClearReplacementKeepsTheConversationsRow(t *testing.T) {
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	meta := func(id, workspaceRef string, created time.Time) schema.SessionMeta {
		return schema.SessionMeta{
			ID: id, WorkspaceRef: workspaceRef, CreatedAt: created, UpdatedAt: created, OriginalPrompt: id,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/workspace"},
		}
	}
	metas := []schema.SessionMeta{
		meta("opened", "", now.Add(-3*time.Hour)),
		// Every replacement keeps its claim, so the newest one decides.
		meta("between", "local:opened", now.Add(-2*time.Hour)),
		meta("current", "local:opened", now.Add(-time.Hour)),
	}
	projects := map[string]identifier.Project{"/workspace": {ID: "project", CanonicalPath: "/workspace"}}
	rows := func(decisions map[ArchiveKey]bool) map[string]string {
		tree := BuildTreeAt(metas, nil, decisions, now, projects)
		refs := map[string]string{}
		for _, project := range append(tree.Projects, tree.ArchivedProjects...) {
			for _, tier := range []string{"current", "recent", "archived"} {
				nodes, _ := project.TierRows(tier)
				for _, node := range nodes {
					refs[node.ID] = tier + " " + node.Ref
				}
			}
		}
		return refs
	}

	if got := rows(nil); len(got) != 1 || got["current"] != "current local:opened" {
		t.Errorf("rows = %v, want the newest replacement alone under the conversation's ref", got)
	}
	// A person archives the row they see, which the client names by its ref.
	archived := map[ArchiveKey]bool{{Kind: "session", ID: NormalizeDecisionSessionID("local:opened")}: true}
	if got := rows(archived); got["current"] != "archived local:opened" {
		t.Errorf("rows = %v, want the archived conversation in the archived tier", got)
	}
}

// A replaced daemon's NeedsYou row must carry the same stable workspace ref as
// its Live and project rows. The NeedsYou node literal omitted Ref, so
// navigationNodeRef fell back to the new instance ID; a client that matches
// Needs-you membership to rows by ref then missed the session.
func TestBuildTreeClearReplacementNeedsYouUsesStableWorkspaceRef(t *testing.T) {
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	metas := []schema.SessionMeta{{
		ID:             "old-instance",
		CreatedAt:      now,
		UpdatedAt:      now,
		OriginalPrompt: "old prompt",
		EnvInfo:        schema.EnvironmentInfo{WorkingDir: "/workspace"},
	}}
	live := []LiveEntry{{
		Entry: rendezvous.Entry{
			SourceID:     "local",
			SessionID:    "new-instance",
			WorkspaceRef: "local:old-instance",
			WorkingDir:   "/workspace",
		},
		SessionID:  "new-instance",
		Status:     appwire.ThreadStatusAwaiting,
		PendingAsk: true,
	}}
	projects := map[string]identifier.Project{
		"/workspace": {ID: "project", CanonicalPath: "/workspace"},
	}

	tree := BuildTreeAt(metas, live, nil, now, projects)
	if len(tree.NeedsYou) != 1 || tree.NeedsYou[0].ID != "new-instance" || tree.NeedsYou[0].Ref != "local:old-instance" {
		t.Fatalf("needs-you replacement = %#v, want new instance with stable ref", tree.NeedsYou)
	}
	if len(tree.Live) != 1 || tree.Live[0].Ref != "local:old-instance" {
		t.Fatalf("live replacement ref = %#v, want local:old-instance", tree.Live)
	}
}

func TestBuildTreeDoesNotUseCrossSourceWorkspaceRef(t *testing.T) {
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	metas := []schema.SessionMeta{{
		ID:        "old-instance",
		CreatedAt: now,
		UpdatedAt: now,
		EnvInfo:   schema.EnvironmentInfo{WorkingDir: "/workspace"},
	}}
	live := []LiveEntry{{
		Entry: rendezvous.Entry{
			SourceID:     "local",
			SessionID:    "new-instance",
			WorkspaceRef: "other:old-instance",
			WorkingDir:   "/workspace",
		},
		SessionID: "new-instance",
		Status:    appwire.ThreadStatusIdle,
	}}
	projects := map[string]identifier.Project{
		"/workspace": {ID: "project", CanonicalPath: "/workspace"},
	}

	tree := BuildTreeAt(metas, live, nil, now, projects)
	if len(tree.Live) != 1 || tree.Live[0].Ref != "" {
		t.Fatalf("cross-source live ref = %#v, want the instance ID fallback", tree.Live)
	}
	sessions := allSessions(tree.Projects[0])
	if len(sessions) != 2 {
		t.Fatalf("cross-source metadata = %#v, want both independent sessions", sessions)
	}
}

func TestBuildTreeLiveAndNeedsYouUseCanonicalProjectName(t *testing.T) {
	const workingDir = "/srv/evener/cmd"
	project := identifier.Project{ID: "project-evener", CanonicalPath: "/srv/evener"}
	resolved := map[string]identifier.Project{workingDir: project}
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	metas := []schema.SessionMeta{
		{ID: "live", UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: workingDir}},
		{ID: "needs", UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: workingDir}},
	}
	live := []LiveEntry{
		{SessionID: "live", WorkingDir: workingDir, Project: project, Status: appwire.ThreadStatusIdle},
		{SessionID: "needs", WorkingDir: workingDir, Project: project, Status: appwire.ThreadStatusAwaiting, PendingAsk: true},
	}

	tree := BuildTreeAt(metas, live, map[ArchiveKey]bool{}, now, resolved)

	liveRow, ok := findNode(tree.Live, "live")
	if !ok {
		t.Fatal("live row missing from the Live tier")
	}
	if liveRow.Project != "evener" {
		t.Errorf("Live project = %q, want the canonical checkout name %q", liveRow.Project, "evener")
	}
	needsRow, ok := findNode(tree.NeedsYou, "needs")
	if !ok {
		t.Fatal("needs row missing from the Needs-you tier")
	}
	if needsRow.Project != "evener" {
		t.Errorf("Needs-you project = %q, want the canonical checkout name %q", needsRow.Project, "evener")
	}
}

// A remote project's archive decision is stored under (source, project ID). The
// tree must consult the owning source when it decides whether the project is
// archived, or the decision is written but never read back and the archived
// project keeps rendering in the active list.
func TestBuildTreeReadsBackSourceQualifiedProjectArchive(t *testing.T) {
	now := time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)
	const path = "/srv/remote/alpha"
	projects := map[string]identifier.Project{path: {ID: "proj-alpha", CanonicalPath: path}}
	decisions := map[ArchiveKey]bool{{Kind: "project", ID: "proj-alpha", Source: "host-a"}: true}

	remoteMeta := schema.SessionMeta{
		ID:        "host-a:t1",
		CreatedAt: now,
		UpdatedAt: now,
		EnvInfo:   schema.EnvironmentInfo{WorkingDir: path},
	}
	tree := BuildTreeAt([]schema.SessionMeta{remoteMeta}, nil, decisions, now, projects)
	if len(tree.Projects) != 0 || len(tree.ArchivedProjects) != 1 {
		t.Fatalf("remote archived project: active=%d archived=%d, want the row moved to ArchivedProjects",
			len(tree.Projects), len(tree.ArchivedProjects))
	}
	if archived := tree.ArchivedProjects[0]; !archived.IsArchived || archived.Key != "proj-alpha" {
		t.Fatalf("archived project = %+v, want proj-alpha IsArchived", archived)
	}
	if sources := tree.ArchivedProjects[0].Sources; len(sources) != 1 || sources[0] != "host-a" {
		t.Fatalf("archived project sources = %q, want [host-a]", sources)
	}

	// The controller's own project sharing the remote project's ID must not be
	// archived by the remote host's decision: the source dimension keeps them
	// distinct even though the project ID (and path) match.
	localMeta := schema.SessionMeta{
		ID:        "local-alpha",
		CreatedAt: now,
		UpdatedAt: now,
		EnvInfo:   schema.EnvironmentInfo{WorkingDir: path},
	}
	tree = BuildTreeAt([]schema.SessionMeta{localMeta}, nil, decisions, now, projects)
	if len(tree.Projects) != 1 || tree.Projects[0].IsArchived {
		t.Fatalf("local project with the same ID: %+v, want it active and unaffected by host-a's decision", tree.Projects)
	}
}

// A project whose sessions come from two hosts merges into one row carrying both
// sources, but an archive decision stays source-qualified. Host-a's decision must
// clear only host-a's live session; consulting the merged source set would drop
// host-b's still-live session from the rail.
func TestBuildTreeLiveFilterUsesEntrySourceForMergedProject(t *testing.T) {
	now := time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)
	const path = "/srv/shared/alpha"
	projects := map[string]identifier.Project{path: {ID: "proj-alpha", CanonicalPath: path}}
	decisions := map[ArchiveKey]bool{{Kind: "project", ID: "proj-alpha", Source: "host-a"}: true}

	metas := []schema.SessionMeta{
		{ID: "host-a:t1", CreatedAt: now, UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: path}},
		{ID: "host-b:t1", CreatedAt: now, UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: path}},
	}
	live := []LiveEntry{
		{SourceID: "host-a", SessionID: "host-a:t1", Status: appwire.ThreadStatusIdle, Project: projects[path]},
		{SourceID: "host-b", SessionID: "host-b:t1", Status: appwire.ThreadStatusIdle, Project: projects[path]},
	}
	tree := BuildTreeAt(metas, live, decisions, now, projects)

	if len(tree.Live) != 1 || tree.Live[0].ID != "host-b:t1" {
		t.Fatalf("live = %#v, want only host-b's session: host-a archived its own project and must not hide host-b's", tree.Live)
	}
	// Placement must agree with that filter. host-b still owns a current
	// session here, so host-a's own decision cannot move the shared row (and
	// host-b's session under it) into the archived catalog: the reviewer's
	// "any owning source" union left the same session live in one section and
	// archived in the other.
	if len(tree.Projects) != 1 || tree.Projects[0].Key != "proj-alpha" {
		t.Fatalf("projects = %#v, want the merged row in the active catalog: one source's decision must not archive a row another source still owns", tree.Projects)
	}
	if len(tree.ArchivedProjects) != 0 {
		t.Fatalf("archived projects = %#v, want none: host-b never archived the shared project", tree.ArchivedProjects)
	}

	// With every owning source archived, the shared row does move — and its
	// sessions leave the Live tier with it.
	both := map[ArchiveKey]bool{
		{Kind: "project", ID: "proj-alpha", Source: "host-a"}: true,
		{Kind: "project", ID: "proj-alpha", Source: "host-b"}: true,
	}
	tree = BuildTreeAt(metas, live, both, now, projects)
	if len(tree.Live) != 0 {
		t.Fatalf("live = %#v, want none once every owning source archived the project", tree.Live)
	}
	if len(tree.Projects) != 0 || len(tree.ArchivedProjects) != 1 || tree.ArchivedProjects[0].Key != "proj-alpha" {
		t.Fatalf("projects = %#v, archived = %#v, want the merged row archived once every owning source archived it", tree.Projects, tree.ArchivedProjects)
	}
}

// Snapshot promises a deep immutable copy, so the private Sources slice must be
// cloned too: mutating the snapshot must not reach the retained tree, a nil
// source list stays nil, and an empty one stays non-nil.
func TestTreeSnapshotClonesProjectSources(t *testing.T) {
	tree := Tree{
		Projects: []TreeProject{
			{Key: "p", Sources: []string{"host-a", "host-b"}},
			{Key: "q"},
		},
		ArchivedProjects: []TreeProject{{Key: "r", Sources: []string{}}},
	}
	snapshot := tree.Snapshot()

	snapshot.Projects[0].Sources[0] = "mutated"
	if tree.Projects[0].Sources[0] != "host-a" {
		t.Fatalf("mutating the snapshot changed the retained tree: %q", tree.Projects[0].Sources[0])
	}
	if snapshot.Projects[1].Sources != nil {
		t.Fatalf("nil Sources became non-nil: %#v", snapshot.Projects[1].Sources)
	}
	if snapshot.ArchivedProjects[0].Sources == nil {
		t.Fatalf("empty Sources became nil: %#v", snapshot.ArchivedProjects[0].Sources)
	}
}

func initHubTestRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	runHubTestGit(t, filepath.Dir(dir), "init", "-q", filepath.Base(dir))
	runHubTestGit(t, dir, "add", ".")
	runHubTestGit(t, dir, "-c", "user.name=evener-test", "-c", "user.email=evener-test@example.invalid", "commit", "-q", "--allow-empty", "-m", "init")
}

func runHubTestGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func TestBuildTree_GroupsByProjectWithSubagentsAndForks(t *testing.T) {
	now := time.Now()
	metas := []schema.SessionMeta{
		// Active branch — newer, holds the original session's name. Top-level.
		{ID: "01ACTIVE", UpdatedAt: now, OriginalPrompt: "fix replay bug",
			EnvInfo:         schema.EnvironmentInfo{WorkingDir: "/projects/evener-hub"},
			ParentSessionID: "01OLDORIG", DivergenceTurn: 7},
		// Subagent of the active branch.
		{ID: "01SUB1", UpdatedAt: now.Add(-time.Minute), OriginalPrompt: "verify",
			EnvInfo:         schema.EnvironmentInfo{WorkingDir: "/projects/evener-hub"},
			ParentSessionID: "01ACTIVE", IsSubagent: true},
		// Snapshotted original — older transcript preserved. Has ForkLabel.
		// Becomes a dim child of 01ACTIVE (the active branch references it).
		{ID: "01OLDORIG", UpdatedAt: now.Add(-2 * time.Hour), OriginalPrompt: "fix replay bug",
			EnvInfo:   schema.EnvironmentInfo{WorkingDir: "/projects/evener-hub"},
			ForkLabel: "before TDD"},
		// Unrelated session in same project.
		{ID: "01OTHER", UpdatedAt: now.Add(-15 * time.Minute), OriginalPrompt: "rename column",
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener-hub"}},
	}
	live := []LiveEntry{
		{PID: 1, SessionID: "01ACTIVE", Status: appwire.ThreadStatusActive},
		{PID: 2, SessionID: "01SUB1", Status: appwire.ThreadStatusActive},
	}

	tree := buildTree(metas, live)

	// One project
	if len(tree.Projects) != 1 {
		t.Fatalf("projects: %d", len(tree.Projects))
	}
	proj := tree.Projects[0]
	if proj.Name != "evener-hub" {
		t.Errorf("name: %q", proj.Name)
	}

	// Top-level sessions: 01ACTIVE then 01OTHER (newest created first).
	// 01OLDORIG is NOT top-level — it's the snapshotted original under 01ACTIVE.
	sessions := allSessions(proj)
	if len(sessions) != 2 {
		t.Fatalf("sessions: %d", len(sessions))
	}
	if sessions[0].ID != "01ACTIVE" {
		t.Errorf("[0]: %q", sessions[0].ID)
	}
	if sessions[1].ID != "01OTHER" {
		t.Errorf("[1]: %q", sessions[1].ID)
	}

	// Children of 01ACTIVE: the snapshotted original (fork) only. The subagent
	// has no row.
	children := sessions[0].Children
	if len(children) != 1 {
		t.Fatalf("children: %d", len(children))
	}
	if children[0].ID != "01OLDORIG" || children[0].Kind != "fork" {
		t.Errorf("[0]: %s/%s", children[0].ID, children[0].Kind)
	}
	// Fork title includes the label.
	if !strings.Contains(children[0].Title, "before TDD") {
		t.Errorf("fork title missing label: %q", children[0].Title)
	}

	// 01OTHER has no children
	if len(sessions[1].Children) != 0 {
		t.Errorf("01OTHER should have no children, got %d", len(sessions[1].Children))
	}

	// Live: 1 top-level row (01ACTIVE). 01SUB1 is a live subagent and has no
	// row. 01OLDORIG is not live, so it is absent from the Live tier entirely.
	if len(tree.Live) != 1 {
		t.Fatalf("live: %d", len(tree.Live))
	}
	if tree.Live[0].ID != "01ACTIVE" {
		t.Fatalf("live[0]: %q, want 01ACTIVE", tree.Live[0].ID)
	}
	if liveChildren := tree.Live[0].Children; len(liveChildren) != 0 {
		t.Fatalf("live[0] children = %#v, want none", liveChildren)
	}

	// Rollup state for the project: active (the most-attention live state).
	if proj.RollupState != "active" {
		t.Errorf("rollup: %q", proj.RollupState)
	}
}

func TestBuildTree_ProjectsRunningSubagentOnChild(t *testing.T) {
	now := time.Date(2026, 7, 13, 20, 0, 0, 0, time.UTC)
	metas := []schema.SessionMeta{
		{ID: "01PARENT", CreatedAt: now, UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
		{ID: "01CHILD", CreatedAt: now, UpdatedAt: now, ParentSessionID: "01PARENT", IsSubagent: true, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
	}
	live := []LiveEntry{{
		PID:                1,
		SessionID:          "01PARENT",
		Status:             appwire.ThreadStatusIdle,
		RunningSubagentIDs: []string{"01CHILD"},
	}}

	tree := buildTreeAtResolved(metas, live, nil, now)
	if len(tree.Projects) != 1 {
		t.Fatalf("projects = %d, want 1", len(tree.Projects))
	}
	project := tree.Projects[0]
	sessions := allSessions(project)
	if len(sessions) != 1 || len(sessions[0].Children) != 0 {
		t.Fatalf("sessions = %+v, want one parent with no children", sessions)
	}
	if sessions[0].State != "idle" {
		t.Fatalf("parent state = %q, want idle", sessions[0].State)
	}
	// The child is listed (in-process, resumable) but the daemon carried no
	// state for it. Liveness is not activity: an old daemon or a settled
	// delegate with no carried state folds to idle, not active.
	if project.RollupState != "idle" || project.RollupLive != 0 || project.Expanded {
		t.Fatalf("project rollup = state %q live %d expanded %v, want idle/0/false", project.RollupState, project.RollupLive, project.Expanded)
	}

	tree = buildTreeAtResolved(metas, []LiveEntry{{PID: 1, SessionID: "01PARENT", Status: appwire.ThreadStatusIdle}}, nil, now)
	project = tree.Projects[0]
	if project.RollupState != "idle" || project.RollupLive != 0 || project.Expanded {
		t.Fatalf("stopped child projection = rollup %q/%d expanded %v", project.RollupState, project.RollupLive, project.Expanded)
	}
}

// A live parent's RunningSubagentIDs is a liveness set: every non-closed
// in-process descendant is listed, working or settled. When the daemon
// carries the descendant's own projected status (RunningSubagentStates), the
// project rollup must use THAT state instead of blanket "active". An ID with
// no carried state (old daemon, legacy job discovery) must NOT read as
// active: liveness alone is not activity, and a settled-but-resumable
// delegate that the daemon failed to carry a state for would otherwise keep
// the project working forever, inflating the working count.
func TestBuildTree_RunningSubagentUsesCarriedState(t *testing.T) {
	now := time.Date(2026, 7, 13, 20, 0, 0, 0, time.UTC)
	metas := []schema.SessionMeta{
		{ID: "01PARENT", CreatedAt: now, UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
		{ID: "01IDLE", CreatedAt: now, UpdatedAt: now, ParentSessionID: "01PARENT", IsSubagent: true, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
		{ID: "01BUSY", CreatedAt: now, UpdatedAt: now, ParentSessionID: "01PARENT", IsSubagent: true, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
		{ID: "01NOSTATE", CreatedAt: now, UpdatedAt: now, ParentSessionID: "01PARENT", IsSubagent: true, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
	}
	live := []LiveEntry{{
		PID:                   1,
		SessionID:             "01PARENT",
		Status:                appwire.ThreadStatusIdle,
		RunningSubagentIDs:    []string{"01IDLE", "01BUSY", "01NOSTATE"},
		RunningSubagentStates: map[string]string{"01IDLE": "idle", "01BUSY": "active"},
	}}

	tree := buildTreeAtResolved(metas, live, nil, now)
	if len(tree.Projects) != 1 {
		t.Fatalf("projects = %d, want 1", len(tree.Projects))
	}
	project := tree.Projects[0]
	sessions := allSessions(project)
	if len(sessions) != 1 || len(sessions[0].Children) != 0 {
		t.Fatalf("sessions = %+v, want one parent with no children", sessions)
	}
	// One genuinely working child keeps the project live; the idle and
	// no-state ones must not inflate the working count.
	if project.RollupState != "active" || project.RollupLive != 1 {
		t.Errorf("project rollup = state %q live %d, want active/1", project.RollupState, project.RollupLive)
	}

	// With every child idle, nothing is working: the project goes quiet.
	live[0].RunningSubagentStates = map[string]string{"01IDLE": "idle", "01BUSY": "idle", "01NOSTATE": "idle"}
	tree = buildTreeAtResolved(metas, live, nil, now)
	project = tree.Projects[0]
	if project.RollupState != "idle" || project.RollupLive != 0 || project.Expanded {
		t.Errorf("all-idle rollup = state %q live %d expanded %v, want idle/0/false", project.RollupState, project.RollupLive, project.Expanded)
	}
}

func TestBuildTree_UsesGeneratedNameForSessionTitle(t *testing.T) {
	tree := buildTree([]schema.SessionMeta{{
		ID:             "01NAMED",
		Name:           "Launch Config Cheap Model",
		OriginalPrompt: "unrelated original prompt",
		UpdatedAt:      time.Now(),
	}}, nil)
	if len(tree.Projects) != 1 || len(allSessions(tree.Projects[0])) != 1 {
		t.Fatalf("unexpected tree shape: %#v", tree)
	}
	if got := allSessions(tree.Projects[0])[0].Title; got != "Launch Config Cheap Model" {
		t.Fatalf("session title = %q, want generated name", got)
	}
}

func TestBuildTree_TruncatesLongOriginalPromptTitles(t *testing.T) {
	long := strings.Repeat("é", 5000) // multi-byte runes: truncation must be rune-safe
	tree := buildTree([]schema.SessionMeta{{
		ID:             "01LONG",
		OriginalPrompt: long,
		UpdatedAt:      time.Now(),
	}}, nil)
	if len(tree.Projects) != 1 || len(allSessions(tree.Projects[0])) != 1 {
		t.Fatalf("unexpected tree shape: %#v", tree)
	}
	got := allSessions(tree.Projects[0])[0].Title
	if want := strings.Repeat("é", 199) + "…"; got != want {
		t.Fatalf("title = %d runes (%.30q...), want 200 runes including ellipsis", len([]rune(got)), got)
	}
}

func TestBuildTree_TruncatesLongForkBaseTitleKeepingLabel(t *testing.T) {
	long := strings.Repeat("x", 300)
	tree := buildTree([]schema.SessionMeta{{
		ID:             "01LONGFORK",
		OriginalPrompt: long,
		ForkLabel:      "before TDD",
		UpdatedAt:      time.Now(),
	}}, nil)
	got := allSessions(tree.Projects[0])[0].Title
	if want := strings.Repeat("x", 199) + "… · before TDD"; got != want {
		t.Fatalf("fork title = %q, want truncated base plus label", got)
	}
}

func TestBuildTree_ShortTitleNotTruncated(t *testing.T) {
	tree := buildTree([]schema.SessionMeta{{
		ID:             "01SHORT",
		OriginalPrompt: strings.Repeat("a", 200),
		UpdatedAt:      time.Now(),
	}}, nil)
	if got := allSessions(tree.Projects[0])[0].Title; got != strings.Repeat("a", 200) {
		t.Fatalf("title = %q, want untouched 200-rune title", got)
	}
}

func TestBuildTree_UsesGeneratedNameForForkBaseTitle(t *testing.T) {
	tree := buildTree([]schema.SessionMeta{{
		ID:             "01FORK",
		Name:           "Generated Base",
		OriginalPrompt: "original base",
		ForkLabel:      "before TDD",
		UpdatedAt:      time.Now(),
	}}, nil)
	if len(tree.Projects) != 1 || len(allSessions(tree.Projects[0])) != 1 {
		t.Fatalf("unexpected tree shape: %#v", tree)
	}
	if got := allSessions(tree.Projects[0])[0].Title; got != "Generated Base · before TDD" {
		t.Fatalf("fork title = %q, want generated name plus label", got)
	}
}

func TestBuildTree_AttentionSortsLive(t *testing.T) {
	// Three live sessions: idle, awaiting, processing.
	// Live should sort: awaiting, processing, idle.
	now := time.Now()
	metas := []schema.SessionMeta{
		{ID: "01IDLE", UpdatedAt: now.Add(-3 * time.Minute), OriginalPrompt: "idle task",
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/alpha"}},
		{ID: "01AWAIT", UpdatedAt: now.Add(-2 * time.Minute), OriginalPrompt: "awaiting task",
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/alpha"}},
		{ID: "01PROC", UpdatedAt: now.Add(-1 * time.Minute), OriginalPrompt: "processing task",
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/alpha"}},
	}
	live := []LiveEntry{
		{PID: 1, SessionID: "01IDLE", Status: "idle"},
		{PID: 2, SessionID: "01AWAIT", Status: "awaiting", PendingAsk: true},
		{PID: 3, SessionID: "01PROC", Status: appwire.ThreadStatusActive},
	}

	tree := buildTree(metas, live)

	if len(tree.Live) != 3 {
		t.Fatalf("live count: %d", len(tree.Live))
	}
	if tree.Live[0].ID != "01AWAIT" {
		t.Errorf("live[0] should be awaiting, got %q (state=%q)", tree.Live[0].ID, tree.Live[0].State)
	}
	if tree.Live[1].ID != "01PROC" {
		t.Errorf("live[1] should be processing, got %q (state=%q)", tree.Live[1].ID, tree.Live[1].State)
	}
	if tree.Live[2].ID != "01IDLE" {
		t.Errorf("live[2] should be idle, got %q (state=%q)", tree.Live[2].ID, tree.Live[2].State)
	}

	// All live nodes should have Kind="session"
	for _, node := range tree.Live {
		if node.Kind != "session" {
			t.Errorf("live node %q has kind %q, want session", node.ID, node.Kind)
		}
	}
}

// TestLiveTier_ApprovalRanksWithAwaiting: the Live tier sorts by
// attention, and an approval waits on a person the way a question does while
// its session keeps reporting "active" (the escalation blocks mid-turn), so
// it sorts with the awaiting rows, ahead of the working ones. A failure still
// ranks first, pending approval or not, and every row keeps its real state.
func TestLiveTier_ApprovalRanksWithAwaiting(t *testing.T) {
	now := time.Now()
	metas := []schema.SessionMeta{
		{ID: "01WORKING", UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/alpha"}},
		{ID: "01APPROVAL", UpdatedAt: now.Add(-1 * time.Minute), EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/alpha"}},
		{ID: "01AWAIT", UpdatedAt: now.Add(-2 * time.Minute), EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/alpha"}},
		{ID: "01ERR", UpdatedAt: now.Add(-3 * time.Minute), EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/alpha"}},
	}
	live := []LiveEntry{
		{PID: 1, SessionID: "01WORKING", Status: appwire.ThreadStatusActive},
		{PID: 2, SessionID: "01APPROVAL", Status: appwire.ThreadStatusActive, PendingEscalation: true},
		{PID: 3, SessionID: "01AWAIT", Status: appwire.ThreadStatusAwaiting, PendingAsk: true},
		{PID: 4, SessionID: "01ERR", Status: appwire.ThreadStatusSystemError, PendingEscalation: true},
	}
	tree := buildTree(metas, live)
	got := make([]string, 0, len(tree.Live))
	for _, node := range tree.Live {
		got = append(got, node.ID+"="+node.State)
	}
	// Inside the awaiting rank the newer row leads, the tier's usual order.
	want := []string{"01ERR=errored", "01APPROVAL=active", "01AWAIT=awaiting", "01WORKING=active"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("Live = %v, want %v", got, want)
	}
}

func TestBuildTree_OrdersProjectSessionsByCreatedTitleAndID(t *testing.T) {
	updated := time.Date(2026, 5, 11, 12, 0, 0, 0, time.UTC)
	metas := []schema.SessionMeta{
		{ID: "02wMz5Txv2enqVTitaig6F", CreatedAt: updated.Add(-2 * time.Hour), UpdatedAt: updated, OriginalPrompt: "beta task",
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/alpha"}},
		{ID: "02wMz5Txv1C3Hut0M8GCeB", CreatedAt: updated.Add(-time.Hour), UpdatedAt: updated, OriginalPrompt: "alpha task",
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/alpha"}},
		{ID: "02wMz5Txv47YP64RR3B9YJ", CreatedAt: updated.Add(-3 * time.Hour), UpdatedAt: updated, OriginalPrompt: "bravo task",
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/alpha"}},
		{ID: "02wMz5Txv5aIxgf9yVdd0N", CreatedAt: updated.Add(-3 * time.Hour), UpdatedAt: updated.Add(-time.Hour), OriginalPrompt: "alpha task",
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/alpha"}},
	}

	// Classify against a clock right after the sessions so all four land in the
	// same (Current) tier; the test is about within-project ordering, not tiering.
	tree := buildTreeAtResolved(metas, nil, map[ArchiveKey]bool{}, updated.Add(time.Hour))
	if len(tree.Projects) != 1 {
		t.Fatalf("projects=%d", len(tree.Projects))
	}
	sessions := allSessions(tree.Projects[0])
	got := make([]string, 0, len(sessions))
	for _, node := range sessions {
		got = append(got, node.ID)
	}
	// Newest creation first. The two oldest share an instant, so title then ID
	// break that tie. The newest-updated row is not the newest-created one, so
	// an update-time sort cannot produce this order.
	want := []string{"02wMz5Txv1C3Hut0M8GCeB", "02wMz5Txv2enqVTitaig6F", "02wMz5Txv5aIxgf9yVdd0N", "02wMz5Txv47YP64RR3B9YJ"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("order=%v, want %v", got, want)
	}
}

func TestBuildTree_OrdersLiveRowsWithoutMetasByStartedAtAndID(t *testing.T) {
	base := time.Date(2026, 5, 11, 12, 0, 0, 0, time.UTC)
	live := []LiveEntry{
		{PID: 1, StartedAt: base.Add(-time.Hour), SessionID: "02wMz5Txv2enqVTitaig6F", Status: appwire.ThreadStatusIdle},
		{PID: 2, StartedAt: base, SessionID: "02wMz5Txv1C3Hut0M8GCeB", Status: appwire.ThreadStatusIdle},
		{PID: 3, StartedAt: base.Add(-2 * time.Hour), SessionID: "02wMz5Txv8Vo4rqb3QYZuV", Status: appwire.ThreadStatusIdle},
		{PID: 4, StartedAt: base.Add(-2 * time.Hour), SessionID: "02wMz5Txv733WHFsVy66SR", Status: appwire.ThreadStatusIdle},
	}

	tree := buildTree(nil, live)
	got := make([]string, 0, len(tree.Live))
	for _, node := range tree.Live {
		got = append(got, node.ID)
	}
	want := []string{"02wMz5Txv1C3Hut0M8GCeB", "02wMz5Txv2enqVTitaig6F", "02wMz5Txv733WHFsVy66SR", "02wMz5Txv8Vo4rqb3QYZuV"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("live order=%v, want %v", got, want)
	}
}

func TestBuildTree_OrdersMixedLiveRowsByMergedMetadata(t *testing.T) {
	base := time.Date(2026, 5, 11, 12, 0, 0, 0, time.UTC)
	metas := []schema.SessionMeta{{
		ID:             "01META",
		UpdatedAt:      base.Add(time.Hour),
		CreatedAt:      base.Add(-time.Hour),
		OriginalPrompt: "meta-backed live row",
	}}
	live := []LiveEntry{
		{PID: 1, StartedAt: base.Add(-2 * time.Hour), SessionID: "01META", Status: appwire.ThreadStatusIdle},
		{PID: 2, StartedAt: base, SessionID: "02FRESH", Status: appwire.ThreadStatusIdle},
	}

	// Pinned clock: BuildTree's wall clock would auto-archive the fixed-date
	// meta (14-day window) and the Live tier excludes archived rows — this
	// scenario asserts ordering, not aging.
	tree := buildTreeAtResolved(metas, live, map[ArchiveKey]bool{}, base.Add(2*time.Hour))
	got := make([]string, 0, len(tree.Live))
	for _, node := range tree.Live {
		got = append(got, node.ID)
	}
	want := []string{"01META", "02FRESH"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("live order=%v, want %v", got, want)
	}
}

func TestBuildTree_NoProjectFallback(t *testing.T) {
	// A meta with empty WorkingDir — project name "(no project)".
	now := time.Now()
	metas := []schema.SessionMeta{
		{ID: "01NOPROJ", UpdatedAt: now, OriginalPrompt: "orphan task",
			EnvInfo: schema.EnvironmentInfo{WorkingDir: ""}},
	}
	live := []LiveEntry{}

	tree := buildTree(metas, live)

	if len(tree.Projects) != 1 {
		t.Fatalf("projects: %d", len(tree.Projects))
	}
	if tree.Projects[0].Name != "(no project)" {
		t.Errorf("project name: %q", tree.Projects[0].Name)
	}
	sessions := allSessions(tree.Projects[0])
	if len(sessions) != 1 {
		t.Fatalf("sessions: %d", len(sessions))
	}
	if sessions[0].ID != "01NOPROJ" {
		t.Errorf("session id: %q", sessions[0].ID)
	}
	// Not live => state = "ended"
	if sessions[0].State != "ended" {
		t.Errorf("state: %q", sessions[0].State)
	}
	// No live sessions => RollupState = ""
	if tree.Projects[0].RollupState != "" {
		t.Errorf("rollup should be empty, got %q", tree.Projects[0].RollupState)
	}
	// Live slice is empty
	if len(tree.Live) != 0 {
		t.Fatalf("live: %d", len(tree.Live))
	}
}

// TestBuildTree_GroupsByRestoreRootWhenWorktreeActive proves the native
// worktree tools spec §7 "Hub consumers" migration: a session actively
// inside a managed worktree must group (and prefill the spawn form, via
// TreeProject.WorkingDir) under its restore root, not the worktree path —
// else it lands under a phantom project named after the worktree leaf
// (e.g. "dlg_01H...").
func TestBuildTree_GroupsByRestoreRootWhenWorktreeActive(t *testing.T) {
	now := time.Now()
	root := t.TempDir()
	restoreRoot := filepath.Join(root, "evener-hub")
	worktree := filepath.Join(root, "state", "worktrees", "evener-hub", "dlg_01H")
	if err := os.MkdirAll(restoreRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	canonicalRestoreRoot, err := identifier.ResolveProject(restoreRoot)
	if err != nil {
		t.Fatal(err)
	}
	metas := []schema.SessionMeta{
		{ID: "01WT", UpdatedAt: now, OriginalPrompt: "work in lane",
			EnvInfo:             schema.EnvironmentInfo{WorkingDir: worktree},
			WorktreePath:        worktree,
			WorktreeManaged:     true,
			WorktreeRestoreRoot: restoreRoot},
	}

	tree := buildTree(metas, nil)

	if len(tree.Projects) != 1 {
		t.Fatalf("projects: %d", len(tree.Projects))
	}
	proj := tree.Projects[0]
	if proj.Name != "evener-hub" {
		t.Errorf("name: %q, want restore-root basename %q", proj.Name, "evener-hub")
	}
	if proj.WorkingDir != canonicalRestoreRoot.CanonicalPath {
		t.Errorf("workingDir: %q, want canonical restore root %q", proj.WorkingDir, canonicalRestoreRoot.CanonicalPath)
	}
}

// TestBuildTree_PathEnteredNonManagedWorktreeAlsoGroupsByRestoreRoot proves
// the non-managed by-path case migrates too — spec §7 is explicit that both
// switch modes swap the env and so must both use the restore root.
func TestBuildTree_PathEnteredNonManagedWorktreeAlsoGroupsByRestoreRoot(t *testing.T) {
	now := time.Now()
	root := t.TempDir()
	restoreRoot := filepath.Join(root, "evener-hub")
	worktree := filepath.Join(root, "other-checkout")
	if err := os.MkdirAll(restoreRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	metas := []schema.SessionMeta{
		{ID: "01PATHWT", UpdatedAt: now, OriginalPrompt: "poke around a sibling checkout",
			EnvInfo:             schema.EnvironmentInfo{WorkingDir: worktree},
			WorktreePath:        worktree,
			WorktreeManaged:     false,
			WorktreeRestoreRoot: restoreRoot},
	}

	tree := buildTree(metas, nil)

	if len(tree.Projects) != 1 {
		t.Fatalf("projects: %d", len(tree.Projects))
	}
	if tree.Projects[0].Name != "evener-hub" {
		t.Errorf("name: %q, want restore-root basename %q", tree.Projects[0].Name, "evener-hub")
	}
}

// buildTree is the test convenience wrapper around buildTreeResolved for the
// cases that don't exercise archive decisions: it passes an empty decision map.
func buildTree(metas []schema.SessionMeta, live []LiveEntry) Tree {
	return buildTreeResolved(metas, live, map[ArchiveKey]bool{})
}

func buildTreeResolved(metas []schema.SessionMeta, live []LiveEntry, decisions map[ArchiveKey]bool) Tree {
	return BuildTree(metas, live, decisions, ResolveProjectMap(metas, live))
}

func buildTreeAtResolved(metas []schema.SessionMeta, live []LiveEntry, decisions map[ArchiveKey]bool, now time.Time) Tree {
	return BuildTreeAt(metas, live, decisions, now, ResolveProjectMap(metas, live))
}

// allSessions returns a project's top-level session rows across all tiers,
// Current then Recent then Archived — the flat list most session-shape
// assertions want now that sessions are tier-split.
func allSessions(p TreeProject) []TreeNode {
	out := make([]TreeNode, 0, len(p.Current)+len(p.Recent)+len(p.Archived))
	out = append(out, p.Current...)
	out = append(out, p.Recent...)
	out = append(out, p.Archived...)
	return out
}

// projectByName finds the TreeProject with the given name in the active list, or
// fails.
func projectByName(t *testing.T, tree Tree, name string) TreeProject {
	t.Helper()
	for _, p := range tree.Projects {
		if p.Name == name {
			return p
		}
	}
	t.Fatalf("project %q not found in %v", name, projectNames(tree.Projects))
	return TreeProject{}
}

func projectNames(ps []TreeProject) []string {
	names := make([]string, 0, len(ps))
	for _, p := range ps {
		names = append(names, p.Name)
	}
	return names
}

func TestBuildTreeSessionTiersAndProjectOrder(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	mk := func(id, proj string, createdAgo, updatedAgo time.Duration) schema.SessionMeta {
		return schema.SessionMeta{ID: id, CreatedAt: now.Add(-createdAgo), UpdatedAt: now.Add(-updatedAgo),
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/" + proj}}
	}
	metas := []schema.SessionMeta{
		mk("a-cur", "alpha", 2*time.Hour, 1*time.Hour),         // alpha: current
		mk("a-old", "alpha", 40*24*time.Hour, 30*24*time.Hour), // alpha: auto-archived
		mk("b-rec", "beta", 50*time.Hour, 48*time.Hour),        // beta: recent only
	}
	tree := buildTreeAtResolved(metas, nil, map[ArchiveKey]bool{}, now)

	// alpha has a current session and a >14d session -> alpha is an active project
	// with one Current and one Archived session.
	var alpha *TreeProject
	for i := range tree.Projects {
		if tree.Projects[i].Name == "alpha" {
			alpha = &tree.Projects[i]
		}
	}
	if alpha == nil {
		t.Fatalf("alpha should be an active project")
		return
	}
	if len(alpha.Current) != 1 || len(alpha.Archived) != 1 || len(alpha.Recent) != 0 {
		t.Fatalf("alpha tiers: current=%d recent=%d archived=%d", len(alpha.Current), len(alpha.Recent), len(alpha.Archived))
	}
	// Projects are ordered by name, so alpha precedes beta.
	if len(tree.Projects) < 2 || tree.Projects[0].Name != "alpha" {
		t.Fatalf("project order wrong: %+v", projectNames(tree.Projects))
	}
}

func TestBuildTreeArchivedProjectPlacement(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	mk := func(id, proj string, updatedAgo time.Duration) schema.SessionMeta {
		return schema.SessionMeta{ID: id, CreatedAt: now.Add(-updatedAgo), UpdatedAt: now.Add(-updatedAgo),
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/" + proj}}
	}
	// gamma: every session auto-archived -> gamma goes to ArchivedProjects.
	metas := []schema.SessionMeta{mk("g1", "gamma", 30*24*time.Hour)}
	tree := buildTreeAtResolved(metas, nil, map[ArchiveKey]bool{}, now)
	if len(tree.Projects) != 0 {
		t.Fatalf("gamma should not be active, got %v", projectNames(tree.Projects))
	}
	if len(tree.ArchivedProjects) != 1 || tree.ArchivedProjects[0].Name != "gamma" {
		t.Fatalf("gamma should be an archived project")
	}
	if !tree.ArchivedProjects[0].IsArchived {
		t.Fatalf("gamma should be flagged IsArchived")
	}

	// manual project archive forces delta to ArchivedProjects even though it's fresh.
	deltaDir := filepath.Join(t.TempDir(), "delta")
	if err := os.MkdirAll(deltaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	delta, err := identifier.ResolveProject(deltaDir)
	if err != nil {
		t.Fatal(err)
	}
	metas2 := []schema.SessionMeta{{ID: "d1", CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Hour), EnvInfo: schema.EnvironmentInfo{WorkingDir: deltaDir}}}
	tree2 := buildTreeAtResolved(metas2, nil, map[ArchiveKey]bool{{Kind: "project", ID: delta.ID}: true}, now)
	if len(tree2.Projects) != 0 || len(tree2.ArchivedProjects) != 1 {
		t.Fatalf("delta manual-archived should be in ArchivedProjects")
	}
}

func TestBuildTreeManualSessionArchiveAndUnarchive(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	mk := func(id string, updatedAgo time.Duration) schema.SessionMeta {
		return schema.SessionMeta{ID: id, CreatedAt: now.Add(-updatedAgo), UpdatedAt: now.Add(-updatedAgo),
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}}
	}
	metas := []schema.SessionMeta{
		mk("fresh", 1*time.Hour),     // current by age
		mk("stale", 30*24*time.Hour), // auto-archived by age
	}
	// Manual archive overrides the fresh session; manual unarchive rescues the stale one.
	decisions := map[ArchiveKey]bool{
		{Kind: "session", ID: "fresh"}: true,
		{Kind: "session", ID: "stale"}: false,
	}
	proj := projectByName(t, buildTreeAtResolved(metas, nil, decisions, now), "evener")
	if len(proj.Archived) != 1 || proj.Archived[0].ID != "fresh" {
		t.Fatalf("manual-archived fresh session should be Archived; archived=%v", proj.Archived)
	}
	// An unarchived stale session is visible (Recent), not Current — it is old.
	if len(proj.Recent) != 1 || proj.Recent[0].ID != "stale" {
		t.Fatalf("manual-unarchived stale session should be Recent; recent=%v", proj.Recent)
	}
}

func TestBuildTreeE2eProjectsClassifyByRecency(t *testing.T) {
	// The evener-e2e-* prefix bucket is gone: a fresh e2e project flows through
	// the normal model (active, classified by age), and a stale one auto-archives.
	now := time.Unix(1_700_000_000, 0)
	mk := func(id, proj string, updatedAgo time.Duration) schema.SessionMeta {
		return schema.SessionMeta{ID: id, CreatedAt: now.Add(-updatedAgo), UpdatedAt: now.Add(-updatedAgo),
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/tmp/" + proj}}
	}
	metas := []schema.SessionMeta{
		mk("e-fresh", "evener-e2e-fresh", 1*time.Hour),
		mk("e-stale", "evener-e2e-stale", 30*24*time.Hour),
	}
	tree := buildTreeAtResolved(metas, nil, map[ArchiveKey]bool{}, now)
	if got := projectNames(tree.Projects); len(got) != 1 || got[0] != "evener-e2e-fresh" {
		t.Fatalf("fresh e2e project should be active, got %v", got)
	}
	if got := projectNames(tree.ArchivedProjects); len(got) != 1 || got[0] != "evener-e2e-stale" {
		t.Fatalf("stale e2e project should be archived, got %v", got)
	}
}

// TestBuildTree_RollupCapsNestedSubagentToActive: issue #2557. A
// project's rollup takes the worst state anywhere in each top-level
// session's task tree, but a descendant (any depth) may only ever raise
// that state to "active" — never to an attention state. A nested
// (grandchild) delegate resting errored, as #2514 projects a failed last
// turn, must not turn an otherwise idle coordinator's project red; the same
// delegate genuinely working (active) does keep the project working.
func TestBuildTree_RollupCapsNestedSubagentToActive(t *testing.T) {
	now := time.Date(2026, 9, 25, 12, 0, 0, 0, time.UTC)
	metas := []schema.SessionMeta{
		{ID: "01COORD", CreatedAt: now, UpdatedAt: now,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
		{ID: "01DELEGATE", CreatedAt: now, UpdatedAt: now, IsSubagent: true, ParentSessionID: "01COORD",
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
		{ID: "01GRANDDELEGATE", CreatedAt: now, UpdatedAt: now, IsSubagent: true, ParentSessionID: "01DELEGATE",
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
	}
	live := []LiveEntry{{
		PID:                1,
		SessionID:          "01COORD",
		Status:             appwire.ThreadStatusIdle,
		RunningSubagentIDs: []string{"01DELEGATE", "01GRANDDELEGATE"},
		RunningSubagentStates: map[string]string{
			"01DELEGATE":      "idle",
			"01GRANDDELEGATE": appwire.ThreadStatusSystemError,
		},
	}}

	project := projectByName(t, buildTreeAtResolved(metas, live, nil, now), "evener")
	if project.RollupState != "idle" {
		t.Errorf("rollup state = %q, want idle (the errored grandchild must NOT turn the project red)", project.RollupState)
	}
	if project.RollupAttn != 0 {
		t.Errorf("rollup attn = %d, want 0 (a nested delegate's errored state must not raise it)", project.RollupAttn)
	}
	if project.RollupLive != 0 || project.Expanded {
		t.Errorf("rollup live=%d expanded=%v, want 0/false (coordinator idle, delegate resting)", project.RollupLive, project.Expanded)
	}

	// The same nested delegate genuinely working keeps the project active.
	live[0].RunningSubagentStates = map[string]string{
		"01DELEGATE":      "idle",
		"01GRANDDELEGATE": appwire.ThreadStatusActive,
	}
	project = projectByName(t, buildTreeAtResolved(metas, live, nil, now), "evener")
	if project.RollupState != "active" {
		t.Errorf("rollup state = %q, want active (nested delegate is working)", project.RollupState)
	}
	if project.RollupLive != 1 {
		t.Errorf("rollup live = %d, want 1", project.RollupLive)
	}
	if project.RollupAttn != 0 {
		t.Errorf("rollup attn = %d, want 0", project.RollupAttn)
	}
}

// TestBuildTree_RollupCoordinatorErrorStillCounts: issue #2557. Only
// a top-level session's own state may raise its project's rollup into an
// attention state. A coordinator that is itself errored must still turn the
// project red and count once toward RollupAttn. The delegate under it is
// genuinely active — the one state that raises a task tree's rollup at
// all — to prove the errored coordinator's own state is never downgraded
// (or double-counted) by a child that legitimately ranks below it.
func TestBuildTree_RollupCoordinatorErrorStillCounts(t *testing.T) {
	now := time.Date(2026, 9, 25, 12, 0, 0, 0, time.UTC)
	metas := []schema.SessionMeta{
		{ID: "01FAILEDCOORD", CreatedAt: now, UpdatedAt: now,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
		{ID: "01ACTIVEDELEGATE", CreatedAt: now, UpdatedAt: now, IsSubagent: true, ParentSessionID: "01FAILEDCOORD",
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
	}
	live := []LiveEntry{
		{PID: 1, SessionID: "01FAILEDCOORD", Status: appwire.ThreadStatusSystemError},
		{PID: 2, SessionID: "01ACTIVEDELEGATE", Status: appwire.ThreadStatusActive},
	}

	project := projectByName(t, buildTreeAtResolved(metas, live, nil, now), "evener")
	if project.RollupState != "errored" {
		t.Errorf("rollup state = %q, want errored (the coordinator itself failed, and an active child must not downgrade that)", project.RollupState)
	}
	if project.RollupAttn != 1 {
		t.Errorf("rollup attn = %d, want 1 (unchanged: the coordinator's own state still counts in full)", project.RollupAttn)
	}
	if project.RollupLive != 0 {
		t.Errorf("rollup live = %d, want 0 (the active child must not ALSO count toward live once the coordinator's errored state wins)", project.RollupLive)
	}
}

// TestBuildTree_RollupIgnoresChildAwaiting: issue #2557. A direct
// child's awaiting state — not only a nested grandchild's — must not raise
// the project's rollup into an attention state either.
func TestBuildTree_RollupIgnoresChildAwaiting(t *testing.T) {
	now := time.Date(2026, 9, 25, 12, 0, 0, 0, time.UTC)
	metas := []schema.SessionMeta{
		{ID: "01COORD2", CreatedAt: now, UpdatedAt: now,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
		{ID: "01ASKINGCHILD", CreatedAt: now, UpdatedAt: now, IsSubagent: true, ParentSessionID: "01COORD2",
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
	}
	live := []LiveEntry{
		{PID: 1, SessionID: "01COORD2", Status: appwire.ThreadStatusIdle},
		{PID: 2, SessionID: "01ASKINGCHILD", Status: appwire.ThreadStatusAwaiting},
	}

	project := projectByName(t, buildTreeAtResolved(metas, live, nil, now), "evener")
	if project.RollupAttn != 0 {
		t.Errorf("rollup attn = %d, want 0 (a child's awaiting state must not raise it)", project.RollupAttn)
	}
	if project.RollupState != "idle" {
		t.Errorf("rollup state = %q, want the coordinator's own idle state, not the child's awaiting", project.RollupState)
	}
}

// TestBuildTree_RollupNestedRunningJobsCountAsActive: issue #2557's
// fix shape lets a descendant raise the rollup to "active" via running jobs
// as well as via its own active state. A grandchild whose own projected
// state is idle, but which is running a non-agent job (shell, watch), must
// still keep the project working — the RunningJobs check in
// includeDescendants applies at every depth, not only to the top-level
// session.
func TestBuildTree_RollupNestedRunningJobsCountAsActive(t *testing.T) {
	now := time.Date(2026, 9, 25, 12, 0, 0, 0, time.UTC)
	metas := []schema.SessionMeta{
		{ID: "01COORD3", CreatedAt: now, UpdatedAt: now,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
		{ID: "01QUIETDELEGATE", CreatedAt: now, UpdatedAt: now, IsSubagent: true, ParentSessionID: "01COORD3",
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
		{ID: "01BUSYGRANDDELEGATE", CreatedAt: now, UpdatedAt: now, IsSubagent: true, ParentSessionID: "01QUIETDELEGATE",
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
	}
	live := []LiveEntry{
		{PID: 1, SessionID: "01COORD3", Status: appwire.ThreadStatusIdle},
		{PID: 2, SessionID: "01QUIETDELEGATE", Status: appwire.ThreadStatusIdle},
		{PID: 3, SessionID: "01BUSYGRANDDELEGATE", Status: appwire.ThreadStatusIdle,
			RunningJobs: []appwire.EvenerJobInfo{{JobID: "job-running", JobType: "shell", Status: "running"}}},
	}

	project := projectByName(t, buildTreeAtResolved(metas, live, nil, now), "evener")
	if project.RollupState != "active" {
		t.Errorf("rollup state = %q, want active (a nested grandchild's running job keeps the project working)", project.RollupState)
	}
	if project.RollupLive != 1 {
		t.Errorf("rollup live = %d, want 1", project.RollupLive)
	}
	if project.RollupAttn != 0 {
		t.Errorf("rollup attn = %d, want 0", project.RollupAttn)
	}
}

func TestBuildTree_RollupMagnitudeCountsLiveAndAttention(t *testing.T) {
	// mockup #10 spine: a project header carries a *magnitude* rollup
	// (how many are live vs. how many need you), not a single ambiguous dot.
	now := time.Now()
	metas := []schema.SessionMeta{
		{ID: "01WORK1", UpdatedAt: now, OriginalPrompt: "work a",
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
		{ID: "01WORK2", UpdatedAt: now.Add(-time.Minute), OriginalPrompt: "work b",
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
		{ID: "01ASK", UpdatedAt: now.Add(-2 * time.Minute), OriginalPrompt: "blocked",
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
		{ID: "01WARN", UpdatedAt: now.Add(-3 * time.Minute), OriginalPrompt: "has a warning",
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
		{ID: "01ZZZ", UpdatedAt: now.Add(-4 * time.Minute), OriginalPrompt: "idle one",
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
	}
	live := []LiveEntry{
		{PID: 1, SessionID: "01WORK1", Status: appwire.ThreadStatusActive},
		{PID: 2, SessionID: "01WORK2", Status: appwire.ThreadStatusActive},
		{PID: 3, SessionID: "01ASK", Status: appwire.ThreadStatusAwaiting, PendingAsk: true},
		{PID: 4, SessionID: "01WARN", Status: appwire.ThreadStatusWarning},
		{PID: 5, SessionID: "01ZZZ", Status: appwire.ThreadStatusIdle},
	}
	proj := projectByName(t, buildTree(metas, live), "evener")
	// 2 working (active) sessions. Idle does not count toward either magnitude.
	if proj.RollupLive != 2 {
		t.Errorf("RollupLive = %d, want 2", proj.RollupLive)
	}
	// 1 awaiting + 1 warning = 2 attention-needed. Both states count toward
	// RollupAttn; pinning both legs of the switch case.
	if proj.RollupAttn != 2 {
		t.Errorf("RollupAttn = %d, want 2 (awaiting + warning)", proj.RollupAttn)
	}
}

// TestBuildTree_RollupCountsAnApprovalAsAttention: a session blocked
// on an approval keeps reporting "active", yet its task needs a person, so
// the project header counts it in RollupAttn (not RollupLive) and its dot
// goes to the needs-you "awaiting". A failed task keeps "errored" whether or
// not an approval is also pending.
func TestBuildTree_RollupCountsAnApprovalAsAttention(t *testing.T) {
	now := time.Now()
	metas := []schema.SessionMeta{
		{ID: "01WORK", UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
		{ID: "01APPROVAL", UpdatedAt: now.Add(-time.Minute), EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
		{ID: "01BROKEN", UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/broken"}},
	}
	live := []LiveEntry{
		{PID: 1, SessionID: "01WORK", Status: appwire.ThreadStatusActive},
		{PID: 2, SessionID: "01APPROVAL", Status: appwire.ThreadStatusActive, PendingEscalation: true},
		{PID: 3, SessionID: "01BROKEN", Status: appwire.ThreadStatusSystemError, PendingEscalation: true},
	}
	tree := buildTree(metas, live)
	evener := projectByName(t, tree, "evener")
	if evener.RollupState != "awaiting" || evener.RollupLive != 1 || evener.RollupAttn != 1 {
		t.Errorf("evener rollup = %q live=%d attn=%d, want \"awaiting\" live=1 attn=1", evener.RollupState, evener.RollupLive, evener.RollupAttn)
	}
	broken := projectByName(t, tree, "broken")
	if broken.RollupState != "errored" || broken.RollupAttn != 1 {
		t.Errorf("broken rollup = %q attn=%d, want \"errored\" attn=1", broken.RollupState, broken.RollupAttn)
	}
}

func TestBuildTree_NeedsYouAggregatesAwaitingAcrossProjects(t *testing.T) {
	// mockup #11 rec: a single "Needs you" tier that aggregates every awaiting
	// session across all projects, oldest-first, hidden when nothing awaits.
	now := time.Now()
	metas := []schema.SessionMeta{
		{ID: "01A_NEW", UpdatedAt: now.Add(-time.Minute), OriginalPrompt: "newer ask",
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
		{ID: "01A_OLD", UpdatedAt: now.Add(-5 * time.Minute), OriginalPrompt: "older ask",
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/prime-radiant"}},
		{ID: "01LIVE", UpdatedAt: now, OriginalPrompt: "just working",
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
	}
	live := []LiveEntry{
		{PID: 1, SessionID: "01A_NEW", Status: appwire.ThreadStatusAwaiting, PendingAsk: true},
		{PID: 2, SessionID: "01A_OLD", Status: appwire.ThreadStatusAwaiting, PendingAsk: true},
		{PID: 3, SessionID: "01LIVE", Status: appwire.ThreadStatusActive},
	}
	tree := buildTree(metas, live)
	if len(tree.NeedsYou) != 2 {
		t.Fatalf("NeedsYou count = %d, want 2 (only awaiting sessions)", len(tree.NeedsYou))
	}
	// Oldest-blocked first so the triage queue works top-down.
	if tree.NeedsYou[0].ID != "01A_OLD" {
		t.Errorf("NeedsYou[0] = %q, want 01A_OLD (oldest awaiting first)", tree.NeedsYou[0].ID)
	}
	// Each needs-you node carries its project for the cross-project meta line.
	if tree.NeedsYou[0].Project != "prime-radiant" {
		t.Errorf("NeedsYou[0].Project = %q, want prime-radiant", tree.NeedsYou[0].Project)
	}
	// A working (non-awaiting) session never appears in the triage tier.
	for _, n := range tree.NeedsYou {
		if n.ID == "01LIVE" {
			t.Errorf("working session leaked into NeedsYou: %q", n.ID)
		}
	}
}

func TestBuildTree_NeedsYouEmptyWhenNothingAwaits(t *testing.T) {
	now := time.Now()
	metas := []schema.SessionMeta{
		{ID: "01LIVE", UpdatedAt: now, OriginalPrompt: "working",
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
	}
	live := []LiveEntry{
		{PID: 1, SessionID: "01LIVE", Status: appwire.ThreadStatusActive},
	}
	if got := len(buildTree(metas, live).NeedsYou); got != 0 {
		t.Errorf("NeedsYou should be empty when nothing awaits, got %d", got)
	}
}

// A session whose turn merely finished is not a triage row: it stays in Live
// (as Idle), while a pending question keeps its Needs-you row. #2629.
func TestBuildTree_PlainAwaitingLeavesNeedsYou(t *testing.T) {
	now := time.Now()
	metas := []schema.SessionMeta{
		{ID: "01FIN", UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
		{ID: "01ASK", UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
	}
	live := []LiveEntry{
		{PID: 1, SessionID: "01FIN", Status: appwire.ThreadStatusAwaiting},
		{PID: 2, SessionID: "01ASK", Status: appwire.ThreadStatusAwaiting, PendingAsk: true},
	}
	tree := buildTree(metas, live)
	if len(tree.NeedsYou) != 1 || tree.NeedsYou[0].ID != "01ASK" {
		t.Fatalf("NeedsYou = %v, want only the pending question 01ASK", tree.NeedsYou)
	}
	var finishedLive bool
	for _, node := range tree.Live {
		if node.ID == "01FIN" {
			finishedLive = true
			if node.State != appwire.ThreadStatusAwaiting {
				t.Errorf("finished Live row State = %q, want the daemon's awaiting", node.State)
			}
		}
	}
	if !finishedLive {
		t.Error("finished session left Live; it belongs there as Idle")
	}
}

func TestBuildTree_KeepsRepeatedTitlesAsPlainRows(t *testing.T) {
	// Session titles are agentic and not expected to repeat, so equal titles
	// are never folded: N ended same-titled sessions are N plain rows.
	now := time.Now()
	metas := []schema.SessionMeta{}
	for i := range 5 {
		metas = append(metas, schema.SessionMeta{
			ID:        "01IMG" + string(rune('A'+i)),
			Name:      "describe this image",
			UpdatedAt: now.Add(-time.Duration(i) * time.Hour),
			EnvInfo:   schema.EnvironmentInfo{WorkingDir: "/projects/evener-docs"},
		})
	}
	metas = append(metas, schema.SessionMeta{
		ID: "01HAIKU", Name: "write a haiku", UpdatedAt: now.Add(-30 * time.Minute),
		EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener-docs"}})

	sessions := allSessions(projectByName(t, buildTree(metas, nil), "evener-docs"))
	if len(sessions) != 6 {
		t.Fatalf("sessions = %d, want 6 plain rows", len(sessions))
	}
	for _, s := range sessions {
		if s.Kind != "session" || len(s.Children) != 0 {
			t.Errorf("row %q kind=%q children=%d, want a plain session", s.ID, s.Kind, len(s.Children))
		}
	}
}

// A fork original that a live continuation superseded is nested under it, so
// its open question is in neither the needs-you tier nor the attention count.
func TestBuildTree_ExcludesNestedForkFromNeedsYou(t *testing.T) {
	now := time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)
	metas := []schema.SessionMeta{
		{ID: "branch", ParentSessionID: "fork", UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
		{ID: "fork", ForkLabel: "before edit", UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
	}
	live := []LiveEntry{
		{PID: 1, SessionID: "branch", Status: appwire.ThreadStatusActive},
		{PID: 2, SessionID: "fork", Status: appwire.ThreadStatusAwaiting, PendingAsk: true},
	}

	tree := buildTreeAtResolved(metas, live, nil, now)
	if len(tree.NeedsYou) != 0 {
		t.Fatalf("nested fork leaked into NeedsYou: %#v", tree.NeedsYou)
	}
	if _, sum := DeriveAttention(metas, live, nil); sum.NeedsYou+sum.Error != 0 {
		t.Fatalf("attention summary = %+v, want the nested fork left out as the tree leaves it out", sum)
	}
	if len(tree.Projects) != 1 || len(tree.Projects[0].Current) != 1 {
		t.Fatalf("tree = %#v, want one top-level branch", tree)
	}
	children := tree.Projects[0].Current[0].Children
	if len(children) != 1 || children[0].ID != "fork" || children[0].Kind != "fork" {
		t.Fatalf("branch children = %#v, want nested fork", children)
	}
}

func TestBuildTree_CanonicalizesDuplicateMetadataIDs(t *testing.T) {
	now := time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)
	metas := []schema.SessionMeta{
		{ID: "root-a", UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
		{ID: "root-b", UpdatedAt: now.Add(-time.Minute), EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
		// The newer duplicate is canonically retained, so dup is a subagent and
		// is not emitted under root-b or top-level.
		{ID: "dup", ParentSessionID: "root-a", IsSubagent: true, UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
		{ID: "dup", ParentSessionID: "root-b", UpdatedAt: now.Add(-time.Hour), EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
	}

	tree := buildTreeAtResolved(metas, nil, nil, now)
	var count func([]TreeNode, string) int
	count = func(nodes []TreeNode, id string) int {
		n := 0
		for _, node := range nodes {
			if node.ID == id {
				n++
			}
			n += count(node.Children, id)
		}
		return n
	}
	var top []TreeNode
	for _, project := range append(append([]TreeProject(nil), tree.Projects...), tree.ArchivedProjects...) {
		top = append(top, allSessions(project)...)
	}
	if got := count(top, "dup"); got != 0 {
		t.Fatalf("duplicate metadata ID emitted %d times, want none: %#v", got, tree)
	}
	if len(top) != 2 {
		t.Fatalf("top-level rows = %#v, want root-a and root-b", top)
	}
}

func TestBuildTree_MalformedSubagentLineageTerminatesWithoutRows(t *testing.T) {
	now := time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)
	metas := []schema.SessionMeta{
		{ID: "root", UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
		{ID: "a", ParentSessionID: "root", IsSubagent: true, UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
		{ID: "b", ParentSessionID: "a", IsSubagent: true, UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
		// Duplicate a closes a malformed a -> b -> a cycle if the builder
		// follows lineage blindly. It must not emit a twice.
		{ID: "a", ParentSessionID: "b", IsSubagent: true, UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
		// An orphan remains absent rather than being hoisted to the project root.
		{ID: "orphan", ParentSessionID: "missing", IsSubagent: true, UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
	}

	// Live entries for the cycle members make the rollup walk their lineage.
	live := []LiveEntry{
		{PID: 1, SessionID: "a", Status: appwire.ThreadStatusActive},
		{PID: 2, SessionID: "b", Status: appwire.ThreadStatusActive},
	}
	tree := buildTreeAtResolved(metas, live, nil, now)
	if len(tree.Projects) != 1 || len(tree.Projects[0].Current) != 1 {
		t.Fatalf("tree = %#v, want one current root", tree)
	}
	root := tree.Projects[0].Current[0]
	if len(root.Children) != 0 {
		t.Fatalf("root children = %#v, want none: subagents have no rows", root.Children)
	}
	if len(tree.Live) != 0 {
		t.Fatalf("live = %#v, want no rows for the subagents", tree.Live)
	}
}

func TestBuildTree_OrdersProjectsByName(t *testing.T) {
	// Projects are emitted in name order. The clock order below deliberately
	// disagrees with the name order, so a recency sort cannot pass this.
	now := time.Unix(1_700_000_000, 0)
	mk := func(id, proj string, createdAgo, updatedAgo time.Duration) schema.SessionMeta {
		return schema.SessionMeta{ID: id, CreatedAt: now.Add(-createdAgo), UpdatedAt: now.Add(-updatedAgo),
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/" + proj}}
	}
	metas := []schema.SessionMeta{
		mk("01R1", "zulu", 10*time.Minute, 10*time.Minute),
		mk("01R2", "alpha", 3*time.Hour, 3*time.Hour),
		mk("01R3", "mike", 2*time.Hour, 2*time.Hour),
	}
	tree := buildTreeAtResolved(metas, nil, map[ArchiveKey]bool{}, now)
	got := projectNames(tree.Projects)
	want := []string{"alpha", "mike", "zulu"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("project order = %v, want %v", got, want)
	}
}

func TestBuildTree_OrdersProjectsByNameNotLastActivity(t *testing.T) {
	// A project's position does not move when its sessions are touched. The
	// project touched moments ago is named "zulu" and the stale project is
	// named "alpha"; name order puts alpha first even though zulu is the
	// more recently active one.
	now := time.Unix(1_700_000_000, 0)
	mk := func(id, proj string, createdAgo, updatedAgo time.Duration) schema.SessionMeta {
		return schema.SessionMeta{ID: id, CreatedAt: now.Add(-createdAgo), UpdatedAt: now.Add(-updatedAgo),
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/" + proj}}
	}
	metas := []schema.SessionMeta{
		mk("01OLD", "zulu", 30*24*time.Hour, 1*time.Minute),
		mk("02wMz5Txv1C3Hut0M8GCeB", "alpha", 10*time.Minute, 10*time.Minute),
	}
	tree := buildTreeAtResolved(metas, nil, map[ArchiveKey]bool{}, now)
	got := projectNames(tree.Projects)
	want := []string{"alpha", "zulu"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("project order = %v, want %v (must order by name, not activity)", got, want)
	}
}

func TestBuildTree_ExpandedOnlyForLiveProjects(t *testing.T) {
	// A project auto-expands only when it has a live (working) or awaiting
	// (needs-you) session — RollupLive > 0 || RollupAttn > 0. Idle-only and
	// archived projects stay collapsed.
	now := time.Now()
	metas := []schema.SessionMeta{
		{ID: "01LIVE", UpdatedAt: now, OriginalPrompt: "working",
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/live-proj"}},
		{ID: "01IDLE", UpdatedAt: now, OriginalPrompt: "idle",
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/idle-proj"}},
		{ID: "01OLD", UpdatedAt: now.Add(-30 * 24 * time.Hour), OriginalPrompt: "stale",
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/archived-proj"}},
	}
	live := []LiveEntry{
		{PID: 1, SessionID: "01LIVE", Status: appwire.ThreadStatusActive},
		{PID: 2, SessionID: "01IDLE", Status: appwire.ThreadStatusIdle},
	}
	tree := buildTree(metas, live)

	liveProj := projectByName(t, tree, "live-proj")
	if !liveProj.Expanded {
		t.Errorf("live-proj should be Expanded (RollupLive=%d RollupAttn=%d)", liveProj.RollupLive, liveProj.RollupAttn)
	}
	idleProj := projectByName(t, tree, "idle-proj")
	if idleProj.Expanded {
		t.Errorf("idle-proj should NOT be Expanded (RollupLive=%d RollupAttn=%d)", idleProj.RollupLive, idleProj.RollupAttn)
	}
	var archivedProj *TreeProject
	for i := range tree.ArchivedProjects {
		if tree.ArchivedProjects[i].Name == "archived-proj" {
			archivedProj = &tree.ArchivedProjects[i]
		}
	}
	if archivedProj == nil {
		t.Fatalf("archived-proj should be an archived project")
		return
	}
	if archivedProj.Expanded {
		t.Errorf("archived-proj should NOT be Expanded")
	}
}

func TestBuildTree_ExpandedForAwaitingProject(t *testing.T) {
	// An awaiting (needs-you) session counts toward RollupAttn, which auto-expands.
	now := time.Now()
	metas := []schema.SessionMeta{
		{ID: "01ASK", UpdatedAt: now, OriginalPrompt: "blocked",
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/asking"}},
	}
	live := []LiveEntry{
		{PID: 1, SessionID: "01ASK", Status: appwire.ThreadStatusAwaiting, PendingAsk: true},
	}
	proj := projectByName(t, buildTree(metas, live), "asking")
	if !proj.Expanded {
		t.Errorf("awaiting project should be Expanded (RollupAttn=%d)", proj.RollupAttn)
	}
}

func TestBuildTree_CapsSessionsPerTierWithOverflowCounts(t *testing.T) {
	// Each tier is capped at maxSidebarSessionsPerTier; the overflow count is
	// recorded so the sidebar can show a "+N older" note instead of every row.
	now := time.Unix(1_700_000_000, 0)
	total := maxSidebarSessionsPerTier + 7
	metas := make([]schema.SessionMeta, 0, total)
	for i := range total {
		// Spread created times (distinct titles too).
		metas = append(metas, schema.SessionMeta{
			ID:             fmt.Sprintf("01CUR%03d", i),
			OriginalPrompt: fmt.Sprintf("current task %d", i),
			CreatedAt:      now.Add(-time.Duration(i) * time.Minute),
			UpdatedAt:      now.Add(-time.Duration(i) * time.Minute),
			EnvInfo:        schema.EnvironmentInfo{WorkingDir: "/projects/big"},
		})
	}
	proj := projectByName(t, buildTreeAtResolved(metas, nil, map[ArchiveKey]bool{}, now), "big")
	if len(proj.Current) != maxSidebarSessionsPerTier {
		t.Errorf("Current capped len = %d, want %d", len(proj.Current), maxSidebarSessionsPerTier)
	}
	if proj.MoreCurrent != 7 {
		t.Errorf("MoreCurrent = %d, want 7", proj.MoreCurrent)
	}
	// The kept rows are the newest-created N: the very first survives.
	if proj.Current[0].ID != "01CUR000" {
		t.Errorf("Current[0] = %q, want newest-created 01CUR000", proj.Current[0].ID)
	}
}

func TestBuildTree_NoOverflowWhenUnderCap(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	metas := []schema.SessionMeta{
		{ID: "01A", OriginalPrompt: "a", CreatedAt: now, UpdatedAt: now,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/small"}},
	}
	proj := projectByName(t, buildTreeAtResolved(metas, nil, map[ArchiveKey]bool{}, now), "small")
	if proj.MoreCurrent != 0 || proj.MoreRecent != 0 || proj.MoreArchived != 0 {
		t.Errorf("under-cap project should have zero overflow: more=%d/%d/%d",
			proj.MoreCurrent, proj.MoreRecent, proj.MoreArchived)
	}
}

func TestBuildProjectTree_ReturnsSingleProjectTiers(t *testing.T) {
	// The lazy-load helper rebuilds one canonical project's tiers from the full meta
	// set, ignoring sessions from other projects.
	now := time.Unix(1_700_000_000, 0)
	root := t.TempDir()
	wantedDir := filepath.Join(root, "wanted")
	otherDir := filepath.Join(root, "other")
	if err := os.MkdirAll(wantedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(otherDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wanted, err := identifier.ResolveProject(wantedDir)
	if err != nil {
		t.Fatal(err)
	}
	mk := func(id string, dir string, updatedAgo time.Duration) schema.SessionMeta {
		return schema.SessionMeta{ID: id, OriginalPrompt: id,
			CreatedAt: now.Add(-updatedAgo), UpdatedAt: now.Add(-updatedAgo),
			EnvInfo: schema.EnvironmentInfo{WorkingDir: dir}}
	}
	metas := []schema.SessionMeta{
		mk("wanted-cur", wantedDir, 1*time.Hour),
		mk("wanted-rec", wantedDir, 48*time.Hour),
		mk("other-cur", otherDir, 1*time.Hour),
	}
	proj, ok := BuildProjectTreeAt(metas, nil, map[ArchiveKey]bool{}, now, wanted.ID)
	if !ok {
		t.Fatalf("BuildProjectTreeAt should find project %q", wanted.ID)
	}
	if proj.Name != "wanted" {
		t.Fatalf("got project %q, want 'wanted'", proj.Name)
	}
	if len(proj.Current) != 1 || proj.Current[0].ID != "wanted-cur" {
		t.Errorf("wanted Current = %v, want [wanted-cur]", proj.Current)
	}
	if len(proj.Recent) != 1 || proj.Recent[0].ID != "wanted-rec" {
		t.Errorf("wanted Recent = %v, want [wanted-rec]", proj.Recent)
	}
	// No leakage from "other".
	for _, n := range append(append([]TreeNode{}, proj.Current...), proj.Recent...) {
		if n.Project == "other" {
			t.Errorf("project tree leaked a session from 'other': %+v", n)
		}
	}
}

func TestBuildProjectTree_FindsArchivedProject(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	gammaDir := filepath.Join(t.TempDir(), "gamma")
	if err := os.MkdirAll(gammaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	gamma, err := identifier.ResolveProject(gammaDir)
	if err != nil {
		t.Fatal(err)
	}
	metas := []schema.SessionMeta{
		{ID: "g1", OriginalPrompt: "g1", CreatedAt: now.Add(-30 * 24 * time.Hour),
			UpdatedAt: now.Add(-30 * 24 * time.Hour),
			EnvInfo:   schema.EnvironmentInfo{WorkingDir: gammaDir}},
	}
	proj, ok := BuildProjectTreeAt(metas, nil, map[ArchiveKey]bool{}, now, gamma.ID)
	if !ok {
		t.Fatalf("BuildProjectTreeAt should find archived project %q", gamma.ID)
	}
	if len(proj.Archived) != 1 || proj.Archived[0].ID != "g1" {
		t.Errorf("gamma Archived = %v, want [g1]", proj.Archived)
	}
}

func TestBuildProjectTree_UsesCanonicalIDForSameBasename(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	root := t.TempDir()
	olderDir := filepath.Join(root, "older", "shared")
	archivedDir := filepath.Join(root, "archived", "shared")
	newestDir := filepath.Join(root, "newest", "shared")
	for _, dir := range []string{olderDir, archivedDir, newestDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	newest, err := identifier.ResolveProject(newestDir)
	if err != nil {
		t.Fatal(err)
	}
	metas := []schema.SessionMeta{
		{ID: "active-older", OriginalPrompt: "active older", CreatedAt: now.Add(-2 * time.Hour),
			UpdatedAt: now.Add(-2 * time.Hour),
			EnvInfo:   schema.EnvironmentInfo{WorkingDir: olderDir}},
		{ID: "archived", OriginalPrompt: "archived", CreatedAt: now.Add(-30 * 24 * time.Hour),
			UpdatedAt: now.Add(-30 * 24 * time.Hour),
			EnvInfo:   schema.EnvironmentInfo{WorkingDir: archivedDir}},
		{ID: "active-newest", OriginalPrompt: "active newest", CreatedAt: now.Add(-time.Hour),
			UpdatedAt: now.Add(-time.Hour),
			EnvInfo:   schema.EnvironmentInfo{WorkingDir: newestDir}},
	}

	proj, ok := BuildProjectTreeAt(metas, nil, map[ArchiveKey]bool{}, now, newest.ID)
	if !ok {
		t.Fatalf("BuildProjectTreeAt should find project %q", newest.ID)
	}
	if proj.WorkingDir != newest.CanonicalPath {
		t.Fatalf("WorkingDir = %q, want canonical path %q", proj.WorkingDir, newest.CanonicalPath)
	}
}

func TestBuildProjectTree_UnknownProjectReturnsFalse(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	metas := []schema.SessionMeta{
		{ID: "a", OriginalPrompt: "a", CreatedAt: now, UpdatedAt: now,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/known"}},
	}
	if _, ok := BuildProjectTreeAt(metas, nil, map[ArchiveKey]bool{}, now, "nope"); ok {
		t.Errorf("BuildProjectTreeAt should return ok=false for unknown project")
	}
}

func TestClassifySession(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	yes, no := true, false
	cases := []struct {
		name     string
		decision *bool
		age      time.Duration
		want     string
	}{
		{"fresh -> current", nil, 1 * time.Hour, "current"},
		{"yesterday -> recent", nil, 36 * time.Hour, "recent"},
		{"3 weeks -> archived (auto)", nil, 21 * 24 * time.Hour, "archived"},
		{"manual archive overrides fresh", &yes, 1 * time.Hour, "archived"},
		{"manual unarchive overrides old", &no, 30 * 24 * time.Hour, "recent"},
		{"boundary 24h -> current", nil, 24 * time.Hour, "current"},
		{"boundary 14d -> recent", nil, 14 * 24 * time.Hour, "recent"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := classifySession(c.decision, now.Add(-c.age), now)
			if got != c.want {
				t.Fatalf("classifySession=%q want %q", got, c.want)
			}
		})
	}
}

func TestNormalizeState(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", "idle"},
		{"awaiting", "awaiting"},
		{"active", "active"},
		{"systemError", "errored"},
		{"warning", "warning"},
		{"idle", "idle"},
		{"closed", "ended"},
		{"notLoaded", "notLoaded"},
		{"ended", "ended"},
		{"unknown", "notLoaded"},
	}
	for _, c := range cases {
		if got := NormalizeState(c.in); got != c.want {
			t.Errorf("NormalizeState(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestAgeString(t *testing.T) {
	// AgeString calls time.Since internally so we keep inputs well within each
	// bucket (≥10s of margin). The 59s boundary cannot be reliably tested
	// without clock injection — use 45s (15s margin) to stay in "now".
	now := time.Now()
	cases := []struct {
		t    time.Time
		want string
	}{
		{time.Time{}, ""},
		{now.Add(-30 * time.Second), "now"},
		{now.Add(-45 * time.Second), "now"}, // was 59s (1s margin → flaky); 45s gives 15s margin
		{now.Add(-75 * time.Second), "1m"},
		{now.Add(-5 * time.Minute), "5m"},
		{now.Add(-59 * time.Minute), "59m"},
		{now.Add(-61 * time.Minute), "1h"},
		{now.Add(-3 * time.Hour), "3h"},
		{now.Add(-23 * time.Hour), "23h"},
		{now.Add(-25 * time.Hour), "1d"},
		{now.Add(-2 * 24 * time.Hour), "2d"},
	}
	for _, c := range cases {
		if got := AgeString(c.t); got != c.want {
			t.Errorf("AgeString(%v) = %q, want %q", c.t, got, c.want)
		}
	}
}

func TestShortID(t *testing.T) {
	if got := ShortID("01A"); got != "01A" {
		t.Errorf("ShortID(01A) = %q, want 01A", got)
	}
	// 14 chars is the boundary: still passes through unchanged.
	if got := ShortID("0123456789ABCD"); got != "0123456789ABCD" {
		t.Errorf("ShortID(14-char) = %q, want 0123456789ABCD", got)
	}
	// 15 chars is one past the boundary: shortened to "session "+last6.
	if got := ShortID("0123456789ABCDE"); got != "session 9ABCDE" {
		t.Errorf("ShortID(15-char) = %q, want session 9ABCDE", got)
	}
	if got := ShortID("01ABCDEFGHIJKLMNOPQRSTUVWXYZ"); got != "session UVWXYZ" {
		t.Errorf("ShortID(long) = %q, want session UVWXYZ", got)
	}
}

func TestNodeTitle_EmptyBaseWithForkLabel(t *testing.T) {
	m := schema.SessionMeta{ID: "", Name: "", OriginalPrompt: ""}
	got := nodeTitle(m, "fork")
	if got != "" {
		t.Errorf("nodeTitle(empty base, fork) = %q, want \"\"", got)
	}
	m.ForkLabel = "before"
	got = nodeTitle(m, "fork")
	if got != " · before" {
		t.Errorf("nodeTitle(empty base with label, fork) = %q, want \" · before\"", got)
	}

	// Realistic named session with a fork label renders "<name> · <label>".
	named := schema.SessionMeta{Name: "deploy", ForkLabel: "before"}
	if got := nodeTitle(named, "fork"); got != "deploy · before" {
		t.Errorf("nodeTitle(named, fork) = %q, want \"deploy · before\"", got)
	}
	// A non-fork node omits the fork label even when one is present.
	if got := nodeTitle(named, "session"); got != "deploy" {
		t.Errorf("nodeTitle(named, session) = %q, want \"deploy\"", got)
	}
}

// ShortID exists so an unnamed session does not spell its whole 22-character
// base62 payload across a one-line rail row, and nodeTitle's own doc comment
// says so. It never reached a session that has a meta.
//
// SessionDisplayName's last resort is the bare ID, which is non-empty, so
// nodeTitle's `base == ""` guard could only fire for a session with no ID at
// all. The visible consequence was a title that CHANGED for no reason a reader
// could see: the live tier renders ShortID while the past index is still
// catching up (tree.go's `node.Title = ShortID(le.SessionID)`), so a freshly
// spawned session read "session ..." for a few seconds and then swapped itself
// for the raw payload the moment its meta landed. Dormant spawn (kata ytpa)
// made unnamed sessions ordinary rather than legacy-only, so that swap is now
// something a user watches happen.
//
// The fix belongs here and not in SessionDisplayName: eight other callers
// (agent tools, transcript render, appwire preview) rely on its bare-ID last
// resort, and the rail is the only surface with a one-line budget.
func TestNodeTitle_UnnamedSessionKeepsTheShortForm(t *testing.T) {
	const id = "033vq9Kif27AzZgnbjr55t" // a real 22-char UUIDv7 base62 payload

	unnamed := schema.SessionMeta{ID: id}
	if got, want := nodeTitle(unnamed, "session"), ShortID(id); got != want {
		t.Errorf("nodeTitle(unnamed) = %q, want %q", got, want)
	}
	if got := nodeTitle(unnamed, "session"); got == id {
		t.Errorf("nodeTitle(unnamed) = %q — the raw payload, which is what ShortID exists to avoid", got)
	}

	// The short form is a base like any other, so a fork label still composes.
	forked := schema.SessionMeta{ID: id, ForkLabel: "before"}
	if got, want := nodeTitle(forked, "fork"), ShortID(id)+" · before"; got != want {
		t.Errorf("nodeTitle(unnamed fork) = %q, want %q", got, want)
	}

	// A session that HAS something to say still says it: the ID fallback must
	// stay strictly last, behind both the generated name and the prompt.
	named := schema.SessionMeta{ID: id, Name: "Deploy the hub"}
	if got := nodeTitle(named, "session"); got != "Deploy the hub" {
		t.Errorf("nodeTitle(named) = %q, want the name", got)
	}
	prompted := schema.SessionMeta{ID: id, OriginalPrompt: "fix the flaky test"}
	if got := nodeTitle(prompted, "session"); got != "fix the flaky test" {
		t.Errorf("nodeTitle(prompted) = %q, want the prompt", got)
	}

	// A short ID is already legible, so ShortID returns it whole - and
	// nodeTitle must not mistake that for "no fallback applied" and hand back
	// the raw value by a different route. Same result either way here; the
	// assertion pins that the two agree.
	shortIDMeta := schema.SessionMeta{ID: "01ABC"}
	if got := nodeTitle(shortIDMeta, "session"); got != "01ABC" {
		t.Errorf("nodeTitle(short id) = %q, want 01ABC", got)
	}
}

// The end-to-end half: one unnamed session, listed in both tiers, must carry
// the same title in both. This is the assertion that would have caught the
// reported symptom, which nodeTitle's unit test alone cannot see - the live
// tier reaches ShortID by a completely separate line of code.
func TestBuildTree_UnnamedSessionTitleSurvivesItsMetaLanding(t *testing.T) {
	const id = "033vq9Kif27AzZgnbjr55t"
	now := time.Date(2026, 7, 25, 20, 0, 0, 0, time.UTC)
	live := []LiveEntry{{
		PID:       1,
		SessionID: id,
		Status:    appwire.ThreadStatusIdle,
	}}

	// Before the past index catches up there is no meta at all, and the live
	// tier renders the short form on its own.
	beforeTree := buildTree(nil, live)
	if len(beforeTree.Live) != 1 {
		t.Fatalf("Live tier has %d rows, want 1", len(beforeTree.Live))
	}
	if got := beforeTree.Live[0].Title; got != ShortID(id) {
		t.Fatalf("no-meta Live title = %q, want %q", got, ShortID(id))
	}

	// Once the meta lands, both listings must still read the same thing. A
	// title that changes here is a row rewriting itself under the reader.
	afterTree := buildTreeAtResolved([]schema.SessionMeta{{
		ID:        id,
		CreatedAt: now,
		UpdatedAt: now,
		EnvInfo:   schema.EnvironmentInfo{WorkingDir: "/projects/evener"},
	}}, live, map[ArchiveKey]bool{}, now)
	liveRow, inLive, projectRow, inProject := liveAndProjectRowsFor(afterTree, id)
	if !inLive || !inProject {
		t.Fatalf("session missing: live=%v project=%v", inLive, inProject)
	}
	if liveRow.Title != beforeTree.Live[0].Title {
		t.Errorf("Live title changed when the meta landed: %q -> %q", beforeTree.Live[0].Title, liveRow.Title)
	}
	if projectRow.Title != liveRow.Title {
		t.Errorf("project row title %q, Live row title %q — the two listings of one session disagree",
			projectRow.Title, liveRow.Title)
	}
}

func TestCompareOrderText(t *testing.T) {
	if got := compareOrderText("alpha", "beta"); got != -1 {
		t.Errorf("compareOrderText(alpha, beta) = %d, want -1", got)
	}
	if got := compareOrderText("beta", "alpha"); got != 1 {
		t.Errorf("compareOrderText(beta, alpha) = %d, want 1", got)
	}
	if got := compareOrderText("Alpha", "alpha"); got != -1 {
		t.Errorf("compareOrderText(Alpha, alpha) = %d, want -1", got)
	}
	if got := compareOrderText("  alpha  ", "alpha"); got != 0 {
		t.Errorf("compareOrderText( alpha , alpha) = %d, want -1", got)
	}
}

func TestOrderUpdatedAt(t *testing.T) {
	now := time.Now()
	if got := OrderUpdatedAt(now.Add(time.Hour), now); got != now.Add(time.Hour) {
		t.Errorf("OrderUpdatedAt(updated, created) = %v, want updated", got)
	}
	if got := OrderUpdatedAt(time.Time{}, now); got != now {
		t.Errorf("OrderUpdatedAt(zero, created) = %v, want created", got)
	}
}

func TestOrderCreatedAt(t *testing.T) {
	now := time.Now()
	if got := OrderCreatedAt(now.Add(time.Hour), now); got != now.Add(time.Hour) {
		t.Errorf("OrderCreatedAt(created, updated) = %v, want created", got)
	}
	if got := OrderCreatedAt(time.Time{}, now); got != now {
		t.Errorf("OrderCreatedAt(zero, updated) = %v, want updated", got)
	}
}

func TestNeedsYou_AdmitsErroredAndWarning_RanksErroredFirst(t *testing.T) {
	now := time.Now()
	metas := []schema.SessionMeta{
		{ID: "01AWAIT", UpdatedAt: now.Add(-1 * time.Hour), EnvInfo: schema.EnvironmentInfo{WorkingDir: "/p/x"}},
		{ID: "01ERR", UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/p/x"}},
		{ID: "01WARN", UpdatedAt: now.Add(-2 * time.Hour), EnvInfo: schema.EnvironmentInfo{WorkingDir: "/p/x"}},
	}
	live := []LiveEntry{
		{PID: 1, SessionID: "01AWAIT", Status: appwire.ThreadStatusAwaiting, PendingAsk: true},
		{PID: 2, SessionID: "01ERR", Status: appwire.ThreadStatusSystemError},
		{PID: 3, SessionID: "01WARN", Status: appwire.ThreadStatusWarning},
	}
	tree := buildTree(metas, live)
	if len(tree.NeedsYou) != 3 {
		t.Fatalf("NeedsYou len = %d, want 3", len(tree.NeedsYou))
	}
	if tree.NeedsYou[0].ID != "01ERR" || tree.NeedsYou[0].State != "errored" {
		t.Fatalf("[0] = %s/%s, want 01ERR/errored (errors first, real state on node)", tree.NeedsYou[0].ID, tree.NeedsYou[0].State)
	}
	// Then the awaiting row, which waits on a person (#4093), ahead of the
	// warning even though the warning is older.
	if tree.NeedsYou[1].ID != "01AWAIT" || tree.NeedsYou[2].ID != "01WARN" {
		t.Fatalf("amber order = %s,%s want 01AWAIT,01WARN", tree.NeedsYou[1].ID, tree.NeedsYou[2].ID)
	}
}

func TestNeedsYou_ArchivedLiveAwaitingExcluded(t *testing.T) {
	now := time.Now()
	metas := []schema.SessionMeta{{ID: "01ARCH", UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/p/x"}}}
	live := []LiveEntry{{PID: 1, SessionID: "01ARCH", Status: appwire.ThreadStatusAwaiting, PendingAsk: true}}
	tree := buildTreeResolved(metas, live, map[ArchiveKey]bool{{Kind: "session", ID: "01ARCH"}: true})
	if len(tree.NeedsYou) != 0 {
		t.Fatalf("archived live awaiting session must not appear in NeedsYou; got %d", len(tree.NeedsYou))
	}
}

func TestCoBasenameProjectsAreDistinctNodes(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	root := t.TempDir()
	aFoo := filepath.Join(root, "a", "foo")
	bFoo := filepath.Join(root, "b", "foo")
	if err := os.MkdirAll(aFoo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(bFoo, 0o755); err != nil {
		t.Fatal(err)
	}
	metas := []schema.SessionMeta{
		{ID: "01A", CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Hour), EnvInfo: schema.EnvironmentInfo{WorkingDir: aFoo}},
		{ID: "01B", CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Hour), EnvInfo: schema.EnvironmentInfo{WorkingDir: bFoo}},
	}
	tree := buildTreeAtResolved(metas, nil, map[ArchiveKey]bool{}, now)
	if len(tree.Projects) != 2 {
		t.Fatalf("want 2 distinct projects for co-basename dirs, got %d: %+v", len(tree.Projects), tree.Projects)
	}
	keys := map[string]string{}
	for _, p := range tree.Projects {
		if p.Name != "foo" {
			t.Fatalf("both projects display basename foo, got %q", p.Name)
		}
		keys[p.Key] = p.WorkingDir
	}
	if len(keys) != 2 {
		t.Fatalf("want 2 distinct Keys, got %v", keys)
	}
	for key := range keys {
		if err := identifier.ValidateProjectID(key); err != nil {
			t.Fatalf("project key %q is not canonical: %v", key, err)
		}
	}
}

func TestNoProjectKeyIsStable(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	metas := []schema.SessionMeta{{ID: "01A", CreatedAt: now, UpdatedAt: now}}
	tree := buildTreeAtResolved(metas, nil, map[ArchiveKey]bool{}, now)
	if len(tree.Projects) != 1 || tree.Projects[0].Key != "no-project" || tree.Projects[0].Name != "(no project)" {
		t.Fatalf("want a single (no project)/no-project node, got %+v", tree.Projects)
	}
}

func TestProjectArchiveDecisionUsesCanonicalID(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	root := t.TempDir()
	aFoo := filepath.Join(root, "a", "foo")
	bFoo := filepath.Join(root, "b", "foo")
	if err := os.MkdirAll(aFoo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(bFoo, 0o755); err != nil {
		t.Fatal(err)
	}
	mk := func(id, wd string) schema.SessionMeta {
		return schema.SessionMeta{ID: id, CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Hour), EnvInfo: schema.EnvironmentInfo{WorkingDir: wd}}
	}
	projects := ResolveProjectMap([]schema.SessionMeta{mk("01A", aFoo), mk("01B", bFoo)}, nil)
	aID := projects[aFoo].ID
	legacy := map[ArchiveKey]bool{{Kind: "project", ID: aID}: true}
	tree := BuildTreeAt([]schema.SessionMeta{mk("01A", aFoo), mk("01B", bFoo)}, nil, legacy, now, projects)
	if len(tree.Projects) != 1 || len(tree.ArchivedProjects) != 1 {
		t.Fatalf("canonical row should archive only one clone; got projects=%d archived=%d", len(tree.Projects), len(tree.ArchivedProjects))
	}
	precedence := map[ArchiveKey]bool{{Kind: "project", ID: aID}: false}
	tree = BuildTreeAt([]schema.SessionMeta{mk("01A", aFoo), mk("01B", bFoo)}, nil, precedence, now, projects)
	if len(tree.Projects) != 2 {
		t.Fatalf("canonical unarchive should leave both active; got %+v", tree)
	}
}

func TestTreeProjectPageReturnsCappedAwayTierRows(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	metas := make([]schema.SessionMeta, 0, 60)
	for i := range 60 {
		metas = append(metas, schema.SessionMeta{
			ID: fmt.Sprintf("01PAGE%02d", i), CreatedAt: now, UpdatedAt: now,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/w/page"},
		})
	}
	tree := buildTreeAtResolved(metas, nil, map[ArchiveKey]bool{}, now)
	if len(tree.Projects) != 1 {
		t.Fatalf("projects = %d, want 1", len(tree.Projects))
	}
	project := tree.Projects[0]
	if len(project.Current) != maxSidebarSessionsPerTier || project.MoreCurrent != 10 {
		t.Fatalf("capped project = %d rows + %d more, want 50 + 10", len(project.Current), project.MoreCurrent)
	}
	page, remaining, ok := project.Page("current", maxSidebarSessionsPerTier, maxSidebarSessionsPerTier)
	if !ok {
		t.Fatal("current tier page was rejected")
	}
	if len(page) != 10 || remaining != 0 {
		t.Fatalf("page = %d rows + %d remaining, want 10 + 0", len(page), remaining)
	}
	if page[0].ID == project.Current[0].ID {
		t.Fatalf("page repeated a retained row %q", page[0].ID)
	}
	rows, ok := project.TierRows("current")
	if !ok || len(rows) != 60 {
		t.Fatalf("authoritative rows = %d, ok=%v, want 60, true", len(rows), ok)
	}
	if rows[50].ID != page[0].ID {
		t.Fatalf("tier rows lost page order: rows[50]=%q page[0]=%q", rows[50].ID, page[0].ID)
	}
}

func TestTreeSnapshotClonesAuthoritativeTierRows(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	metas := make([]schema.SessionMeta, 0, 60)
	for index := range 60 {
		metas = append(metas, schema.SessionMeta{ID: fmt.Sprintf("01SNAP%02d", index), CreatedAt: now, UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/w/snapshot"}})
	}
	tree := buildTreeAtResolved(metas, nil, map[ArchiveKey]bool{}, now)
	snapshot := tree.Snapshot()
	original, _ := tree.Projects[0].TierRows("current")
	cloned, _ := snapshot.Projects[0].TierRows("current")
	if len(original) != 60 || len(cloned) != 60 {
		t.Fatalf("authoritative rows original=%d snapshot=%d", len(original), len(cloned))
	}
	original[55].Title = "mutated"
	if cloned[55].Title == "mutated" {
		t.Fatal("snapshot authoritative tier aliases original")
	}
}

func TestAllTestSessionsFollowArchiveStatus(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	root := t.TempDir()
	dir := func(name string) string {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	mk := func(id, workingDir string, updatedAgo time.Duration) schema.SessionMeta {
		return schema.SessionMeta{ID: id, Name: id, Origin: "test", CreatedAt: now.Add(-updatedAgo), UpdatedAt: now.Add(-updatedAgo), EnvInfo: schema.EnvironmentInfo{WorkingDir: workingDir}}
	}
	tree := buildTreeAtResolved([]schema.SessionMeta{
		mk("01A", dir("active"), time.Hour),
		mk("01B", dir("archived"), 30*24*time.Hour),
	}, nil, map[ArchiveKey]bool{}, now)
	if len(tree.Projects) != 1 || tree.Projects[0].IsArchived {
		t.Fatalf("active all-test sessions should form one active project; projects=%+v", tree.Projects)
	}
	if len(tree.ArchivedProjects) != 1 || !tree.ArchivedProjects[0].IsArchived {
		t.Fatalf("inactive all-test sessions should form one archived project; archived=%+v", tree.ArchivedProjects)
	}
}

// TestLiveTier_LiveOnlyLeafCarriesApprovalPending: a live session the
// past index has not caught up with is built as a meta-less leaf, and that
// builder carries the approval too.
func TestLiveTier_LiveOnlyLeafCarriesApprovalPending(t *testing.T) {
	live := []LiveEntry{{PID: 1, SessionID: "01NOMETA", Status: appwire.ThreadStatusActive, PendingEscalation: true}}
	tree := buildTree(nil, live)
	if len(tree.Live) != 1 || !tree.Live[0].ApprovalPending {
		t.Fatalf("Live = %+v, want the meta-less leaf carrying ApprovalPending", tree.Live)
	}
}

// TestLiveTier_LiveOnlyLeafCarriesTheFirstApproval: the meta-less leaf
// builder names the oldest pending card's tool and target too.
func TestLiveTier_LiveOnlyLeafCarriesTheFirstApproval(t *testing.T) {
	live := []LiveEntry{{PID: 1, SessionID: "01NOMETA", Status: appwire.ThreadStatusActive, PendingEscalation: true, PendingEscalations: []appwire.SandboxEscalationRequested{
		{EscalationID: "esc_1", Tool: "write_file", Kind: "file_tool", DeniedPath: "/home/me/sites/docs/index.md"},
		{EscalationID: "esc_2", Tool: "edit_file", Kind: "file_tool", DeniedPath: "/etc/hosts"},
	}}}
	tree := buildTree(nil, live)
	if len(tree.Live) != 1 || tree.Live[0].ApprovalTool != "write_file" || tree.Live[0].ApprovalTarget != "/home/me/sites/docs/index.md" {
		t.Fatalf("Live = %+v, want the meta-less leaf naming the first card's write_file and its full path", tree.Live)
	}
}

// A pending question is the only awaiting condition that earns a Needs-you
// row: a turn that merely ended on needs_response is finished and stays in
// Live, out of the triage tier and its bands (#2629).
func TestNeedsYou_PlainAwaitingLeavesTheNeedsResponseBand(t *testing.T) {
	now := time.Now()
	metas := []schema.SessionMeta{
		{ID: "01OLD_YOURMOVE", UpdatedAt: now.Add(-3 * time.Hour), EnvInfo: schema.EnvironmentInfo{WorkingDir: "/p/x"}},
		{ID: "01ASK", UpdatedAt: now.Add(-1 * time.Hour), EnvInfo: schema.EnvironmentInfo{WorkingDir: "/p/x"}},
		{ID: "01ERR", UpdatedAt: now.Add(-2 * time.Hour), EnvInfo: schema.EnvironmentInfo{WorkingDir: "/p/x"}},
	}
	live := []LiveEntry{
		{PID: 1, SessionID: "01OLD_YOURMOVE", Status: appwire.ThreadStatusAwaiting, PendingAsk: false},
		{PID: 2, SessionID: "01ASK", Status: appwire.ThreadStatusAwaiting, PendingAsk: true},
		{PID: 3, SessionID: "01ERR", Status: appwire.ThreadStatusSystemError},
	}
	tree := buildTree(metas, live)
	if len(tree.NeedsYou) != 2 {
		t.Fatalf("NeedsYou len = %d, want 2 (the failure and the question)", len(tree.NeedsYou))
	}
	got := []string{tree.NeedsYou[0].ID, tree.NeedsYou[1].ID}
	want := []string{"01ERR", "01ASK"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("band order = %v, want %v", got, want)
		}
	}
	inLive := false
	for _, node := range tree.Live {
		if node.ID == "01OLD_YOURMOVE" {
			inLive = true
		}
	}
	if !inLive {
		t.Error("finished session left Live; it belongs there as Idle")
	}
}

// TestNeedsYou_ApprovalSharesTheQuestionBand pins the spec's one
// ordering (principle 1, section 7.1): failed first, then the sessions blocked
// on a person, questions and approvals together and oldest waiting first
// (#4093). The approval's session keeps reporting "active" (the escalation
// blocks mid-turn), so only its ApprovalPending can place it.
func TestNeedsYou_ApprovalSharesTheQuestionBand(t *testing.T) {
	now := time.Now()
	metas := []schema.SessionMeta{
		{ID: "01ASK", UpdatedAt: now.Add(-1 * time.Hour), EnvInfo: schema.EnvironmentInfo{WorkingDir: "/p/x"}},
		{ID: "01APPROVAL", UpdatedAt: now.Add(-2 * time.Hour), EnvInfo: schema.EnvironmentInfo{WorkingDir: "/p/x"}},
		{ID: "01ERR", UpdatedAt: now.Add(-3 * time.Hour), EnvInfo: schema.EnvironmentInfo{WorkingDir: "/p/x"}},
	}
	live := []LiveEntry{
		{PID: 1, SessionID: "01ASK", Status: appwire.ThreadStatusAwaiting, PendingAsk: true},
		{PID: 2, SessionID: "01APPROVAL", Status: appwire.ThreadStatusActive, PendingEscalation: true},
		{PID: 3, SessionID: "01ERR", Status: appwire.ThreadStatusSystemError},
	}
	tree := buildTree(metas, live)
	got := make([]string, 0, len(tree.NeedsYou))
	for _, node := range tree.NeedsYou {
		got = append(got, node.ID)
	}
	// One shared band, oldest waiting first.
	want := []string{"01ERR", "01APPROVAL", "01ASK"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("band order = %v, want %v", got, want)
	}
}

// TestNeedsYou_PendingEscalationUnifiesWithAttentionSummary is the
// wave-6 wire-honesty regression: attention.go's AttentionSummary already
// promoted a live, top-level, active session with a pending sandbox-
// exemption escalation (M7) into needs_you, but BuildTree's needs-you tier
// had no matching promotion — the escalation lit the web title/favicon
// (summary-driven) but never appeared in needs_you[], so the notifications
// engine never edge-fired OS/sound for it. Both now derive inclusion from
// the same promotedAttentionLevel call (attention.go), so the tier and the
// summary can't drift apart again. 01SUB (subagent) and 01ARCH (manually
// archived) prove the promotion is additive, not a widening of who's
// tier-eligible in the first place.
func TestNeedsYou_PendingEscalationUnifiesWithAttentionSummary(t *testing.T) {
	now := time.Now()
	metas := []schema.SessionMeta{
		{ID: "01A", UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/p/x"}},
		{ID: "01SUB", UpdatedAt: now, ParentSessionID: "01A", IsSubagent: true, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/p/x"}},
		{ID: "01ARCH", UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/p/x"}},
	}
	live := []LiveEntry{
		{PID: 1, SessionID: "01A", Status: appwire.ThreadStatusActive, PendingEscalation: true},
		{PID: 2, SessionID: "01SUB", Status: appwire.ThreadStatusActive, PendingEscalation: true},
		{PID: 3, SessionID: "01ARCH", Status: appwire.ThreadStatusActive, PendingEscalation: true},
	}
	decisions := map[ArchiveKey]bool{{Kind: "session", ID: "01ARCH"}: true}

	tree := buildTreeResolved(metas, live, decisions)
	if len(tree.NeedsYou) != 1 || tree.NeedsYou[0].ID != "01A" {
		t.Fatalf("NeedsYou = %+v, want exactly [01A] (active session promoted by its own pending escalation)", tree.NeedsYou)
	}
	if tree.NeedsYou[0].State != "active" {
		t.Fatalf("NeedsYou[0].State = %q, want the real underlying state (active) — promotion changes membership, not the node's reported state", tree.NeedsYou[0].State)
	}

	_, sum := DeriveAttention(metas, live, decisions)
	if sum.NeedsYou != 1 || sum.Error != 0 {
		t.Fatalf("summary = %+v, want NeedsYou:1 Error:0 (01SUB excluded as a subagent, 01ARCH excluded as archived)", sum)
	}
	if got, want := len(tree.NeedsYou), sum.NeedsYou+sum.Error; got != want {
		t.Fatalf("tree.NeedsYou has %d entries but the summary counts %d (needsYou+error) for the same inputs — the tier and the badge disagree", got, want)
	}
}

// TestNeedsYou_ProjectArchiveUnifiesWithAttentionSummary: archiving a
// project is a clearing verb for every session under it, and the Live tier
// already reads that fact (LiveSessionArchived consults the project decision).
// The attention summary and the needs-you tier read the session decision only,
// so an archived project's awaiting session kept the sidebar's needs-you chip
// and band lit after its Live row was gone — a session nothing can show the
// reader still claiming to need them. All three now consult the same archive
// facts.
func TestNeedsYou_ProjectArchiveUnifiesWithAttentionSummary(t *testing.T) {
	now := time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)
	const path = "/srv/archived/alpha"
	projects := map[string]identifier.Project{path: {ID: "proj-alpha", CanonicalPath: path}}
	metas := []schema.SessionMeta{
		{ID: "A", UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: path}},
	}
	live := []LiveEntry{
		{PID: 1, SessionID: "A", Status: appwire.ThreadStatusAwaiting, PendingAsk: true, Project: projects[path]},
	}
	decisions := map[ArchiveKey]bool{{Kind: "project", ID: "proj-alpha"}: true}

	tree := BuildTreeAt(metas, live, decisions, now, projects)
	if len(tree.Live) != 0 {
		t.Fatalf("live = %#v, want none: a manually archived project clears its session from the rail", tree.Live)
	}
	if len(tree.NeedsYou) != 0 {
		t.Fatalf("NeedsYou = %#v, want none: the archived project's session must not linger in the inbox", tree.NeedsYou)
	}
	_, sum := DeriveAttention(metas, live, decisions)
	if sum.NeedsYou != 0 || sum.Error != 0 {
		t.Fatalf("summary = %+v, want NeedsYou:0 Error:0: an archived project clears its sessions' attention", sum)
	}
	if got, want := len(tree.NeedsYou), sum.NeedsYou+sum.Error; got != want {
		t.Fatalf("tree.NeedsYou has %d entries but the summary counts %d (needsYou+error) for the same inputs — the tier and the badge disagree", got, want)
	}
}

func TestRootIndexTopLevelExcludesNestedAndForkRows(t *testing.T) {
	roots := NewRootIndex([]schema.SessionMeta{
		{ID: "top"},
		{ID: "sub", ParentSessionID: "top", IsSubagent: true},
		{ID: "orphan-fork", ForkLabel: "before edit"},
		{ID: "nested-fork", ForkLabel: "before another edit"},
		{ID: "branch", ParentSessionID: "nested-fork"},
	})
	if !roots.TopLevel("top") {
		t.Fatalf("top-level session missing")
	}
	for _, id := range []string{"sub", "nested-fork"} {
		if roots.TopLevel(id) {
			t.Fatalf("nested session %q incorrectly accepted", id)
		}
	}
	if !roots.TopLevel("branch") {
		t.Fatalf("active fork branch should remain top-level")
	}
	if !roots.TopLevel("orphan-fork") {
		t.Fatalf("orphan fork should remain top-level")
	}
}

// TestTreeTiers_CarryAskPendingFromLiveEntry pins that every row builder
// carries the entry's ask-pending flag: a session asking for an answer shows
// the marker on its NeedsYou, Live and project rows alike.
func TestTreeTiers_CarryAskPendingFromLiveEntry(t *testing.T) {
	for _, tc := range []struct {
		name  string
		check func(t *testing.T, tree Tree)
	}{
		{
			name: "needs you",
			check: func(t *testing.T, tree Tree) {
				if len(tree.NeedsYou) != 1 || !tree.NeedsYou[0].AskPending {
					t.Fatalf("NeedsYou node must carry AskPending=true, got %+v", tree.NeedsYou)
				}
			},
		},
		{
			name: "live",
			check: func(t *testing.T, tree Tree) {
				if len(tree.Live) != 1 || !tree.Live[0].AskPending {
					t.Fatalf("Live node must carry AskPending=true, got %+v", tree.Live)
				}
			},
		},
		{
			name: "project",
			check: func(t *testing.T, tree Tree) {
				if len(tree.Projects) != 1 {
					t.Fatalf("expected 1 project, got %d: %+v", len(tree.Projects), tree.Projects)
				}
				sessions := allSessions(tree.Projects[0])
				if len(sessions) != 1 || !sessions[0].AskPending {
					t.Fatalf("project session node must carry AskPending=true, got %+v", sessions)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			metas := []schema.SessionMeta{{ID: "01A", UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/p/x"}}}
			live := []LiveEntry{{PID: 1, SessionID: "01A", Status: appwire.ThreadStatusAwaiting, PendingAsk: true}}
			tc.check(t, buildTree(metas, live))
		})
	}
}

func TestBuildTree_Titles(t *testing.T) {
	for _, tc := range []struct {
		name string
		meta schema.SessionMeta
		want string
	}{
		{
			name: "generated name",
			meta: schema.SessionMeta{ID: "01NAMED", Name: "Launch Config Cheap Model", OriginalPrompt: "unrelated original prompt"},
			want: "Launch Config Cheap Model",
		},
		{
			name: "long original prompt truncated rune-safe",
			meta: schema.SessionMeta{ID: "01LONG", OriginalPrompt: strings.Repeat("é", 5000)},
			want: strings.Repeat("é", 199) + "…",
		},
		{
			name: "long fork base keeps label",
			meta: schema.SessionMeta{ID: "01LONGFORK", OriginalPrompt: strings.Repeat("x", 300), ForkLabel: "before TDD"},
			want: strings.Repeat("x", 199) + "… · before TDD",
		},
		{
			name: "short title untouched",
			meta: schema.SessionMeta{ID: "01SHORT", OriginalPrompt: strings.Repeat("a", 200)},
			want: strings.Repeat("a", 200),
		},
		{
			name: "generated fork base",
			meta: schema.SessionMeta{ID: "01FORK", Name: "Generated Base", OriginalPrompt: "original base", ForkLabel: "before TDD"},
			want: "Generated Base · before TDD",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.meta.UpdatedAt = time.Now()
			tree := buildTree([]schema.SessionMeta{tc.meta}, nil)
			if len(tree.Projects) != 1 || len(allSessions(tree.Projects[0])) != 1 {
				t.Fatalf("unexpected tree shape: %#v", tree)
			}
			if got := allSessions(tree.Projects[0])[0].Title; got != tc.want {
				t.Fatalf("title = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestBuildTree_ClearReplacementRows(t *testing.T) {
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	metas := []schema.SessionMeta{{
		ID:             "old-instance",
		CreatedAt:      now,
		UpdatedAt:      now,
		OriginalPrompt: "old prompt",
		EnvInfo:        schema.EnvironmentInfo{WorkingDir: "/workspace"},
	}}
	projects := map[string]identifier.Project{
		"/workspace": {ID: "project", CanonicalPath: "/workspace"},
	}
	for _, tc := range []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "live and project rows keep the workspace ref",
			run: func(t *testing.T) {
				live := []LiveEntry{{
					Entry: rendezvous.Entry{
						SourceID:     "local",
						SessionID:    "new-instance",
						WorkspaceRef: "local:old-instance",
						WorkingDir:   "/workspace",
					},
					SessionID: "new-instance",
					Status:    appwire.ThreadStatusIdle,
				}}
				tree := BuildTreeAt(metas, live, nil, now, projects)
				if len(tree.Live) != 1 || tree.Live[0].ID != "new-instance" || tree.Live[0].Ref != "local:old-instance" {
					t.Fatalf("live replacement = %#v, want new instance with stable ref", tree.Live)
				}
				if len(tree.Projects) != 1 {
					t.Fatalf("projects = %#v, want one project", tree.Projects)
				}
				sessions := allSessions(tree.Projects[0])
				if len(sessions) != 1 || sessions[0].ID != "new-instance" || sessions[0].Ref != "local:old-instance" {
					t.Fatalf("project replacement = %#v, want only new instance with stable ref", sessions)
				}
				if sessions[0].Title == "old prompt" {
					t.Fatalf("project replacement inherited retired title: %#v", sessions[0])
				}
				live[0].probedName = "replacement-name"
				tree = BuildTreeAt(metas, live, nil, now, nil)
				if len(tree.Projects) != 1 {
					t.Fatalf("unresolved replacement projects = %#v, want the live replacement to retain its project row", tree.Projects)
				}
				sessions = allSessions(tree.Projects[0])
				if len(sessions) != 1 || sessions[0].ID != "new-instance" {
					t.Fatalf("unresolved project replacement = %#v, want only new instance", sessions)
				}
				if sessions[0].Title != live[0].probedName || tree.Live[0].Title != live[0].probedName {
					t.Fatalf("unindexed replacement titles: project=%q live=%q", sessions[0].Title, tree.Live[0].Title)
				}
			},
		},
		{
			name: "needs you row keeps the workspace ref",
			run: func(t *testing.T) {
				live := []LiveEntry{{
					Entry: rendezvous.Entry{
						SourceID:     "local",
						SessionID:    "new-instance",
						WorkspaceRef: "local:old-instance",
						WorkingDir:   "/workspace",
					},
					SessionID:  "new-instance",
					Status:     appwire.ThreadStatusAwaiting,
					PendingAsk: true,
				}}
				tree := BuildTreeAt(metas, live, nil, now, projects)
				if len(tree.NeedsYou) != 1 || tree.NeedsYou[0].ID != "new-instance" || tree.NeedsYou[0].Ref != "local:old-instance" {
					t.Fatalf("needs-you replacement = %#v, want new instance with stable ref", tree.NeedsYou)
				}
				if len(tree.Live) != 1 || tree.Live[0].Ref != "local:old-instance" {
					t.Fatalf("live replacement ref = %#v, want local:old-instance", tree.Live)
				}
			},
		},
		{
			name: "cross-source workspace ref is ignored",
			run: func(t *testing.T) {
				live := []LiveEntry{{
					Entry: rendezvous.Entry{
						SourceID:     "local",
						SessionID:    "new-instance",
						WorkspaceRef: "other:old-instance",
						WorkingDir:   "/workspace",
					},
					SessionID: "new-instance",
					Status:    appwire.ThreadStatusIdle,
				}}
				tree := BuildTreeAt(metas, live, nil, now, projects)
				if len(tree.Live) != 1 || tree.Live[0].Ref != "" {
					t.Fatalf("cross-source live ref = %#v, want the instance ID fallback", tree.Live)
				}
				sessions := allSessions(tree.Projects[0])
				if len(sessions) != 2 {
					t.Fatalf("cross-source metadata = %#v, want both independent sessions", sessions)
				}
			},
		},
	} {
		t.Run(tc.name, tc.run)
	}
}

func TestBuildTree_ProjectOrder(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	mk := func(id, proj string, createdAgo, updatedAgo time.Duration) schema.SessionMeta {
		return schema.SessionMeta{ID: id, CreatedAt: now.Add(-createdAgo), UpdatedAt: now.Add(-updatedAgo),
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/" + proj}}
	}
	for _, tc := range []struct {
		name  string
		metas []schema.SessionMeta
		want  []string
	}{
		{
			name: "name order",
			metas: []schema.SessionMeta{
				mk("01R1", "zulu", 10*time.Minute, 10*time.Minute),
				mk("01R2", "alpha", 3*time.Hour, 3*time.Hour),
				mk("01R3", "mike", 2*time.Hour, 2*time.Hour),
			},
			want: []string{"alpha", "mike", "zulu"},
		},
		{
			name: "name order ignores last activity",
			metas: []schema.SessionMeta{
				mk("01OLD", "zulu", 30*24*time.Hour, 1*time.Minute),
				mk("02wMz5Txv1C3Hut0M8GCeB", "alpha", 10*time.Minute, 10*time.Minute),
			},
			want: []string{"alpha", "zulu"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree := buildTreeAtResolved(tc.metas, nil, map[ArchiveKey]bool{}, now)
			if got := projectNames(tree.Projects); strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("project order = %v, want %v", got, tc.want)
			}
		})
	}
}
