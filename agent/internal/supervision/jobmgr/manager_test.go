package jobmgr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/jobtest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/appwire"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

// --- moved from jobs_test.go ---

// Feeds arriving after a job's exit must not resurrect offset-guard state for
// the exited job: a pump tail blocked on the manager lock while the job exited
// must not re-arm the guard so a second late feed gets dropped. The offset
// state lives on the run and dies with it.
func TestLateFeedsAfterJobExitDoNotResurrectOffsetGuard(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	runningJobByID(t, jm, rec.JobID)
	jm.FeedJobOutputWithProvenance(rec.JobID, []byte("hello\n"), 6, nil)
	finishRunningTestJob(t, jm, rec.JobID)
	baseline := len(notified) // the job's own completion notice, if any
	jm.FeedJobOutputWithProvenance(rec.JobID, []byte("late1\n"), 11, nil)
	jm.FeedJobOutputWithProvenance(rec.JobID, []byte("late2\n"), 5, nil)
	if len(notified) != baseline {
		t.Fatalf("late feeds after exit produced %d new notifications (baseline %d); the offset guard must not outlive the job", len(notified), baseline)
	}
}

func requireOutputEvidence(t *testing.T, path string) {
	t.Helper()
	for _, artifact := range []string{path, path + ".meta.json"} {
		if _, err := os.Stat(artifact); err != nil {
			t.Fatalf("output evidence %q missing: %v", artifact, err)
		}
	}
}

func TestShellDurableStartForwardFailureRetainsOutputArtifacts(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jobID := jobstore.NewJobID(jm.SessionID())
	jm.newJobID = func(string) (string, error) { return jobID, nil }
	jm.forward = func(jobstore.Event) error { return errors.New("forward failed") }
	jm.parentJobID = "job_parent"

	if _, err := createTestShell(jm, createShellOpts{Command: "true"}); err == nil {
		t.Fatal("createShell succeeded, want forward failure")
	}
	outputPath := filepath.Join(jm.Dir(), "jobs", jobID+".log")
	requireOutputEvidence(t, outputPath)
	t.Cleanup(func() { _ = jobstore.RemoveOutputArtifacts(outputPath) })
}

// --- moved from job_reconcile_output_test.go ---

type restoredJobFixture struct {
	jm     *Manager
	queued []delivery.JobNotification
}

func newRestoredJobFixture(t *testing.T, stateDir, sessionID string, events ...jobstore.Event) *restoredJobFixture {
	t.Helper()
	s1cov_writeJobLog(t, stateDir, sessionID, events...)
	f := &restoredJobFixture{}
	jm, err := New(stateDir, sessionID, func(n delivery.JobNotification) {
		f.queued = append(f.queued, n)
	})
	if err != nil {
		t.Fatalf("newJobManager: %v", err)
	}
	t.Cleanup(func() { _ = jm.Close() })
	f.jm = jm
	return f
}

// lostJobFixture is a job manager whose journal holds one job that the
// manager's own runtime no longer owns, plus the notifications the manager
// enqueued for it.
type lostJobFixture struct {
	jm            *Manager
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
		OwnerSessionID:   f.jm.SessionID(),
		VisibleToSession: f.jm.SessionID(),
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
	rec, err := f.jm.LoadStoredJob(f.jobID)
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

func TestReconcileOnRestoreFinalizesLostJob(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	start := time.Unix(1, 0).UTC()
	f := newRestoredJobFixture(t, dir, "S1", jobstore.Event{
		Kind:             jobstore.EventJobStarted,
		JobID:            "job_lost",
		Type:             jobstore.JobShell,
		OwnerSessionID:   "S1",
		VisibleToSession: "S1",
		StartedAt:        &start,
	})
	if err := os.WriteFile(filepath.Join(JobsDir(dir, "S1"), "jobs", "job_lost.log"), []byte("lost output\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.jm.now = func() time.Time { return time.Unix(100, 0).UTC() }

	if err := f.jm.ReconcileLostJobs(); err != nil {
		t.Fatalf("reconcile lost jobs: %v", err)
	}

	_, rec, err := f.jm.RecordForRead("job_lost")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Status != jobstore.StatusStopped || rec.Reason != "runtime_lost" {
		t.Fatalf("job_lost = %+v, want stopped/runtime_lost", rec)
	}
	if rec.OutputBytes != int64(len("lost output\n")) {
		t.Fatalf("job_lost output bytes = %d, want %d", rec.OutputBytes, len("lost output\n"))
	}
	if len(f.queued) != 1 || f.queued[0].JobID != "job_lost" || f.queued[0].OutputBytes != int64(len("lost output\n")) {
		t.Fatalf("expected one queued runtime_lost notification, got %+v", f.queued)
	}
}

func TestReconcileOnRestoreUsesPrunedOutputLifetimeBytes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	start := time.Unix(1, 0).UTC()
	f := newRestoredJobFixture(t, dir, "S1", jobstore.Event{
		Kind:             jobstore.EventJobStarted,
		JobID:            "job_lost",
		Type:             jobstore.JobShell,
		OwnerSessionID:   "S1",
		VisibleToSession: "S1",
		StartedAt:        &start,
	})
	out, err := jobstore.OpenOutput(filepath.Join(JobsDir(dir, "S1"), "jobs", "job_lost.log"), int64(len("keep\n")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := out.Append([]byte("drop\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := out.Append([]byte("keep\n")); err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	f.jm.now = func() time.Time { return time.Unix(100, 0).UTC() }

	if err := f.jm.ReconcileLostJobs(); err != nil {
		t.Fatalf("reconcile lost jobs: %v", err)
	}

	_, rec, err := f.jm.RecordForRead("job_lost")
	if err != nil {
		t.Fatal(err)
	}
	wantBytes := int64(len("drop\nkeep\n"))
	if rec.OutputBytes != wantBytes {
		t.Fatalf("job_lost output bytes = %d, want lifetime %d", rec.OutputBytes, wantBytes)
	}
	if len(f.queued) != 1 || f.queued[0].OutputBytes != wantBytes {
		t.Fatalf("queued notifications = %+v, want lifetime output bytes %d", f.queued, wantBytes)
	}
}

// A job whose output file is gone is still recorded as lost, with no output.
func TestReconcileLostJobsFinishesJobWhoseOutputFileIsGone(t *testing.T) {
	t.Parallel()
	f := newLostJobFixture(t, filepath.Join(t.TempDir(), "gone.log"))

	if err := f.jm.ReconcileLostJobs(); err != nil {
		t.Fatalf("reconcileLostJobs: %v", err)
	}
	got, err := f.jm.LoadStoredJob(f.jobID)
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

	if err := f.jm.ReconcileLostJobs(); err == nil {
		t.Fatal("reconcileLostJobs accepted unreadable output metadata")
	}
	f.assertUntouched(t)
}

func TestReconcileLostJobsReturnsAppendFaultAndKeepsJobRunning(t *testing.T) {
	t.Parallel()
	f := newLostJobFixture(t, "")
	want := errors.New("journal append fault")
	w2watch_failAppendEventsOnKind(f.jm, jobstore.EventJobFinished, want)

	if err := f.jm.ReconcileLostJobs(); !errors.Is(err, want) {
		t.Fatalf("reconcileLostJobs = %v, want the append fault", err)
	}
	f.assertUntouched(t)
}

func TestReconcileLostJobsReturnsWatchLoadFaultAndKeepsJobRunning(t *testing.T) {
	t.Parallel()
	f := newLostJobFixture(t, "")
	want := errors.New("watch load fault")
	loadRunning := func() (map[string]*jobstore.JobRecord, error) {
		return f.jm.Store().LoadJobsWhere(func(rec *jobstore.JobRecord) bool { return rec.Status == jobstore.StatusRunning })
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
	if err := jm.CloseStoreOnly(); err != nil {
		t.Fatal(err)
	}
	if err := jm.ReconcileLostJobs(); !errors.Is(err, jobstore.ErrStoreClosed) {
		t.Fatalf("reconcileLostJobs on a closed store = %v, want ErrStoreClosed", err)
	}
}

// A job this manager is still running is not lost.
func TestReconcileLostJobsLeavesLiveJobRunning(t *testing.T) {
	t.Parallel()
	f := newLostJobFixture(t, "")
	f.jm.runs.Put(&job.Run{Rec: &jobstore.JobRecord{JobID: f.jobID, Status: jobstore.StatusRunning}})

	if err := f.jm.ReconcileLostJobs(); err != nil {
		t.Fatalf("reconcileLostJobs: %v", err)
	}
	f.assertUntouched(t)
}

func TestReconcileOnRestoreSkipsForwardedChildOwnedJob(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	start := time.Unix(1, 0).UTC()
	f := newRestoredJobFixture(t, dir, "PARENT", jobstore.Event{
		Kind:             jobstore.EventJobStarted,
		JobID:            "job_child_owned",
		Type:             jobstore.JobShell,
		OwnerSessionID:   "CHILD",
		VisibleToSession: "PARENT",
		ParentJobID:      "job_parent_shell",
		StartedAt:        &start,
	})
	f.jm.now = func() time.Time { return time.Unix(100, 0).UTC() }

	if err := f.jm.ReconcileLostJobs(); err != nil {
		t.Fatalf("reconcile lost jobs: %v", err)
	}

	_, rec, err := f.jm.RecordForRead("job_child_owned")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Status != jobstore.StatusRunning {
		t.Fatalf("job_child_owned = %+v, want still running for child owner recovery", rec)
	}
	if len(f.queued) != 0 {
		t.Fatalf("queued notifications = %+v, want none for forwarded child-owned job", f.queued)
	}
}

func TestNewJobManagerClearsUnrestoredActiveWatches(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	start := time.Unix(1, 0).UTC()
	f := newRestoredJobFixture(t, dir, "S1",
		jobstore.Event{Kind: jobstore.EventJobStarted, JobID: "job_lost", Type: jobstore.JobShell, OwnerSessionID: "S1", VisibleToSession: "S1", StartedAt: &start},
		jobstore.Event{
			Kind:    jobstore.EventWatchRegistered,
			WatchID: "watch_lost",
			Watch: &jobstore.WatchEvent{
				Generation:       "wg_lost",
				OwnerSessionID:   "S1",
				VisibleSessionID: "S1",
				Target:           "job_lost",
				ConfigHash:       "hash_lost",
			},
		},
		jobstore.Event{
			Kind:    jobstore.EventWatchRegistered,
			WatchID: "watch_other",
			Watch: &jobstore.WatchEvent{
				Generation:       "wg_other",
				OwnerSessionID:   "S1",
				VisibleSessionID: "S1",
				Target:           "job_other",
				ConfigHash:       "hash_other",
			},
		},
	)

	watches, err := f.jm.Store().LoadWatches()
	if err != nil {
		t.Fatal(err)
	}
	if w := watches["watch_lost"]; w == nil || w.Active || w.EndReason != "runtime_lost" {
		t.Fatalf("watch_lost = %+v, want inactive runtime_lost", w)
	}
	if w := watches["watch_other"]; w == nil || w.Active || w.EndReason != "runtime_lost" {
		t.Fatalf("watch_other = %+v, want inactive runtime_lost", w)
	}
}

func TestRestoreHistoricalWatchesNormalizesCallerToSelf(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sid := "02wMz5TxvEMoJEDTDGOTi1"
	now := time.Now()
	// Historical watch registered with Target: "caller" and cleared.
	s1cov_writeJobLog(t, stateDir, sid,
		jobstore.Event{
			Kind:    jobstore.EventWatchRegistered,
			TS:      now,
			WatchID: "watch_caller_hist",
			Watch: &jobstore.WatchEvent{
				Generation:       "wg_1",
				OwnerSessionID:   sid,
				VisibleSessionID: sid,
				Target:           "caller",
				ConfigHash:       "cfg1",
				Condition:        "assistant.tool",
				Deliveries:       1,
			},
		},
		jobstore.Event{
			Kind:    jobstore.EventWatchCleared,
			TS:      now,
			WatchID: "watch_caller_hist",
			Watch: &jobstore.WatchEvent{
				Generation: "wg_1",
				EndReason:  "cleared",
				Deliveries: 1,
			},
		},
	)

	// Reopen job manager from disk
	jm, err := New(stateDir, sid, func(delivery.JobNotification) {})
	if err != nil {
		t.Fatalf("newJobManager: %v", err)
	}
	defer jm.CloseRuntimeState(t.Context())

	inspected := jm.InspectWatchByID("watch_caller_hist")
	if inspected.WatchID != "watch_caller_hist" || inspected.Watching {
		t.Fatalf("inspected = %+v, want watch_caller_hist not watching", inspected)
	}
	if inspected.Source != "self" {
		t.Fatalf("inspected.Source = %q, want self (not caller)", inspected.Source)
	}
	if inspected.Deliveries != 1 {
		t.Fatalf("inspected.Deliveries = %d, want 1", inspected.Deliveries)
	}

	recent := jm.RecentWatchSummaries()
	if len(recent) != 1 {
		t.Fatalf("recentWatchSummaries returned %d entries, want 1", len(recent))
	}
	if recent[0].Source != "self" {
		t.Fatalf("recent[0].Source = %q, want self (not caller)", recent[0].Source)
	}
	if recent[0].Deliveries != 1 {
		t.Fatalf("recent[0].Deliveries = %d, want 1", recent[0].Deliveries)
	}
}

func TestRestoreHistoricalWatchesEndedSeqAndTimestamp(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sid := "02wMz5TxvEMoJEDTDGOTi2"
	t0 := time.Date(2026, 8, 1, 10, 0, 0, 0, time.UTC)
	t1 := time.Date(2026, 8, 1, 11, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC) // w_late ends here
	t3 := time.Date(2026, 8, 1, 13, 0, 0, 0, time.UTC) // w_early ends here (later!)
	t4 := time.Date(2026, 8, 1, 14, 0, 0, 0, time.UTC) // runtime_lost

	s1cov_writeJobLog(t, stateDir, sid,
		// w_early registered first
		jobstore.Event{Kind: jobstore.EventWatchRegistered, TS: t0, WatchID: "w_early", Watch: &jobstore.WatchEvent{Generation: "g1", OwnerSessionID: sid, VisibleSessionID: sid, Target: "job_a", ConfigHash: "cfgA", Config: &jobstore.WatchConfigSnapshot{Note: "; events: [communicate]"}}},
		// w_late registered second
		jobstore.Event{Kind: jobstore.EventWatchRegistered, TS: t1, WatchID: "w_late", Watch: &jobstore.WatchEvent{Generation: "g2", OwnerSessionID: sid, VisibleSessionID: sid, Target: "job_b", ConfigHash: "cfgB"}},
		// w_lost registered
		jobstore.Event{Kind: jobstore.EventWatchRegistered, TS: t1, WatchID: "w_lost", Watch: &jobstore.WatchEvent{Generation: "g3", OwnerSessionID: sid, VisibleSessionID: sid, Target: "job_c", ConfigHash: "cfgC"}},
		// w_late cleared first
		jobstore.Event{Kind: jobstore.EventWatchCleared, TS: t2, WatchID: "w_late", Watch: &jobstore.WatchEvent{Generation: "g2", EndReason: "cleared"}},
		// w_early cleared second (ends later)
		jobstore.Event{Kind: jobstore.EventWatchCleared, TS: t3, WatchID: "w_early", Watch: &jobstore.WatchEvent{Generation: "g1", EndReason: "completed"}},
		// w_lost cleared with runtime_lost
		jobstore.Event{Kind: jobstore.EventWatchCleared, TS: t4, WatchID: "w_lost", Watch: &jobstore.WatchEvent{Generation: "g3", EndReason: "runtime_lost"}},
	)

	// Reopen job manager from disk
	jm, err := New(stateDir, sid, func(delivery.JobNotification) {})
	if err != nil {
		t.Fatalf("newJobManager: %v", err)
	}
	defer jm.CloseRuntimeState(t.Context())

	recent := jm.RecentWatchSummaries()
	// w_lost should NOT be in the history ring; only w_early and w_late
	if len(recent) != 2 {
		t.Fatalf("recentWatchSummaries length = %d, want 2 (runtime_lost excluded): %+v", len(recent), recent)
	}
	// recent is latest-first: w_early ended at t3, w_late ended at t2
	if recent[0].ID != "w_early" || recent[1].ID != "w_late" {
		t.Fatalf("recent watches ordering = [%s, %s], want [w_early, w_late]", recent[0].ID, recent[1].ID)
	}
	// Timestamps must match the durable event TS, not restart time
	wantT3 := t3.Format(time.RFC3339Nano)
	wantT2 := t2.Format(time.RFC3339Nano)
	if recent[0].EndedAt != wantT3 {
		t.Fatalf("recent[0].EndedAt = %q, want %q", recent[0].EndedAt, wantT3)
	}
	if recent[1].EndedAt != wantT2 {
		t.Fatalf("recent[1].EndedAt = %q, want %q", recent[1].EndedAt, wantT2)
	}

	// Inspect w_early retains exact EndedAt timestamp
	inspected := jm.InspectWatchByID("w_early")
	if inspected.EndedAt != wantT3 {
		t.Fatalf("inspected.EndedAt = %q, want %q", inspected.EndedAt, wantT3)
	}
	if inspected.Note != "; events: [communicate]" {
		t.Fatalf("inspected.Note = %q, want %q", inspected.Note, "; events: [communicate]")
	}

	// runtime_lost watch does not enter history
	if lost := jm.InspectWatchByID("w_lost"); lost.Watching || lost.Source != "" || lost.EndReason != "" {
		t.Fatalf("runtime_lost watch entered history: %+v", lost)
	}
}

// A restore step that fails leaves no manager behind and closes the journal it
// opened, and a later step never runs after an earlier one failed.
func TestNewJobManagerClosesStoreWhenARestoreStepFails(t *testing.T) {
	t.Parallel()
	want := errors.New("restore step fault")
	ok := func(*Manager) error { return nil }
	fail := func(*Manager) error { return want }
	for _, tc := range []struct {
		name                     string
		restorePending, clearing func(*Manager) error
		clearingRuns             bool
	}{
		{name: "pending_restore", restorePending: fail, clearing: ok},
		{name: "watch_clearing", restorePending: ok, clearing: fail, clearingRuns: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var opened *jobstore.Store
			openStore := func(path string) (*jobstore.Store, error) {
				store, err := jobstore.OpenNoSync(path)
				opened = store
				return store, err
			}
			clearingRan := false
			clearing := func(jm *Manager) error {
				clearingRan = true
				return tc.clearing(jm)
			}
			jm, err := NewWithRestore(t.TempDir(), "restore-fault", nil, openStore, jobstore.CreateOutputNoSync, tc.restorePending, clearing)
			if jm != nil || !errors.Is(err, want) {
				t.Fatalf("newJobManagerWithRestore = (%v, %v), want no manager and the fault", jm, err)
			}
			if clearingRan != tc.clearingRuns {
				t.Fatalf("watch clearing ran = %v, want %v", clearingRan, tc.clearingRuns)
			}
			if err := opened.Append(jobstore.Event{Kind: jobstore.EventJobStarted, JobID: "after"}); !errors.Is(err, jobstore.ErrStoreClosed) {
				t.Fatalf("append to the abandoned store = %v, want ErrStoreClosed", err)
			}
		})
	}
}

// The restore steps that read the journal report its failure instead of
// proceeding as if there were nothing to restore.
func TestJobRestoreStepsReturnClosedStoreFault(t *testing.T) {
	t.Parallel()
	steps := map[string]func(*Manager) error{
		"clear_unrestored_watches": (*Manager).clearUnrestoredActiveWatches,
		"arm_pending_terminal":     (*Manager).ArmPendingTerminalNotifications,
	}
	for name, step := range steps {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			jm := newTestJM(t)
			if err := jm.CloseStoreOnly(); err != nil {
				t.Fatal(err)
			}
			if err := step(jm); !errors.Is(err, jobstore.ErrStoreClosed) {
				t.Fatalf("%s on a closed store = %v, want ErrStoreClosed", name, err)
			}
		})
	}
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

	if err := f.jm.ArmPendingTerminalNotifications(); !errors.Is(err, want) {
		t.Fatalf("armPendingTerminalNotifications = %v, want the append fault", err)
	}
	if len(f.notifications) != 0 {
		t.Fatalf("notifications = %+v, want none before the notice is journaled", f.notifications)
	}
	rec, err := f.jm.LoadStoredJob(f.jobID)
	if err != nil {
		t.Fatal(err)
	}
	if got := rec.NotifyState; got != jobstore.NotifyNotArmed {
		t.Fatalf("notify state = %q, want not armed so the next restore retries", got)
	}
}

// finalizeFixture is a job manager with one running shell job and a record of
// the completion notices it enqueued and the events it forwarded to a parent.
type finalizeFixture struct {
	jm        *Manager
	jobID     string
	notices   []delivery.JobNotification
	forwarded []jobstore.Event
}

func newFinalizeFixture(t *testing.T) *finalizeFixture {
	t.Helper()
	f := &finalizeFixture{jm: newTestJM(t)}
	f.jm.enqueue = func(n delivery.JobNotification) { f.notices = append(f.notices, n) }
	rec, err := createTestShell(f.jm, createShellOpts{Command: "sleep"})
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

func (f *finalizeFixture) stillRunning() bool {
	_, live := f.jm.JobDone(f.jobID)
	return live
}

func (f *finalizeFixture) complete() error {
	code := 0
	return f.jm.Finalize(f.jobID, jobstore.StatusCompleted, "exit_zero", &code)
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
					return f.jm.FinalizeKeptSync(run, jobstore.StatusCompleted, "exit_zero", &code)
				}
			}

			if err := finalize(); !errors.Is(err, want) {
				t.Fatalf("finalize = %v, want the forward fault", err)
			}
			journaled, err := f.jm.LoadStoredJob(f.jobID)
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
			rec, err := f.jm.LoadStoredJob(f.jobID)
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

	rec, err := f.jm.Stop(f.jobID)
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

	if err := f.jm.FinalizeKeptSync(run, jobstore.StatusCompleted, "exit_zero", &code); !errors.Is(err, want) {
		t.Fatalf("finalizeKeptSync = %v, want the registry fault", err)
	}
	if !f.stillRunning() {
		t.Fatal("registry fault removed the job from the running set")
	}
	failing = false
	if err := f.jm.FinalizeKeptSync(run, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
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
	if _, err := f.jm.Stop("job_missing"); !errors.Is(err, jobview.ErrNotFound) {
		t.Fatalf("stop of an unknown job = %v, want job not found", err)
	}
	if err := f.jm.CloseStoreOnly(); err != nil {
		t.Fatal(err)
	}
	if _, err := f.jm.Stop("job_missing"); !errors.Is(err, jobstore.ErrStoreClosed) {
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
	rec, err := createTestShell(jm, createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	jobID := rec.JobID
	code := 0
	if err := jm.FinalizeKeptSync(runningJobByID(t, jm, jobID), jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("finalizeKeptSync: %v", err)
	}
	// The job should be finalized and removed from running.
	if _, stillRunning := jm.JobDone(jobID); stillRunning {
		t.Fatal("job should be removed from running after a kept finalize")
	}
	_, got, err := jm.RecordForRead(jobID)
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
	r := StopReceipt{manager: newTestJM(t), jobID: "job_nil"}
	err := r.Wait()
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
	rec, err := createTestShell(jm, createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	run := runningJobByID(t, jm, rec.JobID)
	r := StopReceipt{manager: jm, jobID: rec.JobID, run: run}
	// Close done as durable immediately (deterministic, no sleep).
	run.CloseDoneDurable()
	if err := r.Wait(); err != nil {
		t.Fatalf("durable wait: %v", err)
	}
}

// TestCovJobStopReceiptWait_Abandoned covers a non-durable (abandoned) completion.
func TestCovJobStopReceiptWait_Abandoned(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, err := createTestShell(jm, createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	run := runningJobByID(t, jm, rec.JobID)
	r := StopReceipt{manager: jm, jobID: rec.JobID, run: run}
	run.CloseDoneAbandoned()
	err = r.Wait()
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

	stopped, receipts, err := jm.StopRunningWithReceipts()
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
	if _, live := jm.JobDone("job_not_durable"); !live {
		t.Fatal("non-durable run was removed from running")
	}
}

// A forwarded completion notice raises a local notification only for a job this
// session owns; a descendant's job, an unknown job, and a forward the journal
// cannot record raise none.
func TestForwardEventNotifiesOnlyForJobsTheSessionOwns(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []string
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n.JobID) }
	journalJobRecord(t, jm, "job-own", jm.SessionID(), "", jobstore.StatusCompleted, "exit_zero", "gen-own")
	journalJobRecord(t, jm, "job-descendant", "child-session", "delegate-job", jobstore.StatusCompleted, "exit_zero", "gen-desc")
	pending := func(jobID, gen string) jobstore.Event {
		return jobstore.Event{Kind: jobstore.EventJobNotificationPending, TS: agenttest.ClockStart(), JobID: jobID, TerminalGen: gen}
	}

	if err := jm.ForwardEvent(pending("job-own", "gen-own")); err != nil {
		t.Fatalf("forward of an owned job's notice: %v", err)
	}
	if !slices.Equal(notified, []string{"job-own"}) {
		t.Fatalf("notified %v, want the owned job once", notified)
	}
	if err := jm.ForwardEvent(pending("job-descendant", "gen-desc")); err != nil {
		t.Fatalf("forward of a descendant's notice: %v", err)
	}
	if err := jm.ForwardEvent(pending("job-unknown", "gen-unknown")); err != nil {
		t.Fatalf("forward of an unknown job's notice: %v", err)
	}
	if !slices.Equal(notified, []string{"job-own"}) {
		t.Fatalf("notified %v, want only the owned job", notified)
	}
	if err := jm.CloseStoreOnly(); err != nil {
		t.Fatal(err)
	}
	if err := jm.ForwardEvent(pending("job-own", "gen-own-2")); !errors.Is(err, jobstore.ErrStoreClosed) {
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
	if err := jm.CloseStoreOnly(); err != nil {
		t.Fatal(err)
	}
	if err := jm.ForwardEvent(jobstore.Event{Kind: jobstore.EventJobNotificationDelivered, TS: agenttest.ClockStart(), JobID: "job-a"}); !errors.Is(err, jobstore.ErrStoreClosed) {
		t.Fatalf("forward to a closed journal = %v, want ErrStoreClosed", err)
	}

	racing := newTestJM(t)
	racing.enqueue = func(delivery.JobNotification) { notified++ }
	forwardEventAfterAppend = func(got *Manager) {
		if got == racing {
			_ = got.CloseStoreOnly()
		}
	}
	t.Cleanup(func() { forwardEventAfterAppend = nil })
	err := racing.ForwardEvent(jobstore.Event{Kind: jobstore.EventJobNotificationPending, TS: agenttest.ClockStart(), JobID: "job-a", TerminalGen: "gen-a"})
	if !errors.Is(err, jobstore.ErrStoreClosed) {
		t.Fatalf("forward whose journal closes after the append = %v, want ErrStoreClosed", err)
	}
	if notified != 0 {
		t.Fatalf("raised %d notifications for forwards that failed", notified)
	}
}

// Closing the runtime cancels every running job and signals it, and a watch
// teardown that cannot be journaled is reported to the caller rather than
// swallowed.
func TestCloseRuntimeStateCancelsRunningJobsAndReportsTeardownFault(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		fault error
	}{
		{name: "clean"},
		{name: "teardown_fault", fault: errors.New("teardown append fault")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jm := newTestJM(t)
			if tc.fault != nil {
				jm.appendTeardown = func([]watchSendTerminalSnapshot, []watchConfigTerminalSnapshot) error { return tc.fault }
			}
			signals := 0
			run := job.NewRun(&jobstore.JobRecord{JobID: "closing", Status: jobstore.StatusRunning}, nil, func() { signals++ })
			run.CloseDone()
			jm.runs.Put(run)

			err := jm.CloseRuntimeState(context.Background())
			if tc.fault == nil && err != nil {
				t.Fatalf("closeRuntimeState = %v, want success", err)
			}
			if tc.fault != nil && !errors.Is(err, tc.fault) {
				t.Fatalf("closeRuntimeState = %v, want the teardown fault", err)
			}
			if run.StopStatus != jobstore.StatusCancelled || run.StopReason != "stopped_by_parent" || signals != 1 {
				t.Fatalf("running job stop = %q/%q after %d signals, want cancelled/stopped_by_parent after 1", run.StopStatus, run.StopReason, signals)
			}
		})
	}
}

// Abandoning the running jobs always releases whoever waits on them and empties
// the running set, and when its watch cleanup cannot be journaled the model is
// told through a watch notice.
func TestAbandonRunningJobsReleasesWaitersAndReportsCleanupFault(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		fault       error
		wantNotices int
	}{
		{name: "clean"},
		{name: "cleanup_fault", fault: errors.New("abandon cleanup fault"), wantNotices: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jm := newTestJM(t)
			var notices []delivery.JobNotification
			jm.enqueue = func(n delivery.JobNotification) { notices = append(notices, n) }
			if tc.fault != nil {
				jm.appendAbandonSnapshots = func([]watchSendTerminalSnapshot) ([]watchSendTerminalSnapshot, error) { return nil, tc.fault }
			}
			var waiters []<-chan struct{}
			for _, id := range []string{"abandoned-a", "abandoned-b"} {
				run := job.NewRun(&jobstore.JobRecord{JobID: id}, nil, nil)
				waiters = append(waiters, run.Done())
				jm.runs.Put(run)
			}

			jm.AbandonRunningJobs()

			for i, done := range waiters {
				select {
				case <-done:
				default:
					t.Fatalf("job %d was not released", i)
				}
			}
			if jm.HasLiveRuns() {
				t.Fatal("running set is not empty after abandon, want none")
			}
			if len(notices) != tc.wantNotices || (len(notices) == 1 && !notices[0].IsWatch()) {
				t.Fatalf("notices = %+v, want %d watch notices", notices, tc.wantNotices)
			}
		})
	}
}

// journalFinishedJob records a finished shell job whose output lives at path
// and which the record says holds recordedBytes bytes of it.
func journalFinishedJob(t *testing.T, jm *Manager, jobID, path string, recordedBytes int64) {
	t.Helper()
	started := agenttest.ClockStart()
	if err := jm.appendJobEvents([]jobstore.Event{
		{Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell, OwnerSessionID: jm.SessionID(), VisibleToSession: jm.SessionID(), StartedAt: &started, OutputPath: path},
		{Kind: jobstore.EventJobFinished, TS: started, JobID: jobID, Status: jobstore.StatusCompleted, EndedAt: &started, OutputBytes: recordedBytes, TerminalGen: "tg-" + jobID},
	}); err != nil {
		t.Fatal(err)
	}
}

// Every way of reading a job's output refuses to serve output the job record
// does not vouch for, and says plainly when the job or the store is gone.
func TestReadJobOutputRefusesUnreadableOrUnvouchedOutput(t *testing.T) {
	t.Parallel()
	const written = "abc"
	readers := map[string]func(*Manager, string) (string, error){
		"tail": func(jm *Manager, id string) (string, error) {
			content, _, _, err := jm.ReadOutput(id, 10)
			return content, err
		},
		"head": func(jm *Manager, id string) (string, error) {
			content, _, _, err := jm.ReadOutputFromHead(id, 10)
			return content, err
		},
		"head_and_tail": func(jm *Manager, id string) (string, error) {
			parts, err := jm.ReadOutputHeadTail(id, 10, 5, 5)
			return parts.Head, err
		},
	}
	for name, read := range readers {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			jm := newTestJM(t)
			vouched := filepath.Join(t.TempDir(), "vouched.log")
			unvouched := filepath.Join(t.TempDir(), "unvouched.log")
			for _, path := range []string{vouched, unvouched} {
				if err := os.WriteFile(path, []byte(written), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			journalFinishedJob(t, jm, "vouched", vouched, int64(len(written)))
			journalFinishedJob(t, jm, "unvouched", unvouched, 99)

			if got, err := read(jm, "vouched"); err != nil || got != written {
				t.Fatalf("read of a vouched job = (%q, %v), want (%q, nil)", got, err, written)
			}
			if got, err := read(jm, "unvouched"); err == nil || errors.Is(err, jobview.ErrNotFound) || got != "" {
				t.Fatalf("read of output the record does not vouch for = (%q, %v), want an error and no content", got, err)
			}
			if _, err := read(jm, "missing"); !errors.Is(err, jobview.ErrNotFound) {
				t.Fatalf("read of an unknown job = %v, want job not found", err)
			}
			if err := jm.CloseStoreOnly(); err != nil {
				t.Fatal(err)
			}
			if _, err := read(jm, "vouched"); !errors.Is(err, jobstore.ErrStoreClosed) {
				t.Fatalf("read after the store closed = %v, want ErrStoreClosed", err)
			}
		})
	}
}

// Closed job output is read through one opened regular file, never through a
// symlink planted at the output path.
func TestReadOutputRefusesASymlinkedOutputFile(t *testing.T) {
	jm := newTestJM(t)
	t.Cleanup(func() { _ = jm.Close() })
	const jobID = "job_symlinked_output"
	target := filepath.Join(t.TempDir(), "elsewhere.log")
	if err := os.WriteFile(target, []byte("not this job's output\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	outputPath := filepath.Join(jm.Dir(), "jobs", jobID+".log")
	if err := os.MkdirAll(filepath.Dir(outputPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, outputPath); err != nil {
		t.Fatal(err)
	}
	start := time.Unix(1, 0).UTC()
	if err := jm.Store().Append(jobstore.Event{
		Kind: jobstore.EventJobStarted, JobID: jobID, Type: jobstore.JobShell, Status: jobstore.StatusRunning,
		OwnerSessionID: jobtest.OwnerSessionID, VisibleToSession: jobtest.OwnerSessionID, StartedAt: &start, OutputPath: outputPath,
	}); err != nil {
		t.Fatal(err)
	}

	if content, _, _, err := jm.ReadOutput(jobID, 1024); err == nil {
		t.Fatalf("readOutput through a symlink = %q, nil; want an error", content)
	}
	if content, _, _, err := jm.ReadOutputFromHead(jobID, 1024); err == nil {
		t.Fatalf("readOutputFromHead through a symlink = %q, nil; want an error", content)
	}
}

// A finished job's output file that grew past the lifetime total its record
// pins is refused rather than served with the extra bytes.
func TestReadOutputFromHeadLiveAndStorePaths(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	if _, err := jm.AppendJobOutput(rec.JobID, runningJobByID(t, jm, rec.JobID).Output, []byte("hello world\nsecond line\n")); err != nil {
		t.Fatalf("append: %v", err)
	}
	// Live running path.
	content, total, truncated, err := jm.ReadOutputFromHead(rec.JobID, 5)
	if err != nil {
		t.Fatalf("readOutputFromHead live: %v", err)
	}
	if content != "hello" {
		t.Fatalf("content = %q, want 'hello'", content)
	}
	if total != int64(len("hello world\nsecond line\n")) {
		t.Fatalf("total = %d, want %d", total, len("hello world\nsecond line\n"))
	}
	if !truncated {
		t.Fatal("should be truncated")
	}

	// Store-only path after finalize.
	code := 0
	if err := jm.Finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	content, total, truncated, err = jm.ReadOutputFromHead(rec.JobID, 100)
	if err != nil {
		t.Fatalf("readOutputFromHead store: %v", err)
	}
	if content != "hello world\nsecond line\n" {
		t.Fatalf("content = %q", content)
	}
	if truncated {
		t.Fatal("should not be truncated when reading full content")
	}
	if total != int64(len("hello world\nsecond line\n")) {
		t.Fatalf("total = %d, want %d", total, len("hello world\nsecond line\n"))
	}

	// Not found.
	_, _, _, err = jm.ReadOutputFromHead("job_missing", 100)
	if err == nil {
		t.Fatal("missing job should error")
	}
}

// TestReadOutputHeadTailReportsBytesDroppedByTheRetentionCap covers the dropped
// byte count the terminal excerpt reports: the same pruned count reads back from
// the live store and from the closed file, and an unpruned job reports none.
func TestReadOutputHeadTailReportsBytesDroppedByTheRetentionCap(t *testing.T) {
	t.Parallel()
	const retentionCap = 64
	jm := newTestJM(t)
	jm.createOutput = func(path string, _ int64) (*jobstore.OutputStore, error) {
		return jobstore.CreateOutputNoSync(path, retentionCap)
	}
	pruned, err := createTestShell(jm, createShellOpts{Command: "pruned"})
	if err != nil {
		t.Fatalf("create pruned job: %v", err)
	}
	unpruned, err := createTestShell(jm, createShellOpts{Command: "unpruned"})
	if err != nil {
		t.Fatalf("create unpruned job: %v", err)
	}
	payload := strings.Repeat("discard-", 24) + "retained\n"
	if _, err := jm.AppendJobOutput(pruned.JobID, runningJobByID(t, jm, pruned.JobID).Output, []byte(payload)); err != nil {
		t.Fatalf("append pruned payload: %v", err)
	}
	if _, err := jm.AppendJobOutput(unpruned.JobID, runningJobByID(t, jm, unpruned.JobID).Output, []byte("short\n")); err != nil {
		t.Fatalf("append unpruned payload: %v", err)
	}
	read := func(jobID string) jobview.OutputExcerpt {
		t.Helper()
		parts, err := jm.ReadOutputHeadTail(jobID, retentionCap, retentionCap, retentionCap)
		if err != nil {
			t.Fatalf("readOutputHeadTail(%s): %v", jobID, err)
		}
		return parts
	}

	live := read(pruned.JobID)
	if live.RetainedStart <= 0 || live.RetainedStart >= int64(len(payload)) || live.TotalBytes != int64(len(payload)) {
		t.Fatalf("live parts = %+v, want a positive dropped count inside %d total bytes", live, len(payload))
	}
	code := 0
	for _, id := range []string{pruned.JobID, unpruned.JobID} {
		if err := jm.Finalize(id, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
			t.Fatalf("finalize %s: %v", id, err)
		}
	}
	if closed := read(pruned.JobID); closed.RetainedStart != live.RetainedStart || closed.TotalBytes != live.TotalBytes {
		t.Fatalf("closed parts = %+v, want the live retainedStart %d and total %d", closed, live.RetainedStart, live.TotalBytes)
	}
	if closed := read(unpruned.JobID); closed.RetainedStart != 0 {
		t.Fatalf("unpruned closed parts = %+v, want no dropped bytes", closed)
	}
}

// --- moved from job_watch_hub_roster_test.go ---

func rosterTestWatch(t *testing.T) (*Manager, string) {
	t.Helper()
	jm := newTestJM(t)
	t.Cleanup(func() { _ = jm.Close() })
	result, err := jm.ConfigureHubRosterWatch(context.Background(), "local:manager", "")
	if err != nil {
		t.Fatal(err)
	}
	return jm, result.WatchID
}

func TestHubRosterWatchSnapshot(t *testing.T) {
	t.Parallel()
	jm, id := rosterTestWatch(t)
	registered := 0
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Kind == jobstore.EventWatchRegistered && event.Watch != nil && event.Watch.Config != nil {
			registered++
			if event.Watch.Target != HubRosterWatchKey || event.Watch.Config.Source != "top_level" {
				t.Fatalf("aggregate watch identity=%+v", event.Watch)
			}
		}
	}
	if registered != 1 {
		t.Fatalf("registered watches=%d, want one", registered)
	}
	if err := jm.OnHubRoster(id, rosterUpdate(1, true, rosterEntry("local:a", "new"), rosterEntry("local:b", "needs_you"))); err != nil {
		t.Fatal(err)
	}
	got := rosterTestEvents(t, jm, id)
	if len(got) != 1 || len(rosterFrameEntries(t, got[0].Frame)) != 2 {
		t.Fatalf("snapshot deliveries=%+v", got)
	}
	line := rosterFrameField(got[0].Frame, "roster_events: ")
	var raw []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		t.Fatal(err)
	}
	for _, flag := range []string{"askPending", "awaitingAnswer", "approvalPending", "needsResponse"} {
		if string(raw[0][flag]) != "false" {
			t.Fatalf("snapshot omitted explicit false %s: %s", flag, line)
		}
	}
}

// A session paused in send_and_await_answer needs a person without holding an
// ask_user question or a legacy needs_response rest. The roster frame says so
// with awaitingAnswer, and keeps the other two flags explicitly false so a
// Manager cannot read overlap where there is none.
func TestHubRosterWatchCarriesAwaitingAnswer(t *testing.T) {
	t.Parallel()
	jm, id := rosterTestWatch(t)
	want := appwire.RosterEvent{Ref: "local:worker", Title: "A worker", Level: "needs_you", AwaitingAnswer: true, Kind: "needs_you"}
	if err := jm.OnHubRoster(id, rosterUpdate(1, true, want)); err != nil {
		t.Fatal(err)
	}
	got := rosterTestEvents(t, jm, id)
	if len(got) != 1 || len(rosterFrameEntries(t, got[0].Frame)) != 1 {
		t.Fatalf("roster deliveries=%+v", got)
	}
	line := rosterFrameField(got[0].Frame, "roster_events: ")
	var raw []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		t.Fatal(err)
	}
	if string(raw[0]["awaitingAnswer"]) != "true" {
		t.Fatalf("awaitingAnswer = %s, want an explicit true", raw[0]["awaitingAnswer"])
	}
	if string(raw[0]["askPending"]) != "false" || string(raw[0]["needsResponse"]) != "false" {
		t.Fatalf("frame = %s, want askPending and needsResponse explicitly false", line)
	}
}

func TestHubRosterWatchQueuedNotifications(t *testing.T) {
	t.Parallel()
	jm, id := rosterTestWatch(t)
	notifications := make(chan delivery.JobNotification, 3)
	jm.enqueue = func(n delivery.JobNotification) { notifications <- n }
	for _, update := range []appwire.SessionWatchUpdate{
		rosterUpdate(1, true, rosterEntry("local:a", "new")),
		rosterUpdate(2, false, rosterEntry("local:b", "error")),
		rosterUpdate(2, false, rosterEntry("local:c", "new")),
	} {
		if err := jm.OnHubRoster(id, update); err != nil {
			t.Fatal(err)
		}
	}
	if len(notifications) != 2 {
		t.Fatalf("queued notifications=%d, want snapshot and delta only", len(notifications))
	}
	for i := range 2 {
		n := <-notifications
		if n.Kind != delivery.JobNotificationKindWatch || n.WatchSend == nil {
			t.Fatalf("notification %d is not a watch-send wake: %+v", i, n)
		}
	}
}

func TestHubRosterWatchDelta(t *testing.T) {
	t.Parallel()
	jm, id := rosterTestWatch(t)
	if err := jm.OnHubRoster(id, rosterUpdate(1, true, rosterEntry("local:a", "new"))); err != nil {
		t.Fatal(err)
	}
	if err := jm.OnHubRoster(id, rosterUpdate(2, false, rosterEntry("local:b", "needs_you"))); err != nil {
		t.Fatal(err)
	}
	got := rosterTestEvents(t, jm, id)
	if len(got) != 2 || len(rosterFrameEntries(t, got[1].Frame)) != 2 || rosterFrameEntries(t, got[1].Frame)[1].Ref != "local:b" {
		t.Fatalf("delta deliveries=%+v", got)
	}
}

func TestHubRosterWatchActionableDeltaSameEntry(t *testing.T) {
	t.Parallel()
	jm, id := rosterTestWatch(t)
	if err := jm.OnHubRoster(id, rosterUpdate(1, true, rosterEntry("local:a", "new"))); err != nil {
		t.Fatal(err)
	}
	if err := jm.OnHubRoster(id, rosterUpdate(2, false, rosterEntry("local:a", "needs_you"))); err != nil {
		t.Fatal(err)
	}
	got := rosterTestEvents(t, jm, id)
	if len(got) != 2 || len(rosterFrameEntries(t, got[1].Frame)) != 1 || rosterFrameEntries(t, got[1].Frame)[0].Kind != "needs_you" {
		t.Fatalf("actionable delta deliveries=%+v", got)
	}
}

func TestHubRosterWatchDedup(t *testing.T) {
	t.Parallel()
	jm, id := rosterTestWatch(t)
	if err := jm.OnHubRoster(id, rosterUpdate(2, true, rosterEntry("local:a", "new"))); err != nil {
		t.Fatal(err)
	}
	if err := jm.OnHubRoster(id, rosterUpdate(2, false, rosterEntry("local:b", "error"))); err != nil {
		t.Fatal(err)
	}
	if got := rosterTestEvents(t, jm, id); len(got) != 1 {
		t.Fatalf("duplicate revision deliveries=%+v", got)
	}
}

func TestHubRosterWatchRebind(t *testing.T) {
	t.Parallel()
	jm, id := rosterTestWatch(t)
	if err := jm.OnHubRoster(id, rosterUpdate(10, true, rosterEntry("local:a", "new"), rosterEntry("local:gone", "idle"))); err != nil {
		t.Fatal(err)
	}
	next, err := jm.ConfigureHubRosterWatch(context.Background(), "local:manager", "")
	if err != nil || next.WatchID != id {
		t.Fatalf("rebind config=%+v err=%v", next, err)
	}
	jm.ResetHubRosterRevision(id)
	if err := jm.OnHubRoster(id, rosterUpdate(1, true, rosterEntry("local:a", "new"), rosterEntry("local:b", "new"))); err != nil {
		t.Fatal(err)
	}
	got := rosterTestEvents(t, jm, id)
	if len(got) != 2 || len(rosterFrameEntries(t, got[1].Frame)) != 3 {
		t.Fatalf("rebind deliveries=%+v", got)
	}
	refs := map[string]string{}
	for _, entry := range rosterFrameEntries(t, got[1].Frame) {
		refs[entry.Ref] = entry.Kind
	}
	if refs["local:a"] != "new" || refs["local:b"] != "new" || refs["local:gone"] != "disappeared" || len(refs) != 3 {
		t.Fatalf("rebind changes=%+v", refs)
	}
}

func TestHubRosterWatchResync(t *testing.T) {
	t.Parallel()
	jm, id := rosterTestWatch(t)
	if err := jm.OnHubRoster(id, rosterUpdate(1, true, rosterEntry("local:a", "new"))); err != nil {
		t.Fatal(err)
	}
	if err := jm.OnHubRoster(id, appwire.SessionWatchUpdate{Roster: &appwire.SessionRosterUpdate{Revision: 2, Resync: true}}); err != nil {
		t.Fatal(err)
	}
	got := rosterTestEvents(t, jm, id)
	if len(got) != 2 || strings.Contains(got[1].Frame, "roster_events:") || strings.Contains(got[1].Frame, "local:a") {
		t.Fatalf("resync deliveries=%+v", got)
	}
	if err := jm.OnHubRoster(id, appwire.SessionWatchUpdate{Roster: &appwire.SessionRosterUpdate{Revision: 4, Resync: true}}); err != nil {
		t.Fatal(err)
	}
	if got := rosterTestEvents(t, jm, id); len(got) != 2 {
		t.Fatalf("repeated resync notices=%d, want one", len(got)-1)
	}
	if err := jm.OnHubRoster(id, rosterUpdate(5, false, rosterEntry("local:b", "new"))); err != nil {
		t.Fatal(err)
	}
	jm.mu.Lock()
	_, cfg, ok := jm.watchConfigByIDLocked(id)
	baselineCleared := ok && cfg.rosterNeedsResync && cfg.rosterBaseline == nil
	jm.mu.Unlock()
	if !baselineCleared {
		t.Fatal("a partial delta rebuilt the roster baseline after resync")
	}
	if err := jm.OnHubRoster(id, rosterUpdate(6, true, rosterEntry("local:restored", "new"))); err != nil {
		t.Fatal(err)
	}
	jm.mu.Lock()
	_, cfg, ok = jm.watchConfigByIDLocked(id)
	restored := ok && !cfg.rosterNeedsResync && len(cfg.rosterBaseline) == 1 && cfg.rosterBaseline["local:restored"].Ref == "local:restored"
	jm.mu.Unlock()
	if !restored {
		t.Fatal("initial snapshot did not replace baseline after resync")
	}
}

func TestHubRosterWatchLargeSnapshotKeepsEntries(t *testing.T) {
	t.Parallel()
	jm, id := rosterTestWatch(t)
	want := rosterEntry("local:"+strings.Repeat("a", watch.TriggerMaxChars), "new")
	if err := jm.OnHubRoster(id, rosterUpdate(1, true, want)); err != nil {
		t.Fatal(err)
	}
	got := rosterTestEvents(t, jm, id)
	if len(got) != 1 || len([]rune(got[0].TriggerReason)) > watch.TriggerMaxChars || len(rosterFrameEntries(t, got[0].Frame)) != 1 || rosterFrameEntries(t, got[0].Frame)[0].Ref != want.Ref {
		t.Fatalf("oversized snapshot notification=%+v", got)
	}
}

const testRosterDroppedRefs = 64

func rosterDropForTest(t *testing.T, frame string) (int, []string) {
	t.Helper()
	count, err := strconv.Atoi(rosterFrameField(frame, "roster_dropped: "))
	if err != nil {
		t.Fatalf("missing structured dropped count: %v", err)
	}
	var refs []string
	if err := json.Unmarshal([]byte(rosterFrameField(frame, "roster_dropped_refs: ")), &refs); err != nil {
		t.Fatal(err)
	}
	if len(refs) > testRosterDroppedRefs || len(refs) > count {
		t.Fatalf("dropped=%d refs=%d", count, len(refs))
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(rosterFrameField(frame, "roster_recovery: ")), &fields); err != nil {
		t.Fatal(err)
	}
	recovery := struct {
		PerRef     []string
		SmallFleet string
		Unlisted   int
	}{
		PerRef:     rosterJSONFieldForTest[[]string](t, fields, "perRef"),
		SmallFleet: rosterJSONFieldForTest[string](t, fields, "smallFleet"),
		Unlisted:   rosterJSONFieldForTest[int](t, fields, "unlisted"),
	}
	if len(recovery.PerRef) != 2 || recovery.PerRef[0] != "job_status" || recovery.PerRef[1] != "read_transcript" || recovery.SmallFleet != "job_list" || recovery.Unlisted != count-len(refs) {
		t.Fatalf("recovery ladder=%+v", recovery)
	}
	return count, refs
}

func TestHubRosterSegmentBoundsWholeEntriesAndCoalescing(t *testing.T) {
	t.Parallel()
	jm, id := rosterTestWatch(t)
	makeBatch := func(prefix string) []appwire.RosterEvent {
		rows := make([]appwire.RosterEvent, 180)
		for i := range rows {
			rows[i] = appwire.RosterEvent{Ref: fmt.Sprintf("remote:%s-%03d", prefix, i), ID: fmt.Sprintf("%s-%03d", prefix, i), Title: strings.Repeat("x", 500), Level: "needs_you", Kind: "needs_you"}
		}
		return rows
	}
	var inputDropped int
	var previousKept int
	var previous string
	for i, prefix := range []string{"a", "b", "c"} {
		rows := makeBatch(prefix)
		soloJM, soloID := rosterTestWatch(t)
		if err := soloJM.OnHubRoster(soloID, rosterUpdate(1, i == 0, rows...)); err != nil {
			t.Fatal(err)
		}
		soloEvents := rosterTestEvents(t, soloJM, soloID)
		soloFrame := soloEvents[0].Frame
		soloDropped, _ := rosterDropForTest(t, soloFrame)
		soloKept := len(rosterFrameEntries(t, soloFrame))
		if err := jm.OnHubRoster(id, rosterUpdate(uint64(i+1), i == 0, rows...)); err != nil {
			t.Fatal(err)
		}
		events := rosterTestEvents(t, jm, id)
		frame := events[len(events)-1].Frame
		if n := utf8.RuneCountInString(rosterSegmentForTest(frame)); n > testRosterSegmentRunes {
			t.Fatalf("batch %d segment=%d runes", i, n)
		}
		kept := rosterFrameEntries(t, frame)
		dropped, refs := rosterDropForTest(t, frame)
		if i == 0 {
			if dropped != len(rows)-len(kept) || len(refs) != testRosterDroppedRefs {
				t.Fatalf("first dropped=%d kept=%d refs=%d", dropped, len(kept), len(refs))
			}
		} else {
			// Every batch has disjoint refs. The already-truncated predecessor's
			// missing entries must remain counted beside this merge's own drops.
			wantDropped := inputDropped + soloDropped + previousKept + soloKept - len(kept)
			if dropped != wantDropped {
				t.Fatalf("merge dropped=%d want=%d", dropped, wantDropped)
			}
			if strings.Count(frame, "\nroster_recovery: ") != 1 {
				t.Fatal("merge did not preserve exactly one recovery field")
			}
		}
		if rosterFrameField(frame, "roster_resync: ") != "" {
			t.Fatal("truncation recovery falsely became authoritative resync")
		}
		if i > 0 && previous != "" {
			// The journal uses the real pending-send coalescer, not a test merger.
			found := false
			for _, row := range kept {
				if strings.HasPrefix(row.Ref, "remote:a-") {
					found = true
				}
			}
			if !found {
				t.Fatal("coalescing discarded the predecessor population")
			}
		}
		inputDropped = dropped
		previousKept = len(kept)
		previous = frame
	}
}

func TestHubRosterWatchCarriesPendingAskSnapshot(t *testing.T) {
	t.Parallel()
	jm, id := rosterTestWatch(t)
	complete, truncated := false, true
	entry := appwire.AttentionEntry{Ref: "local:worker", ID: "thread-token", RosterInstanceID: "instance-token", Level: "needs_you", AskPending: true,
		PendingQuestion:   &appwire.PendingQuestion{Question: "q-token", Count: 3, TurnID: "turn-token", CallID: "call-token", Complete: &complete, Truncated: &truncated},
		AskBootGeneration: "boot-token", AskRevision: 4, CompositeList: []appwire.PendingAskCall{{TurnID: "turn-token", CallID: "call-token"}}, CompositeTotal: 2, CalllessCount: 1, AskPageable: true, PublishedAt: 1700000000123}
	if err := jm.OnHubRoster(id, rosterUpdate(1, true, appwire.RosterEvent{AttentionEntry: entry, Kind: "needs_you"})); err != nil {
		t.Fatal(err)
	}
	sends := rosterTestEvents(t, jm, id)
	if len(sends) != 1 {
		t.Fatalf("pending sends=%d", len(sends))
	}
	rows := rosterFrameEntries(t, sends[0].Frame)
	if len(rows) != 1 || !appwire.EqualAttentionEntry(rows[0].AttentionEntry, entry) {
		t.Fatalf("frame lost ask snapshot: %+v", rows)
	}
}

func TestHubWatchReplacementDropsPendingBeforeRegistration(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	old, err := configureHubWatch(jm, "local:worker", "instance", "boot", "local:manager", []string{"question"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := onHubObservation(jm, old.WatchID, appwire.SessionWatchUpdate{Event: "question", Metadata: appwire.SessionObservationMetadata{Ref: "local:worker", InstanceID: "instance", GenerationID: "boot", EntryID: "question", CausalKnown: true}}); err != nil {
		t.Fatal(err)
	}
	next, err := configureHubWatch(jm, "local:worker", "instance", "boot", "local:manager", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	var pending, dropped, cleared, registered int64
	for _, e := range loadJobStoreEvents(t, jm) {
		switch e.Kind {
		case jobstore.EventWatchSendPending:
			pending = e.Seq
		case jobstore.EventWatchSendDropped:
			dropped = e.Seq
		case jobstore.EventWatchCleared:
			cleared = e.Seq
		case jobstore.EventWatchRegistered:
			if e.WatchID == next.WatchID {
				registered = e.Seq
			}
		}
	}
	if pending == 0 || dropped <= pending || registered <= dropped || cleared <= registered {
		t.Fatalf("replacement journal order pending=%d dropped=%d cleared=%d registered=%d", pending, dropped, cleared, registered)
	}
}

func observeRecovery(t *testing.T, jm *Manager, watchID string, updates ...appwire.SessionWatchUpdate) {
	t.Helper()
	for _, update := range updates {
		if err := onHubObservation(jm, watchID, update); err != nil {
			t.Fatal(err)
		}
	}
}

// TestManagerWatchRebindDeliversNewQuestionAfterEarlierOne pins that a watch
// survives a reconnect without swallowing the next question.
//
// Live hub notifications carry no identity of their own, so the hub manufactures
// one per event. A plain per-subscription counter produced "question-1" for the
// first question of every subscription, and the watcher dedups on
// instance/generation/entry/event while keeping that memory across a rebind. So
// the first question after a reconnect was dropped as already seen, and the
// snapshot could not recover a request raised after it: the worker waited with
// nobody able to observe it.
//
// The two halves are asserted together, because either alone is satisfiable
// wrongly: a distinct ID must be delivered, and a repeat of the same ID must
// still be suppressed, or the fix would simply remove dedup.
func TestManagerWatchRebindDeliversNewQuestionAfterEarlierOne(t *testing.T) {
	jm := newHubWatchManager(t)
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	watch, err := configureHubWatch(jm, ref, instance, generation, "local:manager", []string{"question"}, false)
	if err != nil {
		t.Fatal(err)
	}
	question := func(entryID string) appwire.SessionWatchUpdate {
		return appwire.SessionWatchUpdate{
			Event: "question",
			Metadata: appwire.SessionObservationMetadata{
				Ref: ref, InstanceID: instance, GenerationID: generation,
				EntryID: entryID, CausalKnown: true,
			},
		}
	}
	deliveries := func(entryID string) int {
		n := 0
		for _, event := range loadJobStoreEvents(t, jm) {
			if event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID && event.WatchSend.TriggerIdentity == instance+"/"+generation+"/"+entryID+":question" && !event.WatchSend.EndNotice {
				n++
			}
		}
		return n
	}
	totalDeliveries := func() int {
		n := 0
		for _, event := range loadJobStoreEvents(t, jm) {
			if event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID && !event.WatchSend.EndNotice {
				n++
			}
		}
		return n
	}

	// First subscription: the pre-rebind question arrives.
	observeRecovery(t, jm, watch.WatchID, question("question-wg_aaa-1"))
	if got := deliveries("question-wg_aaa-1"); got != 1 {
		t.Fatalf("deliveries after the first question = %d, want 1", got)
	}

	// A repeat of that exact identity is still deduped: the same event replayed
	// over the same subscription must not wake the Manager twice.
	observeRecovery(t, jm, watch.WatchID, question("question-wg_aaa-1"))
	if got := deliveries("question-wg_aaa-1"); got != 1 {
		t.Fatalf("deliveries after repeating the same identity = %d, want 1", got)
	}

	// After a rebind the new subscription numbers its own events from one, but
	// its IDs carry a different subscription prefix, so the next question is a
	// new identity and must be delivered.
	observeRecovery(t, jm, watch.WatchID, question("question-wg_bbb-1"))
	if got := deliveries("question-wg_bbb-1"); got != 1 {
		t.Fatalf("deliveries after a rebind question = %d, want 1 for its new identity", got)
	}
	if got := deliveries("question-wg_aaa-1"); got != 1 {
		t.Fatalf("deliveries for the earlier identity after rebind = %d, want 1", got)
	}
	if got := deliveries("question-wg_bbb-1"); got != 1 {
		t.Fatalf("deliveries for the rebind identity = %d, want 1", got)
	}
	if got := totalDeliveries(); got != 2 {
		t.Fatalf("total non-end deliveries after rebind = %d, want 2", got)
	}
}

func TestManagerWatchRecoverySnapshotDeliversReplacementQuestionInSameTurn(t *testing.T) {
	jm := newHubWatchManager(t)
	const ref, instance, generation, turn = "local:worker", "worker-instance", "7@worker", "turn-1"
	watch, err := configureHubWatch(jm, ref, instance, generation, "local:manager", []string{"question"}, false)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := func(question string, count int) appwire.SessionWatchUpdate {
		return appwire.SessionWatchUpdate{
			Metadata: appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation},
			Snapshot: &appwire.ThreadReadResponse{
				BootGeneration: generation,
				Thread: appwire.Thread{Evener: appwire.EvenerThread{
					Ref: ref, InstanceID: instance, ActiveTurnID: turn, AskPending: true,
					PendingQuestion: &appwire.PendingQuestion{Question: question, Count: count},
				}},
			},
		}
	}
	observeRecovery(t, jm, watch.WatchID, snapshot("Q1", 1), snapshot("Q2", 1), snapshot("Q2", 1))
	deliveries := 0
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID && !event.WatchSend.EndNotice {
			deliveries++
		}
	}
	if deliveries != 2 {
		t.Fatalf("question deliveries after replacement recovery snapshot = %d, want 2", deliveries)
	}
}

// A resync re-reads authoritative state while the notification drain continues
// (job-control.md). On a target whose observations keep flowing across the
// resync it is not an observation loss, so it must not deliver an
// interruption notice.
func TestManagerWatchResyncOnFlowingObservationDeliversNoInterruptionNotice(t *testing.T) {
	jm := newHubWatchManager(t)
	watch, err := configureHubWatch(jm, "local:worker", "worker-instance", "1", "local:manager", []string{"communicate"}, true)
	if err != nil {
		t.Fatal(err)
	}
	meta := appwire.SessionObservationMetadata{Ref: "local:worker", InstanceID: "worker-instance", GenerationID: "1"}
	// A live recorded observation flows first, so the resync cycles below
	// arrive on a stream whose drain is demonstrably continuing.
	flowing := appwire.SessionWatchUpdate{Metadata: meta, Snapshot: &appwire.ThreadReadResponse{
		BootGeneration: "1",
		Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: meta.Ref, InstanceID: meta.InstanceID, ActiveTurnID: "A"}, Turns: []appwire.Turn{{
			ID: "A",
			Items: []appwire.ThreadItem{{ID: "flow-1", TranscriptKey: "flow-1", Observation: &appwire.SessionObservationMetadata{
				Ref: meta.Ref, InstanceID: meta.InstanceID, GenerationID: meta.GenerationID,
				EntryID: "flow-1", TurnID: "A", CausalKnown: true,
			}}},
		}}},
	}}
	observeRecovery(t, jm, watch.WatchID, flowing)
	resync := appwire.SessionWatchUpdate{Metadata: meta, Notification: appwire.NotificationMessage(appwire.NotifyEvenerThreadResync, appwire.ThreadResyncParams{Ref: meta.Ref}).Notification}
	// Two independent resync cycles, each followed by the authoritative
	// re-read the hub's runtime performs after a resync.
	for range 2 {
		observeRecovery(t, jm, watch.WatchID, resync, flowing)
	}
	notices := 0
	deliveredFlow := 0
	wantInterruption := meta.Ref + "#interruption"
	wantFlow := "worker-instance/1/flow-1:communicate"
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.WatchSend == nil || event.WatchSend.Key.WatchID != watch.WatchID {
			continue
		}
		switch event.WatchSend.TriggerIdentity {
		case wantInterruption:
			notices++
		case wantFlow:
			deliveredFlow++
		}
	}
	if notices != 0 {
		t.Fatalf("resync cycles on a flowing observation delivered %d stale interruption notices, want 0", notices)
	}
	if deliveredFlow == 0 {
		t.Fatal("flowing observation was never delivered")
	}
}

// A resync re-reads authoritative state; it must neither end nor suspend a
// completion-only watch nor deliver an interruption notice, and the watch
// must still complete on the recorded verdict the re-read replays.
func TestHubWatchTerminalDeliverySurvivesPriorLastNoticeSettlement(t *testing.T) {
	t.Parallel()
	for _, terminal := range []string{"completion", "end"} {
		t.Run(terminal, func(t *testing.T) {
			jm := newHubWatchManager(t)
			watch, err := configureHubWatch(jm, "local:worker", "worker-instance", "7@worker", "local:manager", []string{"status"}, true)
			if err != nil {
				t.Fatal(err)
			}
			if err := onHubObservation(jm, watch.WatchID, appwire.SessionWatchUpdate{Event: "status", Metadata: appwire.SessionObservationMetadata{Ref: "local:worker", InstanceID: "worker-instance", GenerationID: "7@worker", EntryID: "prior", CausalKnown: true}}); err != nil {
				t.Fatal(err)
			}
			pendingBefore := jm.PendingWatchSendDeliveries()
			if len(pendingBefore) == 0 {
				t.Fatal("prior watch config disappeared before terminal transition")
			}
			if len(pendingBefore) != 1 {
				t.Fatalf("prior pending notice count = %d, want 1", len(pendingBefore))
			}
			cfg := pendingBefore[0].cfg
			prior := pendingBefore[0].State

			detached := make(chan struct{})
			release := make(chan struct{})
			var releaseOnce sync.Once
			releaseBoundary := func() { releaseOnce.Do(func() { close(release) }) }
			defer releaseBoundary()
			jm.testOnlyAfterHubWatchDetach = func() {
				close(detached)
				<-release
			}
			tokens := make(chan delivery.JobNotification, 1)
			jm.enqueue = func(n delivery.JobNotification) { tokens <- n }
			finished := make(chan error, 1)
			if terminal == "completion" {
				accepted := true
				go func() {
					finished <- onHubObservation(jm, watch.WatchID, appwire.SessionWatchUpdate{Event: "status", Metadata: appwire.SessionObservationMetadata{Ref: "local:worker", InstanceID: "worker-instance", GenerationID: "7@worker", EntryID: "accepted-terminal", CausalKnown: true, EndTurn: true, EndReason: "done", TerminalAccepted: &accepted}})
				}()
			} else {
				go func() { finished <- jm.EndHubWatch(watch.WatchID, "target replaced; re-register", nil) }()
			}
			awaitWithin(t, 10*time.Second, "endHubWatch detachment boundary", func() { <-detached })
			finalPending := 0
			for _, event := range loadJobStoreEvents(t, jm) {
				if event.Kind == jobstore.EventWatchSendPending && event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID && event.WatchSend.DeliveryID != prior.DeliveryID {
					finalPending++
				}
			}
			if finalPending != 1 {
				t.Fatalf("durable terminal pending sends at detachment=%d, want 1", finalPending)
			}
			var finalState *jobstore.WatchSendState
			for _, event := range loadJobStoreEvents(t, jm) {
				if event.Kind == jobstore.EventWatchSendPending && event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID && event.WatchSend.DeliveryID != prior.DeliveryID {
					state := *event.WatchSend
					finalState = &state
				}
			}
			if terminal == "end" {
				if finalState == nil || !finalState.EndNotice || finalState.TriggerIdentity != "local:worker#ended" {
					t.Fatalf("terminal end state = %#v", finalState)
				}
			} else if finalState == nil || finalState.EndNotice || finalState.TriggerIdentity != "worker-instance/7@worker/accepted-terminal:status:completed" {
				t.Fatalf("terminal completion state = %#v", finalState)
			}
			frameFields := map[string]string{}
			for line := range strings.SplitSeq(finalState.Frame, "\n") {
				if key, value, ok := strings.Cut(line, ": "); ok {
					frameFields[key] = value
				}
			}
			if frameFields["watch_id"] != watch.WatchID || frameFields["delivery_id"] != finalState.DeliveryID || frameFields["job_id"] != finalState.TriggerIdentity || frameFields["trigger"] != finalState.TriggerReason {
				t.Fatalf("terminal frame identity fields = %#v, state = %#v", frameFields, finalState)
			}
			if err := jm.CloseStoreOnly(); err != nil {
				t.Fatal(err)
			}
			restored, err := NewWithStoreOpen(filepath.Dir(filepath.Dir(jm.Dir())), jm.SessionID(), func(delivery.JobNotification) {}, jobstore.OpenNoSync, jobstore.CreateOutputNoSync)
			if err != nil {
				t.Fatalf("reopen job manager at detachment boundary: %v", err)
			}
			jm.store = restored.store
			jm.appendEvent = restored.store.Append
			jm.appendEvents = restored.store.AppendBatch
			watches, err := restored.store.LoadWatches()
			if err != nil {
				t.Fatal(err)
			}
			if watches[watch.WatchID] == nil || watches[watch.WatchID].Active {
				t.Fatalf("reopened WatchCleared fold = %#v, want inactive record", watches[watch.WatchID])
			}
			for _, priorDelivery := range restored.PendingWatchSendDeliveries() {
				if priorDelivery.State.DeliveryID == prior.DeliveryID {
					if err := restored.settleWatchSendDelivered(priorDelivery.cfg, priorDelivery.State); err != nil {
						t.Fatalf("settle prior notice after reopen: %v", err)
					}
				}
			}
			pending := restored.PendingWatchSendDeliveries()
			if len(pending) != 1 || pending[0].State.Key.WatchID != watch.WatchID || pending[0].State.DeliveryID != finalState.DeliveryID {
				t.Fatalf("reopened terminal pending sends = %#v, want one final send", pending)
			}
			restoredToken := delivery.WatchSendToken{Key: finalState.Key, UpdateSeq: finalState.UpdateSeq, DeliveryID: finalState.DeliveryID}
			send, ok := restored.ResolveWatchSendToken(&restoredToken)
			if !ok {
				t.Fatal("reopened terminal token did not resolve")
			}
			n := delivery.JobNotification{WatchSend: &restoredToken}
			if render, err := send.Prepare(&n); err != nil || !render || n.WatchSendFrame != finalState.Frame {
				t.Fatalf("restored terminal frame = %q, want %q (render=%t err=%v)", n.WatchSendFrame, finalState.Frame, render, err)
			}
			if err := send.Settle(); err != nil {
				t.Fatalf("drain restored terminal send: %v", err)
			}
			if pending := restored.PendingWatchSendDeliveries(); len(pending) != 0 {
				t.Fatalf("pending sends after restored delivery = %d, want 0", len(pending))
			}
			if _, ok := restored.ResolveWatchSendToken(&restoredToken); ok {
				t.Fatal("restored terminal token resolved again after delivery")
			}
			delivered := 0
			for _, event := range loadJobStoreEvents(t, restored) {
				if event.Kind == jobstore.EventWatchSendDelivered && event.WatchSend != nil && event.WatchSend.DeliveryID == finalState.DeliveryID {
					delivered++
				}
			}
			if delivered != 1 {
				t.Fatalf("restored terminal delivery records = %d, want 1", delivered)
			}
			if err := jm.settleWatchSendDelivered(cfg, prior); err != nil {
				releaseBoundary()
				t.Fatal(err)
			}
			releaseBoundary()
			awaitWithin(t, 10*time.Second, "endHubWatch final send recording", func() {
				if err := <-finished; err != nil {
					t.Errorf("endHubWatch: %v", err)
				}
			})
			jm.testOnlyAfterHubWatchDetach = nil

			var token delivery.JobNotification
			awaitWithin(t, 10*time.Second, "final caller wake token", func() { token = <-tokens })
			if token.WatchSend == nil {
				t.Fatalf("queued caller token has no watch send: %#v", token)
			}
			finals := 0
			for _, event := range loadJobStoreEvents(t, jm) {
				state := event.WatchSend
				if event.Kind != jobstore.EventWatchSendPending || state == nil {
					continue
				}
				if state.DeliveryID != token.WatchSend.DeliveryID || state.Key != token.WatchSend.Key || state.UpdateSeq != token.WatchSend.UpdateSeq || state.DeliveryID == prior.DeliveryID {
					continue
				}
				if state.EndNotice != (terminal == "end") {
					continue
				}
				if terminal == "completion" && state.TriggerIdentity != "worker-instance/7@worker/accepted-terminal:status:completed" {
					continue
				}
				finals++
			}
			if finals != 1 {
				t.Fatalf("durable %s notices=%d, want 1", terminal, finals)
			}
		})
	}
}

func TestHubWatchTerminalDeliverySurvivesSettlementBeforeTerminalPersistence(t *testing.T) {
	t.Parallel()
	jm := newHubWatchManager(t)
	watch, err := configureHubWatch(jm, "local:worker", "worker-instance", "7@worker", "local:manager", []string{"status"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := onHubObservation(jm, watch.WatchID, appwire.SessionWatchUpdate{Event: "status", Metadata: appwire.SessionObservationMetadata{Ref: "local:worker", InstanceID: "worker-instance", GenerationID: "7@worker", EntryID: "prior", CausalKnown: true}}); err != nil {
		t.Fatal(err)
	}
	pending := jm.PendingWatchSendDeliveries()
	if len(pending) == 0 {
		t.Fatal("prior watch config disappeared before terminal transition")
	}
	cfg := pending[0].cfg
	prior := pending[0].State

	// The last prior notice settles inside endHubWatch's window between
	// releasing the config lock and persisting the terminal send. The
	// terminal delivery must still record and end the watch instead of
	// being refused as no longer current and leaking an active watch with
	// no subscription and no end notice.
	jm.testOnlyBeforeTerminalWatchSend = func() {
		if err := jm.settleWatchSendDelivered(cfg, prior); err != nil {
			t.Errorf("settle prior notice in the terminal window: %v", err)
		}
	}
	defer func() { jm.testOnlyBeforeTerminalWatchSend = nil }()

	if err := jm.EndHubWatch(watch.WatchID, "target replaced; re-register", nil); err != nil {
		t.Fatalf("endHubWatch with in-window prior settlement: %v", err)
	}
	if managerWatchActive(jm, watch.WatchID) {
		t.Fatal("watch stayed active after its terminal delivery")
	}
	ended := 0
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Kind == jobstore.EventWatchSendPending && event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID && event.WatchSend.EndNotice {
			ended++
		}
	}
	if ended != 1 {
		t.Fatalf("durable terminal end notices = %d, want 1", ended)
	}
}

func TestHubWatchTerminalDeliveryAppendBatchFailureLeavesWatchActive(t *testing.T) {
	t.Parallel()
	jm := newHubWatchManager(t)
	watch, err := configureHubWatch(jm, "local:worker", "worker-instance", "7@worker", "local:manager", []string{"status"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := onHubObservation(jm, watch.WatchID, appwire.SessionWatchUpdate{Event: "status", Metadata: appwire.SessionObservationMetadata{Ref: "local:worker", InstanceID: "worker-instance", GenerationID: "7@worker", EntryID: "prior", CausalKnown: true}}); err != nil {
		t.Fatal(err)
	}
	appendErr := errors.New("append batch failure")
	tokens := make(chan delivery.JobNotification, 1)
	jm.enqueue = func(n delivery.JobNotification) { tokens <- n }
	jm.appendEvents = func([]jobstore.Event) error { return appendErr }
	if err := jm.EndHubWatch(watch.WatchID, "target replaced", nil); !errors.Is(err, appendErr) {
		t.Fatalf("endHubWatch error = %v, want injected append failure", err)
	}
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Kind == jobstore.EventWatchCleared && event.WatchID == watch.WatchID {
			t.Fatal("WatchCleared became durable after AppendBatch failure")
		}
		if event.Kind == jobstore.EventWatchSendPending && event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID && event.WatchSend.EndNotice {
			t.Fatal("terminal delivery became durable after AppendBatch failure")
		}
	}
	if !managerWatchActive(jm, watch.WatchID) {
		t.Fatal("watch config was detached after AppendBatch failure")
	}
	select {
	case token := <-tokens:
		if token.WatchSend != nil && token.WatchSend.Key.ResolvedWatchedIdentity == "local:worker#ended" {
			t.Fatalf("terminal notification queued after AppendBatch failure: %#v", token)
		}
	default:
	}
}

func TestHubWatchTerminalDeliveryRunawayDropStillDetaches(t *testing.T) {
	t.Parallel()
	jm := newHubWatchManager(t)
	watch, err := configureHubWatch(jm, "local:worker", "worker-instance", "7@worker", "local:manager", []string{"status"}, true)
	if err != nil {
		t.Fatal(err)
	}
	jm.mu.Lock()
	_, cfg, ok := jm.watchConfigByIDLocked(watch.WatchID)
	if !ok {
		jm.mu.Unlock()
		t.Fatal("watch config disappeared")
	}
	terminalSend := jm.watchSendSnapshot(cfg, "worker-instance/7@worker/terminal", "completed", events.SessionEvent{SessionID: jm.SessionID()})
	terminalSend.fuseDepth = runawaySelfInfluenceDepth
	jm.mu.Unlock()
	var diagnostics []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { diagnostics = append(diagnostics, n) }
	if err := jm.EndHubWatch(watch.WatchID, "completed", &terminalSend); err != nil {
		t.Fatalf("endHubWatch: %v", err)
	}
	if managerWatchActive(jm, watch.WatchID) {
		t.Fatal("in-memory watch remained active after durable terminal drop")
	}
	watches, err := jm.Store().LoadWatches()
	if err != nil {
		t.Fatal(err)
	}
	if watches[watch.WatchID] == nil || watches[watch.WatchID].Active {
		t.Fatalf("folded watch = %#v, want cleared", watches[watch.WatchID])
	}
	sends, err := jm.Store().LoadWatchSends()
	if err != nil {
		t.Fatal(err)
	}
	if len(sends.Pending) != 0 {
		t.Fatalf("pending terminal sends after runaway drop = %d, want 0", len(sends.Pending))
	}
	foundDrop := false
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Kind == jobstore.EventWatchSendDropped && event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID && event.WatchSend.DiagnosticReason == "runaway" {
			foundDrop = true
		}
	}
	foundDiagnostic := false
	for _, diagnostic := range diagnostics {
		if diagnostic.OriginWatchID == watch.WatchID && diagnostic.WatchSend == nil {
			foundDiagnostic = true
		}
	}
	if !foundDrop || !foundDiagnostic {
		t.Fatalf("runaway drop recorded=%v, watch diagnostic=%v", foundDrop, foundDiagnostic)
	}
}

// --- moved from job_watch_hub_test.go ---

func TestManagerWatchRuntimeRestartAfterEarlierDelivery(t *testing.T) {
	stateDir := t.TempDir()
	original, err := NewNoSync(stateDir, jobtest.OwnerSessionID, func(delivery.JobNotification) {})
	if err != nil {
		t.Fatal(err)
	}
	freezeClock(original)
	watch, err := configureHubWatch(original, "local:worker", "worker-instance", "7@worker", "local:manager", []string{"communicate"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := onHubObservation(original, watch.WatchID, appwire.SessionWatchUpdate{Event: "communicate", Metadata: appwire.SessionObservationMetadata{Ref: "local:worker", InstanceID: "worker-instance", GenerationID: "7@worker", EntryID: "first", CausalKnown: true}}); err != nil {
		t.Fatal(err)
	}
	before := loadWatchSendRecord(t, original)
	if len(before.Pending) == 0 {
		t.Fatal("earlier delivery was not durably pending before restart")
	}
	crashJobManager(t, original)
	restarted := restartJobManager(t, stateDir, jobtest.OwnerSessionID, func(delivery.JobNotification) {})
	after := loadWatchSendRecord(t, restarted)
	for key, send := range before.Pending {
		if got := after.Pending[key]; got == nil || got.DeliveryID != send.DeliveryID {
			t.Fatalf("pending ID lost for %+v: before=%+v after=%+v", key, send, got)
		}
	}
	ends := 0
	for _, event := range loadJobStoreEvents(t, restarted) {
		if event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID && event.WatchSend.EndNotice {
			ends++
		}
	}
	if ends != 1 {
		t.Fatalf("restart ended notices=%d want=1", ends)
	}
}

// TestHubWatchEndPersistsClearWhenTheCompletionDescendsFromAStoppedChain proves
// the stopped-chain guard suppresses ordinary fires only. A terminal
// observation that descends from a chain the runaway guard already stopped
// still has to retire its watch: endHubWatch treats an unpersisted end as a
// persistence failure, and endHubWatchUntilPersisted retries that end forever,
// so a suppressed completion leaves the watch registered with no consumer.
func TestHubWatchEndPersistsClearWhenTheCompletionDescendsFromAStoppedChain(t *testing.T) {
	t.Parallel()
	jm := newHubWatchManager(t)
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	watch, err := configureHubWatch(jm, ref, instance, generation, "local:manager", []string{"communicate"}, true)
	if err != nil {
		t.Fatal(err)
	}
	// An earlier runaway in this watch stopped a chain. The terminal completion
	// now arrives descending from one of the fires in that chain.
	const stoppedFire = "wd_stopped_chain_fire"
	jm.mu.Lock()
	_, cfg, ok := jm.watchConfigByIDLocked(watch.WatchID)
	if !ok {
		jm.mu.Unlock()
		t.Fatal("the watch is not registered")
	}
	cfg.rememberStoppedRunawayChain([]string{stoppedFire})
	jm.mu.Unlock()

	completion := jm.watchSendSnapshot(cfg, ref, "completed: accepted terminal done", events.SessionEvent{
		SessionID:  jm.SessionID(),
		Kind:       events.EventCommunicate,
		Provenance: provenance.WithWatch(nil, watch.WatchID, cfg.generation, stoppedFire, jm.SessionID(), ref),
	})
	const endReason = "completed"
	if err := jm.EndHubWatch(watch.WatchID, endReason, &completion); err != nil {
		t.Fatalf("ending a watch whose completion descends from a stopped chain failed: %v", err)
	}
	if managerWatchActive(jm, watch.WatchID) {
		t.Fatal("the stopped chain suppressed the end: the watch stayed registered")
	}
	ends := 0
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Watch != nil && event.WatchID == watch.WatchID && event.Watch.EndReason == endReason {
			ends++
		}
	}
	if ends != 1 {
		t.Fatalf("end records=%d, want 1", ends)
	}
}

func TestHubWatchCompletionRetriesTerminalSendUntilJournalRecovers(t *testing.T) {
	t.Parallel()
	jm := newHubWatchManager(t)
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	watch, err := configureHubWatch(jm, ref, instance, generation, "local:manager", []string{"communicate"}, true)
	if err != nil {
		t.Fatal(err)
	}
	// The journal refuses the terminal group's first write, then recovers. The
	// completion's end must retry its durable send instead of surfacing the
	// failure to the consumer, whose fallback end would leave the registered
	// watch with no consumer and drop the completion it had already verified.
	realAppendEvents := jm.appendEvents
	var failedWrite atomic.Bool
	jm.appendEvents = func(events []jobstore.Event) error {
		if !failedWrite.Swap(true) {
			return errors.New("journal write failed")
		}
		return realAppendEvents(events)
	}
	accepted := true
	completion := appwire.SessionWatchUpdate{Event: "communicate", Metadata: appwire.SessionObservationMetadata{
		Ref: ref, InstanceID: instance, GenerationID: generation,
		EntryID: "terminal-1", EndTurn: true, EndReason: "done",
		TerminalAccepted: &accepted, CausalKnown: true,
	}}
	if err := onHubObservation(jm, watch.WatchID, completion); err != nil {
		t.Fatalf("completion must ride out a transient journal failure: %v", err)
	}
	if managerWatchActive(jm, watch.WatchID) {
		t.Fatal("the completed watch stayed registered")
	}
	ends, deliveries := 0, 0
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Watch != nil && event.WatchID == watch.WatchID && event.Watch.EndReason == "completed" {
			ends++
		}
		if event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID &&
			event.WatchSend.TriggerReason == "completed: accepted terminal done" && !event.WatchSend.EndNotice {
			deliveries++
		}
	}
	if ends != 1 {
		t.Fatalf("completed end records=%d, want 1", ends)
	}
	if deliveries != 1 {
		t.Fatalf("completion deliveries=%d, want 1", deliveries)
	}
}

func TestHubWatchEndRetriesUntilJournalRecovers(t *testing.T) {
	t.Parallel()
	jm := newHubWatchManager(t)
	jm.testOnlyTerminalSendRetryDelay = 10 * time.Millisecond
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	watch, err := configureHubWatch(jm, ref, instance, generation, "local:manager", []string{"communicate"}, true)
	if err != nil {
		t.Fatal(err)
	}
	// The journal refuses the end transaction's first write, then recovers. A
	// non-completion end must retry its durable end the way the completion
	// path does: the consumer that started this end has already exited, so a
	// single failed attempt would strand the registered watch with no
	// consumer and no re-registration notice.
	realAppendEvents := jm.appendEvents
	var failedWrite atomic.Bool
	jm.appendEvents = func(events []jobstore.Event) error {
		if !failedWrite.Swap(true) {
			return errors.New("journal write failed")
		}
		return realAppendEvents(events)
	}
	const endReason = "observation failed: synthetic"
	if err := jm.EndHubWatchUntilPersisted(watch.WatchID, endReason, nil); err != nil {
		t.Fatalf("end must ride out a transient journal failure: %v", err)
	}
	if managerWatchActive(jm, watch.WatchID) {
		t.Fatal("the ended watch stayed registered")
	}
	ends, notices := 0, 0
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Watch != nil && event.WatchID == watch.WatchID && event.Watch.EndReason == endReason {
			ends++
		}
		if event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID && event.WatchSend.EndNotice {
			notices++
		}
	}
	if ends != 1 {
		t.Fatalf("end records=%d, want 1", ends)
	}
	if notices != 1 {
		t.Fatalf("end notices=%d, want 1", notices)
	}
}

func TestHubWatchEndRetryYieldsToReplacement(t *testing.T) {
	t.Parallel()
	jm := newHubWatchManager(t)
	jm.testOnlyTerminalSendRetryDelay = 10 * time.Millisecond
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	watch, err := configureHubWatch(jm, ref, instance, generation, "local:manager", []string{"communicate"}, true)
	if err != nil {
		t.Fatal(err)
	}
	// The journal keeps refusing this end's clear record while a
	// re-registration replaces the watch. The retrying end must yield to the
	// replacement: it stops retrying, and it never ends the replacement,
	// whose own registration already retired the old entry.
	const endReason = "observation failed: synthetic"
	realAppendEvents := jm.appendEvents
	var refused atomic.Int32
	jm.appendEvents = func(events []jobstore.Event) error {
		for _, event := range events {
			if event.Watch != nil && event.WatchID == watch.WatchID && event.Watch.EndReason == endReason {
				refused.Add(1)
				return errors.New("journal write failed")
			}
		}
		return realAppendEvents(events)
	}
	ended := make(chan error, 1)
	go func() {
		ended <- jm.EndHubWatchUntilPersisted(watch.WatchID, endReason, nil)
	}()
	deadline := time.Now().Add(10 * time.Second)
	for refused.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatal("the end never attempted a journal write")
		}
		time.Sleep(time.Millisecond)
	}
	replacement, err := configureHubWatch(jm, ref, instance, generation, "local:manager", []string{"communicate", "status"}, true)
	if err != nil {
		t.Fatalf("replacement registration failed: %v", err)
	}
	select {
	case err := <-ended:
		// A replacement landing mid-retry exits the loop through either
		// outcome: the next end attempt finds nothing to end and reports
		// nil, or the loop's presence check notices the replacement first
		// and returns the last write failure. Both are a yield — the
		// assertions below pin that it yielded without ending the
		// replacement.
		if err != nil && !strings.Contains(err.Error(), "journal write failed") {
			t.Fatalf("a yielded end reported an unexpected error: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the end retry did not yield to the replacement")
	}
	if replacement.WatchID == watch.WatchID {
		t.Fatal("the replacement must be a new watch")
	}
	if !managerWatchActive(jm, replacement.WatchID) {
		t.Fatal("the replacement watch was ended by the old watch's retry")
	}
	if managerWatchActive(jm, watch.WatchID) {
		t.Fatal("the old watch stayed registered after the replacement")
	}
}

func TestHubWatchCompletionDedupWaitsForTerminalPersistence(t *testing.T) {
	t.Parallel()
	jm := newHubWatchManager(t)
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	watch, err := configureHubWatch(jm, ref, instance, generation, "local:manager", []string{"communicate"}, true)
	if err != nil {
		t.Fatal(err)
	}
	// While the terminal send is failing, the completion's dedup marker must
	// not be committed: the watch stays registered when the end fails, and a
	// committed marker would suppress the replay that re-delivers the
	// completion once journal writes return.
	realAppendEvents := jm.appendEvents
	firstWriteFailed := make(chan struct{})
	var failedWrite atomic.Bool
	jm.appendEvents = func(events []jobstore.Event) error {
		if !failedWrite.Swap(true) {
			close(firstWriteFailed)
			return errors.New("journal write failed")
		}
		return realAppendEvents(events)
	}
	accepted := true
	completion := appwire.SessionWatchUpdate{Event: "communicate", Metadata: appwire.SessionObservationMetadata{
		Ref: ref, InstanceID: instance, GenerationID: generation,
		EntryID: "terminal-1", EndTurn: true, EndReason: "done",
		TerminalAccepted: &accepted, CausalKnown: true,
	}}
	observed := make(chan error, 1)
	go func() {
		observed <- onHubObservation(jm, watch.WatchID, completion)
	}()
	<-firstWriteFailed
	jm.mu.Lock()
	_, cfg, present := jm.watchConfigByIDLocked(watch.WatchID)
	seen := 0
	if present && cfg.hubSeen != nil {
		seen = len(cfg.hubSeen)
	}
	jm.mu.Unlock()
	if !present || seen != 0 {
		t.Fatalf("dedup committed before the terminal send persisted: present=%v seen=%d", present, seen)
	}
	if err := <-observed; err != nil {
		t.Fatal(err)
	}
	if managerWatchActive(jm, watch.WatchID) {
		t.Fatal("the completed watch stayed registered")
	}
}

func TestHubWatchCompletionKeepsTerminalOwnershipPastRetryWindow(t *testing.T) {
	t.Parallel()
	jm := newHubWatchManager(t)
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	watch, err := configureHubWatch(jm, ref, instance, generation, "local:manager", []string{"communicate"}, true)
	if err != nil {
		t.Fatal(err)
	}
	// The journal stays down longer than the terminal send's bounded retry
	// window. The completion's end must keep owning the send until
	// persistence returns, not abandon the completion after a fixed number
	// of failed attempts and leave the registered watch with neither a
	// consumer nor the completion it already verified.
	jm.testOnlyTerminalSendRetryDelay = 10 * time.Millisecond
	realAppendEvents := jm.appendEvents
	var attempts atomic.Int32
	jm.appendEvents = func(events []jobstore.Event) error {
		if attempts.Add(1) <= 6 {
			return errors.New("journal write failed")
		}
		return realAppendEvents(events)
	}
	accepted := true
	completion := appwire.SessionWatchUpdate{Event: "communicate", Metadata: appwire.SessionObservationMetadata{
		Ref: ref, InstanceID: instance, GenerationID: generation,
		EntryID: "terminal-1", EndTurn: true, EndReason: "done",
		TerminalAccepted: &accepted, CausalKnown: true,
	}}
	if err := onHubObservation(jm, watch.WatchID, completion); err != nil {
		t.Fatalf("completion must keep its terminal ownership past the retry window: %v", err)
	}
	if managerWatchActive(jm, watch.WatchID) {
		t.Fatal("the completed watch stayed registered")
	}
	ends, deliveries := 0, 0
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Watch != nil && event.WatchID == watch.WatchID && event.Watch.EndReason == "completed" {
			ends++
		}
		if event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID &&
			event.WatchSend.TriggerReason == "completed: accepted terminal done" && !event.WatchSend.EndNotice {
			deliveries++
		}
	}
	if ends != 1 {
		t.Fatalf("completed end records=%d, want 1", ends)
	}
	if deliveries != 1 {
		t.Fatalf("completion deliveries=%d, want 1", deliveries)
	}
}

// A hub watch create installs a watch like the ordinary path: re-registering
// the same target with a different note replaces the watch (the note is part
// of the watch's identity), while an identical re-registration is the same
// watch.
func TestHubWatchNoteChangeReplacesWatch(t *testing.T) {
	t.Parallel()
	jm := newHubWatchManager(t)
	register := func(note string) watch.Result {
		result, err := jm.ConfigureHubWatchContext(t.Context(), "local:worker", "worker-instance", "7@worker", "local:manager", []string{"communicate"}, false, note, 0)
		if err != nil {
			t.Fatalf("hub watch create with note %q rejected: %v", note, err)
		}
		return result
	}
	first := register("first note")
	if first.ReplacedExisting {
		t.Fatal("first registration replaced a watch")
	}
	second := register("second note")
	if !second.ReplacedExisting {
		t.Fatal("re-registration with a different note did not replace the watch")
	}
	if inspect := jm.InspectWatchByID(second.WatchID); inspect.Note != "second note" {
		t.Fatalf("live watch note after replacement=%q, want the second note", inspect.Note)
	}
	third := register("second note")
	if third.ReplacedExisting {
		t.Fatal("identical re-registration replaced the watch")
	}
	if third.WatchID != second.WatchID {
		t.Fatalf("identical re-registration minted a new watch: %q vs %q", third.WatchID, second.WatchID)
	}
	// A changed every replaces the watch the same way a changed note does.
	fourth, err := jm.ConfigureHubWatchContext(t.Context(), "local:worker", "worker-instance", "7@worker", "local:manager", []string{"communicate"}, false, "second note", 3)
	if err != nil {
		t.Fatal(err)
	}
	if !fourth.ReplacedExisting {
		t.Fatal("re-registration with a changed every did not replace the watch")
	}
}

// An identical re-registration is the same watch, so an armed throttle keeps
// counting: the observations before it still count, and the next Nth
// observation delivers as if nothing had been re-registered.
func TestHubWatchIdenticalRegistrationContinuesThrottleCount(t *testing.T) {
	t.Parallel()
	jm := newHubWatchManager(t)
	register := func() watch.Result {
		result, err := jm.ConfigureHubWatchContext(t.Context(), "local:worker", "worker-instance", "7@worker", "local:manager", []string{"communicate"}, false, "counting the fleet", 2)
		if err != nil {
			t.Fatalf("hub watch create rejected: %v", err)
		}
		return result
	}
	first := register()
	if first.ReplacedExisting {
		t.Fatal("first registration replaced a watch")
	}
	if err := hubWorkerObserve(jm, first.WatchID, "first", false); err != nil {
		t.Fatal(err)
	}
	again := register()
	if again.ReplacedExisting || again.WatchID != first.WatchID {
		t.Fatalf("identical re-registration replaced the watch: replaced=%v id=%q want %q", again.ReplacedExisting, again.WatchID, first.WatchID)
	}
	if err := hubWorkerObserve(jm, first.WatchID, "second", false); err != nil {
		t.Fatal(err)
	}
	sends := hubWatchPendingSends(t, jm, first.WatchID)
	wantIdentity := "worker-instance/7@worker/second:communicate"
	if len(sends) != 1 || sends[0].TriggerIdentity != wantIdentity {
		t.Fatalf("delivered observation identities=%v, want exactly [%s] (the count survived re-registration)", hubWatchSentIdentities(sends), wantIdentity)
	}
}

// A roster re-registration with a changed note replaces the roster watch —
// the same identity rule as a target watch — while an identical one is the
// same registration.
func TestHubRosterWatchNoteChangeReplacesWatch(t *testing.T) {
	t.Parallel()
	jm := newHubWatchManager(t)
	if _, err := jm.ConfigureHubRosterWatch(t.Context(), "local:manager", "first note"); err != nil {
		t.Fatal(err)
	}
	second, err := jm.ConfigureHubRosterWatch(t.Context(), "local:manager", "second note")
	if err != nil {
		t.Fatal(err)
	}
	if !second.ReplacedExisting {
		t.Fatal("roster re-registration with a changed note did not replace the watch")
	}
	if inspect := jm.InspectWatchByID(second.WatchID); inspect.Note != "second note" {
		t.Fatalf("live roster watch note after replacement=%q, want the second note", inspect.Note)
	}
	third, err := jm.ConfigureHubRosterWatch(t.Context(), "local:manager", "second note")
	if err != nil {
		t.Fatal(err)
	}
	if third.ReplacedExisting {
		t.Fatal("identical roster re-registration replaced the watch")
	}
}

// The Manager's job_watch schema advertises the ordinary arguments that apply:
// note and every sit beside the hub object, and the hub object itself carries
// only its own selectors.

func TestEmitJobStartedStampsIntent(t *testing.T) {
	t.Parallel()
	var got events.EventData
	jm := &Manager{emit: func(_ events.EventKind, data events.EventData, _ *provenance.Causal) {
		got = data
	}}
	jm.emitJobStarted(
		jobstore.Event{Kind: jobstore.EventJobStarted, JobID: "job_A", Type: jobstore.JobShell},
		&job.Run{Rec: &jobstore.JobRecord{JobID: "job_A", Type: jobstore.JobShell, Intent: "caller's rationale"}},
	)
	started, ok := got.(events.JobStartedData)
	if !ok {
		t.Fatalf("emitted data = %T, want events.JobStartedData", got)
	}
	if started.Intent != "caller's rationale" {
		t.Fatalf("job-started payload intent = %q, want the record's intent", started.Intent)
	}
}

// watchNotificationFromWatch stamps the producing config's id on the
// display-only origin field — and never on the timer-identity WatchID, which
// would subject the notice to the orphan-tick drop once its watch detaches.
func TestWatchNotificationFromWatchStampsOriginWatchID(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	n := jm.watchNotificationFromWatch(&watchConfig{watchID: "watch_origin1"}, "job_x", "output_match: ready", nil)
	if n.OriginWatchID != "watch_origin1" {
		t.Errorf("OriginWatchID = %q, want watch_origin1", n.OriginWatchID)
	}
	if n.WatchID != "" {
		t.Errorf("WatchID = %q, want empty (timer-identity field must stay unset)", n.WatchID)
	}
	if n.JobID != "job_x" || n.Reason != "output_match: ready" {
		t.Errorf("notification identity/reason = %q/%q, want job_x/output_match: ready", n.JobID, n.Reason)
	}
}

// TestWatchListToolResultForReceiverShapesKeepsHistoryLatestFirst pins the
// roborev note that formatting the two receiver-key shapes in separate passes
// and concatenating them can place an older history entry ahead of a newer one.
func TestWatchListToolResultForReceiverShapesKeepsHistoryLatestFirst(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.mu.Lock()
	jm.watchHistory = append(jm.watchHistory,
		watchHistoryEntry{
			id: "older-delegate", source: "parent", target: "job_a",
			receiverSessionID: "S", receiverDelegateID: "dlg_x",
			endReason: "cleared", endedAt: time.Unix(100, 0).UTC(),
		},
		watchHistoryEntry{
			id: "newer-session", source: "parent", target: "job_b",
			receiverSessionID: "S",
			endReason:         "cleared", endedAt: time.Unix(200, 0).UTC(),
		},
	)
	jm.mu.Unlock()

	got := jm.WatchListToolResultForReceiverShapes("S", "dlg_x")
	if len(got.RecentWatches) != 2 {
		t.Fatalf("recent watches = %#v, want both receiver-key shapes", got.RecentWatches)
	}
	if got.RecentWatches[0].WatchID != "newer-session" || got.RecentWatches[1].WatchID != "older-delegate" {
		t.Fatalf("recent watch order = [%s, %s], want [newer-session, older-delegate] (latest first)",
			got.RecentWatches[0].WatchID, got.RecentWatches[1].WatchID)
	}
}

func TestEmitJobStartedAndFinishedCopyJobstoreProvenance(t *testing.T) {
	t.Parallel()
	stored := provenance.WithWatch(nil, "watch_stored", "gen_stored", "delivery_stored", "session_parent", "caller")
	for _, tc := range []struct {
		name string
		emit func(*Manager, jobstore.Event)
		ev   jobstore.Event
		kind events.EventKind
	}{
		{
			name: "started",
			emit: func(jm *Manager, ev jobstore.Event) { jm.emitJobStarted(ev, nil) },
			ev:   jobstore.Event{Kind: jobstore.EventJobStarted, JobID: "job_emit_started", Type: jobstore.JobShell, Provenance: stored},
			kind: events.EventJobStarted,
		},
		{
			name: "finished",
			emit: func(jm *Manager, ev jobstore.Event) { jm.emitJobFinished(ev, nil) },
			ev:   jobstore.Event{Kind: jobstore.EventJobFinished, JobID: "job_emit_finished", Type: jobstore.JobShell, Status: jobstore.StatusCompleted, Provenance: stored},
			kind: events.EventJobFinished,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var got events.SessionEvent
			var found bool
			jm := &Manager{emit: func(k events.EventKind, d events.EventData, p *provenance.Causal) {
				got = events.SessionEvent{Kind: k, Data: d, Provenance: p}
				found = true
			}}
			tc.emit(jm, tc.ev)
			if !found || got.Kind != tc.kind {
				t.Fatalf("emitted = (found:%v, kind:%s), want %s", found, got.Kind, tc.kind)
			}
			if got.Provenance == stored || !reflect.DeepEqual(got.Provenance, stored) {
				t.Fatalf("provenance not independently cloned: got=%p stored=%p val=%+v", got.Provenance, stored, got.Provenance)
			}
		})
	}
}
