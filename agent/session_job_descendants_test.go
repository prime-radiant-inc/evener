package agent

import (
	"errors"
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
)

// adoptDescendant tracks child as a live direct subagent of parent.
func adoptDescendant(parent, child *Session) {
	parent.subagents.track(&subagent{id: child.ID(), sess: child, status: SubagentRunning})
}

// journalJob appends a start record for jobID to jm's store, owned by owner and
// parented to parentJobID.
func journalJob(t *testing.T, jm *jobManager, jobID, ownerSessionID, parentJobID string, at time.Time) {
	t.Helper()
	if err := jm.store.Append(jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: at, JobID: jobID, Type: jobstore.JobShell,
		OwnerSessionID: ownerSessionID, VisibleToSession: jm.sessionID, ParentJobID: parentJobID, StartedAt: &at,
	}); err != nil {
		t.Fatal(err)
	}
}

// runLiveJob puts jobID in jm's running set with a signal counter.
func runLiveJob(jm *jobManager, jobID, parentJobID string) *int {
	signals := new(int)
	jm.running[jobID] = &runningJob{
		rec:            &jobstore.JobRecord{JobID: jobID, Type: jobstore.JobShell, Status: jobstore.StatusRunning, ParentJobID: parentJobID},
		done:           make(chan struct{}),
		signal:         func() { *signals++ },
		durableStarted: true,
	}
	return signals
}

func listedJobIDs(jobs []jobListEntry) []string {
	var ids []string
	for _, job := range jobs {
		ids = append(ids, job.JobID)
	}
	return ids
}

// The descendant walk orders every store's jobs newest first, pages the merged
// list, and reports the full count and each job's depth.
func TestWalkDescendantJobsOrdersAndPagesAcrossTheTree(t *testing.T) {
	t.Parallel()
	root := newSession(t)
	child := newSession(t)
	adoptDescendant(root, child)
	t0 := agenttest.ClockStart()
	journalJob(t, root.jobManager, "root_old", root.ID(), "", t0)
	journalJob(t, root.jobManager, "root_new", root.ID(), "", t0.Add(time.Second))
	journalJob(t, child.jobManager, "child_newest", child.ID(), "", t0.Add(2*time.Second))

	for _, tc := range []struct {
		name   string
		filter jobview.Filter
		want   []string
	}{
		{name: "all", want: []string{"child_newest", "root_new", "root_old"}},
		{name: "limit", filter: jobview.Filter{Limit: 2}, want: []string{"child_newest", "root_new"}},
		{name: "offset_and_limit", filter: jobview.Filter{Offset: 1, Limit: 1}, want: []string{"root_new"}},
		{name: "offset_past_end", filter: jobview.Filter{Offset: 9}, want: nil},
	} {
		jobs, total, err := root.walkDescendantJobs(tc.filter)
		if err != nil || total != 3 || !slices.Equal(listedJobIDs(jobs), tc.want) {
			t.Fatalf("%s: walk = %v of %d, %v; want %v of 3", tc.name, listedJobIDs(jobs), total, err, tc.want)
		}
	}
	jobs, _, err := root.walkDescendantJobs(jobview.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if jobs[0].Depth != 1 || jobs[0].OwnerSessionID != child.ID() || jobs[1].Depth != 0 {
		t.Fatalf("walk rows = %+v, want the child's job at depth 1 and the caller's at depth 0", jobs)
	}
}

// A job both the caller and a live child hold shows once, as the child's own
// record at the child's depth, not as the caller's forwarded copy.
func TestWalkDescendantJobsPrefersTheOwnersRecordOverForwardedCopy(t *testing.T) {
	t.Parallel()
	root := newSession(t)
	child := newSession(t)
	adoptDescendant(root, child)
	journalJob(t, root.jobManager, "shared", child.ID(), "parent_job", agenttest.ClockStart())
	journalJob(t, child.jobManager, "shared", child.ID(), "parent_job", agenttest.ClockStart())

	jobs, total, err := root.walkDescendantJobs(jobview.Filter{})
	if err != nil || total != 1 || len(jobs) != 1 || jobs[0].Depth != 1 || jobs[0].OwnerSessionID != child.ID() {
		t.Fatalf("walk = %+v of %d, %v; want one row at depth 1 owned by the child", jobs, total, err)
	}
}

// A job forwarded into every ancestor's journal shows once, as the owner's own
// record at the owner's depth, whichever ancestor is read first.
func TestWalkDescendantJobsKeepsOneRowForAJobForwardedThroughSeveralLevels(t *testing.T) {
	t.Parallel()
	root := newSession(t)
	child := newSession(t)
	grandchild := newSession(t)
	adoptDescendant(root, child)
	adoptDescendant(child, grandchild)
	for _, jm := range []*jobManager{root.jobManager, child.jobManager, grandchild.jobManager} {
		journalJob(t, jm, "deep", grandchild.ID(), "delegate_job", agenttest.ClockStart())
	}

	jobs, total, err := root.walkDescendantJobs(jobview.Filter{})
	if err != nil || total != 1 || len(jobs) != 1 || jobs[0].Depth != 2 || jobs[0].OwnerSessionID != grandchild.ID() {
		t.Fatalf("walk = %+v of %d, %v; want one row at depth 2 owned by the grandchild", jobs, total, err)
	}
}

// A caller with no job manager cannot list at all.
func TestWalkDescendantJobsRefusesASessionWithoutAJobManager(t *testing.T) {
	t.Parallel()
	if jobs, _, err := (&Session{}).walkDescendantJobs(jobview.Filter{}); err == nil || jobs != nil {
		t.Fatalf("walk without a job manager = %v, %v; want an error and no rows", jobs, err)
	}
}

// The caller's own store failing is an error, not an empty list. A descendant
// that cannot be read, is closed, or has no job manager is skipped while the
// rest of the tree is still listed, and a dead descendant's forwarded copy in
// the caller's store survives.
func TestWalkDescendantJobsSurfacesOwnStoreFaultAndSkipsUnreadableDescendants(t *testing.T) {
	t.Parallel()
	root := newSession(t)
	journalJob(t, root.jobManager, "root_job", root.ID(), "", agenttest.ClockStart())

	unreadable := newSession(t)
	adoptDescendant(root, unreadable)
	journalJob(t, unreadable.jobManager, "unreadable_job", unreadable.ID(), "", agenttest.ClockStart())
	if err := unreadable.jobManager.closeStoreOnly(); err != nil {
		t.Fatal(err)
	}
	closed := newSession(t)
	root.subagents.track(&subagent{id: closed.ID(), sess: closed, closed: true})
	journalJob(t, closed.jobManager, "closed_job", closed.ID(), "", agenttest.ClockStart())
	root.subagents.track(&subagent{id: "bare", sess: &Session{}})
	t.Cleanup(func() {
		// A session with no runtime cannot be torn down with the tree.
		root.subagents.mu.Lock()
		root.subagents.children.Remove("bare")
		root.subagents.mu.Unlock()
	})
	journalJob(t, root.jobManager, "dead_descendant_copy", "gone_session", "parent_job", agenttest.ClockStart().Add(-time.Second))

	jobs, total, err := root.walkDescendantJobs(jobview.Filter{})
	if err != nil || total != 2 || !slices.Equal(listedJobIDs(jobs), []string{"root_job", "dead_descendant_copy"}) {
		t.Fatalf("walk = %v of %d, %v; want the caller's job and the dead descendant's forwarded copy", listedJobIDs(jobs), total, err)
	}

	if err := root.jobManager.closeStoreOnly(); err != nil {
		t.Fatal(err)
	}
	if jobs, _, err := root.walkDescendantJobs(jobview.Filter{}); !errors.Is(err, jobstore.ErrStoreClosed) || jobs != nil {
		t.Fatalf("walk with the caller's store closed = %v, %v; want ErrStoreClosed and no rows", jobs, err)
	}
}

// A job owned two levels down is found through the live tree, with its owner
// and the owner's direct parent; a job nowhere in the tree is not.
func TestResolveDescendantJobOwnerFindsTheOwnerAtAnyDepth(t *testing.T) {
	t.Parallel()
	root := newSession(t)
	child := newSession(t)
	grandchild := newSession(t)
	adoptDescendant(root, child)
	adoptDescendant(child, grandchild)
	journalJob(t, child.jobManager, "deep", grandchild.ID(), "delegate_job", agenttest.ClockStart())
	journalJob(t, grandchild.jobManager, "deep", grandchild.ID(), "delegate_job", agenttest.ClockStart())

	jm, owner, parent, rec, ok := root.resolveDescendantJobOwner("deep")
	if !ok || jm != grandchild.jobManager || owner != grandchild || parent != child || rec == nil || rec.OwnerSessionID != grandchild.ID() {
		t.Fatalf("resolve = (%p, %p, %p, %+v, %v), want the grandchild as owner under the child", jm, owner, parent, rec, ok)
	}
	if _, _, _, _, ok := root.resolveDescendantJobOwner("not-in-tree"); ok {
		t.Fatal("resolved an owner for a job that is nowhere in the tree")
	}

	greatGrandchild := newSession(t)
	adoptDescendant(grandchild, greatGrandchild)
	journalJob(t, grandchild.jobManager, "deeper", greatGrandchild.ID(), "delegate_job", agenttest.ClockStart())
	journalJob(t, greatGrandchild.jobManager, "deeper", greatGrandchild.ID(), "delegate_job", agenttest.ClockStart())
	jm, owner, parent, _, ok = root.resolveDescendantJobOwner("deeper")
	if !ok || jm != greatGrandchild.jobManager || owner != greatGrandchild || parent != grandchild {
		t.Fatalf("resolve three levels down = (%p, %p, %p, %v), want the great-grandchild as owner under the grandchild", jm, owner, parent, ok)
	}
}

// A job owned below a direct child cannot be stopped by the caller, and nothing
// is signalled; the caller's direct child can still stop it.
func TestStopNestedOrLocalRefusesNonDirectDescendantJob(t *testing.T) {
	t.Parallel()
	root := newSession(t)
	child := newSession(t)
	grandchild := newSession(t)
	adoptDescendant(root, child)
	adoptDescendant(child, grandchild)
	journalJob(t, child.jobManager, "deep", grandchild.ID(), "delegate_job", agenttest.ClockStart())
	journalJob(t, grandchild.jobManager, "deep", grandchild.ID(), "delegate_job", agenttest.ClockStart())
	signals := runLiveJob(grandchild.jobManager, "deep", "delegate_job")

	if rec, err := root.stopNestedOrLocal("deep"); err == nil {
		t.Fatalf("root stopped a job two levels down: %+v", rec)
	}
	if *signals != 0 {
		t.Fatalf("refused stop still signalled the job %d times", *signals)
	}
	if err := root.notControllableDescendantError("deep"); err == nil {
		t.Fatal("no refusal guidance for a job below a direct child")
	}
	if err := root.notControllableDescendantError("not-in-tree"); err != nil {
		t.Fatalf("refusal guidance for a job outside the tree: %v", err)
	}

	rec, err := child.stopNestedOrLocal("deep")
	if err != nil || rec.Status != jobstore.StatusCancelled || *signals != 1 {
		t.Fatalf("direct parent stop = (%+v, %v) after %d signals, want cancelled after 1", rec, err, *signals)
	}
}

// Stopping a job whose owner runtime is gone reports the job's recorded outcome
// if it already finished, and is refused, signalling nothing, if it was running.
func TestStopNestedOrLocalWithOwnerRuntimeGone(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	journalJob(t, s.jobManager, "finished_elsewhere", "gone_session", "parent_job", agenttest.ClockStart())
	ended := agenttest.ClockStart()
	if err := s.jobManager.store.Append(jobstore.Event{Kind: jobstore.EventJobFinished, TS: ended, JobID: "finished_elsewhere", Status: jobstore.StatusCompleted, EndedAt: &ended, TerminalGen: "tg"}); err != nil {
		t.Fatal(err)
	}
	journalJob(t, s.jobManager, "running_elsewhere", "gone_session", "parent_job", agenttest.ClockStart())

	rec, err := s.stopNestedOrLocal("finished_elsewhere")
	if err != nil || rec.Status != jobstore.StatusCompleted {
		t.Fatalf("stop of a finished job = (%+v, %v), want its completed record", rec, err)
	}
	if rec, err := s.stopNestedOrLocal("running_elsewhere"); err == nil {
		t.Fatalf("stopped a job whose owner runtime is gone: %+v", rec)
	}
}

// Stopping a parent shell's children stops the ones a live session owns, reports
// the ones it cannot reach, and leaves finished children and other parents'
// children alone.
func TestStopChildrenStopsReachableChildrenAndReportsTheRest(t *testing.T) {
	t.Parallel()
	root := newSession(t)
	child := newSession(t)
	adoptDescendant(root, child)
	const parent = "parent_shell"
	at := agenttest.ClockStart()

	journalJob(t, root.jobManager, "reachable", child.ID(), parent, at)
	journalJob(t, child.jobManager, "reachable", child.ID(), parent, at)
	reachableSignals := runLiveJob(child.jobManager, "reachable", parent)
	journalJob(t, root.jobManager, "orphaned", "gone_session", parent, at)
	journalJob(t, root.jobManager, "other_parent", root.ID(), "other_shell", at)
	otherSignals := runLiveJob(root.jobManager, "other_parent", "other_shell")
	journalJob(t, root.jobManager, "already_done", root.ID(), parent, at)
	if err := root.jobManager.store.Append(jobstore.Event{Kind: jobstore.EventJobFinished, TS: at, JobID: "already_done", Status: jobstore.StatusCompleted, EndedAt: &at, TerminalGen: "tg"}); err != nil {
		t.Fatal(err)
	}

	stopped, err := root.stopChildren(parent)
	if err == nil {
		t.Fatal("stopChildren hid the child it could not reach")
	}
	if len(stopped) != 1 || stopped[0].JobID != "reachable" || stopped[0].Status != jobstore.StatusCancelled {
		t.Fatalf("stopped = %+v, want only the reachable child, cancelled", stopped)
	}
	if *reachableSignals != 1 || *otherSignals != 0 {
		t.Fatalf("signals reachable=%d other_parent=%d, want 1 and 0", *reachableSignals, *otherSignals)
	}
	if rec, err := root.jobManager.loadStoredJob("already_done"); err != nil || rec == nil || rec.Status != jobstore.StatusCompleted {
		t.Fatalf("finished child = %+v, %v, want it left completed", rec, err)
	}

	if err := root.jobManager.closeStoreOnly(); err != nil {
		t.Fatal(err)
	}
	if stopped, err := root.stopChildren(parent); !errors.Is(err, jobstore.ErrStoreClosed) || stopped != nil {
		t.Fatalf("stopChildren on a closed store = (%v, %v), want ErrStoreClosed", stopped, err)
	}
}

// Stopping a parent's children with none recorded reports an empty result.
// With two live local children of the parent, both are cancelled and signalled,
// and the exact result records carry the parent's reason and job id.
func TestCovStopChildren(t *testing.T) {
	t.Parallel()
	s := newSession(t)

	stopped, err := s.stopChildren("parent_nonexistent")
	if err != nil {
		t.Fatalf("stopChildren with no children: %v", err)
	}
	if stopped != nil {
		t.Fatalf("no children should yield nil, got %+v", stopped)
	}

	const parent = "parent_job_1"
	at := agenttest.ClockStart()
	journalJob(t, s.jobManager, "child_1", s.ID(), parent, at)
	child1Signals := runLiveJob(s.jobManager, "child_1", parent)
	journalJob(t, s.jobManager, "child_2", s.ID(), parent, at)
	child2Signals := runLiveJob(s.jobManager, "child_2", parent)

	stopped, err = s.stopChildren(parent)
	if err != nil {
		t.Fatalf("stopChildren: %v", err)
	}
	if len(stopped) != 2 {
		t.Fatalf("want 2 stopped, got %d", len(stopped))
	}
	stoppedByID := make(map[string]*jobstore.JobRecord, len(stopped))
	for _, rec := range stopped {
		stoppedByID[rec.JobID] = rec
	}
	for _, id := range []string{"child_1", "child_2"} {
		got := stoppedByID[id]
		if got == nil || got.Status != jobstore.StatusCancelled || got.Reason != "stopped_by_parent" || got.ParentJobID != parent {
			t.Fatalf("stopped child %s = %+v, want parent-cancelled child of %s", id, got, parent)
		}
	}
	if *child1Signals != 1 || *child2Signals != 1 {
		t.Fatalf("signals child_1=%d child_2=%d, want 1 each", *child1Signals, *child2Signals)
	}
}

// Stopping a parent's children with no job manager reports an error and no
// stopped records.
func TestCovStopChildren_NoJobManager(t *testing.T) {
	t.Parallel()
	s := &Session{}
	stopped, err := s.stopChildren("parent_1")
	if err == nil {
		t.Fatal("nil job manager should return error")
	}
	if stopped != nil {
		t.Fatal("nil job manager should return nil stopped")
	}
}

// A job record in the caller's journal routes to a child's job manager only
// when that child is live, still owns the job, and (for a delegate's job) is
// that delegate; every other case falls back to the record alone.
func TestOwnerJobManagerForRoutesOnlyToTheLiveOwningChild(t *testing.T) {
	t.Parallel()
	root := newSession(t)
	live := newSession(t)
	adoptDescendant(root, live)
	live.owningDelegateID = "dlg_live"
	closed := newSession(t)
	root.subagents.track(&subagent{id: closed.ID(), sess: closed, closed: true})
	storeClosed := newSession(t)
	adoptDescendant(root, storeClosed)

	at := agenttest.ClockStart()
	journal := func(jobID, owner, parentJob, parentDelegate string) {
		t.Helper()
		if err := root.jobManager.store.Append(jobstore.Event{
			Kind: jobstore.EventJobStarted, TS: at, JobID: jobID, Type: jobstore.JobShell,
			OwnerSessionID: owner, VisibleToSession: root.ID(), ParentJobID: parentJob, ParentDelegateID: parentDelegate, StartedAt: &at,
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, child := range []*Session{live, closed, storeClosed} {
		journalJob(t, child.jobManager, "job_"+child.ID(), child.ID(), "parent_job", at)
		journal("job_"+child.ID(), child.ID(), "parent_job", "")
	}
	if err := storeClosed.jobManager.closeStoreOnly(); err != nil {
		t.Fatal(err)
	}
	journal("job_own", root.ID(), "parent_job", "")
	journal("job_unparented", live.ID(), "", "")
	journal("job_ownerless", "", "parent_job", "")
	journal("job_stranger", "stranger_session", "parent_job", "")
	journalJob(t, live.jobManager, "job_delegate_match", live.ID(), "", at)
	journal("job_delegate_match", live.ID(), "", "dlg_live")
	journalJob(t, live.jobManager, "job_delegate_mismatch", live.ID(), "", at)
	journal("job_delegate_mismatch", live.ID(), "", "dlg_other")

	for _, tc := range []struct {
		jobID     string
		wantOwner *jobManager
		wantRec   bool
	}{
		{jobID: "job_" + live.ID(), wantOwner: live.jobManager, wantRec: true},
		{jobID: "job_delegate_match", wantOwner: live.jobManager, wantRec: true},
		{jobID: "job_delegate_mismatch", wantRec: true},
		{jobID: "job_" + closed.ID(), wantRec: true},
		{jobID: "job_" + storeClosed.ID(), wantRec: true},
		{jobID: "job_own", wantRec: true},
		{jobID: "job_unparented", wantRec: true},
		{jobID: "job_ownerless", wantRec: true},
		{jobID: "job_stranger", wantRec: true},
		{jobID: "job_unknown"},
	} {
		owner, rec := root.ownerJobManagerFor(tc.jobID)
		if owner != tc.wantOwner || (rec != nil) != tc.wantRec {
			t.Fatalf("%s: ownerJobManagerFor = (%p, %v), want owner %p and record %v", tc.jobID, owner, rec != nil, tc.wantOwner, tc.wantRec)
		}
	}

	if err := root.jobManager.closeStoreOnly(); err != nil {
		t.Fatal(err)
	}
	if owner, rec := root.ownerJobManagerFor("job_" + live.ID()); owner != nil || rec != nil {
		t.Fatalf("closed caller store: ownerJobManagerFor = (%p, %v), want nil nil", owner, rec != nil)
	}
}

func TestStopDelegateSubtreeReachesThroughIdleChild(t *testing.T) {
	t.Parallel()
	root, child, grandchild := newSession(t), newSession(t), newSession(t)
	adoptDescendant(root, child)
	adoptDescendant(child, grandchild)
	jobID, release := startControlledBackgroundShell(t, grandchild, "printf running")
	stopped, receipts, err := root.stopDelegateSubtreeWithReceipts(child)
	if err != nil {
		t.Fatal(err)
	}
	if len(stopped) != 1 || stopped[0].JobID != jobID || stopped[0].Status != jobstore.StatusCancelled || len(receipts) != 1 {
		t.Fatalf("stopped = %+v receipts = %d, want the grandchild job %s", stopped, len(receipts), jobID)
	}
	release()
	if err := receipts[0].wait(); err != nil {
		t.Fatalf("waiting for the grandchild stop: %v", err)
	}
}

// A job a direct child owns, that the caller's own journal does not hold, is
// not the caller's to stop: the stop is refused and nothing is signalled.
func TestStopNestedOrLocalRefusesDirectChildJobMissingFromCallerJournal(t *testing.T) {
	t.Parallel()
	root := newSession(t)
	child := newSession(t)
	adoptDescendant(root, child)
	journalJob(t, child.jobManager, "child_only", child.ID(), "delegate_job", agenttest.ClockStart())
	signals := runLiveJob(child.jobManager, "child_only", "delegate_job")

	if rec, err := root.stopNestedOrLocal("child_only"); err == nil {
		t.Fatalf("stopped a job the caller's journal does not hold: %+v", rec)
	}
	if *signals != 0 {
		t.Fatalf("refused stop still signalled the job %d times", *signals)
	}
}

// An owner's record replaces a forwarded copy; a forwarded copy never replaces
// an owner's record; between records of equal authority the one already merged
// stays.
func TestKeepIncomingDescendantRowDecision(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                                   string
		seen, existingIsOwner, incomingIsOwner bool
		want                                   bool
	}{
		{name: "first_sight", want: true},
		{name: "owner_replaces_forwarded_copy", seen: true, incomingIsOwner: true, want: true},
		{name: "forwarded_copy_keeps_owner", seen: true, existingIsOwner: true},
		{name: "second_owner_record_keeps_first", seen: true, existingIsOwner: true, incomingIsOwner: true},
		{name: "second_forwarded_copy_keeps_first", seen: true},
	} {
		if got := keepIncomingDescendantRow(tc.seen, tc.existingIsOwner, tc.incomingIsOwner); got != tc.want {
			t.Errorf("%s: keepIncomingDescendantRow = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A job whose owner is gone survives only as forwarded copies; the walk shows
// the copy from the shallowest store once.
func TestWalkDescendantJobsShowsAGoneOwnersJobOnceAtTheShallowestCopy(t *testing.T) {
	t.Parallel()
	root := newSession(t)
	child := newSession(t)
	adoptDescendant(root, child)
	journalJob(t, root.jobManager, "orphan", "gone_session", "delegate_job", agenttest.ClockStart())
	journalJob(t, child.jobManager, "orphan", "gone_session", "delegate_job", agenttest.ClockStart())

	jobs, total, err := root.walkDescendantJobs(jobview.Filter{})
	if err != nil || total != 1 || len(jobs) != 1 || jobs[0].Depth != 0 {
		t.Fatalf("walk = %+v of %d, %v; want one row at depth 0", jobs, total, err)
	}
}

// A job below a direct child that the caller's own journal also holds as a
// forwarded copy is not the caller's to stop either, whether or not the direct
// child is a delegate, and a finished one reports its recorded outcome.
func TestStopNestedOrLocalRefusesForwardedCopyOfDeeperJob(t *testing.T) {
	t.Parallel()
	for name, delegateID := range map[string]string{"plain_child": "", "delegate_child": "dlg_child"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := newSession(t)
			child := newSession(t)
			grandchild := newSession(t)
			adoptDescendant(root, child)
			adoptDescendant(child, grandchild)
			child.owningDelegateID = delegateID
			for _, jm := range []*jobManager{root.jobManager, child.jobManager, grandchild.jobManager} {
				journalJob(t, jm, "deep", grandchild.ID(), "delegate_job", agenttest.ClockStart())
			}
			signals := runLiveJob(grandchild.jobManager, "deep", "delegate_job")

			if rec, err := root.stopNestedOrLocal("deep"); err == nil {
				t.Fatalf("root stopped a job two levels down: %+v", rec)
			}
			if *signals != 0 {
				t.Fatalf("refused stop still signalled the job %d times", *signals)
			}
		})
	}
}
