package hubcore

import (
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/rendezvous"
)

func TestBuildTreeSubagentNavigationTable(t *testing.T) {
	dir := schema.EnvironmentInfo{WorkingDir: "/projects/evener"}
	for _, tc := range []struct {
		name  string
		now   time.Time
		metas []schema.SessionMeta
		live  []LiveEntry
		check func(*testing.T, time.Time, []schema.SessionMeta, []LiveEntry, Tree)
	}{
		{
			name: "idle live parent hides its running subagent",
			now:  time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC),
			metas: []schema.SessionMeta{
				{ID: "parent", CreatedAt: time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC), EnvInfo: dir},
				{ID: "child", CreatedAt: time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC), ParentSessionID: "parent", IsSubagent: true, EnvInfo: dir},
			},
			live: []LiveEntry{
				{PID: 1, SessionID: "parent", Status: appwire.ThreadStatusIdle, RunningSubagentIDs: []string{"child"}},
				{PID: 2, SessionID: "child", Status: appwire.ThreadStatusActive},
			},
			check: func(t *testing.T, _ time.Time, _ []schema.SessionMeta, _ []LiveEntry, tree Tree) {
				if len(tree.Live) != 1 || tree.Live[0].ID != "parent" || len(tree.Live[0].Children) != 0 {
					t.Fatalf("Live = %+v, want the parent alone with no children", tree.Live)
				}
			},
		},
		{
			name: "active live parent excludes its running subagent",
			now:  time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC),
			metas: []schema.SessionMeta{
				{ID: "parent", CreatedAt: time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC), EnvInfo: dir},
				{ID: "child", CreatedAt: time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC), ParentSessionID: "parent", IsSubagent: true, EnvInfo: dir},
			},
			live: []LiveEntry{
				{PID: 1, SessionID: "parent", Status: appwire.ThreadStatusActive, RunningSubagentIDs: []string{"child"}},
				{PID: 2, SessionID: "child", Status: appwire.ThreadStatusActive},
			},
			check: func(t *testing.T, _ time.Time, _ []schema.SessionMeta, _ []LiveEntry, tree Tree) {
				ids := make(map[string]bool, len(tree.Live))
				for _, node := range tree.Live {
					ids[node.ID] = true
				}
				if ids["child"] {
					t.Error("live subagent child appeared as a top-level Live row")
				}
				if !ids["parent"] {
					t.Error("live parent missing from the Live tier")
				}
			},
		},
		{
			name: "all subagent kinds stay out of navigation",
			now:  time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC),
			metas: []schema.SessionMeta{
				{ID: "root", CreatedAt: time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC), EnvInfo: dir},
				{ID: "child", ParentSessionID: "root", IsSubagent: true, CreatedAt: time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC), EnvInfo: dir},
				{ID: "grandchild", ParentSessionID: "child", IsSubagent: true, CreatedAt: time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC), EnvInfo: dir},
				{ID: "orphan", ParentSessionID: "gone", IsSubagent: true, CreatedAt: time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC), EnvInfo: dir},
				{ID: "parentless", IsSubagent: true, CreatedAt: time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC), EnvInfo: dir},
			},
			live: []LiveEntry{
				{PID: 1, SessionID: "root", Status: appwire.ThreadStatusIdle, RunningSubagentIDs: []string{"child", "unindexed"}},
				{PID: 2, SessionID: "child", Status: appwire.ThreadStatusAwaiting, RunningSubagentIDs: []string{"grandchild"}},
				{PID: 3, SessionID: "orphan", Status: appwire.ThreadStatusAwaiting},
				{PID: 4, SessionID: "parentless", Status: appwire.ThreadStatusSystemError},
				{PID: 5, SessionID: "unindexed", Status: appwire.ThreadStatusAwaiting, WorkingDir: "/projects/evener"},
			},
			check: func(t *testing.T, _ time.Time, _ []schema.SessionMeta, _ []LiveEntry, tree Tree) {
				subagents := []string{"child", "grandchild", "orphan", "parentless", "unindexed"}
				var ids []string
				var walk func([]TreeNode)
				walk = func(rows []TreeNode) {
					for _, row := range rows {
						ids = append(ids, row.ID)
						if row.Kind == "subagent" {
							t.Errorf("row %s has Kind subagent", row.ID)
						}
						walk(row.Children)
					}
				}
				walk(tree.NeedsYou)
				walk(tree.Live)
				for _, project := range slices.Concat(tree.Projects, tree.ArchivedProjects) {
					walk(project.Current)
					walk(project.Recent)
					walk(project.Archived)
				}
				for _, id := range subagents {
					if slices.Contains(ids, id) {
						t.Errorf("subagent %s has a navigation row", id)
					}
				}
				if !slices.Contains(ids, "root") {
					t.Fatalf("root has no row; rows = %v", ids)
				}
				if len(tree.NeedsYou) != 0 {
					t.Errorf("needs-you = %+v, want none", tree.NeedsYou)
				}
				if len(tree.Live) != 1 || tree.Live[0].ID != "root" {
					t.Errorf("live = %+v, want only root", tree.Live)
				}
				for _, project := range tree.Projects {
					for _, row := range project.Current {
						if len(row.Children) != 0 {
							t.Errorf("row %s has children %+v, want fork originals only", row.ID, row.Children)
						}
					}
				}
			},
		},
		{
			name: "orphan subagent vanishes",
			now:  time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC),
			metas: []schema.SessionMeta{
				{ID: "orphan", ParentSessionID: "gone", IsSubagent: true, CreatedAt: time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC), EnvInfo: dir},
			},
			live: []LiveEntry{{PID: 1, SessionID: "orphan", Status: appwire.ThreadStatusActive}},
			check: func(t *testing.T, _ time.Time, _ []schema.SessionMeta, _ []LiveEntry, tree Tree) {
				if len(tree.Live) != 0 || len(tree.NeedsYou) != 0 || len(tree.Projects) != 0 || len(tree.ArchivedProjects) != 0 {
					t.Fatalf("orphan left rows behind: live=%+v needs=%+v projects=%+v archived=%+v", tree.Live, tree.NeedsYou, tree.Projects, tree.ArchivedProjects)
				}
			},
		},
		{
			name: "fork originals stay the only children",
			now:  time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC),
			metas: []schema.SessionMeta{
				{ID: "orig", ForkLabel: "before edit", CreatedAt: time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC), EnvInfo: dir},
				{ID: "cont", ParentSessionID: "orig", CreatedAt: time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC), EnvInfo: dir},
				{ID: "child", ParentSessionID: "orig", IsSubagent: true, CreatedAt: time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC), EnvInfo: dir},
			},
			check: func(t *testing.T, _ time.Time, _ []schema.SessionMeta, _ []LiveEntry, tree Tree) {
				if len(tree.Projects) != 1 || len(tree.Projects[0].Current) != 1 {
					t.Fatalf("tree = %+v, want one current row", tree.Projects)
				}
				cont := tree.Projects[0].Current[0]
				if cont.ID != "cont" || len(cont.Children) != 1 || cont.Children[0].ID != "orig" || cont.Children[0].Kind != "fork" {
					t.Fatalf("continuation = %+v, want the fork original as its only child", cont)
				}
				if len(cont.Children[0].Children) != 0 {
					t.Fatalf("fork original children = %+v, want none", cont.Children[0].Children)
				}
			},
		},
		{
			name: "live subagent attention stays out of needs-you",
			now:  time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC),
			metas: []schema.SessionMeta{
				{ID: "root", CreatedAt: time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC), EnvInfo: dir},
			},
			live: []LiveEntry{
				{PID: 1, SessionID: "root", Status: appwire.ThreadStatusIdle, RunningSubagentIDs: []string{"child"}},
				{PID: 2, SessionID: "child", Status: appwire.ThreadStatusAwaiting, PendingAsk: true},
			},
			check: func(t *testing.T, _ time.Time, metas []schema.SessionMeta, live []LiveEntry, tree Tree) {
				if len(tree.NeedsYou) != 0 {
					t.Fatalf("needs-you = %+v, want none", tree.NeedsYou)
				}
				if _, summary := DeriveAttention(metas, live, nil); summary.NeedsYou != 0 {
					t.Fatalf("attention summary = %+v, want no needs-you", summary)
				}
			},
		},
		{
			name: "cross-directory subagent has no row or project",
			now:  time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC),
			metas: []schema.SessionMeta{
				{ID: "parent", UpdatedAt: time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC), EnvInfo: dir},
				{ID: "isolated-child", ParentSessionID: "parent", IsSubagent: true, UpdatedAt: time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC),
					EnvInfo: schema.EnvironmentInfo{WorkingDir: "/worktrees/isolated-child"}},
				{ID: "nested-isolated-child", ParentSessionID: "isolated-child", IsSubagent: true, UpdatedAt: time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC),
					EnvInfo: schema.EnvironmentInfo{WorkingDir: "/worktrees/nested-isolated-child"}},
			},
			live: []LiveEntry{{PID: 1, SessionID: "parent", Status: appwire.ThreadStatusIdle}},
			check: func(t *testing.T, _ time.Time, _ []schema.SessionMeta, _ []LiveEntry, tree Tree) {
				if len(tree.Projects) != 1 || len(tree.Projects[0].Current) != 1 {
					t.Fatalf("projects = %#v, want one parent project with one current session", tree.Projects)
				}
				if children := tree.Projects[0].Current[0].Children; len(children) != 0 {
					t.Fatalf("parent children = %#v, want none: subagents have no rows", children)
				}
				if len(tree.ArchivedProjects) != 0 {
					t.Fatalf("archived projects = %#v: a subagent's directory is not a project", tree.ArchivedProjects)
				}
			},
		},
		{
			name: "recursive subagent activity rolls up with an idle parent row",
			now:  time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC),
			metas: []schema.SessionMeta{
				{ID: "parent", UpdatedAt: time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC), EnvInfo: dir},
				{ID: "child", ParentSessionID: "parent", IsSubagent: true, UpdatedAt: time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC), EnvInfo: dir},
				{ID: "grandchild", ParentSessionID: "child", IsSubagent: true, UpdatedAt: time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC), EnvInfo: dir},
			},
			live: []LiveEntry{
				{PID: 1, SessionID: "parent", Status: appwire.ThreadStatusIdle, RunningSubagentIDs: []string{"child"}},
				{PID: 2, SessionID: "child", Status: appwire.ThreadStatusActive},
				{PID: 3, SessionID: "child", Status: appwire.ThreadStatusActive, RunningSubagentIDs: []string{"grandchild"}},
			},
			check: func(t *testing.T, _ time.Time, _ []schema.SessionMeta, _ []LiveEntry, tree Tree) {
				if len(tree.Projects) != 1 || len(tree.Projects[0].Current) != 1 {
					t.Fatalf("tree = %#v, want one current parent", tree)
				}
				if parent := tree.Projects[0].Current[0]; parent.State != "idle" || len(parent.Children) != 0 {
					t.Fatalf("parent = %#v, want an idle row with no subagent rows", parent)
				}
				if tree.Projects[0].RollupState != "active" || !tree.Projects[0].Expanded {
					t.Fatalf("project rollup = %q expanded=%v, want active/true", tree.Projects[0].RollupState, tree.Projects[0].Expanded)
				}
			},
		},
		{
			name: "running subagent without carried state leaves parent idle",
			now:  time.Date(2026, 7, 13, 20, 0, 0, 0, time.UTC),
			metas: []schema.SessionMeta{
				{ID: "01PARENT", CreatedAt: time.Date(2026, 7, 13, 20, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 7, 13, 20, 0, 0, 0, time.UTC), EnvInfo: dir},
				{ID: "01CHILD", CreatedAt: time.Date(2026, 7, 13, 20, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 7, 13, 20, 0, 0, 0, time.UTC), ParentSessionID: "01PARENT", IsSubagent: true, EnvInfo: dir},
			},
			live: []LiveEntry{{
				PID: 1, SessionID: "01PARENT", Status: appwire.ThreadStatusIdle,
				RunningSubagentIDs: []string{"01CHILD"},
			}},
			check: func(t *testing.T, now time.Time, metas []schema.SessionMeta, _ []LiveEntry, tree Tree) {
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
				if project.RollupState != "idle" || project.RollupLive != 0 || project.Expanded {
					t.Fatalf("project rollup = state %q live %d expanded %v, want idle/0/false", project.RollupState, project.RollupLive, project.Expanded)
				}
				tree = buildTreeAtResolved(metas, []LiveEntry{{PID: 1, SessionID: "01PARENT", Status: appwire.ThreadStatusIdle}}, nil, now)
				project = tree.Projects[0]
				if project.RollupState != "idle" || project.RollupLive != 0 || project.Expanded {
					t.Fatalf("stopped child projection = rollup %q/%d expanded %v", project.RollupState, project.RollupLive, project.Expanded)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree := buildTreeAtResolved(tc.metas, tc.live, nil, tc.now)
			tc.check(t, tc.now, tc.metas, tc.live, tree)
		})
	}
}

func TestBuildTreeSessionJobsTable(t *testing.T) {
	now := time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC)
	metas := []schema.SessionMeta{{ID: "parent", CreatedAt: now, UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}}}
	for _, tc := range []struct {
		name  string
		live  []LiveEntry
		check func(*testing.T, Tree)
	}{
		{
			name: "navigation build carries running and completed jobs",
			live: []LiveEntry{{
				PID: 1, SessionID: "parent", Status: appwire.ThreadStatusIdle,
				RunningJobs:   []appwire.EvenerJobInfo{{JobID: "job-running", JobType: "shell", Status: "running"}},
				CompletedJobs: []appwire.EvenerJobInfo{{JobID: "job-completed", JobType: "shell", Status: "completed"}},
			}},
			check: func(t *testing.T, tree Tree) {
				if len(tree.Live) != 1 {
					t.Fatalf("Live tier has %d rows, want one parent", len(tree.Live))
				}
				parent := tree.Live[0]
				if len(parent.RunningJobs) != 1 || parent.RunningJobs[0].JobID != "job-running" {
					t.Fatalf("running jobs = %+v", parent.RunningJobs)
				}
				if len(parent.CompletedJobs) != 1 || parent.CompletedJobs[0].JobID != "job-completed" {
					t.Fatalf("completed jobs = %+v", parent.CompletedJobs)
				}
				if len(tree.Projects) != 1 || !tree.Projects[0].Expanded || tree.Projects[0].RollupLive != 1 {
					t.Fatalf("project job rollup = %+v, want expanded with one live task", tree.Projects)
				}
			},
		},
		{
			name: "needs-you row carries running jobs",
			live: []LiveEntry{{
				PID: 1, SessionID: "parent", Status: appwire.ThreadStatusAwaiting, PendingAsk: true,
				RunningJobs: []appwire.EvenerJobInfo{{JobID: "job-running", JobType: "shell", Status: "running"}},
			}},
			check: func(t *testing.T, tree Tree) {
				if len(tree.NeedsYou) != 1 || len(tree.NeedsYou[0].RunningJobs) != 1 || tree.NeedsYou[0].RunningJobs[0].JobID != "job-running" {
					t.Fatalf("needs-you job projection = %+v, want active job", tree.NeedsYou)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.check(t, buildTreeAtResolved(metas, tc.live, nil, now))
		})
	}
}

func TestBuildTreeLiveForkOriginalsTable(t *testing.T) {
	now := time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC)
	dir := schema.EnvironmentInfo{WorkingDir: "/projects/evener"}
	for _, tc := range []struct {
		name  string
		metas []schema.SessionMeta
		live  []LiveEntry
		check func(*testing.T, Tree)
	}{
		{
			name: "non-live fork originals are pruned from live rows",
			metas: []schema.SessionMeta{
				{ID: "liveorig", ForkLabel: "before edit", CreatedAt: now, UpdatedAt: now, EnvInfo: dir},
				{ID: "livecont", ParentSessionID: "liveorig", CreatedAt: now, UpdatedAt: now, EnvInfo: dir},
				{ID: "deadorig", ForkLabel: "before edit", CreatedAt: now, UpdatedAt: now, EnvInfo: dir},
				{ID: "deadcont", ParentSessionID: "deadorig", CreatedAt: now, UpdatedAt: now, EnvInfo: dir},
			},
			live: []LiveEntry{
				{PID: 1, SessionID: "livecont", Status: appwire.ThreadStatusIdle},
				{PID: 2, SessionID: "liveorig", Status: appwire.ThreadStatusIdle},
				{PID: 3, SessionID: "deadcont", Status: appwire.ThreadStatusIdle},
			},
			check: func(t *testing.T, tree Tree) {
				rows := map[string]TreeNode{}
				for _, row := range tree.Live {
					rows[row.ID] = row
				}
				if len(rows) != 2 {
					t.Fatalf("Live rows = %v, want the two continuations", rows)
				}
				if children := rows["livecont"].Children; len(children) != 1 || children[0].ID != "liveorig" {
					t.Fatalf("livecont children = %+v, want its live original", children)
				}
				if children := rows["deadcont"].Children; len(children) != 0 {
					t.Fatalf("deadcont children = %+v, want the non-live original pruned", children)
				}
			},
		},
		{
			name: "unlabeled fork original keeps its own row and needs-you entry",
			metas: []schema.SessionMeta{
				{ID: "orig", CreatedAt: now, UpdatedAt: now, EnvInfo: dir},
				{ID: "cont", ParentSessionID: "orig", CreatedAt: now, UpdatedAt: now, EnvInfo: dir},
			},
			live: []LiveEntry{
				{PID: 1, SessionID: "orig", Status: appwire.ThreadStatusAwaiting, PendingAsk: true},
				{PID: 2, SessionID: "cont", Status: appwire.ThreadStatusActive},
			},
			check: func(t *testing.T, tree Tree) {
				ids := make(map[string]bool, len(tree.Live))
				for _, node := range tree.Live {
					ids[node.ID] = true
					if node.ID == "cont" && len(node.Children) != 0 {
						t.Errorf("continuation row nested the unlabeled original: %+v", node.Children)
					}
				}
				if !ids["orig"] {
					t.Error("live unlabeled fork original missing its own top-level Live row")
				}
				if !ids["cont"] {
					t.Error("live fork continuation missing from the Live tier")
				}
				needsYou := make(map[string]bool, len(tree.NeedsYou))
				for _, node := range tree.NeedsYou {
					needsYou[node.ID] = true
				}
				if !needsYou["orig"] {
					t.Error("unlabeled fork original missing from the needs-you tier")
				}
				if needsYou["cont"] {
					t.Error("working fork continuation appeared in the needs-you tier")
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.check(t, buildTreeAtResolved(tc.metas, tc.live, nil, now))
		})
	}
}

// Live rows are roots. A live subagent is never a Live row, and its parent's
// row carries no child for it.
func TestBuildTreeLiveHasNoRowForSubagent(t *testing.T) {
	now := time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC)
	metas := []schema.SessionMeta{
		{ID: "parent", CreatedAt: now, UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
		{ID: "child", CreatedAt: now, UpdatedAt: now, ParentSessionID: "parent", IsSubagent: true, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
	}
	live := []LiveEntry{
		{PID: 1, SessionID: "parent", Status: appwire.ThreadStatusIdle, RunningSubagentIDs: []string{"child"}},
		{PID: 2, SessionID: "child", Status: appwire.ThreadStatusActive},
	}

	tree := buildTreeAtResolved(metas, live, nil, now)

	if len(tree.Live) != 1 || tree.Live[0].ID != "parent" || len(tree.Live[0].Children) != 0 {
		t.Fatalf("Live = %+v, want the parent alone with no children", tree.Live)
	}
}

func TestBuildTreeCarriesSessionJobsForNavigation(t *testing.T) {
	now := time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC)
	metas := []schema.SessionMeta{{ID: "parent", CreatedAt: now, UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}}}
	live := []LiveEntry{{
		PID: 1, SessionID: "parent", Status: appwire.ThreadStatusIdle,
		RunningJobs:   []appwire.EvenerJobInfo{{JobID: "job-running", JobType: "shell", Status: "running"}},
		CompletedJobs: []appwire.EvenerJobInfo{{JobID: "job-completed", JobType: "shell", Status: "completed"}},
	}}

	tree := buildTreeAtResolved(metas, live, nil, now)
	if len(tree.Live) != 1 {
		t.Fatalf("Live tier has %d rows, want one parent", len(tree.Live))
	}
	parent := tree.Live[0]
	if len(parent.RunningJobs) != 1 || parent.RunningJobs[0].JobID != "job-running" {
		t.Fatalf("running jobs = %+v", parent.RunningJobs)
	}
	if len(parent.CompletedJobs) != 1 || parent.CompletedJobs[0].JobID != "job-completed" {
		t.Fatalf("completed jobs = %+v", parent.CompletedJobs)
	}
	if len(tree.Projects) != 1 || !tree.Projects[0].Expanded || tree.Projects[0].RollupLive != 1 {
		t.Fatalf("project job rollup = %+v, want expanded with one live task", tree.Projects)
	}
}

// The daemon's watch inventory rides the live entry onto the tree node, per
// session. Each session's row carries only its own daemon's rows, so a
// receiver watch that both sessions can see is never copied across and a
// rollup cannot double count it.
func TestBuildTreeCarriesSessionWatchesForNavigation(t *testing.T) {
	now := time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC)
	metas := []schema.SessionMeta{
		{ID: "parent", CreatedAt: now, UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
		{ID: "sibling", CreatedAt: now, UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
		{ID: "child", CreatedAt: now, UpdatedAt: now, ParentSessionID: "parent", IsSubagent: true, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
	}
	live := []LiveEntry{
		{PID: 1, SessionID: "parent", Status: appwire.ThreadStatusIdle,
			Watches:            []appwire.EvenerWatchInfo{{ID: "watch-parent", Source: "timer", Note: "owner"}},
			RunningSubagentIDs: []string{"child"},
			// The child has no LiveEntry of its own; its watches ride the parent's
			// ChildWatches, the way the prober now reports them.
			ChildWatches: map[string][]appwire.EvenerWatchInfo{
				"child": {{ID: "watch-child", Source: "self", Note: "child-own"}},
			}},
		{PID: 2, SessionID: "sibling", Status: appwire.ThreadStatusIdle,
			Watches: []appwire.EvenerWatchInfo{{ID: "watch-sibling", Source: "output", Note: "receiver"}}},
	}

	tree := buildTreeAtResolved(metas, live, nil, now)
	parentRow, inLive, parentProject, inProject := liveAndProjectRowsFor(tree, "parent")
	if !inLive || !inProject {
		t.Fatalf("parent missing: live=%v project=%v", inLive, inProject)
	}
	if len(parentRow.Watches) != 1 || parentRow.Watches[0].ID != "watch-parent" {
		t.Fatalf("parent live watches = %+v, want only watch-parent", parentRow.Watches)
	}
	if len(parentProject.Watches) != 1 || parentProject.Watches[0].ID != "watch-parent" {
		t.Fatalf("parent project watches = %+v, want only watch-parent", parentProject.Watches)
	}
	siblingRow, inLive, _, _ := liveAndProjectRowsFor(tree, "sibling")
	if !inLive {
		t.Fatal("sibling missing from the Live tier")
	}
	if len(siblingRow.Watches) != 1 || siblingRow.Watches[0].ID != "watch-sibling" {
		t.Fatalf("sibling watches = %+v, want only watch-sibling", siblingRow.Watches)
	}
	for _, watch := range siblingRow.Watches {
		if watch.ID == "watch-parent" {
			t.Fatalf("sibling carries the parent's watch: %+v", siblingRow.Watches)
		}
	}
}

// An older daemon omits Watches entirely; the diagnostics helper must treat
// that (and a nil probe) as an empty list rather than an error.
func TestDiagnosticsWatchesAbsentYieldsEmptyList(t *testing.T) {
	if got := diagnosticsWatches(nil); len(got) != 0 {
		t.Fatalf("diagnosticsWatches(nil) = %+v, want empty", got)
	}
	if got := diagnosticsWatches(&appwire.EvenerDiagnostics{}); len(got) != 0 {
		t.Fatalf("diagnosticsWatches(without Watches) = %+v, want empty", got)
	}
}

func TestBuildTreeNeedsYouCarriesSessionJobs(t *testing.T) {
	now := time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC)
	metas := []schema.SessionMeta{{ID: "parent", CreatedAt: now, UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}}}
	tree := buildTreeAtResolved(metas, []LiveEntry{{
		PID: 1, SessionID: "parent", Status: appwire.ThreadStatusAwaiting, PendingAsk: true,
		RunningJobs: []appwire.EvenerJobInfo{{JobID: "job-running", JobType: "shell", Status: "running"}},
	}}, nil, now)
	if len(tree.NeedsYou) != 1 || len(tree.NeedsYou[0].RunningJobs) != 1 || tree.NeedsYou[0].RunningJobs[0].JobID != "job-running" {
		t.Fatalf("needs-you job projection = %+v, want active job", tree.NeedsYou)
	}
}

func TestBuildTreeLiveExcludesSubagentWhoseParentIsLive(t *testing.T) {
	now := time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC)
	metas := []schema.SessionMeta{
		{ID: "parent", CreatedAt: now, UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
		{ID: "child", CreatedAt: now, UpdatedAt: now, ParentSessionID: "parent", IsSubagent: true, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
	}
	live := []LiveEntry{
		{PID: 1, SessionID: "parent", Status: appwire.ThreadStatusActive, RunningSubagentIDs: []string{"child"}},
		{PID: 2, SessionID: "child", Status: appwire.ThreadStatusActive},
	}

	tree := buildTreeAtResolved(metas, live, nil, now)

	// The subagent must NOT appear as a separate top-level Live row — it
	// nests under its live parent. Only the parent is top-level.
	ids := make(map[string]bool, len(tree.Live))
	for _, node := range tree.Live {
		ids[node.ID] = true
	}
	if ids["child"] {
		t.Error("live subagent child appeared as a top-level Live row; it must nest under its parent")
	}
	if !ids["parent"] {
		t.Error("live parent missing from the Live tier")
	}
}

func TestBuildTreeLivePrunesNonLiveForkOriginals(t *testing.T) {
	now := time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC)
	dir := schema.EnvironmentInfo{WorkingDir: "/projects/evener"}
	metas := []schema.SessionMeta{
		{ID: "liveorig", ForkLabel: "before edit", CreatedAt: now, UpdatedAt: now, EnvInfo: dir},
		{ID: "livecont", ParentSessionID: "liveorig", CreatedAt: now, UpdatedAt: now, EnvInfo: dir},
		{ID: "deadorig", ForkLabel: "before edit", CreatedAt: now, UpdatedAt: now, EnvInfo: dir},
		{ID: "deadcont", ParentSessionID: "deadorig", CreatedAt: now, UpdatedAt: now, EnvInfo: dir},
	}
	// Only livecont and its original are live, so the original stays under the
	// Live row. deadcont is live with a non-live original, which the Live tier
	// prunes; the project row keeps it.
	live := []LiveEntry{
		{PID: 1, SessionID: "livecont", Status: appwire.ThreadStatusIdle},
		{PID: 2, SessionID: "liveorig", Status: appwire.ThreadStatusIdle},
		{PID: 3, SessionID: "deadcont", Status: appwire.ThreadStatusIdle},
	}

	tree := buildTreeAtResolved(metas, live, nil, now)

	rows := map[string]TreeNode{}
	for _, row := range tree.Live {
		rows[row.ID] = row
	}
	if len(rows) != 2 {
		t.Fatalf("Live rows = %v, want the two continuations", rows)
	}
	if children := rows["livecont"].Children; len(children) != 1 || children[0].ID != "liveorig" {
		t.Fatalf("livecont children = %+v, want its live original", children)
	}
	if children := rows["deadcont"].Children; len(children) != 0 {
		t.Fatalf("deadcont children = %+v, want the non-live original pruned", children)
	}
}

func TestBuildTreeLiveKeepsUnlabeledForkOriginalAsItsOwnRow(t *testing.T) {
	now := time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC)
	dir := schema.EnvironmentInfo{WorkingDir: "/projects/evener"}
	metas := []schema.SessionMeta{
		{ID: "orig", CreatedAt: now, UpdatedAt: now, EnvInfo: dir},
		{ID: "cont", ParentSessionID: "orig", CreatedAt: now, UpdatedAt: now, EnvInfo: dir},
	}
	// The original records no ForkLabel, the way a worktree-lane fork leaves
	// it: the fork is two independent sessions running side by side, and the
	// live continuation must not take the original's own Live row away. The
	// original carries a pending question, so the needs-you tier must also
	// still list it: the labeled-fork exclusion never reaches it.
	live := []LiveEntry{
		{PID: 1, SessionID: "orig", Status: appwire.ThreadStatusAwaiting, PendingAsk: true},
		{PID: 2, SessionID: "cont", Status: appwire.ThreadStatusActive},
	}

	tree := buildTreeAtResolved(metas, live, nil, now)

	ids := make(map[string]bool, len(tree.Live))
	for _, node := range tree.Live {
		ids[node.ID] = true
		if node.ID == "cont" && len(node.Children) != 0 {
			t.Errorf("continuation row nested the unlabeled original: %+v", node.Children)
		}
	}
	if !ids["orig"] {
		t.Error("live unlabeled fork original missing its own top-level Live row while its continuation runs")
	}
	if !ids["cont"] {
		t.Error("live fork continuation missing from the Live tier")
	}
	needsYou := make(map[string]bool, len(tree.NeedsYou))
	for _, node := range tree.NeedsYou {
		needsYou[node.ID] = true
	}
	if !needsYou["orig"] {
		t.Error("unlabeled fork original with a pending question missing from the needs-you tier while its continuation runs")
	}
	if needsYou["cont"] {
		t.Error("working fork continuation appeared in the needs-you tier")
	}
}

// A crashed daemon stays in the roster for the crash-retention window carrying
// the in-process children it last reported, and Roster.List hands those records
// to the tree unfiltered. Nothing is running those delegates, so the project
// stops counting them as working: the same answer Roster.SubagentState gives
// the thread read and workspace projections. The parent's own crash marker is
// untouched.
func TestBuildTreeCrashedParentDoesNotShowItsSubagentRunning(t *testing.T) {
	now := time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	writeRendezvous(t, dir, rendezvous.Entry{
		PID:       1001,
		Address:   "127.0.0.1:50001",
		SessionID: "01PARENT",
		StartedAt: time.Now().UTC(), // fresh: within the crash-retention window
	})
	prober := &runningSubagentProber{result: ProbeResult{
		SessionID:             "01PARENT",
		Status:                appwire.ThreadStatusIdle,
		RunningSubagentIDs:    []string{"01CHILD"},
		RunningSubagentStates: map[string]string{"01CHILD": appwire.ThreadStatusActive},
		OK:                    true,
	}}
	r := NewRoster(dir, prober)
	r.SetProcessAlive(func(int) bool { return true })
	r.Refresh()

	metas := []schema.SessionMeta{
		{ID: "01PARENT", CreatedAt: now, UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
		{ID: "01CHILD", CreatedAt: now, UpdatedAt: now, ParentSessionID: "01PARENT", IsSubagent: true, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
	}
	if project := buildTreeAtResolved(metas, r.List(), nil, now).Projects[0]; project.RollupLive != 1 {
		t.Fatalf("project working count while the parent daemon is alive = %d, want 1", project.RollupLive)
	}

	// kill -9 the parent: its probe fails and the process is confirmed gone.
	prober.result = ProbeResult{}
	r.SetProcessAlive(func(int) bool { return false })
	r.Refresh()
	parent, ok := r.Find("01PARENT")
	if !ok || !parent.Crashed || !slices.Contains(parent.RunningSubagentIDs, "01CHILD") {
		t.Fatalf("parent entry=%+v ok=%v, want a retained crashed record still listing the child", parent, ok)
	}

	tree := buildTreeAtResolved(metas, r.List(), nil, now)
	if project := tree.Projects[0]; project.RollupLive != 0 {
		t.Fatalf("project working count after the parent crashed = %d, want 0", project.RollupLive)
	}
	if got := treeNodeState(t, tree, "01PARENT"); got != "errored" {
		t.Fatalf("crashed parent state = %q, want errored", got)
	}
}

// treeNodeState finds one session's row anywhere in a tree and returns its
// display state. Which tier a row lands in is not what these tests are about.
func treeNodeState(t *testing.T, tree Tree, id string) string {
	t.Helper()
	var found *TreeNode
	var walk func(nodes []TreeNode)
	walk = func(nodes []TreeNode) {
		for i := range nodes {
			if nodes[i].ID == id && found == nil {
				found = &nodes[i]
			}
			walk(nodes[i].Children)
		}
	}
	walk(tree.NeedsYou)
	walk(tree.Live)
	for _, project := range slices.Concat(tree.Projects, tree.ArchivedProjects) {
		walk(project.Current)
		walk(project.Recent)
		walk(project.Archived)
	}
	if found == nil {
		t.Fatalf("session %s has no row anywhere in the tree", id)
	}
	return found.State
}

// A local delegate has no live entry of its own; its root's entry carries
// its state and, while its model call waits out a usage limit, the limit's
// summary. The tree's live resolution gives the delegate both, the same
// facts every row the tree builds for a session reads (fieldsFor).
func TestTreeLiveResolvesALocalDelegatesQuotaWait(t *testing.T) {
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	wait := &appwire.ThreadFailure{Title: "Usage limit reached", Cause: &appwire.DiagnosticCause{Kind: "provider", Status: 429}, ResumesAt: now.Add(2 * time.Hour).UnixMilli()}
	metas := []schema.SessionMeta{
		{ID: "parent", CreatedAt: now, UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
		{ID: "child", CreatedAt: now, UpdatedAt: now, ParentSessionID: "parent", IsSubagent: true, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
	}
	live := []LiveEntry{{
		PID: 1, SessionID: "parent", Status: appwire.ThreadStatusIdle,
		RunningSubagentIDs:    []string{"child", "quiet"},
		RunningSubagentStates: map[string]string{"child": appwire.ThreadStatusActive, "quiet": appwire.ThreadStatusActive},
		ChildQuotaWaits:       map[string]*appwire.ThreadFailure{"child": wait},
	}}
	lv := newTreeLive(metas, live, nil, nil)
	child := lv.fieldsFor("child")
	if child.State != "active" || child.Failure == nil || child.Failure.ResumesAt != wait.ResumesAt {
		t.Fatalf("delegate facts = state %q failure %+v, want working with the usage limit resuming at %d", child.State, child.Failure, wait.ResumesAt)
	}
	if quiet := lv.fieldsFor("quiet"); quiet.Failure != nil {
		t.Fatalf("a working delegate that is not waiting carries %+v", quiet.Failure)
	}
	if parent := lv.fieldsFor("parent"); parent.Failure != nil {
		t.Fatalf("the root carries its delegate's wait %+v", parent.Failure)
	}
}
