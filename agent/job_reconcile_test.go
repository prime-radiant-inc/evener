package agent

import (
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func TestReconcileOnRestoreFinalizesLostJob(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.MkdirAll(dir+"/sessions/S1/jobs", 0o755); err != nil {
		t.Fatal(err)
	}
	st, err := jobstore.OpenNoSync(dir + "/sessions/S1/jobs.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Unix(1, 0).UTC()
	if err := st.Append(jobstore.Event{Kind: jobstore.EventJobStarted, JobID: "job_lost", Type: jobstore.JobShell, OwnerSessionID: "S1", VisibleToSession: "S1", StartedAt: &start}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/sessions/S1/jobs/job_lost.log", []byte("lost output\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var queued []delivery.JobNotification
	jm, err := newJobManager(dir, "S1", func(n delivery.JobNotification) { queued = append(queued, n) })
	if err != nil {
		t.Fatal(err)
	}
	jm.now = func() time.Time { return time.Unix(100, 0).UTC() }

	if err := jm.reconcileLostJobs(); err != nil {
		t.Fatalf("reconcile lost jobs: %v", err)
	}

	recs, err := jm.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if recs["job_lost"].Status != jobstore.StatusStopped || recs["job_lost"].Reason != "runtime_lost" {
		t.Fatalf("job_lost = %+v, want stopped/runtime_lost", recs["job_lost"])
	}
	if recs["job_lost"].OutputBytes != int64(len("lost output\n")) {
		t.Fatalf("job_lost output bytes = %d, want %d", recs["job_lost"].OutputBytes, len("lost output\n"))
	}
	if len(queued) != 1 || queued[0].JobID != "job_lost" || queued[0].OutputBytes != int64(len("lost output\n")) {
		t.Fatalf("expected one queued runtime_lost notification, got %+v", queued)
	}
}

func TestNewJobManagerClearsUnrestoredActiveWatches(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.MkdirAll(dir+"/sessions/S1/jobs", 0o755); err != nil {
		t.Fatal(err)
	}
	st, err := jobstore.OpenNoSync(dir + "/sessions/S1/jobs.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Unix(1, 0).UTC()
	if err := st.Append(jobstore.Event{Kind: jobstore.EventJobStarted, JobID: "job_lost", Type: jobstore.JobShell, OwnerSessionID: "S1", VisibleToSession: "S1", StartedAt: &start}); err != nil {
		t.Fatal(err)
	}
	if err := st.Append(jobstore.Event{
		Kind:    jobstore.EventWatchRegistered,
		WatchID: "watch_lost",
		Watch: &jobstore.WatchEvent{
			Generation:       "wg_lost",
			OwnerSessionID:   "S1",
			VisibleSessionID: "S1",
			Target:           "job_lost",
			ConfigHash:       "hash_lost",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Append(jobstore.Event{
		Kind:    jobstore.EventWatchRegistered,
		WatchID: "watch_other",
		Watch: &jobstore.WatchEvent{
			Generation:       "wg_other",
			OwnerSessionID:   "S1",
			VisibleSessionID: "S1",
			Target:           "job_other",
			ConfigHash:       "hash_other",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	jm, err := newJobManager(dir, "S1", nil)
	if err != nil {
		t.Fatal(err)
	}

	watches, err := jm.store.LoadWatches()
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
			{WatchID: "watch_one", Generation: "wg_one", Target: "job_lost", ReceiverSessionID: "S_RECEIVER"},
			{WatchID: "watch_two", Generation: "wg_two", Target: "job_lost", ReceiverSessionID: "S_RECEIVER"},
			{WatchID: "watch_three", Generation: "wg_three", Target: "job_lost"},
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

func TestReconcileOnRestoreSkipsForwardedChildOwnedJob(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.MkdirAll(dir+"/sessions/PARENT/jobs", 0o755); err != nil {
		t.Fatal(err)
	}
	st, err := jobstore.OpenNoSync(dir + "/sessions/PARENT/jobs.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Unix(1, 0).UTC()
	if err := st.Append(jobstore.Event{
		Kind:             jobstore.EventJobStarted,
		JobID:            "job_child_owned",
		Type:             jobstore.JobShell,
		OwnerSessionID:   "CHILD",
		VisibleToSession: "PARENT",
		ParentJobID:      "job_parent_shell",
		StartedAt:        &start,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	var queued []delivery.JobNotification
	jm, err := newJobManager(dir, "PARENT", func(n delivery.JobNotification) { queued = append(queued, n) })
	if err != nil {
		t.Fatal(err)
	}
	jm.now = func() time.Time { return time.Unix(100, 0).UTC() }

	if err := jm.reconcileLostJobs(); err != nil {
		t.Fatalf("reconcile lost jobs: %v", err)
	}

	recs, err := jm.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if recs["job_child_owned"].Status != jobstore.StatusRunning {
		t.Fatalf("job_child_owned = %+v, want still running for child owner recovery", recs["job_child_owned"])
	}
	if len(queued) != 0 {
		t.Fatalf("queued notifications = %+v, want none for forwarded child-owned job", queued)
	}
}

func TestReconcileOnRestoreUsesPrunedOutputLifetimeBytes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.MkdirAll(dir+"/sessions/S1/jobs", 0o755); err != nil {
		t.Fatal(err)
	}
	st, err := jobstore.OpenNoSync(dir + "/sessions/S1/jobs.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Unix(1, 0).UTC()
	if err := st.Append(jobstore.Event{Kind: jobstore.EventJobStarted, JobID: "job_lost", Type: jobstore.JobShell, OwnerSessionID: "S1", VisibleToSession: "S1", StartedAt: &start}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	out, err := jobstore.OpenOutput(dir+"/sessions/S1/jobs/job_lost.log", int64(len("keep\n")))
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

	var queued []delivery.JobNotification
	jm, err := newJobManager(dir, "S1", func(n delivery.JobNotification) { queued = append(queued, n) })
	if err != nil {
		t.Fatal(err)
	}
	jm.now = func() time.Time { return time.Unix(100, 0).UTC() }

	if err := jm.reconcileLostJobs(); err != nil {
		t.Fatalf("reconcile lost jobs: %v", err)
	}

	recs, err := jm.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	wantBytes := int64(len("drop\nkeep\n"))
	if recs["job_lost"].OutputBytes != wantBytes {
		t.Fatalf("job_lost output bytes = %d, want lifetime %d", recs["job_lost"].OutputBytes, wantBytes)
	}
	if len(queued) != 1 || queued[0].OutputBytes != wantBytes {
		t.Fatalf("queued notifications = %+v, want lifetime output bytes %d", queued, wantBytes)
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
			if err := os.MkdirAll(dir+"/sessions/"+sessionID+"/jobs", 0o755); err != nil {
				t.Fatal(err)
			}
			st, err := jobstore.OpenNoSync(dir + "/sessions/" + sessionID + "/jobs.jsonl")
			if err != nil {
				t.Fatal(err)
			}
			start := time.Unix(1, 0).UTC()
			end := time.Unix(2, 0).UTC()
			if err := st.Append(jobstore.Event{Kind: jobstore.EventJobStarted, JobID: "job_done", Type: jobstore.JobShell, OwnerSessionID: sessionID, VisibleToSession: sessionID, StartedAt: &start}); err != nil {
				t.Fatal(err)
			}
			if err := st.Append(jobstore.Event{Kind: jobstore.EventJobFinished, JobID: "job_done", Status: jobstore.StatusCompleted, Reason: "exit_zero", EndedAt: &end, OutputBytes: 12, TerminalGen: "GEN1"}); err != nil {
				t.Fatal(err)
			}
			if tc.alreadyPending {
				if err := st.Append(jobstore.Event{Kind: jobstore.EventJobNotificationPending, JobID: "job_done", TerminalGen: "GEN1"}); err != nil {
					t.Fatal(err)
				}
			}
			if err := st.Close(); err != nil {
				t.Fatal(err)
			}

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
			recs, err := sess.jobManager.store.Load()
			if err != nil {
				t.Fatalf("load jobs: %v", err)
			}
			if got := recs["job_done"].NotifyState; got != jobstore.NotifyPending {
				t.Fatalf("notify state = %q, want pending", got)
			}
		})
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
	store := sess.jobManager.store

	sess.Close()

	if _, err := store.Load(); !errors.Is(err, jobstore.ErrStoreClosed) {
		t.Fatalf("store.Load after Close err = %v, want ErrStoreClosed", err)
	}
}
