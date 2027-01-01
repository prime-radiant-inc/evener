package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// Production drain idle-backoff schedule. The supervisor owns the real
// cadence; these literals keep the integration journeys pinned to it so a
// schedule change fails here instead of moving the expectations with it.
const (
	drainBackoffFullRatePasses = 16
	drainBackoffSlowEvery      = 4
	drainBackoffDeepAfter      = 48
	drainBackoffDeepEvery      = 20
)

// outstandingWorkReasons names every signal treeHasOutstandingWork consults that
// is currently true, in the same order that function checks them.
//
// treeHasOutstandingWork answers a bare yes/no over eight independent signals,
// so a drain that returns clean and a tree that is outstanding a moment later
// produce a failure message naming none of them. That is precisely the case
// worth diagnosing, and it reproduces only under heavy parallel load, where a
// re-run to add prints is expensive and may not fail again.
func outstandingWorkReasons(s *Session) []string {
	var reasons []string
	if s.jobManager != nil {
		if n, err := s.jobManager.outstandingDrainJobCount(); err != nil {
			reasons = append(reasons, "outstandingDrainJobCount error: "+err.Error())
		} else if n > 0 {
			reasons = append(reasons, fmt.Sprintf("outstandingDrainJobCount=%d", n))
		}
		if s.jobManager.hasPendingWatchSends() {
			reasons = append(reasons, "hasPendingWatchSends")
		}
	}
	if n := s.peekNotifications(); n > 0 {
		reasons = append(reasons, fmt.Sprintf("peekNotifications=%d", n))
	}
	if s.hasPendingRootDelegateAttention() {
		reasons = append(reasons, "hasPendingRootDelegateAttention")
	}
	if s.hasPendingDelegateAttentionArmRetry() {
		reasons = append(reasons, "hasPendingDelegateAttentionArmRetry")
	}
	if s.hasPendingDelegateAttention() {
		reasons = append(reasons, "hasPendingDelegateAttention")
	}
	for _, sub := range s.liveDirectSubagents() {
		sub.mu.Lock()
		running, finalizing, driving := sub.running, sub.finalizing, sub.driving
		child := sub.sess
		sub.mu.Unlock()
		if running || finalizing || driving {
			reasons = append(reasons, fmt.Sprintf("subagent active(running=%v finalizing=%v driving=%v)", running, finalizing, driving))
		}
		// A delegate whose finish append failed holds drain work the run flags do
		// not show; name it so a failure here says why the tree was outstanding.
		if s.childDelegateRecoveryHeld(child) {
			reasons = append(reasons, "child "+child.id+": delegate finalization recovery held")
		}
		if child != nil {
			for _, r := range outstandingWorkReasons(child) {
				reasons = append(reasons, "child "+child.id+": "+r)
			}
		}
	}
	return reasons
}

// seedOwnedDurablePending writes an owned terminal job whose notification
// survives only in the durable ledger, with nothing queued in memory.
func seedOwnedDurablePending(t *testing.T, jm *jobManager, jobID string, jobType jobstore.JobType) {
	t.Helper()
	started := agenttest.ClockStart().Add(-time.Second)
	ended := agenttest.ClockStart()
	reason := "communicated"
	if jobType == jobstore.JobShell {
		reason = "exit_zero"
	}
	for _, ev := range []jobstore.Event{
		{Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobType, OwnerSessionID: jm.sessionID, VisibleToSession: jm.sessionID, StartedAt: &started},
		{Kind: jobstore.EventJobFinished, TS: ended, JobID: jobID, Status: jobstore.StatusCompleted, Reason: reason, EndedAt: &ended, TerminalGen: "gen-" + jobID},
		{Kind: jobstore.EventJobNotificationPending, TS: ended, JobID: jobID, TerminalGen: "gen-" + jobID},
	} {
		if err := jm.appendEvent(ev); err != nil {
			t.Fatalf("append %s: %v", ev.Kind, err)
		}
	}
}

// TestDrainJobTreeNoJobsReturnsImmediately verifies the drain is a no-op when
// the session never delegated: no pending notifications and no in-flight
// delegates means the tree is already terminal, so DrainJobTree returns at once
// with an empty result rather than blocking.
func TestDrainJobTreeNoJobsReturnsImmediately(t *testing.T) {
	t.Parallel()
	sess := newSession(t)

	done := make(chan struct{})
	var res string
	var err error
	go func() {
		res, err = sess.DrainJobTree(context.Background())
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("DrainJobTree blocked with no jobs in flight; expected immediate return")
	}
	if err != nil {
		t.Fatalf("DrainJobTree: %v", err)
	}
	if res != "" {
		t.Fatalf("expected empty result when no drain turn ran, got %q", res)
	}
}

// TestDrainJobTreeRescansWhenAWakeLandsMidPass pins the drain's quiescence
// verdict against the completion hand-off a single pass can straddle.
//
// treeHasOutstandingWork reads eight independent signals in sequence, so it is
// not a snapshot. A delegate completion hands its work UP the tree in two steps
// — deliverDelegatePacket arms the coordinator's root attention (raising this
// wake), then runSubagent clears the subagent's finalizing flag — while a pass
// reads the attention EARLY and the flag LATE. A pass that straddles the two
// steps sees both false even though at no instant were they both false, and the
// drain then returns "" and lets Close() SIGKILL a delegate notification that
// was already armed and waiting. That is the PRI-2441 B1 flake: a one-shot
// `evener run` printing "waiting on delegate" instead of the coordinator's real
// final answer.
//
// The wake is the one signal that survives the straddle, because every producer
// of drain-relevant work raises it. So the pass consumes the wake edge BEFORE it
// reads any state and re-checks it before concluding quiescence: a wake raised
// in between means the tree moved under the scan and the verdict is stale. Here
// the injected kick plays the concurrent completion, raising the wake mid-pass
// while leaving every signal the pass reads false — exactly the state a
// straddling pass observes.
func TestDrainJobTreeRescansWhenAWakeLandsMidPass(t *testing.T) {
	t.Parallel()
	sess := newSession(t)

	passes := 0
	kick := func(context.Context) error {
		passes++
		if passes == 1 {
			sess.notify()
		}
		return nil
	}
	process := func(context.Context, string, []ImageAttachment, EntryKind) (string, error) {
		t.Error("drain ran a notification turn with nothing queued")
		return "", nil
	}

	// recheck never fires: only the mid-pass wake may cause the second pass, so a
	// lost wake cannot be masked by the periodic re-check.
	res, err := sess.drainJobTreeWith(context.Background(), make(chan time.Time), kick, process)
	if err != nil {
		t.Fatalf("drainJobTreeWith: %v", err)
	}
	if res != "" {
		t.Fatalf("drain result = %q, want empty (no drain turn ran)", res)
	}
	if passes != 2 {
		t.Fatalf("drain passes = %d, want 2: a wake raised while a pass was deciding quiescence must invalidate that pass's verdict and force a re-scan", passes)
	}
}

// TestTreeHasOutstandingWorkCountsPendingDelegateDeliveries pins a sibling gap
// to the straddle above, through a different channel entirely:
// pendingDelegateDeliveries.
//
// acceptDelegateDeliveryPlan defers a delivery into that queue instead of
// delivering it immediately whenever the receiving session is
// SessionProcessing at that instant -- e.g. a second, unrelated delegate's
// completion targeting this session while the drain loop's own notification
// turn is already running one delivery. The deferral calls notify() exactly
// once, but treeHasOutstandingWork never reads pendingDelegateDeliveries at
// all (unlike outstandingDrainJobCount, peekNotifications, and every attention
// signal it does read). So once that one-shot wake is consumed, nothing about
// this session's state says a completion is still owed, and the drain
// concludes quiescence with a real delivery sitting undelivered -- letting
// Close() SIGKILL it. Same PRI-2441 symptom, different signal the original fix
// didn't touch.
//
// This test seeds the queue exactly the way acceptDelegateDeliveryPlan does
// (append under delegateDeliveryMu) and asks the read function the drain loop
// actually calls, so it is independent of how the entry got there.
func TestTreeHasOutstandingWorkCountsPendingDelegateDeliveries(t *testing.T) {
	t.Parallel()
	sess := newSession(t)

	sess.delegateDeliveryMu.Lock()
	sess.pendingDelegateDeliveries = append(sess.pendingDelegateDeliveries, delegateDeliveryPlan{})
	sess.delegateDeliveryMu.Unlock()

	outstanding, err := sess.treeHasOutstandingWork()
	if err != nil {
		t.Fatalf("treeHasOutstandingWork: %v", err)
	}
	if !outstanding {
		t.Fatal("treeHasOutstandingWork = false with a delegate delivery still pending; a deferred completion must keep the drain open")
	}

	live, err := sess.subtreeHasLiveComponent()
	if err != nil {
		t.Fatalf("subtreeHasLiveComponent: %v", err)
	}
	if !live {
		t.Fatal("subtreeHasLiveComponent = false with a delegate delivery still pending; the stall watchdog must not treat this as a genuine wedge, since kickDriveTree flushes it every pass")
	}
}

// TestDrainJobTreeWaitsWhilePendingDelegateDeliveryUnflushed proves the drain
// loop itself, not just the read function, respects a pending delegate
// delivery: with a kick that deliberately never flushes anything (isolating
// treeHasOutstandingWork's verdict from kickDriveTree's own behavior, which
// TestKickDriveTreeFlushesPendingDelegateDeliveries covers separately),
// drainJobTreeWith must block rather than ever declaring quiescence, exactly
// as TestDrainJobTreeReturnsOnContextCancel already pins for a stuck managed
// job. recheck is left permanently unfired, so the only way this run ends is
// wrongly quiescing (an immediate nil-error return, independent of ctx) or
// correctly blocking in waitDrainWake until cancel() reaches it.
func TestDrainJobTreeWaitsWhilePendingDelegateDeliveryUnflushed(t *testing.T) {
	t.Parallel()
	sess := newSession(t)

	sess.delegateDeliveryMu.Lock()
	sess.pendingDelegateDeliveries = append(sess.pendingDelegateDeliveries, delegateDeliveryPlan{})
	sess.delegateDeliveryMu.Unlock()

	kick := func(context.Context) error { return nil } // deliberately never flushes
	process := func(context.Context, string, []ImageAttachment, EntryKind) (string, error) {
		t.Error("drain ran a notification turn with nothing queued")
		return "", nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := sess.drainJobTreeWith(ctx, make(chan time.Time), kick, process)
		done <- err
	}()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("drainJobTreeWith error = %v, want context.Canceled: a pending delegate delivery must keep the drain open, not let it quiesce", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("drainJobTreeWith did not return after context cancellation")
	}
}

// TestKickDriveTreeFlushesPendingDelegateDeliveries pins the other half of the
// fix: counting a pending delivery as outstanding work only stops the drain
// from a FALSE quiescence. Something still has to resolve it, or the drain
// just waits out its stall timeout instead of making progress. kickDriveTree
// runs at the top of every pass (before the outstanding check), alongside
// drivePendingDelegateAttention and rematerializeDurablePendings -- the
// same "drive whatever is waiting" role -- so it is where the flush belongs.
//
// The seeded entry is a placeholder with no live controller, not a delegate
// produced by the real accept/defer path, so its OWN delivery attempt reports
// errDelegateStaleLease (the same "something else already resolved this"
// outcome a genuinely superseded delivery would produce) -- deliverDelegatePacket
// checks plan.controller before anything else. flushPendingDelegateDeliveries
// pops the queue entry before attempting delivery, so that pop -- not the
// placeholder's delivery outcome -- is the fact this test pins: did
// kickDriveTree reach into the queue at all.
func TestKickDriveTreeFlushesPendingDelegateDeliveries(t *testing.T) {
	t.Parallel()
	sess := newSession(t)

	sess.delegateDeliveryMu.Lock()
	sess.pendingDelegateDeliveries = append(sess.pendingDelegateDeliveries, delegateDeliveryPlan{})
	sess.delegateDeliveryMu.Unlock()

	err := sess.kickDriveTree(context.Background())
	if err != nil && !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("kickDriveTree: %v", err)
	}
	if sess.hasPendingDelegateDeliveries() {
		t.Fatal("kickDriveTree did not flush the pending delegate delivery")
	}
}

// TestKickDriveTreeDoesNotFlushBusyChildsPendingDelegateDeliveries pins a
// hazard in TestKickDriveTreeFlushesPendingDelegateDeliveries's own fix:
// kickDriveTreeWith recurses into every live child (liveDirectSubagents
// filters only on sub.closed) and, before this test, called
// flushPendingDelegateDeliveries there unconditionally. flushPendingDelegateDeliveries
// has no s.state check -- it was safe at its four pre-existing call sites only
// because every one of them runs ON the owning session's own turn goroutine.
// The drain's recursive call runs on the ANCESTOR's drain goroutine instead, so
// flushing a child that is actively running/driving/finalizing can splice a
// delivered notification into that child's history at a point its own round
// loop did not choose -- e.g. between an in-flight assistant tool call and its
// tool result, breaking message alternation. -race cannot catch this: every
// lock is held correctly, the hazard is purely about WHEN the mutation lands,
// not whether it races.
//
// driveSubagentNotificationTurn (subagents.go) already refuses to touch a
// child where sub.running || sub.driving || sub.finalizing; this test holds
// kickDriveTree to the same gate for the flush specifically. The child's own
// delivery queue must still count as outstanding work (so the ancestor's drain
// correctly keeps waiting on it) even though the ancestor must not be the one
// to flush it — the child's own turn machinery flushes at its next natural
// boundary instead.
func TestKickDriveTreeDoesNotFlushBusyChildsPendingDelegateDeliveries(t *testing.T) {
	t.Parallel()
	root := newSession(t)
	child := newSession(t)
	sub := &subagent{id: child.ID(), sess: child, running: true}
	root.subagents.mu.Lock()
	root.subagents.children.Track(child.ID(), sub)
	root.subagents.mu.Unlock()

	child.delegateDeliveryMu.Lock()
	child.pendingDelegateDeliveries = append(child.pendingDelegateDeliveries, delegateDeliveryPlan{})
	child.delegateDeliveryMu.Unlock()

	if err := root.kickDriveTree(context.Background()); err != nil {
		t.Fatalf("kickDriveTree: %v", err)
	}
	if !child.hasPendingDelegateDeliveries() {
		t.Fatal("kickDriveTree flushed a running child's pending delegate delivery; a busy child's own turn owns that mutation, not the ancestor's drain")
	}

	outstanding, err := root.treeHasOutstandingWork()
	if err != nil {
		t.Fatalf("treeHasOutstandingWork: %v", err)
	}
	if !outstanding {
		t.Fatal("treeHasOutstandingWork = false with the running child's delegate delivery still pending; skipping the flush must not also drop it from the outstanding count")
	}

	// Once the child is no longer busy, its own turn boundary has passed and
	// the ancestor's kick may flush it like any other idle child.
	sub.mu.Lock()
	sub.running = false
	sub.mu.Unlock()
	if err := root.kickDriveTree(context.Background()); err != nil && !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("kickDriveTree: %v", err)
	}
	if child.hasPendingDelegateDeliveries() {
		t.Fatal("kickDriveTree did not flush the child's pending delegate delivery once it stopped running")
	}
}

// TestDrainJobTreeReturnsOnContextCancel verifies the wait is bounded: a
// managed job that never completes (never signals, never leaves the running
// map) must not hang the drain forever — a cancelled context releases it.
func TestDrainJobTreeReturnsOnContextCancel(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		typ  jobstore.JobType
	}{
		{name: "shell", typ: jobstore.JobShell},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sess := newSession(t)
			jm := sess.jobManager
			rec := &jobstore.JobRecord{JobID: "stuck-" + tt.name, Type: tt.typ, Status: jobstore.StatusRunning, OwnerSessionID: sess.ID()}
			jm.mu.Lock()
			jm.runs.Put(&job.Run{Rec: rec})
			jm.mu.Unlock()
			defer func() {
				jm.mu.Lock()
				jm.runs.Remove(rec.JobID)
				jm.mu.Unlock()
			}()

			if n, err := jm.outstandingDrainJobCount(); err != nil || n != 1 {
				t.Fatalf("precondition: owned running managed job count = %d (err %v), want 1", n, err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := sess.DrainJobTree(ctx)
				done <- err
			}()
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("DrainJobTree error = %v, want context.Canceled", err)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("DrainJobTree did not return after context cancellation; hang-safety backstop failed")
			}
		})
	}
}

func TestCancelledManagedShellDrainStopsOnSessionClose(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	executor := newSignalCompletesStreamingExecutor()
	result := runShell(context.Background(), sess.jobManager, executor, shelltool.Request{
		Command:    "held managed shell",
		Background: true,
	})
	if result.JobID == "" || !result.RunningInBackground {
		t.Fatalf("background shell result = %+v, want a managed running job", result)
	}
	if n, err := sess.jobManager.outstandingDrainJobCount(); err != nil || n != 1 {
		t.Fatalf("outstanding managed jobs = %d (err %v), want 1", n, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	recheck := make(chan time.Time)
	kickEntered := make(chan int)
	releaseSecondKick := make(chan struct{})
	secondKickReleased := false
	releaseSecond := func() {
		if !secondKickReleased {
			close(releaseSecondKick)
			secondKickReleased = true
		}
	}
	t.Cleanup(releaseSecond)
	kickCount := 0
	drainDone := make(chan error, 1)
	go func() {
		_, err := sess.drainJobTreeWith(ctx, recheck, func(ctx context.Context) error {
			kickCount++
			select {
			case kickEntered <- kickCount:
			case <-ctx.Done():
				return ctx.Err()
			}
			if kickCount == 2 {
				<-releaseSecondKick
			}
			return sess.kickDriveTree(ctx)
		}, sess.ProcessInputKind)
		drainDone <- err
	}()
	select {
	case kick := <-kickEntered:
		if kick != 1 {
			t.Fatalf("first drain kick = %d, want 1", kick)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("managed-job drain did not enter its first cycle")
	}
	tickConsumed := make(chan struct{})
	go func() {
		select {
		case recheck <- time.Time{}:
			close(tickConsumed)
		case <-ctx.Done():
		}
	}()
	select {
	case <-tickConsumed:
	case <-time.After(30 * time.Second):
		t.Fatal("managed-job drain did not consume the controlled recheck")
	}
	select {
	case kick := <-kickEntered:
		if kick != 2 {
			t.Fatalf("second drain kick = %d, want 2", kick)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("managed-job drain did not re-enter after consuming its wait")
	}
	select {
	case err := <-drainDone:
		t.Fatalf("managed-job drain returned before caller cancellation: %v", err)
	default:
	}
	cancel()
	releaseSecond()
	select {
	case err := <-drainDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("DrainJobTree error = %v, want context.Canceled", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("DrainJobTree did not return after caller cancellation")
	}

	sess.Close()
	if signals := executor.signals.Load(); signals != 1 {
		t.Fatalf("shutdown signals = %d, want 1", signals)
	}
	select {
	case <-executor.done:
	default:
		t.Fatal("managed shell remained running after session shutdown")
	}
}

// TestRematerializeOwnedDrainJobPendings verifies the queue reconstruction uses
// the same ownership and managed-job eligibility as durable drain accounting.
// Reverting rematerialization to its former delegate-only filter would strand
// the owned shell and fail this test.
func TestRematerializeOwnedDrainJobPendings(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	jm := sess.jobManager
	seedOwnedDurablePending(t, jm, "shell-owned", jobstore.JobShell)

	started := agenttest.ClockStart().Add(-time.Second)
	ended := agenttest.ClockStart()
	for _, ev := range []jobstore.Event{
		{Kind: jobstore.EventJobStarted, TS: started, JobID: "shell-forwarded", Type: jobstore.JobShell, OwnerSessionID: "child-session", VisibleToSession: sess.ID(), StartedAt: &started},
		{Kind: jobstore.EventJobFinished, TS: ended, JobID: "shell-forwarded", Status: jobstore.StatusCompleted, Reason: "exit_zero", EndedAt: &ended, TerminalGen: "gen-shell-forwarded"},
		{Kind: jobstore.EventJobNotificationPending, TS: ended, JobID: "shell-forwarded", TerminalGen: "gen-shell-forwarded"},
	} {
		if err := jm.appendEvent(ev); err != nil {
			t.Fatalf("append %s: %v", ev.Kind, err)
		}
	}

	if n, err := jm.outstandingDrainJobCount(); err != nil || n != 1 {
		t.Fatalf("drain count with an owned and a forwarded shell = %d (err %v), want 1", n, err)
	}
	if err := sess.rematerializeDurablePendings(); err != nil {
		t.Fatalf("rematerializeDurablePendings: %v", err)
	}
	sess.pendingJobNotifsMu.Lock()
	got := pendingJobNotifications(&sess.jobNotifs)
	sess.pendingJobNotifsMu.Unlock()
	if len(got) != 1 {
		t.Fatalf("rematerialized notifications = %+v, want one owned shell", got)
	}
	gotTypes := make(map[string]string, len(got))
	for _, notification := range got {
		gotTypes[notification.JobID] = notification.JobType
	}
	if gotTypes["shell-owned"] != "shell" {
		t.Fatalf("rematerialized job ids and types = %v, want shell-owned shell", gotTypes)
	}
}

// TestDrainSettlesRootDurableOnlyPending is the kata h8mq regression: a
// managed job whose owner notification survives ONLY in the durable ledger
// (NotifyState==NotifyPending) with nothing queued in memory (peek==0) must not
// wedge the drain. outstandingDrainJobCount reads the durable ledger, so it
// counts the delegate as outstanding forever; but the loop's delivery gate is
// the in-memory queue, so without re-materializing the durable pending the drain
// never runs a notification turn and blocks until ctx cancellation. This state
// arises when a finalize's in-memory enqueue never lands or a revived job's
// deferred restore side effects are interrupted before arm_notifications.
func TestDrainSettlesRootDurableOnlyPending(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		jobID string
		typ   jobstore.JobType
	}{
		{name: "shell", jobID: "shell-root", typ: jobstore.JobShell},
	} {
		t.Run(tt.name, func(t *testing.T) {
			steps := make([]func(llm.Request) llm.Response, 6)
			for i := range steps {
				steps[i] = func(llm.Request) llm.Response { return agenttest.FinalResponse("ack") }
			}
			sess := newSession(t, withSteps(steps...), withConfig(SessionConfig{}))
			jm := sess.jobManager
			seedOwnedDurablePending(t, jm, tt.jobID, tt.typ)
			if p := sess.peekNotifications(); p != 0 {
				t.Fatalf("precondition: expected empty in-memory queue, got %d", p)
			}
			if n, err := jm.outstandingDrainJobCount(); err != nil || n != 1 {
				t.Fatalf("drain count before enqueue = %d (err %v), want 1", n, err)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if _, err := sess.DrainJobTree(ctx); err != nil {
				t.Fatalf("DrainJobTree wedged on a durable-only pending: %v", err)
			}
			requireNotificationState(t, jm, tt.jobID, jobstore.NotifyDelivered)
			if p := sess.peekNotifications(); p != 0 {
				t.Fatalf("expected 0 pending notifications after drain, got %d", p)
			}
		})
	}
}

// TestDrainSettlesAlreadyInjectedDurablePending is the adversarial-review
// regression for kata h8mq: an owned NotifyPending managed job whose
// <job-notification> block is ALREADY in history (a crash between
// appendSteeringTurnDurablyForOwner and markJobNotificationsDelivered left it injected but
// unmarked) with an empty in-memory queue is still counted outstanding, so the
// drain must re-materialize it. The already-injected record settles through the
// injectedJobNotifs path, which marks it Delivered WITHOUT re-appending to
// history — so the drain settles and the block is not duplicated.
func TestDrainSettlesAlreadyInjectedDurablePending(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		jobID string
		typ   jobstore.JobType
	}{
		{name: "shell", jobID: "shell-injected", typ: jobstore.JobShell},
	} {
		t.Run(tt.name, func(t *testing.T) {
			steps := make([]func(llm.Request) llm.Response, 6)
			for i := range steps {
				steps[i] = func(llm.Request) llm.Response { return agenttest.FinalResponse("ack") }
			}
			sess := newSession(t, withSteps(steps...), withConfig(SessionConfig{}))
			jm := sess.jobManager
			seedOwnedDurablePending(t, jm, tt.jobID, tt.typ)

			injected := `<job-notification job_id="` + tt.jobID + `" status="completed"></job-notification>`
			sess.appendTurn(schema.TurnSteering, llm.User(injected))
			if !sess.jobNotificationAlreadyInjected(tt.jobID) {
				t.Fatalf("precondition: %s must be detected as already injected in history", tt.jobID)
			}
			blocksBefore := countHistoryNeedle(sess, `job_id="`+tt.jobID+`"`)

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if _, err := sess.DrainJobTree(ctx); err != nil {
				t.Fatalf("DrainJobTree wedged on an already-injected durable pending: %v", err)
			}
			requireNotificationState(t, jm, tt.jobID, jobstore.NotifyDelivered)
			if blocksAfter := countHistoryNeedle(sess, `job_id="`+tt.jobID+`"`); blocksAfter != blocksBefore {
				t.Fatalf("already-injected block must not be re-appended: had %d, now %d", blocksBefore, blocksAfter)
			}
		})
	}
}

func requireNotificationState(t *testing.T, jm *jobManager, jobID string, want jobstore.NotifyState) {
	t.Helper()
	record, err := jm.loadStoredJob(jobID)
	if err != nil {
		t.Fatalf("load records: %v", err)
	}
	if record == nil || record.NotifyState != want {
		t.Fatalf("record %s notification state = %v, want %v", jobID, record, want)
	}
}

func countHistoryNeedle(s *Session, needle string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, turn := range s.history {
		if strings.Contains(turn.Message.Text(), needle) {
			n++
		}
	}
	return n
}

// TestDrainSettlesChildDurableOnlyPending is the recursive (isolation-delegate)
// form of kata h8mq: a live retained child whose OWN subtree carries a durable-
// only pending (peek==0) must not wedge the root drain. treeHasOutstandingWork
// recurses into the child and counts its durable pending, but
// driveChildrenWithUndeliveredAttention only drives a child whose in-memory queue
// is non-empty — so the child is never driven to settle it. The drain kick must
// re-materialize the child's stranded pending so the existing drive-down path
// delivers it.
func TestDrainSettlesChildDurableOnlyPending(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		jobID string
		typ   jobstore.JobType
	}{
		{name: "shell", jobID: "shell-child", typ: jobstore.JobShell},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rootSteps := make([]func(llm.Request) llm.Response, 8)
			for i := range rootSteps {
				rootSteps[i] = func(llm.Request) llm.Response { return agenttest.FinalResponse("root-ack") }
			}
			root := newSession(t, withSteps(rootSteps...), withConfig(SessionConfig{}))

			childSteps := make([]func(llm.Request) llm.Response, 8)
			for i := range childSteps {
				childSteps[i] = func(llm.Request) llm.Response { return agenttest.FinalResponse("child-ack") }
			}
			child := newSession(t, withSteps(childSteps...), withConfig(SessionConfig{}))
			childID := child.ID()

			root.subagents.mu.Lock()
			root.subagents.children.Track(childID, &subagent{id: childID, sess: child})
			root.subagents.mu.Unlock()
			defer func() {
				root.subagents.mu.Lock()
				root.subagents.children.Remove(childID)
				root.subagents.mu.Unlock()
			}()

			seedOwnedDurablePending(t, child.jobManager, tt.jobID, tt.typ)
			if p := child.peekNotifications(); p != 0 {
				t.Fatalf("precondition: child in-memory queue must be empty, got %d", p)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if _, err := root.DrainJobTree(ctx); err != nil {
				t.Fatalf("DrainJobTree wedged on a child's durable-only pending: %v", err)
			}
			requireNotificationState(t, child.jobManager, tt.jobID, jobstore.NotifyDelivered)
		})
	}
}

func TestDrainJobTreeBatchesQueuedShellNotifications(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("batch handled") })
	sess := newSession(t, withAdapter(adapter), withConfig(SessionConfig{}))
	jm := sess.jobManager
	seedOwnedDurablePending(t, jm, "shell-batch-one", jobstore.JobShell)
	seedOwnedDurablePending(t, jm, "shell-batch-two", jobstore.JobShell)

	ctx := tripwireCtx(t)
	result, err := sess.DrainJobTree(ctx)
	if err != nil {
		t.Fatalf("DrainJobTree: %v", err)
	}
	if result != "batch handled" {
		t.Fatalf("DrainJobTree result = %q, want batch handled", result)
	}
	requests := adapter.Requests()
	if len(requests) != 1 {
		t.Fatalf("model requests = %d, want one batched notification turn", len(requests))
	}
	if !requestsContain(requests, `job_id="shell-batch-one"`, `job_id="shell-batch-two"`) {
		t.Fatalf("batched request did not contain both shell notifications: %+v", requests)
	}
	requireNotificationState(t, jm, "shell-batch-one", jobstore.NotifyDelivered)
	requireNotificationState(t, jm, "shell-batch-two", jobstore.NotifyDelivered)
}

func TestDrainJobTreeConsumesRootDelegateAttentionBeforeCompletion(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	const (
		attentionID = "delegate:dlg_drain/delivery/1"
		content     = `<delegate-notification delegate_id="dlg_drain">drain me</delegate-notification>`
	)
	requestSawAttention := false
	root := newSession(t,
		withDir(stateDir),
		withConfig(SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1}),
		withSteps(func(req llm.Request) llm.Response {
			requestSawAttention = requestContainsText(req, content)
			return agenttest.ToolCallResponse(communicateCall("root-attention-drain", "root attention drained"))
		}),
	)
	if _, err := root.appendDelegateNotificationDurably(attentionID, content); err != nil {
		t.Fatalf("append root attention: %v", err)
	}
	if err := root.armDelegateAttention(attentionID); err != nil {
		t.Fatalf("arm root attention after source settlement: %v", err)
	}

	result, err := root.drainJobTreeWith(context.Background(), make(chan time.Time), root.kickDriveTree, root.ProcessInputKind)
	if err != nil {
		t.Fatalf("DrainJobTree: %v", err)
	}
	if result != "root attention drained" {
		t.Fatalf("DrainJobTree result = %q, want root attention drained", result)
	}
	if !requestSawAttention {
		t.Fatal("DrainJobTree completed without delivering durable root attention")
	}
	fold, err := attentionfold.Read(transcriptPath(stateDir, root.ID()), root.ID())
	if err != nil {
		t.Fatalf("read root attention fold: %v", err)
	}
	if pending := fold.PendingIDs(); len(pending) != 0 {
		t.Fatalf("DrainJobTree left root attention pending: %#v", pending)
	}
	if outstanding, err := root.treeHasOutstandingWork(); err != nil || outstanding {
		t.Fatalf("root work after DrainJobTree = %v, err %v; want quiescent", outstanding, err)
	}
	if root.sessionWorkPending() {
		t.Fatal("root work-pending remained set after DrainJobTree consumed attention")
	}
}

// TestDrainJobTreeWaitsForRunningDelegate verifies the drain re-drives the
// coordinator when a backgrounded delegate completes, rather than returning
// while the child is still running.
func TestDrainJobTreeWaitsForRunningDelegate(t *testing.T) {
	t.Parallel()
	// Every turn (the delegate child's, then this session's notification turns)
	// cleanly communicates end_turn, so the delegate completes via the real
	// result-tool path rather than a bare-text turn error.
	steps := make([]func(llm.Request) llm.Response, 12)
	for i := range steps {
		steps[i] = func(llm.Request) llm.Response { return agenttest.FinalResponse("done") }
	}
	stateDir := t.TempDir()
	sess := newSession(t, withDir(stateDir), withSteps(steps...), withConfig(SessionConfig{
		StateDir:         stateDir,
		MaxSubagentDepth: 2,
	}))

	// Background a delegate; it runs to completion in its own goroutine and
	// enqueues a completion notification on this session.
	res := sess.createDelegate(context.Background(), delegateArgs{
		Task: "do a small unit of work and communicate done",
	})
	if res.Err != nil {
		t.Fatalf("createDelegate: %v", res.Err)
	}

	ctx := tripwireCtx(t)
	if _, err := sess.DrainJobTree(ctx); err != nil {
		t.Fatalf("DrainJobTree: %v", err)
	}

	// After draining, the stable delegate run is settled and nothing is pending.
	aggregate := delegateAggregateSnapshot(t, sess.delegateController, res.DelegateID)
	if aggregate.CurrentRunOpen {
		t.Fatalf("delegate %s still has an open run after drain: %#v", res.DelegateID, aggregate)
	}
	if outstanding, err := sess.treeHasOutstandingWork(); err != nil || outstanding {
		t.Fatalf("tree remains outstanding after delegate drain: outstanding=%v err=%v reasons=%v",
			outstanding, err, outstandingWorkReasons(sess))
	}
	if p := sess.peekNotifications(); p != 0 {
		t.Fatalf("expected 0 pending notifications after drain, got %d", p)
	}
}

func TestDrainJobTreeWaitsForForegroundPromotedShell(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("foreground shell handled") })
	sess := newSession(t, withAdapter(adapter), withConfig(SessionConfig{
		clock: clk,
	}))
	sess.stopLaneResidueSweepTimer()
	se := newDelayedSuccessStreamingExecutor()
	releaseShell := func() {
		select {
		case <-se.release:
		default:
			close(se.release)
		}
	}
	t.Cleanup(releaseShell)
	resultCh := make(chan shelltool.Result, 1)
	go func() {
		resultCh <- runShell(context.Background(), sess.jobManager, se, shelltool.Request{
			Command:        "delayed foreground success",
			BlockTimeoutMS: 1,
		})
	}()
	clk.BlockUntil(1)
	clk.Advance(time.Duration(job.ClampBlockTimeoutMS(1)+1) * time.Millisecond)

	var shell shelltool.Result
	select {
	case shell = <-resultCh:
	case <-time.After(30 * time.Second):
		t.Fatal("runShell did not return after the foreground wait bound")
	}
	if shell.JobID == "" || shell.Status != string(jobstore.StatusRunning) || shell.Reason != "foreground_timeout" {
		t.Fatalf("runShell result = %+v, want durable running foreground_timeout job", shell)
	}
	live, ok := sess.jobManager.observeRunningJob(shell.JobID, "")
	if !ok {
		t.Fatalf("promoted shell %s missing from live jobs", shell.JobID)
	}
	if !live.Background {
		t.Fatal("foreground-promoted shell live record has Background=false; promotion must record that the command now runs in the background")
	}
	if n, err := sess.jobManager.outstandingDrainJobCount(); err != nil || n != 1 {
		t.Fatalf("outstanding drain jobs = %d (err %v), want 1", n, err)
	}

	releaseShell()
	ctx := tripwireCtx(t)
	result, err := sess.DrainJobTree(ctx)
	if err != nil {
		t.Fatalf("DrainJobTree: %v", err)
	}
	if result != "foreground shell handled" {
		t.Fatalf("DrainJobTree result = %q, want foreground shell handled", result)
	}
	requests := adapter.Requests()
	if len(requests) != 1 || !requestsContain(requests, "<job-notification", `job_id="`+shell.JobID+`"`, `status="completed"`) {
		t.Fatalf("notification-turn requests = %+v, want one completed notification for %s", requests, shell.JobID)
	}
	if n, err := sess.jobManager.outstandingDrainJobCount(); err != nil || n != 0 {
		t.Fatalf("outstanding drain jobs after drain = %d (err %v), want 0", n, err)
	}
	if pending := sess.peekNotifications(); pending != 0 {
		t.Fatalf("queued notifications after drain = %d, want 0", pending)
	}
}

// TestDrainDoesNotExcuseFiredReadinessWatch verifies that an output-match watch
// that already fired is not a live excuse for the still-running background job.
// The watch remains armed for later output, but only an unfired condition can
// tell a one-shot drain that the model explicitly awaits this job.
func TestDrainDoesNotExcuseFiredReadinessWatch(t *testing.T) {
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("readiness acknowledged") })
	sess := newSession(t, withAdapter(adapter), withConfig(SessionConfig{TurnEndsProcess: true}))
	shell := sess.reg.ExecuteCall(context.Background(), sess.env, llm.ToolCallData{
		ID: "shell", Name: "shell", Arguments: json.RawMessage(`{"command":"printf READY\\n; ` + idleShellCommand + `","mode":"background"}`),
	})
	if shell.IsError {
		t.Fatalf("shell: %s", shell.Output)
	}
	var started struct {
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal(toolResultJSON(shell), &started); err != nil || started.JobID == "" {
		t.Fatalf("shell result: %v %s", err, shell.Output)
	}
	t.Cleanup(func() {
		_, _ = sess.jobManager.stop(started.JobID)
		waitForShellDone(t, sess.jobManager, started.JobID)
	})
	testwait.Until(t, "READY output", func() bool {
		data, _, _, err := sess.jobManager.readOutput(started.JobID, job.MaxOutputRetentionBytes)
		return err == nil && strings.Contains(data, "READY")
	})
	watch := sess.reg.ExecuteCall(context.Background(), sess.env, llm.ToolCallData{
		ID: "watch", Name: "job_watch", Arguments: json.RawMessage(`{"operation":"create","source":"` + started.JobID + `","output_match":"READY"}`),
	})
	if watch.IsError {
		t.Fatalf("watch: %s", watch.Output)
	}
	var fired, live bool
	for _, watch := range sess.jobManager.watchStatusSnapshots() {
		if watch.cfg.Target == started.JobID {
			live = true
			fired = watch.cfg.Accounting.Deliveries() > 0 && watch.cfg.Accounting.Matches() > 0
		}
	}
	if !fired || !live {
		t.Fatalf("attach lifecycle did not fire and retain watch: fired=%v live=%v", fired, live)
	}
	ctx, cancel := context.WithTimeout(context.Background(), testwait.Budget(t))
	defer cancel()
	if _, err := sess.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
		t.Fatalf("deliver fired readiness notification: %v", err)
	}
	ids, sole, err := sess.undisposedBackgroundDrainJobs()
	if err != nil {
		t.Fatal(err)
	}
	if !sole || len(ids) != 1 || ids[0] != started.JobID {
		t.Fatalf("fired readiness watch still excuses job: ids=%v sole=%v", ids, sole)
	}
}

// A completion can reach the delegate's attention queue after a drain pass's
// turn gate read no owed attention but before that pass counts the tree's
// outstanding work. The pass's outstanding scan does not read a delegate's own
// pending attention, so the pass would return quiescent with the completion
// undriven. The drain re-reads the turn gate's attention predicate at that
// verdict; this test commits a stable shell completion in exactly that interval
// and requires the completion turn to run before the drain returns.
func TestDrainJobTreeRechecksUndrivenAttentionBeforeReturningQuiescent(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sess := newSession(t, withDir(stateDir), withConfig(SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1}))
	controller, _ := newDelegateControllerTestHarness(t, 1, 1)
	const delegateID = "dlg_drain_recheck"
	seedDelegateControllerIdle(t, controller, delegateID, "")
	sess.delegateController = controller
	sess.owningDelegateID = delegateID

	const attentionID = "shell:job-recheck:1"
	committed := false
	updateSessionTestConfig(sess, func(cfg *testConfig) {
		cfg.jobTreeDrainBeforeOutstanding = func(s *Session) {
			if committed {
				return
			}
			committed = true
			if _, err := s.appendDelegateNotificationDurably(attentionID, "SHELL_COMPLETION_RECHECK"); err != nil {
				t.Errorf("append completion attention: %v", err)
				return
			}
			added, blocker, _, _, err := s.delegateController.tryOpenDelegateAttention(delegateID, attentionID)
			if err != nil || blocker != nil || !added {
				t.Errorf("commit completion attention: added=%v blocker=%v err=%v", added, blocker, err)
			}
		}
	})

	turns := 0
	stopAfterTurn := errors.New("drain recheck test: completion turn recorded")
	ctx := tripwireCtx(t)
	_, err := sess.drainJobTreeWith(ctx, make(chan time.Time), func(context.Context) error { return nil },
		func(_ context.Context, _ string, _ []ImageAttachment, kind EntryKind) (string, error) {
			turns++
			if kind != EntryNotification {
				t.Errorf("completion turn kind = %v, want EntryNotification", kind)
			}
			return "", stopAfterTurn
		})
	if !errors.Is(err, stopAfterTurn) {
		t.Fatalf("drain returned %v after %d completion turns; a completion queued between the turn gate and the outstanding scan must run its completion turn before the drain returns", err, turns)
	}
	if !committed {
		t.Fatal("the drain gate interval was never exercised")
	}
}

// addDrainChild registers a live direct child session under root.
func addDrainChild(t *testing.T, root *Session) *Session {
	t.Helper()
	child := newSession(t)
	root.subagents.mu.Lock()
	root.subagents.children.Track(child.ID(), &subagent{id: child.ID(), sess: child})
	root.subagents.mu.Unlock()
	return child
}

// stopGateChild records that root's delegate for child was stopped by its
// parent, which is what makes the drain treat child as stop-gated.
func stopGateChild(t *testing.T, root, child *Session) {
	t.Helper()
	const delegateID = "dlg_drain_stop_gate"
	started := agenttest.ClockStart().Add(-time.Second)
	descriptor := stableToolDescriptor(root, delegateID, "")
	descriptor.ChildSessionID = child.ID()
	lease := delegateLease{delegateID: delegateID, generation: 1}
	packet := delegateStoppedTerminalPacket()
	root.delegateController.mu.Lock()
	defer root.delegateController.mu.Unlock()
	if _, err := root.delegateController.appendLocked(
		delegatestore.Event{Kind: delegatestore.EventDelegateCreated, DelegateID: delegateID, Created: &delegatestore.DelegateCreated{Descriptor: descriptor}},
		delegateControllerRunStartedEvent(delegateID, lease.generation, delegatestore.TriggerInitial, started),
		delegatestore.Event{Kind: delegatestore.EventDelegateSubtreeStopRequested, DelegateID: delegateID, SubtreeStopRequested: &delegatestore.SubtreeStopRequested{TargetDelegateID: delegateID}},
		delegateRunFinishedEvent(lease, delegatestore.OutcomeStopped, delegatestore.DispositionTerminalError, "stopped_by_parent", agenttest.ClockStart(), delegateDeliveryID(delegateID, lease.generation), &packet),
	); err != nil {
		t.Fatal(err)
	}
}

// neverProcess fails the test if the drain runs a notification turn.
func neverProcess(t *testing.T) func(context.Context, string, []ImageAttachment, EntryKind) (string, error) {
	return func(context.Context, string, []ImageAttachment, EntryKind) (string, error) {
		t.Error("drain ran a notification turn")
		return "", nil
	}
}

// Notifying the drain twice before it looks leaves a single queued wake, and a
// notify after it was consumed queues a new one.
func TestDrainWakeCoalescesNotifications(t *testing.T) {
	t.Parallel()
	wake, notify := newDrainWake()
	notify()
	notify()
	if !takeDrainWake(wake) {
		t.Fatal("notify queued no wake")
	}
	if takeDrainWake(wake) {
		t.Fatal("two notifies queued two wakes")
	}
	notify()
	if !takeDrainWake(wake) {
		t.Fatal("notify after the wake was consumed queued no wake")
	}
}

// waitDrainWake says which rail released it, so the drain can carry a consumed
// wake forward, and surfaces cancellation.
func TestWaitDrainWakeReportsWhatReleasedTheWait(t *testing.T) {
	t.Parallel()
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	queuedWake := func() chan struct{} {
		wake := make(chan struct{}, 1)
		wake <- struct{}{}
		return wake
	}
	queuedRecheck := func() chan time.Time {
		recheck := make(chan time.Time, 1)
		recheck <- agenttest.ClockStart()
		return recheck
	}
	for _, tc := range []struct {
		name      string
		ctx       context.Context
		wake      chan struct{}
		recheck   chan time.Time
		wantWoke  bool
		wantError error
	}{
		{name: "wake", ctx: context.Background(), wake: queuedWake(), recheck: make(chan time.Time), wantWoke: true},
		{name: "recheck", ctx: context.Background(), wake: make(chan struct{}), recheck: queuedRecheck()},
		{name: "cancelled", ctx: cancelled, wake: make(chan struct{}), recheck: make(chan time.Time), wantError: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			woke, err := waitDrainWake(tc.ctx, tc.wake, tc.recheck)
			if woke != tc.wantWoke || !errors.Is(err, tc.wantError) {
				t.Fatalf("waitDrainWake = (%v, %v), want (%v, %v)", woke, err, tc.wantWoke, tc.wantError)
			}
		})
	}
}

// A child whose job store cannot be read is reported as an error, not as
// having no outstanding work.
func TestDrainTreeHasOutstandingWorkReturnsChildStoreFault(t *testing.T) {
	t.Parallel()
	root := newSession(t)
	child := addDrainChild(t, root)
	if err := child.jobManager.closeStoreOnly(); err != nil {
		t.Fatal(err)
	}

	outstanding, err := root.treeHasOutstandingWork()
	if outstanding || !errors.Is(err, jobstore.ErrStoreClosed) {
		t.Fatalf("treeHasOutstandingWork = (%v, %v), want (false, ErrStoreClosed)", outstanding, err)
	}
}

// The drain neither returns quiescent nor spins when its own job store cannot
// be read: it ends with the store's error, with or without the real kick.
func TestDrainJobTreeReturnsStoreFault(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		drain func(*testing.T, *Session) (string, error)
	}{
		{name: "outstanding_scan", drain: func(t *testing.T, s *Session) (string, error) {
			return s.drainJobTreeWith(context.Background(), make(chan time.Time), func(context.Context) error { return nil }, neverProcess(t))
		}},
		{name: "default_kick", drain: func(_ *testing.T, s *Session) (string, error) {
			return s.drainJobTreeWith(context.Background(), make(chan time.Time), s.kickDriveTree, s.ProcessInputKind)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newSession(t)
			if err := s.jobManager.closeStoreOnly(); err != nil {
				t.Fatal(err)
			}
			result, err := tc.drain(t, s)
			if result != "" || !errors.Is(err, jobstore.ErrStoreClosed) {
				t.Fatalf("drain = (%q, %v), want (empty, ErrStoreClosed)", result, err)
			}
		})
	}
}

// A kick failure ends the drain with that failure before any notification turn.
func TestDrainJobTreeReturnsKickFault(t *testing.T) {
	t.Parallel()
	want := errors.New("kick fault")
	s := newSession(t)
	result, err := s.drainJobTreeWith(context.Background(), make(chan time.Time), func(context.Context) error { return want }, neverProcess(t))
	if result != "" || !errors.Is(err, want) {
		t.Fatalf("drain = (%q, %v), want (empty, the kick fault)", result, err)
	}
}

// A failed notification turn ends the drain with that failure.
func TestDrainJobTreeReturnsNotificationTurnFault(t *testing.T) {
	t.Parallel()
	want := errors.New("turn fault")
	s := newSession(t)
	s.enqueueJobNotification(delivery.JobNotification{Kind: delivery.JobNotificationKindWatch, Status: delivery.JobNotificationEventWatch})
	turns := 0
	result, err := s.drainJobTreeWith(context.Background(), make(chan time.Time), func(context.Context) error { return nil },
		func(context.Context, string, []ImageAttachment, EntryKind) (string, error) {
			turns++
			return "", want
		})
	if result != "" || !errors.Is(err, want) || turns != 1 {
		t.Fatalf("drain = (%q, %v) after %d turns, want (empty, the turn fault) after 1", result, err, turns)
	}
}

// The kick reaches this session and every live child, and a failure at either
// level is returned.
func TestDrainKickDriveTreeVisitsEveryLevelAndReturnsItsFaults(t *testing.T) {
	t.Parallel()
	want := errors.New("kick fault")
	root := newSession(t)
	child := addDrainChild(t, root)

	var visited []*Session
	if err := root.kickDriveTreeWith(context.Background(), func(s *Session, _ context.Context) error {
		visited = append(visited, s)
		return nil
	}); err != nil {
		t.Fatalf("kick: %v", err)
	}
	if len(visited) != 2 || visited[0] != root || visited[1] != child {
		t.Fatalf("kicked sessions = %v, want root then child", visited)
	}

	for name, failing := range map[string]*Session{"root": root, "child": child} {
		err := root.kickDriveTreeWith(context.Background(), func(s *Session, _ context.Context) error {
			if s == failing {
				return want
			}
			return nil
		})
		if !errors.Is(err, want) {
			t.Fatalf("%s kick fault = %v, want the fault", name, err)
		}
	}
}

// A child its parent stopped is never driven and never holds the drain open,
// even while it has attention queued.
func TestDrainStopGatedChildIsNeitherKickedNorOutstanding(t *testing.T) {
	t.Parallel()
	root := newSession(t)
	child := addDrainChild(t, root)
	stopGateChild(t, root, child)
	child.enqueueJobNotification(delivery.JobNotification{JobID: "gated-attention"})

	if err := root.kickDriveTreeWith(context.Background(), func(s *Session, _ context.Context) error {
		if s == child {
			t.Error("kick drove the stop-gated child")
		}
		return nil
	}); err != nil {
		t.Fatalf("kick: %v", err)
	}
	if outstanding, err := root.treeHasOutstandingWork(); err != nil || outstanding {
		t.Fatalf("treeHasOutstandingWork = (%v, %v), want (false, nil)", outstanding, err)
	}
	if live, err := root.subtreeHasLiveComponent(); err != nil || live {
		t.Fatalf("subtreeHasLiveComponent = (%v, %v), want (false, nil)", live, err)
	}
}

// A session that is being retired refuses the kick's delivery flush, and that
// refusal ends the kick before anything is driven.
func TestDrainKickReturnsRetirementRefusalWithoutDriving(t *testing.T) {
	t.Parallel()
	root := newSession(t)
	retirement, err := NewRetirementController(0, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	retirement.mu.Lock()
	retirement.phase = "retiring"
	retirement.mu.Unlock()
	root.retirementController.Store(retirement)

	driven := false
	err = root.kickDriveTreeWith(context.Background(), func(*Session, context.Context) error {
		driven = true
		return nil
	})
	if !errors.Is(err, ErrRetirementUnavailable) {
		t.Fatalf("kick = %v, want ErrRetirementUnavailable", err)
	}
	if driven {
		t.Fatal("kick drove the session after its flush was refused")
	}
}

// backoffDrain runs the drain over live watch-send residue with a stub kick
// that counts every pass the schedule allowed to kick. The residue keeps the
// tree outstanding and live, so the loop parks after every pass and each
// recheck tick releases exactly one pass.
type backoffDrain struct {
	recheck chan time.Time
	kicks   *atomic.Int32
	done    chan struct{}
	cancel  context.CancelFunc
}

func startBackoffDrain(t *testing.T, sess *Session) *backoffDrain {
	t.Helper()
	seedWatchSendResidue(t, sess)
	ctx, cancel := context.WithCancel(context.Background())
	d := &backoffDrain{
		recheck: make(chan time.Time),
		kicks:   new(atomic.Int32),
		done:    make(chan struct{}),
		cancel:  cancel,
	}
	kick := func(context.Context) error {
		d.kicks.Add(1)
		return nil
	}
	go func() {
		defer close(d.done)
		_, _ = sess.drainJobTreeWith(ctx, d.recheck, kick, stallProcess)
	}()
	return d
}

func awaitDrainCancel(t *testing.T, cancel context.CancelFunc, done <-chan struct{}) {
	t.Helper()
	cancel()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("drain did not return after context cancel")
	}
}

// waitDrainBackoffKicks blocks until the drain's kick stub has run want times
// (failing if the drain returns first or the deadline passes). A recheck send
// completing proves only that waitDrainWake consumed the tick, not that the
// released pass ran its kick gate — so tests must synchronize on this
// observable count before asserting or cancelling, never straight after the
// send loop.
func waitDrainBackoffKicks(t *testing.T, done <-chan struct{}, kicks *atomic.Int32, want int32, what string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for kicks.Load() < want {
		if time.Now().After(deadline) {
			t.Fatalf("%s: kicks = %d, want at least %d after 30s: the loop never ran its kick gate", what, kicks.Load(), want)
		}
		select {
		case <-done:
			t.Fatalf("%s: drain returned early with kicks = %d, want at least %d", what, kicks.Load(), want)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// TestDrainIdleBackoffKickCadence pins the adaptive kick schedule added for
// perf(drain-dirty): a drain that stays quiet (outstanding work remains but
// nothing moves) kicks every pass for the first drainBackoffFullRatePasses
// passes, then throttles to every drainBackoffSlowEvery-th pass, then to
// every drainBackoffDeepEvery-th pass past drainBackoffDeepAfter. The
// watchdog must stay unreachable throughout (live residue suppresses it), so a
// missing kick shows up as a kick-count shortfall, not a verdict change.
func TestDrainIdleBackoffKickCadence(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	d := startBackoffDrain(t, sess)
	defer d.cancel()

	// Drive exactly drainBackoffDeepAfter+2*drainBackoffDeepEvery quiet
	// passes and count the kicks the schedule allowed.
	const passes = drainBackoffDeepAfter + 2*drainBackoffDeepEvery
	// Expected kicks: full-rate prefix (one per pass) + slow tier (passes
	// 16..47 kick when quietPasses%4==0) + deep tier (passes 48..87 kick when
	// quietPasses%20==0). quietPasses equals the pass index (0-based) at the
	// gate, so expected = 16 + (passes 16..47 with i%4==0) + (passes 48..87
	// with i%20==0).
	want := int32(drainBackoffFullRatePasses)
	for i := drainBackoffFullRatePasses; i < passes; i++ {
		every := drainBackoffSlowEvery
		if i >= drainBackoffDeepAfter {
			every = drainBackoffDeepEvery
		}
		if i%every == 0 {
			want++
		}
	}
	for range passes {
		select {
		case d.recheck <- time.Now():
		case <-d.done:
			t.Fatal("drain returned early; want it to keep waiting on live residue")
		}
		// Each send releases exactly one parked pass and the next send blocks
		// until that pass parks again, so the send count equals the completed
		// pass count. A completed send proves only that the tick was consumed,
		// not that the released pass ran its kick gate — the final count is
		// awaited on kicks below instead of assumed here.
	}
	// Synchronize on the observable kick count before cancelling: asserting
	// straight after the send loop can miss the last pass's kick gate.
	waitDrainBackoffKicks(t, d.done, d.kicks, want, "kick cadence")
	awaitDrainCancel(t, d.cancel, d.done)

	if got := d.kicks.Load(); got != want {
		t.Fatalf("kicks over %d quiet passes = %d, want %d (full-rate %d + throttled cadence)", passes, got, want, drainBackoffFullRatePasses)
	}
}

// TestDrainIdleBackoffWakeResetsToFullRate pins the other half of the schedule:
// a wake edge (new work arriving mid-backoff) returns the loop to full-rate
// kicks immediately instead of letting a completion wait out the throttle.
func TestDrainIdleBackoffWakeResetsToFullRate(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	d := startBackoffDrain(t, sess)
	defer d.cancel()

	// Push past the full-rate prefix into the throttled tier. Each send
	// releases one parked pass, so the send count equals the completed pass
	// count — but a completed send proves only that the tick was consumed, not
	// that the released pass ran its kick gate. Wait for the observable count
	// before reading it.
	wantEntering := int32(drainBackoffFullRatePasses) + 1
	for range drainBackoffFullRatePasses + 2 {
		select {
		case d.recheck <- time.Now():
		case <-d.done:
			t.Fatal("drain returned during backoff entry")
		}
	}
	waitDrainBackoffKicks(t, d.done, d.kicks, wantEntering, "backoff entry")
	before := d.kicks.Load()
	if before != wantEntering {
		t.Fatalf("kicks entering backoff = %d, want %d (prefix full-rate plus first slow-tier kick)", before, wantEntering)
	}

	// New work: a wake edge. Fire it with no recheck in flight — the wake
	// channel is buffered, so the edge waits until the loop's next park (or
	// its next top-edge read) instead of racing a concurrent recheck send in
	// waitDrainWake's select. The next pass must kick despite the backoff.
	sess.notify()
	// Release further passes until the wake-triggered full-rate kick is
	// observable. A released pass either consumes the edge at the top (kicking
	// at full rate) or parks into it and carries it to the next pass, so the
	// edge cannot be lost; the deadline only guards a genuine hang.
	wakeDeadline := time.Now().Add(30 * time.Second)
	for d.kicks.Load() < before+1 {
		if time.Now().After(wakeDeadline) {
			t.Fatalf("kicks after wake = %d, want at least %d: a wake must return the loop to full-rate kicks", d.kicks.Load(), before+1)
		}
		select {
		case d.recheck <- time.Now():
		case <-d.done:
			t.Fatal("drain returned after wake; want another pass")
		case <-time.After(10 * time.Millisecond):
		}
	}
	awaitDrainCancel(t, d.cancel, d.done)
	if got := d.kicks.Load(); got < before+1 {
		t.Fatalf("kicks after wake = %d, want at least %d: a wake must return the loop to full-rate kicks", got, before+1)
	}
}

// TestDrainBackoffFinalKickDeliversUnreachableChildPending is the regression
// test for the backoff's skipped-kick hole: the quiescence scan
// (treeHasOutstandingWork) deliberately excludes forwarded terminal/watch
// records for unreachable children, and those surface only via
// renderUnreachableChildPendings inside the kick (kickDriveTree ->
// drainPendingWatchSends -> driveChildrenWithUndeliveredAttention). A pass
// that skipped its kick could therefore return quiescent while such work
// stayed undelivered. The fix runs one final unthrottled kick on the pass
// that would return quiescent, then re-scans.
//
// The fixture pairs that work with long-lived outstanding residue
// (seedWatchSendResidue): the residue holds the drain open through enough
// quiet passes to reach a throttled (skipped-kick) pass, then goes away —
// and the forwarded pending for the unreachable child is already seeded by
// then. The next pass scans quiescent (the scan excludes forwarded copies by
// design) with its kick skipped: without the fix it returns early with the
// work undelivered; with the fix the final kick renders it and the loop runs
// exactly one notification turn for it.
func TestDrainBackoffFinalKickDeliversUnreachableChildPending(t *testing.T) {
	t.Parallel()
	synctest.Test(t, testDrainBackoffFinalKickDeliversUnreachableChildPending)
}

func testDrainBackoffFinalKickDeliversUnreachableChildPending(t *testing.T) {
	sess := newSession(t)
	seedWatchSendResidue(t, sess)
	jm := sess.jobManager
	if outstanding, err := sess.treeHasOutstandingWork(); err != nil || !outstanding {
		t.Fatalf("precondition: residue must hold the drain open, got outstanding=%v err=%v", outstanding, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	recheck := make(chan time.Time)
	var kicks atomic.Int32
	var turns atomic.Int32
	kick := func(ctx context.Context) error {
		kicks.Add(1)
		return sess.kickDriveTree(ctx)
	}
	// The process stub consumes the rendered pending (as a notification
	// turn's accept path would) and settles its durable copy, so the pass
	// after the final kick sees genuine quiescence.
	process := func(context.Context, string, []ImageAttachment, EntryKind) (string, error) {
		turns.Add(1)
		for _, n := range sess.drainJobNotifications() {
			if n.TerminalGen == "" {
				continue
			}
			if err := jm.appendEvent(jobstore.Event{
				Kind: jobstore.EventJobNotificationDelivered, TS: jm.now(),
				JobID: n.JobID, TerminalGen: n.TerminalGen,
			}); err != nil {
				t.Errorf("settle rendered pending: %v", err)
			}
		}
		return "", nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = sess.drainJobTreeWith(ctx, recheck, kick, process)
	}()

	// Phase 1: finish the full-rate prefix and one skipped-kick pass.
	// The drain runs its first pass (pass 0) before parking, so 17 sends
	// release passes 1..17: passes 0..16 kick at full rate (17 kicks) and
	// pass 17 (quietPasses=17, 17%4!=0) is the first pass that SKIPS its
	// kick. A completed send proves only that the tick was consumed, not
	// that the released pass ran its kick gate — so the streak below is
	// pinned on the observable kick count, not the send count.
	for range drainBackoffFullRatePasses + 1 {
		select {
		case recheck <- time.Now():
		case <-done:
			t.Fatal("drain returned before reaching a skipped-kick pass")
		}
	}
	// The last recheck send only releases the pass. Wait until that pass has
	// parked so it cannot inspect the fixture halfway through seeding.
	synctest.Wait()
	if got, want := kicks.Load(), int32(drainBackoffFullRatePasses)+1; got != want {
		t.Fatalf("full-rate prefix kicks = %d, want %d", got, want)
	}
	// Phase 2: while the loop is parked awaiting pass 18, seed a forwarded
	// terminal pending owned by a child that is nowhere in the live tree —
	// not a live direct subagent, no delegate descriptor, so childResumable
	// is false and the next kick renders it onto this session's rail — and
	// clear the residue. Both are pure store/flag writes (appendEvent is
	// store.Append: no enqueue, no wake), so the wake edge stays clear and
	// pass 18 still skips its kick deterministically.
	const childID = "child-gone"
	now := jm.now()
	gen := "gen-job_unreachable_tail"
	for _, event := range []jobstore.Event{
		{
			Kind: jobstore.EventJobStarted, TS: now, JobID: "job_unreachable_tail",
			Type: jobstore.JobShell, OwnerSessionID: childID, VisibleToSession: jm.sessionID,
			StartedAt: &now, Command: "true", Description: "unreachable child shell",
		},
		{Kind: jobstore.EventJobFinished, TS: now, JobID: "job_unreachable_tail", Status: jobstore.StatusCompleted, Reason: "completed", EndedAt: &now, TerminalGen: gen},
		{Kind: jobstore.EventJobNotificationPending, TS: now, JobID: "job_unreachable_tail", TerminalGen: gen},
	} {
		if err := jm.appendEvent(event); err != nil {
			t.Fatalf("seed unreachable-child pending: %v", err)
		}
	}
	jm.mu.Lock()
	jm.watchSends.FinishRetry()
	jm.mu.Unlock()
	// The parked drain cannot change the fixture. Clearing the residue is
	// synchronous, and the scan excludes the forwarded copy by design.
	if outstanding, err := sess.treeHasOutstandingWork(); err != nil || outstanding {
		t.Fatalf("precondition: tree must read quiescent after residue clear, got outstanding=%v err=%v", outstanding, err)
	}
	// Phase 3: release pass 18. Without the fix it returns quiescent with
	// the pending undelivered (turns stays 0 and done closes); with the fix
	// the final kick renders it onto the rail and the loop runs exactly one
	// notification turn for it.
	//
	// The render itself raises no wake (enqueueJobNotification queues
	// without notifying), so after a skipped pass's re-kick the loop parks
	// with the work queued but no edge set. A recheck tick is what releases
	// the confirming pass that runs the turn — and a test tick sent while
	// the loop is still inside the re-kick waits for that park instead of
	// racing it (the recheck channel is unbuffered). Keep sending until the
	// turn is observable; the turn count, not the send count, is the signal.
	// If done closes first with turns==0, that IS the bug under test: the
	// drain returned quiescent on a skipped kick without rendering.
	deadline := time.Now().Add(30 * time.Second)
	for turns.Load() != 1 {
		if time.Now().After(deadline) {
			t.Fatalf("notification turns = %d, want 1: the final kick must surface the unreachable child's pending before the drain may return", turns.Load())
		}
		select {
		case recheck <- time.Now():
		case <-done:
			if turns.Load() != 1 {
				t.Fatalf("drain returned quiescent with notification turns = %d, want 1: a throttled pass stranded the unreachable child's pending", turns.Load())
			}
		case <-time.After(10 * time.Millisecond):
		}
	}
	awaitDrainCancel(t, cancel, done)
	if got := turns.Load(); got != 1 {
		t.Fatalf("notification turns = %d, want exactly 1", got)
	}
	if got := sess.peekNotifications(); got != 0 {
		t.Fatalf("queued notifications after drain = %d, want 0: the turn must have consumed the render", got)
	}
	// At least the full-rate prefix (17) plus the skipped pass's re-kick ran:
	// without the fix the drain returns quiescent with turns==0 and exactly
	// the prefix count, so a shortfall here and the turn assertion above both
	// fail. No exact upper bound: release ticks sent while the loop parks
	// each run one more pass, so the confirming turn pass and any further
	// re-kicks only add kicks past this floor.
	if got, want := kicks.Load(), int32(drainBackoffFullRatePasses)+2; got < want {
		t.Fatalf("kicks = %d, want at least %d (full-rate prefix plus the skipped pass's re-kick)", got, want)
	}
}
