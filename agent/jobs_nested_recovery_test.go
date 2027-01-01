package agent

import (
	"testing"

	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
)

// forwardingChild returns a child job manager whose forwarded events land in
// the returned parent job manager's journal.
func forwardingChild(t *testing.T) (parent, child *jobManager) {
	t.Helper()
	parent = newTestJM(t)
	child = newTestJM(t)
	child.parentJobID = "parent-job"
	child.forward = parent.forwardEvent
	return parent, child
}

// finishChildJob appends a started+finished pair for a background shell job to
// the child's own journal.
func finishChildJob(t *testing.T, child *jobManager, jobID, gen string) {
	t.Helper()
	started := child.now()
	ended := child.now()
	code := 0
	for _, e := range []jobstore.Event{
		{Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell, Command: "true", Background: true,
			OwnerSessionID: child.sessionID, VisibleToSession: child.sessionID, ParentJobID: "parent-job", StartedAt: &started},
		{Kind: jobstore.EventJobFinished, TS: ended, JobID: jobID, Status: jobstore.StatusCompleted, ExitCode: &code, EndedAt: &ended, TerminalGen: gen},
	} {
		if err := child.store.Append(e); err != nil {
			t.Fatalf("append %s for %s: %v", e.Kind, jobID, err)
		}
	}
}

func countParentEvents(t *testing.T, parent *jobManager, kind jobstore.EventKind, jobID, gen string) int {
	t.Helper()
	events, err := parent.store.LoadEvents()
	if err != nil {
		t.Fatalf("load parent events: %v", err)
	}
	n := 0
	for _, e := range events {
		if e.Kind == kind && e.JobID == jobID && (gen == "" || e.TerminalGen == gen) {
			n++
		}
	}
	return n
}

func TestChildRestoreDoesNotReforwardDeliveredTerminalJobs(t *testing.T) {
	parent, child := forwardingChild(t)
	finishChildJob(t, child, "job-a", "gen-a")
	finishChildJob(t, child, "job-b", "gen-b")

	for range 3 {
		if err := child.recoverForwardedTerminalEvents(); err != nil {
			t.Fatalf("recover forwarded terminal events: %v", err)
		}
	}

	for jobID, gen := range map[string]string{"job-a": "gen-a", "job-b": "gen-b"} {
		if got := countParentEvents(t, parent, jobstore.EventJobStarted, jobID, ""); got != 1 {
			t.Errorf("%s: parent job_started count = %d, want 1", jobID, got)
		}
		if got := countParentEvents(t, parent, jobstore.EventJobFinished, jobID, gen); got != 1 {
			t.Errorf("%s: parent job_finished count = %d, want 1", jobID, got)
		}
	}
	recs, err := parent.store.Load()
	if err != nil {
		t.Fatalf("load parent records: %v", err)
	}
	if rec := recs["job-a"]; rec == nil || !rec.Background || rec.TerminalGen != "gen-a" {
		t.Fatalf("parent record for job-a = %+v, want background with terminal generation", rec)
	}
}

func TestChildRestoreForwardsSecondGenerationFromAnotherJournalOnce(t *testing.T) {
	parent, child := forwardingChild(t)
	finishChildJob(t, child, "job-a", "gen-1")
	if err := child.recoverForwardedTerminalEvents(); err != nil {
		t.Fatalf("first recovery: %v", err)
	}

	// The child later settles the same job under a new generation.
	child2 := newTestJM(t)
	child2.parentJobID = "parent-job"
	child2.forward = parent.forwardEvent
	finishChildJob(t, child2, "job-a", "gen-2")
	for range 2 {
		if err := child2.recoverForwardedTerminalEvents(); err != nil {
			t.Fatalf("second recovery: %v", err)
		}
	}

	for _, gen := range []string{"gen-1", "gen-2"} {
		if got := countParentEvents(t, parent, jobstore.EventJobFinished, "job-a", gen); got != 1 {
			t.Errorf("parent job_finished count for %s = %d, want 1", gen, got)
		}
	}
}

func TestChildRestoreRecoversTerminalJobParentLacks(t *testing.T) {
	parent, child := forwardingChild(t)
	finishChildJob(t, child, "job-a", "gen-a")
	finishChildJob(t, child, "job-b", "gen-b")

	// The parent saw job-a start but crashed before it recorded the finish.
	started := child.now()
	if err := parent.store.Append(jobstore.Event{Kind: jobstore.EventJobStarted, TS: started, JobID: "job-a", Type: jobstore.JobShell,
		OwnerSessionID: child.sessionID, ParentJobID: "parent-job", StartedAt: &started}); err != nil {
		t.Fatalf("seed parent: %v", err)
	}

	if err := child.recoverForwardedTerminalEvents(); err != nil {
		t.Fatalf("recover forwarded terminal events: %v", err)
	}

	for jobID, gen := range map[string]string{"job-a": "gen-a", "job-b": "gen-b"} {
		if got := countParentEvents(t, parent, jobstore.EventJobStarted, jobID, ""); got != 1 {
			t.Errorf("%s: parent job_started count = %d, want 1", jobID, got)
		}
		if got := countParentEvents(t, parent, jobstore.EventJobFinished, jobID, gen); got != 1 {
			t.Errorf("%s: parent job_finished count = %d, want 1", jobID, got)
		}
	}
}

func TestChildRestoreDoesNotReforwardPendingNotification(t *testing.T) {
	parent, child := forwardingChild(t)
	finishChildJob(t, child, "job-a", "gen-a")
	finishChildJob(t, child, "job-unarmed", "gen-unarmed")
	journalJobRecord(t, child, "job-running", child.sessionID, child.parentJobID, jobstore.StatusRunning, "", "")
	if err := child.store.Append(jobstore.Event{Kind: jobstore.EventJobNotificationPending, TS: child.now(), JobID: "job-a", TerminalGen: "gen-a"}); err != nil {
		t.Fatalf("append pending: %v", err)
	}

	for range 3 {
		if err := child.recoverForwardedTerminalEvents(); err != nil {
			t.Fatalf("recover terminal events: %v", err)
		}
		if err := child.recoverForwardedPendingNotifications(); err != nil {
			t.Fatalf("recover pending notifications: %v", err)
		}
	}

	events, err := parent.store.LoadEvents()
	if err != nil {
		t.Fatal(err)
	}
	var pending []jobstore.Event
	for _, e := range events {
		if e.Kind == jobstore.EventJobNotificationPending {
			pending = append(pending, e)
		}
	}
	if len(pending) != 1 || pending[0].JobID != "job-a" || pending[0].TerminalGen != "gen-a" {
		t.Fatalf("forwarded %+v, want only the pending notice for job-a once", pending)
	}
}

// TestCovOwnerJobManagerFor_NilSession covers ownerJobManagerFor nil guards.
func TestCovOwnerJobManagerFor_NilSession(t *testing.T) {
	t.Parallel()
	var s *Session
	jm, rec := s.ownerJobManagerFor("job1")
	if jm != nil || rec != nil {
		t.Fatalf("nil session: jm=%v, rec=%v", jm, rec)
	}
}

// TestCovNotControllableDescendantError_NilSession covers the nil-session path.
func TestCovNotControllableDescendantError_NilSession(t *testing.T) {
	t.Parallel()
	var s *Session
	if err := s.notControllableDescendantError("job1"); err != nil {
		t.Fatalf("nil session should return nil, got %v", err)
	}
}

// TestCovStopNestedOrLocal_NilSession covers stopNestedOrLocal nil guard.
func TestCovStopNestedOrLocal_NilSession(t *testing.T) {
	t.Parallel()
	var s *Session
	_, err := s.stopNestedOrLocal("job1")
	if err == nil {
		t.Fatal("nil session should return error")
	}
}

// TestCovLiveSubagentSession covers liveSubagentSession.
func TestCovLiveSubagentSession(t *testing.T) {
	t.Parallel()
	// nil manager — nil.
	if liveSubagentSession(nil, "child_1") != nil {
		t.Fatal("nil manager should return nil")
	}

	// Non-existent child — nil.
	mgr := newSubagentManager(nil)
	if liveSubagentSession(mgr, "nonexistent") != nil {
		t.Fatal("non-existent child should return nil")
	}
}

// TestCovForwardEvent covers forwardEvent.
func TestCovForwardEvent(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// Simple event append — should succeed.
	e := jobstore.Event{
		Kind:           jobstore.EventJobStarted,
		TS:             jm.now(),
		JobID:          "job_test",
		Type:           jobstore.JobShell,
		OwnerSessionID: "child_session",
		Description:    "forwarded shell",
	}
	if err := jm.forwardEvent(e); err != nil {
		t.Fatalf("forwardEvent: %v", err)
	}
	forwarded, err := jm.loadStoredJob("job_test")
	if err != nil {
		t.Fatalf("load forwarded start: %v", err)
	}
	if forwarded == nil || forwarded.VisibleToSession != jm.sessionID || forwarded.OwnerSessionID != "child_session" || forwarded.Type != jobstore.JobShell || forwarded.Description != "forwarded shell" {
		t.Fatalf("forwarded start record = %+v", forwarded)
	}

	// NotificationPending event with nil enqueue — should append and not enqueue.
	jm.enqueue = nil
	if err := jm.forwardEvent(jobstore.Event{
		Kind:           jobstore.EventJobStarted,
		TS:             jm.now(),
		JobID:          "job_pending",
		Type:           jobstore.JobShell,
		OwnerSessionID: "child_session_2",
		Description:    "pending shell",
	}); err != nil {
		t.Fatalf("forward pending start: %v", err)
	}
	if err := jm.appendEvent(jobstore.Event{
		Kind:        jobstore.EventJobFinished,
		TS:          jm.now(),
		JobID:       "job_pending",
		Status:      jobstore.StatusCompleted,
		TerminalGen: "gen_1",
	}); err != nil {
		t.Fatalf("finish pending job: %v", err)
	}
	e2 := jobstore.Event{
		Kind:        jobstore.EventJobNotificationPending,
		TS:          jm.now(),
		JobID:       "job_pending",
		TerminalGen: "gen_1",
	}
	if err := jm.forwardEvent(e2); err != nil {
		t.Fatalf("forwardEvent pending: %v", err)
	}
	pendingRec, err := jm.loadStoredJob("job_pending")
	if err != nil {
		t.Fatalf("load forwarded pending event: %v", err)
	}
	if rec := pendingRec; rec == nil || rec.VisibleToSession != jm.sessionID || rec.TerminalGen != "gen_1" || rec.NotifyState != jobstore.NotifyPending {
		t.Fatalf("forwarded pending record = %+v", rec)
	}

	// A forwarded descendant-owned notification is persisted for parent
	// visibility but must never be enqueued on the parent's interruption rail.
	var queued []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { queued = append(queued, n) }
	e3 := jobstore.Event{
		Kind:        jobstore.EventJobNotificationPending,
		TS:          jm.now(),
		JobID:       "job_descendant",
		TerminalGen: "gen_2",
	}
	if err := jm.forwardEvent(jobstore.Event{
		Kind:           jobstore.EventJobStarted,
		TS:             jm.now(),
		JobID:          "job_descendant",
		Type:           jobstore.JobType(jobstore.DelegateResourceType),
		OwnerSessionID: "child_session_3",
		Description:    "descendant delegate",
	}); err != nil {
		t.Fatal(err)
	}
	if err := jm.appendEvent(jobstore.Event{
		Kind:        jobstore.EventJobFinished,
		TS:          jm.now(),
		JobID:       "job_descendant",
		Status:      jobstore.StatusCompleted,
		TerminalGen: "gen_2",
	}); err != nil {
		t.Fatal(err)
	}
	if err := jm.forwardEvent(e3); err != nil {
		t.Fatalf("forward descendant notification: %v", err)
	}
	if len(queued) != 0 {
		t.Fatalf("parent enqueued descendant-owned forwarded notifications: %+v", queued)
	}
	descendantRec, err := jm.loadStoredJob("job_descendant")
	if err != nil {
		t.Fatalf("load descendant forwarding: %v", err)
	}
	if rec := descendantRec; rec == nil || rec.OwnerSessionID != "child_session_3" || rec.VisibleToSession != jm.sessionID || rec.Status != jobstore.StatusCompleted || rec.NotifyState != jobstore.NotifyPending || rec.TerminalGen != "gen_2" {
		t.Fatalf("persisted descendant terminal record = %+v", rec)
	}
}
