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

func summaryOwners(ids ...string) map[string]bool {
	owners := make(map[string]bool, len(ids))
	for _, id := range ids {
		owners[id] = true
	}
	return owners
}

func summaryJobIndex(version uint64, owners ...string) *Index {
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

func summarizeJobs(index *Index, version uint64, scope appwire.SessionActivityScope, sourceOwners, owners map[string]bool) appwire.SessionActivitySummary {
	var result appwire.SessionActivitySummary
	index.SummarizeJobs(&result, version, scope, sourceOwners, owners)
	return result
}

func TestSessionActivityJobSummaryCountsDurableEligibleJobs(t *testing.T) {
	t.Parallel()
	const version = uint64(7)
	index := summaryJobIndex(version, "root")
	root := index.Jobs["root"]
	for _, record := range []*jobstore.JobRecord{
		summaryJob("job_running", "root", jobstore.StatusRunning, true),
		summaryJob("job_ownerless", "", jobstore.StatusRunning, true),
		summaryJob("job_completed", "root", jobstore.StatusCompleted, true),
		summaryJob("job_cancelled", "root", jobstore.StatusCancelled, true),
		summaryJob("job_failed", "root", jobstore.StatusCommandExitedNonzero, true),
		summaryJob("job_killed", "root", jobstore.StatusCommandKilled, true),
		summaryJob("job_foreground", "root", jobstore.StatusCompleted, false),
		{JobID: "job_delegate", OwnerSessionID: "root", Type: jobstore.DelegateResourceType, Status: jobstore.StatusCompleted, Background: true},
	} {
		root.Jobs[record.JobID] = record
	}
	owners := summaryOwners("root")
	result := summarizeJobs(index, version, appwire.SessionActivityScopeSession, owners, owners)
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
	index := summaryJobIndex(version, "root", "child")
	root, child := index.Jobs["root"], index.Jobs["child"]
	root.Jobs["job_root"] = summaryJob("job_root", "root", jobstore.StatusRunning, true)
	root.Jobs["job_child"] = summaryJob("job_child", "child", jobstore.StatusRunning, true)

	allOwners := summaryOwners("root", "child")
	rootOwners := summaryOwners("root")
	session := summarizeJobs(index, version, appwire.SessionActivityScopeSession, allOwners, rootOwners)
	if want := (appwire.SessionActivityCounts{Known: true, Total: 1, Active: 1}); session.Jobs != want {
		t.Fatalf("session job counts = %+v, want %+v", session.Jobs, want)
	}

	subtree := summarizeJobs(index, version, appwire.SessionActivityScopeSubtree, allOwners, allOwners)
	if want := (appwire.SessionActivityCounts{Known: true, Total: 2, Active: 2}); subtree.Jobs != want {
		t.Fatalf("subtree fallback counts = %+v, want %+v", subtree.Jobs, want)
	}

	child.Jobs["job_child"] = summaryJob("job_child", "child", jobstore.StatusCompleted, true)
	subtree = summarizeJobs(index, version, appwire.SessionActivityScopeSubtree, allOwners, allOwners)
	if want := (appwire.SessionActivityCounts{Known: true, Total: 2, Active: 1, Completed: 1}); subtree.Jobs != want {
		t.Fatalf("subtree owner counts = %+v, want %+v", subtree.Jobs, want)
	}
}

func TestSessionActivityJobSummaryUnknownSourceCounts(t *testing.T) {
	t.Parallel()
	const version = uint64(4)
	withJob := func(index *Index) {
		index.Jobs["root"].Jobs["job"] = summaryJob("job", "root", jobstore.StatusRunning, true)
	}
	incomplete := func(index *Index) {
		withJob(index)
		index.Jobs["root"].Complete = false
	}
	stale := func(index *Index) {
		withJob(index)
		index.Jobs["root"].Version = version - 1
	}
	for _, tc := range []struct {
		name            string
		sources, owners []string
		mutate          func(*Index)
		want            appwire.SessionActivityCounts
	}{
		{name: "complete empty", sources: []string{"root"}, owners: []string{"root"}, want: appwire.SessionActivityCounts{Known: true}},
		{name: "missing source", owners: []string{"root"}, want: appwire.SessionActivityCounts{}},
		{name: "incomplete source", sources: []string{"root"}, owners: []string{"root"}, mutate: incomplete, want: appwire.SessionActivityCounts{}},
		{name: "stale source", sources: []string{"root"}, owners: []string{"root"}, mutate: stale, want: appwire.SessionActivityCounts{}},
		{name: "missing scoped owner discards sibling counts", sources: []string{"root"}, owners: []string{"root", "child"}, mutate: withJob, want: appwire.SessionActivityCounts{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			index := summaryJobIndex(version, tc.sources...)
			if tc.mutate != nil {
				tc.mutate(index)
			}
			owners := summaryOwners(tc.owners...)
			result := summarizeJobs(index, version, appwire.SessionActivityScopeSession, owners, owners)
			if result.Jobs != tc.want {
				t.Fatalf("job counts = %+v, want %+v", result.Jobs, tc.want)
			}
		})
	}
}

func TestSessionActivityJobSummaryRefreshDemandMatchesObservedRevision(t *testing.T) {
	t.Parallel()
	const version = uint64(5)
	withJob := func(index *Index) {
		index.Jobs["root"].Jobs["job"] = summaryJob("job", "root", jobstore.StatusRunning, true)
	}
	incomplete := func(index *Index) {
		index.Jobs["root"].Complete = false
	}
	stale := func(index *Index) {
		index.Jobs["root"].Version = version - 1
	}
	for _, tc := range []struct {
		name           string
		sources        []string
		mutate         func(*Index)
		sourceOwners   []string
		owners         []string
		issues         []appwire.SessionActivityIssue
		initialPending bool
		wantPending    bool
		wantJobs       appwire.SessionActivityCounts
	}{
		{
			name:         "established incomplete source",
			sources:      []string{"root"},
			mutate:       incomplete,
			sourceOwners: []string{"root"},
			owners:       []string{"root"},
			wantPending:  true,
			wantJobs:     appwire.SessionActivityCounts{},
		},
		{
			name:         "established stale source",
			sources:      []string{"root"},
			mutate:       stale,
			sourceOwners: []string{"root"},
			owners:       []string{"root"},
			wantPending:  true,
			wantJobs:     appwire.SessionActivityCounts{},
		},
		{
			name:         "unavailable issue suppresses demand",
			sources:      []string{"root"},
			mutate:       incomplete,
			sourceOwners: []string{"root"},
			owners:       []string{"root"},
			issues:       []appwire.SessionActivityIssue{{Ref: bucketref.RefFor("", "root"), Code: "unavailable"}},
			wantPending:  false,
			wantJobs:     appwire.SessionActivityCounts{},
		},
		{
			name:         "unrelated issue leaves demand",
			sources:      []string{"root"},
			mutate:       incomplete,
			sourceOwners: []string{"root"},
			owners:       []string{"root"},
			issues:       []appwire.SessionActivityIssue{{Ref: bucketref.RefFor("", "other"), Code: "unavailable"}},
			wantPending:  true,
			wantJobs:     appwire.SessionActivityCounts{},
		},
		{
			name:    "unestablished source has no demand",
			sources: []string{"root"},
			mutate: func(index *Index) {
				withJob(index)
				index.JobSource("cold", 2)
			},
			sourceOwners: []string{"root", "cold"},
			owners:       []string{"root"},
			wantPending:  false,
			wantJobs:     appwire.SessionActivityCounts{Known: true, Total: 1, Active: 1},
		},
		{
			name:    "source outside scope still demands refresh",
			sources: []string{"root", "child"},
			mutate: func(index *Index) {
				withJob(index)
				index.Jobs["child"].Version = version - 1
			},
			sourceOwners: []string{"root", "child"},
			owners:       []string{"root"},
			wantPending:  true,
			wantJobs:     appwire.SessionActivityCounts{Known: true, Total: 1, Active: 1},
		},
		{
			name:           "existing demand preserved",
			sources:        []string{"root"},
			sourceOwners:   []string{"root"},
			owners:         []string{"root"},
			initialPending: true,
			wantPending:    true,
			wantJobs:       appwire.SessionActivityCounts{Known: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			index := summaryJobIndex(version, tc.sources...)
			if tc.mutate != nil {
				tc.mutate(index)
			}
			result := appwire.SessionActivitySummary{RefreshPending: tc.initialPending, Issues: tc.issues}
			index.SummarizeJobs(&result, version, appwire.SessionActivityScopeSession, summaryOwners(tc.sourceOwners...), summaryOwners(tc.owners...))
			if result.RefreshPending != tc.wantPending {
				t.Fatalf("refresh pending = %v, want %v", result.RefreshPending, tc.wantPending)
			}
			if result.Jobs != tc.wantJobs {
				t.Fatalf("job counts = %+v, want %+v", result.Jobs, tc.wantJobs)
			}
		})
	}
}
