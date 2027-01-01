package activityquery

import (
	"fmt"
	"testing"
	"time"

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

func TestSessionActivityJobSummarySourceReadiness(t *testing.T) {
	t.Parallel()
	const version = uint64(5)
	index := summaryJobIndex(version, "root")
	if !index.JobSourceReady("root", version) {
		t.Fatal("complete current source is not ready")
	}
	if index.JobSourceReady("root", version-1) {
		t.Fatal("source ready at another version")
	}
	if index.JobSourceReady("missing", version) {
		t.Fatal("missing source is ready")
	}
	zero := summaryJobIndex(0, "root")
	if !zero.JobSourceReady("root", 0) || zero.JobSourceReady("root", 1) {
		t.Fatal("zero version readiness did not distinguish exact version")
	}

	for _, tc := range []struct {
		name       string
		sources    []string
		mutate     func(*Index)
		version    uint64
		owner      string
		newSources map[string]uint64
		want       bool
	}{
		{name: "ready established source", sources: []string{"root"}, version: version, owner: "root"},
		{
			name:    "stale established source",
			sources: []string{"root"},
			mutate:  func(index *Index) { index.Jobs["root"].Version = version - 1 },
			version: version,
			owner:   "root",
			want:    true,
		},
		{
			name:    "incomplete established source",
			sources: []string{"root"},
			mutate:  func(index *Index) { index.Jobs["root"].Complete = false },
			version: version,
			owner:   "root",
			want:    true,
		},
		{name: "missing cold source", version: version, owner: "cold"},
		{
			name:       "new missing cold source",
			version:    version,
			owner:      "cold",
			newSources: map[string]uint64{"cold": 1},
			want:       true,
		},
		{
			name:    "unestablished cold source",
			mutate:  func(index *Index) { index.JobSource("cold", 2) },
			version: version,
			owner:   "cold",
		},
		{
			name:       "new unestablished cold source",
			mutate:     func(index *Index) { index.JobSource("cold", 2) },
			version:    version,
			owner:      "cold",
			newSources: map[string]uint64{"cold": 2},
			want:       true,
		},
		{name: "ready zero version source", sources: []string{"root"}, version: 0, owner: "root"},
		{
			name:       "new zero version cold source",
			version:    0,
			owner:      "cold",
			newSources: map[string]uint64{"cold": 1},
			want:       true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			index := summaryJobIndex(tc.version, tc.sources...)
			if tc.mutate != nil {
				tc.mutate(index)
			}
			if got := index.JobSourceNeedsRefresh(tc.owner, tc.version, tc.newSources); got != tc.want {
				t.Fatalf("JobSourceNeedsRefresh = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSessionActivityWatchSummarySelection(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 1, 15, 10, 30, 0, 0, time.UTC)
	// The summary caller retains 16 cleared watch IDs.
	const retainedEnded = 16
	register := func(id, receiver string, ts time.Time) jobstore.Event {
		return jobstore.Event{
			Kind:    jobstore.EventWatchRegistered,
			TS:      ts,
			WatchID: id,
			Watch: &jobstore.WatchEvent{
				Generation:       "wg_1",
				OwnerSessionID:   "root",
				VisibleSessionID: "root",
				Target:           "job_1",
				ConfigHash:       "hash",
				Config:           &jobstore.WatchConfigSnapshot{ReceiverSessionID: receiver},
			},
		}
	}
	clearWatch := func(id string, ts time.Time) jobstore.Event {
		return jobstore.Event{
			Kind:    jobstore.EventWatchCleared,
			TS:      ts,
			WatchID: id,
			Watch:   &jobstore.WatchEvent{Generation: "wg_1", EndReason: "cleared"},
		}
	}
	active := func(receiver string) []jobstore.Event {
		return []jobstore.Event{register("watch", receiver, at)}
	}
	ended := func(receiver string) []jobstore.Event {
		return []jobstore.Event{register("watch", receiver, at), clearWatch("watch", at.Add(time.Second))}
	}
	evictedEnded := func() []jobstore.Event {
		events := ended("")
		for i := range retainedEnded {
			id := fmt.Sprintf("watch_%02d", i)
			ts := at.Add(time.Duration(i+2) * time.Second)
			events = append(events, register(id, "", ts), clearWatch(id, ts.Add(500*time.Millisecond)))
		}
		return events
	}
	for _, tc := range []struct {
		name          string
		events        []jobstore.Event
		owners        []string
		wantSelected  bool
		wantCompleted bool
		wantReceiver  string
	}{
		{
			name:         "active watch falls back to owner receiver",
			events:       active(""),
			owners:       []string{"root"},
			wantSelected: true,
			wantReceiver: "root",
		},
		{
			name:         "active watch with explicit scoped receiver",
			events:       active("child"),
			owners:       []string{"root", "child"},
			wantSelected: true,
			wantReceiver: "child",
		},
		{
			name:         "active watch outside receiver scope",
			events:       active("other"),
			owners:       []string{"root"},
			wantReceiver: "",
		},
		{
			name:         "active watch outside owner scope",
			events:       active(""),
			owners:       []string{"child"},
			wantReceiver: "",
		},
		{
			name:         "active watch remains active despite retained ended entry",
			events:       []jobstore.Event{register("watch", "", at), clearWatch("watch", at.Add(time.Second)), register("watch", "", at.Add(2*time.Second))},
			owners:       []string{"root"},
			wantSelected: true,
			wantReceiver: "root",
		},
		{
			name:          "recorded ended watch counts completed",
			events:        ended(""),
			owners:        []string{"root"},
			wantSelected:  true,
			wantCompleted: true,
			wantReceiver:  "root",
		},
		{
			name:          "recorded ended watch with scoped receiver counts completed",
			events:        ended("child"),
			owners:        []string{"root", "child"},
			wantSelected:  true,
			wantCompleted: true,
			wantReceiver:  "child",
		},
		{
			name:         "recorded ended watch outside receiver scope",
			events:       ended("other"),
			owners:       []string{"root"},
			wantReceiver: "",
		},
		{
			name:         "inactive watch missing from retained ended history",
			events:       evictedEnded(),
			owners:       []string{"root"},
			wantReceiver: "",
		},
		{
			name:         "missing watch record",
			owners:       []string{"root"},
			wantReceiver: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			index := summaryJobIndex(1, "root")
			source := index.Jobs["root"]
			source.Pending = append([]jobstore.Event(nil), tc.events...)
			source.pendingEnds = make([]int64, len(tc.events))
			for i := range source.pendingEnds {
				source.pendingEnds[i] = int64(i + 1)
			}
			source.pendingComplete = true
			budget := len(tc.events)
			if _, err := source.Fold(t.Context(), "root", 1, &budget, true, retainedEnded); err != nil {
				t.Fatal(err)
			}
			owners := summaryOwners(tc.owners...)

			selected, completed := source.SummarizeWatch("watch", source.Watches["watch"], "root", owners)
			if selected != tc.wantSelected || completed != tc.wantCompleted {
				t.Fatalf("SummarizeWatch = (%t, %t), want (%t, %t)", selected, completed, tc.wantSelected, tc.wantCompleted)
			}
			walk := &Walk{cutoffs: map[string]int64{"root": int64(len(tc.events) + 1)}, Owners: []string{"root"}}
			index.StartRows(walk, true)
			key := CreationKey(at, "watch")
			key.SourceSessionID = "root"
			record, receiver := walk.Watch(source, "root", key, owners)
			if (record != nil) != tc.wantSelected || receiver != tc.wantReceiver {
				t.Fatalf("Walk.Watch = (%v, %q), want selected %t receiver %q", record, receiver, tc.wantSelected, tc.wantReceiver)
			}
		})
	}
}
