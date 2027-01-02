package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"primeradiant.com/evener/agent/internal/supervision/jobmgr"
	"runtime"
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	tooldefs "primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// TestWatchSendDeliveredLockedFlipsOnSettle proves the delivered() oracle: a
// delivery ID is absent until its watch-send settles delivered, then present.
// This is the predicate the self-influence depth metric consults so a
// coalesced-away (never delivered) predecessor cannot inflate depth.

func TestJobWatchCreateSelfSourceFormatsSource(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	res, err := jobWatchTool(sess, map[string]any{
		"operation": "create",
		"source":    "self",
		"events":    []any{"job.notification"},
	}, jobToolResultDefaultMaxChar)
	if err != nil {
		t.Fatalf("jobWatchTool returned error: %v", err)
	}
	state := res.(tooldefs.StateResult).State.(watch.ToolResult)
	if state.Source != "self" {
		t.Fatalf("Source = %q, want self", state.Source)
	}
}

// TestJobWatchSelfSourceSelfKindInstalls: watching your own assistant.tool events
// with delivery back to yourself is allowed under the breaker policy — the
// create-time loop guard is gone; the runtime breaker bounds the loop.
func TestJobWatchSelfSourceSelfKindInstalls(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	res, err := jobWatchTool(sess, map[string]any{
		"operation": "create",
		"source":    "self",
		"events":    []any{"assistant.tool"},
	}, jobToolResultDefaultMaxChar)
	if err != nil {
		t.Fatalf("jobWatchTool: %v, want self-watch install under the breaker policy", err)
	}
	state := res.(tooldefs.StateResult).State.(watch.ToolResult)
	if !state.Watching {
		t.Fatalf("watch state = %+v, want watching", state)
	}
}

// newCallerSendWatchSession builds a session whose scripted provider runs one
// tool round and then communicates "done", and installs a
// caller-send watch on the given event kind BEFORE the turn is driven.
func newCallerSendWatchSession(t *testing.T, watchEvent string) *Session {
	t.Helper()
	// StateDir mirrors the persisted-session incident shape: in the pre-mailbox
	// design a caller watch-send on a transcript-backed session re-locked
	// responseSideEffectsMu under the emit and wedged the loop. Observation is now
	// persist-only (it enqueues a wake token, never delivers), so this drives the
	// same firing path and proves the wedge is gone.
	sess := newSession(t,
		withSteps(
			func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(shellExecCall("s1")) },
			func(req llm.Request) llm.Response { return agenttest.FinalResponse("done") },
		),
		withConfig(SessionConfig{StateDir: t.TempDir()}),
	)

	// Install the caller-send watch directly (below the configureWatch arg-shape
	// layer) so this test exercises the live firing+delivery path: we need a
	// caller-send watch on jm.watches (target=caller, send.to=caller on a
	// self-generated kind) so driveWithWatchdog drives onSessionEvent ->
	// recordWatchSendsAndKick -> token -> drain. This direct install mirrors exactly
	// what configureWatch builds and installs for this shape.
	installWatchBelowValidation(t, sess.jobManager, watch.Request{
		Target: "caller",
		Events: []string{watchEvent},
		Send:   &watch.Send{To: "caller"},
	})
	return sess
}

// assertToolRoundPersisted fails unless the session history carries both the
// assistant turn that issued the tool call and the TOOL_RESULTS turn that
// recorded its result. The deadlock incident lost the TOOL_RESULTS, so the
// tool-result turn is the load-bearing assertion.
func assertToolRoundPersisted(t *testing.T, sess *Session) {
	t.Helper()
	sess.mu.Lock()
	history := append([]schema.Turn(nil), sess.history...)
	sess.mu.Unlock()

	var sawAssistantToolCall, sawToolResults bool
	for _, turn := range history {
		switch turn.Kind {
		case schema.TurnAssistant:
			for _, part := range turn.Message.Content {
				if part.Kind == llm.ContentToolCall && part.ToolCall != nil && part.ToolCall.Name == "exec_command" {
					sawAssistantToolCall = true
				}
			}
		case schema.TurnToolResults:
			sawToolResults = true
		}
	}
	if !sawAssistantToolCall {
		t.Fatalf("history missing assistant exec_command tool call; kinds=%s", turnKinds(history))
	}
	if !sawToolResults {
		t.Fatalf("history missing TOOL_RESULTS turn (incident lost tool results); kinds=%s", turnKinds(history))
	}
}

// driveWithWatchdog runs ProcessInput in a goroutine and fails with a full
// stack dump if the turn does not complete within 30s. A watch-send deadlock
// (the pre-mailbox bug, where observation re-locked responseSideEffectsMu under
// the emit) would wedge the loop goroutine, which the stack dump makes visible.
func driveWithWatchdog(t *testing.T, sess *Session) {
	t.Helper()
	ctx := context.Background()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = sess.ProcessInput(ctx, "run the tool", nil)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		buf := make([]byte, 1<<20)
		t.Fatalf("session wedged (watch-send deadlock):\n%s", buf[:runtime.Stack(buf, true)])
	}
}

// stableWatchDeliveryReceiptIDs lists the delivery ids the controller still
// holds a delivery receipt for. A receipt fences a delegate stop until it
// completes, so one that outlives its frame stalls closing the tree.
func stableWatchDeliveryReceiptIDs(c *delegateTreeController) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var ids []string
	for _, receipt := range c.watchDeliveries {
		ids = append(ids, receipt.deliveryID)
	}
	slices.Sort(ids)
	return ids
}

// shellExecCall builds an exec_command (OpenAI-mapped "shell") tool call.
func shellExecCall(id string) llm.ToolCallData {
	raw, _ := json.Marshal(map[string]any{
		"command":     "echo ok",
		"description": "filler",
	})
	return llm.ToolCallData{ID: id, Name: "exec_command", Arguments: raw, Type: "function"}
}

func FuzzWatchPendingStateProgram(f *testing.F) {
	f.Add(byte(0))
	f.Add(byte(1))
	f.Fuzz(func(t *testing.T, variant byte) {
		fixture := newStableWatchRuntimeFixture(t, nil)
		onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{
			Message: fmt.Sprintf("pending-%d", variant),
		})

		pending := fixture.sourceJM.PendingWatchSendDeliveries()
		if len(pending) != 1 {
			t.Fatalf("stable pending deliveries = %d, want 1", len(pending))
		}
		state := pending[0].State
		if !state.StableReceiver || state.SourceDelegateID != "dlg_source" || state.SourceDelegateGeneration != 1 {
			t.Fatalf("stable pending identity = %#v", state)
		}
	})
}

// --- moved from job_watch_timers_branches_test.go ---

func TestRecordWatchSendRunawayFuseSeesEveryExchangeAcrossCoalescing(t *testing.T) {
	t.Parallel()
	// Ten matches per exchange: the last is the one the receiver takes.
	const perExchange = 10
	// run drives the loop against one rail. Each exchange descends from the
	// frame the previous exchange delivered, the way a loop's next trigger
	// carries the reply it answered. Every exchange but the last is delivered,
	// so the cap's worth of delivered ancestors exists before the crossing
	// match.
	run := func(fire func(base *provenance.Causal) bool, deliverHead func() *provenance.Causal, readDepth func(base *provenance.Causal) (depth, fires int)) {
		t.Helper()
		var base *provenance.Causal
		for exchange := range jobmgr.RunawaySelfInfluenceDepth {
			for range perExchange {
				if !fire(base) {
					t.Fatalf("exchange %d was dropped below the cap", exchange)
				}
			}
			base = deliverHead()
		}
		// The next exchange's first match crosses the cap and must be dropped
		// as a runaway, so the loop stops instead of outliving the guard.
		if fire(base) {
			depth, fires := readDepth(base)
			t.Fatalf("the match past the cap persisted (fuseDepth=%d over %d fire entries), want a runaway drop", depth, fires)
		}
	}
	// fireOn records one match against watchID the way the send rail does: snapshot
	// the frame, classify the lineage, then persist it.
	fireOn := func(jm *jobmgr.Manager, watchID string) func(*provenance.Causal) bool {
		return func(base *provenance.Causal) bool {
			_, ok, err := jm.TestRecordWatchSend(watchID, "caller", "test", events.SessionEvent{SessionID: jm.SessionID(), Provenance: provenance.Clone(base)})
			if err != nil {
				t.Fatalf("record match: %v", err)
			}
			return ok
		}
	}
	readDepth := func(jm *jobmgr.Manager, watchID string) func(*provenance.Causal) (int, int) {
		return func(base *provenance.Causal) (depth, fires int) {
			depth = jm.TestFuseDepth(watchID, base)
			if base != nil {
				fires = len(base.FireKeys)
			}
			return depth, fires
		}
	}

	t.Run("loose receiver", func(t *testing.T) {
		jm := newTestJM(t)
		watchID, err := jm.TestInstallWatchBelowValidation(watch.Request{Target: "caller", Events: []string{"assistant.message"}, Send: &watch.Send{To: "dlg_obs"}})
		if err != nil {
			t.Fatal(err)
		}
		deliverHead := func() *provenance.Causal {
			pending := jm.PendingWatchSendDeliveries()
			if len(pending) == 0 {
				t.Fatal("no pending frame to deliver")
			}
			delivered := provenance.Clone(pending[0].State.Provenance)
			if err := jm.TestSettleWatchSendDelivered(pending[0].State.Key.WatchID, pending[0].State); err != nil {
				t.Fatalf("settle head: %v", err)
			}
			return delivered
		}
		run(fireOn(jm, watchID), deliverHead, readDepth(jm, watchID))
	})

	t.Run("stable receiver", func(t *testing.T) {
		fixture := newStableWatchRuntimeFixture(t, nil)
		jm := fixture.sourceJM
		watchID := fixture.onlyWatchID(t)
		storedWatches, err := jm.Store().LoadWatches()
		if err != nil {
			t.Fatal(err)
		}
		if rec := storedWatches[watchID]; rec == nil || rec.SendTo != watch.StableReceiverTarget {
			t.Fatal("test premise broken: the fixture's watch is not a stable receiver")
		}
		deliverHead := func() *provenance.Causal {
			pending := jm.PendingWatchSendDeliveries()
			if len(pending) == 0 {
				t.Fatal("no pending frame to deliver")
			}
			delivered := provenance.Clone(pending[0].State.Provenance)
			if _, err := jm.DrainWatchSends(""); err != nil {
				t.Fatalf("deliver head: %v", err)
			}
			if jm.TestHasStableWatchReceipt(pending[0].State.DeliveryID) {
				t.Fatal("the delivered head kept its receipt")
			}
			return delivered
		}
		run(fireOn(jm, watchID), deliverHead, readDepth(jm, watchID))
	})
}

// TestSelfDeliveryWatchShapesInstall covers the self-delivery watch shapes the
// removed create-time forbid used to reject: any watch whose resolved event kinds
// include a self-generated kind (assistant.tool/communicate, including via "*")
// AND whose delivery returns to the generating session (send omitted or
// send.to=caller). configureWatch now ACCEPTS every one of these — the send
// path is bounded at runtime by the depth fuse in recordWatchSend, and the
// no-send path by the watch's every setting, instead of a create-time forbid.

func TestCallerSendWatchDoesNotDeadlockOnCommunicateEvents(t *testing.T) {
	t.Parallel()
	sess := newCallerSendWatchSession(t, "communicate")
	driveWithWatchdog(t, sess)
	assertToolRoundPersisted(t, sess)
}

func TestCallerSendWatchDoesNotDeadlockOnToolEvents(t *testing.T) {
	t.Parallel()
	sess := newCallerSendWatchSession(t, "assistant.tool")
	driveWithWatchdog(t, sess)
	assertToolRoundPersisted(t, sess)
}

// requireOnlyStableWatchReceipts fails unless the controller holds delivery
// receipts for exactly ids.
func requireOnlyStableWatchReceipts(t *testing.T, fixture *stableWatchRuntimeFixture, ids ...string) {
	t.Helper()
	want := slices.Sorted(slices.Values(ids))
	if got := stableWatchDeliveryReceiptIDs(fixture.controller); !slices.Equal(got, want) {
		t.Fatalf("delivery receipts = %v, want only %v", got, want)
	}
}

// stableWatchSettlementRetrying reports whether deliveryID is queued for the
// settlement retry.
func stableWatchSettlementRetrying(jm *jobmgr.Manager, deliveryID string) bool {
	hasRetry, _, _ := jm.TestWatchSendStatus(deliveryID)
	return hasRetry
}

// requireSettlementRetryAcknowledges runs the settlement retry and requires it
// to acknowledge accepted, leaving only pending's receipt.
func requireSettlementRetryAcknowledges(t *testing.T, fixture *stableWatchRuntimeFixture, accepted, pending jobstore.WatchSendState) {
	t.Helper()
	if _, err := fixture.sourceJM.TestRetryStableWatchSettlements(); err != nil {
		t.Fatalf("settlement retry: %v", err)
	}
	if !fixture.sourceJM.TestWatchSendDelivered(accepted.DeliveryID) {
		t.Fatal("the retry did not acknowledge the accepted frame")
	}
	requireOnlyStableWatchReceipts(t, fixture, pending.DeliveryID)
}

// When a second frame coalesces over a stable-receiver frame that is still
// pending, the superseded frame's delivery receipt must be released with it:
// only the frame that will be delivered keeps one. Otherwise the orphaned
// receipt fences the receiver's stop forever, and closing the root waits out
// the close budget.

func TestCoalescedStableWatchFrameReleasesSupersededReceipt(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "first"})
	first := fixture.requireOnePending(t).State
	onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "second"})
	second := fixture.requireOnePending(t).State
	if second.DeliveryID == first.DeliveryID {
		t.Fatalf("coalesced frame kept delivery id %s", first.DeliveryID)
	}
	requireOnlyStableWatchReceipts(t, fixture, second.DeliveryID)
}

// A deliverer already handing off the first frame when the second coalesces
// over it keeps the first receipt through the supersede, then stands down
// without an error and releases it: the newer frame carries the content on.

func TestInFlightSupersededStableWatchFrameStandsDown(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "first"})
	first := fixture.requireOnePending(t).State
	if !fixture.sourceJM.TestClaimWatchSendDelivery(first.DeliveryID) {
		t.Fatal("claim first frame")
	}
	onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "second"})
	second := fixture.requireOnePending(t).State
	if got := stableWatchDeliveryReceiptIDs(fixture.controller); len(got) != 2 {
		t.Fatalf("the in-flight first frame lost its receipt at the supersede: %v", got)
	}
	delivered, err := fixture.sourceJM.TestDeliverStableWatchSend(first.Key.WatchID, first)
	fixture.sourceJM.TestReleaseWatchSendDeliveryClaim(first.DeliveryID)
	if delivered || err != nil {
		t.Fatalf("superseded deliverer: delivered=%t err=%v, want a quiet stand-down", delivered, err)
	}
	requireOnlyStableWatchReceipts(t, fixture, second.DeliveryID)
}

// A deliverer that claimed the first frame and then exits early, because the
// frame stopped being the current pending one, releases the receipt with its
// claim: the coalescing commit left the receipt to it.

func TestSupersededStableWatchReceiptReleasesWithEarlyExitClaim(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "first"})
	first := fixture.requireOnePending(t).State
	if !fixture.sourceJM.TestClaimWatchSendDelivery(first.DeliveryID) {
		t.Fatal("claim first frame")
	}
	onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "second"})
	second := fixture.requireOnePending(t).State
	if fixture.sourceJM.TestIsCurrentPendingWatchSend(fixture.onlyWatchID(t), first) {
		t.Fatal("first frame still current after the coalesce")
	}
	fixture.sourceJM.TestReleaseWatchSendDeliveryClaim(first.DeliveryID)
	requireOnlyStableWatchReceipts(t, fixture, second.DeliveryID)
}

// When the replacement is delivered before the superseded deliverer reaches
// its durable check, there is no pending frame left for the key at all. The
// superseded deliverer still stands down without a staleness error, and its
// receipt goes with its claim, leaving none behind.

func TestSupersededStableWatchDelivererAfterReplacementDelivered(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	_ = fixture.onlyWatchID(t)
	onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "first"})
	first := fixture.requireOnePending(t).State
	if !fixture.sourceJM.TestClaimWatchSendDelivery(first.DeliveryID) {
		t.Fatal("claim first frame")
	}
	onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "second"})
	second := fixture.requireOnePending(t).State
	if delivered, err := fixture.sourceJM.TestDeliverPendingWatchSend(second.Key.WatchID, second, false); !delivered || err != nil {
		t.Fatalf("deliver replacement: delivered=%t err=%v", delivered, err)
	}
	delivered, err := fixture.sourceJM.TestDeliverStableWatchSend(first.Key.WatchID, first)
	fixture.sourceJM.TestReleaseWatchSendDeliveryClaim(first.DeliveryID)
	if delivered || err != nil {
		t.Fatalf("superseded deliverer: delivered=%t err=%v, want a quiet stand-down", delivered, err)
	}
	requireOnlyStableWatchReceipts(t, fixture)
}

// The replacement frame is durable before its runtime commit marks the
// claimed first frame superseded. A deliverer of the first frame that reaches
// its durable check in that window finds a newer pending frame for its key,
// stands down without a staleness error, and its receipt still goes once the
// coalesce and its claim have both finished.

func TestSupersededStableWatchDelivererBeforeRuntimeCommit(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	_ = fixture.onlyWatchID(t)
	jm := fixture.sourceJM
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "first"})
	first := fixture.requireOnePending(t).State
	if !jm.TestClaimWatchSendDelivery(first.DeliveryID) {
		t.Fatal("claim first frame")
	}
	var standDown error
	ranInWindow := false
	var originalAppend func(jobstore.Event) error
	jm.SetTestHooks(jobmgr.TestHooks{WrapAppendEvent: func(orig func(jobstore.Event) error) func(jobstore.Event) error {
		originalAppend = orig
		return func(event jobstore.Event) error {
			if err := originalAppend(event); err != nil {
				return err
			}
			if !ranInWindow && event.Kind == jobstore.EventWatchSendPending && event.WatchSend != nil && event.WatchSend.DeliveryID != first.DeliveryID {
				ranInWindow = true
				var delivered bool
				delivered, standDown = jm.TestDeliverStableWatchSend(first.Key.WatchID, first)
				if delivered {
					standDown = errors.New("superseded frame was delivered")
				}
			}
			return nil
		}
	}})
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "second"})
	jm.SetTestHooks(jobmgr.TestHooks{WrapAppendEvent: func(func(jobstore.Event) error) func(jobstore.Event) error { return originalAppend }})
	jm.TestReleaseWatchSendDeliveryClaim(first.DeliveryID)
	if !ranInWindow {
		t.Fatal("the replacement's pending append never ran")
	}
	if standDown != nil {
		t.Fatalf("deliverer in the commit window: %v, want a quiet stand-down", standDown)
	}
	second := fixture.requireOnePending(t).State
	requireOnlyStableWatchReceipts(t, fixture, second.DeliveryID)
}

// watchSendFireRecorded reports whether the fire of deliveryID survives in p's
// fire record or its diagnostic chain.
func watchSendFireRecorded(p *provenance.Causal, deliveryID string) bool {
	if p == nil {
		return false
	}
	for _, fire := range p.FireKeys {
		if fire.DeliveryID == deliveryID {
			return true
		}
	}
	for _, entry := range p.Chain {
		if entry.Kind == "watch" && entry.DeliveryID == deliveryID {
			return true
		}
	}
	return false
}

// A coalescing plan prunes the superseded frame's fire from the survivor's
// ancestry because that frame can never count toward the fuse. The prune is a
// decision about a frame that stays the current pending frame in the runtime
// map until the replacement is durable and commits — an fsync and a refold
// later. A drain in that window must not deliver the frame the fuse can no
// longer see: if it does, the frame settles delivered while its fire is gone
// and the runaway fuse counts one fewer delivered ancestor than reality.
//
// The plan therefore takes the frame's delivery claim while it prunes, and the
// persist releases it once the replacement is published. This test drains the
// superseded frame inside the window, before its replacement's pending event is
// durable, and requires the reservation to refuse the claim.

func TestSupersededFramePrunedFireIsNotDeliverableBeforeItsReplacementCommits(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	watchID := fixture.onlyWatchID(t)
	jm := fixture.sourceJM

	// A delivered ancestor, so the survivor's ancestry holds a fire the fuse
	// must still count after the prune.
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "ancestor"})
	ancestor := fixture.requireOnePending(t).State
	if delivered, err := jm.TestDeliverPendingWatchSend(ancestor.Key.WatchID, ancestor, false); !delivered || err != nil {
		t.Fatalf("deliver the ancestor frame: delivered=%t err=%v", delivered, err)
	}

	// The frame whose fire the coalescing plan will prune.
	jm.OnSessionEvent(events.SessionEvent{
		Kind:       events.EventCommunicate,
		SessionID:  jm.SessionID(),
		Data:       events.CommunicateData{Message: "superseded"},
		Provenance: provenance.Clone(ancestor.Provenance),
	})
	superseded := fixture.requireOnePending(t).State

	var inWindow []jobmgr.PendingWatchSendDelivery
	var drained bool
	var delivered bool
	var drainErr error
	var originalAppend func(jobstore.Event) error
	jm.SetTestHooks(jobmgr.TestHooks{WrapAppendEvent: func(orig func(jobstore.Event) error) func(jobstore.Event) error {
		originalAppend = orig
		return func(event jobstore.Event) error {
			// Before the replacement's pending event is durable, the durable fold
			// still names the superseded frame as the pending head, so a drain here
			// would hand the receiver a frame whose fire is already pruned.
			if !drained && event.Kind == jobstore.EventWatchSendPending &&
				event.WatchSend != nil && event.WatchSend.DeliveryID != superseded.DeliveryID && event.WatchSend.UpdateSeq > superseded.UpdateSeq {
				drained = true
				inWindow = jm.PendingWatchSendDeliveries()
				delivered, drainErr = jm.TestDeliverPendingWatchSend(superseded.Key.WatchID, superseded, false)
			}
			return originalAppend(event)
		}
	}})
	jm.OnSessionEvent(events.SessionEvent{
		Kind:      events.EventCommunicate,
		SessionID: jm.SessionID(),
		Data:      events.CommunicateData{Message: "survivor"},
		// A loop's next trigger descends from the frame the receiver actually
		// took, so the survivor's own lineage carries the delivered ancestor
		// and never the superseded frame the model never saw.
		Provenance: provenance.Clone(ancestor.Provenance),
	})
	jm.SetTestHooks(jobmgr.TestHooks{WrapAppendEvent: func(func(jobstore.Event) error) func(jobstore.Event) error { return originalAppend }})
	if !drained {
		t.Fatal("the drain never ran inside the replacement's persistence window")
	}
	if len(inWindow) != 1 || inWindow[0].State.DeliveryID != superseded.DeliveryID {
		t.Fatalf("the window's pending frame = %+v, want the superseded frame alone", inWindow)
	}
	if drainErr != nil {
		t.Fatalf("drain the superseded frame in the window: %v", drainErr)
	}
	if delivered {
		t.Fatalf("the drain delivered frame %s after the plan pruned its fire from the survivor's ancestry", superseded.DeliveryID)
	}

	survivor := fixture.requireOnePending(t).State
	if watchSendFireRecorded(survivor.Provenance, superseded.DeliveryID) {
		t.Fatalf("the survivor's fire record still holds the pruned frame %s", superseded.DeliveryID)
	}
	// The invariant the prune exists to keep: every frame in the survivor's
	// ancestry that settled delivered is named in the fire record the fuse
	// counts. A frame delivered inside the window breaks it.
	for _, state := range []jobstore.WatchSendState{ancestor, superseded} {
		if jm.TestWatchSendDelivered(state.DeliveryID) && !watchSendFireRecorded(survivor.Provenance, state.DeliveryID) {
			t.Fatalf("frame %s settled delivered but the survivor's fire record cannot count it", state.DeliveryID)
		}
	}
	depth := jm.TestFuseDepth(watchID, survivor.Provenance)
	if depth != 1 {
		t.Fatalf("fuse depth over the survivor's ancestry = %d, want 1 (the delivered ancestor alone)", depth)
	}
	requireOnlyStableWatchReceipts(t, fixture, survivor.DeliveryID)
}

// The prune decides the superseded frame can no longer count, but the
// replacement that decision serves may never become durable. When the
// persistence fails, the superseded frame is still the published pending
// frame and is still deliverable, so it must keep its own fire: pruning in
// place would leave a frame the drain can hand over that the fuse cannot
// count.

func TestFailedReplacementLeavesThePublishedFrameWithItsOwnFire(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	_ = fixture.onlyWatchID(t)
	jm := fixture.sourceJM

	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "ancestor"})
	ancestor := fixture.requireOnePending(t).State
	jm.OnSessionEvent(events.SessionEvent{
		Kind:       events.EventCommunicate,
		SessionID:  jm.SessionID(),
		Data:       events.CommunicateData{Message: "superseded"},
		Provenance: provenance.Clone(ancestor.Provenance),
	})
	superseded := fixture.requireOnePending(t).State
	if !watchSendFireRecorded(superseded.Provenance, superseded.DeliveryID) {
		t.Fatalf("the published frame %s does not name its own fire before the plan runs", superseded.DeliveryID)
	}

	appendFailure := errors.New("replacement append failed")
	failed := false
	var originalAppend func(jobstore.Event) error
	jm.SetTestHooks(jobmgr.TestHooks{WrapAppendEvent: func(orig func(jobstore.Event) error) func(jobstore.Event) error {
		originalAppend = orig
		return func(event jobstore.Event) error {
			if !failed && event.Kind == jobstore.EventWatchSendPending &&
				event.WatchSend != nil && event.WatchSend.DeliveryID != superseded.DeliveryID {
				failed = true
				return appendFailure
			}
			return originalAppend(event)
		}
	}})
	jm.OnSessionEvent(events.SessionEvent{
		Kind:       events.EventCommunicate,
		SessionID:  jm.SessionID(),
		Data:       events.CommunicateData{Message: "survivor"},
		Provenance: provenance.Clone(ancestor.Provenance),
	})
	jm.SetTestHooks(jobmgr.TestHooks{WrapAppendEvent: func(func(jobstore.Event) error) func(jobstore.Event) error { return originalAppend }})
	if !failed {
		t.Fatal("the replacement append never failed, so the plan's failure path never ran")
	}

	published := fixture.requireOnePending(t).State
	if published.DeliveryID != superseded.DeliveryID {
		t.Fatalf("the pending frame after a failed replacement = %s, want the superseded frame %s", published.DeliveryID, superseded.DeliveryID)
	}
	if !watchSendFireRecorded(published.Provenance, published.DeliveryID) {
		t.Fatalf("the published frame %s lost its own fire though its replacement never became durable", published.DeliveryID)
	}

	// The reservation must be gone too: the frame is deliverable again, and a
	// claim still held would keep it from ever being taken.
	_, reserved, _ := jm.TestWatchSendStatus(superseded.DeliveryID)
	if reserved {
		t.Fatalf("the plan's reservation on %s outlived the failed persist", superseded.DeliveryID)
	}
	if delivered, err := jm.TestDeliverPendingWatchSend(published.Key.WatchID, published, false); !delivered || err != nil {
		t.Fatalf("deliver the frame whose replacement failed: delivered=%t err=%v", delivered, err)
	}
}

// The receiver takes the first frame, a replacement coalesces over it before
// its acknowledgement, and the acknowledgement fails. The accepted frame is
// no longer pending, so nothing would redeliver it: its receipt stays held
// for a settlement retry, which acknowledges it on the next pass.

func TestSupersededAcceptedFrameRetriesItsAcknowledgement(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	_ = fixture.onlyWatchID(t)
	jm := fixture.sourceJM
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "first"})
	first := fixture.requireOnePending(t).State
	if !jm.TestClaimWatchSendDelivery(first.DeliveryID) {
		t.Fatal("claim first frame")
	}
	ackFailure := errors.New("acknowledgement failed")
	failed := false
	jm.SetTestHooks(jobmgr.TestHooks{WrapAppendEvent: func(originalAppend func(jobstore.Event) error) func(jobstore.Event) error {
		return func(event jobstore.Event) error {
			if !failed && exactWatchSendEvent(event, jobstore.EventWatchSendDelivered, first) {
				failed = true
				onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "second"})
				return ackFailure
			}
			return originalAppend(event)
		}
	}})
	_, err := jm.TestDeliverStableWatchSend(first.Key.WatchID, first)
	failed = true
	jm.TestReleaseWatchSendDeliveryClaim(first.DeliveryID)
	if !errors.Is(err, ackFailure) {
		t.Fatalf("deliver first frame: err = %v, want the acknowledgement failure", err)
	}
	second := fixture.requireOnePending(t).State
	if got := stableWatchDeliveryReceiptIDs(fixture.controller); !slices.Contains(got, first.DeliveryID) {
		t.Fatalf("the accepted, unacknowledged frame lost its receipt: %v", got)
	}
	requireSettlementRetryAcknowledges(t, fixture, first, second)
}

// A caller frame whose content is already in the receiver's transcript is
// certainly delivered: only its delivered record is outstanding, and the
// settle's last retry records it (completeWatchSendSettle) whether or not the
// journal ever accepted an earlier attempt. Coalescing over that frame may
// therefore not prune its fire from the survivor's ancestry. If it does, the
// fuse counts one fewer delivered ancestor than reality: the frame records
// delivered after its fire is gone.

func TestSupersededTranscribedCallerFrameKeepsItsFire(t *testing.T) {
	t.Parallel()
	s, jm, _ := installCallerCommunicateWatch(t)
	attempts := failAppendN(jm, jobstore.EventWatchSendDelivered, 1000)
	fireCommunicate(jm, "transcribed-first")
	drainAndAccept(t, s)
	first := jm.PendingWatchSendDeliveries()
	if len(first) != 1 {
		t.Fatalf("pending frames after the failing settle = %d, want the transcribed frame alone", len(first))
	}
	transcribed := first[0].State
	if attempts.Load() == 0 {
		t.Fatal("test premise broken: the settle never failed, so the frame is not transcribed-but-unsettled")
	}
	if !jm.TestWatchSendTranscribed(transcribed.DeliveryID) {
		t.Fatal("the frame that reached the transcript is not marked transcribed")
	}
	if jm.TestWatchSendDelivered(transcribed.DeliveryID) {
		t.Fatal("test premise broken: a transcribed frame with a failing settle is already delivered")
	}

	fireCommunicate(jm, "transcribed-second")
	pending := jm.PendingWatchSendDeliveries()
	if len(pending) != 1 {
		t.Fatalf("pending frames after the coalesce = %d, want 1", len(pending))
	}
	survivor := pending[0].State
	if survivor.DeliveryID == transcribed.DeliveryID {
		t.Fatal("test premise broken: the second fire did not coalesce over the transcribed frame")
	}
	if !watchSendFireRecorded(survivor.Provenance, transcribed.DeliveryID) {
		t.Fatalf("the coalesce pruned frame %s's fire, but its content is already in the receiver's transcript", transcribed.DeliveryID)
	}

	// The sting of that prune: the settle's last retry marks the frame
	// delivered. The survivor's fire record must be able to count it.
	jm.TestCompleteWatchSendSettle(transcribed.Key.WatchID, transcribed)
	if !jm.TestWatchSendDelivered(transcribed.DeliveryID) {
		t.Fatal("the transcribed frame did not settle delivered on its last retry")
	}
	depth := jm.TestFuseDepth(transcribed.Key.WatchID, survivor.Provenance)
	if depth != 1 {
		t.Fatalf("fuse depth over the survivor's ancestry = %d, want 1 for the delivered transcribed frame", depth)
	}
}

// The first frame's deliverer passed its durable check before the
// replacement's pending append, handed the frame to the receiver, failed the
// acknowledgement and released its claim, all before the replacement's
// runtime commit. That commit then replaces a frame nobody claims but the
// receiver took: it hands the frame to the settlement retry rather than
// dropping its receipt. The deliverer's state at that point is a noted failed
// acknowledgement and no claim.

func TestAcceptedFrameReplacedAfterItsClaimRetriesItsAcknowledgement(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	_ = fixture.onlyWatchID(t)
	jm := fixture.sourceJM
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "first"})
	first := fixture.requireOnePending(t).State
	if !jm.TestClaimWatchSendDelivery(first.DeliveryID) {
		t.Fatal("claim first frame")
	}
	jm.TestNoteUnsettledWatchSend(first.Key.WatchID, first, false)
	jm.TestReleaseWatchSendDeliveryClaim(first.DeliveryID)
	if got := stableWatchDeliveryReceiptIDs(fixture.controller); !slices.Contains(got, first.DeliveryID) {
		t.Fatalf("releasing a still-current claim dropped its receipt: %v", got)
	}
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "second"})
	second := fixture.requireOnePending(t).State
	if got := stableWatchDeliveryReceiptIDs(fixture.controller); !slices.Contains(got, first.DeliveryID) {
		t.Fatalf("the accepted, unacknowledged frame lost its receipt: %v", got)
	}
	requireSettlementRetryAcknowledges(t, fixture, first, second)
}

// A frame whose receipt was already released (its watch was cleared between
// the hand-off and the failed acknowledgement) is retired: noting the failed
// acknowledgement keeps nothing, so no note outlives it.

func TestFailedAcknowledgementOfRetiredFrameKeepsNoNote(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	_ = fixture.onlyWatchID(t)
	jm := fixture.sourceJM
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "first"})
	first := fixture.requireOnePending(t).State
	jm.TestReleaseStableWatchReceipt(first.DeliveryID)
	jm.TestNoteUnsettledWatchSend(first.Key.WatchID, first, false)
	_, _, noted := jm.TestWatchSendStatus(first.DeliveryID)
	if noted {
		t.Fatal("a retired frame's failed acknowledgement was kept")
	}
}

// A drain that delivers the replacement frame as soon as the coalesce
// publishes it must find the frame's delivery receipt already promoted and
// reuse it. Otherwise the drain acquires a receipt of its own and the
// coalesce's later promotion makes a second one, which nothing releases. So
// the frame is never visible to drains without a remembered receipt.

func TestCoalescedFramePublishedOnlyAfterItsReceiptIsPromoted(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	_ = fixture.onlyWatchID(t)
	jm := fixture.sourceJM
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "first"})
	first := fixture.requireOnePending(t).State
	visibleWithoutReceipt := false
	jm.SetTestHooks(jobmgr.TestHooks{WatchReceiptBoundary: func() {
		for _, p := range jm.PendingWatchSendDeliveries() {
			if p.State.DeliveryID != first.DeliveryID && !jm.TestHasStableWatchReceipt(p.State.DeliveryID) {
				visibleWithoutReceipt = true
			}
		}
	}})
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "second"})
	jm.SetTestHooks(jobmgr.TestHooks{})
	if visibleWithoutReceipt {
		t.Fatal("the replacement was visible to drains before its receipt was promoted")
	}
	second := fixture.requireOnePending(t).State
	if !jm.TestHasStableWatchReceipt(second.DeliveryID) {
		t.Fatal("the published replacement has no remembered receipt for a drain to reuse")
	}
	if _, err := jm.TestDeliverPendingWatchSend(second.Key.WatchID, second, false); err != nil {
		t.Fatalf("deliver replacement: %v", err)
	}
	requireOnlyStableWatchReceipts(t, fixture)
}

// The receiver took the first frame but its acknowledgement failed. On the
// redelivery a replacement coalesces over it while the receiver's repeated
// append runs, and that append fails. The frame was still accepted the first
// time, so it keeps its receipt and goes to the settlement retry when its
// claim is released.

func TestAcceptedFrameKeepsItsRetryThroughAFailedSupersededRedelivery(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	rootFS := attachEnvironmentFailureFS(t, fixture.root)
	_ = fixture.onlyWatchID(t)
	jm := fixture.sourceJM
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "first"})
	first := fixture.requireOnePending(t).State
	jm.TestNoteUnsettledWatchSend(first.Key.WatchID, first, false)
	if !jm.TestClaimWatchSendDelivery(first.DeliveryID) {
		t.Fatal("claim first frame")
	}
	appendFailure := errors.New("receiver append failed")
	rootFS.mu.Lock()
	rootFS.writeFailure = appendFailure
	rootFS.onWriteFailure = func() {
		onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "second"})
	}
	rootFS.mu.Unlock()
	_, err := jm.TestDeliverStableWatchSend(first.Key.WatchID, first)
	jm.TestReleaseWatchSendDeliveryClaim(first.DeliveryID)
	if !errors.Is(err, appendFailure) {
		t.Fatalf("redelivery: err = %v, want the receiver append failure", err)
	}
	second := fixture.requireOnePending(t).State
	got := stableWatchDeliveryReceiptIDs(fixture.controller)
	if !slices.Contains(got, first.DeliveryID) || !slices.Contains(got, second.DeliveryID) {
		t.Fatalf("delivery receipts = %v, want the accepted frame's kept beside %s", got, second.DeliveryID)
	}
	if !stableWatchSettlementRetrying(jm, first.DeliveryID) {
		t.Fatal("the accepted frame was not handed to the settlement retry")
	}
}

// A frame the receiver durably took whose settlement then failed stays pending,
// and the next drain redelivers it. The receiver may have resolved the attention
// and dropped its cause by then, so the redelivery must not register the cause
// again: a later turn would adopt the finished exchange and count a fresh watch
// event as deeper than it is, dropping it as runaway.

func TestRedeliveryDoesNotResurrectAResolvedCause(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	_ = fixture.onlyWatchID(t)
	jm := fixture.sourceJM
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "first"})
	first := fixture.requireOnePending(t).State
	attentionID := watch.StableAttentionID(first)
	// The receiver takes the frame, then the settlement write fails, which is
	// what leaves the frame pending with an outstanding acknowledgement.
	settleFailure := errors.New("settlement write failed")
	failSettle := true
	jm.SetTestHooks(jobmgr.TestHooks{WrapAppendEvent: func(originalAppend func(jobstore.Event) error) func(jobstore.Event) error {
		return func(event jobstore.Event) error {
			if failSettle && exactWatchSendEvent(event, jobstore.EventWatchSendDelivered, first) {
				return settleFailure
			}
			return originalAppend(event)
		}
	}})
	if _, err := jm.TestDeliverPendingWatchSend(first.Key.WatchID, first, false); !errors.Is(err, settleFailure) {
		t.Fatalf("deliver first frame: err = %v, want the settlement failure", err)
	}
	failSettle = false
	if _, _, unsettled := jm.TestWatchSendStatus(first.DeliveryID); !unsettled {
		t.Fatal("the taken frame was not noted as unsettled, so this test is not exercising a redelivery")
	}
	if fixture.controller.attentionCauses.Union([]string{attentionID}) == nil {
		t.Fatal("the receiver did not record the first delivery's cause")
	}
	// The receiver resolves the attention, which drops its cause.
	fixture.controller.attentionCauses.Forget(attentionID)
	if got := fixture.controller.attentionCauses.Union([]string{attentionID}); got != nil {
		t.Fatalf("the resolved attention still holds a cause: %+v", got)
	}
	// The next drain redelivers the same pending frame.
	if _, err := jm.TestDeliverPendingWatchSend(first.Key.WatchID, first, false); err != nil {
		t.Fatalf("redeliver the taken frame: %v", err)
	}
	if got := fixture.controller.attentionCauses.Union([]string{attentionID}); got != nil {
		t.Fatalf("the redelivery resurrected the resolved cause: %+v", got)
	}
}

// The receiver takes the first frame but arming its attention fails, and a
// replacement then coalesces over it. Nothing will redeliver the first frame,
// so it keeps its receipt and goes to the settlement retry, which arms and
// acknowledges it.

func TestAcceptedFrameWithFailedArmRetriesAfterACoalesce(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	_ = fixture.onlyWatchID(t)
	jm := fixture.sourceJM
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "first"})
	first := fixture.requireOnePending(t).State
	armFailure := errors.New("arm failed")
	jm.SetTestHooks(jobmgr.TestHooks{StableWatchArmFailure: func(string) error { return armFailure }})
	if _, err := jm.TestDeliverPendingWatchSend(first.Key.WatchID, first, false); !errors.Is(err, armFailure) {
		t.Fatalf("deliver first frame: err = %v, want the arm failure", err)
	}
	jm.SetTestHooks(jobmgr.TestHooks{})
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "second"})
	second := fixture.requireOnePending(t).State
	if got := stableWatchDeliveryReceiptIDs(fixture.controller); !slices.Contains(got, first.DeliveryID) {
		t.Fatalf("the accepted, unarmed frame lost its receipt: %v", got)
	}
	requireSettlementRetryAcknowledges(t, fixture, first, second)
}

// The settlement retry for an accepted frame whose arm failed arms it before
// acknowledging it. While the arm keeps failing, the retry and the receipt
// stay; once it succeeds the frame is armed, acknowledged and released.

func TestSettlementRetryArmsBeforeItAcknowledges(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	_ = fixture.onlyWatchID(t)
	jm := fixture.sourceJM
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "first"})
	first := fixture.requireOnePending(t).State
	armFailure := errors.New("arm failed")
	jm.SetTestHooks(jobmgr.TestHooks{StableWatchArmFailure: func(string) error { return armFailure }})
	if _, err := jm.TestDeliverPendingWatchSend(first.Key.WatchID, first, false); !errors.Is(err, armFailure) {
		t.Fatalf("deliver first frame: err = %v, want the arm failure", err)
	}
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "second"})
	second := fixture.requireOnePending(t).State
	if _, err := jm.TestRetryStableWatchSettlements(); !errors.Is(err, armFailure) {
		t.Fatalf("retry while the arm still fails: err = %v, want the arm failure", err)
	}
	retrying := stableWatchSettlementRetrying(jm, first.DeliveryID)
	if !retrying || jm.TestWatchSendDelivered(first.DeliveryID) {
		t.Fatalf("after a failed retry arm: retrying=%t acknowledged=%t, want the retry kept and no acknowledgement", retrying, jm.TestWatchSendDelivered(first.DeliveryID))
	}
	if got := stableWatchDeliveryReceiptIDs(fixture.controller); !slices.Contains(got, first.DeliveryID) {
		t.Fatalf("a failed retry arm released the receipt: %v", got)
	}
	jm.SetTestHooks(jobmgr.TestHooks{})
	if _, err := jm.TestRetryStableWatchSettlements(); err != nil {
		t.Fatalf("retry once the arm succeeds: %v", err)
	}
	if !jm.TestWatchSendDelivered(first.DeliveryID) {
		t.Fatal("the retry did not acknowledge the frame")
	}
	requireOnlyStableWatchReceipts(t, fixture, second.DeliveryID)
}

func TestCovChildResumable(t *testing.T) {
	t.Parallel()
	// nil session / no controller — returns false.
	s := &Session{}
	if s.childResumable("child_1") {
		t.Fatal("nil controller should return false")
	}
	// Empty child session ID.
	if s.childResumable("") {
		t.Fatal("empty child ID should return false")
	}

	// A settled direct delegate whose durable descriptor is resumable is found
	// by child session ID, not by delegate ID.
	s = newSession(t)
	now := s.clock.Now()
	seedStableToolDelegate(t, s, "dlg_resumable", "", now.Add(-time.Second), now)
	if !s.childResumable("child-dlg_resumable") {
		t.Fatal("resumable direct child should return true")
	}
	if s.childResumable("dlg_resumable") {
		t.Fatal("delegate ID should not be accepted as a child session ID")
	}
}
