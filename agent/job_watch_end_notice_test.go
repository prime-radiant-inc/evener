package agent

import (
	"context"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest/jobtest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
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

func TestRestartParentWatchRetriesFirstPendingWrite(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		intervening jobstore.EventKind
		restore     bool
		stop        bool
	}{
		{name: "journal recovers"},
		{name: "another receiver owns the head", intervening: jobstore.EventWatchSendPending},
		{name: "already dropped", intervening: jobstore.EventWatchSendDropped},
		{name: "restored head dropped", intervening: jobstore.EventWatchSendDropped, restore: true},
		{name: "receiver stopping", stop: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStableWatchRuntimeBase(t, nil)
			path := transcriptPath(f.controller.stateDir, f.source.ID())
			writer, err := transcript.NewWriter(path, transcript.Header{SessionID: f.source.ID()})
			if err != nil {
				t.Fatal(err)
			}
			f.source.attachTranscript(writer, nil)
			t.Cleanup(func() { _ = f.source.closeAttachedTranscript() })
			parent, err := f.source.configureStableWatchOnSource("parent", delegateWatchSourceBinding{runtime: f.root}, requireDelegateWatchArgs(t))
			if err != nil {
				t.Fatal(err)
			}
			crashJobManager(t, f.rootJM)
			var diagnostics []delivery.JobNotification
			reopen := func() *jobManager {
				t.Helper()
				jm, err := newJobManagerNoSync(f.controller.stateDir, f.root.ID(), func(n delivery.JobNotification) { diagnostics = append(diagnostics, n) })
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = jm.closeStoreOnly() })
				jm.watchTree = f.controller
				return jm
			}
			jm := reopen()
			attempts := failAppendN(jm, jobstore.EventWatchSendPending, 1)
			if err := jm.noticeUnrestoredWatchEnds(); err != nil {
				t.Fatal(err)
			}
			if attempts.Load() != 1 || len(diagnostics) != 1 || diagnostics[0].OriginWatchID != parent.WatchID {
				t.Fatalf("first write: attempts=%d diagnostics=%+v", attempts.Load(), diagnostics)
			}
			pending := jm.pendingWatchSendDeliveries()
			if len(pending) != 1 || len(loadWatchSendRecord(t, jm).Pending) != 0 {
				t.Fatalf("want only an in-memory notice, got %+v", pending)
			}
			state := pending[0].state
			if !state.EndNotice || !state.StableReceiver || state.SourceDelegateID != "" || state.Key.WatchID != parent.WatchID {
				t.Fatalf("restart notice: %+v", state)
			}
			if tc.restore {
				if err := jm.store.Append(jobstore.Event{Kind: jobstore.EventWatchSendPending, TS: jm.now(), WatchSend: &state}); err != nil {
					t.Fatal(err)
				}
				crashJobManager(t, jm)
				jm = reopen()
			}
			if tc.stop {
				if _, _, _, err := f.controller.StopSubtree(rootDelegateActor(f.root.ID()), state.ReceiverDelegateID); err != nil {
					t.Fatal(err)
				}
			}
			if tc.intervening != "" {
				other := state
				if tc.intervening == jobstore.EventWatchSendPending {
					other.ReceiverSessionID = f.root.ID()
				}
				if err := jm.store.Append(jobstore.Event{Kind: tc.intervening, TS: jm.now(), WatchSend: &other}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.intervening != "" || tc.stop {
				before := len(loadJobStoreEvents(t, jm))
				if _, err := jm.drainWatchSends(""); (err != nil) == tc.stop {
					t.Fatalf("drain with stop=%t: %v", tc.stop, err)
				}
				if len(loadJobStoreEvents(t, jm)) != before || len(readAttentionTranscriptEntries(t, path)) != 0 || len(readAttentionTranscriptEntries(t, f.rootTranscriptPath)) != 0 {
					t.Fatal("stale drain wrote a frame or receiver attention")
				}
				return
			}
			for range 2 {
				if _, err := jm.drainWatchSends(""); err != nil {
					t.Fatal(err)
				}
			}
			entries := readAttentionTranscriptEntries(t, path)
			if len(entries) != 1 || entries[0].Turn.AttentionID != watch.StableAttentionID(state) || len(readAttentionTranscriptEntries(t, f.rootTranscriptPath)) != 0 {
				t.Fatal("expected exactly one restart attention at the receiver only")
			}
			log := loadJobStoreEvents(t, jm)
			if countExactWatchSendEvents(log, jobstore.EventWatchSendDelivered, state) != 1 || len(jobstore.FoldWatchSends(log).Pending) != 0 || jm.hasPendingWatchSends() {
				t.Fatal("restart notice did not settle exactly once")
			}
		})
	}
}

func TestRestartEndsWatchesRuntimeLostBeforeReconcileCanSeeThem(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	original, err := newJobManagerNoSync(stateDir, jobtest.OwnerSessionID, func(delivery.JobNotification) {})
	if err != nil {
		t.Fatalf("new job manager: %v", err)
	}
	freezeClock(original)
	rec, err := original.createShell(createShellOpts{Command: "go test ./..."})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	installed, err := original.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "(FAIL|ok  |PASS)"})
	if err != nil {
		t.Fatalf("install watch: %v", err)
	}
	crashJobManager(t, original)

	restarted := restartJobManager(t, stateDir, jobtest.OwnerSessionID, func(delivery.JobNotification) {})
	watches, err := restarted.store.LoadWatches()
	if err != nil {
		t.Fatalf("load watches: %v", err)
	}
	watch := watches[installed.WatchID]
	if watch == nil {
		t.Fatalf("watch %q missing from durable registry after restart", installed.WatchID)
	}
	if watch.Active || watch.EndReason != "runtime_lost" {
		t.Errorf("watch after restart = %+v, want inactive runtime_lost", watch)
	}
}

func TestRestartSendsSystemNotificationForNoSendWatch(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	original, err := newJobManagerNoSync(stateDir, jobtest.OwnerSessionID, func(delivery.JobNotification) {})
	if err != nil {
		t.Fatalf("new job manager: %v", err)
	}
	freezeClock(original)
	rec, err := original.createShell(createShellOpts{Command: "go test ./..."})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	if _, err := original.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "(FAIL|ok  |PASS)"}); err != nil {
		t.Fatalf("install watch: %v", err)
	}
	crashJobManager(t, original)

	var notified []delivery.JobNotification
	restarted := restartJobManager(t, stateDir, jobtest.OwnerSessionID, func(n delivery.JobNotification) { notified = append(notified, n) })
	if notices := watchChannelNotices(notified); len(notices) != 1 || notices[0].Reason != callbackWatchesCancelledAtRestartMessage {
		t.Errorf("watch-channel notices after restart = %+v, want one callback-cancellation system notification", notices)
	}
	if pending := loadWatchSendRecord(t, restarted).Pending; len(pending) != 0 {
		t.Errorf("pending watch sends = %+v, want none for a no-send watch", pending)
	}
	if len(notified) != 2 || notified[0].JobID != rec.JobID {
		t.Fatalf("owner queue = %+v, want the target's job-stopped notification and cancellation notice", notified)
	}
}

// No-send watch delivery remains live-only by design. The durable registry names
// the receiver so restore can cancel the lost callback and route one explicit
// system notification to that agent; it does not reconstruct individual fires.
func TestNoSendReceiverWatchFiresWithoutLeavingDurableEvidence(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, err := jm.createShell(createShellOpts{Command: "npm run dev"})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	var received []delivery.JobNotification
	installed, err := jm.configureWatch(watch.Request{
		Target:            rec.JobID,
		OutputMatch:       "ready",
		ReceiverSessionID: "S-parent",
		ReceiverNotify:    func(n delivery.JobNotification) { received = append(received, n) },
	})
	if err != nil {
		t.Fatalf("install receiver watch: %v", err)
	}

	feedJob(jm, rec.JobID, []byte("server ready\n"))

	// It matched, and only the live callback knows.
	if len(watchChannelNotices(received)) != 1 {
		t.Fatalf("receiver notifications = %+v, want the one output_match fire", received)
	}
	watches, err := jm.store.LoadWatches()
	if err != nil {
		t.Fatalf("load watches: %v", err)
	}
	watch := watches[installed.WatchID]
	if watch == nil {
		t.Fatalf("watch %q missing from the durable registry", installed.WatchID)
	}
	// The registry names the receiver, so a restart can ask "whose watch was
	// this".
	if watch.ReceiverSessionID != "S-parent" {
		t.Errorf("registry receiver = %q, want S-parent", watch.ReceiverSessionID)
	}
	// No durable trace of the fire exists. The registry rows are the only events
	// this watch ever wrote.
	registryRows := 0
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.WatchID != installed.WatchID {
			continue
		}
		switch event.Kind {
		case jobstore.EventWatchRegistered, jobstore.EventWatchCleared:
			registryRows++
		default:
			t.Errorf("unexpected durable event %q for a no-send watch — callback cancellation does not reconstruct individual fires", event.Kind)
		}
	}
	// Guards the guard: a scan that matched nothing would pass the loop above
	// while proving nothing at all.
	if registryRows == 0 {
		t.Fatalf("scanned no events for watch %q; the evidence check above is vacuous", installed.WatchID)
	}
}

func TestRestartCancelsNoSendReceiverWatchWithSystemNotification(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	original, err := newJobManagerNoSync(stateDir, jobtest.OwnerSessionID, func(delivery.JobNotification) {})
	if err != nil {
		t.Fatalf("new job manager: %v", err)
	}
	freezeClock(original)
	rec, err := original.createShell(createShellOpts{Command: "npm run dev"})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	installed, err := original.configureWatch(watch.Request{
		Target:            rec.JobID,
		OutputMatch:       "ready",
		ReceiverSessionID: "S-parent",
		ReceiverNotify:    func(delivery.JobNotification) {},
	})
	if err != nil {
		t.Fatalf("install receiver watch: %v", err)
	}
	crashJobManager(t, original)

	var received []delivery.JobNotification
	restarted := restartJobManager(t, stateDir, jobtest.OwnerSessionID, func(n delivery.JobNotification) {
		received = append(received, n)
	})

	notices := watchChannelNotices(received)
	if len(notices) != 1 {
		t.Fatalf("restart cancellation notices = %+v, want exactly one", received)
	}
	reason := strings.TrimSpace(notices[0].Reason)
	body := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(reason, llm.SystemNotificationOpenTag), llm.SystemNotificationCloseTag))
	if !llm.IsMachineryNotificationText(reason) || body == "" {
		t.Fatalf("restart cancellation notice = %q, want a system notification with a nonempty body", notices[0].Reason)
	}
	watches, err := restarted.store.LoadWatches()
	if err != nil {
		t.Fatalf("load watches: %v", err)
	}
	if watch := watches[installed.WatchID]; watch == nil || watch.Active || watch.EndReason != "runtime_lost" || watch.ReceiverSessionID != "S-parent" {
		t.Fatalf("watch after restart = %+v, want inactive runtime_lost receiver S-parent", watch)
	}
}
