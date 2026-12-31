package agent

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/job"
)

// lostJobFixture is a job manager whose journal holds one job that the
// manager's own runtime no longer owns, plus the notifications the manager
// enqueued for it.
type lostJobFixture struct {
	jm            *jobManager
	jobID         string
	notifications []delivery.JobNotification
}

func newLostJobFixture(t *testing.T, outputPath string) *lostJobFixture {
	t.Helper()
	f := &lostJobFixture{jm: newTestJM(t), jobID: "job_lost"}
	f.jm.enqueue = func(n delivery.JobNotification) { f.notifications = append(f.notifications, n) }
	started := agenttest.ClockStart()
	if err := f.jm.appendEvent(jobstore.Event{
		Kind:             jobstore.EventJobStarted,
		TS:               started,
		JobID:            f.jobID,
		Type:             jobstore.JobShell,
		Status:           jobstore.StatusRunning,
		OwnerSessionID:   f.jm.sessionID,
		VisibleToSession: f.jm.sessionID,
		StartedAt:        &started,
		OutputPath:       outputPath,
	}); err != nil {
		t.Fatal(err)
	}
	return f
}

// assertUntouched checks that reconcile left the job running in the journal
// and told nobody it was lost.
func (f *lostJobFixture) assertUntouched(t *testing.T) {
	t.Helper()
	rec, err := f.jm.loadStoredJob(f.jobID)
	if err != nil {
		t.Fatal(err)
	}
	if got := rec.Status; got != jobstore.StatusRunning {
		t.Fatalf("job status = %q, want it still running", got)
	}
	if len(f.notifications) != 0 {
		t.Fatalf("notifications = %+v, want none", f.notifications)
	}
}

func TestReconcileLostJobsReturnsAppendFaultAndKeepsJobRunning(t *testing.T) {
	t.Parallel()
	f := newLostJobFixture(t, "")
	want := errors.New("journal append fault")
	w2watch_failAppendEventsOnKind(f.jm, jobstore.EventJobFinished, want)

	if err := f.jm.reconcileLostJobs(); !errors.Is(err, want) {
		t.Fatalf("reconcileLostJobs = %v, want the append fault", err)
	}
	f.assertUntouched(t)
}

func TestReconcileLostJobsReturnsWatchLoadFaultAndKeepsJobRunning(t *testing.T) {
	t.Parallel()
	f := newLostJobFixture(t, "")
	want := errors.New("watch load fault")
	loadRunning := func() (map[string]*jobstore.JobRecord, error) {
		return f.jm.store.LoadJobsWhere(func(rec *jobstore.JobRecord) bool { return rec.Status == jobstore.StatusRunning })
	}
	loadWatches := func() (map[string]*jobstore.WatchRecord, error) { return nil, want }

	if err := f.jm.reconcileLostJobsWithLoad(loadRunning, loadWatches); !errors.Is(err, want) {
		t.Fatalf("reconcileLostJobsWithLoad = %v, want the watch load fault", err)
	}
	f.assertUntouched(t)
}

func TestReconcileLostJobsReturnsJobLoadFaultFromClosedStore(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	if err := jm.closeStoreOnly(); err != nil {
		t.Fatal(err)
	}
	if err := jm.reconcileLostJobs(); !errors.Is(err, jobstore.ErrStoreClosed) {
		t.Fatalf("reconcileLostJobs on a closed store = %v, want ErrStoreClosed", err)
	}
}

// A job whose output metadata cannot be read is not recorded as lost with a
// guessed byte count: reconcile stops and the next restore retries it.
func TestReconcileLostJobsRefusesUnreadableOutputMetadata(t *testing.T) {
	t.Parallel()
	output := filepath.Join(t.TempDir(), "output.log")
	if err := os.WriteFile(output, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(output+".meta.json", []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := newLostJobFixture(t, output)

	if err := f.jm.reconcileLostJobs(); err == nil {
		t.Fatal("reconcileLostJobs accepted unreadable output metadata")
	}
	f.assertUntouched(t)
}

// A job whose output file is gone is still recorded as lost, with no output.
func TestReconcileLostJobsFinishesJobWhoseOutputFileIsGone(t *testing.T) {
	t.Parallel()
	f := newLostJobFixture(t, filepath.Join(t.TempDir(), "gone.log"))

	if err := f.jm.reconcileLostJobs(); err != nil {
		t.Fatalf("reconcileLostJobs: %v", err)
	}
	got, err := f.jm.loadStoredJob(f.jobID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != jobstore.StatusStopped || got.Reason != "runtime_lost" || got.OutputBytes != 0 {
		t.Fatalf("job = %+v, want stopped/runtime_lost with no output", got)
	}
	if len(f.notifications) != 1 || f.notifications[0].JobID != f.jobID {
		t.Fatalf("notifications = %+v, want one for the lost job", f.notifications)
	}
}

// A job this manager is still running is not lost.
func TestReconcileLostJobsLeavesLiveJobRunning(t *testing.T) {
	t.Parallel()
	f := newLostJobFixture(t, "")
	f.jm.runs.Put(&job.Run{Rec: &jobstore.JobRecord{JobID: f.jobID, Status: jobstore.StatusRunning}})

	if err := f.jm.reconcileLostJobs(); err != nil {
		t.Fatalf("reconcileLostJobs: %v", err)
	}
	f.assertUntouched(t)
}

// A finished job whose completion notice was never journaled keeps its journal
// as it was, and no notice is queued, when the notice cannot be journaled.
func TestArmPendingJobTerminalNotificationsReturnsAppendFault(t *testing.T) {
	t.Parallel()
	f := newLostJobFixture(t, "")
	ended := agenttest.ClockStart()
	if err := f.jm.appendEvent(jobstore.Event{Kind: jobstore.EventJobFinished, TS: ended, JobID: f.jobID, Status: jobstore.StatusCompleted, EndedAt: &ended, TerminalGen: "tg-rearm"}); err != nil {
		t.Fatal(err)
	}
	want := errors.New("pending append fault")
	realAppend := f.jm.appendEvent
	f.jm.appendEvent = func(e jobstore.Event) error {
		if e.Kind == jobstore.EventJobNotificationPending {
			return want
		}
		return realAppend(e)
	}

	if err := f.jm.armPendingTerminalNotifications(); !errors.Is(err, want) {
		t.Fatalf("armPendingTerminalNotifications = %v, want the append fault", err)
	}
	if len(f.notifications) != 0 {
		t.Fatalf("notifications = %+v, want none before the notice is journaled", f.notifications)
	}
	rec, err := f.jm.loadStoredJob(f.jobID)
	if err != nil {
		t.Fatal(err)
	}
	if got := rec.NotifyState; got != jobstore.NotifyNotArmed {
		t.Fatalf("notify state = %q, want not armed so the next restore retries", got)
	}
}
