package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/jobtest"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/retainedoutput"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

// restoredJobFixture seeds a real session jobs journal, opens the manager
// over it so restore steps see the durable records, and captures every
// notification the manager enqueues.
type restoredJobFixture struct {
	jm     *jobManager
	queued []delivery.JobNotification
}

func newRestoredJobFixture(t *testing.T, stateDir, sessionID string, events ...jobstore.Event) *restoredJobFixture {
	t.Helper()
	s1cov_writeJobLog(t, stateDir, sessionID, events...)
	f := &restoredJobFixture{}
	jm, err := newJobManager(stateDir, sessionID, func(n delivery.JobNotification) {
		f.queued = append(f.queued, n)
	})
	if err != nil {
		t.Fatalf("newJobManager: %v", err)
	}
	t.Cleanup(func() { _ = jm.close() })
	f.jm = jm
	return f
}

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
	if err := os.WriteFile(filepath.Join(jobsDir(dir, "S1"), "jobs", "job_lost.log"), []byte("lost output\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.jm.now = func() time.Time { return time.Unix(100, 0).UTC() }

	if err := f.jm.reconcileLostJobs(); err != nil {
		t.Fatalf("reconcile lost jobs: %v", err)
	}

	_, rec, err := f.jm.recordForRead("job_lost")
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
	out, err := jobstore.OpenOutput(filepath.Join(jobsDir(dir, "S1"), "jobs", "job_lost.log"), int64(len("keep\n")))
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

	if err := f.jm.reconcileLostJobs(); err != nil {
		t.Fatalf("reconcile lost jobs: %v", err)
	}

	_, rec, err := f.jm.recordForRead("job_lost")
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

	if err := f.jm.reconcileLostJobs(); err != nil {
		t.Fatalf("reconcile lost jobs: %v", err)
	}

	_, rec, err := f.jm.recordForRead("job_child_owned")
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

	watches, err := f.jm.store.LoadWatches()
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
	jm, err := newJobManager(stateDir, sid, func(delivery.JobNotification) {})
	if err != nil {
		t.Fatalf("newJobManager: %v", err)
	}
	defer jm.closeRuntimeState(t.Context())

	inspected := jm.inspectWatchByID("watch_caller_hist")
	if inspected.WatchID != "watch_caller_hist" || inspected.Watching {
		t.Fatalf("inspected = %+v, want watch_caller_hist not watching", inspected)
	}
	if inspected.Source != "self" {
		t.Fatalf("inspected.Source = %q, want self (not caller)", inspected.Source)
	}
	if inspected.Deliveries != 1 {
		t.Fatalf("inspected.Deliveries = %d, want 1", inspected.Deliveries)
	}

	recent := jm.recentWatchSummaries()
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
	jm, err := newJobManager(stateDir, sid, func(delivery.JobNotification) {})
	if err != nil {
		t.Fatalf("newJobManager: %v", err)
	}
	defer jm.closeRuntimeState(t.Context())

	recent := jm.recentWatchSummaries()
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
	inspected := jm.inspectWatchByID("w_early")
	if inspected.EndedAt != wantT3 {
		t.Fatalf("inspected.EndedAt = %q, want %q", inspected.EndedAt, wantT3)
	}
	if inspected.Note != "; events: [communicate]" {
		t.Fatalf("inspected.Note = %q, want %q", inspected.Note, "; events: [communicate]")
	}

	// runtime_lost watch does not enter history
	if lost := jm.inspectWatchByID("w_lost"); lost.Watching || lost.Source != "" || lost.EndReason != "" {
		t.Fatalf("runtime_lost watch entered history: %+v", lost)
	}
}

// A restore step that fails leaves no manager behind and closes the journal it
// opened, and a later step never runs after an earlier one failed.
func TestNewJobManagerClosesStoreWhenARestoreStepFails(t *testing.T) {
	t.Parallel()
	want := errors.New("restore step fault")
	ok := func(*jobManager) error { return nil }
	fail := func(*jobManager) error { return want }
	for _, tc := range []struct {
		name                     string
		restorePending, clearing func(*jobManager) error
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
			clearing := func(jm *jobManager) error {
				clearingRan = true
				return tc.clearing(jm)
			}
			jm, err := newJobManagerWithRestore(t.TempDir(), "restore-fault", nil, openStore, jobstore.CreateOutputNoSync, tc.restorePending, clearing)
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
	steps := map[string]func(*jobManager) error{
		"clear_unrestored_watches": (*jobManager).clearUnrestoredActiveWatches,
		"arm_pending_terminal":     (*jobManager).armPendingTerminalNotifications,
	}
	for name, step := range steps {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			jm := newTestJM(t)
			if err := jm.closeStoreOnly(); err != nil {
				t.Fatal(err)
			}
			if err := step(jm); !errors.Is(err, jobstore.ErrStoreClosed) {
				t.Fatalf("%s on a closed store = %v, want ErrStoreClosed", name, err)
			}
		})
	}
}

// A restored manager owns the invalidations its restore owes: every lost
// watch's receiver is noted and published in one batch, already-pending
// receivers still flush when no watch was lost, and the lost records stay in
// place for the end notices later in the restore sequence.
func TestRestoredWatchInvalidationPublishesThroughManager(t *testing.T) {
	t.Parallel()
	t.Run("lost watches batch by receiver and remain for notices", func(t *testing.T) {
		t.Parallel()
		sess := newSession(t, withStateDir(t.TempDir()))
		jm := sess.jobManager
		jm.watchesLostAtRestore = []*jobstore.WatchRecord{
			{WatchID: "watch_one", Generation: "wg_one", Target: "job_one", ReceiverSessionID: "S_RECEIVER"},
			{WatchID: "watch_two", Generation: "wg_two", Target: "job_two", ReceiverSessionID: "S_RECEIVER"},
			{WatchID: "watch_three", Generation: "wg_three", Target: "job_three"},
		}
		jm.publishRestoredWatchActivity()
		var owners []string
		for _, invalidation := range drainSessionWatchInvalidations(sess) {
			owners = append(owners, invalidation.SessionID)
		}
		slices.Sort(owners)
		wantOwners := []string{"S_RECEIVER", sess.ID()}
		slices.Sort(wantOwners)
		if !slices.Equal(owners, wantOwners) {
			t.Fatalf("published watch invalidation owners = %v, want one each for S_RECEIVER and %s", owners, sess.ID())
		}
		if got := len(jm.watchesLostAtRestore); got != 3 {
			t.Fatalf("lost watches after publication = %d, want all 3 kept for notices", got)
		}
		var noticed []string
		jm.notifySystem = func(receiver, _ string) bool {
			noticed = append(noticed, receiver)
			return true
		}
		if err := jm.noticeUnrestoredWatchEnds(); err != nil {
			t.Fatalf("notice unrestored watch ends: %v", err)
		}
		slices.Sort(noticed)
		wantNoticed := []string{"S_RECEIVER", sess.ID()}
		slices.Sort(wantNoticed)
		if !slices.Equal(noticed, wantNoticed) {
			t.Fatalf("notified receivers = %v, want one each for S_RECEIVER and %s", noticed, sess.ID())
		}
	})
	t.Run("empty lost set still publishes pending receivers", func(t *testing.T) {
		t.Parallel()
		sess := newSession(t, withStateDir(t.TempDir()))
		sess.jobManager.noteWatchActivity("S_PENDING")
		sess.jobManager.publishRestoredWatchActivity()
		invalidations := drainSessionWatchInvalidations(sess)
		if len(invalidations) != 1 || invalidations[0].SessionID != "S_PENDING" {
			t.Fatalf("published watch invalidations = %+v, want one for S_PENDING", invalidations)
		}
	})
	t.Run("nil manager is inert", func(t *testing.T) {
		t.Parallel()
		var jm *jobManager
		jm.publishRestoredWatchActivity()
	})
}

// drainSessionWatchInvalidations removes the queued watches invalidations from
// this session's public event stream.
func drainSessionWatchInvalidations(sess *Session) []events.SessionActivityChangedData {
	var got []events.SessionActivityChangedData
	for {
		select {
		case event := <-sess.Events():
			payload, ok := event.Data.(events.SessionActivityChangedData)
			if ok && slices.Contains(payload.Resources, appwire.SessionActivityResourceWatches) {
				got = append(got, payload)
			}
		default:
			return got
		}
	}
}

func TestReconcileOnRestoreRequeuesTerminalNotifications(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		alreadyPending bool
	}{
		{name: "not_armed"},
		{name: "pending", alreadyPending: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			sessionID := "S1"
			start := time.Unix(1, 0).UTC()
			end := time.Unix(2, 0).UTC()
			events := []jobstore.Event{
				{Kind: jobstore.EventJobStarted, JobID: "job_done", Type: jobstore.JobShell, OwnerSessionID: sessionID, VisibleToSession: sessionID, StartedAt: &start},
				{Kind: jobstore.EventJobFinished, JobID: "job_done", Status: jobstore.StatusCompleted, Reason: "exit_zero", EndedAt: &end, OutputBytes: 12, TerminalGen: "GEN1"},
			}
			if tc.alreadyPending {
				events = append(events, jobstore.Event{Kind: jobstore.EventJobNotificationPending, JobID: "job_done", TerminalGen: "GEN1"})
			}
			s1cov_writeJobLog(t, dir, sessionID, events...)

			c := llm.NewClient()
			c.Register(&fakeAdapter{name: "openai"})
			meta := schema.SessionMeta{
				ID:        sessionID,
				ProfileID: "openai",
				Model:     "gpt-5.2",
				Config:    (SessionConfig{}).toSnapshot(),
				CreatedAt: start,
			}
			sess, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{StateDir: dir})
			if err != nil {
				t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
			}
			defer sess.Close()

			if got := sess.peekNotifications(); got != 1 {
				t.Fatalf("peekNotifications = %d, want 1", got)
			}
			var wakes int
			sess.SetNotifyFunc(func() { wakes++ })
			if wakes != 1 {
				t.Fatalf("late notify wakes = %d, want 1", wakes)
			}
			_, rec, err := sess.jobManager.recordForRead("job_done")
			if err != nil {
				t.Fatalf("load jobs: %v", err)
			}
			if got := rec.NotifyState; got != jobstore.NotifyPending {
				t.Fatalf("notify state = %q, want pending", got)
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

func TestJobManagerNotificationCallbackWakesSession(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	sess := newSession(t, withClient(c), withDir(t.TempDir()), withConfig(SessionConfig{}), withStateDir(dir))
	defer sess.Close()

	var wakes int
	sess.SetNotifyFunc(func() { wakes++ })
	sess.jobManager.enqueue(delivery.JobNotification{JobID: "job_done"})

	if got := sess.peekNotifications(); got != 1 {
		t.Fatalf("peekNotifications = %d, want 1", got)
	}
	if wakes != 1 {
		t.Fatalf("notify wakes = %d, want 1", wakes)
	}
}

func TestJobManagerNotificationCallbackRegistrationRace(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	sess := newSession(t, withClient(c), withDir(t.TempDir()), withConfig(SessionConfig{}), withStateDir(dir))
	defer sess.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 100 {
			sess.SetNotifyFunc(func() {})
			sess.SetNotifyFunc(nil)
		}
	}()
	for range 100 {
		sess.enqueueJobNotificationAndNotify(delivery.JobNotification{JobID: "job_done"})
	}
	<-done

	// All 100 notifications must have been enqueued without corruption despite
	// concurrent SetNotifyFunc toggle (tests pendingJobNotifsMu correctness).
	if got := sess.peekNotifications(); got != 100 {
		t.Fatalf("peekNotifications = %d, want 100", got)
	}
	// A late-registered notifyFunc must fire immediately when notifications are
	// already pending (tests SetNotifyFunc immediate-wake contract).
	var wakes int
	sess.SetNotifyFunc(func() { wakes++ })
	if wakes != 1 {
		t.Fatalf("late-register wakes = %d, want 1", wakes)
	}
}

func TestSessionCloseClosesJobStore(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	sess := newSession(t, withClient(c), withDir(t.TempDir()), withConfig(SessionConfig{}), withStateDir(dir))

	sess.Close()

	if _, err := loadStoredJobs(sess.jobManager); !errors.Is(err, jobstore.ErrStoreClosed) {
		t.Fatalf("store load after Close err = %v, want ErrStoreClosed", err)
	}
}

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

			err := jm.closeRuntimeState(context.Background())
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

			jm.abandonRunningJobs()

			for i, done := range waiters {
				select {
				case <-done:
				default:
					t.Fatalf("job %d was not released", i)
				}
			}
			if jm.hasLiveRuns() {
				t.Fatal("running set is not empty after abandon, want none")
			}
			if len(notices) != tc.wantNotices || (len(notices) == 1 && !notices[0].IsWatch()) {
				t.Fatalf("notices = %+v, want %d watch notices", notices, tc.wantNotices)
			}
		})
	}
}

// A tight character limit must leave the digest's omission marker and
// offset_bytes hint inside the registry's budget. A fixed-size digest lets the
// registry keep its own head and tail and cut the marker out of the middle.
func TestShellToolDigestFitsAConstrainedCharLimit(t *testing.T) {
	t.Parallel()
	const first = "STATUS FIRST: boot .\n"
	diagnostic := "FINAL DIAGNOSTIC: " + strings.Repeat("D", 251)
	var log strings.Builder
	log.WriteString(first)
	for i := 1; i < 450; i++ {
		fmt.Fprintf(&log, "status %03d ........\n", i)
	}
	log.WriteString(diagnostic + "\n")
	if got, want := len(diagnostic)+1, 270; got != want {
		t.Fatalf("diagnostic line is %d bytes, want %d", got, want)
	}
	full := log.String()
	path := filepath.Join(t.TempDir(), "big.log")
	if err := os.WriteFile(path, []byte(full), 0o600); err != nil {
		t.Fatalf("write output fixture: %v", err)
	}
	cfg := minimalTestSessionConfig(t)
	cfg.ToolOutputLimits = map[string]schema.ToolOutputLimit{
		"shell": {MaxChars: 800, MaxLines: 512, Strategy: schema.TruncHeadTail},
	}
	s := newSession(t, withConfig(cfg))
	args, err := json.Marshal(map[string]string{"command": "cat -- " + shelltool.SingleQuote(path)})
	if err != nil {
		t.Fatalf("marshal shell args: %v", err)
	}
	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "digest-chars-800",
		Name:      "shell",
		Arguments: args,
	})
	if res.IsError {
		t.Fatalf("shell returned error: %s", res.Output)
	}
	var out shelltool.State
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
		t.Fatalf("unmarshal shell result: %v (output: %s)", err, res.Output)
	}
	if out.Output == nil {
		t.Fatal("large output result carries no inline digest")
	}
	if got := len([]rune(res.Output)); got > 800 {
		t.Fatalf("rendered result has %d characters, want at most 800", got)
	}
	if !strings.HasPrefix(*out.Output, "STATUS FIRST:") {
		t.Fatalf("digest dropped the first line under the 800-character limit:\n%s", *out.Output)
	}
	if !strings.Contains(*out.Output, diagnostic) {
		t.Fatalf("digest dropped the 270-byte final diagnostic under the 800-character limit:\n%s", *out.Output)
	}
	if !strings.Contains(*out.Output, "offset_bytes=") {
		t.Fatalf("digest lost its offset_bytes hint under the 800-character limit:\n%s", *out.Output)
	}
	// The registry must not have re-truncated the digest.
	if res.Output != out.Format() {
		t.Fatalf("registry changed the rendered shell result:\nwant:\n%s\ngot:\n%s", out.Format(), res.Output)
	}
}

// A tight line limit must do the same: shrink the previews until the marker and
// footer fit, rather than let the registry cut the marker away.
func TestShellToolDigestFitsAConstrainedLineLimit(t *testing.T) {
	t.Parallel()
	// A build log of 43-byte lines: the 512-byte head alone is 11 lines, so a
	// one-sided shrink would satisfy the 10-line budget by dropping the tail and
	// its final diagnostic. Both ends must survive.
	const first = "BUILD FIRST: compiling package alpha .......\n"
	const last = "BUILD LAST: linking binary omega ..........\n"
	var log strings.Builder
	log.WriteString(first)
	for i := 1; i < 299; i++ {
		fmt.Fprintf(&log, "build step %03d: compiling package ..... ok\n", i)
	}
	log.WriteString(last)
	full := log.String()
	path := filepath.Join(t.TempDir(), "build.log")
	if err := os.WriteFile(path, []byte(full), 0o600); err != nil {
		t.Fatalf("write output fixture: %v", err)
	}
	cfg := minimalTestSessionConfig(t)
	cfg.ToolOutputLimits = map[string]schema.ToolOutputLimit{
		"shell": {MaxChars: 100_000, MaxLines: 10, Strategy: schema.TruncHeadTail},
	}
	s := newSession(t, withConfig(cfg))
	if got := s.reg.Get("shell").Limit.MaxLines; got != 10 {
		t.Fatalf("shell line limit = %d, want 10", got)
	}
	args, err := json.Marshal(map[string]string{"command": "cat -- " + shelltool.SingleQuote(path)})
	if err != nil {
		t.Fatalf("marshal shell args: %v", err)
	}
	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "digest-lines-10",
		Name:      "shell",
		Arguments: args,
	})
	if res.IsError {
		t.Fatalf("shell returned error: %s", res.Output)
	}
	var out shelltool.State
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
		t.Fatalf("unmarshal shell result: %v (output: %s)", err, res.Output)
	}
	if out.Output == nil {
		t.Fatal("large output result carries no inline digest")
	}
	if got := strings.Count(res.Output, "\n") + 1; got > 10 {
		t.Fatalf("rendered result has %d lines, want at most 10", got)
	}
	if !strings.HasPrefix(*out.Output, "BUILD FIRST:") {
		t.Fatalf("digest dropped the first line:\n%s", *out.Output)
	}
	if !strings.Contains(*out.Output, "BUILD LAST:") {
		t.Fatalf("digest dropped the last diagnostic line:\n%s", *out.Output)
	}
	if !strings.Contains(*out.Output, "offset_bytes=") {
		t.Fatalf("digest lost its offset_bytes hint under the 10-line limit:\n%s", *out.Output)
	}
	// The registry must not have re-truncated the digest.
	if res.Output != out.Format() {
		t.Fatalf("registry changed the rendered shell result:\nwant:\n%s\ngot:\n%s", out.Format(), res.Output)
	}
}

// A line limit is a line budget, not a byte budget: short status lines must not
// crowd out a long final diagnostic line when the byte previews shrink.
func TestShellToolDigestLineLimitKeepsLongFinalDiagnostic(t *testing.T) {
	t.Parallel()
	// 20-byte status lines and a 180-byte newline-terminated diagnostic. At a
	// 10-line limit the old byte-halving loop dropped the tail at 128 bytes,
	// which discards a 180-byte line whole.
	diagnostic := "FINAL DIAGNOSTIC: " + strings.Repeat("E", 161)
	var log strings.Builder
	log.WriteString("STATUS FIRST: boot ........\n")
	for i := 1; i < 500; i++ {
		fmt.Fprintf(&log, "status %03d ........\n", i)
	}
	log.WriteString(diagnostic + "\n")
	if got, want := len(diagnostic)+1, 180; got != want {
		t.Fatalf("diagnostic line is %d bytes, want %d", got, want)
	}
	full := log.String()
	path := filepath.Join(t.TempDir(), "build.log")
	if err := os.WriteFile(path, []byte(full), 0o600); err != nil {
		t.Fatalf("write output fixture: %v", err)
	}
	cfg := minimalTestSessionConfig(t)
	cfg.ToolOutputLimits = map[string]schema.ToolOutputLimit{
		"shell": {MaxChars: 100_000, MaxLines: 10, Strategy: schema.TruncHeadTail},
	}
	s := newSession(t, withConfig(cfg))
	args, err := json.Marshal(map[string]string{"command": "cat -- " + shelltool.SingleQuote(path)})
	if err != nil {
		t.Fatalf("marshal shell args: %v", err)
	}
	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "digest-long-final",
		Name:      "shell",
		Arguments: args,
	})
	if res.IsError {
		t.Fatalf("shell returned error: %s", res.Output)
	}
	var out shelltool.State
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
		t.Fatalf("unmarshal shell result: %v (output: %s)", err, res.Output)
	}
	if out.Output == nil {
		t.Fatal("large output result carries no inline digest")
	}
	if got := strings.Count(res.Output, "\n") + 1; got > 10 {
		t.Fatalf("rendered result has %d lines, want at most 10", got)
	}
	if !strings.HasPrefix(*out.Output, "STATUS FIRST:") {
		t.Fatalf("digest dropped the first line:\n%s", *out.Output)
	}
	if !strings.Contains(*out.Output, "FINAL DIAGNOSTIC:") {
		t.Fatalf("digest dropped the long final diagnostic line:\n%s", *out.Output)
	}
	if !strings.Contains(*out.Output, "offset_bytes=") {
		t.Fatalf("digest lost its offset_bytes hint under the 10-line limit:\n%s", *out.Output)
	}
	marker := regexp.MustCompile(`omitted \[(\d+),(\d+)\);.*read_transcript\([^)]*offset_bytes=(\d+)`).FindStringSubmatch(*out.Output)
	if marker == nil {
		t.Fatalf("digest marker lacks its omitted lifetime range:\n%s", *out.Output)
	}
	if marker[1] != marker[3] {
		t.Fatalf("offset_bytes=%s does not point at the first omitted byte %s:\n%s", marker[3], marker[1], *out.Output)
	}
	if marker[2] <= marker[1] {
		t.Fatalf("omitted range [%s,%s) is empty:\n%s", marker[1], marker[2], *out.Output)
	}
	if res.Output != out.Format() {
		t.Fatalf("registry changed the rendered shell result:\nwant:\n%s\ngot:\n%s", out.Format(), res.Output)
	}
}

// Under MaxLines: 1, the omission marker and job footer share one line so
// neither the continuation offset nor the exit/job footer is stripped.
func TestShellToolDigestOneLineLimitKeepsMarkerAndFooterTogether(t *testing.T) {
	t.Parallel()
	full := strings.Repeat("line output ...........................\n", 300)
	path := filepath.Join(t.TempDir(), "big.log")
	if err := os.WriteFile(path, []byte(full), 0o600); err != nil {
		t.Fatalf("write output fixture: %v", err)
	}
	cfg := minimalTestSessionConfig(t)
	cfg.ToolOutputLimits = map[string]schema.ToolOutputLimit{
		"shell": {MaxChars: 800, MaxLines: 1, Strategy: schema.TruncHeadTail},
	}
	s := newSession(t, withConfig(cfg))
	args, err := json.Marshal(map[string]string{"command": "cat -- " + shelltool.SingleQuote(path)})
	if err != nil {
		t.Fatalf("marshal shell args: %v", err)
	}
	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "digest-lines-1",
		Name:      "shell",
		Arguments: args,
	})
	if res.IsError {
		t.Fatalf("shell returned error: %s", res.Output)
	}
	var out shelltool.State
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
		t.Fatalf("unmarshal shell result: %v (output: %s)", err, res.Output)
	}
	if strings.Contains(res.Output, "\n") {
		t.Fatalf("one-line limit rendered multiple lines:\n%s", res.Output)
	}
	for _, want := range []string{"omitted [0,", "offset_bytes=0", "exit 0", "job:" + out.JobID} {
		if !strings.Contains(res.Output, want) {
			t.Fatalf("one-line result missing %q:\n%s", want, res.Output)
		}
	}
}

// journalFinishedJob records a finished shell job whose output lives at path
// and which the record says holds recordedBytes bytes of it.
func journalFinishedJob(t *testing.T, jm *jobManager, jobID, path string, recordedBytes int64) {
	t.Helper()
	started := agenttest.ClockStart()
	if err := jm.appendJobEvents([]jobstore.Event{
		{Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell, OwnerSessionID: jm.sessionID, VisibleToSession: jm.sessionID, StartedAt: &started, OutputPath: path},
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
	readers := map[string]func(*jobManager, string) (string, error){
		"tail": func(jm *jobManager, id string) (string, error) {
			content, _, _, err := jm.readOutput(id, 10)
			return content, err
		},
		"head": func(jm *jobManager, id string) (string, error) {
			content, _, _, err := jm.readOutputFromHead(id, 10)
			return content, err
		},
		"head_and_tail": func(jm *jobManager, id string) (string, error) {
			parts, err := jm.readOutputHeadTail(id, 10, 5, 5)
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
			if err := jm.closeStoreOnly(); err != nil {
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
	t.Cleanup(func() { _ = jm.close() })
	const jobID = "job_symlinked_output"
	target := filepath.Join(t.TempDir(), "elsewhere.log")
	if err := os.WriteFile(target, []byte("not this job's output\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	outputPath := filepath.Join(jm.dir, "jobs", jobID+".log")
	if err := os.MkdirAll(filepath.Dir(outputPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, outputPath); err != nil {
		t.Fatal(err)
	}
	start := time.Unix(1, 0).UTC()
	if err := jm.store.Append(jobstore.Event{
		Kind: jobstore.EventJobStarted, JobID: jobID, Type: jobstore.JobShell, Status: jobstore.StatusRunning,
		OwnerSessionID: jobtest.OwnerSessionID, VisibleToSession: jobtest.OwnerSessionID, StartedAt: &start, OutputPath: outputPath,
	}); err != nil {
		t.Fatal(err)
	}

	if content, _, _, err := jm.readOutput(jobID, 1024); err == nil {
		t.Fatalf("readOutput through a symlink = %q, nil; want an error", content)
	}
	if content, _, _, err := jm.readOutputFromHead(jobID, 1024); err == nil {
		t.Fatalf("readOutputFromHead through a symlink = %q, nil; want an error", content)
	}
}

// A finished job's output file that grew past the lifetime total its record
// pins is refused rather than served with the extra bytes.
func TestReadOutputRefusesAClosedFileThatGrewPastItsRecord(t *testing.T) {
	jm := newTestJM(t)
	t.Cleanup(func() { _ = jm.close() })
	const jobID = "job_grown_output"
	outputPath := writeFinishedJobWithOutput(t, jm, jobID, jobstore.JobShell, "done\n")
	f, err := os.OpenFile(outputPath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("later\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	if content, _, _, err := jm.readOutput(jobID, 1024); err == nil {
		t.Fatalf("readOutput of a grown closed file = %q, nil; want an error", content)
	}
	if content, _, _, err := jm.readOutputFromHead(jobID, 1024); err == nil {
		t.Fatalf("readOutputFromHead of a grown closed file = %q, nil; want an error", content)
	}
}

// TestReadOutputFromHeadLiveAndStorePaths covers readOutputFromHead
// for both the live-running path and the store-only fallback path.
func TestReadOutputFromHeadLiveAndStorePaths(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	if _, err := jm.appendJobOutput(rec.JobID, runningJobByID(t, jm, rec.JobID).Output, []byte("hello world\nsecond line\n")); err != nil {
		t.Fatalf("append: %v", err)
	}
	// Live running path.
	content, total, truncated, err := jm.readOutputFromHead(rec.JobID, 5)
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
	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	content, total, truncated, err = jm.readOutputFromHead(rec.JobID, 100)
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
	_, _, _, err = jm.readOutputFromHead("job_missing", 100)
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
	pruned, err := jm.createShell(createShellOpts{Command: "pruned"})
	if err != nil {
		t.Fatalf("create pruned job: %v", err)
	}
	unpruned, err := jm.createShell(createShellOpts{Command: "unpruned"})
	if err != nil {
		t.Fatalf("create unpruned job: %v", err)
	}
	payload := strings.Repeat("discard-", 24) + "retained\n"
	if _, err := jm.appendJobOutput(pruned.JobID, runningJobByID(t, jm, pruned.JobID).Output, []byte(payload)); err != nil {
		t.Fatalf("append pruned payload: %v", err)
	}
	if _, err := jm.appendJobOutput(unpruned.JobID, runningJobByID(t, jm, unpruned.JobID).Output, []byte("short\n")); err != nil {
		t.Fatalf("append unpruned payload: %v", err)
	}
	read := func(jobID string) jobview.OutputExcerpt {
		t.Helper()
		parts, err := jm.readOutputHeadTail(jobID, retentionCap, retentionCap, retentionCap)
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
		if err := jm.finalize(id, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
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

type liveJobTranscriptFixture struct {
	sess  *Session
	store *jobstore.OutputStore
	jobID string
}

// newLiveJobTranscriptFixture builds a running job whose live output store has
// one appended line the sidecar has not published. synctest holds the store's
// one-second publish clock while the handlers run, so "unpublished" does not
// depend on how long the machine takes between setup and the read.
func newLiveJobTranscriptFixture(t *testing.T) liveJobTranscriptFixture {
	t.Helper()
	stateDir := t.TempDir()
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	logPath := filepath.Join(jobsDir(stateDir, owner), "jobs", jobID+".log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatalf("create job output dir: %v", err)
	}
	store, err := jobstore.CreateOutput(logPath, job.MaxOutputRetentionBytes)
	if err != nil {
		t.Fatalf("create output: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	seedRunningJobJournal(t, stateDir, owner, jobID, logPath)
	if _, err := store.Append([]byte("live line\n")); err != nil {
		t.Fatalf("append output: %v", err)
	}
	published, _, err := jobstore.OutputFileStats(logPath)
	if err != nil {
		t.Fatalf("read published output stats: %v", err)
	}
	if published == store.Len() {
		t.Fatalf("fixture: append published at once (sidecar %d, live %d); the barrier did not hold", published, store.Len())
	}
	jm := &jobManager{}
	jm.runs.Put(job.NewRun(&jobstore.JobRecord{
		JobID:          jobID,
		OwnerSessionID: owner,
		Type:           jobstore.JobShell,
		Status:         jobstore.StatusRunning,
	}, store, nil))
	sess := &Session{id: owner, stateDir: stateDir, jobManager: jm}
	return liveJobTranscriptFixture{
		sess:  sess,
		store: store,
		jobID: jobID,
	}
}

func seedRunningJobJournal(t *testing.T, stateDir, ownerSessionID, jobID, outputPath string) {
	t.Helper()
	store, err := jobstore.OpenNoSync(filepath.Join(jobsDir(stateDir, ownerSessionID), "jobs.jsonl"))
	if err != nil {
		t.Fatalf("open event store: %v", err)
	}
	started := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	if err := store.Append(jobstore.Event{
		Kind:             jobstore.EventJobStarted,
		TS:               started,
		JobID:            jobID,
		Type:             jobstore.JobShell,
		OwnerSessionID:   ownerSessionID,
		VisibleToSession: ownerSessionID,
		StartedAt:        &started,
		OutputPath:       outputPath,
		Command:          "printf live",
	}); err != nil {
		_ = store.Close()
		t.Fatalf("append job start: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close event store: %v", err)
	}
}

func TestReadJobTranscriptFlushesARunningJobsPendingOutput(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fixture := newLiveJobTranscriptFixture(t)

		var envelope transcriptview.MarkdownEnvelope
		readBoundTranscript(t, fixture.sess.transcriptSources(), map[string]any{"transcript_ref": "job:" + fixture.jobID}, &envelope)
		if !strings.Contains(envelope.Content, "live line") {
			t.Fatalf("job transcript content %q does not contain the appended line", envelope.Content)
		}
	})
}

func TestPageJobTranscriptFlushesARunningJobsPendingOutput(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fixture := newLiveJobTranscriptFixture(t)

		var envelope liveRetainedPage
		readBoundTranscript(t, fixture.sess.transcriptSources(), map[string]any{"transcript_ref": "job:" + fixture.jobID, "offset_bytes": 0}, &envelope)
		if envelope.Page.Data != "live line\n" || envelope.Page.TotalBytes != fixture.store.Len() {
			t.Fatalf("page = %+v, want %q at total %d", envelope.Page, "live line\n", fixture.store.Len())
		}
	})
}

func TestSearchJobTranscriptFlushesARunningJobsPendingOutput(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fixture := newLiveJobTranscriptFixture(t)

		var search retainedoutput.SearchEnvelope
		readBoundTranscript(t, fixture.sess.transcriptSources(), map[string]any{"transcript_ref": "job:" + fixture.jobID, "output_match": "live line"}, &search)
		if len(search.Matches) != 1 || search.Matches[0].Line != "live line" {
			t.Fatalf("search matches = %+v, want one match for the appended line", search.Matches)
		}
	})
}

func TestOpenJobRetainedTargetFlushesARunningJobsPendingOutput(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fixture := newLiveJobTranscriptFixture(t)

		_, _, meta, err := codemode.OpenJobRetainedTarget(fixture.sess.transcriptSources(), "job:"+fixture.jobID)
		if err != nil {
			t.Fatalf("open job retained target: %v", err)
		}
		if meta.TotalBytes != fixture.store.Len() {
			t.Fatalf("retained target total = %d, want live total %d", meta.TotalBytes, fixture.store.Len())
		}
	})
}

type liveJob struct {
	id    string
	path  string
	store *jobstore.OutputStore
}

type liveJobTreeFixture struct {
	root, coordinator, worker *Session
	rootJob, coordinatorJob   liveJob
	workerJob                 liveJob
}

// newLiveJobTreeFixture wires a root, a coordinator delegate below it, and a
// worker delegate below the coordinator, each running one job. Every session
// shares the live controller, as production sessions do, so the encoded owner
// is reachable from any reader.
func newLiveJobTreeFixture(t *testing.T) liveJobTreeFixture {
	t.Helper()
	stateDir := t.TempDir()
	rootID := identifier.MustNewSessionID()
	coordinatorID := identifier.MustNewSessionID()
	workerID := identifier.MustNewSessionID()
	root := &Session{id: rootID, jobManager: &jobManager{}, subagents: newSubagentManager(nil)}
	coordinator := &Session{id: coordinatorID, jobManager: &jobManager{}, subagents: newSubagentManager(nil)}
	worker := &Session{id: workerID, jobManager: &jobManager{}}
	controller := &delegateTreeController{
		rootRuntime: root,
		live: map[string]*delegateLiveState{
			coordinatorID: {runtime: coordinator},
			workerID:      {runtime: worker},
		},
	}
	for _, sess := range []*Session{root, coordinator, worker} {
		sess.delegateController = controller
	}
	root.subagents.track(&subagent{id: coordinatorID, sess: coordinator})
	coordinator.subagents.track(&subagent{id: workerID, sess: worker})
	return liveJobTreeFixture{
		root:           root,
		coordinator:    coordinator,
		worker:         worker,
		rootJob:        startLiveJob(t, stateDir, root, "root line\n"),
		coordinatorJob: startLiveJob(t, stateDir, coordinator, "coordinator line\n"),
		workerJob:      startLiveJob(t, stateDir, worker, "worker line\n"),
	}
}

// startLiveJob opens a running job whose live store holds one appended line the
// sidecar has not published, and registers the store on its owner's manager.
func startLiveJob(t *testing.T, stateDir string, owner *Session, line string) liveJob {
	t.Helper()
	jobID := identifier.MustNewJobID(owner.id)
	logPath := filepath.Join(jobsDir(stateDir, owner.id), "jobs", jobID+".log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatalf("create job output dir: %v", err)
	}
	store, err := jobstore.CreateOutput(logPath, job.MaxOutputRetentionBytes)
	if err != nil {
		t.Fatalf("create output: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.Append([]byte(line)); err != nil {
		t.Fatalf("append output: %v", err)
	}
	published, _, err := jobstore.OutputFileStats(logPath)
	if err != nil {
		t.Fatalf("read published output stats: %v", err)
	}
	if published == store.Len() {
		t.Fatalf("fixture: append published at once (sidecar %d, live %d)", published, store.Len())
	}
	owner.jobManager.mu.Lock()
	owner.jobManager.runs.Put(job.NewRun(&jobstore.JobRecord{
		JobID:          jobID,
		OwnerSessionID: owner.id,
		Type:           jobstore.JobShell,
		Status:         jobstore.StatusRunning,
	}, store, nil))
	owner.jobManager.mu.Unlock()
	return liveJob{id: jobID, path: logPath, store: store}
}

// TestFlushLiveJobOutputFlushesEveryLiveOwner covers the owner directions a
// running job read can take: the reader's own manager, a direct child, a
// nested descendant, an ancestor, and a sibling delegate.
func TestFlushLiveJobOutputFlushesEveryLiveOwner(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		flush func(liveJobTreeFixture) error
		job   func(liveJobTreeFixture) liveJob
	}{
		{
			name:  "own job",
			flush: func(f liveJobTreeFixture) error { return f.root.flushLiveJobOutput(f.rootJob.id) },
			job:   func(f liveJobTreeFixture) liveJob { return f.rootJob },
		},
		{
			name:  "direct child",
			flush: func(f liveJobTreeFixture) error { return f.root.flushLiveJobOutput(f.coordinatorJob.id) },
			job:   func(f liveJobTreeFixture) liveJob { return f.coordinatorJob },
		},
		{
			name:  "nested descendant",
			flush: func(f liveJobTreeFixture) error { return f.root.flushLiveJobOutput(f.workerJob.id) },
			job:   func(f liveJobTreeFixture) liveJob { return f.workerJob },
		},
		{
			name:  "ancestor from a delegate",
			flush: func(f liveJobTreeFixture) error { return f.worker.flushLiveJobOutput(f.rootJob.id) },
			job:   func(f liveJobTreeFixture) liveJob { return f.rootJob },
		},
		{
			name:  "sibling delegate",
			flush: func(f liveJobTreeFixture) error { return f.worker.flushLiveJobOutput(f.coordinatorJob.id) },
			job:   func(f liveJobTreeFixture) liveJob { return f.coordinatorJob },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				fixture := newLiveJobTreeFixture(t)
				job := tc.job(fixture)
				if err := tc.flush(fixture); err != nil {
					t.Fatalf("flush live job output: %v", err)
				}
				got, _, err := jobstore.OutputFileStats(job.path)
				if err != nil {
					t.Fatalf("read output stats after flush: %v", err)
				}
				if got != job.store.Len() {
					t.Fatalf("sidecar total = %d, want live total %d", got, job.store.Len())
				}
			})
		})
	}
}
