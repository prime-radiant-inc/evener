package activityquery

import (
	"testing"

	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/appwire"
)

func summaryJob(id, owner string, status jobstore.Status, background bool) *jobstore.JobRecord {
	return &jobstore.JobRecord{JobID: id, OwnerSessionID: owner, Type: jobstore.JobShell, Status: status, Background: background}
}

func summaryJobIndex(t *testing.T, version uint64, owners ...string) *Index {
	t.Helper()
	var index Index
	index.Reset()
	for i, owner := range owners {
		source := index.JobSource(owner, uint64(i+1))
		source.Complete = true
		source.Established = true
		source.Version = version
	}
	return &index
}

func TestSessionActivityJobSummaryCountsDurableEligibleJobs(t *testing.T) {
	t.Parallel()
	const version = uint64(7)
	index := summaryJobIndex(t, version, "root")
	root := index.Jobs["root"]
	for id, record := range map[string]*jobstore.JobRecord{
		"job_running":    summaryJob("job_running", "root", jobstore.StatusRunning, true),
		"job_ownerless":  summaryJob("job_ownerless", "", jobstore.StatusRunning, true),
		"job_completed":  summaryJob("job_completed", "root", jobstore.StatusCompleted, true),
		"job_cancelled":  summaryJob("job_cancelled", "root", jobstore.StatusCancelled, true),
		"job_failed":     summaryJob("job_failed", "root", jobstore.StatusCommandExitedNonzero, true),
		"job_killed":     summaryJob("job_killed", "root", jobstore.StatusCommandKilled, true),
		"job_foreground": summaryJob("job_foreground", "root", jobstore.StatusCompleted, false),
		"job_delegate":   {JobID: "job_delegate", OwnerSessionID: "root", Type: jobstore.DelegateResourceType, Status: jobstore.StatusCompleted, Background: true},
	} {
		root.Jobs[id] = record
	}
	owners := map[string]bool{"root": true}
	result := appwire.SessionActivitySummary{}
	index.SummarizeJobs(&result, version, appwire.SessionActivityScopeSession, owners, owners)
	want := appwire.SessionActivityCounts{Known: true, Total: 6, Active: 2, Failed: 2, Completed: 2}
	if result.Jobs != want {
		t.Fatalf("job counts = %+v, want %+v", result.Jobs, want)
	}
	if result.RefreshPending {
		t.Fatal("current complete source demanded refresh")
	}
}

func TestSessionActivityJobSummaryCountsEachOwnedJobOnce(t *testing.T) {
	t.Parallel()
	const version = uint64(3)
	index := summaryJobIndex(t, version, "root", "child")
	root, child := index.Jobs["root"], index.Jobs["child"]
	root.Jobs["job_root"] = summaryJob("job_root", "root", jobstore.StatusRunning, true)
	root.Jobs["job_child"] = summaryJob("job_child", "child", jobstore.StatusRunning, true)

	session := appwire.SessionActivitySummary{}
	index.SummarizeJobs(&session, version, appwire.SessionActivityScopeSession, map[string]bool{"root": true, "child": true}, map[string]bool{"root": true})
	if want := (appwire.SessionActivityCounts{Known: true, Total: 1, Active: 1}); session.Jobs != want {
		t.Fatalf("session job counts = %+v, want %+v", session.Jobs, want)
	}

	subtree := appwire.SessionActivitySummary{}
	index.SummarizeJobs(&subtree, version, appwire.SessionActivityScopeSubtree, map[string]bool{"root": true, "child": true}, map[string]bool{"root": true, "child": true})
	if want := (appwire.SessionActivityCounts{Known: true, Total: 2, Active: 2}); subtree.Jobs != want {
		t.Fatalf("subtree fallback counts = %+v, want %+v", subtree.Jobs, want)
	}

	child.Jobs["job_child"] = summaryJob("job_child", "child", jobstore.StatusCompleted, true)
	subtree = appwire.SessionActivitySummary{}
	index.SummarizeJobs(&subtree, version, appwire.SessionActivityScopeSubtree, map[string]bool{"root": true, "child": true}, map[string]bool{"root": true, "child": true})
	if want := (appwire.SessionActivityCounts{Known: true, Total: 2, Active: 1, Completed: 1}); subtree.Jobs != want {
		t.Fatalf("subtree owner counts = %+v, want %+v", subtree.Jobs, want)
	}
}

func TestSessionActivityJobSummaryUnknownSourceCounts(t *testing.T) {
	t.Parallel()
	const version = uint64(4)
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T) (*Index, map[string]bool)
		want  appwire.SessionActivityCounts
	}{
		{
			name: "complete empty",
			setup: func(t *testing.T) (*Index, map[string]bool) {
				return summaryJobIndex(t, version, "root"), map[string]bool{"root": true}
			},
			want: appwire.SessionActivityCounts{Known: true},
		},
		{
			name: "missing source",
			setup: func(t *testing.T) (*Index, map[string]bool) {
				var index Index
				index.Reset()
				return &index, map[string]bool{"root": true}
			},
			want: appwire.SessionActivityCounts{},
		},
		{
			name: "incomplete source",
			setup: func(t *testing.T) (*Index, map[string]bool) {
				index := summaryJobIndex(t, version, "root")
				index.Jobs["root"].Complete = false
				index.Jobs["root"].Jobs["job"] = summaryJob("job", "root", jobstore.StatusRunning, true)
				return index, map[string]bool{"root": true}
			},
			want: appwire.SessionActivityCounts{},
		},
		{
			name: "stale source",
			setup: func(t *testing.T) (*Index, map[string]bool) {
				index := summaryJobIndex(t, version, "root")
				index.Jobs["root"].Version = version - 1
				index.Jobs["root"].Jobs["job"] = summaryJob("job", "root", jobstore.StatusRunning, true)
				return index, map[string]bool{"root": true}
			},
			want: appwire.SessionActivityCounts{},
		},
		{
			name: "missing scoped owner discards sibling counts",
			setup: func(t *testing.T) (*Index, map[string]bool) {
				index := summaryJobIndex(t, version, "root")
				index.Jobs["root"].Jobs["job"] = summaryJob("job", "root", jobstore.StatusRunning, true)
				return index, map[string]bool{"root": true, "child": true}
			},
			want: appwire.SessionActivityCounts{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			index, owners := tc.setup(t)
			result := appwire.SessionActivitySummary{}
			index.SummarizeJobs(&result, version, appwire.SessionActivityScopeSession, owners, owners)
			if result.Jobs != tc.want {
				t.Fatalf("job counts = %+v, want %+v", result.Jobs, tc.want)
			}
		})
	}
}

func TestSessionActivityJobSummaryRefreshDemandMatchesObservedRevision(t *testing.T) {
	t.Parallel()
	const version = uint64(5)
	rootOwners := map[string]bool{"root": true}
	childOwners := map[string]bool{"root": true, "child": true}
	for _, tc := range []struct {
		name           string
		setup          func(t *testing.T) (*Index, map[string]bool, map[string]bool)
		issues         []appwire.SessionActivityIssue
		initialPending bool
		wantPending    bool
		wantJobs       appwire.SessionActivityCounts
	}{
		{
			name: "established incomplete source",
			setup: func(t *testing.T) (*Index, map[string]bool, map[string]bool) {
				index := summaryJobIndex(t, version, "root")
				index.Jobs["root"].Complete = false
				return index, rootOwners, rootOwners
			},
			wantPending: true,
			wantJobs:    appwire.SessionActivityCounts{},
		},
		{
			name: "established stale source",
			setup: func(t *testing.T) (*Index, map[string]bool, map[string]bool) {
				index := summaryJobIndex(t, version, "root")
				index.Jobs["root"].Version = version - 1
				return index, rootOwners, rootOwners
			},
			wantPending: true,
			wantJobs:    appwire.SessionActivityCounts{},
		},
		{
			name: "unavailable issue suppresses demand",
			setup: func(t *testing.T) (*Index, map[string]bool, map[string]bool) {
				index := summaryJobIndex(t, version, "root")
				index.Jobs["root"].Complete = false
				return index, rootOwners, rootOwners
			},
			issues:      []appwire.SessionActivityIssue{{Ref: bucketref.RefFor("", "root"), Code: "unavailable"}},
			wantPending: false,
			wantJobs:    appwire.SessionActivityCounts{},
		},
		{
			name: "unrelated issue leaves demand",
			setup: func(t *testing.T) (*Index, map[string]bool, map[string]bool) {
				index := summaryJobIndex(t, version, "root")
				index.Jobs["root"].Complete = false
				return index, rootOwners, rootOwners
			},
			issues:      []appwire.SessionActivityIssue{{Ref: bucketref.RefFor("", "other"), Code: "unavailable"}},
			wantPending: true,
			wantJobs:    appwire.SessionActivityCounts{},
		},
		{
			name: "unestablished source has no demand",
			setup: func(t *testing.T) (*Index, map[string]bool, map[string]bool) {
				index := summaryJobIndex(t, version, "root")
				index.Jobs["root"].Jobs["job"] = summaryJob("job", "root", jobstore.StatusRunning, true)
				index.JobSource("cold", 2)
				return index, map[string]bool{"root": true, "cold": true}, rootOwners
			},
			wantPending: false,
			wantJobs:    appwire.SessionActivityCounts{Known: true, Total: 1, Active: 1},
		},
		{
			name: "source outside scope still demands refresh",
			setup: func(t *testing.T) (*Index, map[string]bool, map[string]bool) {
				index := summaryJobIndex(t, version, "root", "child")
				index.Jobs["root"].Jobs["job"] = summaryJob("job", "root", jobstore.StatusRunning, true)
				index.Jobs["child"].Version = version - 1
				return index, childOwners, rootOwners
			},
			wantPending: true,
			wantJobs:    appwire.SessionActivityCounts{Known: true, Total: 1, Active: 1},
		},
		{
			name: "existing demand preserved",
			setup: func(t *testing.T) (*Index, map[string]bool, map[string]bool) {
				return summaryJobIndex(t, version, "root"), rootOwners, rootOwners
			},
			initialPending: true,
			wantPending:    true,
			wantJobs:       appwire.SessionActivityCounts{Known: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			index, sourceOwners, owners := tc.setup(t)
			result := appwire.SessionActivitySummary{RefreshPending: tc.initialPending, Issues: tc.issues}
			index.SummarizeJobs(&result, version, appwire.SessionActivityScopeSession, sourceOwners, owners)
			if result.RefreshPending != tc.wantPending {
				t.Fatalf("refresh pending = %v, want %v", result.RefreshPending, tc.wantPending)
			}
			if result.Jobs != tc.wantJobs {
				t.Fatalf("job counts = %+v, want %+v", result.Jobs, tc.wantJobs)
			}
		})
	}
}
