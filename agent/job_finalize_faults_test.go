package agent

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/supervision/job"
)

// finalizeFixture is a job manager with one running shell job and a record of
// the completion notices it enqueued and the events it forwarded to a parent.
type finalizeFixture struct {
	jm        *jobManager
	jobID     string
	notices   []delivery.JobNotification
	forwarded []jobstore.Event
}

func newFinalizeFixture(t *testing.T) *finalizeFixture {
	t.Helper()
	f := &finalizeFixture{jm: newTestJM(t)}
	f.jm.enqueue = func(n delivery.JobNotification) { f.notices = append(f.notices, n) }
	rec, err := f.jm.createShell(createShellOpts{Command: "sleep"})
	if err != nil {
		t.Fatal(err)
	}
	f.jobID = rec.JobID
	return f
}

func (f *finalizeFixture) forwardToParent(fail func(jobstore.Event) error) {
	f.jm.parentJobID = "parent"
	f.jm.forward = func(e jobstore.Event) error {
		if err := fail(e); err != nil {
			return err
		}
		f.forwarded = append(f.forwarded, e)
		return nil
	}
}

func (f *finalizeFixture) status(t *testing.T) jobstore.Status {
	t.Helper()
	rec, err := f.jm.loadStoredJob(f.jobID)
	if err != nil {
		t.Fatal(err)
	}
	return rec.Status
}

func (f *finalizeFixture) stillRunning() bool {
	_, live := f.jm.jobDone(f.jobID)
	return live
}

func (f *finalizeFixture) complete() error {
	code := 0
	return f.jm.finalize(f.jobID, jobstore.StatusCompleted, "exit_zero", &code)
}

// A failed prepare step finishes nothing: the job keeps running and a later
// finalize still completes it.
func TestFinalizePrepareFaultKeepsJobRunningAndRetryable(t *testing.T) {
	t.Parallel()
	f := newFinalizeFixture(t)
	want := errors.New("prepare fault")

	err := f.jm.finalizeWithRun(f.jobID, func(*job.Run) (jobstore.Status, string, *int, error) {
		return "", "", nil, want
	})
	if !errors.Is(err, want) {
		t.Fatalf("finalizeWithRun = %v, want the prepare fault", err)
	}
	if !f.stillRunning() || f.status(t) != jobstore.StatusRunning || len(f.notices) != 0 {
		t.Fatalf("prepare fault finished the job: running=%v status=%q notices=%d", f.stillRunning(), f.status(t), len(f.notices))
	}
	if err := f.complete(); err != nil {
		t.Fatalf("finalize after the prepare fault: %v", err)
	}
	if got := f.status(t); got != jobstore.StatusCompleted || len(f.notices) != 1 {
		t.Fatalf("retry left status=%q notices=%d, want completed with one notice", got, len(f.notices))
	}
}

// A job that is not running finalizes to nothing and records nothing.
func TestFinalizeUnknownJobIsANoOp(t *testing.T) {
	t.Parallel()
	f := newFinalizeFixture(t)
	if err := f.jm.finalizeWithRun("job_missing", func(*job.Run) (jobstore.Status, string, *int, error) {
		t.Fatal("prepare ran for a job that is not running")
		return "", "", nil, nil
	}); err != nil {
		t.Fatalf("finalizeWithRun of an unknown job = %v", err)
	}
	if !f.stillRunning() || f.status(t) != jobstore.StatusRunning {
		t.Fatal("finalizing an unknown job disturbed the running job")
	}
}

// When the finish record cannot be journaled the job is not reported finished:
// it stays running, nobody is notified, and a retry finishes it once.
func TestFinalizeAppendFaultKeepsJobRunningUntilRetry(t *testing.T) {
	t.Parallel()
	f := newFinalizeFixture(t)
	want := errors.New("finish append fault")
	realAppend := f.jm.appendEvent
	failing := true
	f.jm.appendEvent = func(e jobstore.Event) error {
		if failing && e.Kind == jobstore.EventJobFinished {
			return want
		}
		return realAppend(e)
	}

	if err := f.complete(); !errors.Is(err, want) {
		t.Fatalf("finalize = %v, want the append fault", err)
	}
	if !f.stillRunning() || f.status(t) != jobstore.StatusRunning || len(f.notices) != 0 {
		t.Fatalf("append fault finished the job: running=%v status=%q notices=%d", f.stillRunning(), f.status(t), len(f.notices))
	}
	failing = false
	if err := f.complete(); err != nil {
		t.Fatalf("finalize after the append fault healed: %v", err)
	}
	if got := f.status(t); got != jobstore.StatusCompleted || len(f.notices) != 1 {
		t.Fatalf("retry left status=%q notices=%d, want completed with one notice", got, len(f.notices))
	}
}

// A finish that is journaled but cannot be forwarded to the parent reports the
// fault each time it is retried and, once the parent is reachable, forwards the
// same terminal record rather than writing a second one.
func TestFinalizeForwardFaultRetriesTheSameJobTerminalRecord(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		armNotice   bool
		wantNotices int
	}{
		{name: "notified", armNotice: true, wantNotices: 1},
		{name: "kept", armNotice: false, wantNotices: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFinalizeFixture(t)
			want := errors.New("forward fault")
			failing := true
			f.forwardToParent(func(jobstore.Event) error {
				if failing {
					return want
				}
				return nil
			})
			run := runningJobByID(t, f.jm, f.jobID)
			if _, err := run.Output.Append([]byte("shell output")); err != nil {
				t.Fatal(err)
			}
			finalize := f.complete
			if !tc.armNotice {
				finalize = func() error {
					code := 0
					return f.jm.finalizeKeptSync(run, jobstore.StatusCompleted, "exit_zero", &code)
				}
			}

			if err := finalize(); !errors.Is(err, want) {
				t.Fatalf("finalize = %v, want the forward fault", err)
			}
			journaled, err := f.jm.loadStoredJob(f.jobID)
			if err != nil {
				t.Fatal(err)
			}
			if journaled.Status != jobstore.StatusCompleted || journaled.TerminalGen == "" {
				t.Fatalf("journaled job = %+v, want the finish recorded despite the forward fault", journaled)
			}
			if err := finalize(); !errors.Is(err, want) {
				t.Fatalf("finalize while the parent is still unreachable = %v, want the forward fault", err)
			}

			failing = false
			if err := finalize(); err != nil {
				t.Fatalf("finalize after the forward healed: %v", err)
			}
			rec, err := f.jm.loadStoredJob(f.jobID)
			if err != nil {
				t.Fatal(err)
			}
			if got := rec.TerminalGen; got != journaled.TerminalGen {
				t.Fatalf("retry wrote a second terminal record: generation %q, want %q", got, journaled.TerminalGen)
			}
			finishes := slices.DeleteFunc(slices.Clone(f.forwarded), func(e jobstore.Event) bool { return e.Kind != jobstore.EventJobFinished })
			if len(finishes) != 1 || finishes[0].TerminalGen != journaled.TerminalGen {
				t.Fatalf("forwarded finishes = %+v, want exactly the journaled record", finishes)
			}
			if f.stillRunning() || len(f.notices) != tc.wantNotices {
				t.Fatalf("running=%v notices=%d, want the job gone with %d notices", f.stillRunning(), len(f.notices), tc.wantNotices)
			}
			if tc.armNotice {
				n := f.notices[0]
				if n.TerminalGen != journaled.TerminalGen || n.Status != string(journaled.Status) || n.Reason != journaled.Reason ||
					n.OutputBytes != journaled.OutputBytes || n.ExitCode == nil || journaled.ExitCode == nil || *n.ExitCode != *journaled.ExitCode {
					t.Fatalf("notice = %+v, journaled finish = %+v", n, journaled)
				}
			}
		})
	}
}

// When only the completion notice cannot be forwarded the finish stays
// journaled, the fault is reported, and the retry raises the notice once.
func TestFinalizeNoticeForwardFaultRetriesWithoutDuplicatingNotice(t *testing.T) {
	t.Parallel()
	f := newFinalizeFixture(t)
	want := errors.New("notice forward fault")
	failing := true
	f.forwardToParent(func(e jobstore.Event) error {
		if failing && e.Kind == jobstore.EventJobNotificationPending {
			return want
		}
		return nil
	})

	if err := f.complete(); !errors.Is(err, want) {
		t.Fatalf("finalize = %v, want the notice forward fault", err)
	}
	if f.status(t) != jobstore.StatusCompleted {
		t.Fatalf("status = %q, want the finish journaled", f.status(t))
	}
	failing = false
	if err := f.complete(); err != nil {
		t.Fatalf("finalize after the forward healed: %v", err)
	}
	if f.stillRunning() || len(f.notices) != 1 {
		t.Fatalf("running=%v notices=%d, want the job gone with exactly one notice", f.stillRunning(), len(f.notices))
	}
	var forwarded []jobstore.EventKind
	for _, e := range f.forwarded {
		forwarded = append(forwarded, e.Kind)
	}
	if want := []jobstore.EventKind{jobstore.EventJobFinished, jobstore.EventJobNotificationPending}; !slices.Equal(forwarded, want) {
		t.Fatalf("forwarded %v, want the finish once and then the notice once", forwarded)
	}
}

// When the completion notice cannot be journaled the finish stays journaled, the
// fault is reported, no notice is raised, and the retry raises it once.
func TestFinalizeNoticeAppendFaultRetriesWithoutLosingNotice(t *testing.T) {
	t.Parallel()
	f := newFinalizeFixture(t)
	want := errors.New("notice append fault")
	failing := true
	realAppend := f.jm.appendEvent
	f.jm.appendEvent = func(e jobstore.Event) error {
		if failing && e.Kind == jobstore.EventJobNotificationPending {
			return want
		}
		return realAppend(e)
	}

	if err := f.complete(); !errors.Is(err, want) {
		t.Fatalf("finalize = %v, want the notice append fault", err)
	}
	if f.status(t) != jobstore.StatusCompleted || !f.stillRunning() || len(f.notices) != 0 {
		t.Fatalf("status=%q running=%v notices=%d, want the finish journaled, the job still running, no notice", f.status(t), f.stillRunning(), len(f.notices))
	}
	failing = false
	if err := f.complete(); err != nil {
		t.Fatalf("finalize after the append healed: %v", err)
	}
	if f.stillRunning() || len(f.notices) != 1 {
		t.Fatalf("running=%v notices=%d, want the job gone with exactly one notice", f.stillRunning(), len(f.notices))
	}
}

// Stopping a job that has already finished but is still waiting to be forwarded
// leaves its recorded outcome alone.
func TestStopJobAlreadyFinishedKeepsItsOutcome(t *testing.T) {
	t.Parallel()
	f := newFinalizeFixture(t)
	f.forwardToParent(func(jobstore.Event) error { return errors.New("forward fault") })
	if err := f.complete(); err == nil {
		t.Fatal("finalize reported success despite the forward fault")
	}

	rec, err := f.jm.stop(f.jobID)
	if err != nil {
		t.Fatalf("stop: %v", err)
	}
	if rec.Status != jobstore.StatusCompleted || f.status(t) != jobstore.StatusCompleted {
		t.Fatalf("stop changed a finished job: returned %q, journaled %q", rec.Status, f.status(t))
	}
}

// A kept job whose watch registry cannot be updated stays in the running set so
// the finalize can be retried, and finishing it never raises a completion
// notice: the model already has the result.
func TestFinalizeKeptSyncRegistryFaultKeepsJobRunningUntilRetry(t *testing.T) {
	t.Parallel()
	f := newFinalizeFixture(t)
	want := errors.New("registry append fault")
	failing := true
	f.jm.appendRegistry = func([]jobstore.Event) error {
		if failing {
			return want
		}
		return nil
	}
	run := runningJobByID(t, f.jm, f.jobID)
	code := 0

	if err := f.jm.finalizeKeptSync(run, jobstore.StatusCompleted, "exit_zero", &code); !errors.Is(err, want) {
		t.Fatalf("finalizeKeptSync = %v, want the registry fault", err)
	}
	if !f.stillRunning() {
		t.Fatal("registry fault removed the job from the running set")
	}
	failing = false
	if err := f.jm.finalizeKeptSync(run, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("finalizeKeptSync after the registry healed: %v", err)
	}
	if f.stillRunning() || f.status(t) != jobstore.StatusCompleted || len(f.notices) != 0 {
		t.Fatalf("retry left running=%v status=%q notices=%d", f.stillRunning(), f.status(t), len(f.notices))
	}
}

// Stopping a job that is not there reports that, and a closed store reports
// itself.
func TestStopJobReportsUnknownJobAndClosedStore(t *testing.T) {
	t.Parallel()
	f := newFinalizeFixture(t)
	if _, err := f.jm.stop("job_missing"); !errors.Is(err, jobview.ErrNotFound) {
		t.Fatalf("stop of an unknown job = %v, want job not found", err)
	}
	if err := f.jm.closeStoreOnly(); err != nil {
		t.Fatal(err)
	}
	if _, err := f.jm.stop("job_missing"); !errors.Is(err, jobstore.ErrStoreClosed) {
		t.Fatalf("stop on a closed store = %v, want ErrStoreClosed", err)
	}
}

// TestCovFinalizeKeptSync covers finalizeKeptSync: the finalize path a within-bound
// kept shell takes, which writes the terminal event without arming an owner
// notification.
func TestCovFinalizeKeptSync(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notifications []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notifications = append(notifications, n) }
	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	jobID := rec.JobID
	code := 0
	if err := jm.finalizeKeptSync(runningJobByID(t, jm, jobID), jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("finalizeKeptSync: %v", err)
	}
	// The job should be finalized and removed from running.
	if _, stillRunning := jm.jobDone(jobID); stillRunning {
		t.Fatal("job should be removed from running after a kept finalize")
	}
	_, got, err := jm.recordForRead(jobID)
	if err != nil {
		t.Fatalf("load finalized job: %v", err)
	}
	if got == nil || got.Status != jobstore.StatusCompleted || got.Reason != "exit_zero" || got.ExitCode == nil || *got.ExitCode != 0 {
		t.Fatalf("finalized record = %+v, want completed exit_zero with exit code 0", got)
	}
	if got.NotifyState != jobstore.NotifyNotArmed || len(notifications) != 0 {
		t.Fatalf("kept finalize produced notify state %q and %d enqueues", got.NotifyState, len(notifications))
	}
}

// TestCovJobStopReceiptWait covers jobStopReceipt.wait:
// nil run and non-durable completion.
func TestCovJobStopReceiptWait_NilRun(t *testing.T) {
	t.Parallel()
	r := jobStopReceipt{manager: newTestJM(t), jobID: "job_nil"}
	err := r.wait()
	if err == nil {
		t.Fatal("nil run should return error from wait")
	}
	if !strings.Contains(err.Error(), "no completion receipt") {
		t.Fatalf("error = %v, want completion receipt error", err)
	}
}

// TestCovJobStopReceiptWait_Durable covers a successful durable wait.
func TestCovJobStopReceiptWait_Durable(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	run := runningJobByID(t, jm, rec.JobID)
	r := jobStopReceipt{manager: jm, jobID: rec.JobID, run: run}
	// Close done as durable immediately (deterministic, no sleep).
	run.CloseDoneDurable()
	if err := r.wait(); err != nil {
		t.Fatalf("durable wait: %v", err)
	}
}

// TestCovJobStopReceiptWait_Abandoned covers a non-durable (abandoned) completion.
func TestCovJobStopReceiptWait_Abandoned(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	run := runningJobByID(t, jm, rec.JobID)
	r := jobStopReceipt{manager: jm, jobID: rec.JobID, run: run}
	run.CloseDoneAbandoned()
	err = r.wait()
	if err == nil {
		t.Fatal("abandoned completion should return error")
	}
	if !strings.Contains(err.Error(), "without durable completion") {
		t.Fatalf("error = %v, want durable completion error", err)
	}
}

// stopRunningWithReceipts captures only durably-started runs, signals them
// after releasing the manager lock, and runs the after-capture hook after the
// signals and outside the lock.
func TestManagerStopRunningWithReceiptsSignalsThenRunsAfterCaptureHook(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var order []string
	var signals, hooks int
	var signalUnlocked, hookUnlocked bool
	runDurable := job.NewRun(&jobstore.JobRecord{JobID: "job_durable", Type: jobstore.JobShell, Status: jobstore.StatusRunning}, nil, func() {
		signalUnlocked = jm.mu.TryLock()
		if signalUnlocked {
			jm.mu.Unlock()
		}
		signals++
		order = append(order, "signal")
	})
	runDurable.DurableStarted = true
	jm.runs.Put(runDurable)
	runNotDurable := job.NewRun(&jobstore.JobRecord{JobID: "job_not_durable", Type: jobstore.JobShell, Status: jobstore.StatusRunning}, nil, func() { t.Error("non-durable run was signalled") })
	runNotDurable.DurableStarted = false
	jm.runs.Put(runNotDurable)
	jm.stopReceiptsAfterCapture = func() {
		hookUnlocked = jm.mu.TryLock()
		if hookUnlocked {
			jm.mu.Unlock()
		}
		hooks++
		order = append(order, "hook")
	}

	stopped, receipts, err := jm.stopRunningWithReceipts()
	if err != nil {
		t.Fatalf("stopRunningWithReceipts: %v", err)
	}
	if len(stopped) != 1 || stopped[0].JobID != "job_durable" || stopped[0].Status != jobstore.StatusCancelled || stopped[0].Reason != "stopped_by_parent" {
		t.Fatalf("stopped = %+v, want only the durable run parent-cancelled", stopped)
	}
	if len(receipts) != 1 || receipts[0].jobID != "job_durable" || receipts[0].run == nil {
		t.Fatalf("receipts = %+v, want one receipt for the durable run", receipts)
	}
	if signals != 1 || hooks != 1 || !signalUnlocked || !hookUnlocked || !slices.Equal(order, []string{"signal", "hook"}) {
		t.Fatalf("signals = %d hooks = %d signalUnlocked = %t hookUnlocked = %t order = %v, want 1 signal then 1 unlocked hook", signals, hooks, signalUnlocked, hookUnlocked, order)
	}
	if _, live := jm.jobDone("job_not_durable"); !live {
		t.Fatal("non-durable run was removed from running")
	}
}
