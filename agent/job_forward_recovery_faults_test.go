package agent

import (
	"errors"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
)

// forwardedRecorder collects what a child forwards to its parent and fails the
// call numbered failAt (1-based; 0 never fails).
type forwardedRecorder struct {
	failAt int
	fault  error
	events []jobstore.Event
	calls  int
}

func (r *forwardedRecorder) forward(e jobstore.Event) error {
	r.calls++
	if r.calls == r.failAt {
		return r.fault
	}
	r.events = append(r.events, e)
	return nil
}

func (r *forwardedRecorder) kinds() []jobstore.EventKind {
	var kinds []jobstore.EventKind
	for _, e := range r.events {
		kinds = append(kinds, e.Kind)
	}
	return kinds
}

func newRecoveringChild(t *testing.T, recorder *forwardedRecorder) *jobManager {
	t.Helper()
	child := newTestJM(t)
	child.parentJobID = "parent-job"
	child.forward = recorder.forward
	return child
}

// journalJobRecord appends a start, and when terminalGen is set a finish with
// the given status and reason, for a job with the given owner and parent.
func journalJobRecord(t *testing.T, jm *jobManager, jobID, owner, parent string, status jobstore.Status, reason, terminalGen string) {
	t.Helper()
	at := frozenTestTime
	events := []jobstore.Event{{Kind: jobstore.EventJobStarted, TS: at, JobID: jobID, Type: jobstore.JobShell, OwnerSessionID: owner, VisibleToSession: jm.sessionID, ParentJobID: parent, StartedAt: &at}}
	if status.IsTerminal() {
		events = append(events, jobstore.Event{Kind: jobstore.EventJobFinished, TS: at, JobID: jobID, Status: status, Reason: reason, EndedAt: &at, TerminalGen: terminalGen})
	}
	if err := jm.appendJobEvents(events); err != nil {
		t.Fatal(err)
	}
}

// Recovery re-forwards a finished job's start and finish, in that order, and
// only for finished jobs this session owns under its parent whose failure was
// not itself a forward failure.
func TestRecoverForwardedJobEventsForwardsOnlyTheSessionsOwnFinishedJobs(t *testing.T) {
	t.Parallel()
	recorder := &forwardedRecorder{}
	child := newRecoveringChild(t, recorder)
	journalJobRecord(t, child, "job-good", child.sessionID, "parent-job", jobstore.StatusCompleted, "exit_zero", "gen-good")
	journalJobRecord(t, child, "job-running", child.sessionID, "parent-job", jobstore.StatusRunning, "", "")
	journalJobRecord(t, child, "job-forward-failed", child.sessionID, "parent-job", jobstore.StatusFailed, "forward_failed", "gen-ff")
	journalJobRecord(t, child, "job-foreign-owner", "other-session", "parent-job", jobstore.StatusCompleted, "exit_zero", "gen-fo")
	journalJobRecord(t, child, "job-other-parent", child.sessionID, "other-parent", jobstore.StatusCompleted, "exit_zero", "gen-op")
	journalJobRecord(t, child, "job-no-generation", child.sessionID, "parent-job", jobstore.StatusCompleted, "exit_zero", "")

	if err := child.recoverForwardedTerminalEvents(); err != nil {
		t.Fatalf("recoverForwardedTerminalEvents: %v", err)
	}
	if want := []jobstore.EventKind{jobstore.EventJobStarted, jobstore.EventJobFinished}; !slices.Equal(recorder.kinds(), want) {
		t.Fatalf("forwarded %v, want %v", recorder.kinds(), want)
	}
	for _, e := range recorder.events {
		if e.JobID != "job-good" {
			t.Fatalf("forwarded %s for %s, want only job-good", e.Kind, e.JobID)
		}
	}
}

// Recovery of pending completion notices forwards only the session's own
// finished jobs whose notice is still pending.
func TestRecoverForwardedPendingJobNotificationsForwardsOnlyPendingNotices(t *testing.T) {
	t.Parallel()
	recorder := &forwardedRecorder{}
	child := newRecoveringChild(t, recorder)
	journalJobRecord(t, child, "job-pending", child.sessionID, "parent-job", jobstore.StatusCompleted, "exit_zero", "gen-pending")
	journalJobRecord(t, child, "job-unarmed", child.sessionID, "parent-job", jobstore.StatusCompleted, "exit_zero", "gen-unarmed")
	journalJobRecord(t, child, "job-running", child.sessionID, "parent-job", jobstore.StatusRunning, "", "")
	if err := child.store.Append(jobstore.Event{Kind: jobstore.EventJobNotificationPending, TS: frozenTestTime, JobID: "job-pending", TerminalGen: "gen-pending"}); err != nil {
		t.Fatal(err)
	}

	if err := child.recoverForwardedPendingNotifications(); err != nil {
		t.Fatalf("recoverForwardedPendingNotifications: %v", err)
	}
	if len(recorder.events) != 1 || recorder.events[0].Kind != jobstore.EventJobNotificationPending || recorder.events[0].JobID != "job-pending" || recorder.events[0].TerminalGen != "gen-pending" {
		t.Fatalf("forwarded %+v, want only the pending notice for job-pending", recorder.events)
	}
}

// A forward that fails during recovery stops it and returns that failure, so
// the next restore tries again from the start; a closed store fails both
// recoveries; with no parent nothing is forwarded.
func TestRecoverForwardedJobEventsReturnFaults(t *testing.T) {
	t.Parallel()
	fault := errors.New("forward fault")
	for _, tc := range []struct {
		name       string
		failAt     int
		wantKinds  []jobstore.EventKind
		recoverFor func(*jobManager) error
	}{
		{name: "start_forward", failAt: 1, recoverFor: (*jobManager).recoverForwardedTerminalEvents},
		{name: "finish_forward", failAt: 2, wantKinds: []jobstore.EventKind{jobstore.EventJobStarted}, recoverFor: (*jobManager).recoverForwardedTerminalEvents},
		{name: "pending_forward", failAt: 1, recoverFor: (*jobManager).recoverForwardedPendingNotifications},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			recorder := &forwardedRecorder{failAt: tc.failAt, fault: fault}
			child := newRecoveringChild(t, recorder)
			journalJobRecord(t, child, "job-a", child.sessionID, "parent-job", jobstore.StatusCompleted, "exit_zero", "gen-a")
			if err := child.store.Append(jobstore.Event{Kind: jobstore.EventJobNotificationPending, TS: frozenTestTime, JobID: "job-a", TerminalGen: "gen-a"}); err != nil {
				t.Fatal(err)
			}
			if err := tc.recoverFor(child); !errors.Is(err, fault) {
				t.Fatalf("recovery = %v, want the forward fault", err)
			}
			if !slices.Equal(recorder.kinds(), tc.wantKinds) {
				t.Fatalf("forwarded %v before the fault, want %v", recorder.kinds(), tc.wantKinds)
			}
		})
	}

	t.Run("closed_store", func(t *testing.T) {
		t.Parallel()
		recorder := &forwardedRecorder{}
		child := newRecoveringChild(t, recorder)
		if err := child.store.Close(); err != nil {
			t.Fatal(err)
		}
		if err := child.recoverForwardedTerminalEvents(); !errors.Is(err, jobstore.ErrStoreClosed) {
			t.Fatalf("terminal recovery on a closed store = %v, want ErrStoreClosed", err)
		}
		if err := child.recoverForwardedPendingNotifications(); !errors.Is(err, jobstore.ErrStoreClosed) {
			t.Fatalf("pending recovery on a closed store = %v, want ErrStoreClosed", err)
		}
	})

	t.Run("no_parent", func(t *testing.T) {
		t.Parallel()
		recorder := &forwardedRecorder{}
		orphan := newTestJM(t)
		orphan.forward = recorder.forward
		journalJobRecord(t, orphan, "job-a", orphan.sessionID, "", jobstore.StatusCompleted, "exit_zero", "gen-a")
		if err := errors.Join(orphan.recoverForwardedTerminalEvents(), orphan.recoverForwardedPendingNotifications()); err != nil {
			t.Fatalf("recovery without a parent: %v", err)
		}
		if recorder.calls != 0 {
			t.Fatalf("forwarded %d events without a parent", recorder.calls)
		}
	})
}

// A forwarded completion notice raises a local notification only for a job this
// session owns; a descendant's job, an unknown job, and a forward the journal
// cannot record raise none.
func TestForwardEventNotifiesOnlyForJobsTheSessionOwns(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []string
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n.JobID) }
	journalJobRecord(t, jm, "job-own", jm.sessionID, "", jobstore.StatusCompleted, "exit_zero", "gen-own")
	journalJobRecord(t, jm, "job-descendant", "child-session", "delegate-job", jobstore.StatusCompleted, "exit_zero", "gen-desc")
	pending := func(jobID, gen string) jobstore.Event {
		return jobstore.Event{Kind: jobstore.EventJobNotificationPending, TS: frozenTestTime, JobID: jobID, TerminalGen: gen}
	}

	if err := jm.forwardEvent(pending("job-own", "gen-own")); err != nil {
		t.Fatalf("forward of an owned job's notice: %v", err)
	}
	if !slices.Equal(notified, []string{"job-own"}) {
		t.Fatalf("notified %v, want the owned job once", notified)
	}
	if err := jm.forwardEvent(pending("job-descendant", "gen-desc")); err != nil {
		t.Fatalf("forward of a descendant's notice: %v", err)
	}
	if err := jm.forwardEvent(pending("job-unknown", "gen-unknown")); err != nil {
		t.Fatalf("forward of an unknown job's notice: %v", err)
	}
	if !slices.Equal(notified, []string{"job-own"}) {
		t.Fatalf("notified %v, want only the owned job", notified)
	}
	if err := jm.store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := jm.forwardEvent(pending("job-own", "gen-own-2")); !errors.Is(err, jobstore.ErrStoreClosed) {
		t.Fatalf("forward on a closed store = %v, want ErrStoreClosed", err)
	}
	if len(notified) != 1 {
		t.Fatalf("notified %v after the failed forward", notified)
	}
}

// A forwarded event the journal cannot record is reported, and so is a journal
// that closes between recording a completion notice and reading the job back;
// no local notification is raised for either. This test installs a process-wide
// hook, so it does not run in parallel.
func TestForwardEventReportsJournalFaultsAndRaisesNoNotice(t *testing.T) {
	jm := newTestJM(t)
	var notified int
	jm.enqueue = func(delivery.JobNotification) { notified++ }
	if err := jm.store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := jm.forwardEvent(jobstore.Event{Kind: jobstore.EventJobNotificationDelivered, TS: frozenTestTime, JobID: "job-a"}); !errors.Is(err, jobstore.ErrStoreClosed) {
		t.Fatalf("forward to a closed journal = %v, want ErrStoreClosed", err)
	}

	racing := newTestJM(t)
	racing.enqueue = func(delivery.JobNotification) { notified++ }
	forwardEventAfterAppend = func(got *jobManager) {
		if got == racing {
			_ = got.store.Close()
		}
	}
	t.Cleanup(func() { forwardEventAfterAppend = nil })
	err := racing.forwardEvent(jobstore.Event{Kind: jobstore.EventJobNotificationPending, TS: frozenTestTime, JobID: "job-a", TerminalGen: "gen-a"})
	if !errors.Is(err, jobstore.ErrStoreClosed) {
		t.Fatalf("forward whose journal closes after the append = %v, want ErrStoreClosed", err)
	}
	if notified != 0 {
		t.Fatalf("raised %d notifications for forwards that failed", notified)
	}
}
