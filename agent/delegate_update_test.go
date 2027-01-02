package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/internal/supervision/children"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	"primeradiant.com/evener/agent/internal/supervision/job"
	toolpkg "primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/turn"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// TestDelegateResourceSupervision_CommittedSendStartRollbackRedrivesBoth
// pins the ORDERING half of the deferred-wake fix (#940): when BOTH a child
// notification and armed stable attention land inside the committed-send-start
// window, the rollback's re-drive must not strand one of them. The previous
// inline order drove the notification turn first; driveSubagentNotificationTurn
// sets sub.driving synchronously before it returns, so the immediate
// driveDelegateAttention refused on that flag, and nothing retried it --
// the notification turn's own re-drive check looks only at notifications, not
// armed attention. The rollback now shares the wake edge's order
// (driveChildIfNotStopGated: stable attention FIRST, whose run drains the
// notification queue, then the notification turn), so neither stays pending.
//
// With the pre-fix order this test's final wait never sees the attention drain
// and times out: that is the load-bearing falsification.
func TestDelegateResourceSupervision_CommittedSendStartRollbackRedrivesBoth(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response {
			return quietYieldResponse("attention-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("drained notification") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	var mu sync.Mutex
	var claimSeen, bothPending bool
	updateSessionTestConfig(root, func(cfg *testConfig) {
		cfg.delegateSendStartClaimed = func(childSessionID string) {
			candidate := root.subagents.get(childSessionID)
			if candidate == nil || candidate.sess == nil {
				return
			}
			// Both kinds of dropped wake arrive with the claim held: a queued
			// child notification fires the wake edge, the armed attention fires
			// it again, and the claim refuses each.
			candidate.sess.enqueueJobNotification(delivery.JobNotification{
				Kind:   delivery.JobNotificationKindWatch,
				JobID:  "redrive-both-wake",
				Status: delivery.JobNotificationEventWatch,
			})
			candidate.sess.notify()
			armStableSupervisionAttention(t, candidate, "attention:redrive-both", "inspect before the drive is admitted")
			pending, err := candidate.sess.pendingDelegateAttentionIDs()
			if err != nil {
				t.Errorf("inspect armed attention: %v", err)
			}
			mu.Lock()
			claimSeen = true
			bothPending = root.childCommittedSendStart(childSessionID) &&
				candidate.sess.peekNotifications() > 0 && len(pending) > 0
			mu.Unlock()
			// Fail the send after the claim so the non-handoff rollback owns the
			// re-drive.
			abortDelegateStartReservation(root, fixture.delegateID)
		}
	})

	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "must not launch", 1000)
	if outcome.result.Err == nil {
		t.Fatalf("aborted committed send start = %#v, want refusal", outcome.result)
	}

	mu.Lock()
	seen, pendingBoth := claimSeen, bothPending
	mu.Unlock()
	if !seen {
		t.Fatal("the committed send start claim was never observed")
	}
	if !pendingBoth {
		t.Fatal("the claim did not leave both a notification and the armed attention pending")
	}

	// With the fix the attention is driven first and its run drains the
	// notification, so both queues empty. With the pre-fix notification-first
	// order the attention stays pending and this bounds out.
	testwait.Until(t, "attention and notification both redriven after the rollback", func() bool {
		pending, err := sub.sess.pendingDelegateAttentionIDs()
		if err != nil {
			return false
		}
		return len(pending) == 0 && sub.sess.peekNotifications() == 0
	})
	waitForStableSupervisionRun(t, root, fixture.childID)
}

// TestDelegateResourceSupervision_SendRefusedWhileChildFinalizing pins the
// delegate send admission guard (#940 review): a send must refuse busy while
// the target child's finalizer is still live, exactly as the sibling drive
// guard in driveDelegateAttention already does. `running` goes false at
// the top of the run's finalize block, before FinishGeneration moves the
// aggregate back to idle and before finalizing is cleared, so a send landing in
// that window would otherwise pass a guard that checks only running/driving,
// set driving, and start a run concurrently with the in-flight finalizer.
//
// The reachable idle+finalizing ordering has no test seam: the
// subagentAfterFinalStatePublish hook fires BEFORE FinishGeneration, so the
// aggregate still reads Running there and a send is refused by ReserveStart
// before it ever reaches this guard. This test therefore sets the finalizing
// flag on the quiescent retained child directly -- the guard under test reads
// exactly this flag under sub.mu, so the state is faithful to the race window
// even though it is installed rather than raced.
func TestDelegateResourceSupervision_SendRefusedWhileChildFinalizing(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("must not have started") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	sub.mu.Lock()
	if sub.running || sub.driving {
		sub.mu.Unlock()
		t.Fatal("retained child is not quiescent before the finalizing pin")
	}
	sub.finalizing = true
	sub.mu.Unlock()

	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "must be refused while finalizing", 0)
	sub.mu.Lock()
	sub.finalizing = false
	sub.mu.Unlock()

	if !errors.Is(outcome.result.Err, errDelegateTargetBusy) {
		t.Fatalf("send while child finalizing = %+v, want target busy", outcome.result)
	}
	if outcome.result.Action == "started" || outcome.result.Action == "steered" {
		t.Fatalf("send while child finalizing action = %q, want a busy refusal", outcome.result.Action)
	}
	waitForStableSupervisionRun(t, root, fixture.childID)
}

// abortDelegateStartReservation aborts the delegate's outstanding start
// reservation from inside a test seam, forcing the in-flight send down a
// non-handoff exit after it has taken the committed-send-start claim.
func abortDelegateStartReservation(root *Session, delegateID string) {
	c := root.delegateController
	c.mu.Lock()
	var receipt *delegateStartReservation
	for _, record := range c.reservations {
		if record != nil && record.delegateID == delegateID {
			receipt = record.receipt
			break
		}
	}
	c.mu.Unlock()
	if receipt != nil {
		_ = c.AbortStart(receipt)
	}
}

// TestDelegateResourceSupervision_CommittedSendStartContentionRefusesSecondSend
// pins the contention path on the SAME child session id: while one send for the
// delegate holds the committed-send-start window, a second send for that same
// child must refuse busy and must not launch a second run. The second send is
// issued from the first send's claim seam, so it lands with the first
// reservation outstanding and the claim held.
//
// Reachability (#940): this is the reachable contention path. The
// claimChildCommittedSendStart refusal branch in delegateRuntime.send is a
// defensive guard that no public call sequence can enter:
//   - ReserveStart refuses a second reservation for one delegateID
//     (delegate_tree_start.go "for _, existing := range c.reservations"),
//   - the run-started event moves the aggregate to PhaseRunning, so ReserveStart
//     refuses again between CommitStart and the hand-off (fold.go PhaseRunning),
//   - child session ids are minted uniquely per delegate
//     (delegate_tree_start.go ReserveCreate "identifier.MustNewSessionID"), so
//     two different delegates can never share the claim's key.
//
// The busy refusal asserted here is therefore produced by ReserveStart's
// reservation guard, not by the claim branch. The claim branch is still correct
// as defence in depth, but it cannot be driven from the public API.
func TestDelegateResourceSupervision_CommittedSendStartContentionRefusesSecondSend(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("contended send result") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	var mu sync.Mutex
	var second sendMessageResult
	var secondSeen bool
	updateSessionTestConfig(root, func(cfg *testConfig) {
		cfg.delegateSendStartClaimed = func(string) {
			mu.Lock()
			defer mu.Unlock()
			if secondSeen {
				return
			}
			secondSeen = true
			// A concurrent positive-wait send for the same child, landing with
			// the first reservation outstanding. It must refuse busy rather than
			// start a second run on this session.
			second = (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "contending send", 1000).result
		}
	})

	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "winning send", 0)
	if outcome.result.Err != nil || outcome.result.Action != "started" {
		t.Fatalf("winning send = %#v, want started", outcome.result)
	}

	mu.Lock()
	seen := secondSeen
	contended := second
	mu.Unlock()
	if !seen {
		t.Fatal("the committed send start claim was never observed")
	}
	if !errors.Is(contended.Err, errDelegateTargetBusy) {
		t.Fatalf("contending send error = %v, want target busy", contended.Err)
	}
	if contended.Action == "started" || contended.Action == "steered" {
		t.Fatalf("contending send action = %q, want a busy refusal", contended.Action)
	}
	waitForStableSupervisionRun(t, root, fixture.childID)
	// Only the warm run and the winning send's run were launched.
	if got := supervisionRequestCount(fixture.adapter); got != 2 {
		t.Fatalf("provider requests = %d, want warm plus exactly one contended winner run", got)
	}
}

// A busy child the controller can't see (here: the controller has released
// the finalization, and the child is marked driving, standing in for a drive
// in flight on an idle child) is refused before anything is committed, by
// the send's own look at the child.
func TestDelegateSendToABusyChildTheControllerCantSeeIsARefusal(t *testing.T) {
	t.Parallel()
	held := holdDelegateReleasedByTheController(t)
	defer held.release()
	// The controller no longer holds the delegate, so a refusal can only
	// come from the send's own look at the child.
	assertStartAdmitted(t, held.s.delegateController, held.delegateID, "once the controller has released the finalization")
	held.child.mu.Lock()
	held.child.driving = true
	held.child.mu.Unlock()
	defer func() {
		held.child.mu.Lock()
		held.child.driving = false
		held.child.mu.Unlock()
	}()
	before := delegateAggregateSnapshot(t, held.s.delegateController, held.delegateID)
	res := executeDelegateTool(context.Background(), held.s, "call_send", "delegate_send", map[string]any{"to": held.delegateID, "content": "Is drain ordering fine?"})
	if !res.IsError || !strings.Contains(res.Output, "target_busy") {
		t.Fatalf("a send to a busy child = %q (error %v), want a target_busy refusal", res.Output, res.IsError)
	}
	assertDelegateUnchanged(t, held.s.delegateController, held.delegateID, before, "the refused send")
}

// A send whose child turns busy after the send resolved it is refused as
// target_busy with nothing written: the send takes the child's drive guard
// before it commits its start, so no start is committed that the child then
// can't take. The hook stands in for a real racer that doesn't check the
// send's claim, such as trySetDisposeGate gating the child for disposal.
func TestDelegateSendToAChildThatTurnsBusyCommitsNothing(t *testing.T) {
	t.Parallel()
	held := holdDelegateReleasedByTheController(t)
	defer held.release()
	updateSessionTestConfig(held.s, func(cfg *testConfig) {
		cfg.delegateSendChildResolved = func(sub *subagent) {
			sub.mu.Lock()
			sub.driving = true
			sub.mu.Unlock()
		}
	})
	defer func() {
		held.child.mu.Lock()
		held.child.driving = false
		held.child.mu.Unlock()
	}()
	before := delegateAggregateSnapshot(t, held.s.delegateController, held.delegateID)
	res := executeDelegateTool(context.Background(), held.s, "call_send", "delegate_send", map[string]any{"to": held.delegateID, "content": "Is drain ordering fine?"})
	if !res.IsError || !strings.Contains(res.Output, "target_busy") {
		t.Fatalf("a send to a child that turned busy = %q (error %v), want a target_busy refusal", res.Output, res.IsError)
	}
	assertDelegateUnchanged(t, held.s.delegateController, held.delegateID, before, "the refused send")
}

// A resident child's drive guard is held from before the send commits its
// start until the run takes it over. A disposal that races the commit
// (trySetDisposeGate, which refuses only a running or driving child) is
// refused, so it can't gate a child that has just been handed a generation.
func TestDelegateSendHoldsAResidentChildsGuardThroughItsCommit(t *testing.T) {
	t.Parallel()
	held := holdDelegateReleasedByTheController(t)
	defer held.release()
	c := held.s.delegateController
	var guardTaken, probed, disposalWon atomic.Bool
	updateSessionTestConfig(held.s, func(cfg *testConfig) {
		cfg.delegateSendChildResolved = func(*subagent) { guardTaken.Store(true) }
	})
	// The controller reads its clock inside CommitStart, which is where the
	// probe races the commit.
	c.mu.Lock()
	now := c.now
	c.now = func() time.Time {
		if guardTaken.Load() && probed.CompareAndSwap(false, true) {
			if held.child.trySetDisposeGate() {
				disposalWon.Store(true)
				held.child.clearDisposeGate()
			}
		}
		return now()
	}
	c.mu.Unlock()
	res := executeDelegateTool(context.Background(), held.s, "call_send", "delegate_send", map[string]any{"to": held.delegateID, "content": "Is drain ordering fine?"})
	if !probed.Load() {
		t.Fatal("the probe never ran during the send's commit")
	}
	if disposalWon.Load() {
		t.Fatal("a disposal gated the child while the send committed its start: the send wasn't holding its drive guard")
	}
	if !sendTaken(res) {
		t.Fatalf("send = %q (error %v), want it taken", res.Output, res.IsError)
	}
}

// If a different subagent replaces the resident child between the send's
// guard and its commit, the send gives the resident's guard back before it
// guards the replacement: the resident is never left marked driving, which
// would keep every later drive off it.
func TestDelegateSendReleasesAResidentReplacedAfterItsCommit(t *testing.T) {
	t.Parallel()
	held := holdDelegateReleasedByTheController(t)
	defer held.release()
	resident := held.child
	// The replacement is busy, so the send refuses it after the commit and
	// nothing runs on either.
	replacement := &subagent{id: resident.id, sess: resident.sess, driving: true}
	manager := held.s.subagents
	var swapped atomic.Bool
	updateSessionTestConfig(held.s, func(cfg *testConfig) {
		cfg.delegateSendChildResolved = func(sub *subagent) {
			if sub == resident && swapped.CompareAndSwap(false, true) {
				manager.track(replacement)
			}
		}
	})
	// Cleanups run last-registered first: the resident goes back before the
	// session closes.
	t.Cleanup(func() {
		manager.track(resident)
	})
	executeDelegateTool(context.Background(), held.s, "call_send", "delegate_send", map[string]any{"to": held.delegateID, "content": "Is drain ordering fine?"})
	if !swapped.Load() {
		t.Fatal("the resident was never replaced")
	}
	resident.mu.Lock()
	driving := resident.driving
	resident.mu.Unlock()
	if driving {
		t.Fatal("the replaced resident was left marked driving")
	}
}

// A delegate_send that asks to wait, whose committed start a covering stop
// ends before the send hands the start to a run, is answered with the stopped
// outcome at once. Closing the start settles the generation, so the send must
// not sit out its whole max_wait waiting for an inline delivery the covering
// stop will never hand it (#3502).
func TestDelegateSendStartAStopEndedIsReportedStopped(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	// A covering stop lands in the send's committed-start window, between the
	// commit and the start-input hand-off, so the send's own BeginStartInput
	// finds the generation already Stopping.
	var stopMu sync.Mutex
	var stopErr error
	updateSessionTestConfig(root, func(cfg *testConfig) {
		cfg.delegateSendStartCommitted = func(*subagent) {
			_, _, _, err := root.delegateController.StopSubtree(rootDelegateActor(root.ID()), fixture.delegateID)
			stopMu.Lock()
			stopErr = err
			stopMu.Unlock()
		}
	})
	start := time.Now()
	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "send into a stop", 5_000)
	elapsed := time.Since(start)

	stopMu.Lock()
	err := stopErr
	stopMu.Unlock()
	if err != nil {
		t.Fatalf("stop the delegate in the send's committed-start window: %v", err)
	}
	if got := string(outcome.result.Status); got != "stopped" {
		t.Fatalf("send whose start a stop ended reported status %q, want stopped: %+v", got, outcome.result)
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("send whose start a stop ended waited %s, want it answered as soon as the start closed", elapsed)
	}
}

func TestDelegateResourceSupervision_AttentionGoalContinuationRequiresReport(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	bare := func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("bare without communicate")}
	}
	var root *Session
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response {
			started, err := root.subagents.get(fixture.childID).sess.SetGoal(context.Background(), "finish continuation work")
			if err != nil || started {
				t.Errorf("SetGoal during attention = started:%t err:%v, want deferred", started, err)
			}
			return quietYieldResponse("attention-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
		bare, bare, bare, bare,
		func(llm.Request) llm.Response { return agenttest.FinalResponse("continuation report") },
	})
	root = restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	snapshots := make(chan delegateCompletionSnapshot, 1)
	updateSessionTestConfig(sub.sess, func(cfg *testConfig) {
		cfg.subagentBeforeSettlement = captureStableCompletionSnapshot(snapshots)
	})
	armStableSupervisionAttention(t, sub, "attention:goal", "inspect before continuation")
	waitForStableSupervisionRun(t, root, fixture.childID)

	snapshot := <-snapshots
	if snapshot.requirement != children.ReportRequired || !snapshot.terminalSeen {
		t.Fatalf("attention continuation evidence = %#v, want report-required terminal", snapshot)
	}
	finished := latestDelegateControllerRunFinished(t, root.delegateController, fixture.delegateID)
	aggregate := delegateAggregateSnapshot(t, root.delegateController, fixture.delegateID)
	if finished.Disposition != delegatestore.DispositionReported || finished.DeliveryID == "" || aggregate.LatestPacket == nil || aggregate.LatestPacket.Kind != delegatestore.PacketReported {
		t.Fatalf("attention continuation finish = %#v aggregate=%#v, want reported delivery", finished, aggregate)
	}
	if got := supervisionRequestCount(fixture.adapter); got != 7 {
		t.Fatalf("provider requests = %d, want warm, attention, four continuation attempts, and recovery report", got)
	}
}

func TestDelegateResourceSupervision_AttentionNotificationRemainsNoAction(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	var root *Session
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response {
			root.subagents.get(fixture.childID).sess.enqueueJobNotification(delivery.JobNotification{
				Kind:   delivery.JobNotificationKindWatch,
				JobID:  "system-only",
				Status: delivery.JobNotificationEventWatch,
			})
			return quietYieldResponse("attention-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
		func(llm.Request) llm.Response {
			return quietYieldResponse("notification-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
	})
	root = restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	snapshots := make(chan delegateCompletionSnapshot, 1)
	updateSessionTestConfig(sub.sess, func(cfg *testConfig) {
		cfg.subagentBeforeSettlement = captureStableCompletionSnapshot(snapshots)
	})
	armStableSupervisionAttention(t, sub, "attention:notification", "inspect before notification")
	waitForStableSupervisionRun(t, root, fixture.childID)

	snapshot := <-snapshots
	if snapshot.requirement != children.AttentionOnly || snapshot.outcome != children.AttentionNoAction || snapshot.terminalSeen {
		t.Fatalf("system-only attention evidence = %#v, want attention no-action", snapshot)
	}
	finished := latestDelegateControllerRunFinished(t, root.delegateController, fixture.delegateID)
	if finished.Disposition != delegatestore.DispositionCompletedNoAction || finished.DeliveryID != "" {
		t.Fatalf("system-only attention finish = %#v, want private no-action", finished)
	}
	if got := supervisionRequestCount(fixture.adapter); got != 3 {
		t.Fatalf("provider requests = %d, want warm, attention, and notification only", got)
	}
}

func TestDelegateResourceSupervision_QuietShellAttentionCompletesNoActionWithoutSecondReport(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response {
			return quietYieldResponse("attention-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)

	shell := createDelegateShell(t, sub.sess.jobManager, "bare attention incident")
	finishDelegateShell(t, sub.sess.jobManager, shell.JobID)
	waitForStableSupervisionRun(t, root, fixture.childID)

	if got := supervisionRequestCount(fixture.adapter); got != 2 {
		t.Fatalf("provider requests = %d, want warm report plus one quiet shell-attention response", got)
	}
	stored := loadStableShellRecord(t, sub.sess.jobManager, shell.JobID)
	attentionID := job.ShellAttentionID(shell.JobID, stored.TerminalGen)
	// A quiet shell attention row is consumed in the store when a settled
	// request presents it, not by a resolution marker in the transcript.
	pendingShell, err := sub.sess.pendingDelegateAttentionIDs()
	if err != nil {
		t.Fatalf("read shell attention: %v", err)
	}
	if slices.Contains(pendingShell, attentionID) {
		t.Fatalf("shell attention %q is still queued, want consumed", attentionID)
	}

	finished := latestDelegateControllerRunFinished(t, root.delegateController, fixture.delegateID)
	aggregate := delegateAggregateSnapshot(t, root.delegateController, fixture.delegateID)
	if aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeCompleted ||
		finished.Disposition != delegatestore.DispositionCompletedNoAction || finished.Packet != nil || finished.DeliveryID != "" ||
		len(aggregate.PendingDeliveries) != 0 {
		t.Fatalf("private no-action completion = finished:%#v aggregate:%#v", finished, aggregate)
	}
	parentPending, err := attentionReader.Pending(transcriptPath(root.stateDir, root.ID()), root.ID())
	if err != nil {
		t.Fatalf("read parent attention: %v", err)
	}
	if len(parentPending) != 0 {
		t.Fatalf("parent pending attention = %#v, want no second result notification", parentPending)
	}
}

func TestDelegateResourceSupervision_ExplicitAttentionCommunicateRemainsReported(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("attention report") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	snapshots := make(chan delegateCompletionSnapshot, 1)
	updateSessionTestConfig(sub.sess, func(cfg *testConfig) {
		cfg.subagentBeforeSettlement = captureStableCompletionSnapshot(snapshots)
	})
	armStableSupervisionAttention(t, sub, "attention:reported", "report the completed work")
	waitForStableSupervisionRun(t, root, fixture.childID)
	snapshot := <-snapshots
	if !snapshot.terminalSeen || snapshot.outcome != children.NoOutcome {
		t.Fatalf("explicit attention evidence = %#v, want existing reported path", snapshot)
	}
	if got := supervisionRequestCount(fixture.adapter); got != 2 {
		t.Fatalf("provider requests = %d, want no recovery after explicit attention communicate", got)
	}
}

func TestDelegateResourceSupervision_UserRunWithoutCommunicateRemainsMissingTerminal(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	bare := func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("bare without communicate")}
	}
	for range 8 {
		fixture.adapter.appendSteps(bare)
	}
	root := restoreSupervisionRoot(t, fixture, nil)
	snapshots := make(chan delegateCompletionSnapshot, 1)
	root.cfg.testOnly.subagentBeforeSettlement = captureStableCompletionSnapshot(snapshots)
	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "inspect", 60_000)
	abortUnpersistedDelegateOutcome(t, outcome)
	snapshot := <-snapshots
	if snapshot.requirement != children.ReportRequired || snapshot.outcome != children.NoOutcome || snapshot.terminalSeen {
		t.Fatalf("user-run evidence = %#v, want report-required missing terminal", snapshot)
	}
	assertSingleRecoveryNudge(t, fixture.adapter)
}

func TestDelegateResourceSupervision_CompletionGateRecoversEveryCleanExit(t *testing.T) {
	notReportingYet := func(llm.Request) llm.Response { return llm.Response{Message: llm.Assistant("not reporting yet")} }
	t.Run("no-tool response cannot return cleanly without one bounded recovery nudge", func(t *testing.T) {
		fixture := newColdDelegateFixture(t, "")
		bare := func(llm.Request) llm.Response { return llm.Response{Message: llm.Assistant("bare response")} }
		fixture.adapter.setSteps([]func(llm.Request) llm.Response{bare, bare, bare, bare,
			func(llm.Request) llm.Response { return agenttest.FinalResponse("recovered") }})
		root := restoreSupervisionRoot(t, fixture, nil)
		outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "inspect", 60_000)
		abortUnpersistedDelegateOutcome(t, outcome)
		assertSingleRecoveryNudge(t, fixture.adapter)
	})

	t.Run("tool-bearing observer handoff cannot return cleanly without one bounded recovery nudge", func(t *testing.T) {
		fixture := newColdDelegateFixture(t, "")
		var root *Session
		fixture.adapter.setSteps([]func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				if _, err := jobWatchToolWithContext(t.Context(), root, map[string]any{
					"operation": "create",
					"source":    fixture.delegateID,
					"events":    []any{"communicate"},
				}, 4096); err != nil {
					t.Fatalf("watch delegate: %v", err)
				}
				return agenttest.CommunicateResponse(false, "handoff")
			},
			func(llm.Request) llm.Response { return agenttest.FinalResponse("recovered") },
		})
		root = restoreSupervisionRoot(t, fixture, nil)
		outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "inspect", 60_000)
		abortUnpersistedDelegateOutcome(t, outcome)
		log, err := jobstore.ReadEvents(filepath.Join(jobsDir(fixture.stateDir, fixture.childID), "jobs.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		if i := indexWatchEvent(log, jobstore.EventWatchSendDelivered); i < 0 || log[i].WatchSend.EndNotice || log[i].WatchSend.ReceiverSessionID != root.ID() {
			t.Fatal("observer did not receive the delegate's frame")
		}
		assertSingleRecoveryNudge(t, fixture.adapter)
	})

	t.Run("a reportless notification cannot return cleanly without one bounded recovery nudge", func(t *testing.T) {
		fixture := newColdDelegateFixture(t, "")
		var root *Session
		nudgeUpdate := make(chan bool, 1)
		fixture.adapter.setSteps([]func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				sub := root.subagents.get(fixture.childID)
				updateSessionTestConfig(sub.sess, func(cfg *testConfig) {
					cfg.subagentNudgeSelected = func(updated bool) { nudgeUpdate <- updated }
				})
				sub.sess.enqueueJobNotification(delivery.JobNotification{Kind: delivery.JobNotificationKindWatch, JobID: "watch-test", Status: delivery.JobNotificationEventWatch})
				return agenttest.CommunicateResponse(false, "work before notification")
			},
			func(llm.Request) llm.Response {
				return quietYieldResponse("dead-wait", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
			},
			notReportingYet, notReportingYet, notReportingYet, notReportingYet,
			func(llm.Request) llm.Response { return agenttest.FinalResponse("recovered") },
		})
		root = restoreSupervisionRoot(t, fixture, nil)
		outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "inspect", 60_000)
		abortUnpersistedDelegateOutcome(t, outcome)
		assertSingleRecoveryNudge(t, fixture.adapter)
		select {
		case updated := <-nudgeUpdate:
			if !updated {
				t.Fatal("the reminder ignored the non-terminal update across the notification turn")
			}
		default:
			t.Fatal("the recovery nudge selected no reminder")
		}
	})

	t.Run("goal-controlled cap cannot return cleanly without one bounded recovery nudge", func(t *testing.T) {
		fixture := newColdDelegateFixtureConfigured(t, "", func(descriptor *delegatestore.Descriptor) {
			descriptor.Config.MaxToolRoundsPerInput = goal.GoalTurnMaxRounds
		})
		enteredFinalBare := make(chan struct{})
		releaseFinalBare := make(chan struct{})
		bare := func(llm.Request) llm.Response {
			return llm.Response{Message: llm.Assistant("bare before continuation")}
		}
		fixture.adapter.setSteps([]func(llm.Request) llm.Response{
			bare, bare, bare,
			func(llm.Request) llm.Response {
				close(enteredFinalBare)
				<-releaseFinalBare
				return bare(llm.Request{})
			},
		})
		for range goal.GoalTurnMaxRounds {
			fixture.adapter.appendSteps(func(llm.Request) llm.Response {
				return agenttest.CommunicateResponse(false, "goal partial")
			})
		}
		fixture.adapter.appendSteps(func(llm.Request) llm.Response { return agenttest.FinalResponse("recovered") })
		root := restoreSupervisionRoot(t, fixture, nil)
		snapshots := make(chan delegateCompletionSnapshot, 1)
		root.cfg.testOnly.subagentBeforeSettlement = captureStableCompletionSnapshot(snapshots)
		started := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "continue goal", 0)
		if started.result.Err != nil {
			t.Fatalf("start goal-cap run: %v", started.result.Err)
		}
		<-enteredFinalBare
		steered := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "continue through goal-controlled cap", 0)
		if steered.result.Err != nil || steered.result.Action != "steered" {
			t.Fatalf("steer goal-cap run = %#v", steered.result)
		}
		close(releaseFinalBare)
		waitForStableSupervisionRun(t, root, fixture.childID)
		if snapshot := <-snapshots; !snapshot.terminalSeen {
			t.Fatalf("goal-cap recovery evidence = %#v, want terminal after bounded nudge", snapshot)
		}
		assertSingleRecoveryNudge(t, fixture.adapter)
	})

	t.Run("blocked hook continuation cannot return cleanly without one bounded recovery nudge", func(t *testing.T) {
		fixture := newColdDelegateFixture(t, "")
		bare := func(llm.Request) llm.Response {
			return llm.Response{Message: llm.Assistant("hook continuation without report")}
		}
		fixture.adapter.setSteps([]func(llm.Request) llm.Response{
			func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
			func(llm.Request) llm.Response {
				return quietYieldResponse("attention-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
			},
			bare, bare, bare, bare,
			func(llm.Request) llm.Response { return agenttest.FinalResponse("recovered after hook") },
		})
		root := restoreSupervisionRoot(t, fixture, nil)
		sub := warmStableSupervisionDelegate(t, root, fixture)
		sub.sess.hookRunner = stableSupervisionStopHook(`{"decision":"block","reason":"address hook feedback"}`)
		armStableSupervisionAttention(t, sub, "attention:blocked-hook", "run blocked hook")
		waitForStableSupervisionRun(t, root, fixture.childID)
		assertSingleRecoveryNudge(t, fixture.adapter)
	})

	t.Run("unblocked hook model context cannot return cleanly without one bounded recovery nudge", func(t *testing.T) {
		fixture := newColdDelegateFixture(t, "")
		fixture.adapter.setSteps([]func(llm.Request) llm.Response{
			func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
			func(llm.Request) llm.Response {
				return quietYieldResponse("attention-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
			},
			func(llm.Request) llm.Response { return agenttest.FinalResponse("recovered after context") },
		})
		root := restoreSupervisionRoot(t, fixture, nil)
		sub := warmStableSupervisionDelegate(t, root, fixture)
		sub.sess.hookRunner = stableSupervisionStopHook(`{"hookSpecificOutput":{"additionalContext":"hook model context"}}`)
		armStableSupervisionAttention(t, sub, "attention:hook-context", "run context hook")
		waitForStableSupervisionRun(t, root, fixture.childID)
		assertSingleRecoveryNudge(t, fixture.adapter)
		requests := fixture.adapter.Requests()
		if !requestMessagesContainText(requests[len(requests)-1].Messages, "hook model context") {
			t.Fatalf("recovery request omitted unblocked hook context: %#v", requests[len(requests)-1].Messages)
		}
	})

	t.Run("post-drain owner steering cannot return cleanly without one bounded recovery nudge", func(t *testing.T) {
		fixture := newColdDelegateFixture(t, "")
		var root *Session
		fixture.adapter.setSteps([]func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				sub := root.subagents.get(fixture.childID)
				sub.sess.enqueueJobNotification(delivery.JobNotification{Kind: delivery.JobNotificationKindWatch, JobID: "post-drain", Status: delivery.JobNotificationEventWatch})
				return agenttest.CommunicateResponse(false, "handoff")
			},
			func(llm.Request) llm.Response {
				return quietYieldResponse("dead-wait", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
			},
			notReportingYet, notReportingYet, notReportingYet, notReportingYet,
			func(llm.Request) llm.Response { return agenttest.FinalResponse("recovered") },
			func(llm.Request) llm.Response { return agenttest.FinalResponse("steering handled") },
		})
		root = restoreSupervisionRoot(t, fixture, nil)
		steered := false
		root.cfg.testOnly.subagentBeforeSettlement = func(sub *subagent) {
			if steered {
				return
			}
			steered = true
			plans, err := root.delegateController.Steer(context.Background(), rootDelegateActor(root.delegateRootSessionID), fixture.delegateID, "post-drain steering")
			if err != nil {
				t.Errorf("post-drain Steer: %v", err)
				return
			}
			if err := sub.sess.executeDelegateMutationPlans(plans); err != nil {
				t.Errorf("execute post-drain steering: %v", err)
			}
		}
		outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "inspect", 60_000)
		abortUnpersistedDelegateOutcome(t, outcome)
		assertSingleRecoveryNudge(t, fixture.adapter)
		requests := fixture.adapter.Requests()
		if !requestMessagesContainText(requests[len(requests)-1].Messages, "post-drain steering") {
			t.Fatalf("post-drain continuation omitted owner steering: %#v", requests[len(requests)-1].Messages)
		}
	})
}

// Unlike the before-announcement control, this holds generation 1 after its
// inline result has reached the waiter. The caller acknowledges that exact
// result before arming attention, while only the controller finalizing claim
// still fences generation 2. A passing run is a control, not a reproduction of
// the intermittent original blocked/context hook failures.
func TestDelegateResourceSupervision_PostAcknowledgementAttentionBeforeRelease(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, attentionID, hookOutput string
		bareContinuations             int
		wantRequests                  int
	}{
		{"blocked_hook", "attention:postack-blocked-hook", `{"decision":"block","reason":"address hook feedback"}`, 4, 7},
		{"unblocked_hook_context", "attention:postack-hook-context", `{"hookSpecificOutput":{"additionalContext":"hook model context"}}`, 0, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newColdDelegateFixture(t, "")
			fixture.adapter.setSteps([]func(llm.Request) llm.Response{
				func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
				func(llm.Request) llm.Response {
					return quietYieldResponse("attention-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
				},
			})
			for range tc.bareContinuations {
				fixture.adapter.appendSteps(func(llm.Request) llm.Response {
					return llm.Response{Message: llm.Assistant("hook continuation without report")}
				})
			}
			fixture.adapter.appendSteps(func(llm.Request) llm.Response { return agenttest.FinalResponse("recovered after hook") })
			root := restoreSupervisionRoot(t, fixture, nil)
			entered := make(chan delegateLease, 1)
			release := make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			// Registered after root.Close, so every failure releases the barrier
			// before cleanup tries to join the real runner.
			t.Cleanup(unblock)
			defer unblock()
			root.cfg.testOnly.subagentBeforeGenerationReleased = func(_ *subagent, lease delegateLease) {
				if lease.generation == 1 {
					entered <- lease
					<-release
				}
			}
			sub := warmStableSupervisionDelegate(t, root, fixture)
			var warmLease delegateLease
			select {
			case warmLease = <-entered:
			case <-time.After(30 * time.Second):
				t.Fatal("warm announcement never reached the pre-release barrier")
			}
			if warmLease != (delegateLease{delegateID: fixture.delegateID, generation: 1}) {
				t.Fatalf("warm barrier lease = %#v, want exact generation 1", warmLease)
			}
			warmFinish := latestDelegateControllerRunFinished(t, root.delegateController, fixture.delegateID)
			events, err := root.delegateController.store.Load()
			if err != nil {
				t.Fatalf("load warm acknowledgement: %v", err)
			}
			acknowledged := false
			for _, event := range events {
				if event.DelegateID == fixture.delegateID && event.DeliveryAcknowledged != nil && event.DeliveryAcknowledged.DeliveryID == warmFinish.DeliveryID {
					acknowledged = true
				}
			}
			if warmFinish.Generation != warmLease.generation || warmFinish.DeliveryID == "" || !acknowledged {
				t.Fatalf("warm exact delivery not durably acknowledged before attention: finish=%#v acknowledged=%t", warmFinish, acknowledged)
			}
			c := root.delegateController
			assertWarmFence := func() {
				t.Helper()
				c.mu.Lock()
				aggregate, live := c.durable[fixture.delegateID], c.live[fixture.delegateID]
				retained := live != nil && live.finalizing.Matches(warmLease, sub.sess)
				closedRun := aggregate != nil && aggregate.Generation == warmLease.generation && !aggregate.CurrentRunOpen && len(aggregate.PendingDeliveries) == 0
				c.mu.Unlock()
				sub.mu.Lock()
				childIdle := !sub.running && !sub.driving && !sub.finalizing
				warmDoneOpen := sub.done != nil && !supervision.ChannelClosed(sub.done)
				sub.mu.Unlock()
				if !retained || !closedRun || !childIdle || !warmDoneOpen {
					t.Fatalf("post-ack fence = retained:%t closedRun:%t childIdle:%t warmDoneOpen:%t", retained, closedRun, childIdle, warmDoneOpen)
				}
			}
			assertWarmFence()
			sub.sess.hookRunner = stableSupervisionStopHook(tc.hookOutput)
			armStableSupervisionAttention(t, sub, tc.attentionID, "postack-attention-sentinel")
			if !root.driveDelegateAttention(sub) {
				t.Fatal("real post-ack drive did not handle pending attention")
			}
			assertWarmFence()
			// The store row is the authority: the accepted trigger waits
			// unheld in the queue while the warm generation holds the run open.
			rows := pendingAttentionRowsForTest(t, c, fixture.delegateID)
			if len(rows) != 1 || rows[0].AttentionID != tc.attentionID || rows[0].HeldThrough != 0 {
				t.Fatalf("held generation attention rows = %#v, want the unheld trigger", rows)
			}
			unblock()
			waitForStableSupervisionRun(t, root, fixture.childID)
			assertSingleRecoveryNudge(t, fixture.adapter)
			finished := latestDelegateControllerRunFinished(t, c, fixture.delegateID)
			if finished.Generation != 2 || finished.Disposition != delegatestore.DispositionReported || finished.DeliveryID == "" {
				t.Fatalf("post-ack attention finish = %#v, want reported generation 2", finished)
			}
			rows = pendingAttentionRowsForTest(t, c, fixture.delegateID)
			if len(rows) != 0 {
				t.Fatalf("post-ack pending attention = %#v, want the presented trigger consumed", rows)
			}
			requests := fixture.adapter.Requests()
			if len(requests) != tc.wantRequests || !requestMessagesContainText(requests[1].Messages, "postack-attention-sentinel") {
				t.Fatalf("post-ack provider requests = %#v, want %d including exact attention payload", requests, tc.wantRequests)
			}
			if tc.name == "unblocked_hook_context" && !requestMessagesContainText(requests[len(requests)-1].Messages, "hook model context") {
				t.Fatalf("recovery request omitted unblocked hook context: %#v", requests[len(requests)-1].Messages)
			}
		})
	}
}

func TestDelegateResourceSupervision_AutoNudgeOccursOnceForEligibleBuiltin(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.EmptyResponse() },
		func(llm.Request) llm.Response { return agenttest.EmptyResponse() },
		func(llm.Request) llm.Response { return agenttest.EmptyResponse() },
		func(llm.Request) llm.Response { return agenttest.EmptyResponse() },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("recovered after the one nudge") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "inspect", 60_000)
	abortUnpersistedDelegateOutcome(t, outcome)
	if outcome.result.Err != nil || outcome.result.Status != jobstore.StatusCompleted || !strings.Contains(outcome.result.Output, "recovered after the one nudge") {
		t.Fatalf("nudged stable delegate = %#v", outcome.result)
	}
	if got := supervisionRequestCount(fixture.adapter); got != 5 {
		t.Fatalf("provider requests = %d, want four empty attempts plus one nudge", got)
	}
}

func TestDelegateResourceSupervision_AutoNudgeSuppressedByCancellationAndExhaustion(t *testing.T) {
	// The stop is recorded during the last empty attempt and the run's context
	// is still live, so the run ends owing a report with an error that would
	// otherwise earn a nudge.
	t.Run("cancellation", func(t *testing.T) {
		fixture := newColdDelegateFixture(t, "")
		var root *Session
		fixture.adapter.setSteps([]func(llm.Request) llm.Response{
			func(llm.Request) llm.Response { return agenttest.EmptyResponse() },
			func(llm.Request) llm.Response { return agenttest.EmptyResponse() },
			func(llm.Request) llm.Response { return agenttest.EmptyResponse() },
			func(llm.Request) llm.Response {
				sub := root.subagents.get(fixture.childID)
				sub.mu.Lock()
				sub.cancelRequested = true
				sub.mu.Unlock()
				return agenttest.EmptyResponse()
			},
			func(llm.Request) llm.Response { return agenttest.FinalResponse("nudged after the stop") },
		})
		root = restoreSupervisionRoot(t, fixture, nil)
		started := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "start", 0)
		if started.result.Err != nil {
			t.Fatalf("start stable delegate: %v", started.result.Err)
		}
		waitForStableSupervisionRun(t, root, fixture.childID)
		if got := supervisionRequestCount(fixture.adapter); got != 4 {
			t.Fatalf("cancelled provider requests = %d, want the four empty attempts and no nudge", got)
		}
	})

	t.Run("exhaustion", func(t *testing.T) {
		fixture := newColdDelegateFixtureConfigured(t, "", func(descriptor *delegatestore.Descriptor) {
			descriptor.Config.MaxToolRoundsPerInput = 1
		})
		fixture.adapter.setSteps([]func(llm.Request) llm.Response{
			func(llm.Request) llm.Response { return agenttest.CommunicateResponse(false, "continue") },
		})
		root := restoreSupervisionRoot(t, fixture, nil)
		outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "exhaust", 60_000)
		abortUnpersistedDelegateOutcome(t, outcome)
		if outcome.result.Err != nil || outcome.result.Status != jobstore.StatusExhausted {
			t.Fatalf("exhausted stable delegate = %#v", outcome.result)
		}
		if got := supervisionRequestCount(fixture.adapter); got != 1 {
			t.Fatalf("exhausted provider requests = %d, want no nudge", got)
		}
	})
}

func TestDelegateResourceSupervision_FatalFailureBeatsPendingSteer(t *testing.T) {
	fatalErr := llm.ErrorFromHTTPStatus("openai", 403, "fatal turn", nil, nil)
	entered := make(chan struct{})
	release := make(chan struct{})
	adapter := newFakeErrAdapter("openai", []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			close(entered)
			<-release
			return llm.Response{}, fatalErr
		},
		func(llm.Request) (llm.Response, error) {
			return agenttest.FinalResponse("unexpected continuation after fatal failure"), nil
		},
	})
	fixture := newColdDelegateFixture(t, "")
	client := llm.NewClient()
	client.Register(adapter)
	fixture.client = client
	root := restoreSupervisionRoot(t, fixture, nil)
	started := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "start", 0)
	if started.result.Err != nil {
		t.Fatalf("start stable delegate: %v", started.result.Err)
	}
	<-entered
	child := root.subagents.get(fixture.childID)
	if child == nil || child.sess == nil {
		t.Fatalf("stable child %q was not tracked", fixture.childID)
	}
	phaseBeforeFinish := make(chan delegatestore.Phase, 1)
	updateSessionTestConfig(child.sess, func(cfg *testConfig) {
		cfg.subagentAfterFinalStatePublish = func(got *subagent) {
			got.sess.delegateController.mu.Lock()
			aggregate := got.sess.delegateController.durable[fixture.delegateID]
			phase := aggregate.Phase
			got.sess.delegateController.mu.Unlock()
			phaseBeforeFinish <- phase
		}
	})
	steered := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "accepted before fatal failure", 0)
	if steered.result.Err != nil || steered.result.Action != "steered" {
		t.Fatalf("steer stable delegate = %#v", steered.result)
	}
	close(release)
	waitForStableSupervisionRun(t, root, fixture.childID)
	if got := len(adapter.Requests()); got != 1 {
		t.Fatalf("provider requests after fatal failure = %d, want no steering continuation", got)
	}
	if got := <-phaseBeforeFinish; got != delegatestore.PhaseRunning {
		t.Fatalf("fatal generation phase before atomic finish = %s, want running without a prepared-only state", got)
	}
	assertStableSupervisionOutcome(t, root, fixture.delegateID, delegatestore.OutcomeFailed)
}

func TestDelegateResourceSupervision_ExhaustionBeatsPendingSteer(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	fixture := newColdDelegateFixtureConfigured(t, "", func(descriptor *delegatestore.Descriptor) {
		descriptor.Config.MaxToolRoundsPerInput = 1
	})
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			close(entered)
			<-release
			return agenttest.CommunicateResponse(false, "exhaust this activation")
		},
		func(llm.Request) llm.Response {
			return agenttest.FinalResponse("unexpected continuation after exhaustion")
		},
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	started := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "start", 0)
	if started.result.Err != nil {
		t.Fatalf("start stable delegate: %v", started.result.Err)
	}
	<-entered
	steered := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "accepted before exhaustion", 0)
	if steered.result.Err != nil || steered.result.Action != "steered" {
		t.Fatalf("steer stable delegate = %#v", steered.result)
	}
	close(release)
	waitForStableSupervisionRun(t, root, fixture.childID)
	if got := supervisionRequestCount(fixture.adapter); got != 1 {
		t.Fatalf("provider requests after exhaustion = %d, want no steering continuation", got)
	}
	assertStableSupervisionOutcome(t, root, fixture.delegateID, delegatestore.OutcomeExhausted)
}

func TestDelegateResourceSupervision_CancellationBeatsPendingSteer(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	continued := make(chan struct{})
	var continuedOnce sync.Once
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{func(llm.Request) llm.Response {
		close(entered)
		<-release
		return agenttest.FinalResponse("cancelled result")
	}})
	root := restoreSupervisionRoot(t, fixture, nil)
	root.cfg.testOnly.subagentRunIteration = func(_ *subagent, iteration int) {
		if iteration > 1 {
			continuedOnce.Do(func() { close(continued) })
		}
	}
	started := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "start", 0)
	if started.result.Err != nil {
		t.Fatalf("start stable delegate: %v", started.result.Err)
	}
	<-entered
	steered := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "accepted before cancellation", 0)
	if steered.result.Err != nil || steered.result.Action != "steered" {
		t.Fatalf("steer stable delegate = %#v", steered.result)
	}
	sub := root.subagents.get(fixture.childID)
	if sub == nil {
		t.Fatal("stable child was not tracked")
	}
	sub.mu.Lock()
	sub.cancelRequested = true
	cancel := sub.cancel
	done := sub.done
	sub.mu.Unlock()
	if cancel == nil || done == nil {
		t.Fatal("stable child has no cancellable generation")
	}
	cancel()
	close(release)
	select {
	case <-done:
	case <-continued:
		root.delegateController.mu.Lock()
		root.delegateController.live[fixture.delegateID].pendingSteers = nil
		root.delegateController.mu.Unlock()
		<-done
		t.Fatal("cancelled generation entered a steering continuation")
	}
	if got := supervisionRequestCount(fixture.adapter); got != 1 {
		t.Fatalf("provider requests after cancellation = %d, want no steering continuation", got)
	}
	assertStableSupervisionOutcome(t, root, fixture.delegateID, delegatestore.OutcomeCancelled)
}

func assertStableSupervisionOutcome(t *testing.T, root *Session, delegateID string, want delegatestore.OutcomeStatus) {
	t.Helper()
	root.delegateController.mu.Lock()
	aggregate := root.delegateController.durable[delegateID]
	root.delegateController.mu.Unlock()
	if aggregate == nil || aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != want {
		t.Fatalf("stable delegate outcome = %#v, want %s", aggregate, want)
	}
}

func TestDelegateResourceSupervision_PendingSteerPrecedesAutoNudge(t *testing.T) {
	enteredFinalEmpty := make(chan struct{})
	releaseFinalEmpty := make(chan struct{})
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.EmptyResponse() },
		func(llm.Request) llm.Response { return agenttest.EmptyResponse() },
		func(llm.Request) llm.Response { return agenttest.EmptyResponse() },
		func(llm.Request) llm.Response {
			close(enteredFinalEmpty)
			<-releaseFinalEmpty
			return agenttest.EmptyResponse()
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("continued after steering") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	started := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "start", 0)
	if started.result.Err != nil {
		t.Fatalf("start stable delegate: %v", started.result.Err)
	}
	<-enteredFinalEmpty
	steered := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "priority steering", 0)
	if steered.result.Err != nil || steered.result.Action != "steered" {
		t.Fatalf("steer stable delegate = %#v", steered.result)
	}
	close(releaseFinalEmpty)
	waitForStableSupervisionRun(t, root, fixture.childID)
	requests := fixture.adapter.Requests()
	if len(requests) != 5 {
		t.Fatalf("provider requests = %d, want four empty attempts plus steering continuation", len(requests))
	}
	if requestMessagesContainText(requests[4].Messages, communicateNudge("communicate")) {
		t.Fatalf("pending steer was delayed behind auto-nudge: %#v", requests[4].Messages)
	}
	if !requestMessagesContainText(requests[4].Messages, "priority steering") {
		t.Fatalf("steering continuation omitted accepted steer: %#v", requests[4].Messages)
	}
}

func TestDelegateResourceSupervision_LateOrdinarySteerPreservesOwnedWorkForContinuation(t *testing.T) {
	enteredInitialRequest := make(chan struct{})
	releaseInitialRequest := make(chan struct{})
	ownedWorkStopped := make(chan struct{}, 1)
	stoppedBeforeContinuation := make(chan bool, 1)
	releaseContinuation := make(chan struct{})
	lateSteer := make(chan sendMessageResult, 1)
	var child *subagent
	var ownedShell *job.Run
	bare := func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("bare text without communicate")}
	}
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			close(enteredInitialRequest)
			<-releaseInitialRequest
			return bare(llm.Request{})
		},
		bare,
		bare,
		bare,
		bare,
		bare,
		bare,
		bare,
		func(llm.Request) llm.Response {
			select {
			case <-ownedWorkStopped:
				stoppedBeforeContinuation <- true
			default:
				stoppedBeforeContinuation <- false
			}
			<-releaseContinuation
			return agenttest.FinalResponse("continued after late nudge steering")
		},
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	started := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "start", 0)
	if started.result.Err != nil {
		t.Fatalf("start stable delegate: %v", started.result.Err)
	}
	<-enteredInitialRequest
	child = root.subagents.get(fixture.childID)
	if child == nil || child.sess == nil || child.sess.jobManager == nil {
		t.Fatalf("stable child %q has no managed-work runtime", fixture.childID)
	}
	ownedShell = job.NewRun(&jobstore.JobRecord{
		JobID:          "job_late_nudge_owned_shell",
		Type:           jobstore.JobShell,
		Status:         jobstore.StatusRunning,
		OwnerSessionID: child.sess.ID(),
	}, nil, nil)
	ownedShell.Signal = func() {
		ownedWorkStopped <- struct{}{}
		ownedShell.CloseDone()
	}
	ownedShell.DurableStarted = true
	child.sess.jobManager.mu.Lock()
	child.sess.jobManager.runs.Put(ownedShell)
	child.sess.jobManager.mu.Unlock()
	t.Cleanup(func() {
		child.sess.jobManager.mu.Lock()
		child.sess.jobManager.runs.Remove(ownedShell.Rec.JobID)
		child.sess.jobManager.mu.Unlock()
		ownedShell.CloseDone()
	})
	var steerOnce sync.Once
	updateSessionTestConfig(child.sess, func(cfg *testConfig) {
		cfg.subagentBeforeSettlement = func(*subagent) {
			steerOnce.Do(func() {
				lateSteer <- (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "late steering at ordinary settlement", 0).result
			})
		}
	})
	close(releaseInitialRequest)
	child.mu.Lock()
	done := child.done
	child.mu.Unlock()
	if steered := <-lateSteer; steered.Err != nil || steered.Action != "steered" {
		t.Fatalf("late ordinary steer = %#v", steered)
	}
	var stopped bool
	select {
	case stopped = <-stoppedBeforeContinuation:
		child.sess.jobManager.mu.Lock()
		child.sess.jobManager.runs.Remove(ownedShell.Rec.JobID)
		child.sess.jobManager.mu.Unlock()
		ownedShell.CloseDone()
		close(releaseContinuation)
		<-done
	case <-done:
		close(releaseContinuation)
		t.Fatal("ordinary missing-terminal path settled without honoring late steering")
	}
	if stopped {
		t.Fatal("ordinary missing-terminal path stopped owned work before honoring late steering")
	}
	requests := fixture.adapter.Requests()
	if len(requests) != 9 || !requestMessagesContainText(requests[8].Messages, "late steering at ordinary settlement") {
		t.Fatalf("late nudge continuation requests = %d, final history %#v", len(requests), requests[len(requests)-1].Messages)
	}
}

func TestDelegateResourceSupervision_LateCancellationBeatsSettlementSteer(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	continued := make(chan struct{})
	lateCancel := make(chan sendMessageResult, 1)
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			close(entered)
			<-release
			return agenttest.FinalResponse("result before late cancellation")
		},
		func(llm.Request) llm.Response {
			return agenttest.FinalResponse("unexpected continuation after late cancellation")
		},
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	started := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "start", 0)
	if started.result.Err != nil {
		t.Fatalf("start stable delegate: %v", started.result.Err)
	}
	<-entered
	child := root.subagents.get(fixture.childID)
	if child == nil || child.sess == nil {
		t.Fatalf("stable child %q was not tracked", fixture.childID)
	}
	var cancelOnce sync.Once
	updateSessionTestConfig(child.sess, func(cfg *testConfig) {
		cfg.subagentRunIteration = func(_ *subagent, iteration int) {
			if iteration > 1 {
				select {
				case <-continued:
				default:
					close(continued)
				}
			}
		}
		cfg.subagentBeforeSettlement = func(got *subagent) {
			cancelOnce.Do(func() {
				lateCancel <- (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "steer admitted at cancellation boundary", 0).result
				got.mu.Lock()
				got.cancelRequested = true
				cancel := got.cancel
				got.mu.Unlock()
				if cancel != nil {
					cancel()
				}
			})
		}
	})
	close(release)
	waitForStableSupervisionRun(t, root, fixture.childID)
	if steered := <-lateCancel; steered.Err != nil || steered.Action != "steered" {
		t.Fatalf("late cancellation steer = %#v", steered)
	}
	select {
	case <-continued:
		t.Fatal("cancellation admitted at the settlement boundary entered a steering continuation")
	default:
	}
	assertStableSupervisionOutcome(t, root, fixture.delegateID, delegatestore.OutcomeCancelled)
}

// A running delegate's update joins its own delivery queue behind whatever is
// already there. Only the head is planned, and its plan is the update's.
func TestDelegateControllerPostUpdateQueuesInDeliveryOrder(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, "dlg_target", "")
	actor := delegateActor{lease: &delegateLease{delegateID: "dlg_target", generation: 1}}

	first, firstPlans, err := c.PostUpdate(actor, "first question", delegateCause{})
	if err != nil {
		t.Fatalf("PostUpdate first: %v", err)
	}
	if !strings.HasPrefix(first, "dlg_target/update/") || len(firstPlans.deliveries) != 1 ||
		firstPlans.deliveries[0].deliveryID != first || firstPlans.deliveries[0].packet.Kind != delegatestore.PacketUpdate {
		t.Fatalf("first update %q planned %#v, want its own head plan", first, firstPlans.deliveries)
	}
	second, secondPlans, err := c.PostUpdate(actor, "second question", delegateCause{})
	if err != nil {
		t.Fatalf("PostUpdate second: %v", err)
	}
	if len(secondPlans.deliveries) != 0 {
		t.Fatalf("second update planned behind the first: %#v", secondPlans.deliveries)
	}
	pending := delegateAggregateSnapshot(t, c, "dlg_target").PendingDeliveries
	if len(pending) != 2 || pending[0].DeliveryID != first || pending[1].DeliveryID != second {
		t.Fatalf("pending deliveries = %#v, want both updates in the order posted", pending)
	}
}

// An update's cause is registered by the controller while it queues the
// delivery, not by its caller afterwards. Registration follows the queue
// rather than the delivery plan, so an update queued behind an undelivered
// head is covered too, and an update the controller refused leaves no cause
// behind. Anything else leaves a window in which the delivery is pending and
// acknowledgeable while its cause does not exist yet.
func TestDelegateControllerPostUpdateRegistersTheCauseItQueues(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, "dlg_target", "")
	actor := delegateActor{lease: &delegateLease{delegateID: "dlg_target", generation: 1}}
	causes := &c.attentionCauses
	lineage := provenance.WithWatch(nil, "watch_1", "gen_1", "watch/delivery/1", "parent-session", "")
	cause := delegateCause{sessionID: "child-session", lineage: lineage}

	first, _, err := c.PostUpdate(actor, "first question", cause)
	if err != nil {
		t.Fatalf("PostUpdate first: %v", err)
	}
	firstCause := causes.Union([]string{delegateAttentionID(first)})
	if firstCause == nil {
		t.Fatalf("the head update %q returned without its cause registered", first)
	}
	if got := provenance.MessagesFrom(firstCause, "child-session"); got != 1 {
		t.Fatalf("the head update's cause holds %d of the child's messages, want its own", got)
	}
	if got := provenance.SelfInfluenceDepth(firstCause, "watch_1", "gen_1", func(string) bool { return true }); got != 1 {
		t.Fatalf("the head update's cause holds depth %d for the watch that produced it, want 1", got)
	}

	second, secondPlans, err := c.PostUpdate(actor, "second question", cause)
	if err != nil {
		t.Fatalf("PostUpdate second: %v", err)
	}
	if len(secondPlans.deliveries) != 0 {
		t.Fatalf("second update planned behind the first: %#v", secondPlans.deliveries)
	}
	if causes.Union([]string{delegateAttentionID(second)}) == nil {
		t.Fatalf("second update %q queued with no plan and no cause, want its cause registered by the queue", second)
	}
}

// An update posted through the controller and planned at the head never takes
// the generation's inline waiter. The caller waiting in delegate_send wants
// the report, which carries the update ahead of itself.
func TestDelegateControllerPostedUpdateHeadLeavesTheInlineWaiter(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	lease, waiter := startDelegateDeliveryGeneration(t, c, "dlg_target", true)
	if err := c.AttachRuntime(lease, &Session{}); err != nil {
		t.Fatalf("AttachRuntime: %v", err)
	}
	if _, err := c.AdmitStartInput(lease, func() error { return nil }); err != nil {
		t.Fatalf("AdmitStartInput: %v", err)
	}
	_, plans, err := c.PostUpdate(delegateActor{lease: &lease}, "which table?", delegateCause{})
	if err != nil {
		t.Fatalf("PostUpdate: %v", err)
	}
	if len(plans.deliveries) != 1 || plans.deliveries[0].waiter != nil {
		t.Fatalf("update plans = %#v, want one head plan without the waiter", plans.deliveries)
	}
	c.mu.Lock()
	kept := c.live["dlg_target"].waiters[lease.generation]
	c.mu.Unlock()
	if kept != waiter {
		t.Fatalf("generation waiter = %p, want the registered %p still waiting for the report", kept, waiter)
	}
}

// A refused update is never queued: the root has no parent, a stale run cannot
// speak, a stopping or settling delegate's route is closed, a generation whose
// terminal communicate is latched has said its last, and a blank message says
// nothing.
func TestDelegateControllerPostUpdateRefusals(t *testing.T) {
	t.Parallel()
	running := delegateLease{delegateID: "dlg_target", generation: 1}
	for _, tc := range []struct {
		name    string
		message string
		actor   func(t *testing.T, c *delegateTreeController) delegateActor
		want    error
	}{
		{"root has no parent", "which table?", func(*testing.T, *delegateTreeController) delegateActor {
			return rootDelegateActor("root-session")
		}, errDelegateNotControllable},
		{"stale run", "which table?", func(*testing.T, *delegateTreeController) delegateActor {
			return delegateActor{lease: &delegateLease{delegateID: "dlg_target", generation: 2}}
		}, errDelegateStaleLease},
		{"stopping", "which table?", func(t *testing.T, c *delegateTreeController) delegateActor {
			if _, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target"); err != nil {
				t.Fatalf("StopSubtree: %v", err)
			}
			return delegateActor{lease: &running}
		}, errDelegateTargetBusy},
		{"settling", "which table?", func(t *testing.T, c *delegateTreeController) delegateActor {
			if _, _, err := c.BeginRunFinalization(running, delegateSettlementOrdinary, nil); err != nil {
				t.Fatalf("BeginRunFinalization: %v", err)
			}
			return delegateActor{lease: &running}
		}, errDelegateTargetBusy},
		{"blank message", "  \n", func(*testing.T, *delegateTreeController) delegateActor {
			return delegateActor{lease: &running}
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, _ := newDelegateControllerTestHarness(t, 1, 1)
			seedDelegateControllerRunning(t, c, "dlg_target", "")
			_, plans, err := c.PostUpdate(tc.actor(t, c), tc.message, delegateCause{})
			if err == nil || (tc.want != nil && !errors.Is(err, tc.want)) || len(plans.deliveries) != 0 {
				t.Fatalf("PostUpdate = plans %#v err %v, want %v", plans.deliveries, err, tc.want)
			}
			if pending := delegateAggregateSnapshot(t, c, "dlg_target").PendingDeliveries; len(pending) != 0 {
				t.Fatalf("refused update queued: %#v", pending)
			}
		})
	}
}

// A delegate's communicate(next="send_and_continue") is an update its parent receives.
// It stays in the delegate's own transcript, lands in an idle root's
// transcript as delegate attention with the update frame, and wakes the root.
// The root's next notification turn presents it and consumes it, and the
// delegate's tool result says it was delivered. (Reworked from the dropped
// caller-route WIP test 6f67c3f327.)
func TestDelegateUpdateWakesAnIdleRoot(t *testing.T) {
	t.Parallel()
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			return agenttest.CommunicateResponse(false, "need the heading from you")
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("summary written") },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("noted") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	wakes := make(chan struct{}, 1)
	root.SetNotifyFunc(func() {
		select {
		case wakes <- struct{}{}:
		default:
		}
	})
	warmDelegateUnservedRoot(t, root, fixture)

	pending := rootPendingAttention(root)
	if len(pending) != 1 || !strings.HasPrefix(pending[0], delegateAttentionID(fixture.delegateID+"/update/")) {
		t.Fatalf("root attention = %v, want the delegate's update alone", pending)
	}
	frame := rootAttentionFold(t, root).Content[pending[0]].Text()
	for _, attr := range []string{`delegate_id="` + fixture.delegateID + `"`, `kind="update"`, ">need the heading from you</delegate-notification>"} {
		if !strings.Contains(frame, attr) {
			t.Fatalf("update frame %q lacks %q", frame, attr)
		}
	}
	select {
	case <-wakes:
	default:
		t.Fatal("the update did not wake the root")
	}
	requests := fixture.adapter.Requests()
	if len(requests) < 2 || !strings.Contains(lastToolResultText(requests[1].Messages), `"delivery":"delivered"`) {
		t.Fatalf("the delegate's communicate result does not say delivered")
	}
	var checkpoints []string
	for _, entry := range decodeTranscriptEntries(t, afero.NewOsFs(), transcriptPath(root.stateDir, fixture.childID)) {
		if entry.Turn.Kind == schema.TurnCommunicate && entry.Turn.Communicate != nil && !entry.Turn.Communicate.EndTurn {
			checkpoints = append(checkpoints, entry.Turn.Communicate.Message)
		}
	}
	if len(checkpoints) != 1 || checkpoints[0] != "need the heading from you" {
		t.Fatalf("delegate transcript updates = %#v, want the update recorded", checkpoints)
	}

	ctx := tripwireCtx(t)
	if _, err := root.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
		t.Fatalf("root notification turn: %v", err)
	}
	requests = fixture.adapter.Requests()
	if !requestContainsText(requests[len(requests)-1], "need the heading from you") {
		t.Fatal("the root's notification turn did not present the update")
	}
	if got := rootAttentionFold(t, root).Resolutions[pending[0]]; got != attentionfold.Consumed {
		t.Fatalf("update attention = %q, want consumed", got)
	}
}

// An update the journal refuses still succeeds as a communicate call: the
// message is already in the delegate's transcript. The result says it was not
// delivered and why, and nothing is queued for the parent.
func TestDelegateUpdateNotDeliveredStillSucceeds(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		refuse func(t *testing.T, c *delegateTreeController, lease delegateLease) delegateLease
	}{
		{"stopping delegate", func(t *testing.T, c *delegateTreeController, lease delegateLease) delegateLease {
			if _, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), lease.delegateID); err != nil {
				t.Fatalf("StopSubtree: %v", err)
			}
			return lease
		}},
		{"stale run", func(_ *testing.T, _ *delegateTreeController, lease delegateLease) delegateLease {
			return delegateLease{delegateID: lease.delegateID, generation: lease.generation + 1}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, _ := newDelegateControllerTestHarness(t, 1, 1)
			seedDelegateControllerRunning(t, c, "dlg_target", "")
			runtime := attachDelegateSteerRuntime(t, c, "dlg_target", afero.NewMemMapFs())
			runtime.profile = NewOpenAIProfile("gpt-5.2")
			runtime.delegateController = c
			runtime.owningDelegateID = "dlg_target"
			runtime.cfg.spawn.parentSessionID = "root-session"
			lease := tc.refuse(t, c, delegateLease{delegateID: "dlg_target", generation: 1})

			reg := toolpkg.NewRegistry()
			_ = registerCommunicateTool(reg, newToolDeps(runtime))
			ctx := context.WithValue(context.Background(), delegateRunLeaseContextKey{}, lease)
			// The refusal the controller gives this lease, which the result's
			// reason must explain.
			_, _, refusal := c.PostUpdate(delegateActor{lease: &lease}, "need the schema", delegateCause{})
			if refusal == nil {
				t.Fatal("the controller accepted an update it should refuse")
			}
			out, err := reg.Get("communicate").Exec(ctx, nil, map[string]any{"content": "need the schema", "next": "send_and_continue"})
			if err != nil {
				t.Fatalf("communicate: %v", err)
			}
			typed, isTyped := out.(toolpkg.StateResult)
			if !isTyped {
				t.Fatalf("communicate result = %#v, want typed state result", out)
			}
			var result map[string]any
			if err := json.Unmarshal([]byte(typed.Output), &result); err != nil {
				t.Fatalf("decode result %v: %v", typed.Output, err)
			}
			if result["accepted"] != true || result["delivery"] != "not_delivered" {
				t.Fatalf("result = %v, want accepted and not_delivered", result)
			}
			if want := notDeliveredUpdate(refusal).Reason; result["reason"] != want {
				t.Fatalf("reason = %v, want %q", result["reason"], want)
			}
			if pending := delegateAggregateSnapshot(t, c, "dlg_target").PendingDeliveries; len(pending) != 0 {
				t.Fatalf("refused update queued: %#v", pending)
			}
		})
	}
}

// A root mid-turn holds a delegate's update for its next model boundary: the
// request after the tool round presents it, and the turn that presented it
// consumes it, so it earns no wake of its own.
func TestDelegateUpdateReachesARunningRootAtItsNextModelBoundary(t *testing.T) {
	t.Parallel()
	adapter := newMessagingAdapter("WORKER-BRIEF")
	release, deferred := make(chan struct{}), make(chan struct{})
	var deferredOnce sync.Once
	var root *Session
	adapter.script("root",
		func(llm.Request) llm.Response {
			return delegateToolResponse("create", "WORKER-BRIEF: ask your parent which table holds the drain cursor.")
		},
		func(llm.Request) llm.Response {
			close(release)
			awaitSignal(t, deferred, "the update deferred behind the root's turn")
			return jobListResponse("list")
		},
		func(req llm.Request) llm.Response {
			if !requestContainsText(req, `kind="update"`) || !requestContainsText(req, "RUNNING_UPDATE") {
				t.Error("the root's next request does not present the update")
			}
			return agenttest.FinalResponse("root done")
		},
	)
	adapter.script("WORKER-BRIEF",
		func(llm.Request) llm.Response {
			awaitSignal(t, release, "the root's second request")
			return updateResponse("upd", "RUNNING_UPDATE: which table holds the drain cursor?")
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("worker done") },
	)
	root = newMessagingRoot(t, adapter, func(cfg *SessionConfig) {
		cfg.testOnly.delegateDeliveryClassified = func(s *Session, isDeferred bool) {
			if s == root && isDeferred {
				deferredOnce.Do(func() { close(deferred) })
			}
		}
	})
	ctx := tripwireCtx(t)
	if _, err := root.ProcessInput(ctx, "start", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	fold := rootAttentionFold(t, root)
	var updateID string
	for _, id := range fold.Order {
		if isDelegateUpdateAttentionID(id) {
			updateID = id
		}
	}
	if updateID == "" || fold.Resolutions[updateID] != attentionfold.Consumed {
		t.Fatalf("update attention %q = %q, want consumed by the turn that presented it", updateID, fold.Resolutions[updateID])
	}
}

// A delegate's earlier generation can finish while its parent is mid-turn,
// after the parent's last delivery flush: the parent holds that result for its
// next round. When the parent's very next tool call is a delegate_send with a
// positive wait to the same delegate, the new generation's result queues behind
// the held one, which waits on the parent's tool round, which waits on the new
// generation's result (#3906). The send answers as soon as the new generation
// finishes, with both results in order, and the held result is consumed by
// that reply rather than delivered again as a notification.
func TestDelegateSendWaitAnswersWhileAnEarlierResultIsDeferred(t *testing.T) {
	t.Parallel()
	adapter := newMessagingAdapter("Do the first part.")
	releaseFirstGeneration, firstDeferred := make(chan struct{}), make(chan struct{})
	var releaseOnce, deferredOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseFirstGeneration) }) }
	type deferredHeadEvidence struct {
		sendResult  string
		nextRequest string
	}
	evidence := make(chan deferredHeadEvidence, 1)
	var (
		mu         sync.Mutex
		delegateID string
		root       *Session
	)
	adapter.script("root",
		func(llm.Request) llm.Response { return delegateToolResponse("create", "Do the first part.") },
		func(req llm.Request) llm.Response {
			id := deferredHeadDelegateID.FindString(deferredHeadToolResults(req.Messages))
			if id == "" {
				t.Error("delegate creation result named no delegate")
				return agenttest.FinalResponse("missing delegate")
			}
			mu.Lock()
			delegateID = id
			mu.Unlock()
			return delegateSendResponse("send", id, "Do the second part.", 60_000)
		},
		func(req llm.Request) llm.Response {
			evidence <- deferredHeadEvidence{
				sendResult:  lastToolResultText(req.Messages),
				nextRequest: deferredHeadToolResults(req.Messages) + messagesText(req.Messages),
			}
			return agenttest.FinalResponse("Root done.")
		},
	)
	adapter.script("Do the first part.",
		func(llm.Request) llm.Response {
			awaitSignal(t, releaseFirstGeneration, "the first generation's release")
			return agenttest.ToolCallResponse(communicateCall("child_first", "FIRST_GENERATION_DONE"))
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("child_second", "SECOND_GENERATION_DONE"))
		},
	)
	root = newMessagingRoot(t, adapter, func(cfg *SessionConfig) {
		cfg.testOnly.delegateDeliveryClassified = func(s *Session, deferred bool) {
			if s == root && deferred {
				deferredOnce.Do(func() { close(firstDeferred) })
			}
		}
		// The send is past the parent's last flush here: finish the first
		// generation now and let the send go on only once the parent has deferred
		// that result, which is the interleaving CI hit by chance (#3906).
		cfg.testOnly.delegateSendBeforePositiveWaitAdmission = func() {
			release()
			select {
			case <-firstDeferred:
			case <-time.After(30 * time.Second):
			}
		}
	})
	// Cleanups run last-registered first: the blocked first generation is
	// let go before the session closes.
	t.Cleanup(release)
	ctx := tripwireCtx(t)
	if _, err := root.ProcessInput(ctx, "start", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	select {
	case <-firstDeferred:
	default:
		t.Fatal("the first generation's result was not deferred behind the parent's turn; the test did not force the interleaving")
	}
	var observed deferredHeadEvidence
	select {
	case observed = <-evidence:
	default:
		t.Fatal("the parent made no final response carrying the delegate_send reply")
	}
	sendResult := observed.sendResult
	first, second := strings.Index(sendResult, "FIRST_GENERATION_DONE"), strings.Index(sendResult, "SECOND_GENERATION_DONE")
	if first < 0 || second < first {
		t.Fatalf("delegate_send result = %q, want the held first result and then the second, in order", sendResult)
	}
	next := observed.nextRequest
	if n := strings.Count(next, "FIRST_GENERATION_DONE"); n != 1 {
		t.Fatalf("the parent's next request carries the first result %d times, want once (in the send's reply, never again as a notification):\n%s", n, next)
	}
	mu.Lock()
	id := delegateID
	mu.Unlock()
	if pending := delegateAggregateSnapshot(t, root.delegateController, id).PendingDeliveries; len(pending) != 0 {
		t.Fatalf("pending deliveries after the reply = %+v, want both acknowledged", pending)
	}
	// The reply's turn commits both deliveries to its one call, and the
	// transcript still folds, as restore needs it to.
	fold, err := attentionfold.Read(transcriptPath(root.delegateController.stateDir, root.ID()), root.ID())
	if err != nil {
		t.Fatalf("fold the root transcript: %v", err)
	}
	if fold.DeliveryCommits[delegatetree.DeliveryID(id, 1)] != "send" || fold.DeliveryCommits[delegatetree.DeliveryID(id, 2)] != "send" {
		t.Fatalf("delivery commits = %v, want both on the send call", fold.DeliveryCommits)
	}
}

// An update posted while the parent waits in delegate_send on that delegate
// rides the wait's reply, after the earlier result the parent was holding and
// before the new report, labelled as an update, and never arrives again as a
// notification. The delegate is told it was queued.
func TestDelegateSendWaitCarriesAnUpdateAheadOfTheReport(t *testing.T) {
	t.Parallel()
	adapter := newMessagingAdapter("WORKER-BRIEF")
	releaseFirst, firstDeferred := make(chan struct{}), make(chan struct{})
	var deferredOnce sync.Once
	sendReply, nextRequest, updateResult := make(chan string, 1), make(chan string, 1), make(chan string, 1)
	var (
		mu         sync.Mutex
		delegateID string
		root       *Session
	)
	adapter.script("root",
		func(llm.Request) llm.Response {
			return delegateToolResponse("create", "WORKER-BRIEF: answer when asked.")
		},
		func(req llm.Request) llm.Response {
			close(releaseFirst)
			awaitSignal(t, firstDeferred, "the first generation's report deferred behind the root's turn")
			id := deferredHeadDelegateID.FindString(deferredHeadToolResults(req.Messages))
			mu.Lock()
			delegateID = id
			mu.Unlock()
			return delegateSendResponse("send", id, "Find the drain cursor table.", 60_000)
		},
		func(req llm.Request) llm.Response {
			sendReply <- lastToolResultText(req.Messages)
			nextRequest <- deferredHeadToolResults(req.Messages) + messagesText(req.Messages)
			return agenttest.FinalResponse("root done")
		},
	)
	adapter.script("WORKER-BRIEF",
		func(llm.Request) llm.Response {
			awaitSignal(t, releaseFirst, "the root's second request")
			return agenttest.FinalResponse("GEN1_READY")
		},
		func(llm.Request) llm.Response {
			return updateResponse("upd", "UPDATE_ONE: which table holds the drain cursor?")
		},
		func(req llm.Request) llm.Response {
			updateResult <- lastToolResultText(req.Messages)
			return agenttest.FinalResponse("GEN2_REPORT")
		},
	)
	root = newMessagingRoot(t, adapter, func(cfg *SessionConfig) {
		cfg.testOnly.delegateDeliveryClassified = func(s *Session, isDeferred bool) {
			if s == root && isDeferred {
				deferredOnce.Do(func() { close(firstDeferred) })
			}
		}
	})
	ctx := tripwireCtx(t)
	if _, err := root.ProcessInput(ctx, "start", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	reply := <-sendReply
	first, update, report := strings.Index(reply, "GEN1_READY"), strings.Index(reply, "UPDATE_ONE"), strings.Index(reply, "GEN2_REPORT")
	if first < 0 || update < first || report < update || !strings.Contains(reply, "· update]") {
		t.Fatalf("delegate_send reply = %q, want the held report, then the update labelled as one, then the new report", reply)
	}
	if n := strings.Count(<-nextRequest, "UPDATE_ONE"); n != 1 {
		t.Fatalf("the root's next request carries the update %d times, want once, in the reply", n)
	}
	if got := <-updateResult; !strings.Contains(got, `"delivery":"queued"`) {
		t.Fatalf("the delegate's communicate result = %q, want queued behind the held report", got)
	}
	mu.Lock()
	id := delegateID
	mu.Unlock()
	if pending := delegateAggregateSnapshot(t, root.delegateController, id).PendingDeliveries; len(pending) != 0 {
		t.Fatalf("pending deliveries after the reply = %#v, want all acknowledged", pending)
	}
	// With every delivery acknowledged nothing is left to arrive later, so the
	// update the reply carried never reaches the root as a notification too.
	if pending := rootPendingAttention(root); len(pending) != 0 {
		t.Fatalf("root attention after the reply = %v, want none", pending)
	}
	for _, attentionID := range rootAttentionFold(t, root).Order {
		if isDelegateUpdateAttentionID(attentionID) {
			t.Fatalf("the root holds update attention %q, want the update only in the reply", attentionID)
		}
	}
}

// A root awaiting its human partner's answer to ask_user holds a delegate's
// update and report: a wake runs no turn, and once the answer arrives the
// update reaches the model ahead of the report, and both are consumed.
func TestDelegateUpdateWaitsForTheAnswerToAPendingQuestion(t *testing.T) {
	t.Parallel()
	adapter := newMessagingAdapter("WORKER-BRIEF")
	release := make(chan struct{})
	adapter.script("root",
		func(llm.Request) llm.Response {
			return delegateToolResponse("create", "WORKER-BRIEF: ask your parent which database to use.")
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid()))
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("going with Postgres") },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("noted the worker") },
	)
	adapter.script("WORKER-BRIEF",
		func(llm.Request) llm.Response {
			awaitSignal(t, release, "the root awaiting its question")
			return updateResponse("upd", "ASK_UPDATE: Postgres or SQLite?")
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("ASK_REPORT") },
	)
	root := newMessagingRoot(t, adapter, nil)
	ctx := tripwireCtx(t)
	if _, err := root.ProcessInput(ctx, "pick a database", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := root.State(); got != SessionAwaiting {
		t.Fatalf("root state = %q, want awaiting its question", got)
	}
	close(release)
	pending := waitForRootAttention(t, root, 2)
	if !isDelegateUpdateAttentionID(pending[0]) || !strings.Contains(rootAttentionFold(t, root).Content[pending[1]].Text(), `kind="report"`) {
		t.Fatalf("root attention = %v, want the update, then the report", pending)
	}
	before := len(adapter.requestsFor("root"))
	if _, err := root.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
		t.Fatalf("wake while awaiting: %v", err)
	}
	if got := len(adapter.requestsFor("root")); got != before {
		t.Fatalf("a wake while awaiting made %d root requests, want none", got-before)
	}
	if _, err := root.ProcessInput(ctx, "use Postgres", nil); err != nil {
		t.Fatalf("answer: %v", err)
	}
	presented := false
	for _, req := range adapter.requestsFor("root")[before:] {
		text := messagesText(req.Messages)
		u, r := strings.Index(text, "ASK_UPDATE"), strings.Index(text, "ASK_REPORT")
		if u >= 0 && r >= 0 {
			if r < u {
				t.Fatalf("the report reached the model before the update:\n%s", text)
			}
			presented = true
			break
		}
	}
	if !presented {
		t.Fatal("no request after the answer presented both the update and the report")
	}
	fold := rootAttentionFold(t, root)
	for _, id := range pending {
		if fold.Resolutions[id] != attentionfold.Consumed {
			t.Fatalf("attention %q = %q, want consumed after the answer", id, fold.Resolutions[id])
		}
	}
}

// One delegate's updates reach its parent in the order sent and before its
// report, and an idle parent takes all three in one notification turn.
func TestDelegateUpdatesArriveInOrderBeforeTheReportInOneTurn(t *testing.T) {
	t.Parallel()
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm") },
		func(llm.Request) llm.Response { return agenttest.CommunicateResponse(false, "FIRST_UPDATE") },
		func(llm.Request) llm.Response { return agenttest.CommunicateResponse(false, "SECOND_UPDATE") },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("THE_REPORT") },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("noted all three") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	warmDelegateUnservedRoot(t, root, fixture)
	if outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "go on", 0); outcome.result.Err != nil {
		t.Fatalf("send: %v", outcome.result.Err)
	}
	pending := waitForRootAttention(t, root, 3)
	fold := rootAttentionFold(t, root)
	for i, want := range []string{"FIRST_UPDATE", "SECOND_UPDATE", "THE_REPORT"} {
		if frame := fold.Content[pending[i]].Text(); !strings.Contains(frame, want) {
			t.Fatalf("attention %d = %q, want %s", i, frame, want)
		}
	}
	if !strings.Contains(fold.Content[pending[2]].Text(), `kind="report"`) {
		t.Fatal("the last attention item is not the report")
	}
	before := len(fixture.adapter.Requests())
	ctx := tripwireCtx(t)
	if _, err := root.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
		t.Fatalf("root notification turn: %v", err)
	}
	if got := len(fixture.adapter.Requests()) - before; got != 1 {
		t.Fatalf("the notification turn made %d requests, want one presenting all three", got)
	}
	fold = rootAttentionFold(t, root)
	for _, id := range pending {
		if fold.Resolutions[id] != attentionfold.Consumed {
			t.Fatalf("attention %q = %q, want consumed by the one turn", id, fold.Resolutions[id])
		}
	}
}

// An idle parent delegate (a coordinator that ended its turn waiting on its
// worker) is woken by its worker's update: its next turn presents it. The
// coordinator's generation stays open while it drains its worker, so that
// turn runs inside the drain, after the coordinator has gone idle. The
// worker's report waits until that turn is presented, so only the update
// itself can have woken the coordinator, and that turn consumes the update, so
// no successor generation is started for it.
func TestDelegateUpdateWakesAnIdleParentDelegate(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		adapter := newMessagingAdapter("COORD-BRIEF", "WORKER-BRIEF")
		coordinatorIdle, reportGate := make(chan struct{}), make(chan struct{})
		releaseReport := sync.OnceFunc(func() { close(reportGate) })
		defer releaseReport()
		presented := make(chan string, 1)
		adapter.script("root",
			func(llm.Request) llm.Response {
				return delegateToolResponse("coord", "COORD-BRIEF: start one worker delegate, then end your turn and wait for it.")
			},
			func(llm.Request) llm.Response { return agenttest.FinalResponse("waiting on the coordinator") },
		)
		adapter.script("COORD-BRIEF",
			func(llm.Request) llm.Response {
				return delegateToolResponse("worker", "WORKER-BRIEF: ask your parent which table holds the drain cursor.")
			},
			func(llm.Request) llm.Response { return agenttest.FinalResponse("waiting on the worker") },
			func(req llm.Request) llm.Response {
				presented <- messagesText(req.Messages)
				return agenttest.FinalResponse("told the worker")
			},
		)
		adapter.script("WORKER-BRIEF",
			func(llm.Request) llm.Response {
				awaitSignal(t, coordinatorIdle, "the coordinator to end its turn")
				return updateResponse("upd", "IDLE_PARENT_UPDATE: which table holds the drain cursor?")
			},
			func(llm.Request) llm.Response {
				awaitSignal(t, reportGate, "the coordinator's turn presenting the update")
				return agenttest.FinalResponse("worker done")
			},
		)
		root := newMessagingRoot(t, adapter, nil)
		serveSupervisionRootWakes(t, root)
		ctx := tripwireCtx(t)
		if _, err := root.ProcessInput(ctx, "start", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		// The coordinator's second request ends its turn; once it is no longer
		// processing, the worker's update finds it idle.
		adapter.waitForRequests(t, "COORD-BRIEF", 2)
		coordinator := requireSoleChildIdle(t, root)
		close(coordinatorIdle)
		select {
		case text := <-presented:
			if !strings.Contains(text, `kind="update"`) || !strings.Contains(text, "IDLE_PARENT_UPDATE") {
				t.Fatalf("the coordinator's next turn does not present the update:\n%s", text)
			}
			if strings.Contains(text, `kind="report"`) {
				t.Fatalf("the coordinator's turn presents the worker's report, so the update did not wake it alone:\n%s", text)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("the idle coordinator was never woken by its worker's update")
		}
		settledUpdateAttentionResolvedFor(t, coordinator)
		// The scripted adapter answers a request past its script with a plain
		// final report, so only the count shows a drain pass that ran extra
		// turns. The script's three steps are the delegate call, the end of the
		// first turn and the update's turn. The worker is still held, so its
		// report cannot yet run a turn of its own; where that later turn lands
		// depends on when the report arrives, so the count is not pinned after.
		if got := len(adapter.requestsFor("COORD-BRIEF")); got != 3 {
			t.Fatalf("the coordinator made %d model requests, want its 3 scripted steps", got)
		}
		releaseReport()
		requireSettledRootReport(t, root)
	})
}

// A coordinator woken in its finalization drain by its worker's update has
// already sent its terminal communicate, and can still relay what it learns:
// its own update reaches the root ahead of its report.
func TestDelegateUpdateFromADrainTurnReachesTheRootBeforeTheReport(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		adapter := newMessagingAdapter("COORD-BRIEF", "WORKER-BRIEF")
		coordinatorIdle, reportGate := make(chan struct{}), make(chan struct{})
		releaseReport := sync.OnceFunc(func() { close(reportGate) })
		defer releaseReport()
		relayResult := make(chan string, 1)
		adapter.script("root",
			func(llm.Request) llm.Response {
				return delegateToolResponse("coord", "COORD-BRIEF: start one worker delegate, then report and wait for it.")
			},
			func(llm.Request) llm.Response { return agenttest.FinalResponse("waiting on the coordinator") },
		)
		adapter.script("COORD-BRIEF",
			func(llm.Request) llm.Response {
				return delegateToolResponse("worker", "WORKER-BRIEF: ask your parent which table holds the drain cursor.")
			},
			func(llm.Request) llm.Response {
				return agenttest.CommunicateResponse(true, "COORD_FINAL: waiting on the worker")
			},
			func(llm.Request) llm.Response {
				return updateResponse("relay", "COORD_RELAY: the worker needs the drain cursor table")
			},
			func(req llm.Request) llm.Response {
				relayResult <- lastToolResultText(req.Messages)
				releaseReport()
				return agenttest.FinalResponse("relayed")
			},
		)
		adapter.script("WORKER-BRIEF",
			func(llm.Request) llm.Response {
				awaitSignal(t, coordinatorIdle, "the coordinator to end its turn")
				return updateResponse("upd", "DRAIN_UPDATE: which table holds the drain cursor?")
			},
			func(llm.Request) llm.Response {
				awaitSignal(t, reportGate, "the coordinator's relay")
				return agenttest.FinalResponse("worker done")
			},
		)
		root := newMessagingRoot(t, adapter, nil)
		serveSupervisionRootWakes(t, root)
		ctx := tripwireCtx(t)
		if _, err := root.ProcessInput(ctx, "start", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		adapter.waitForRequests(t, "COORD-BRIEF", 2)
		requireSoleChildIdle(t, root)
		close(coordinatorIdle)
		select {
		case result := <-relayResult:
			if !strings.Contains(result, `"delivery":"delivered"`) && !strings.Contains(result, `"delivery":"queued"`) {
				t.Fatalf("the coordinator's relay result = %s, want delivered or queued", result)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("the coordinator's drain turn never relayed")
		}
		requireSettledRootReport(t, root)
		fold := rootAttentionFold(t, root)
		updateAt := slices.IndexFunc(fold.Order, isDelegateUpdateAttentionID)
		reportAt := slices.IndexFunc(fold.Order, func(id string) bool { return !isDelegateUpdateAttentionID(id) })
		if updateAt < 0 || reportAt < updateAt {
			t.Fatalf("root attention order = %v, want the coordinator's update before its report", fold.Order)
		}
		frame := fold.Content[fold.Order[updateAt]].Text()
		if !strings.Contains(frame, `kind="update"`) || !strings.Contains(frame, "COORD_RELAY") {
			t.Fatalf("the root's first attention = %q, want the coordinator's relayed update", frame)
		}
	})
}

// A coordinator that is mid-run when its worker's update arrives sees it at
// its own next model boundary, and its own generation consumes the update it
// saw, so no successor generation is started for it.
func TestDelegateUpdateReachesARunningParentDelegate(t *testing.T) {
	t.Parallel()
	adapter := newMessagingAdapter("COORD-BRIEF", "WORKER-BRIEF")
	release, coordinatorDeferred := make(chan struct{}), make(chan struct{})
	var deferredOnce sync.Once
	presented := make(chan string, 1)
	var root, coordinator *Session
	adapter.script("root",
		func(llm.Request) llm.Response {
			return delegateToolResponse("coord", "COORD-BRIEF: start one worker delegate and keep working.")
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("waiting on the coordinator") },
	)
	adapter.script("COORD-BRIEF",
		func(llm.Request) llm.Response {
			return delegateToolResponse("worker", "WORKER-BRIEF: ask your parent which table holds the drain cursor.")
		},
		func(llm.Request) llm.Response {
			close(release)
			awaitSignal(t, coordinatorDeferred, "the worker's update deferred behind the coordinator's turn")
			return jobListResponse("list")
		},
		func(req llm.Request) llm.Response {
			presented <- messagesText(req.Messages)
			return agenttest.FinalResponse("coordinator done")
		},
	)
	adapter.script("WORKER-BRIEF",
		func(llm.Request) llm.Response {
			awaitSignal(t, release, "the coordinator's second request")
			return updateResponse("upd", "RUNNING_PARENT_UPDATE: which table holds the drain cursor?")
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("worker done") },
	)
	root = newMessagingRoot(t, adapter, func(cfg *SessionConfig) {
		// Only the coordinator receives anything besides the root.
		cfg.testOnly.delegateDeliveryClassified = func(s *Session, isDeferred bool) {
			if s != root && isDeferred {
				deferredOnce.Do(func() {
					// Written before the close the coordinator's step waits
					// on, so it is visible once presented is received.
					coordinator = s
					close(coordinatorDeferred)
				})
			}
		}
	})
	serveSupervisionRootWakes(t, root)
	ctx := tripwireCtx(t)
	if _, err := root.ProcessInput(ctx, "start", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	select {
	case text := <-presented:
		if !strings.Contains(text, `kind="update"`) || !strings.Contains(text, "RUNNING_PARENT_UPDATE") {
			t.Fatalf("the coordinator's next request does not present the update:\n%s", text)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the running coordinator never saw its worker's update")
	}
	// The worker's later report may legitimately wake the coordinator again;
	// only the update's own resolution says whether it earned a generation.
	if coordinator == nil {
		t.Fatal("the coordinator never deferred the worker's update")
	}
	updateAttentionResolvedFor(t, coordinator)
}

// updateAttentionResolved reports whether delegatestore holds the update
// attention sess received as consumed: one Apply removed it from
// PendingAttention and recorded it in ResolvedAttention. The store carries no
// generation for a consumed row; the suite's model-request counts are what
// pin that no successor attention generation was started for it.
func updateAttentionResolved(sess *Session) bool {
	if sess == nil || sess.delegateController == nil || sess.owningDelegateID == "" {
		return false
	}
	c := sess.delegateController
	c.mu.Lock()
	defer c.mu.Unlock()
	aggregate := c.durable[sess.owningDelegateID]
	if aggregate == nil {
		return false
	}
	for _, row := range aggregate.PendingAttention {
		if isDelegateUpdateAttentionID(row.AttentionID) {
			return false
		}
	}
	for attentionID := range aggregate.ResolvedAttention {
		if isDelegateUpdateAttentionID(attentionID) {
			return true
		}
	}
	return false
}

// updateAttentionResolvedFor waits until updateAttentionResolved holds, for a
// test outside a synctest bubble.
func updateAttentionResolvedFor(t *testing.T, sess *Session) {
	t.Helper()
	testwait.Until(t, "the update's attention to be resolved", func() bool {
		return updateAttentionResolved(sess)
	})
}

// settledUpdateAttentionResolvedFor waits for every goroutine in the caller's
// synctest bubble to block, then fails when the update's attention is not
// resolved in delegatestore by then.
func settledUpdateAttentionResolvedFor(t *testing.T, sess *Session) {
	t.Helper()
	synctest.Wait()
	if !updateAttentionResolved(sess) {
		t.Fatal("the update's attention was never resolved in delegatestore")
	}
}

// appendColdFixtureEvents appends events to the fixture's delegate journal
// before any root opens it, the way a process that crashed left it.
func appendColdFixtureEvents(t *testing.T, fixture coldDelegateFixture, events ...delegatestore.Event) []delegatestore.Event {
	t.Helper()
	path := delegateResourceStorePath(fixture.stateDir, fixture.meta.ID)
	stored, err := delegatestore.ReadEvents(path)
	if err != nil {
		t.Fatalf("read delegate journal: %v", err)
	}
	state, err := delegatestore.Fold(stored)
	if err != nil {
		t.Fatalf("fold delegate journal: %v", err)
	}
	store, err := delegatestore.Open(path)
	if err != nil {
		t.Fatalf("open delegate journal: %v", err)
	}
	appended, _, err := store.AppendBatch(state, events)
	if closeErr := store.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatalf("append delegate events: %v", err)
	}
	return appended
}

// A pending update survives a restart and wakes its parent, whether it was
// still in the delegate's journal or already in the parent's transcript.
func TestDelegateUpdateSurvivesRestart(t *testing.T) {
	t.Parallel()
	// The generation that posted the update was still running at the crash.
	// Restore settles it as runtime_lost, and the parent gets the update,
	// then that report, once each.
	t.Run("posted while the run was still going", func(t *testing.T) {
		t.Parallel()
		fixture := newColdDelegateFixture(t, "")
		startedAt := time.Unix(1_700_000_300, 0).UTC()
		appended := appendColdFixtureEvents(t, fixture,
			delegatestore.Event{Kind: delegatestore.EventDelegateRunStarted, TS: startedAt, DelegateID: fixture.delegateID,
				RunStarted: &delegatestore.RunStarted{Generation: 1, Trigger: delegatestore.TriggerOwnerInput, StartedAt: startedAt}},
			delegatestore.Event{Kind: delegatestore.EventDelegateUpdatePosted, TS: startedAt, DelegateID: fixture.delegateID,
				UpdatePosted: &delegatestore.UpdatePosted{Generation: 1, Message: "RESTART_UPDATE: which table holds the drain cursor?"}},
		)
		updateID := delegateAttentionID(delegatestore.UpdateDeliveryID(fixture.delegateID, appended[1].Seq))
		reportID := delegateAttentionID(delegatetree.DeliveryID(fixture.delegateID, 1))
		fixture.adapter.setSteps([]func(llm.Request) llm.Response{
			func(llm.Request) llm.Response { return agenttest.FinalResponse("noted after the restart") },
		})
		root := restoreSupervisionRoot(t, fixture, nil)
		pending := waitForRootAttention(t, root, 2)
		if !slices.Equal(pending, []string{updateID, reportID}) {
			t.Fatalf("root attention after restore = %v, want the update then the runtime_lost report", pending)
		}
		if !root.hasPendingRootDelegateAttention() {
			t.Fatal("restore did not arm the root's wake")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := root.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
			t.Fatalf("root notification turn: %v", err)
		}
		requests := fixture.adapter.Requests()
		text := messagesText(requests[len(requests)-1].Messages)
		if u, r := strings.Index(text, "RESTART_UPDATE"), strings.Index(text, `kind="report"`); u < 0 || r < u || strings.Count(text, "RESTART_UPDATE") != 1 {
			t.Fatalf("the root's turn after restore = %q, want the update once, then the report", text)
		}
	})
	t.Run("delivered but not yet read", func(t *testing.T) {
		t.Parallel()
		fixture := newColdDelegateFixture(t, "")
		fixture.adapter.setSteps([]func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				return agenttest.CommunicateResponse(false, "UNREAD_UPDATE: which table?")
			},
			func(llm.Request) llm.Response { return agenttest.FinalResponse("summary written") },
			func(llm.Request) llm.Response { return agenttest.FinalResponse("noted after the restart") },
		})
		root := restoreSupervisionRoot(t, fixture, nil)
		warmDelegateUnservedRoot(t, root, fixture)
		pending := rootPendingAttention(root)
		if len(pending) != 1 {
			t.Fatalf("root attention before restart = %v, want the update", pending)
		}
		root.Close()
		restored := restoreSupervisionRoot(t, fixture, nil)
		if got := rootPendingAttention(restored); !slices.Equal(got, pending) {
			t.Fatalf("root attention after restart = %v, want %v", got, pending)
		}
		if !restored.hasPendingRootDelegateAttention() {
			t.Fatal("restore did not re-arm the unread update's wake")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := restored.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
			t.Fatalf("root notification turn: %v", err)
		}
		requests := fixture.adapter.Requests()
		if !requestContainsText(requests[len(requests)-1], "UNREAD_UPDATE") {
			t.Fatal("the restored root's turn did not present the update")
		}
		if got := rootAttentionFold(t, restored).Resolutions[pending[0]]; got != attentionfold.Consumed {
			t.Fatalf("update attention after restart = %q, want consumed", got)
		}
	})
}

// Only a turn that consumes what it presents is admitted for a delegate's
// update. A parent's unleased notification drive of an idle delegate covers
// no attention, so it would present the update and leave it pending, and
// stands down; the delegate's own leased turn is admitted.
func TestDelegateUpdateAdmitsOnlyATurnThatConsumesIt(t *testing.T) {
	t.Parallel()
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmDelegateUnservedRoot(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)
	updateID := delegateAttentionID(delegatestore.UpdateDeliveryID(fixture.delegateID, 1))
	if appended, err := sub.sess.appendDelegateNotificationDurably(updateID, "ADMISSION_UPDATE: which table?"); err != nil || !appended {
		t.Fatalf("append update attention = appended:%t err:%v", appended, err)
	}
	// In production the delivery's acknowledgment publishes the queue row in the
	// same store Apply; this setup writes the transcript directly, so seed the
	// row the acknowledgment would have queued.
	if !sub.sess.delegateController.noteDelegateAttentionForTest(fixture.delegateID, updateID) {
		t.Fatal("seed the update in the delegate queue")
	}
	if !sub.sess.hasPendingDelegateUpdateAttention() {
		t.Fatal("the delegate does not hold the pending update")
	}

	if sub.sess.acceptNotificationInput(context.Background(), "unleased-turn") {
		t.Fatal("an unleased notification drive was admitted for an update it cannot consume")
	}
	lease := delegateLease{delegateID: fixture.delegateID, generation: 1}
	leased := context.WithValue(context.Background(), delegateRunLeaseContextKey{}, lease)
	if !sub.sess.acceptNotificationInput(leased, "leased-turn") {
		t.Fatal("the delegate's own leased turn was not admitted for its update")
	}
}

// rootHoldsReport reports whether the root's transcript holds attention for a
// delegate's report, which is any attention that is not an update.
func rootHoldsReport(root *Session) bool {
	fold, err := attentionfold.Read(transcriptPath(root.stateDir, root.ID()), root.ID())
	return err == nil && slices.ContainsFunc(fold.Order, func(id string) bool { return !isDelegateUpdateAttentionID(id) })
}

// awaitRootReport waits until rootHoldsReport, for a test outside a synctest
// bubble that drives a real subprocess.
func awaitRootReport(t *testing.T, root *Session) {
	t.Helper()
	testwait.Until(t, "the coordinator's report to reach the root", func() bool { return rootHoldsReport(root) })
}

// requireSettledRootReport fails unless the root holds a delegate's report
// once the caller's synctest bubble has settled. The coordinator's
// finalization drain can see its last worker finish only on its next
// re-check, so a report still owed when the bubble first blocks lands one
// drainRecheckInterval of fake time later.
func requireSettledRootReport(t *testing.T, root *Session) {
	t.Helper()
	synctest.Wait()
	if !rootHoldsReport(root) {
		time.Sleep(drainRecheckInterval)
		synctest.Wait()
	}
	if !rootHoldsReport(root) {
		t.Fatal("the coordinator's report never reached the root")
	}
}

// An update refused because the controller is retiring says the delegate is
// stopping or finishing, the same as any other closed route, and never leaks
// the controller's own error text.
func TestNotDeliveredUpdateExplainsARetiringController(t *testing.T) {
	t.Parallel()
	want := notDeliveredUpdate(errDelegateTargetBusy)
	got := notDeliveredUpdate(fmt.Errorf("post: %w", ErrRetirementUnavailable))
	if *got != *want {
		t.Fatalf("retiring controller delivery = %#v, want %#v", got, want)
	}
	if got.Status != delegateUpdateNotDelivered || strings.Contains(got.Reason, "could not be recorded") {
		t.Fatalf("retiring controller delivery = %#v, want the stopping or finishing reason", got)
	}
}

// drainingCoordinatorReport runs a coordinator that ends its turn with report
// A while a worker is still running, then lets the worker's update wake its
// finalization drain, where drainTurns script its replies. It returns the
// report frame and the reportPreview the root received, and the coordinator's
// transcript text.
//
// With undisposedJob the coordinator starts a background shell job instead of
// a worker and never disposes of it, so its drain announces the job to it.
func drainingCoordinatorReport(t *testing.T, undisposedJob bool, drainTurns ...func(llm.Request) llm.Response) (frame, preview, transcript string, coordinatorRequests int) {
	t.Helper()
	adapter := newMessagingAdapter("COORD-BRIEF", "WORKER-BRIEF")
	coordinatorIdle, reportGate := make(chan struct{}), make(chan struct{})
	releaseReport := sync.OnceFunc(func() { close(reportGate) })
	defer releaseReport()
	adapter.script("root",
		func(llm.Request) llm.Response {
			return delegateToolResponse("coord", "COORD-BRIEF: start one worker delegate, then report and wait for it.")
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("waiting on the coordinator") },
	)
	startWork := func(llm.Request) llm.Response {
		return delegateToolResponse("worker", "WORKER-BRIEF: ask your parent which table holds the drain cursor.")
	}
	if undisposedJob {
		startWork = func(llm.Request) llm.Response {
			args, _ := json.Marshal(map[string]any{"command": idleShellCommand, "mode": "background"})
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "job", Name: "shell", Arguments: args, Type: "function"})
		}
	}
	coordinatorSteps := []func(llm.Request) llm.Response{
		startWork,
		func(llm.Request) llm.Response {
			return agenttest.CommunicateResponse(true, "REPORT_A: waiting on the worker")
		},
	}
	for _, drainTurn := range drainTurns {
		coordinatorSteps = append(coordinatorSteps, func(req llm.Request) llm.Response {
			releaseReport()
			return drainTurn(req)
		})
	}
	adapter.script("COORD-BRIEF", coordinatorSteps...)
	adapter.script("WORKER-BRIEF",
		func(llm.Request) llm.Response {
			awaitSignal(t, coordinatorIdle, "the coordinator to end its turn")
			return updateResponse("upd", "DRAIN_UPDATE: which table holds the drain cursor?")
		},
		func(llm.Request) llm.Response {
			awaitSignal(t, reportGate, "the coordinator's drain turn")
			return agenttest.FinalResponse("worker done")
		},
	)
	// The worker's own report can start another coordinator generation, which
	// would change the preview. Hold the first generation at its release
	// boundary, where its report is delivered, and read both views there.
	atRelease, releaseGeneration := make(chan struct{}, 1), make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseGeneration) })
	defer release()
	// The coordinator's background shell, when it starts one, runs under a
	// stand-in launcher that holds it open until cleanup. A real process keeps
	// its output reader runnable, so the bubble would never go quiet.
	env := newHeldJobEnvironment(t.TempDir())
	root := newMessagingRootIn(t, adapter, env, func(cfg *SessionConfig) {
		cfg.TurnEndsProcess = undisposedJob
		cfg.testOnly.subagentBeforeGenerationReleased = func(a *subagent, lease delegateLease) {
			a.mu.Lock()
			isCoordinator := a.stableDescriptor != nil && strings.HasPrefix(a.stableDescriptor.Task, "COORD-BRIEF")
			a.mu.Unlock()
			if isCoordinator && lease.generation == 1 {
				atRelease <- struct{}{}
				<-releaseGeneration
			}
		}
	})
	t.Cleanup(env.releaseJob)
	serveSupervisionRootWakes(t, root)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := root.ProcessInput(ctx, "start", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	adapter.waitForRequests(t, "COORD-BRIEF", 2)
	coordinator := requireSoleChildIdle(t, root)
	close(coordinatorIdle)
	awaitSignal(t, atRelease, "the coordinator's first generation to reach its release boundary")
	// The preview follows the settled run, which is finished while the
	// generation is held.
	synctest.Wait()
	page, err := root.ListActivityDelegates(ctx, appwire.SessionActivityListParams{Ref: bucketref.RefFor("", root.ID())})
	if err != nil || len(page.Delegates) != 1 {
		t.Fatalf("the root's delegate activity once quiet = %+v (error %v), want the coordinator alone", page, err)
	}
	if preview = page.Delegates[0].ReportPreview; preview == "" {
		t.Fatal("the coordinator's report preview is empty once its run has settled")
	}
	// Counted while the generation is held, before a successor can start.
	coordinatorRequests = len(adapter.requestsFor("COORD-BRIEF"))
	release()
	requireSettledRootReport(t, root)
	fold := rootAttentionFold(t, root)
	reportAt := slices.IndexFunc(fold.Order, func(id string) bool { return !isDelegateUpdateAttentionID(id) })
	if id := fold.Order[reportAt]; !strings.HasSuffix(id, "/delivery/1") {
		t.Fatalf("the root's first report is %q, want the first generation's delivery", id)
	}
	frame = fold.Content[fold.Order[reportAt]].Text()
	transcriptRaw, err := os.ReadFile(transcriptPath(coordinator.stateDir, coordinator.ID()))
	if err != nil {
		t.Fatalf("read the coordinator's transcript: %v", err)
	}
	return frame, preview, string(transcriptRaw), coordinatorRequests
}

// bareTextDrainTurn is a drain turn whose model never calls communicate.
func bareTextDrainTurn(llm.Request) llm.Response {
	return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "told the worker"}}}}
}

// A coordinator's later turn in its drain replaces its report: the root
// receives the newer report, in its frame and in the delegate's reportPreview,
// and the earlier one stays in the coordinator's transcript.
func TestDelegateDrainTurnReportReplacesTheEarlierReport(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		frame, preview, transcript, _ := drainingCoordinatorReport(t, false, func(llm.Request) llm.Response {
			return agenttest.CommunicateResponse(true, "REPORT_B: told the worker to use the v2 schema")
		})
		if !strings.Contains(frame, "REPORT_B") || strings.Contains(frame, "REPORT_A") {
			t.Fatalf("the root's report frame = %q, want the drain turn's report B and not A", frame)
		}
		if preview != "REPORT_B: told the worker to use the v2 schema" {
			t.Fatalf("reportPreview = %q, want report B", preview)
		}
		if !strings.Contains(transcript, "REPORT_A") {
			t.Fatal("the coordinator's transcript lost its earlier report A")
		}
	})
}

// A drain turn whose model never reports ends the turn, not the run: the
// earlier report stands as a completed report, not as a failure. Quiet yield
// ends the turn at once. Bare text and empty responses exhaust their retries.
func TestDelegateDrainTurnWithoutAReportKeepsTheEarlierReport(t *testing.T) {
	t.Parallel()
	emptyResponse := func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant}}
	}
	for name, tc := range map[string]struct {
		turn     func(llm.Request) llm.Response
		attempts int
	}{
		"quiet yield": {func(llm.Request) llm.Response {
			return quietYieldResponse("drain-no-action", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		}, 1},
		"bare text":      {bareTextDrainTurn, turn.MaxBareTextRetries + 1},
		"empty response": {emptyResponse, turn.MaxEmptyRetries + 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				// Scripted past the attempts, so an extra request would be a model
				// turn the drain turn should not have made.
				turns := slices.Repeat([]func(llm.Request) llm.Response{tc.turn}, tc.attempts+1)
				frame, preview, _, requests := drainingCoordinatorReport(t, false, turns...)
				if !strings.Contains(frame, "REPORT_A") || !strings.Contains(frame, `"kind":"reported"`) || !strings.Contains(frame, `"outcome":"completed"`) {
					t.Fatalf("the root's report frame = %q, want the earlier completed report A", frame)
				}
				if preview != "REPORT_A: waiting on the worker" {
					t.Fatalf("reportPreview = %q, want report A", preview)
				}
				// The delegate call, report A, and the drain turn's attempts.
				if want := 2 + tc.attempts; requests != want {
					t.Fatalf("the coordinator made %d model requests, want %d", requests, want)
				}
			})
		})
	}
}

// A drain that announces an undisposed background job to the coordinator
// discards the announcement turns' text. The report still comes whole from the
// latest accepted report, never from the text the drain returned.
func TestDelegateDrainAnnouncementReportReplacesTheEarlierReport(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		frame, preview, _, _ := drainingCoordinatorReport(t, true,
			func(llm.Request) llm.Response {
				return agenttest.CommunicateResponse(true, "REPORT_B: left the job running")
			},
			func(llm.Request) llm.Response {
				return agenttest.CommunicateResponse(true, "REPORT_C: detached the job")
			},
		)
		if !strings.Contains(frame, "REPORT_C") || strings.Contains(frame, "REPORT_A") {
			t.Fatalf("the root's report frame = %q, want the latest announcement turn's report C alone", frame)
		}
		if preview != "REPORT_C: detached the job" {
			t.Fatalf("reportPreview = %q, want report C", preview)
		}
	})
}

// isDelegateUpdateAttentionID must keep classifying a reopened update row as
// an update: a failed presentation start re-delivers the consumed update
// under a fresh reopened identity, and the finalization drain's update wake
// keys on this classification — a reopened row that drops it leaves the
// child's mid-work question waiting for the generation's end.
func TestIsDelegateUpdateAttentionIDClassifiesReopenedRows(t *testing.T) {
	t.Parallel()
	update := delegateAttentionID(delegatestore.UpdateDeliveryID("dlg_worker", 7))
	report := delegateAttentionID(delegatetree.DeliveryID("dlg_worker", 3))
	cases := []struct {
		attentionID string
		want        bool
	}{
		{update, true},
		{conversation.ReopenID(update, 1), true},
		{conversation.ReopenID(conversation.ReopenID(update, 1), 1), true},
		{report, false},
		{conversation.ReopenID(report, 1), false},
		{conversation.ReopenID(conversation.ReopenID(report, 1), 1), false},
		{delegateAttentionID("dlg_worker/update/7/reopened/not-a-generation"), false},
	}
	for _, tc := range cases {
		if got := isDelegateUpdateAttentionID(tc.attentionID); got != tc.want {
			t.Errorf("isDelegateUpdateAttentionID(%q) = %t, want %t", tc.attentionID, got, tc.want)
		}
	}
}

// drainingDelegateWithUpdate builds a delegate-owned session whose transcript
// and durable queue hold one unresolved update from a child, the state a
// coordinator is in when its drain starts with that update pending.
func drainingDelegateWithUpdate(t *testing.T, configure func(*SessionConfig)) (sess *Session, c *delegateTreeController, updateID string) {
	t.Helper()
	stateDir := t.TempDir()
	cfg := SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1}
	if configure != nil {
		configure(&cfg)
	}
	sess = newSession(t, withDir(stateDir), withConfig(cfg))
	c, _ = newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_coordinator", "")
	sess.delegateController = c
	sess.owningDelegateID = "dlg_coordinator"
	updateID = delegateAttentionID(delegatestore.UpdateDeliveryID("dlg_worker", 1))
	if _, err := sess.appendDelegateNotificationDurably(updateID, `<delegate-notification delegate_id="dlg_worker" kind="update">which table holds the drain cursor?</delegate-notification>`); err != nil {
		t.Fatalf("append update attention: %v", err)
	}
	// The delivery's acknowledgment publishes the queue row in production; this
	// setup writes the transcript directly, so seed the row it would have queued.
	if !c.noteDelegateAttentionForTest("dlg_coordinator", updateID) {
		t.Fatal("seed the update in the delegate queue")
	}
	return sess, c, updateID
}

// creditUpdate leaves the coverage a successful leased turn leaves when its
// settled full-history request presented the update.
func creditUpdate(sess *Session, updateID string) {
	presentAttentionIDsForTest(sess, updateID)
}

func pendingUpdateCount(t *testing.T, c *delegateTreeController, delegateID string) int {
	t.Helper()
	return len(pendingAttentionRowsForTest(t, c, delegateID))
}

// A coordinator's last running turn showed the model an update but could not
// resolve it in the delegate queue. Its drain turn is a responses-continuation
// delta, which credits no attention and starts by clearing the previous turn's
// coverage, so the drain retries the resolution before any turn and runs no
// model turn for an update the model already saw.
func TestDelegateUpdateShownByThePrecedingTurnIsNotRerunByTheDrain(t *testing.T) {
	t.Parallel()
	sess, c, updateID := drainingDelegateWithUpdate(t, nil)
	failing := installAttentionResolutionAppendFailures(t, sess, 1)
	creditUpdate(sess, updateID)
	if err := sess.finishAttentionTurn(nil, nil); err != nil {
		t.Fatalf("finishAttentionTurn on a failed resolution append: %v", err)
	}
	if got := failing.injectedFailures(); got != 1 {
		t.Fatalf("test setup: %d resolution appends failed, want 1", got)
	}
	if got := pendingUpdateCount(t, c, sess.owningDelegateID); got != 1 {
		t.Fatalf("%d updates pending after the failed resolution, want 1", got)
	}

	turns := 0
	deltaTurn := func(context.Context, string, []ImageAttachment, EntryKind) (string, error) {
		turns++
		sess.resetAttentionCoverage()
		if turns > 2 {
			return "", errors.New("the drain keeps running turns for an update the model saw")
		}
		return "", nil
	}
	if _, err := sess.drainJobTreeWith(context.Background(), make(chan time.Time), func(context.Context) error { return nil }, deltaTurn); err != nil {
		t.Fatalf("drainJobTreeWith: %v", err)
	}
	if turns != 0 {
		t.Fatalf("the drain ran %d model turns for an update the preceding turn showed, want 0", turns)
	}
	if got := pendingUpdateCount(t, c, sess.owningDelegateID); got != 0 {
		t.Fatalf("%d updates still pending after storage recovered, want the drain's retry to have resolved it", got)
	}
}

// When the turn's resolution append and the drain's immediate retry both fail,
// the turn's coverage alone says the update was shown: the drain runs no second
// turn for it, and the next retry resolves it without a model request.
func TestDelegateUpdateIsNotRerunWhenTheResolutionRetryAlsoFails(t *testing.T) {
	t.Parallel()
	sess, c, updateID := drainingDelegateWithUpdate(t, nil)
	failing := installAttentionResolutionAppendFailures(t, sess, 2)

	turns := 0
	fullHistoryTurn := func(context.Context, string, []ImageAttachment, EntryKind) (string, error) {
		turns++
		sess.resetAttentionCoverage()
		creditUpdate(sess, updateID)
		// The turn's own resolution append; its failure is the drain's to retry.
		_ = sess.finishAttentionTurn(nil, nil)
		return "", nil
	}
	if _, err := sess.drainJobTreeWith(context.Background(), make(chan time.Time), func(context.Context) error { return nil }, fullHistoryTurn); err != nil {
		t.Fatalf("drainJobTreeWith: %v", err)
	}
	if got := failing.injectedFailures(); got != 2 {
		t.Fatalf("test setup: %d resolution appends failed, want 2", got)
	}
	if turns != 1 {
		t.Fatalf("the drain ran %d model turns, want 1: the update was shown by the first", turns)
	}
	// Both attempts failed, so the row stays durably pending and withheld from
	// any further turn; the fault counts no third failure, so the next retry is
	// the one the journal recovery allows.
	if got := pendingUpdateCount(t, c, sess.owningDelegateID); got != 1 {
		t.Fatalf("%d updates pending after both resolution attempts failed, want 1", got)
	}
	if err := sess.flushAwaitingDelegateAttentionResolutions(); err != nil {
		t.Fatalf("retry the resolution once the journal recovered: %v", err)
	}
	if got := pendingUpdateCount(t, c, sess.owningDelegateID); got != 0 {
		t.Fatalf("%d updates still pending after the retry recovered, want 0", got)
	}
	if turns != 1 {
		t.Fatalf("the retry ran a %dth model turn for an update the model already saw", turns)
	}
}

// TestDelegateAttention_FinishAttentionTurnResolvesConsumedQueueRows pins the
// delegate mid-turn path: a successful turn that consumed a child update must
// remove exactly that row from delegatestore while the generation still runs,
// publish the NeedsAttention drop, keep later rows queued, and leave a failed
// queue append for reconciliation without failing the turn.
func TestDelegateAttention_FinishAttentionTurnResolvesConsumedQueueRows(t *testing.T) {
	const (
		sessionID  = "child-dlg_target"
		delegateID = "dlg_target"
	)
	queuedRows := func(c *delegateTreeController) []string {
		c.mu.Lock()
		defer c.mu.Unlock()
		aggregate := c.durable[delegateID]
		if aggregate == nil {
			return nil
		}
		ids := make([]string, 0, len(aggregate.PendingAttention))
		for _, row := range aggregate.PendingAttention {
			ids = append(ids, row.AttentionID)
		}
		return ids
	}
	needsAttention := func(c *delegateTreeController) bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.durable[delegateID].NeedsAttention
	}

	t.Run("draining the last row drops NeedsAttention and publishes", func(t *testing.T) {
		const attentionID = "attention-consumed"
		c, runtime, _ := newDelegateAttentionAcceptanceHarness(t, sessionID, nil, attentionID)
		runtime.owningDelegateID = delegateID
		var published []delegateUpdatePlan
		c.mu.Lock()
		c.emitUpdate = func(plan delegateUpdatePlan) { published = append(published, plan) }
		c.mu.Unlock()
		presentAttentionIDsForTest(runtime, attentionID)
		if err := runtime.finishAttentionTurn(nil, nil); err != nil {
			t.Fatalf("finishAttentionTurn: %v", err)
		}
		if rows := queuedRows(c); len(rows) != 0 {
			t.Fatalf("queued rows after the consumed turn = %v, want none", rows)
		}
		if needsAttention(c) {
			t.Fatal("NeedsAttention stayed true after the last row was consumed")
		}
		if len(published) != 1 || len(published[0].rows) != 1 || published[0].rows[0].id != delegateID || published[0].rows[0].needsAttention {
			t.Fatalf("published delegate updates = %#v, want one row with NeedsAttention false", published)
		}
	})

	t.Run("a later row stays queued", func(t *testing.T) {
		c, runtime, _ := newDelegateAttentionAcceptanceHarness(t, sessionID, nil, "attention-consumed", "attention-later")
		runtime.owningDelegateID = delegateID
		var published []delegateUpdatePlan
		c.mu.Lock()
		c.emitUpdate = func(plan delegateUpdatePlan) { published = append(published, plan) }
		c.mu.Unlock()
		presentAttentionIDsForTest(runtime, "attention-consumed")
		if err := runtime.finishAttentionTurn(nil, nil); err != nil {
			t.Fatalf("finishAttentionTurn: %v", err)
		}
		if rows := queuedRows(c); len(rows) != 1 || rows[0] != "attention-later" {
			t.Fatalf("queued rows after the consumed turn = %v, want only attention-later", rows)
		}
		if !needsAttention(c) {
			t.Fatal("NeedsAttention dropped while a later row was still queued")
		}
		if len(published) != 0 {
			t.Fatalf("published delegate updates while attention is still owed = %#v, want none", published)
		}
	})

	t.Run("a failed queue append leaves the row for reconciliation", func(t *testing.T) {
		const attentionID = "attention-append-failure"
		c, runtime, _ := newDelegateAttentionAcceptanceHarness(t, sessionID, nil, attentionID)
		runtime.owningDelegateID = delegateID
		var faulted atomic.Bool
		var published []delegateUpdatePlan
		c.mu.Lock()
		c.emitUpdate = func(plan delegateUpdatePlan) { published = append(published, plan) }
		c.appendFault = func(events []delegatestore.Event) error {
			for _, event := range events {
				if event.Kind == delegatestore.EventDelegateAttentionResolved && event.DelegateID == delegateID {
					faulted.Store(true)
					return errors.New("test: attention resolution append failure")
				}
			}
			return nil
		}
		c.mu.Unlock()
		presentAttentionIDsForTest(runtime, attentionID)
		if err := runtime.finishAttentionTurn(nil, nil); err != nil {
			t.Fatalf("finishAttentionTurn failed on a queue append error: %v", err)
		}
		if !faulted.Load() {
			t.Fatal("finishAttentionTurn did not attempt to remove the consumed row")
		}
		if rows := queuedRows(c); len(rows) != 1 || rows[0] != attentionID {
			t.Fatalf("queued rows after the failed append = %v, want the consumed row retained", rows)
		}
		if !needsAttention(c) {
			t.Fatal("NeedsAttention dropped although the queue append failed")
		}

		c.mu.Lock()
		c.appendFault = nil
		c.mu.Unlock()
		if err := c.forgetDelegateAttention(delegateID, attentionID); err != nil {
			t.Fatalf("retry the resolved row: %v", err)
		}
		if rows := queuedRows(c); len(rows) != 0 {
			t.Fatalf("queued rows after reconciliation = %v, want none", rows)
		}
		if needsAttention(c) {
			t.Fatal("NeedsAttention stayed true after reconciliation")
		}
		if len(published) != 1 || published[0].rows[0].needsAttention {
			t.Fatalf("published delegate updates after reconciliation = %#v, want one clear update", published)
		}
	})
}

// A sibling's report to a coordinator draining its workers gets no turn of its
// own: reports wait for the generation's end. Only a later update wakes the
// coordinator, and that turn carries the report along with it.
func TestDelegateReportToADrainingCoordinatorWaitsForAnUpdate(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		drainingCoordinatorWaitsForAnUpdate(t, 0)
	})
}

// When the write that marks the update consumed fails once, the drain retries
// the marker without running a second model turn for an update the model
// already saw.
func TestDelegateUpdateConsumedMarkerFailureDoesNotRerunTheTurn(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		drainingCoordinatorWaitsForAnUpdate(t, 1)
	})
}

// When the retry fails too, the update stays pending for the generation's end:
// the drain neither fails the coordinator, which would stop its healthy
// workers, nor runs another model turn for an update the model already saw.
func TestDelegateUpdateConsumedMarkerRetryFailureKeepsTheCoordinatorRunning(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		drainingCoordinatorWaitsForAnUpdate(t, 2)
	})
}

// drainingCoordinatorWaitsForAnUpdate runs the draining-coordinator scenario;
// failedMarkerWrites makes that many of the coordinator's first attention
// resolution writes fail.
func drainingCoordinatorWaitsForAnUpdate(t *testing.T, failedMarkerWrites int) {
	t.Helper()
	adapter := newMessagingAdapter("COORD-BRIEF", "WORKER-A", "WORKER-B")
	coordinatorIdle, updateGate, reportGate := make(chan struct{}), make(chan struct{}), make(chan struct{})
	releaseUpdate := sync.OnceFunc(func() { close(updateGate) })
	defer releaseUpdate()
	releaseReport := sync.OnceFunc(func() { close(reportGate) })
	defer releaseReport()
	presented := make(chan string, 1)
	adapter.script("root",
		func(llm.Request) llm.Response {
			return delegateToolResponse("coord", "COORD-BRIEF: start two worker delegates, then end your turn and wait for them.")
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("waiting on the coordinator") },
	)
	adapter.script("COORD-BRIEF",
		func(llm.Request) llm.Response { return delegateToolResponse("a", "WORKER-A: report the cursor table.") },
		func(llm.Request) llm.Response {
			return delegateToolResponse("b", "WORKER-B: ask your parent which table holds the drain cursor.")
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("waiting on both workers") },
		func(req llm.Request) llm.Response {
			presented <- messagesText(req.Messages)
			return agenttest.FinalResponse("told worker b")
		},
	)
	adapter.script("WORKER-A",
		func(llm.Request) llm.Response {
			awaitSignal(t, coordinatorIdle, "the coordinator to end its turn")
			return agenttest.FinalResponse("SIBLING_REPORT: drain_cursor")
		},
	)
	adapter.script("WORKER-B",
		func(llm.Request) llm.Response {
			awaitSignal(t, updateGate, "the sibling's report to land")
			return updateResponse("upd", "SIBLING_UPDATE: which table holds the drain cursor?")
		},
		func(llm.Request) llm.Response {
			awaitSignal(t, reportGate, "the coordinator's turn presenting the update")
			return agenttest.FinalResponse("worker b done")
		},
	)
	root := newMessagingRoot(t, adapter, nil)
	serveSupervisionRootWakes(t, root)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := root.ProcessInput(ctx, "start", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	adapter.waitForRequests(t, "COORD-BRIEF", 3)
	coordinator := requireSoleChildIdle(t, root)
	close(coordinatorIdle)
	// Worker B stays held until the update is released, so once the bubble is
	// quiet the sibling's report has landed and nothing else has.
	synctest.Wait()
	if rows := pendingAttentionRowsForTest(t, coordinator.delegateController, coordinator.owningDelegateID); len(rows) != 1 || isDelegateUpdateAttentionID(rows[0].AttentionID) {
		t.Fatalf("the coordinator holds pending attention %#v once quiet, want the sibling's report alone", rows)
	}
	if coordinator.hasPendingDelegateUpdateAttention() {
		t.Fatal("the coordinator's drain counts the sibling's report as an update")
	}
	// Three requests so far: two delegate calls and the end of the first turn.
	// The sibling's report ran no turn of its own. Worker B's own report may
	// later run a successor turn or ride the drain's end, depending on when it
	// lands, so the total after the update is not pinned.
	if got := len(adapter.requestsFor("COORD-BRIEF")); got != 3 {
		t.Fatalf("the sibling's report ran a turn: the coordinator made %d model requests, want 3", got)
	}
	var failingWrites *delegateResolutionAppendFailures
	if failedMarkerWrites > 0 {
		failingWrites = installAttentionResolutionAppendFailures(t, coordinator, failedMarkerWrites)
	}
	releaseUpdate()
	select {
	case text := <-presented:
		if failingWrites != nil {
			// Worker B stays blocked, so no report can run a turn: the only
			// possible fifth request is a rerun for the update.
			synctest.Wait()
			if got := failingWrites.injectedFailures(); got != failedMarkerWrites {
				t.Fatalf("%d marker writes failed once quiet, want %d", got, failedMarkerWrites)
			}
			if failedMarkerWrites == 1 {
				// The retry succeeded and consumed every row the turn presented.
				if rows := pendingAttentionRowsForTest(t, coordinator.delegateController, coordinator.owningDelegateID); len(rows) != 0 {
					t.Fatalf("the coordinator holds pending attention %#v after the resolution retry succeeded, want every presented row consumed", rows)
				}
			}
			if got := len(adapter.requestsFor("COORD-BRIEF")); got != 4 {
				t.Fatalf("the coordinator made %d model requests after the marker write failed, want 4", got)
			}
		}
		releaseReport()
		if !strings.Contains(text, "SIBLING_UPDATE") {
			t.Fatalf("the coordinator's first drain turn was not woken by the update:\n%s", text)
		}
		if !strings.Contains(text, "SIBLING_REPORT") {
			t.Fatalf("the update's turn does not carry the sibling's report:\n%s", text)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the draining coordinator was never woken by the update")
	}
	requireSettledRootReport(t, root)
	if failingWrites != nil {
		// The coordinator's run was not failed by the bookkeeping error.
		fold := rootAttentionFold(t, root)
		for _, id := range fold.Order {
			if !isDelegateUpdateAttentionID(id) && !strings.Contains(fold.Content[id].Text(), `"outcome":"completed"`) {
				t.Fatalf("the coordinator's report = %q, want a completed outcome", fold.Content[id].Text())
			}
		}
	}
}

// An update from another worker that reaches the coordinator during an update
// turn, in time for a later request of that turn, was shown to the model. When
// the consumed-marker write fails twice, the drain runs no further turn for
// either update: it drives from what the turn's settled requests credited, so
// a mid-turn arrival counts as shown. (One worker's second update cannot
// arrive mid-turn: it queues behind its first until that is acknowledged.)
func TestDelegateUpdateArrivingMidTurnIsNotRerunWhenTheMarkerCannotBeWritten(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		adapter := newMessagingAdapter("COORD-BRIEF", "WORKER-A", "WORKER-B")
		coordinatorIdle, secondGate, reportGate := make(chan struct{}), make(chan struct{}), make(chan struct{})
		releaseReport := sync.OnceFunc(func() { close(reportGate) })
		defer releaseReport()
		var coordinator atomic.Pointer[Session]
		adapter.script("root",
			func(llm.Request) llm.Response {
				return delegateToolResponse("coord", "COORD-BRIEF: start two worker delegates, then end your turn and wait for them.")
			},
			func(llm.Request) llm.Response { return agenttest.FinalResponse("waiting on the coordinator") },
		)
		adapter.script("COORD-BRIEF",
			func(llm.Request) llm.Response {
				return delegateToolResponse("a", "WORKER-A: send an update, then finish.")
			},
			func(llm.Request) llm.Response {
				return delegateToolResponse("b", "WORKER-B: send an update, then finish.")
			},
			func(llm.Request) llm.Response { return agenttest.FinalResponse("waiting on both workers") },
			// Worker A's update turn: hold the tool round until worker B has
			// posted its update, which a running coordinator receives at its next
			// model boundary, so the next request presents both.
			func(llm.Request) llm.Response {
				close(secondGate)
				adapter.waitForRequests(t, "WORKER-B", 2)
				return jobListResponse("hold")
			},
			func(llm.Request) llm.Response { return agenttest.FinalResponse("told both workers") },
		)
		adapter.script("WORKER-A",
			func(llm.Request) llm.Response {
				awaitSignal(t, coordinatorIdle, "the coordinator to end its turn")
				return updateResponse("first", "FIRST_UPDATE: which table holds the drain cursor?")
			},
			func(llm.Request) llm.Response {
				awaitSignal(t, reportGate, "the marker writes to fail")
				return agenttest.FinalResponse("worker a done")
			},
		)
		adapter.script("WORKER-B",
			func(llm.Request) llm.Response {
				awaitSignal(t, secondGate, "the coordinator's update turn to start")
				return updateResponse("second", "SECOND_UPDATE: and which column?")
			},
			func(llm.Request) llm.Response {
				awaitSignal(t, reportGate, "the marker writes to fail")
				return agenttest.FinalResponse("worker b done")
			},
		)
		root := newMessagingRoot(t, adapter, nil)
		serveSupervisionRootWakes(t, root)
		ctx := tripwireCtx(t)
		if _, err := root.ProcessInput(ctx, "start", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		adapter.waitForRequests(t, "COORD-BRIEF", 3)
		coordinator.Store(requireSoleChildIdle(t, root))
		failingWrites := installAttentionResolutionAppendFailures(t, coordinator.Load(), 2)
		close(coordinatorIdle)
		// The workers are still held, so only a rerun for an update could add a
		// request beyond the five scripted steps. A rerun follows the failed retry
		// at once; the bubble going quiet, and staying quiet through a second of
		// its clock, is the absence this test pins.
		synctest.Wait()
		if got := failingWrites.injectedFailures(); got != 2 {
			t.Fatalf("%d marker writes failed once quiet, want 2", got)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		requests := adapter.requestsFor("COORD-BRIEF")
		if len(requests) != 5 {
			t.Fatalf("the coordinator made %d model requests, want its 5 scripted steps", len(requests))
		}
		if text := messagesText(requests[4].Messages); !strings.Contains(text, "FIRST_UPDATE") || !strings.Contains(text, "SECOND_UPDATE") {
			t.Fatalf("the update turn's later request did not present both updates:\n%s", text)
		}
		releaseReport()
		requireSettledRootReport(t, root)
	})
}

// delegateResolutionAppendFailures fails the delegate journal's next failures
// attention resolution appends, the seam a resolution retry recovers from.
type delegateResolutionAppendFailures struct {
	mu       sync.Mutex
	failures int
	failed   int
}

// injectedFailures is how many resolution appends the fault has failed.
func (f *delegateResolutionAppendFailures) injectedFailures() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.failed
}

// installAttentionResolutionAppendFailures makes sess's delegate journal fail
// the next failures attention resolution appends, then pass them through.
func installAttentionResolutionAppendFailures(t *testing.T, sess *Session, failures int) *delegateResolutionAppendFailures {
	t.Helper()
	c := sess.delegateController
	if c == nil {
		t.Fatal("session has no delegate controller to fault")
	}
	f := &delegateResolutionAppendFailures{failures: failures}
	c.mu.Lock()
	c.appendFault = func(events []delegatestore.Event) error {
		for _, event := range events {
			if event.Kind != delegatestore.EventDelegateAttentionResolved || event.DelegateID != sess.owningDelegateID {
				continue
			}
			f.mu.Lock()
			fail := f.failed < f.failures
			if fail {
				f.failed++
			}
			f.mu.Unlock()
			if fail {
				return errors.New("test: injected attention resolution append failure")
			}
			return nil
		}
		return nil
	}
	c.mu.Unlock()
	t.Cleanup(func() {
		c.mu.Lock()
		c.appendFault = nil
		c.mu.Unlock()
	})
	return f
}

// A subagent's open thread lists its subtree, so a change to a delegate below
// it has to reach that thread too: the grandchild's updates are emitted on the
// middle subagent's own stream as well as the root's, carrying the sessions
// whose threads list the row.
func TestDelegateUpdate_ReachesEachLiveAncestorSubagentThread(t *testing.T) {
	t.Parallel()
	var recorder sessionEventRecorder
	tree := newRealDelegateTree(t, recorder.record)
	middleID := tree.parent.ChildSessionID
	var middleRevisions []uint64
	for _, event := range recorder.snapshot() {
		data, ok := event.Data.(events.DelegateUpdatedData)
		if !ok {
			continue
		}
		switch {
		case event.SessionID == middleID && data.DelegateID == tree.grandchildID:
			middleRevisions = append(middleRevisions, data.ProjectionRevision)
			if data.OwnerSessionID != tree.s.ID() || !slices.Equal(data.AncestorSessionIDs, []string{middleID}) {
				t.Fatalf("grandchild update on the middle stream = owner %q ancestors %v, want owner %q ancestors [%s]", data.OwnerSessionID, data.AncestorSessionIDs, tree.s.ID(), middleID)
			}
		case event.SessionID == middleID || event.SessionID == tree.grandchildSessionID:
			t.Fatalf("an update reached a thread that does not list it: %s on %s's stream", data.DelegateID, event.SessionID)
		}
	}
	if len(middleRevisions) == 0 {
		t.Fatal("no grandchild delegate update reached the middle subagent's stream")
	}
	// The root's stream still carries each grandchild update exactly once, with
	// the same ancestry, so the root thread and the middle thread see the same
	// revisions.
	var rootRevisions []uint64
	for _, data := range drainRootDelegateUpdates(tree.s, tree.grandchildID) {
		if !slices.Equal(data.AncestorSessionIDs, []string{middleID}) {
			t.Fatalf("grandchild update on the root stream has ancestors %v, want [%s]", data.AncestorSessionIDs, middleID)
		}
		rootRevisions = append(rootRevisions, data.ProjectionRevision)
	}
	if !slices.Equal(rootRevisions, middleRevisions) {
		t.Fatalf("grandchild revisions on the root stream %v, on the middle stream %v; want the same updates on both", rootRevisions, middleRevisions)
	}
}

// delegateUpdateCount is how many updates for delegateID the stream of
// sessionID carried in recorded.
func delegateUpdateCount(recorded []events.SessionEvent, sessionID, delegateID string) int {
	n := 0
	for _, event := range recorded {
		if data, ok := event.Data.(events.DelegateUpdatedData); ok && event.SessionID == sessionID && data.DelegateID == delegateID {
			n++
		}
	}
	return n
}

// drainRootDelegateUpdates empties the root's buffered stream and returns its
// updates for delegateID.
func drainRootDelegateUpdates(s *Session, delegateID string) []events.DelegateUpdatedData {
	var out []events.DelegateUpdatedData
	for _, event := range drainPendingEvents(s) {
		if data, ok := event.Data.(events.DelegateUpdatedData); ok && data.DelegateID == delegateID {
			out = append(out, data)
		}
	}
	return out
}

// emitGrandchildRow publishes the grandchild's current row through the
// controller's update path, after letting edit adjust the captured row, and
// returns the descendant events it produced.
func emitGrandchildRow(tree realDelegateTree, recorder *sessionEventRecorder, edit func(*delegateSnapshot)) []events.SessionEvent {
	tree.c.mu.Lock()
	plan := tree.c.capturedPlanLocked(tree.grandchildID)
	tree.c.mu.Unlock()
	if edit != nil {
		edit(&plan.rows[0])
	}
	from := len(recorder.snapshot())
	tree.c.emitDelegateUpdate(plan)
	return recorder.snapshot()[from:]
}

// A released ancestor has no stream to carry the update: a settled change to
// the grandchild after the middle subagent's runtime is released reaches the
// root's thread only, still naming the middle subagent as an ancestor so its
// next thread read lists the row.
func TestDelegateUpdate_ReleasedAncestorGetsNone(t *testing.T) {
	t.Parallel()
	var recorder sessionEventRecorder
	tree := newRealDelegateTree(t, recorder.record)
	c, middleID := tree.c, tree.parent.ChildSessionID
	tree.releaseMiddle(t)
	drainRootDelegateUpdates(tree.s, tree.grandchildID)
	from := len(recorder.snapshot())
	// Only the middle subagent, holding a live lease, may close its child, and
	// a released middle holds none; closing the middle itself leaves the
	// settled grandchild's row unchanged. Journal the closure CloseResumability
	// would, without that authorization, and publish it as it does.
	c.mu.Lock()
	plan, err := c.appendResumabilityClosureLocked(tree.grandchildID, delegatestore.Event{
		Kind:               delegatestore.EventDelegateResumabilityClosed,
		DelegateID:         tree.grandchildID,
		ResumabilityClosed: &delegatestore.ResumabilityClosed{Reason: "test closed"},
	})
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("close grandchild resumability: %v", err)
	}
	c.emitDelegateUpdate(plan)
	if n := delegateUpdateCount(recorder.snapshot()[from:], middleID, tree.grandchildID); n != 0 {
		t.Fatalf("released middle subagent's stream carried %d grandchild updates, want none", n)
	}
	root := drainRootDelegateUpdates(tree.s, tree.grandchildID)
	if len(root) != 1 || root[0].Resumable || !slices.Equal(root[0].AncestorSessionIDs, []string{middleID}) {
		t.Fatalf("root's grandchild updates = %+v, want one closed row with ancestors [%s]", root, middleID)
	}
}

// Current delegates are all owned by the root, so the owner stream and an
// ancestor stream never coincide. A row whose owner is its parent subagent's
// session (the shape runtimeForDelegateOwnerLocked still serves) makes them
// the same stream, which must carry the update once.
func TestDelegateUpdate_ParentOwnedRowReachesItsOwnerOnce(t *testing.T) {
	t.Parallel()
	var recorder sessionEventRecorder
	tree := newRealDelegateTree(t, recorder.record)
	middleID := tree.parent.ChildSessionID
	emitted := emitGrandchildRow(tree, &recorder, func(row *delegateSnapshot) {
		row.descriptor.OwnerSessionID = middleID
	})
	if n := delegateUpdateCount(emitted, middleID, tree.grandchildID); n != 1 {
		t.Fatalf("parent-owned grandchild update reached its owner's stream %d times, want once", n)
	}
}
