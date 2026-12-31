package agent

import (
	"errors"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
)

// journalJobRecord appends a start, and when terminalGen is set a finish with
// the given status and reason, for a job with the given owner and parent.
func journalJobRecord(t *testing.T, jm *jobManager, jobID, owner, parent string, status jobstore.Status, reason, terminalGen string) {
	t.Helper()
	at := agenttest.ClockStart()
	events := []jobstore.Event{{Kind: jobstore.EventJobStarted, TS: at, JobID: jobID, Type: jobstore.JobShell, OwnerSessionID: owner, VisibleToSession: jm.sessionID, ParentJobID: parent, StartedAt: &at}}
	if status.IsTerminal() {
		events = append(events, jobstore.Event{Kind: jobstore.EventJobFinished, TS: at, JobID: jobID, Status: status, Reason: reason, EndedAt: &at, TerminalGen: terminalGen})
	}
	if err := jm.appendJobEvents(events); err != nil {
		t.Fatal(err)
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
			parent, child := forwardingChild(t)
			calls := 0
			child.forward = func(e jobstore.Event) error {
				calls++
				if calls == tc.failAt {
					return fault
				}
				return parent.forwardEvent(e)
			}
			finishChildJob(t, child, "job-a", "gen-a")
			if err := child.store.Append(jobstore.Event{Kind: jobstore.EventJobNotificationPending, TS: agenttest.ClockStart(), JobID: "job-a", TerminalGen: "gen-a"}); err != nil {
				t.Fatal(err)
			}
			if err := tc.recoverFor(child); !errors.Is(err, fault) {
				t.Fatalf("recovery = %v, want the forward fault", err)
			}
			events, err := parent.store.LoadEvents()
			if err != nil {
				t.Fatal(err)
			}
			var kinds []jobstore.EventKind
			for _, e := range events {
				kinds = append(kinds, e.Kind)
			}
			if calls != tc.failAt || !slices.Equal(kinds, tc.wantKinds) {
				t.Fatalf("forwarded %v in %d calls, want %v in %d calls", kinds, calls, tc.wantKinds, tc.failAt)
			}
		})
	}

	t.Run("closed_store", func(t *testing.T) {
		t.Parallel()
		_, child := forwardingChild(t)
		if err := child.closeStoreOnly(); err != nil {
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
		orphan := newTestJM(t)
		orphan.forward = func(e jobstore.Event) error {
			t.Errorf("forwarded %s without a parent", e.Kind)
			return fault
		}
		journalJobRecord(t, orphan, "job-a", orphan.sessionID, "", jobstore.StatusCompleted, "exit_zero", "gen-a")
		if err := errors.Join(orphan.recoverForwardedTerminalEvents(), orphan.recoverForwardedPendingNotifications()); err != nil {
			t.Fatalf("recovery without a parent: %v", err)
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
		return jobstore.Event{Kind: jobstore.EventJobNotificationPending, TS: agenttest.ClockStart(), JobID: jobID, TerminalGen: gen}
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
	if err := jm.closeStoreOnly(); err != nil {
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
	if err := jm.closeStoreOnly(); err != nil {
		t.Fatal(err)
	}
	if err := jm.forwardEvent(jobstore.Event{Kind: jobstore.EventJobNotificationDelivered, TS: agenttest.ClockStart(), JobID: "job-a"}); !errors.Is(err, jobstore.ErrStoreClosed) {
		t.Fatalf("forward to a closed journal = %v, want ErrStoreClosed", err)
	}

	racing := newTestJM(t)
	racing.enqueue = func(delivery.JobNotification) { notified++ }
	forwardEventAfterAppend = func(got *jobManager) {
		if got == racing {
			_ = got.closeStoreOnly()
		}
	}
	t.Cleanup(func() { forwardEventAfterAppend = nil })
	err := racing.forwardEvent(jobstore.Event{Kind: jobstore.EventJobNotificationPending, TS: agenttest.ClockStart(), JobID: "job-a", TerminalGen: "gen-a"})
	if !errors.Is(err, jobstore.ErrStoreClosed) {
		t.Fatalf("forward whose journal closes after the append = %v, want ErrStoreClosed", err)
	}
	if notified != 0 {
		t.Fatalf("raised %d notifications for forwards that failed", notified)
	}
}
