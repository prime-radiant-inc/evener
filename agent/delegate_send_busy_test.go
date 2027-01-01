package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	toolpkg "primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

func busyErrorOf(t *testing.T, err error) delegateBusyError {
	t.Helper()
	if !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("error = %v, want target busy", err)
	}
	busy, ok := errors.AsType[delegateBusyError](err)
	if !ok {
		t.Fatalf("target busy error %v carries no reason", err)
	}
	return busy
}

// Every reachable refusal says why, so the model can choose between waiting
// and changing course.
func TestDelegateSendTargetBusyCarriesReason(t *testing.T) {
	t.Parallel()

	t.Run("finalizing carries a retry-after", func(t *testing.T) {
		t.Parallel()
		held := holdDelegateFinalizing(t)
		defer held.release()
		ceiling := 50 * time.Millisecond
		updateSessionTestConfig(held.s, func(cfg *testConfig) { cfg.delegateFinalizationWaitCeiling = &ceiling })
		outcome := (delegateRuntime{owner: held.s}).send(context.Background(), held.delegateID, "ping", 60_000)
		busy := busyErrorOf(t, outcome.result.Err)
		if busy.reason != delegateBusyFinalizing {
			t.Fatalf("reason = %q, want %q", busy.reason, delegateBusyFinalizing)
		}
		if busy.guidance() != delegateBusyRetryShortly || busy.retryAfter <= 0 {
			t.Fatalf("guidance = %v retryAfter = %v, want a delayed retry", busy.guidance(), busy.retryAfter)
		}
	})

	t.Run("concurrent send", func(t *testing.T) {
		t.Parallel()
		c, _ := newDelegateControllerTestHarness(t, 2, 2)
		seedDelegateControllerIdle(t, c, "dlg_target", "")
		actor := rootDelegateActor(c.rootSessionID)
		first, err := c.ReserveStart(actor, "dlg_target")
		if err != nil {
			t.Fatalf("first ReserveStart: %v", err)
		}
		defer func() { _ = c.AbortStart(first) }()
		_, err = c.ReserveStart(actor, "dlg_target")
		if busy := busyErrorOf(t, err); busy.reason != delegateBusyConcurrentSend {
			t.Fatalf("reason = %q, want %q", busy.reason, delegateBusyConcurrentSend)
		}
	})

	t.Run("busy child the controller cannot see", func(t *testing.T) {
		t.Parallel()
		held := holdDelegateReleasedByTheController(t)
		defer held.release()
		held.child.mu.Lock()
		held.child.driving = true
		held.child.mu.Unlock()
		defer func() {
			held.child.mu.Lock()
			held.child.driving = false
			held.child.mu.Unlock()
		}()
		outcome := (delegateRuntime{owner: held.s}).send(context.Background(), held.delegateID, "ping", 0)
		if busy := busyErrorOf(t, outcome.result.Err); busy.reason != delegateBusyConcurrentSend {
			t.Fatalf("reason = %q, want %q", busy.reason, delegateBusyConcurrentSend)
		}
	})

	t.Run("stopping", func(t *testing.T) {
		t.Parallel()
		c, _ := newDelegateControllerTestHarness(t, 2, 2)
		seedDelegateControllerIdle(t, c, "dlg_target", "")
		c.mu.Lock()
		c.durable["dlg_target"].PendingStopSeq = 1
		c.mu.Unlock()
		_, err := c.ReserveStart(rootDelegateActor(c.rootSessionID), "dlg_target")
		if busy := busyErrorOf(t, err); busy.reason != delegateBusyStopping {
			t.Fatalf("reason = %q, want %q", busy.reason, delegateBusyStopping)
		}
	})

	t.Run("reclaiming is a delayed retry, not a wait for notification", func(t *testing.T) {
		t.Parallel()
		c, _ := newDelegateControllerTestHarness(t, 2, 2)
		seedDelegateControllerIdle(t, c, "dlg_target", "")
		c.mu.Lock()
		c.reclaiming["dlg_target"] = 1
		c.mu.Unlock()
		_, err := c.ReserveStart(rootDelegateActor(c.rootSessionID), "dlg_target")
		busy := busyErrorOf(t, err)
		if busy.reason != delegateBusyReclaiming {
			t.Fatalf("reason = %q, want %q", busy.reason, delegateBusyReclaiming)
		}
		if busy.guidance() != delegateBusyRetryShortly || busy.retryAfter <= 0 {
			t.Fatalf("guidance = %v retryAfter = %v, want a delayed retry", busy.guidance(), busy.retryAfter)
		}
	})

	t.Run("not resumable is permanent", func(t *testing.T) {
		t.Parallel()
		c, _ := newDelegateControllerTestHarness(t, 2, 2)
		seedDelegateControllerIdle(t, c, "dlg_target", "")
		c.mu.Lock()
		c.durable["dlg_target"].Resumable = false
		c.mu.Unlock()
		_, err := c.ReserveStart(rootDelegateActor(c.rootSessionID), "dlg_target")
		busy := busyErrorOf(t, err)
		if busy.reason != delegateBusyNotResumable {
			t.Fatalf("reason = %q, want %q", busy.reason, delegateBusyNotResumable)
		}
		if busy.guidance() != delegateBusyDoNotRetry || busy.retryAfter != 0 {
			t.Fatalf("guidance = %v retryAfter = %v, want no retry", busy.guidance(), busy.retryAfter)
		}
	})

	t.Run("running delegate is a delayed retry", func(t *testing.T) {
		t.Parallel()
		c, _ := newDelegateControllerTestHarness(t, 2, 2)
		seedDelegateControllerRunning(t, c, "dlg_target", "")
		_, err := c.ReserveStart(rootDelegateActor(c.rootSessionID), "dlg_target")
		busy := busyErrorOf(t, err)
		if busy.reason != delegateBusyConcurrentSend || busy.guidance() != delegateBusyRetryShortly || busy.retryAfter <= 0 {
			t.Fatalf("reason = %q guidance = %v retryAfter = %v, want concurrent_send delayed retry", busy.reason, busy.guidance(), busy.retryAfter)
		}
	})

	t.Run("lane handoff is a delayed retry", func(t *testing.T) {
		t.Parallel()
		c, _ := newDelegateControllerTestHarness(t, 2, 2)
		seedDelegateControllerIdle(t, c, "dlg_target", "")
		c.mu.Lock()
		if c.laneHandoffs == nil {
			c.laneHandoffs = map[string]struct{}{}
		}
		c.laneHandoffs["dlg_target"] = struct{}{}
		c.mu.Unlock()
		_, err := c.ReserveStart(rootDelegateActor(c.rootSessionID), "dlg_target")
		busy := busyErrorOf(t, err)
		if busy.reason != delegateBusyLaneHandoff || busy.guidance() != delegateBusyRetryShortly || busy.retryAfter <= 0 {
			t.Fatalf("reason = %q guidance = %v retryAfter = %v, want lane_handoff delayed retry", busy.reason, busy.guidance(), busy.retryAfter)
		}
	})

	t.Run("closing", func(t *testing.T) {
		t.Parallel()
		c, _ := newDelegateControllerTestHarness(t, 2, 2)
		seedDelegateControllerIdle(t, c, "dlg_target", "")
		c.mu.Lock()
		c.closing = true
		c.mu.Unlock()
		_, err := c.ReserveStart(rootDelegateActor(c.rootSessionID), "dlg_target")
		busy := busyErrorOf(t, err)
		if busy.reason != delegateBusyClosing || busy.guidance() != delegateBusyDoNotRetry {
			t.Fatalf("reason = %q guidance = %v, want closing with no retry", busy.reason, busy.guidance())
		}
	})
}

func TestWithBusyReasonTypesOnlyUntypedBusy(t *testing.T) {
	t.Parallel()
	if busy := busyErrorOf(t, withBusyReason(errDelegateTargetBusy)); busy.reason != delegateBusyConcurrentSend {
		t.Fatalf("untyped busy reason = %q, want %q", busy.reason, delegateBusyConcurrentSend)
	}
	stopping := busyBecause(delegateBusyStopping)
	if busy := busyErrorOf(t, withBusyReason(stopping)); busy.reason != delegateBusyStopping {
		t.Fatalf("typed busy reason = %q, want it kept", busy.reason)
	}
	other := errors.New("boom")
	if got := withBusyReason(other); !errors.Is(got, other) {
		t.Fatalf("non-busy error = %v, want it unchanged", got)
	}
}

// Only a finalizing delegate is guaranteed to notify the parent when the
// refusal clears; every other reason is a delayed retry.
func TestDelegateBusyGuidanceMatchesWhatHappensNext(t *testing.T) {
	t.Parallel()
	for _, reason := range []delegateBusyReason{delegateBusyStopping, delegateBusyConcurrentSend, delegateBusyReclaiming, delegateBusyLaneHandoff} {
		busy := busyErrorOf(t, busyBecause(reason))
		if busy.guidance() != delegateBusyRetryShortly || busy.retryAfter <= 0 {
			t.Fatalf("%s: guidance = %v retryAfter = %v, want a delayed retry", reason, busy.guidance(), busy.retryAfter)
		}
	}
	finalizing := busyErrorOf(t, finalizationOutwaited())
	if finalizing.guidance() != delegateBusyRetryShortly || finalizing.retryAfter <= 0 {
		t.Fatalf("finalizing guidance = %v retryAfter = %v, want a delayed retry", finalizing.guidance(), finalizing.retryAfter)
	}
	for _, reason := range []delegateBusyReason{delegateBusyClosing, delegateBusyNotResumable} {
		busy := busyErrorOf(t, busyBecause(reason))
		if busy.guidance() != delegateBusyDoNotRetry || busy.retryAfter != 0 {
			t.Fatalf("%s: guidance = %v retryAfter = %v, want no retry", reason, busy.guidance(), busy.retryAfter)
		}
	}
}

// delegate_send reaches only a session's own delegates. Naming the parent with
// to="caller" gets an invalid_request error that points at communicate, and
// nothing reaches the parent. A root session gets the same error.
func TestDelegateSendRejectsTheCallerRoute(t *testing.T) {
	t.Parallel()
	const wantOutput = `invalid_request: delegate_send reaches only your own delegates; to message your parent, call communicate with next="send_and_continue"`

	t.Run("delegate", func(t *testing.T) {
		t.Parallel()
		c, _ := newDelegateControllerTestHarness(t, 2, 2)
		seedDelegateControllerRunning(t, c, "dlg_parent", "")
		seedDelegateControllerRunning(t, c, "dlg_child", "dlg_parent")
		parentFS := afero.NewMemMapFs()
		attachDelegateSteerRuntime(t, c, "dlg_parent", parentFS)
		child := attachDelegateSteerRuntime(t, c, "dlg_child", afero.NewMemMapFs())
		child.id = "child-dlg_child"
		child.stateDir = t.TempDir()
		child.delegateController = c
		child.delegateRootSessionID = "root-session"
		child.owningDelegateID = "dlg_child"
		child.reg = toolpkg.NewRegistry()
		if err := registerDelegateTool(child.reg, child); err != nil {
			t.Fatalf("register stable delegate tool: %v", err)
		}
		ctx := context.WithValue(context.Background(), delegateRunLeaseContextKey{}, delegateLease{delegateID: "dlg_child", generation: 1})
		call := executeCallerSend(ctx, t, child)
		if !call.IsError || call.Output != wantOutput {
			t.Fatalf("caller send = error:%v output:%q, want error %q", call.IsError, call.Output, wantOutput)
		}
		if entries := decodeTranscriptEntries(t, parentFS, "/dlg_parent.jsonl"); len(entries) != 0 {
			t.Fatalf("parent transcript = %#v, want nothing delivered", entries)
		}
		c.mu.Lock()
		steers := len(c.live["dlg_parent"].pendingSteers)
		c.mu.Unlock()
		if steers != 0 {
			t.Fatalf("parent pending steers = %d, want none", steers)
		}
	})

	t.Run("root", func(t *testing.T) {
		t.Parallel()
		c, _ := newDelegateControllerTestHarness(t, 2, 2)
		writer, err := transcript.NewWriterWithFS(afero.NewMemMapFs(), "/root.jsonl", transcript.Header{SessionID: "root-session"})
		if err != nil {
			t.Fatalf("create root transcript: %v", err)
		}
		t.Cleanup(func() { _ = writer.Close() })
		root := &Session{
			id:                    "root-session",
			stateDir:              t.TempDir(),
			delegateController:    c,
			delegateRootSessionID: "root-session",
			reg:                   toolpkg.NewRegistry(),
		}
		root.attachTranscript(writer, nil)
		c.rootRuntime = root
		if err := registerDelegateTool(root.reg, root); err != nil {
			t.Fatalf("register root stable delegate tool: %v", err)
		}
		call := executeCallerSend(context.Background(), t, root)
		if !call.IsError || call.Output != wantOutput {
			t.Fatalf("root caller send = error:%v output:%q, want error %q", call.IsError, call.Output, wantOutput)
		}
		if queue := root.SteeringQueueSnapshot(); len(queue) != 0 {
			t.Fatalf("root steering queue = %#v, want nothing queued", queue)
		}
	})
}

func executeCallerSend(ctx context.Context, t *testing.T, s *Session) toolpkg.ExecResult {
	t.Helper()
	args, err := json.Marshal(map[string]any{"to": watch.Caller, "content": "need the schema"})
	if err != nil {
		t.Fatal(err)
	}
	return s.reg.ExecuteCall(ctx, s.env, llm.ToolCallData{ID: "caller-send", Name: "delegate_send", Arguments: args})
}

// A send without an owner or controller is refused before any delegate lookup.
func TestDelegateRuntimeSend_NilOwner(t *testing.T) {
	t.Parallel()
	var runtime delegateRuntime
	outcome := runtime.send(context.Background(), "dlg_1", "hello", 0)
	if outcome.result.Err == nil {
		t.Fatal("expected error for nil owner")
	}
}

func TestDelegateRuntimeSend_NilController(t *testing.T) {
	t.Parallel()
	runtime := delegateRuntime{owner: &Session{}}
	outcome := runtime.send(context.Background(), "dlg_1", "hello", 0)
	if outcome.result.Err == nil {
		t.Fatal("expected error for nil controller")
	}
}

// A send that names no delegate or carries no message is refused as a malformed
// request: it is not looked up as an unknown target and never wakes the delegate.
func TestDelegateRuntimeSend_RefusesMissingArguments(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("woken by an empty message") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	runtime := delegateRuntime{owner: root}
	if err := runtime.send(context.Background(), "", "hello", 0).result.Err; err == nil || errors.Is(err, errDelegateNotControllable) {
		t.Fatalf("send without a delegate id = %v, want a malformed-request refusal", err)
	}
	if err := runtime.send(context.Background(), fixture.delegateID, "", 0).result.Err; err == nil {
		t.Fatal("send without a message was accepted")
	}
	if sub := root.subagents.get(fixture.childID); sub != nil {
		t.Fatal("a refused send brought the delegate's runtime up")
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

// holdDelegateReleasedByTheController holds a delegate finalizing, with its
// child published, and reports the tail done to the controller: the
// controller admits a start while the child's own finalize tail is still
// held. The caller defers release.
func holdDelegateReleasedByTheController(t *testing.T) finalizingDelegate {
	t.Helper()
	held := holdDelegateFinalizing(t)
	ready := false
	defer func() {
		if !ready {
			held.release()
		}
	}()
	if held.child == nil {
		t.Fatal("the held delegate's child was never published")
	}
	lease := delegateLease{delegateID: held.delegateID, generation: delegateAggregateSnapshot(t, held.s.delegateController, held.delegateID).Generation}
	reportFinalizeTailDone(t, held.s.delegateController, lease, held.child.sess)
	ready = true
	return held
}

// A send failure publishes the adopted runtime to waiting rebuilders, while an
// earlier restore failure publishes its cause.
func TestDelegateSendFailurePublishesRestoredRuntimeAfterAdoption(t *testing.T) {
	type restored struct {
		sub *subagent
		err error
	}
	t.Run("unadopted restore failure publishes the cause", func(t *testing.T) {
		fixture := newColdDelegateFixture(t, "")
		root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
		if err != nil {
			t.Fatalf("restore root: %v", err)
		}
		defer root.Close()
		wantErr := errors.New("injected cold restore failure")
		entered := make(chan struct{})
		releaseCtx, release := context.WithCancel(context.Background())
		defer release()
		root.cfg.testOnly.sessionInitFault = func(point string) error {
			if point == "builtin_agents" {
				close(entered)
				<-releaseCtx.Done()
				return wantErr
			}
			return nil
		}
		sendDone := make(chan delegateSendOutcome, 1)
		go func() {
			sendDone <- (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "unadopted failure", 0)
		}()
		select {
		case <-entered:
		case outcome := <-sendDone:
			release()
			t.Fatalf("send returned before reaching the restore failure hook: %+v", outcome.result)
		case <-time.After(testwait.Budget(t)):
			release()
			t.Fatal("send neither reached the restore failure hook nor returned")
		}
		_, pending, leader, err := root.subagents.beginReconstruction(fixture.childID)
		if err != nil || leader || pending == nil {
			release()
			t.Fatalf("join pending reconstruction = pending:%v leader:%v err:%v, want waiter", pending, leader, err)
		}
		waitDone := make(chan restored, 1)
		go func() {
			sub, waitErr := pending.Wait()
			waitDone <- restored{sub: sub, err: waitErr}
		}()
		release()
		outcome := testwait.Receive(t, "send failure outcome", sendDone)
		got := testwait.Receive(t, "restore failure publication", waitDone)
		if outcome.result.Err == nil || !errors.Is(outcome.result.Err, wantErr) {
			t.Fatalf("send outcome error = %v, want restore failure", outcome.result.Err)
		}
		if got.sub != nil || !errors.Is(got.err, wantErr) {
			t.Fatalf("waiter publication = child:%v err:%v, want restore failure", got.sub, got.err)
		}
	})
	t.Run("adopted execution failure publishes the runtime", func(t *testing.T) {
		fixture := newColdDelegateFixture(t, "")
		root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
		if err != nil {
			t.Fatalf("restore root: %v", err)
		}
		defer root.Close()
		entered := make(chan struct{})
		releaseCtx, release := context.WithCancel(context.Background())
		defer release()
		root.delegateRestoreBeforeSideEffects = func(*Session) {
			close(entered)
			<-releaseCtx.Done()
		}
		updateSessionTestConfig(root, func(cfg *testConfig) {
			cfg.delegateSendChildResolved = func(sub *subagent) {
				sub.mu.Lock()
				sub.driving = true
				sub.mu.Unlock()
			}
		})
		sendDone := make(chan delegateSendOutcome, 1)
		go func() {
			sendDone <- (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "adopted failure", 0)
		}()
		select {
		case <-entered:
		case outcome := <-sendDone:
			release()
			t.Fatalf("send returned before reaching the adopted failure hook: %+v", outcome.result)
		case <-time.After(testwait.Budget(t)):
			release()
			t.Fatal("send neither reached the adopted failure hook nor returned")
		}
		adopted := root.subagents.get(fixture.childID)
		if adopted == nil || adopted.sess == nil {
			release()
			t.Fatal("restored runtime was not admitted before the failure")
		}
		defer func() {
			adopted.mu.Lock()
			adopted.driving = false
			adopted.mu.Unlock()
		}()
		_, pending, leader, err := root.subagents.beginReconstruction(fixture.childID)
		if err != nil || leader || pending == nil {
			release()
			t.Fatalf("join pending reconstruction = pending:%v leader:%v err:%v, want waiter", pending, leader, err)
		}
		waitDone := make(chan restored, 1)
		go func() {
			sub, waitErr := pending.Wait()
			waitDone <- restored{sub: sub, err: waitErr}
		}()
		release()
		outcome := testwait.Receive(t, "adopted failure send outcome", sendDone)
		got := testwait.Receive(t, "adopted runtime publication", waitDone)
		if outcome.result.Err == nil {
			t.Fatal("adopted failure send reported no error")
		}
		if got.sub != adopted || got.err != nil {
			t.Fatalf("waiter publication = child:%p err:%v, want adopted runtime", got.sub, got.err)
		}
	})
}
