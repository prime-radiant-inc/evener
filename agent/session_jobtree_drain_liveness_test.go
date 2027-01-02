package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/supervision/children"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// collectStallWarnings drains the buffered event channel and returns warning
// events. The stall warning is emitted synchronously before the drain returns,
// so once the drain has returned it is already in the buffer.
func collectStallWarnings(sess *Session) []events.SessionEvent {
	var collected []events.SessionEvent
	for {
		select {
		case ev := <-sess.Events():
			if ev.Kind == events.EventWarning {
				collected = append(collected, ev)
			}
		default:
			return collected
		}
	}
}

func stallProcess(context.Context, string, []ImageAttachment, EntryKind) (string, error) {
	return "", nil
}

// stallDriver deterministically single-steps the drain loop under a frozen fake
// clock. The injected kick blocks at the TOP of every loop iteration until the
// test releases it; because the loop's stall check (which reads the clock) runs
// AFTER the kick, releasing a kick only after advancing the clock guarantees the
// iteration reads the advanced time — no race between the clock Advance and the
// loop's Now() read. It does NOT rematerialize durable pendings, so a seeded
// h8mq-style stranded state stays stalled (a FUTURE unknown stranding class the
// self-heal path cannot reach) instead of self-healing.
type stallDriver struct {
	top     chan struct{}
	release chan struct{}
	recheck chan time.Time
	parked  chan struct{}
	done    chan struct{}
	res     string
	err     error
}

// stallHandshakeTimeout bounds ONE blocking step of a stallDriver handshake. The
// driver is deterministic (frozen fake clock, hand-synchronized channels), so a
// step that has not completed within this window is a genuine hang in the drain
// loop, never scheduler contention. The driver's context is deliberately
// deadline-free (#2680: drainJobTreeWith returns ctx.Err() when the caller's
// context ends, so a wall-clock deadline turns a slow handshake into a spurious
// behavior failure), which means these per-step bounds — not the context — are
// what keep a wedged driver from hanging the whole test process: t.Context() is
// only cancelled at cleanup, which a hung handshake never reaches. Generous by
// construction: a correct single step completes in microseconds.
const stallHandshakeTimeout = 30 * time.Second

func newStallDriver(ctx context.Context, sess *Session) *stallDriver {
	return newStallDriverWithProcess(ctx, sess, stallProcess)
}

func newStallDriverWithProcess(ctx context.Context, sess *Session, process func(context.Context, string, []ImageAttachment, EntryKind) (string, error)) *stallDriver {
	d := &stallDriver{
		top:     make(chan struct{}),
		release: make(chan struct{}),
		recheck: make(chan time.Time),
		parked:  make(chan struct{}, 1),
		done:    make(chan struct{}),
	}
	sess.cfg.testOnly.jobTreeDrainParked = func(s *Session) {
		if s != sess { // a child session inherits the hook
			return
		}
		select {
		case d.parked <- struct{}{}:
		default:
		}
	}
	kick := func(context.Context) error {
		d.top <- struct{}{}
		<-d.release
		return nil
	}
	go func() {
		d.res, d.err = sess.drainJobTreeWith(ctx, d.recheck, kick, process)
		close(d.done)
	}()
	return d
}

// releaseKick unblocks the next iteration's kick so the iteration proceeds to
// its stall check. The caller advances the clock BEFORE calling this so the
// iteration's stall check reads the advanced time.
func (d *stallDriver) releaseKick(t *testing.T) {
	t.Helper()
	select {
	case <-d.top:
	case <-d.done:
		t.Fatal("drain returned before reaching the next iteration's kick")
	case <-time.After(stallHandshakeTimeout):
		t.Fatal("drain did not reach the next iteration's kick")
	}
	d.releaseKickSend(t)
}

// releaseKickSend completes a handshake step after the caller has observed
// d.top. The kick goroutine (newStallDriverWithProcess) has finished its
// `d.top <- struct{}{}` and its very next statement is `<-d.release`, so this is
// an immediate rendezvous in any correct run. It is still bounded, so a kick
// goroutine that is never scheduled again fails the test cleanly instead of
// hanging the process — the same guard stallHandshakeTimeout gives every step.
func (d *stallDriver) releaseKickSend(t *testing.T) {
	t.Helper()
	// The drain is inside its kick, so any park so far ended an earlier pass.
	select {
	case <-d.parked:
	default:
	}
	select {
	case d.release <- struct{}{}:
	case <-d.done:
		t.Fatal("drain returned before the kick was released")
	case <-time.After(stallHandshakeTimeout):
		t.Fatal("drain did not accept the kick release")
	}
}

// wake ends the drain's wait with a recheck tick. Only a drain parked in its
// wait takes one, so this also proves the drain had not returned.
func (d *stallDriver) wake(t *testing.T) {
	t.Helper()
	select {
	case d.recheck <- time.Time{}:
	case <-d.done:
		t.Fatal("drain returned instead of waiting for the next recheck")
	case <-time.After(stallHandshakeTimeout):
		t.Fatal("drain did not take the recheck tick")
	}
}

// TestDrainStallWatchdogFiresOnGenuineStall verifies the defense-in-depth
// backstop: a subtree that stays outstanding with no live/deliverable component
// (h8mq-style durable-only pending, self-heal disabled) is cut once it has been
// continuously stalled past DrainStallTimeout. The drain must RETURN (not hang),
// emit ONE warning naming the stuck job, and yield the last result.
func TestDrainStallWatchdogFiresOnGenuineStall(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		jobID string
		typ   jobstore.JobType
	}{
		{name: "shell", jobID: "shell-wedge", typ: jobstore.JobShell},
	} {
		t.Run(tt.name, func(t *testing.T) {
			clk := agenttest.NewFakeClock()
			sess := newSession(t, withConfig(SessionConfig{clock: clk}))
			seedOwnedDurablePending(t, sess.jobManager, tt.jobID, tt.typ)

			if stalled, err := sess.drainSubtreeIsStalled(); err != nil || !stalled {
				t.Fatalf("precondition: expected a genuine stall, got stalled=%v err=%v", stalled, err)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			d := newStallDriver(ctx, sess)
			d.releaseKick(t)
			d.assertParked(t, "iteration 1 must park, not fire before the timeout")

			clk.Advance(DrainStallTimeout + time.Second)
			d.wake(t)
			d.releaseKick(t)

			select {
			case <-d.done:
			case <-time.After(30 * time.Second):
				t.Fatal("drain did not return after the stall timeout; watchdog failed to fire")
			}
			if d.err != nil {
				t.Fatalf("stall watchdog must return nil error so run.go keeps the result, got %v", d.err)
			}
			if d.res != "" {
				t.Fatalf("expected empty last result (no drain turn ran), got %q", d.res)
			}

			gotEvents := collectStallWarnings(sess)
			if len(gotEvents) != 1 {
				t.Fatalf("stall watchdog events = %d, want 1", len(gotEvents))
			}
			warning, ok := gotEvents[0].Data.(events.WarningData)
			if !ok || !strings.Contains(warning.Message, tt.jobID) {
				t.Fatalf("stall warning must name the stuck job %s, got %+v", tt.jobID, gotEvents[0])
			}
		})
	}
}

// assertParked fails the test unless the pass released last ends by parking,
// i.e. this iteration kept waiting rather than firing or returning. The pass
// reads the clock before it parks, so once this returns the caller can advance
// the clock without moving that pass's reading.
func (d *stallDriver) assertParked(t *testing.T, msg string) {
	t.Helper()
	select {
	case <-d.parked:
	case <-d.done:
		t.Fatalf("drain returned when it should have kept waiting: %s", msg)
	case <-time.After(stallHandshakeTimeout):
		t.Fatalf("drain neither parked nor returned: %s", msg)
	}
}

// TestDrainStallWatchdogSparesRunningDrainJob verifies an owned running managed
// job remains live work even well past the timeout, so the drain keeps waiting.
func TestDrainStallWatchdogSparesRunningDrainJob(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		typ  jobstore.JobType
	}{
		{name: "shell", typ: jobstore.JobShell},
	} {
		t.Run(tt.name, func(t *testing.T) {
			clk := agenttest.NewFakeClock()
			sess := newSession(t, withConfig(SessionConfig{clock: clk}))
			jm := sess.jobManager
			rec := &jobstore.JobRecord{JobID: "live-" + tt.name, Type: tt.typ, Status: jobstore.StatusRunning, OwnerSessionID: sess.ID()}
			jm.mu.Lock()
			jm.runs.Put(&job.Run{Rec: rec})
			jm.mu.Unlock()
			defer func() {
				jm.mu.Lock()
				jm.runs.Remove(rec.JobID)
				jm.mu.Unlock()
			}()

			if stalled, err := sess.drainSubtreeIsStalled(); err != nil || stalled {
				t.Fatalf("an owned running managed job must not be a stall, got stalled=%v err=%v", stalled, err)
			}
			assertDrainNotCut(t, sess, clk)
		})
	}
}

// TestDrainStallWatchdogSpareDrivingChild verifies a driving child keeps the
// drain alive past the timeout.
func TestDrainStallWatchdogSpareDrivingChild(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	root := newSession(t, withConfig(SessionConfig{clock: clk}))
	child := newSession(t, withConfig(SessionConfig{}))
	childID := child.ID()

	// The root owes work (a durable-only pending) AND has a driving child: the
	// driving child is live, so the tree is not stalled.
	seedOwnedDurablePending(t, root.jobManager, "shell-root", jobstore.JobShell)
	root.subagents.mu.Lock()
	root.subagents.children.Track(childID, &subagent{id: childID, sess: child, driving: true})
	root.subagents.mu.Unlock()
	defer func() {
		root.subagents.mu.Lock()
		root.subagents.children.Remove(childID)
		root.subagents.mu.Unlock()
	}()

	if stalled, err := root.drainSubtreeIsStalled(); err != nil || stalled {
		t.Fatalf("a driving child must not be a stall, got stalled=%v err=%v", stalled, err)
	}
	assertDrainNotCut(t, root, clk)
}

// TestDrainStallWatchdogSparePendingWatchSend verifies a pending caller-targeted
// watch send (deliverable) keeps the drain alive past the timeout.
func TestDrainStallWatchdogSparePendingWatchSend(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	sess := newSession(t, withConfig(SessionConfig{clock: clk}))

	jm := sess.jobManager
	wk := watchKey{VisibleSessionID: jm.sessionID, Target: "t1"}
	jm.mu.Lock()
	jm.watches.Put(wk, &watchConfig{pendingOrder: []jobstore.WatchSendKey{{VisibleSessionID: jm.sessionID}}})
	jm.mu.Unlock()
	defer func() {
		jm.mu.Lock()
		jm.watches.Remove(wk)
		jm.mu.Unlock()
	}()

	if !jm.hasPendingWatchSends() {
		t.Fatal("precondition: expected a pending watch send")
	}
	if stalled, err := sess.drainSubtreeIsStalled(); err != nil || stalled {
		t.Fatalf("a pending watch send must not be a stall, got stalled=%v err=%v", stalled, err)
	}
	assertDrainNotCut(t, sess, clk)
}

// TestDrainStallWatchdogSparePendingDelegateDelivery verifies a pending delegate
// delivery (deliverable work, flushed by kickDriveTree every pass) keeps the
// drain alive past the timeout. subtreeHasLiveComponent counts it as a live
// component (session_jobtree_drain.go), so a queue entry that sits unconsumed
// under a kick which deliberately never flushes must never be cut as a genuine
// wedge. Its three siblings cover a running managed job, a driving child, and a
// pending watch send; this is the hasPendingDelegateDeliveries signal.
func TestDrainStallWatchdogSparePendingDelegateDelivery(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	sess := newSession(t, withConfig(SessionConfig{clock: clk}))

	// Seed the queue the way acceptDelegateDeliveryPlan does (append under
	// delegateDeliveryMu), so the test pins the signal subtreeHasLiveComponent
	// reads rather than a production deferral path.
	sess.delegateDeliveryMu.Lock()
	sess.pendingDelegateDeliveries = append(sess.pendingDelegateDeliveries, delegateDeliveryPlan{})
	sess.delegateDeliveryMu.Unlock()
	defer func() {
		sess.delegateDeliveryMu.Lock()
		sess.pendingDelegateDeliveries = nil
		sess.delegateDeliveryMu.Unlock()
	}()

	if !sess.hasPendingDelegateDeliveries() {
		t.Fatal("precondition: expected a pending delegate delivery")
	}
	if stalled, err := sess.drainSubtreeIsStalled(); err != nil || stalled {
		t.Fatalf("a pending delegate delivery must not be a stall, got stalled=%v err=%v", stalled, err)
	}
	assertDrainNotCut(t, sess, clk)
}

// TestDrainStallWatchdogSparePendingDelegateAttentionArmRetry verifies a
// delegate attention arm awaiting its retry (hasPendingDelegateAttentionArmRetry)
// keeps the drain alive past the timeout. The failure that arms the retry wakes
// the root runtime, not necessarily this session, so this test deliberately
// never calls notify(): the session reads the retry set directly and its own
// drain loop rechecks on the unconditional drainRecheckInterval ticker, so the
// drain must classify itself live and keep waiting regardless of the wake
// routing (issue #179 item a).
func TestDrainStallWatchdogSparePendingDelegateAttentionArmRetry(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	sess := newSession(t, withConfig(SessionConfig{clock: clk}))

	// Seed the retry set the way armDelegateAttention's entering-retry
	// transition does, without ever delivering the (misrouted) wake.
	sess.attentionMu.Lock()
	sess.delegateAttentionArmIDs = map[string]struct{}{"quiet:dlg_child:1:1": {}}
	sess.attentionMu.Unlock()
	defer func() {
		sess.attentionMu.Lock()
		sess.delegateAttentionArmIDs = nil
		sess.attentionMu.Unlock()
	}()

	if !sess.hasPendingDelegateAttentionArmRetry() {
		t.Fatal("precondition: expected a pending delegate attention arm retry")
	}
	if stalled, err := sess.drainSubtreeIsStalled(); err != nil || stalled {
		t.Fatalf("a pending delegate attention arm retry must not be a stall, got stalled=%v err=%v", stalled, err)
	}
	if outstanding, err := sess.treeHasOutstandingWork(); err != nil || !outstanding {
		t.Fatalf("a pending delegate attention arm retry must keep the tree outstanding, got outstanding=%v err=%v", outstanding, err)
	}
	assertDrainNotCut(t, sess, clk)
}

// TestDrainCountsStrandedDelegateFinalizationRecoveryAsOutstanding pins issue
// #179 item (b): after a FinishGeneration append failure the delegate's own run
// flags read quiet (not running/finalizing/driving), but the controller still
// holds the open generation behind finalizationRecoveryRequired. Drain must
// report that as outstanding work — a stall the watchdog can give up on — not
// quiescence, or the drain and Close() proceed with the generation unsettled.
func TestDrainCountsStrandedDelegateFinalizationRecoveryAsOutstanding(t *testing.T) {
	t.Parallel()
	const delegateID = "dlg_stranded_recovery"
	for _, tt := range []struct {
		name string
		live *delegateLiveState
		want bool
	}{
		{name: "recovery latched", live: &delegateLiveState{recoveryRequired: true, finalizationRecoveryRequired: true}, want: true},
		{name: "no recovery", live: &delegateLiveState{}, want: false},
		{name: "delegate unknown", want: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			clk := agenttest.NewFakeClock()
			root := newSession(t, withConfig(SessionConfig{clock: clk}))
			child := newSession(t, withConfig(SessionConfig{}))
			child.owningDelegateID = delegateID
			childID := child.ID()

			// Seed the session's own controller, the way a failed finish append
			// leaves it: the delegate is in live with the recovery latch set, or
			// indistinguishable from a delegate the controller never heard of.
			// This is the minimal latch drain reads — a real append failure also
			// leaves live.binding and recoveryRunnerPending set, neither of which
			// the drain signal consults (see
			// TestDelegateControllerFinishNoActionAppendFailureRetainsRecoveryState
			// for the full post-failure state).
			controller := root.delegateController
			if controller == nil {
				t.Fatal("precondition: a session must own a delegate controller")
			}
			controller.mu.Lock()
			if tt.live != nil {
				controller.live[delegateID] = tt.live
			}
			controller.mu.Unlock()
			t.Cleanup(func() {
				controller.mu.Lock()
				delete(controller.live, delegateID)
				controller.mu.Unlock()
			})

			root.subagents.mu.Lock()
			root.subagents.children.Track(childID, &subagent{id: childID, sess: child})
			root.subagents.mu.Unlock()

			outstanding, err := root.treeHasOutstandingWork()
			if err != nil || outstanding != tt.want {
				t.Fatalf("treeHasOutstandingWork (%s) = %v err=%v, want %v", tt.name, outstanding, err, tt.want)
			}
			if !tt.want {
				return
			}
			if stalled, err := root.drainSubtreeIsStalled(); err != nil || !stalled {
				t.Fatalf("stranded finalization recovery must be outstanding-but-stalled, got stalled=%v err=%v", stalled, err)
			}
		})
	}
}

// assertDrainNotCut drives the drain well past DrainStallTimeout and asserts it
// keeps blocking (does not return, emits no stall warning). Live work must never
// be cut. It then cancels the context to let the drain goroutine exit cleanly.
func assertDrainNotCut(t *testing.T, sess *Session, clk *agenttest.FakeClock) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	d := newStallDriver(ctx, sess)

	// Iteration 1 at T0: not stalled (live work) so the stall clock never starts.
	d.releaseKick(t)
	d.assertParked(t, "drain must keep waiting on live work")

	// Advance far past the timeout and run another iteration: live work still
	// resets the stall clock, so the drain must NOT fire.
	clk.Advance(DrainStallTimeout * 10)
	d.wake(t)
	d.releaseKick(t)
	d.assertParked(t, "live work must never be cut even past the timeout")

	if gotEvents := collectStallWarnings(sess); len(gotEvents) != 0 {
		t.Fatalf("live work must emit no stall warning, got %v", gotEvents)
	}

	cancel()
	select {
	case <-d.done:
	case <-time.After(30 * time.Second):
		t.Fatal("drain did not exit after context cancellation")
	}
}

// TestDrainStallGiveUpRechecksTheWakeEdge pins the PRI-2441 B1 protocol on the
// stall watchdog's give-up path. The stall verdict is assembled across eight
// signals read in sequence, so it is not a snapshot; a wake raised while the
// pass scanned means the tree moved mid-verdict (e.g. a delegate packet armed
// root attention between the early and late reads). Returning on a torn verdict
// lets Close() SIGKILL an armed completion. The give-up must re-run the pass
// when the wake edge is set, exactly as the quiescence return already does.
func TestDrainStallGiveUpRechecksTheWakeEdge(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	sess := newSession(t, withConfig(SessionConfig{clock: clk}))
	seedOwnedDurablePending(t, sess.jobManager, "shell-wedge", jobstore.JobShell)

	// The driver single-steps a frozen fake clock with hand-synchronized
	// channels; nothing here waits on real I/O or a real clock. The context is
	// deliberately deadline-free: drainJobTreeWith returns ctx.Err() when the
	// caller's context ends, so a wall-clock deadline spanning all of this
	// test's handshake steps lets host-load scheduling turn the give-up's nil
	// return into a spurious "context deadline exceeded" at the d.err check
	// below (#2680). Every blocking handshake is instead bounded by
	// stallHandshakeTimeout (releaseKick, the recheck send, and the selects), so
	// a wedged driver still fails the test rather than hanging the process.
	d := newStallDriver(t.Context(), sess)
	d.releaseKick(t)
	d.assertParked(t, "iteration 1 must park, not fire before the timeout")

	clk.Advance(DrainStallTimeout + time.Second)
	d.wake(t)
	// Release the pass whose stall check will read the expired clock, raising a
	// wake AFTER the pass consumed its top-of-loop edge (the kick blocks after
	// takeDrainWake) and BEFORE its stall check runs.
	select {
	case <-d.top:
	case <-d.done:
		t.Fatal("drain returned before reaching the give-up pass")
	case <-time.After(stallHandshakeTimeout):
		t.Fatal("drain did not reach the give-up pass")
	}
	sess.notify()
	d.releaseKickSend(t)

	// The pass saw a mid-scan wake: it must re-run, not return.
	select {
	case <-d.top:
	case <-d.done:
		t.Fatal("stall give-up returned on a torn verdict: a wake was raised mid-pass and the drain did not re-check it")
	// waits for the drain to arrive at the NEXT iteration's kick, which the
	// fake-clock driver reaches immediately after the continue.
	case <-time.After(stallHandshakeTimeout):
		t.Fatal("drain neither returned nor re-ran the pass")
	}
	d.releaseKickSend(t)

	// The confirming pass finds the edge clear and the stall persisting: NOW it
	// gives up, with the one warning. This select names the state if it does not:
	// returned, re-ran, or neither. The giving-up pass only continues instead of
	// returning by consuming a fresh wake edge in its own stall-branch re-check
	// (nothing else can skip it here), so a re-run names a wake that landed
	// between this pass's top-of-loop take and that re-check — where the old
	// handshake could only report a bare 30s timeout (#4204).
	select {
	case <-d.done:
	case <-d.top:
		// The drain re-ran the confirming pass instead of returning. Hand the
		// unexpected pass its release (the same bounded rendezvous every other
		// step of this driver uses) so the drain goroutine is not left parked on
		// <-d.release, then report the named state rather than the ambiguous
		// timeout the old handshake gave.
		d.releaseKickSend(t)
		t.Fatal("drain re-ran the confirming pass instead of giving up: a wake landed between its top-of-loop take and its stall check")
	case <-time.After(stallHandshakeTimeout):
		t.Fatal("drain neither returned nor re-ran on the confirming pass: it is parked in waitDrainWake or blocked inside the pass")
	}
	if d.err != nil {
		t.Fatalf("give-up must return nil error, got %v", d.err)
	}
	warnings := collectStallWarnings(sess)
	if len(warnings) != 1 || !strings.Contains(warnings[0].Data.(events.WarningData).Message, "shell-wedge") {
		t.Fatalf("want one stall warning naming shell-wedge, got %+v", warnings)
	}
}

// A pass whose kick the idle backoff skipped must not give up on a verdict
// assembled without that kick: it runs one unthrottled kick and re-evaluates,
// and only the confirming full-rate pass gives up.
func TestDrainStallGiveUpOnAThrottledPassKicksBeforeReturning(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	sess := newSession(t, withConfig(SessionConfig{clock: clk}))
	seedOwnedDurablePending(t, sess.jobManager, "shell-wedge", jobstore.JobShell)

	d := newStallDriver(t.Context(), sess)
	// Pass 0 and the full-rate prefix kick on every pass.
	d.releaseKick(t)
	for range drainBackoffFullRatePasses {
		d.wake(t)
		d.releaseKick(t)
	}
	d.assertParked(t, "the full-rate prefix must keep waiting before the timeout")

	// The next pass is the first throttled one and reads the expired clock.
	clk.Advance(DrainStallTimeout + time.Second)
	d.wake(t)
	select {
	case <-d.top:
	case <-d.done:
		t.Fatal("throttled pass gave up without the unthrottled kick")
	case <-time.After(stallHandshakeTimeout):
		t.Fatal("throttled pass neither kicked nor gave up")
	}
	d.releaseKickSend(t)

	// The re-run pass kicks at full rate before it may give up.
	d.releaseKick(t)
	select {
	case <-d.done:
	case <-time.After(stallHandshakeTimeout):
		t.Fatal("confirming pass did not give up")
	}
	if d.err != nil {
		t.Fatalf("give-up must return nil error, got %v", d.err)
	}
	if warnings := collectStallWarnings(sess); len(warnings) != 1 {
		t.Fatalf("stall warnings = %d, want 1", len(warnings))
	}
}

// wedgedDelegateFixture is a root with exactly one direct stable delegate that
// is mid-run and tracked as a running subagent — the shape a delegate parked
// inside an uninterruptible tool call presents to its parent.
//
// The controller's clock IS the session's clock (production wires
// now: s.sclock().Now), so a stop's recorded request time and the drain's
// reading of it come from one source and the fake clock governs both.
type wedgedDelegateFixture struct {
	root       *Session
	child      *Session
	delegateID string
	lease      delegateLease
	clk        *agenttest.FakeClock
}

func newWedgedDelegateFixture(t *testing.T, delegateID string) *wedgedDelegateFixture {
	t.Helper()
	return newWedgedDelegateFixtureIn(t, delegateID, true)
}

// newWedgedDelegateFixtureIn builds the fixture in a one-shot run
// (turnEndsProcess) or in a long-lived serve session.
func newWedgedDelegateFixtureIn(t *testing.T, delegateID string, turnEndsProcess bool) *wedgedDelegateFixture {
	t.Helper()
	// Registered BEFORE the sessions, so this restore runs AFTER their closes
	// (t.Cleanup is LIFO). A wedged delegate's stop can never settle — that is
	// the fixture's whole point — so every teardown here would otherwise spend
	// the full shipped close budget waiting for a stop that cannot complete.
	shortenCloseCascadeBudget(t, 10*time.Millisecond)

	clk := agenttest.NewFakeClock()
	root := newSession(t, withConfig(SessionConfig{clock: clk, TurnEndsProcess: turnEndsProcess}))
	child := newSession(t, withConfig(SessionConfig{clock: clk, TurnEndsProcess: turnEndsProcess}))

	descriptor := stableToolDescriptor(root, delegateID, "")
	descriptor.ChildSessionID = child.ID()
	c := root.delegateController
	c.mu.Lock()
	_, err := c.appendLocked(
		delegatestore.Event{
			Kind:       delegatestore.EventDelegateCreated,
			DelegateID: delegateID,
			Created:    &delegatestore.DelegateCreated{Descriptor: descriptor},
		},
		delegateControllerRunStartedEvent(delegateID, 1, delegatestore.TriggerInitial, clk.Now()),
	)
	lease := delegateLease{delegateID: delegateID, generation: 1}
	// A ready binding is what makes the lease ADMISSIBLE, which is the whole
	// point: without it every ReportActivity would be refused as a stale lease
	// and the stop fence this fixture exists to demonstrate would be invisible.
	c.live[delegateID] = &delegateLiveState{
		runtime:              child,
		binding:              readyDelegateBinding(lease, child),
		activityAt:           clk.Now(),
		productiveActivityAt: clk.Now(),
	}
	c.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}

	root.subagents.mu.Lock()
	root.subagents.children.Track(child.ID(), &subagent{id: child.ID(), sess: child, running: true})
	root.subagents.mu.Unlock()
	t.Cleanup(func() {
		root.subagents.mu.Lock()
		root.subagents.children.Remove(child.ID())
		root.subagents.mu.Unlock()
	})
	return &wedgedDelegateFixture{root: root, child: child, delegateID: delegateID, lease: lease, clk: clk}
}

func TestRetryActivityDoesNotRefreshDrainLiveness(t *testing.T) {
	f := newWedgedDelegateFixture(t, "dlg_retry")
	bindDelegateActivityToOwner(f.child, f.root.delegateController, f.lease, f.root)
	retry := f.child.emitModelRetry(llm.RetryPolicy{}, llm.Request{}, nil)
	drainStartedAt := f.clk.Now()
	f.clk.Advance(DrainStallTimeout)
	retry(errors.New("429"), 1, time.Second)
	f.root.markDrainAbandonedDelegates(f.clk.Now(), drainStartedAt)
	if !f.root.childDrainGracePending(f.child.ID()) {
		t.Fatal("first drain window did not arm")
	}
	f.clk.Advance(DrainStallTimeout - time.Nanosecond)
	retry(errors.New("429"), 2, time.Second)
	f.root.markDrainAbandonedDelegates(f.clk.Now(), drainStartedAt)
	if !f.root.childDrainGracePending(f.child.ID()) || f.root.childDrainAbandoned(f.child.ID()) {
		t.Fatal("retry-only callback restarted drain grace")
	}
	f.clk.Advance(time.Second)
	f.child.noteParentJobActivity(jobPhaseToolRunning)
	f.root.markDrainAbandonedDelegates(f.clk.Now(), drainStartedAt)
	if f.root.childDrainGracePending(f.child.ID()) {
		t.Fatal("productive progress did not rearm from the current point")
	}
	f.clk.Advance(DrainStallTimeout)
	f.root.markDrainAbandonedDelegates(f.clk.Now(), drainStartedAt)
	f.clk.Advance(DrainStallTimeout + time.Nanosecond)
	f.root.markDrainAbandonedDelegates(f.clk.Now(), drainStartedAt)
	if !f.root.childDrainAbandoned(f.child.ID()) {
		t.Fatal("expected terminal drain abandonment after retry and productive windows")
	}
}

func TestRetryActivityRemainsParentVisible(t *testing.T) {
	f := newWedgedDelegateFixture(t, "dlg_retry_visible")
	bindDelegateActivityToOwner(f.child, f.root.delegateController, f.lease, f.root)
	f.root.delegateController.mu.Lock()
	beforeEvidence := f.root.delegateController.evidenceVersion
	f.root.delegateController.mu.Unlock()

	f.clk.Advance(time.Second)
	retryAt := f.clk.Now()
	f.child.emitModelRetry(llm.RetryPolicy{}, llm.Request{}, nil)(errors.New("429"), 1, time.Second)

	f.root.delegateController.mu.Lock()
	activityAt := f.root.delegateController.live[f.delegateID].activityAt
	afterEvidence := f.root.delegateController.evidenceVersion
	f.root.delegateController.mu.Unlock()
	if !activityAt.Equal(retryAt) {
		t.Fatalf("parent-visible activity = %s, want retry time %s", activityAt, retryAt)
	}
	if afterEvidence <= beforeEvidence {
		t.Fatalf("retry activity did not advance controller evidence: %d -> %d", beforeEvidence, afterEvidence)
	}

	claim, err := f.root.delegateController.BeginQuietAttention(f.root, f.lease, retryAt.Add(delegateQuietWindow-time.Nanosecond))
	if err != nil {
		t.Fatalf("quiet attention before retry-relative threshold: %v", err)
	}
	if claim != nil {
		_ = f.root.delegateController.CompleteQuietAttention(claim, false)
		t.Fatal("retry activity stayed invisible to the quiet watchdog")
	}

	descriptor := stableToolDescriptor(f.root, f.delegateID, "")
	descriptor.ChildSessionID = f.child.ID()
	sub := &subagent{sess: f.child, startedAt: retryAt.Add(-time.Minute), stableDescriptor: &descriptor}
	metadata := decodeDelegatePacketMetadata(t, *sub.buildDelegateFinish("", errors.New("failed"), nil).packet)
	if got := metadata["latest_activity_at"]; got != retryAt.Format(time.RFC3339Nano) {
		t.Fatalf("terminal latest_activity_at = %#v, want %q", got, retryAt.Format(time.RFC3339Nano))
	}
}

func TestRetryActivityRejectsStaleLeaseWithoutMutation(t *testing.T) {
	f := newWedgedDelegateFixture(t, "dlg_retry_stale")
	f.root.delegateController.mu.Lock()
	beforeAt := f.root.delegateController.live[f.delegateID].activityAt
	beforeEvidence := f.root.delegateController.evidenceVersion
	f.root.delegateController.mu.Unlock()
	stale := delegateLease{delegateID: f.delegateID, generation: f.lease.generation + 1}
	if err := f.root.delegateController.ReportActivityPhase(stale, f.clk.Now(), jobPhaseModelRetrying); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("stale retry error = %v, want %v", err, errDelegateStaleLease)
	}
	f.root.delegateController.mu.Lock()
	afterAt := f.root.delegateController.live[f.delegateID].activityAt
	afterEvidence := f.root.delegateController.evidenceVersion
	f.root.delegateController.mu.Unlock()
	if !afterAt.Equal(beforeAt) || afterEvidence != beforeEvidence {
		t.Fatalf("stale retry mutated activity/evidence: activity %v -> %v, evidence %d -> %d", beforeAt, afterAt, beforeEvidence, afterEvidence)
	}
}

// requestStop runs the REAL stop path — the one job_stop reaches — so the
// pending-stop timestamp the drain reads is the one production writes.
func (f *wedgedDelegateFixture) requestStop(t *testing.T) {
	t.Helper()
	if _, _, _, err := f.root.delegateController.StopSubtree(rootDelegateActor(f.root.ID()), f.delegateID); err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
}

// completeStop settles the stop the way a target that CAN honour it does: the
// run finishes as stopped_by_parent through the controller's own finish path,
// then the subtree stop completes.
func (f *wedgedDelegateFixture) completeStop(t *testing.T) {
	t.Helper()
	c := f.root.delegateController
	requestSeq := f.pendingStopSeq(t)
	if _, err := c.FinishGeneration(f.lease, delegateFinish{
		outcome: delegatestore.OutcomeStopped,
		reason:  "stopped_by_parent",
		endedAt: f.clk.Now(),
	}); err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.live, f.delegateID)
	if _, err := c.appendLocked(delegatestore.Event{
		Kind:                 delegatestore.EventDelegateSubtreeStopCompleted,
		DelegateID:           f.delegateID,
		SubtreeStopCompleted: &delegatestore.SubtreeStopCompleted{RequestSeq: requestSeq},
	}); err != nil {
		t.Fatalf("complete stop: %v", err)
	}
}

// reportAndLeaveStopPending is the race a stop always has with the work it is
// trying to stop: the delegate finishes REPORTING, with its terminal packet
// queued for the parent, while the stop request is still outstanding.
func (f *wedgedDelegateFixture) reportAndLeaveStopPending(t *testing.T) {
	t.Helper()
	packet := delegatestore.TerminalPacket{
		Kind:    delegatestore.PacketReported,
		Message: json.RawMessage(`"child report"`),
	}
	if _, err := f.root.delegateController.FinishGeneration(f.lease, delegateFinish{
		outcome:     delegatestore.OutcomeCompleted,
		disposition: delegatestore.DispositionReported,
		packet:      &packet,
		endedAt:     f.clk.Now(),
	}); err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	if seq := f.pendingStopSeq(t); seq == 0 {
		t.Fatal("the stop must still be pending after the run finishes")
	}
}

func (f *wedgedDelegateFixture) snapshot(t *testing.T) delegateSnapshot {
	t.Helper()
	row, ok := f.root.directDelegateForChildSession(f.child.ID())
	if !ok {
		t.Fatalf("delegate %s is not a direct stable delegate of the root", f.delegateID)
	}
	return row
}

// setSubagentRunning sets the parent's view of whether the child is mid-run.
func (f *wedgedDelegateFixture) setSubagentRunning(running bool) {
	f.root.subagents.mu.Lock()
	sub := f.root.subagents.children.Get(f.child.ID())
	f.root.subagents.mu.Unlock()
	sub.mu.Lock()
	sub.running = running
	sub.mu.Unlock()
}

func (f *wedgedDelegateFixture) pendingStopSeq(t *testing.T) uint64 {
	t.Helper()
	c := f.root.delegateController
	c.mu.Lock()
	defer c.mu.Unlock()
	aggregate := c.durable[f.delegateID]
	if aggregate == nil {
		t.Fatalf("delegate %s has no aggregate", f.delegateID)
	}
	return aggregate.PendingStopSeq
}

// TestStopRequestedDelegateCannotReportActivity is the finding the fix rests on:
// a delegate under a pending subtree stop CANNOT stamp parent-observable
// activity, because admitLeaseLocked refuses every lease while PendingStopSeq is
// set. #378 built its "unresponsive" test on the opposite assumption — that a
// winding-down delegate keeps stamping and so keeps counting as live — and that
// invariant is unreachable through the real admission path.
//
// This is the reason the shipped predicate is time-since-stop-requested rather
// than time-since-activity: the activity clock cannot move after a stop, so
// reading it was reading the last PRE-stop stamp and calling it liveness.
func TestStopRequestedDelegateCannotReportActivity(t *testing.T) {
	f := newWedgedDelegateFixture(t, "dlg_fenced")
	c := f.root.delegateController

	if err := c.ReportActivity(f.lease, f.clk.Now()); err != nil {
		t.Fatalf("precondition: a running delegate must be able to report activity, got %v", err)
	}
	f.requestStop(t)
	preStop := f.clk.Now()

	for i := range 5 {
		f.clk.Advance(30 * time.Second)
		err := c.ReportActivity(f.lease, f.clk.Now())
		if !errors.Is(err, errDelegateTargetBusy) {
			t.Fatalf("post-stop ReportActivity %d = %v, want %v: if this ever succeeds, a stop-requested delegate CAN stamp activity and the predicate should read it again", i, err, errDelegateTargetBusy)
		}
	}

	c.mu.Lock()
	stamped := c.live[f.delegateID].activityAt
	c.mu.Unlock()
	if !stamped.Equal(preStop) {
		t.Fatalf("activity stamp = %s, want the pre-stop stamp %s: the fence must have frozen it", stamped, preStop)
	}
}

// TestDrainAbandonsStopRequestedDelegateGoneUnresponsive is the drain half of
// the 109-minute field hang (#317, #369): the root asked to stop a delegate, the
// delegate was wedged inside an uninterruptible tool call so the stop degraded
// to stop_pending forever, and the drain kept counting the delegate as live work
// until an external killer fired. The unanswered-stop window only arms the
// second continuous-stall window; after both complete, the drain must announce
// and stop waiting rather than waiting for the process to be killed.
//
// It drives the whole verdict through the drain loop — markDrainAbandonedDelegates
// is what stamps the abandonment, off the real snapshot, from the real stop
// request — rather than asking a predicate a question production never asks it.
func TestDrainAbandonsStopRequestedDelegateGoneUnresponsive(t *testing.T) {
	f := newWedgedDelegateFixture(t, "dlg_wedged")
	f.requestStop(t)

	outstanding, err := f.root.treeHasOutstandingWork()
	if err != nil || !outstanding {
		t.Fatalf("precondition: a running delegate must be outstanding work, got outstanding=%v err=%v", outstanding, err)
	}
	if stalled, err := f.root.drainSubtreeIsStalled(); err != nil || stalled {
		t.Fatalf("a delegate whose stop was just requested must still be live, got stalled=%v err=%v", stalled, err)
	}

	ctx := tripwireCtx(t)
	d := newStallDriver(ctx, f.root)
	d.releaseKick(t)
	d.assertParked(t, "an unexpired stop request is not permission to abandon")

	// Completing the first window only arms the second continuous-stall
	// window. It is not yet permission to abandon.
	f.clk.Advance(DrainStallTimeout)
	d.wake(t)
	d.releaseKick(t)
	d.assertParked(t, "first-window completion must arm, not abandon")
	if f.root.childDrainAbandoned(f.child.ID()) {
		t.Fatal("delegate was abandoned at first-window completion")
	}

	// Just before the second boundary the complete second window has still
	// not elapsed.
	f.clk.Advance(DrainStallTimeout - time.Nanosecond)
	d.wake(t)
	d.releaseKick(t)
	d.assertParked(t, "the drain returned before the second full window elapsed")

	// At the exact second boundary the full interval has completed but the
	// policy abandons only after the boundary, never by an inclusive shortcut.
	f.clk.Advance(time.Nanosecond)
	d.wake(t)
	d.releaseKick(t)
	d.assertParked(t, "the exact second boundary is not after the grace period")

	// Cross the second boundary on the fake clock. No elapsed wall time is a
	// behavior oracle: the drain's own completion signal is the positive edge.
	f.clk.Advance(time.Nanosecond)
	d.wake(t)
	d.releaseKick(t)

	select {
	case <-d.done:
	case <-time.After(30 * time.Second):
		t.Fatal("drain never gave up on a stop-requested, unresponsive delegate")
	}
	if d.err != nil {
		t.Fatalf("give-up must return nil error so the run keeps its result, got %v", d.err)
	}
	if d.res != "" {
		t.Fatalf("drain result = %q, want the last turn's result — empty here because no drain turn ran; this value is what run.go prints", d.res)
	}
	if !f.root.childDrainAbandoned(f.child.ID()) {
		t.Fatal("the drain returned without recording the abandonment, so its drive paths and its warning cannot agree with its liveness check")
	}
	if f.pendingStopSeq(t) == 0 {
		t.Fatal("abandonment erased the durable pending-stop state instead of recording a drain-only verdict")
	}

	warnings := collectStallWarnings(f.root)
	if len(warnings) == 0 {
		t.Fatal("abandoning a delegate must be announced, never silent")
	}
	named := false
	for _, w := range warnings {
		warning, ok := w.Data.(events.WarningData)
		if ok && warning.Code == events.WarningCodeDelegateAbandonedByDrain && warning.DelegateID == f.delegateID {
			named = true
		}
	}
	if !named {
		t.Fatalf("no warning named the abandoned delegate %s: %+v", f.delegateID, warnings)
	}
}

// TestDrainNeverStoppedDelegateNeedsTwoContinuousWindows pins the maintainer-
// facing policy for #317's primary shape: the root has ended a one-shot run but
// never requested a delegate stop. The terminal communicate starts window one;
// completing it only arms window two, and the still-open run may be abandoned
// only after the second complete continuous window.
func TestDrainNeverStoppedDelegateNeedsTwoContinuousWindows(t *testing.T) {
	f := newWedgedDelegateFixture(t, "dlg_never_stopped")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	d := newStallDriver(ctx, f.root)
	d.releaseKick(t)
	d.assertParked(t, "a fresh one-shot drain must wait for its first grace window")

	f.clk.Advance(DrainStallTimeout - time.Nanosecond)
	d.wake(t)
	d.releaseKick(t)
	d.assertParked(t, "a never-stopped delegate was abandoned just before window one completed")

	f.clk.Advance(time.Nanosecond)
	d.wake(t)
	d.releaseKick(t)
	d.assertParked(t, "window-one completion must not abandon a never-stopped delegate")
	if f.root.childDrainAbandoned(f.child.ID()) {
		t.Fatal("never-stopped delegate was abandoned at the first boundary")
	}

	f.clk.Advance(DrainStallTimeout - time.Nanosecond)
	d.wake(t)
	d.releaseKick(t)
	d.assertParked(t, "a never-stopped delegate was abandoned before window two completed")

	f.clk.Advance(time.Nanosecond)
	d.wake(t)
	d.releaseKick(t)
	d.assertParked(t, "the exact second boundary must not bypass structured abandonment")

	f.clk.Advance(time.Nanosecond)
	d.wake(t)
	d.releaseKick(t)
	<-d.done
	if d.err != nil {
		t.Fatalf("drain after two windows: %v", d.err)
	}
	if !f.root.childDrainAbandoned(f.child.ID()) {
		t.Fatal("never-stopped delegate was not abandoned after two complete windows")
	}
}

func TestDrainOldStopRequestStillGetsAFullSecondWindow(t *testing.T) {
	f := newWedgedDelegateFixture(t, "dlg_old_stop")
	f.requestStop(t)
	// An earlier pass through the live tree already armed a second window.
	// The old Stop still qualifies on entry, so only clearing that window
	// gives this drain its full second window.
	priorStart := f.clk.Now()
	f.clk.Advance(DrainStallTimeout)
	f.root.markDrainAbandonedDelegates(f.clk.Now(), priorStart)
	if !f.root.childDrainGracePending(f.child.ID()) {
		t.Fatal("precondition: old Stop did not arm the second window")
	}
	f.clk.Advance(DrainStallTimeout * 10)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	d := newStallDriver(ctx, f.root)
	d.releaseKick(t)
	d.assertParked(t, "an old stop request collapsed the post-drain second window")
	if !f.root.childDrainGracePending(f.child.ID()) || f.root.childDrainAbandoned(f.child.ID()) {
		t.Fatal("the first drain pass must arm, not abandon, an old stop request")
	}

	f.clk.Advance(DrainStallTimeout)
	d.wake(t)
	d.releaseKick(t)
	d.assertParked(t, "the exact end of the post-drain window abandoned early")
	f.clk.Advance(time.Nanosecond)
	d.wake(t)
	d.releaseKick(t)
	<-d.done
	if !f.root.childDrainAbandoned(f.child.ID()) {
		t.Fatal("old stop request was not abandoned after its full post-drain window")
	}
}

func TestDrainNeverStoppedDelegateActivityRestartsFirstWindow(t *testing.T) {
	f := newWedgedDelegateFixture(t, "dlg_activity_resets_grace")
	drainStartedAt := f.clk.Now()

	f.clk.Advance(DrainStallTimeout)
	f.root.markDrainAbandonedDelegates(f.clk.Now(), drainStartedAt)
	if !f.root.childDrainGracePending(f.child.ID()) {
		t.Fatal("precondition: first window did not arm the second")
	}

	f.clk.Advance(DrainStallTimeout - time.Nanosecond)
	if err := f.root.delegateController.ReportActivity(f.lease, f.clk.Now()); err != nil {
		t.Fatalf("ReportActivity: %v", err)
	}
	f.root.markDrainAbandonedDelegates(f.clk.Now(), drainStartedAt)
	if f.root.childDrainGracePending(f.child.ID()) || f.root.childDrainAbandoned(f.child.ID()) {
		t.Fatal("genuine activity did not restart the first grace window")
	}

	f.clk.Advance(DrainStallTimeout)
	f.root.markDrainAbandonedDelegates(f.clk.Now(), drainStartedAt)
	if !f.root.childDrainGracePending(f.child.ID()) || f.root.childDrainAbandoned(f.child.ID()) {
		t.Fatal("the restarted first window did not arm a fresh second window")
	}
	f.clk.Advance(DrainStallTimeout + time.Nanosecond)
	f.root.markDrainAbandonedDelegates(f.clk.Now(), drainStartedAt)
	if !f.root.childDrainAbandoned(f.child.ID()) {
		t.Fatal("delegate was not abandoned after two fresh windows following activity")
	}
}

func TestDrainProgressRestartsSecondContinuousWindow(t *testing.T) {
	f := newWedgedDelegateFixture(t, "dlg_progress_resets_second")
	progressed := make(chan struct{}, 1)
	process := func(context.Context, string, []ImageAttachment, EntryKind) (string, error) {
		f.root.drainJobNotifications()
		progressed <- struct{}{}
		return "", nil
	}
	d := newStallDriverWithProcess(t.Context(), f.root, process)
	d.releaseKick(t)
	d.assertParked(t, "fresh drain did not park")

	f.clk.Advance(DrainStallTimeout)
	d.wake(t)
	d.releaseKick(t)
	d.assertParked(t, "first window did not park in the second phase")
	if !f.root.childDrainGracePending(f.child.ID()) {
		t.Fatal("precondition: first window did not arm the second")
	}

	f.clk.Advance(DrainStallTimeout - time.Nanosecond)
	f.root.enqueueJobNotificationAndNotify(delivery.JobNotification{JobID: "job_progress", Status: "completed"})
	d.releaseKick(t)
	<-progressed
	// The successful notification turn continues directly into the next pass;
	// release that pass and confirm it parks on the restarted second window.
	d.releaseKick(t)
	d.assertParked(t, "drain progress did not leave the second phase waiting")

	f.clk.Advance(DrainStallTimeout)
	d.wake(t)
	d.releaseKick(t)
	d.assertParked(t, "exact restarted boundary abandoned early")
	if f.root.childDrainAbandoned(f.child.ID()) {
		t.Fatal("drain progress did not restart the second continuous window")
	}
	f.clk.Advance(time.Nanosecond)
	d.wake(t)
	d.releaseKick(t)
	<-d.done
	if !f.root.childDrainAbandoned(f.child.ID()) {
		t.Fatal("delegate was not abandoned after the restarted second window")
	}
}

func TestDrainTerminalEvidenceCancelsSecondWindow(t *testing.T) {
	f := newWedgedDelegateFixture(t, "dlg_terminal_cancels_grace")
	drainStartedAt := f.clk.Now()
	f.clk.Advance(DrainStallTimeout)
	f.root.markDrainAbandonedDelegates(f.clk.Now(), drainStartedAt)
	if !f.root.childDrainGracePending(f.child.ID()) {
		t.Fatal("precondition: first window did not arm the second")
	}

	f.clk.Advance(DrainStallTimeout + time.Nanosecond)
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Message: json.RawMessage(`"child report"`)}
	if _, err := f.root.delegateController.FinishGeneration(f.lease, delegateFinish{
		outcome: delegatestore.OutcomeCompleted, disposition: delegatestore.DispositionReported,
		packet: &packet, endedAt: f.clk.Now(),
	}); err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	f.root.markDrainAbandonedDelegates(f.clk.Now(), drainStartedAt)
	if f.root.childDrainGracePending(f.child.ID()) || f.root.childDrainAbandoned(f.child.ID()) {
		t.Fatal("terminal run evidence was treated as an abandonable open run")
	}
}

func TestDrainGraceDoesNotLeakAcrossDrainInvocations(t *testing.T) {
	f := newWedgedDelegateFixture(t, "dlg_new_drain_phase")
	priorDrainStartedAt := f.clk.Now()
	f.clk.Advance(DrainStallTimeout)
	f.root.markDrainAbandonedDelegates(f.clk.Now(), priorDrainStartedAt)
	if !f.root.childDrainGracePending(f.child.ID()) {
		t.Fatal("precondition: prior drain did not arm a second window")
	}

	ctx, cancel := context.WithCancel(context.Background())
	d := newStallDriver(ctx, f.root)
	d.releaseKick(t)
	d.assertParked(t, "a new drain inherited the prior drain's second window")
	if f.root.childDrainGracePending(f.child.ID()) {
		t.Fatal("a new drain invocation retained stale phase from its predecessor")
	}
	cancel()
	<-d.done
}

// TestDrainKeepsWaitingOnADelegateWhoseStopCompletes is the regression guard the
// requirement calls for, rebuilt to pin a state production can actually reach.
//
// #378's version stamped activity by writing live[id].activityAt directly, which
// the admission fence forbids after a stop — so it pinned a state nothing could
// produce and passed with the fix reverted. The reachable version of "a stop is
// not by itself permission to abandon" is this: a delegate that HONOURS its stop
// inside the bound settles, and the drain must never have abandoned it, however
// far past the bound the clock then runs.
func TestDrainKeepsWaitingOnADelegateWhoseStopCompletes(t *testing.T) {
	f := newWedgedDelegateFixture(t, "dlg_winding_down")
	f.requestStop(t)
	if f.pendingStopSeq(t) == 0 {
		t.Fatal("precondition: the stop request must be pending")
	}

	ctx, cancel := context.WithCancel(context.Background())
	d := newStallDriver(ctx, f.root)
	d.releaseKick(t)
	d.assertParked(t, "a stop still inside its bound must be waited on")

	// The delegate winds down and honours the stop with time to spare.
	f.clk.Advance(DrainStallTimeout - time.Second)
	f.completeStop(t)

	// Well past the bound in absolute time; the stop is settled, so there is
	// nothing left to abandon.
	f.clk.Advance(DrainStallTimeout * 4)
	d.wake(t)
	d.releaseKick(t)

	if f.root.childDrainAbandoned(f.child.ID()) {
		t.Fatal("a delegate that honoured its stop inside the bound was abandoned anyway")
	}
	for _, w := range collectStallWarnings(f.root) {
		if warning, ok := w.Data.(events.WarningData); ok && warning.Code == events.WarningCodeDelegateAbandonedByDrain {
			t.Fatalf("a delegate that honoured its stop must emit no abandonment event, got %#v", warning)
		}
	}

	cancel()
	select {
	case <-d.done:
	case <-time.After(30 * time.Second):
		t.Fatal("drain did not exit after context cancellation")
	}
}

// TestDrainArmsBothEscapesWithAShellAndAWedgedDelegate is #382 item 3 — the
// #310/#311 intersection both reviews reproduced independently. One running
// background shell kept subtreeHasLiveComponent true, so the stall watchdog
// never armed; the same tree's wedged delegate kept
// treeHasOutstandingWorkBesidesOwnJobs true, so the undisposed-background-job
// ladder's "these jobs are the SOLE reason I am waiting" test never passed and
// IT never armed either. Sixty simulated minutes, both escapes dead, forever.
//
// Threading the abandonment verdict into the sole computation is what breaks it:
// once the delegate stops counting, the shell IS the sole reason to wait and the
// announce ladder runs.
func TestDrainArmsBothEscapesWithAShellAndAWedgedDelegate(t *testing.T) {
	f := newWedgedDelegateFixture(t, "dlg_wedged_beside_shell")
	f.requestStop(t)
	seedRunningBackgroundShell(t, f.root.jobManager, "shell_bg", f.clk.Now())

	if _, sole, err := f.root.undisposedBackgroundDrainJobs(); err != nil || sole {
		t.Fatalf("precondition: a live delegate is a real second reason to wait, got sole=%v err=%v", sole, err)
	}
	if live, err := f.root.subtreeHasLiveComponent(); err != nil || !live {
		t.Fatalf("precondition: the running shell is a live component, got live=%v err=%v", live, err)
	}

	// WATCHED RED before the sole computation learned about abandonment: the
	// two families suppressed each other and this stayed false forever.
	drainStartedAt := f.clk.Now()
	f.clk.Advance(DrainStallTimeout)
	f.root.markDrainAbandonedDelegates(f.clk.Now(), drainStartedAt)
	if f.root.childDrainAbandoned(f.child.ID()) {
		t.Fatal("first window abandoned the delegate in the mixed tree")
	}
	f.clk.Advance(DrainStallTimeout + time.Nanosecond)
	f.root.markDrainAbandonedDelegates(f.clk.Now(), drainStartedAt)
	undisposed, sole, err := f.root.undisposedBackgroundDrainJobs()
	if err != nil {
		t.Fatalf("backgroundDrainState: %v", err)
	}
	if !sole {
		t.Fatal("with the wedged delegate abandoned the background shell is the SOLE reason the drain still waits, so the undisposed-job ladder must arm")
	}
	if len(undisposed) != 1 || undisposed[0] != "shell_bg" {
		t.Fatalf("undisposed = %v, want just the background shell", undisposed)
	}
}

// TestDrainNeverAbandonsADelegateWhoseRunFinished pins the "with no
// run-completion" half of the predicate, on a snapshot taken from the real
// store after a real finish. #378 abandoned on a pending stop plus a stale
// activity stamp alone, and said nothing about whether the run had ended — so a
// delegate that had ALREADY FINISHED under a still-pending stop qualified, and
// the drain called deliverable terminal work a wedge (#382 item 4's
// queued-notification shape).
//
// A finished run is not a wedge; there is a packet to hand to the parent. The
// clause is asserted at ten bounds past the stop request, where nothing but
// currentRunOpen can be keeping the answer false.
func TestDrainNeverAbandonsADelegateWhoseRunFinished(t *testing.T) {
	f := newWedgedDelegateFixture(t, "dlg_finished_under_stop")
	f.requestStop(t)
	drainStartedAt := f.clk.Now()
	advance := func(row delegateSnapshot) children.GraceResult {
		return f.root.delegateDrain.AdvanceGrace(f.child.ID(), row.drainRow(), f.clk.Now(), drainStartedAt, DrainStallTimeout, f.root.cfg.TurnEndsProcess)
	}

	open := f.snapshot(t)
	if !open.currentRunOpen {
		t.Fatal("precondition: the run must be open before the finish")
	}
	f.clk.Advance(DrainStallTimeout * 10)
	if got := advance(open); got != children.GracePending {
		t.Fatalf("open run under a long-unanswered stop: grace = %v, want second window armed", got)
	}

	f.reportAndLeaveStopPending(t)
	finished := f.snapshot(t)
	if finished.currentRunOpen {
		t.Fatal("the finish did not close the run")
	}
	if got := advance(finished); got != children.GraceWalkChild {
		t.Fatalf("finished run: grace = %v, want its terminal packet to remain deliverable", got)
	}
}

// TestDrainDoesNotDriveAChildItHasAbandoned is #382 item 4's other half: the
// drain must not declare a child not-live and then keep kicking it. #378 put
// the abandonment gate only on the liveness walk, so the drive loop went on
// trying to deliver into a subtree the drain had already given up on and the
// give-up warning named children it was still driving.
//
// The drive's own observable is settleDrivenChildForwardedPendings, which runs
// synchronously on a successful handoff: a forwarded pending left NotifyPending
// is proof no drive was launched.
func TestDrainDoesNotDriveAChildItHasAbandoned(t *testing.T) {
	f := newWedgedDelegateFixture(t, "dlg_abandoned_but_driven")
	f.requestStop(t)
	// The parent's row goes idle while the delegate's run is still open — the
	// hand-off straddle the drain loop's own wake protocol documents — so the
	// drive is not blocked by the row's busy flags and the gate is what decides.
	f.setSubagentRunning(false)
	seedForwardedChildPending(t, f.root.jobManager, "job_child_tail", f.child.ID())
	f.child.enqueueJobNotification(delivery.JobNotification{JobID: "job_child_tail", Status: "completed"})

	drainStartedAt := f.clk.Now()
	f.clk.Advance(DrainStallTimeout)
	f.root.markDrainAbandonedDelegates(f.clk.Now(), drainStartedAt)
	f.clk.Advance(DrainStallTimeout + time.Nanosecond)
	f.root.markDrainAbandonedDelegates(f.clk.Now(), drainStartedAt)
	if !f.root.childDrainAbandoned(f.child.ID()) {
		t.Fatal("precondition: the wedged delegate must be abandoned")
	}

	f.root.driveChildrenWithUndeliveredAttention()
	if state := forwardedPendingNotifyState(t, f.root.jobManager, "job_child_tail"); state != jobstore.NotifyPending {
		t.Fatalf("forwarded pending notify state = %q, want %q: the drain drove a child it had already abandoned", state, jobstore.NotifyPending)
	}
	if live, err := f.root.subtreeHasLiveComponent(); err != nil || live {
		t.Fatalf("the same child must read not-live to the liveness walk, got live=%v err=%v", live, err)
	}
	if got := f.root.subtreeUndisposableStoppedDelegates(); len(got) != 1 || got[0] != f.delegateID {
		t.Fatalf("give-up warning would name %v, want exactly the abandoned delegate %s", got, f.delegateID)
	}
}

// TestServeSessionAbandonsAStopRequestedDelegateAfterBound is the interactive
// policy: an explicit stop request is bounded in a long-lived session too. The
// one-shot-only fallback for a delegate the root never stopped remains covered
// by the one-shot control below.
func TestServeSessionAbandonsAStopRequestedDelegateAfterBound(t *testing.T) {
	f := newWedgedDelegateFixtureIn(t, "dlg_serve_wedged", false)
	f.requestStop(t)

	drainStartedAt := f.clk.Now()
	f.clk.Advance(DrainStallTimeout)
	f.root.markDrainAbandonedDelegates(f.clk.Now(), drainStartedAt)
	if f.root.childDrainAbandoned(f.child.ID()) {
		t.Fatal("serve abandonment happened at the end of the first grace window")
	}
	f.clk.Advance(DrainStallTimeout + time.Nanosecond)
	f.root.markDrainAbandonedDelegates(f.clk.Now(), drainStartedAt)

	if !f.root.childDrainAbandoned(f.child.ID()) {
		t.Fatal("a serve session kept waiting on a stop-requested delegate past the bound")
	}
	if live, err := f.root.subtreeHasLiveComponent(); err != nil || live {
		t.Fatalf("the abandoned delegate must no longer count as live, got live=%v err=%v", live, err)
	}
	// The same fixture in a one-shot run is abandoned as well.
	oneShot := newWedgedDelegateFixture(t, "dlg_oneshot_wedged")
	oneShot.requestStop(t)
	oneShotStart := oneShot.clk.Now()
	oneShot.clk.Advance(DrainStallTimeout)
	oneShot.root.markDrainAbandonedDelegates(oneShot.clk.Now(), oneShotStart)
	if oneShot.root.childDrainAbandoned(oneShot.child.ID()) {
		t.Fatal("control: one-shot abandonment happened at the end of the first grace window")
	}
	oneShot.clk.Advance(DrainStallTimeout + time.Nanosecond)
	oneShot.root.markDrainAbandonedDelegates(oneShot.clk.Now(), oneShotStart)
	if !oneShot.root.childDrainAbandoned(oneShot.child.ID()) {
		t.Fatal("control: the same shape in a one-shot run must be abandoned")
	}
}

func (f *wedgedDelegateFixture) startSuccessor(t *testing.T) {
	t.Helper()
	result, err := f.root.delegateController.FinishGeneration(f.lease, delegateFinish{
		outcome: delegatestore.OutcomeStopped,
		reason:  "stopped_by_parent",
		endedAt: f.clk.Now(),
	})
	if err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	if err := f.root.executeDelegateMutationPlans(result); err != nil {
		t.Fatalf("execute finish plans: %v", err)
	}
	reportFinalizeTailDone(t, f.root.delegateController, f.lease, f.child)
	if _, err := f.root.delegateController.Reconcile(emptyDelegateReconcileEvidence(f.root.delegateController)); err != nil {
		t.Fatalf("Reconcile stop completion: %v", err)
	}

	reservation, err := f.root.delegateController.ReserveStart(rootDelegateActor(f.root.ID()), f.delegateID)
	if err != nil {
		t.Fatalf("ReserveStart successor: %v", err)
	}
	started, err := f.root.delegateController.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart successor: %v", err)
	}
	if err := f.root.delegateController.AttachRuntime(started.lease, f.child); err != nil {
		t.Fatalf("AttachRuntime successor: %v", err)
	}
	if _, err := f.root.delegateController.BeginStartInput(started.lease); err != nil {
		t.Fatalf("BeginStartInput successor: %v", err)
	}

	row := f.snapshot(t)
	if row.generation == f.lease.generation || row.generation != started.lease.generation || !row.currentRunOpen || row.pendingStopSeq != 0 {
		t.Fatalf("successor row = %#v, want a new running generation", row)
	}
}

func TestDrainGraceDoesNotFenceSuccessorGeneration(t *testing.T) {
	f := newWedgedDelegateFixture(t, "dlg_grace_successor")
	f.requestStop(t)
	drainStartedAt := f.clk.Now()
	f.clk.Advance(DrainStallTimeout)
	f.root.markDrainAbandonedDelegates(f.clk.Now(), drainStartedAt)
	if !f.root.childDrainGracePending(f.child.ID()) {
		t.Fatal("precondition: generation one must be in its second window")
	}

	f.startSuccessor(t)
	if f.root.childDrainGracePending(f.child.ID()) || f.root.childDrainAbandoned(f.child.ID()) {
		t.Fatal("generation-one phase fenced the resumed generation")
	}
	f.root.markDrainAbandonedDelegates(f.clk.Now(), drainStartedAt)
	if f.root.childDrainGracePending(f.child.ID()) || f.root.childDrainAbandoned(f.child.ID()) {
		t.Fatal("successor inherited stale phase when the drain re-evaluated it")
	}
	if outstanding, err := f.root.treeHasOutstandingWork(); err != nil || !outstanding {
		t.Fatalf("successor generation was omitted from drain accounting: outstanding=%v err=%v", outstanding, err)
	}
}

func TestDrainAbandonmentDoesNotFenceSuccessorGeneration(t *testing.T) {
	f := newWedgedDelegateFixture(t, "dlg_abandonment_successor")
	f.requestStop(t)
	drainStartedAt := f.clk.Now()
	f.clk.Advance(DrainStallTimeout)
	f.root.markDrainAbandonedDelegates(f.clk.Now(), drainStartedAt)
	f.clk.Advance(DrainStallTimeout + time.Nanosecond)
	f.root.markDrainAbandonedDelegates(f.clk.Now(), drainStartedAt)
	if !f.root.childDrainAbandoned(f.child.ID()) {
		t.Fatal("precondition: generation one must be abandoned")
	}

	f.startSuccessor(t)
	if f.root.childDrainAbandoned(f.child.ID()) {
		t.Fatal("generation-one abandonment fenced the resumed generation")
	}
	if outstanding, err := f.root.treeHasOutstandingWork(); err != nil || !outstanding {
		t.Fatalf("successor generation was omitted from drain accounting: outstanding=%v err=%v", outstanding, err)
	}
}

func TestQuietYieldLeavesUnstoppedDelegateAbandonmentUnarmed(t *testing.T) {
	f := newWedgedDelegateFixture(t, "dlg_quiet_wait")
	f.root.mu.Lock()
	f.root.comm.roundQuiet = true
	f.root.mu.Unlock()
	if !f.root.quietlyYielded() {
		t.Fatal("root did not enter the quiet-yield boundary")
	}
	if ref := f.root.drainAbandonmentReference(f.clk.Now()); !ref.IsZero() {
		t.Fatalf("quiet yield set drain abandonment reference = %v, want zero", ref)
	}
	f.clk.Advance(DrainStallTimeout * 10)
	f.root.markDrainAbandonedDelegates(f.clk.Now(), time.Time{})
	if f.root.childDrainAbandoned(f.child.ID()) {
		t.Fatal("quiet-yielded root abandoned a running unstopped delegate")
	}
}

// A quiet yield enters the drain unarmed because the root is waiting on
// managed work. When a later notification turn accepts a terminal communicate,
// the root has declared the work over: the drain must arm its abandonment
// reference then, or a still-open unstopped delegate holds the drain open
// forever instead of reaching its two grace windows.
func TestQuietYieldDrainArmsAbandonmentAfterAcceptedTerminalTurn(t *testing.T) {
	f := newWedgedDelegateFixture(t, "dlg_quiet_terminal")
	f.root.mu.Lock()
	f.root.comm.roundQuiet = true
	f.root.mu.Unlock()

	// One queued notification drives the post-yield turn. The injected process
	// stands in for that turn: it consumes the notification and accepts the
	// terminal communicate the model's reply would have accepted.
	f.root.pendingJobNotifsMu.Lock()
	f.root.jobNotifs.Enqueue(delivery.JobNotification{
		Kind:   delivery.JobNotificationKindTerminal,
		JobID:  "job_quiet_terminal",
		Status: "completed",
	})
	f.root.pendingJobNotifsMu.Unlock()
	turnRan := make(chan struct{}, 1)
	process := func(context.Context, string, []ImageAttachment, EntryKind) (string, error) {
		f.root.pendingJobNotifsMu.Lock()
		f.root.jobNotifs.Drain()
		f.root.pendingJobNotifsMu.Unlock()
		f.root.acceptTerminalCommunicate()
		select {
		case turnRan <- struct{}{}:
		default:
		}
		return "terminal reply", nil
	}

	d := newStallDriverWithProcess(t.Context(), f.root, process)
	d.releaseKick(t)
	select {
	case <-turnRan:
	case <-d.done:
		t.Fatal("drain returned before the terminal turn ran")
	case <-time.After(stallHandshakeTimeout):
		t.Fatal("drain never ran the queued notification turn")
	}

	// The notification turn loops immediately, so its next pass arms the drain
	// reference and blocks at the kick. Release that pass to reach the park the
	// recheck handshakes below drive.
	d.releaseKick(t)
	d.assertParked(t, "the armed drain pass must keep waiting")

	advance := func() {
		f.clk.Advance(DrainStallTimeout + time.Second)
		select {
		case d.recheck <- f.clk.Now():
		case <-d.done:
			t.Fatal("drain returned before completing its grace windows")
		case <-time.After(stallHandshakeTimeout):
			t.Fatal("drain did not accept a recheck tick")
		}
		d.releaseKick(t)
	}

	advance()
	d.assertParked(t, "the first full grace window must not abandon")
	if f.root.childDrainAbandoned(f.child.ID()) {
		t.Fatal("drain abandoned the unstopped delegate after only one grace window")
	}

	// The second window completes the policy. The drain may return before or
	// after this final kick, so accept either and then wait for its outcome.
	f.clk.Advance(DrainStallTimeout + time.Second)
	select {
	case d.recheck <- f.clk.Now():
	case <-d.done:
	case <-time.After(stallHandshakeTimeout):
		t.Fatal("drain did not accept the final recheck tick")
	}
	select {
	case <-d.top:
		d.releaseKickSend(t)
	case <-d.done:
	}
	select {
	case <-d.done:
	case <-time.After(stallHandshakeTimeout):
		t.Fatal("drain kept waiting on an unstopped delegate after the accepted terminal reply")
	}
	if d.err != nil {
		t.Fatalf("drain returned error: %v", d.err)
	}
	if !f.root.childDrainAbandoned(f.child.ID()) {
		t.Fatal("drain returned without recording the unstopped delegate's abandonment")
	}
}

// seedForwardedChildPending records, in the PARENT's job store, a terminal
// managed job owned by the child and still owing a notification — the drive
// signal driveChildrenWithUndeliveredAttention settles on a successful handoff.
func seedForwardedChildPending(t *testing.T, jm *jobManager, jobID, childSessionID string) {
	t.Helper()
	now := jm.now()
	gen := "gen-" + jobID
	for _, event := range []jobstore.Event{
		{
			Kind: jobstore.EventJobStarted, TS: now, JobID: jobID, Type: jobstore.JobShell,
			OwnerSessionID: childSessionID, VisibleToSession: jm.sessionID, StartedAt: &now,
			Command: "true", Description: "forwarded child shell",
		},
		{Kind: jobstore.EventJobFinished, TS: now, JobID: jobID, Status: jobstore.StatusCompleted, Reason: "completed", EndedAt: &now, TerminalGen: gen},
		{Kind: jobstore.EventJobNotificationPending, TS: now, JobID: jobID, TerminalGen: gen},
	} {
		if err := jm.appendEvent(event); err != nil {
			t.Fatalf("seed forwarded pending %q: %v", jobID, err)
		}
	}
}

func forwardedPendingNotifyState(t *testing.T, jm *jobManager, jobID string) jobstore.NotifyState {
	t.Helper()
	rec, err := jm.loadStoredJob(jobID)
	if err != nil {
		t.Fatalf("load job store: %v", err)
	}
	if rec == nil {
		t.Fatalf("job %s is not in the store", jobID)
	}
	return rec.NotifyState
}

// seedRunningBackgroundShell puts a live background shell in the run registry,
// the way launching one with mode="background" does.
func seedRunningBackgroundShell(t *testing.T, jm *jobManager, id string, startedAt time.Time) {
	t.Helper()
	rec := &jobstore.JobRecord{
		JobID: id, Type: jobstore.JobShell, Status: jobstore.StatusRunning,
		OwnerSessionID: jm.sessionID, VisibleToSession: jm.sessionID,
		Command: "sleep forever", StartedAt: startedAt, Background: true,
	}
	jm.mu.Lock()
	jm.runs.Put(&job.Run{Rec: rec})
	jm.mu.Unlock()
	t.Cleanup(func() {
		jm.mu.Lock()
		jm.runs.Remove(id)
		jm.mu.Unlock()
	})
}

type serveDrainWedgeEnvironment struct {
	execenv.ExecutionEnvironment
	entered     chan struct{}
	release     chan struct{}
	enterOnce   sync.Once
	releaseOnce sync.Once
}

func (e *serveDrainWedgeEnvironment) ReadFile(string, *int, *int) (string, error) {
	e.enterOnce.Do(func() { close(e.entered) })
	<-e.release
	return "", nil
}

func (e *serveDrainWedgeEnvironment) releaseRead() {
	e.releaseOnce.Do(func() { close(e.release) })
}

// TestServeDrainAbandonsARealStopPendingDelegate proves the interactive policy
// bounds a delegate whose real stop request remains pending inside an
// uncancellable tool call. The delegate is created through createDelegate, the
// read_file wedge is reached through the real tool path, and StopSubtree is the
// same mutation job_stop uses; no durable/controller state is hand-seeded.
func TestServeDrainAbandonsARealStopPendingDelegate(t *testing.T) {
	shortenCloseCascadeBudget(t, 10*time.Millisecond)

	clk := agenttest.NewFakeClock()
	wedge := &serveDrainWedgeEnvironment{
		ExecutionEnvironment: execenv.NewLocalExecutionEnvironment(t.TempDir()),
		entered:              make(chan struct{}),
		release:              make(chan struct{}),
	}
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", func(llm.Request) llm.Response {
		args, _ := json.Marshal(map[string]any{"file_path": "WEDGED-REAL-SERVE"})
		return agenttest.ToolCallResponse(llm.ToolCallData{ID: "read-1", Name: "read_file", Arguments: args, Type: "function"})
	}))
	root, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), wedge, SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		TurnEndsProcess:  false,
		clock:            clk,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(root.Close)
	// t.Cleanup is LIFO, so this runs BEFORE root.Close and before t.TempDir
	// removes StateDir. Releasing the wedged read restarts the delegate run the
	// drain abandoned, and nothing else joins it: abandonment is precisely the
	// parent giving up on that child, and Close's own join of the detached
	// senders is bounded by LaneClosePassBudget, cut to 10ms above. The
	// restarted run finalizes its child session, which rewrites
	// StateDir/sessions/<child>.meta.json — a create that lands after Close has
	// given up and, when it falls inside the RemoveAll walk, fails the temp-dir
	// cleanup with "sessions: directory not empty". Join the run instead.
	t.Cleanup(func() {
		wedge.releaseRead()
		root.sendersWG.Wait()
	})

	created := root.createDelegate(context.Background(), delegateArgs{Task: "read the wedged path"})
	if created.Err != nil {
		t.Fatalf("createDelegate: %v", created.Err)
	}
	if created.DelegateID == "" || created.ChildSessionID == "" {
		t.Fatalf("createDelegate result = %#v, want live delegate and child session", created)
	}
	<-wedge.entered

	_, cancelPlan, stopPlans, err := root.delegateController.StopSubtree(rootDelegateActor(root.ID()), created.DelegateID)
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	executeDelegateCancelPlan(cancelPlan)
	if err := root.executeDelegateMutationPlans(stopPlans); err != nil {
		t.Fatalf("execute stop plans: %v", err)
	}
	row, ok := root.directDelegateForChildSession(created.ChildSessionID)
	if !ok || row.pendingStopSeq == 0 {
		t.Fatalf("real stop did not leave pending stop: ok=%v row=%#v", ok, row)
	}

	ctx, cancel := context.WithCancel(context.Background())
	d := newStallDriver(ctx, root)
	d.releaseKick(t)
	d.assertParked(t, "serve drain should initially wait on the real stopped delegate")

	clk.Advance(DrainStallTimeout)
	d.wake(t)
	d.releaseKick(t)
	d.assertParked(t, "first interactive grace window must not abandon the real stopped delegate")

	clk.Advance(DrainStallTimeout + time.Nanosecond)
	d.wake(t)
	d.releaseKick(t)
	<-d.done
	cancel()

	warnings := collectStallWarnings(root)
	if len(warnings) != 1 {
		t.Fatalf("serve abandonment warnings = %d, want 1: %+v", len(warnings), warnings)
	}
	warning, ok := warnings[0].Data.(events.WarningData)
	if !ok || warning.Code != events.WarningCodeDelegateAbandonedByDrain || warning.DelegateID != created.DelegateID {
		t.Fatalf("serve abandonment warning = %#v, want structured abandonment for delegate %s", warnings[0].Data, created.DelegateID)
	}
}

// startUndisposedBackgroundShell launches a real background shell through the
// session's own registry and returns its job id. The command never finishes on
// its own; callers stop it (or expect the drain to give up on it).
func startUndisposedBackgroundShell(t *testing.T, sess *Session) string {
	t.Helper()
	res := sess.reg.ExecuteCall(context.Background(), sess.env, llm.ToolCallData{
		ID:        "shell",
		Name:      "shell",
		Arguments: idleShellJSON(`,"mode":"background"`),
	})
	if res.IsError {
		t.Fatalf("shell returned error: %s", res.Output)
	}
	var out struct {
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil || out.JobID == "" {
		t.Fatalf("unmarshal shell output: %v (output: %s)", err, res.Output)
	}
	t.Cleanup(func() {
		_, _ = sess.jobManager.stop(out.JobID)
		waitForShellDone(t, sess.jobManager, out.JobID)
	})
	return out.JobID
}

// feedRechecks streams recheck ticks to the drain until ctx ends, standing in
// for the production 250ms ticker: the first announcement deliberately waits
// out one park in waitDrainWake (so an in-flight completion is delivered
// instead of announced), and without ticks that park would never end.
func feedRechecks(ctx context.Context) <-chan time.Time {
	recheck := make(chan time.Time)
	go func() {
		for {
			select {
			case recheck <- time.Time{}:
			case <-ctx.Done():
				return
			}
		}
	}()
	return recheck
}

type drainResult struct {
	res string
	err error
}

// TestOneShotDrainEscalatesAndExitsOnAnUndisposedBackgroundJob is the headline
// #297 regression: a one-shot session whose model leaves a background service
// running and ignores both announcements must still exit — announce, warn,
// then give up so Close()'s kill path runs — instead of blocking until
// something external kills the process. The escalation is paced by the model's
// own turns, not a clock: each announcement IS a turn, and the count advances
// only when a turn completes with the job still undisposed.
func TestOneShotDrainEscalatesAndExitsOnAnUndisposedBackgroundJob(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("I hear you, doing nothing") }, func(llm.Request) llm.Response { return agenttest.FinalResponse("still doing nothing") })
	sess := newSession(t, withAdapter(adapter), withConfig(SessionConfig{
		TurnEndsProcess: true,
	}))
	jobID := startUndisposedBackgroundShell(t, sess)

	ctx := tripwireCtx(t)
	done := make(chan drainResult, 1)
	go func() {
		res, err := sess.drainJobTreeWith(ctx, feedRechecks(ctx), sess.kickDriveTree, sess.ProcessInputKind)
		done <- drainResult{res, err}
	}()
	var result drainResult
	select {
	case result = <-done:
	case <-ctx.Done():
		t.Fatal("drain never returned with an undisposed background job: this is the #297 hang")
	}
	res, err := result.res, result.err
	if err != nil {
		t.Fatalf("drain error: %v", err)
	}
	if res != "" {
		t.Fatalf("drain result = %q; announcement replies must never become the run's answer", res)
	}

	reqs := adapter.Requests()
	if len(reqs) != 2 {
		t.Fatalf("model calls = %d, want exactly 2 (announce, then final warning)", len(reqs))
	}
	if !requestsContain(reqs[:1], jobID, "cannot finish", "job_stop", "job_watch", "progress_interval_ms") {
		t.Fatalf("first announcement must name the job and all remedies, got: %v", reqs[0].Messages[len(reqs[0].Messages)-1].Text())
	}
	if !requestsContain(reqs[1:], jobID, "killed") {
		t.Fatalf("second announcement must warn the job will be killed, got: %v", reqs[1].Messages[len(reqs[1].Messages)-1].Text())
	}

	warnings := collectStallWarnings(sess)
	if len(warnings) != 1 {
		t.Fatalf("want exactly one killed-job warning, got %d: %+v", len(warnings), warnings)
	}
	msg := warnings[0].Data.(events.WarningData).Message
	if !strings.Contains(msg, jobID) || !strings.Contains(msg, idleShellCommand) {
		t.Fatalf("killed-job warning must carry the job id and command text for diagnosis, got: %q", msg)
	}
}

// TestOneShotDrainAnnouncementStopResolves: the model answers the first
// announcement by stopping the job. The drain then collects the terminal
// notification as ordinary work — whose reply IS the run's answer (PRI-2441) —
// and returns cleanly with no second announcement and no warning.
func TestOneShotDrainAnnouncementStopResolves(t *testing.T) {
	t.Parallel()
	var jobID string
	adapter := &fakeAdapter{name: "openai"}
	stopRequested := make(chan struct{})
	stopTurnReturned := make(chan struct{})
	allowStopTurn := make(chan struct{})
	var finalWarningSeen atomic.Bool
	adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{
				ID: "stop-it", Name: "job_stop", Type: "function",
				Arguments: json.RawMessage(`{"job_id":"` + jobID + `"}`),
			})
		},
		func(llm.Request) llm.Response {
			// ProcessInputKind executes the job_stop tool before requesting this
			// follow-up response. Signalling here gives the pending-state assertions
			// a happens-before edge from the actual stop request.
			close(stopRequested)
			<-allowStopTurn
			close(stopTurnReturned)
			return agenttest.FinalResponse("stopped the scratch job")
		},
		func(req llm.Request) llm.Response {
			if strings.Contains(req.Messages[len(req.Messages)-1].Text(), "Final notice:") {
				finalWarningSeen.Store(true)
			}
			return agenttest.FinalResponse("all wrapped up")
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("all wrapped up") },
	})
	sess := newSession(t, withAdapter(adapter), withConfig(SessionConfig{
		TurnEndsProcess: true,
	}))
	var releaseShell func()
	jobID, releaseShell = startControlledBackgroundShell(t, sess, "controlled stop")
	if ids, sole, err := sess.undisposedBackgroundDrainJobs(); err != nil || !sole || len(ids) != 1 || ids[0] != jobID {
		t.Fatalf("controlled shell drain candidate = (%v, %v, %v), want (%v, true, nil)", ids, sole, err, jobID)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan drainResult, 1)
	finished := make(chan struct{})
	releaseStopTurn := func() {
		select {
		case <-allowStopTurn:
		default:
			close(allowStopTurn)
		}
	}
	t.Cleanup(func() {
		cancel()
		releaseStopTurn()
		releaseShell()
		<-finished
	})
	go func() {
		defer close(finished)
		res, err := sess.drainJobTreeWith(ctx, feedRechecks(ctx), sess.kickDriveTree, sess.ProcessInputKind)
		done <- drainResult{res, err}
	}()
	// The fed rechecks advance the first-sighting arm and start the real
	// ProcessInputKind announcement turn without a wall-clock park.
	select {
	case <-done:
		t.Fatal("drain returned before the stop turn")
	case <-stopRequested:
	}
	// The tool call has synchronously set stopStatus while the executor remains
	// behind its release barrier. The job is still ordinary outstanding work, but
	// it must no longer be an announcement candidate.
	if n, err := sess.jobManager.outstandingDrainJobCount(); err != nil || n != 1 {
		t.Fatalf("outstanding drain jobs while stop is pending = (%d, %v), want (1, nil)", n, err)
	}
	if ids, sole, err := sess.undisposedBackgroundDrainJobs(); err != nil || sole || len(ids) != 0 {
		t.Fatalf("undisposed while stop is pending = (%v, %v, %v), want no announcement candidate", ids, sole, err)
	}
	releaseStopTurn()
	<-stopTurnReturned
	// Rechecks continue after the stop turn returns, while finalization is still
	// held by the executor. A pending stop must not produce a final warning.
	releaseShell()
	d := <-done
	if d.err != nil {
		t.Fatalf("drain error: %v", d.err)
	}
	if finalWarningSeen.Load() {
		t.Fatal("drain escalated to a final warning while stopStatus was pending")
	}
	// The stop's cancelled notification is the only post-stop model turn. A
	// pure announcement reply is never the answer; only a reply to a request
	// that also carried a notification is, and no announcement here carries one.
	if d.res != "all wrapped up" && d.res != "" {
		t.Fatalf("drain result = %q: an announcement-turn reply leaked into the run's answer", d.res)
	}
	if warnings := collectStallWarnings(sess); len(warnings) != 0 {
		t.Fatalf("no job was killed, want no warning, got %+v", warnings)
	}
	// Exactly one announcement, however the notification was sequenced.
	announcements := 0
	for _, r := range adapter.Requests() {
		if strings.Contains(r.Messages[len(r.Messages)-1].Text(), "cannot finish") {
			announcements++
		}
	}
	if announcements != 1 {
		t.Fatalf("announcements = %d, want exactly 1: stopping the job must resolve the escalation", announcements)
	}
}

// TestOneShotDrainWaitsForForegroundShell: a foreground shell still inside its
// block window is ordinary bounded work — not an undisposed background job —
// and must keep today's waiting behaviour even one-shot.
func TestOneShotDrainWaitsForForegroundShell(t *testing.T) {
	t.Parallel()
	adapter := &fakeAdapter{name: "openai"}
	sess := newSession(t, withAdapter(adapter), withConfig(SessionConfig{
		TurnEndsProcess: true,
	}))
	se := newDelayedSuccessStreamingExecutor()
	releaseShell := func() {
		select {
		case <-se.release:
		default:
			close(se.release)
		}
	}
	t.Cleanup(releaseShell)
	resCh := make(chan shelltool.Result, 1)
	shellFinished := make(chan struct{})
	go func() {
		defer close(shellFinished)
		resCh <- runShell(context.Background(), sess.jobManager, se, shelltool.Request{
			Command:        "delayed foreground success",
			BlockTimeoutMS: 60000,
		})
	}()
	testwait.Until(t, "foreground shell to appear in the run registry", func() bool {
		return sess.jobManager.hasRunningDrainJob()
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	drainStarted := make(chan struct{})
	kick := func(ctx context.Context) error {
		select {
		case <-drainStarted:
		default:
			close(drainStarted)
		}
		return sess.kickDriveTree(ctx)
	}
	t.Cleanup(func() {
		cancel()
		releaseShell()
		<-done
		<-shellFinished
	})
	go func() {
		_, _ = sess.drainJobTreeWith(ctx, feedRechecks(ctx), kick, sess.ProcessInputKind)
		close(done)
	}()
	<-drainStarted
	releaseShell()
	<-resCh
	cancel()
	<-done
	if got := len(adapter.Requests()); got != 0 {
		t.Fatalf("foreground shell drew %d announcement calls, want 0", got)
	}
}

// TestUndisposedJobsYieldToOtherOutstandingWork pins the predicate's honesty: a
// background job alongside ANY other outstanding drain work is not "the sole
// remaining reason to wait", so nothing fires.
func TestUndisposedJobsYieldToOtherOutstandingWork(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withConfig(SessionConfig{
		TurnEndsProcess: true,
	}))
	startUndisposedBackgroundShell(t, sess)
	seedOwnedDurablePending(t, sess.jobManager, "other-owed-work", jobstore.JobShell)

	ids, ok, err := sess.undisposedBackgroundDrainJobs()
	if err != nil {
		t.Fatalf("undisposedBackgroundDrainJobs: %v", err)
	}
	if ok || len(ids) != 0 {
		t.Fatalf("undisposed = (%v, %v) with a pending notification also owed; the background job must not be the announced reason", ids, ok)
	}
}

// TestUndisposedJobsSuppressesStopPendingAnnouncement keeps the two drain
// predicates distinct: a stop request does not make the job quiescent, but it
// does mean the model has already disposed of it and must not be nagged again.
func TestUndisposedJobsSuppressesStopPendingAnnouncement(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withConfig(SessionConfig{
		TurnEndsProcess: true,
	}))
	jobID := startUndisposedBackgroundShell(t, sess)
	// startUndisposedBackgroundShell's cleanup must be allowed to signal the
	// real shell after this test's synthetic stop-pending state is removed.
	t.Cleanup(func() {
		sess.jobManager.mu.Lock()
		if run := sess.jobManager.runs.Get(jobID); run != nil {
			run.StopStatus = ""
			run.StopReason = ""
		}
		sess.jobManager.mu.Unlock()
	})
	sess.jobManager.mu.Lock()
	run := sess.jobManager.runs.Get(jobID)
	if run == nil {
		sess.jobManager.mu.Unlock()
		t.Fatalf("running job %s disappeared before stop-pending setup", jobID)
	}
	run.StopStatus = jobstore.StatusCancelled
	run.StopReason = "stopped_by_parent"
	sess.jobManager.mu.Unlock()

	n, err := sess.jobManager.outstandingDrainJobCount()
	if err != nil || n != 1 {
		t.Fatalf("ordinary outstanding work = (%d, %v), want (1, nil)", n, err)
	}
	ids, sole, err := sess.undisposedBackgroundDrainJobs()
	if err != nil {
		t.Fatalf("undisposedBackgroundDrainJobs: %v", err)
	}
	if sole || len(ids) != 0 {
		t.Fatalf("stop-pending announcement candidates = (%v, %v), want ([], false)", ids, sole)
	}
}

// TestClearedWatchResumesEscalation pins the resume path: a watch that is
// cleared (the delivery-budget auto-clear, or the model clearing it) stops
// excusing the job, so the predicate reports it undisposed again.
func TestClearedWatchResumesEscalation(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withConfig(SessionConfig{
		TurnEndsProcess: true,
	}))
	jobID := startUndisposedBackgroundShell(t, sess)

	watchRes := sess.reg.ExecuteCall(context.Background(), sess.env, llm.ToolCallData{
		ID: "watch-it", Name: "job_watch",
		Arguments: json.RawMessage(`{"operation":"create","source":"` + jobID + `","progress_interval_ms":120000}`),
	})
	if watchRes.IsError {
		t.Fatalf("job_watch create: %s", watchRes.Output)
	}
	if ids, ok, err := sess.undisposedBackgroundDrainJobs(); err != nil || ok || len(ids) != 0 {
		t.Fatalf("undisposed = (%v, %v, %v) with an armed watch, want none", ids, ok, err)
	}

	var created struct {
		WatchID string `json:"watch_id"`
	}
	if err := json.Unmarshal(toolResultJSON(watchRes), &created); err != nil || created.WatchID == "" {
		t.Fatalf("unmarshal watch result: %v (output: %s)", err, watchRes.Output)
	}
	clearRes := sess.reg.ExecuteCall(context.Background(), sess.env, llm.ToolCallData{
		ID: "clear-it", Name: "job_watch",
		Arguments: json.RawMessage(`{"operation":"clear","watch_id":"` + created.WatchID + `"}`),
	})
	if clearRes.IsError {
		t.Fatalf("job_watch clear: %s", clearRes.Output)
	}
	ids, ok, err := sess.undisposedBackgroundDrainJobs()
	if err != nil || !ok || len(ids) != 1 || ids[0] != jobID {
		t.Fatalf("undisposed after clear = (%v, %v, %v), want the job reported again", ids, ok, err)
	}
}

// TestClearedWatchStartsAFreshAnnouncementEpisode drives a watch end through
// the drain. The first announcement arms a watch, the model's own clear ends it
// while the episode is held open, and the drain then considers the same job set
// again. That new episode must start with the first announcement, not jump
// straight to Final notice.
func TestClearedWatchStartsAFreshAnnouncementEpisode(t *testing.T) {
	t.Parallel()
	var jobID string
	watchArmed := make(chan struct{})
	// watchCleared holds the watch-arming turn open until the test has driven
	// the budget crossing. The escalation is turn-paced, so without the hold the
	// drain can complete that turn and reach the final warning before the
	// cleared notification is queued, and the fresh-episode assertions then read
	// an episode the notification never interrupted.
	watchCleared := make(chan struct{})
	kickReady := make(chan struct{})
	kickRelease := make(chan struct{})
	var kickReadyOnce sync.Once
	adapter := &fakeAdapter{name: "openai"}
	adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{
				ID: "watch-it", Name: "job_watch", Type: "function",
				Arguments: json.RawMessage(`{"operation":"create","source":"` + jobID + `","output_match":"READY"}`),
			})
		},
		func(llm.Request) llm.Response {
			close(watchArmed)
			<-watchCleared
			return agenttest.FinalResponse("watching; it will finish")
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("the watch was cleared; reconsidering") },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("still waiting for the job") },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("exiting") },
	})
	sess := newSession(t, withAdapter(adapter), withConfig(SessionConfig{
		TurnEndsProcess: true,
	}))
	jobID = startUndisposedBackgroundShell(t, sess)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan drainResult, 1)
	finished := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-finished
	})
	go func() {
		defer close(finished)
		kick := func(kickCtx context.Context) error {
			if len(adapter.Requests()) >= 2 {
				kickReadyOnce.Do(func() { close(kickReady) })
				select {
				case <-kickRelease:
				case <-kickCtx.Done():
					return kickCtx.Err()
				}
			}
			return sess.kickDriveTree(kickCtx)
		}
		res, err := sess.drainJobTreeWith(ctx, feedRechecks(ctx), kick, sess.ProcessInputKind)
		done <- drainResult{res, err}
	}()
	// Registered after the join above so it runs before it: a t.Fatal between
	// here and the release below would otherwise strand the held turn and leave
	// the join waiting on a drain that can never finish.
	releaseWatchTurn := sync.OnceFunc(func() { close(watchCleared) })
	t.Cleanup(releaseWatchTurn)
	select {
	case <-watchArmed:
	case d := <-done:
		t.Fatalf("drain returned before the live watch was armed: (%q, %v)", d.res, d.err)
	}

	var watchID string
	for _, watch := range sess.jobManager.watchStatusSnapshots() {
		if watch.cfg.Target == jobID {
			watchID = watch.cfg.ID
			break
		}
	}
	if watchID == "" {
		t.Fatalf("live watch for %s disappeared before the clear", jobID)
	}
	if _, err := sess.jobManager.clearWatchByID(watchID); err != nil {
		t.Fatalf("clear watch: %v", err)
	}
	releaseWatchTurn()
	select {
	case <-kickReady:
	case d := <-done:
		t.Fatalf("drain returned before the next episode boundary: (%q, %v)", d.res, d.err)
	}
	close(kickRelease)

	d := <-done
	if d.err != nil {
		t.Fatalf("drain error: %v", d.err)
	}
	reqs := adapter.Requests()
	if len(reqs) != 4 {
		t.Fatalf("model requests = %d, want 4: the turn that armed the watch, its held turn, and two fresh-episode escalation turns", len(reqs))
	}
	lastText := func(i int) string { return reqs[i].Messages[len(reqs[i].Messages)-1].Text() }
	// The episode after the clear opens with the same first announcement the
	// original episode did, then escalates.
	if lastText(2) != lastText(0) || lastText(3) == lastText(2) {
		t.Fatal("the episode after a watch clear did not restart at the first announcement")
	}
}

// TestUndisposedBackgroundJobsFinalWarningUsesAvailableRemedy keeps the final
// warning truthful in a sandbox that cannot detach processes. The warning must
// direct the model to stop and report, never promise an unavailable detached
// mode. The companion announcement assertions pin the available-host wording.
func TestUndisposedBackgroundJobsFinalWarningUsesAvailableRemedy(t *testing.T) {
	t.Parallel()
	final := undisposedBackgroundJobsFinalWarning([]string{"job_sandbox"}, false)
	if strings.Contains(final, "detach them") {
		t.Fatalf("sandbox final warning advertises detached mode: %q", final)
	}
	if !strings.Contains(final, "stop") || !strings.Contains(final, "report") {
		t.Fatalf("sandbox final warning must describe stop-and-report: %q", final)
	}
	finalAvailable := undisposedBackgroundJobsFinalWarning([]string{"job_host"}, true)
	if !strings.Contains(finalAvailable, "detach") || !strings.Contains(finalAvailable, "job_stop") {
		t.Fatalf("detached-capable final warning omitted stop-then-detach remedy: %q", finalAvailable)
	}
	available := undisposedBackgroundJobsAnnouncement([]string{"job_host"}, "shell", true)
	if !strings.Contains(available, `mode="detached"`) {
		t.Fatalf("detached-capable warning omitted detached remedy: %q", available)
	}
	sandbox := undisposedBackgroundJobsAnnouncement([]string{"job_sandbox"}, "shell", false)
	if strings.Contains(sandbox, `mode="detached"`) || !strings.Contains(sandbox, "Stop the job and say so plainly") {
		t.Fatalf("sandbox announcement advertised detached mode or omitted stop-and-report: %q", sandbox)
	}
}

// startControlledBackgroundShell launches a background shell whose exit the
// test controls: the returned release finishes the process, and cleanup
// finishes it if the test never did.
func startControlledBackgroundShell(t *testing.T, sess *Session, command string) (jobID string, release func()) {
	t.Helper()
	se := newDelayedExitStreamingExecutor()
	started := runShell(context.Background(), sess.jobManager, se, shelltool.Request{
		Command:    command,
		Mode:       shelltool.Background,
		Background: true,
	})
	if started.JobID == "" || !started.RunningInBackground {
		t.Fatalf("controlled shell start = %+v, want a live background job", started)
	}
	release = func() {
		select {
		case <-se.release:
		default:
			close(se.release)
		}
	}
	t.Cleanup(func() {
		release()
		waitForShellDone(t, sess.jobManager, started.JobID)
	})
	return started.JobID, release
}

// TestOneShotDrainKeepsAnswerWhenCompletionRidesAnnouncement: the job
// finishes after the drain has committed to the undisposed-job announcement
// (its steering is queued) and before that turn drains the notification queue,
// so the completion rides the announcement request. The model answers the
// completion — that reply is the run's answer, not housekeeping, and the drain
// must return it.
func TestOneShotDrainKeepsAnswerWhenCompletionRidesAnnouncement(t *testing.T) {
	t.Parallel()
	const answer = "FINAL-ANSWER: the build passed"
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse(answer) })
	sess := newSession(t, withAdapter(adapter), withConfig(SessionConfig{
		TurnEndsProcess: true,
	}))
	jobID, releaseShell := startControlledBackgroundShell(t, sess, "controlled build")

	ctx := tripwireCtx(t)
	var completedOnAnnounce sync.Once
	process := func(ctx context.Context, input string, images []ImageAttachment, kind EntryKind) (string, error) {
		// The drain has queued the announcement and not yet opened the turn.
		// Finish the job here so its notification is queued before
		// acceptNotificationInput drains the queue: the gap production leaves
		// between the pass's queue gate and the turn's own drain.
		completedOnAnnounce.Do(func() {
			// This runs on the drain goroutine; finalizeShell reports a miss with
			// t.Error, and the result assertions on the test goroutine then fail
			// the test.
			finalizeShell(t, sess.jobManager, jobID, releaseShell)
		})
		return sess.ProcessInputKind(ctx, input, images, kind)
	}
	done := make(chan drainResult, 1)
	go func() {
		res, err := sess.drainJobTreeWith(ctx, feedRechecks(ctx), sess.kickDriveTree, process)
		done <- drainResult{res, err}
	}()
	var d drainResult
	select {
	case d = <-done:
	case <-ctx.Done():
		t.Fatal("drain did not return")
	}
	if d.err != nil {
		t.Fatalf("drain error: %v", d.err)
	}
	reqs := adapter.Requests()
	if len(reqs) != 1 {
		t.Fatalf("model calls = %d, want exactly 1: the announcement carrying the completion", len(reqs))
	}
	if !requestsContain(reqs, jobID, "cannot finish") || !requestsContain(reqs, jobID, "<job-notification") {
		t.Fatalf("the one request must carry both the announcement and the completion, got: %v", reqs[0].Messages[1:])
	}
	if d.res != answer {
		t.Fatalf("drain result = %q, want %q: the reply to a request that delivered the completion is the run's answer", d.res, answer)
	}
}

// TestOneShotDrainDeliversInsteadOfAnnouncingAFinalizingJob: a job whose
// terminal record is durable but which is still in the run registry (armFinalizedJob
// has appended NotifyPending and not yet deleted the entry) is finishing, not
// undisposed. A recheck that meets it there must wait for its notification
// instead of announcing a job that has already finished.
func TestOneShotDrainDeliversInsteadOfAnnouncingAFinalizingJob(t *testing.T) {
	t.Parallel()
	const answer = "FINAL-ANSWER: the build passed"
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse(answer) })
	sess := newSession(t, withAdapter(adapter), withConfig(SessionConfig{
		TurnEndsProcess: true,
	}))
	jobID, releaseShell := startControlledBackgroundShell(t, sess, "controlled build")

	ctx := tripwireCtx(t)
	recheck := make(chan time.Time)
	sess.jobManager.testOnlyAfterNotifyPendingAppend = func(string) {
		// The terminal record and NotifyPending are durable; the running entry
		// is still present. Hand the parked drain its recheck tick, then hold
		// the delete and enqueue until the drain parks again — until that pass
		// has decided what a finalizing job is. An unbuffered send completes
		// only while the drain is in waitDrainWake, so no timing is assumed.
		for range 2 {
			select {
			case recheck <- time.Time{}:
			case <-ctx.Done():
				return
			}
		}
	}
	done := make(chan drainResult, 1)
	go func() {
		res, err := sess.drainJobTreeWith(ctx, recheck, sess.kickDriveTree, sess.ProcessInputKind)
		done <- drainResult{res, err}
	}()
	// The drain's first pass arms on the running job and parks; the release
	// starts finalization, whose hook above then drives the passes.
	releaseShell()
	var d drainResult
	select {
	case d = <-done:
	case <-ctx.Done():
		t.Fatal("drain did not return")
	}
	if d.err != nil {
		t.Fatalf("drain error: %v", d.err)
	}
	reqs := adapter.Requests()
	if requestsContain(reqs, "cannot finish") {
		t.Fatalf("a finalizing job was announced as undisposed (result %q, %d model calls)", d.res, len(reqs))
	}
	if !requestsContain(reqs, jobID, "<job-notification") {
		t.Fatalf("the completion was never delivered: %d model calls", len(reqs))
	}
	if d.res != answer {
		t.Fatalf("drain result = %q, want %q", d.res, answer)
	}
	if warnings := collectStallWarnings(sess); len(warnings) != 0 {
		t.Fatalf("no job was killed, want no warning, got %+v", warnings)
	}
}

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
