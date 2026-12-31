package agent

import (
	"context"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
)

// watchChannelNotices filters the owner queue down to the frames a watch put on
// the watch channel; the target's own terminal job notification rides the same
// queue but is a different channel (and does not exist for a cross-session
// watcher at all).
func watchChannelNotices(notified []delivery.JobNotification) []delivery.JobNotification {
	var out []delivery.JobNotification
	for _, n := range notified {
		if n.Status == delivery.JobNotificationEventWatch {
			out = append(out, n)
		}
	}
	return out
}

// A watch whose condition never matched must not end in silence. The watching
// session has nothing else to wake on, so it reads as quiesced while it waits
// for a match that can no longer happen.
func TestWatchEndNoticeOnTerminalTargetForNeverFiredWatch(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }
	rec, _ := jm.createShell(createShellOpts{Command: "go test ./..."})
	if _, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "(FAIL|ok  |PASS)"}); err != nil {
		t.Fatalf("install: %v", err)
	}

	exit := -1
	if err := jm.finalize(rec.JobID, jobstore.StatusStopped, "run_timeout", &exit); err != nil {
		t.Fatalf("finalize: %v", err)
	}

	notices := watchChannelNotices(notified)
	if len(notices) != 1 {
		t.Fatalf("watch-channel notices = %d (%+v), want exactly one end notice", len(notices), notices)
	}
	if notices[0].JobID != rec.JobID {
		t.Errorf("end notice job_id = %q, want %q", notices[0].JobID, rec.JobID)
	}
	for _, want := range []string{"watch ended", "status=stopped", "reason=run_timeout", "output_bytes=0", "condition never matched"} {
		if !strings.Contains(notices[0].Reason, want) {
			t.Errorf("end notice missing %q; got %q", want, notices[0].Reason)
		}
	}
}

// The cross-session shape the public job_watch tool actually produces: watching
// a descendant's job installs on the OWNER's manager with the requesting session
// as receiver (configureDescendantReceiverWatch). The target's job-stopped
// notification goes to the owner, never to that receiver, so the end notice is
// the only thing the watcher can ever hear — and it must land on the receiver's
// queue rather than the owner's.
func TestWatchEndNoticeRoutesToCrossSessionReceiver(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var ownerQueue, receiverQueue []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { ownerQueue = append(ownerQueue, n) }
	rec, _ := jm.createShell(createShellOpts{Command: "go test ./..."})
	if _, err := jm.configureWatch(watch.Request{
		Target:            rec.JobID,
		OutputMatch:       "(FAIL|ok  |PASS)",
		ReceiverSessionID: "S-observer",
		ReceiverNotify:    func(n delivery.JobNotification) { receiverQueue = append(receiverQueue, n) },
	}); err != nil {
		t.Fatalf("install: %v", err)
	}

	exit := -1
	if err := jm.finalize(rec.JobID, jobstore.StatusStopped, "run_timeout", &exit); err != nil {
		t.Fatalf("finalize: %v", err)
	}

	notices := watchChannelNotices(receiverQueue)
	if len(notices) != 1 {
		t.Fatalf("receiver watch-channel notices = %d (%+v), want exactly one end notice", len(notices), notices)
	}
	for _, want := range []string{"watch ended", "status=stopped", "reason=run_timeout", "output_bytes=0", "condition never matched"} {
		if !strings.Contains(notices[0].Reason, want) {
			t.Errorf("end notice missing %q; got %q", want, notices[0].Reason)
		}
	}
	if owner := watchChannelNotices(ownerQueue); len(owner) != 0 {
		t.Errorf("owner watch-channel notices = %+v, want none (the notice belongs to the receiver)", owner)
	}
	// The owner's own job-stopped notification proves the queue was live, so the
	// assertion above is about routing rather than an empty run.
	if len(ownerQueue) == 0 {
		t.Error("owner queue is empty; it should still carry the target's own job-stopped notification")
	}
}

// TestDescendantReceiverWatchSurvivesJobManagerClose investigates issue #695's
// adversarial-review Finding 1: does a configureDescendantReceiverWatch-shaped
// watch (ReceiverSessionID set, ReceiverDelegateID empty) still deliver to its
// receiverNotify closure after its OWN job manager has gone through the close
// teardown Session.close() runs on every subagent in a dispose cascade
// (jobManager.closeRuntimeState)? If it does, a delegate that installed this
// watch on a descendant, then got disposed, remains a live receiver after
// dispose. If closeRuntimeState already tears the watch down, the hazard
// cannot reproduce this way.
//
// "armed" is the control: the identical watch, fired with no close in
// between, must reach the receiver -- proving the installed shape and the
// synthetic event actually exercise onSessionEvent's notify branch, so an
// empty queue in "after_close" is attributable to the close, not a setup
// mistake. Target is the session pseudo-target ("caller"), not a real shell
// job, so closeRuntimeState's running-job wait has nothing to wait for.
func TestDescendantReceiverWatchSurvivesJobManagerClose(t *testing.T) {
	t.Parallel()
	install := func(t *testing.T, jm *jobManager, receiverQueue *[]delivery.JobNotification) {
		t.Helper()
		if _, err := jm.configureWatch(watch.Request{
			Target:            watch.Caller,
			Events:            []string{"communicate"},
			ReceiverSessionID: "S-observer",
			ReceiverNotify:    func(n delivery.JobNotification) { *receiverQueue = append(*receiverQueue, n) },
		}); err != nil {
			t.Fatalf("install: %v", err)
		}
	}

	t.Run("armed", func(t *testing.T) {
		t.Parallel()
		jm := newTestJM(t)
		var receiverQueue []delivery.JobNotification
		install(t, jm, &receiverQueue)

		jm.onSessionEvent(events.SessionEvent{Kind: events.EventCommunicate})

		if len(receiverQueue) == 0 {
			t.Fatal("receiver got no notification for a live watch -- setup does not exercise the notify branch, so the after_close case proves nothing")
		}
	})

	t.Run("after_close", func(t *testing.T) {
		t.Parallel()
		jm := newTestJM(t)
		var receiverQueue []delivery.JobNotification
		install(t, jm, &receiverQueue)

		// Simulate the watch's own job manager closing as part of a dispose
		// cascade: Session.close() calls jobManager.closeRuntimeState(budgetCtx) on
		// every subagent it drains, including a descendant whose job manager
		// holds a watch keyed to some other (possibly disposed) session as
		// receiver.
		if err := jm.closeRuntimeState(context.Background()); err != nil {
			t.Fatalf("closeRuntimeState: %v", err)
		}

		jm.onSessionEvent(events.SessionEvent{Kind: events.EventCommunicate})

		if len(receiverQueue) != 0 {
			t.Fatalf("receiver got %d notification(s) after its watch's job manager closed: %+v -- the watch survived teardown and can still deliver to a torn-down receiver", len(receiverQueue), receiverQueue)
		}
	})
}

// The end notice is for watches that ended unheard. A watch that already
// delivered has told its watcher everything it promised, so a trailing notice
// would be pure noise.
func TestWatchThatFiredGetsNoEndNoticeOnTerminalTarget(t *testing.T) {
	t.Parallel()
	t.Run("notification watch", func(t *testing.T) {
		t.Parallel()
		jm := newTestJM(t)
		var notified []delivery.JobNotification
		jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }
		rec, _ := jm.createShell(createShellOpts{Command: "x"})
		if _, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"}); err != nil {
			t.Fatalf("install: %v", err)
		}
		feedJob(jm, rec.JobID, []byte("server ready\n"))
		code := 0
		if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
			t.Fatalf("finalize: %v", err)
		}

		notices := watchChannelNotices(notified)
		if len(notices) != 1 {
			t.Fatalf("watch-channel notices = %d (%+v), want only the match", len(notices), notices)
		}
		if !strings.HasPrefix(notices[0].Reason, "output_match: ") {
			t.Errorf("notice = %q, want only the output_match fire", notices[0].Reason)
		}
	})

}

// The end notice is teardown, not a condition fire. recent_watches deliveries
// answers "did this watch's condition ever produce anything", which is exactly
// the zero the notice exists to explain; counting the notice would erase it.
func TestWatchEndNoticeIsNotCountedAsADelivery(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.enqueue = func(delivery.JobNotification) {}
	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	if _, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"}); err != nil {
		t.Fatalf("install: %v", err)
	}
	code := 0
	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("finalize: %v", err)
	}

	hist := jm.recentWatchSummaries()
	if len(hist) != 1 {
		t.Fatalf("recent_watches = %+v, want one entry", hist)
	}
	if hist[0].Deliveries != 0 {
		t.Errorf("recent_watches deliveries = %d, want 0 (the end notice is not a condition fire)", hist[0].Deliveries)
	}
}

// When a job ends under a watch that never saw its condition, the watch's end
// notice is queued before the job's own terminal notice, so the watcher reads
// why the wait is over and then the outcome.
func TestJobFinishQueuesTheWatchEndNoticeBeforeTheTerminalNotice(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var order []bool
	jm.enqueue = func(n delivery.JobNotification) {
		order = append(order, n.Status == delivery.JobNotificationEventWatch)
	}
	rec, err := jm.createShell(createShellOpts{Command: "go test ./..."})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "never printed"}); err != nil {
		t.Fatal(err)
	}

	code := 1
	if err := jm.finalize(rec.JobID, jobstore.StatusFailed, "exit_nonzero", &code); err != nil {
		t.Fatal(err)
	}
	if len(order) != 2 || !order[0] || order[1] {
		t.Fatalf("queued notices (true = watch) = %v, want the watch end notice and then the terminal notice", order)
	}
}
