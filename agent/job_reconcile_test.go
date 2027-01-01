package agent

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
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
