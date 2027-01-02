package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/codemodewire"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

func communicateOutputResponse(id, message string, output map[string]any) llm.Response {
	raw, _ := json.Marshal(map[string]any{
		"content": message,
		"next":    tool.CommunicateNextSendAndEndTurn,
		"output":  output,
	})
	return agenttest.ToolCallResponse(llm.ToolCallData{
		ID:        id,
		Name:      "communicate",
		Arguments: raw,
		Type:      "function",
	})
}

func makeStubCodeWorkerPool(t *testing.T, maxWorkers int) *codemode.WorkerPool {
	t.Helper()
	pool := codemode.NewWorkerPool(codemode.PoolConfig{
		MaxLiveWorkers: maxWorkers,
		SpawnFn: func(context.Context) (*execenv.PipeHandle, error) {
			return nil, errors.New("stub spawn not invoked in delegate inline tests")
		},
	})
	t.Cleanup(pool.Close)
	return pool
}

// TestInlineDelegate_HubOnlyManagerRefusedIdenticallyToDirectDelegate proves
// that agents.run routes through the canonical local ordinary branch of
// delegate dispatch so a hub-only Manager refuses it identically to direct
// delegate (Review Focus #4).
func TestInlineDelegate_HubOnlyManagerRefusedIdenticallyToDirectDelegate(t *testing.T) {
	t.Parallel()
	adapter := newMessagingAdapter()
	root := newMessagingRoot(t, adapter, func(cfg *SessionConfig) {
		cfg.Manager = true
	})
	root.mu.Lock()
	root.profile = &provider.Profile{}
	root.rebuildToolDefsCache()
	root.mu.Unlock()

	// Verify fixture: hub-only Manager has ordinary branch disabled for delegate.
	if root.hub.OrdinaryAvailable(root.profile.ToolDefinitions(), "delegate") {
		t.Fatal("fixture error: expected hub-only Manager with ordinary delegate unavailable")
	}

	// Direct delegate without hub must be refused.
	directArgs, _ := json.Marshal(map[string]any{"prompt": "direct ordinary call"})
	directRes := root.dispatchToolCall(context.Background(), llm.ToolCallData{
		ID:        "call-direct",
		Name:      "delegate",
		Type:      "function",
		Arguments: directArgs,
	}, false)
	if !directRes.IsError {
		t.Fatalf("direct delegate on hub-only Manager succeeded unexpectedly: %+v", directRes)
	}

	// Inline delegate via codeAgents / runInlineDelegate must also be refused
	// and spawn zero delegates.
	if root.codeMode.AgentHost() == nil {
		t.Fatal("expected root.codeMode.AgentHost() to be wired")
	}
	_, err := root.codeMode.AgentHost().Run(context.Background(), context.Background(), "outer-hub-1", "cell-hub-1", codemode.BridgeAgentRunRequest{
		Prompt: "inline ordinary call",
	})
	if err == nil {
		t.Fatal("agents.run on hub-only Manager succeeded, want refusal identical to direct delegate")
	}
	if _, runErr := root.runInlineDelegateWithOuterCtx(context.Background(), context.Background(), "outer-hub-2", "cell-hub-2", inlineDelegateArgs{
		Prompt: "inline ordinary direct call",
	}); runErr == nil {
		t.Fatal("runInlineDelegateWithOuterCtx on hub-only Manager succeeded, want refusal")
	}
	if snap := root.delegateController.Snapshot(); len(snap.rows) != 0 {
		t.Fatalf("hub-only Manager spawned %d delegate(s) after refusal, want 0", len(snap.rows))
	}
}

// TestInlineDelegate_PacketUpdateNeverLeaksL1WakeOrDeadlocks proves that an
// InlineOnly child calling communicate(next="send_and_continue") twice before
// its final report never touches PendingDeliveries or wakes the parent L1 loop,
// even after flushPendingDelegateDeliveries, while returning structured data
// directly to agents.run.
func TestInlineDelegate_PacketUpdateNeverLeaksL1WakeOrDeadlocks(t *testing.T) {
	t.Parallel()
	ctxAdapter := &inlineBlockingAdapter{
		childScripts: []func(context.Context, llm.Request) (llm.Response, error){
			func(_ context.Context, _ llm.Request) (llm.Response, error) {
				return updateResponse("u1", "checkpoint-1"), nil
			},
			func(_ context.Context, _ llm.Request) (llm.Response, error) {
				return updateResponse("u2", "checkpoint-2"), nil
			},
			func(_ context.Context, _ llm.Request) (llm.Response, error) {
				return communicateOutputResponse("final", "done-report", map[string]any{
					"answer": 42,
					"tag":    "ok-sentinel",
				}), nil
			},
		},
	}
	root := newInlineTestSession(t, ctxAdapter, nil)

	var wakeMu sync.Mutex
	parentWakes := 0
	root.SetNotifyFunc(func() {
		wakeMu.Lock()
		parentWakes++
		wakeMu.Unlock()
	})

	// Observe CodeCallActivity events emitted for progress telemetry.
	var actMu sync.Mutex
	var progressCount int
	evDone := make(chan struct{})
	go func() {
		defer close(evDone)
		for ev := range root.Events() {
			if data, ok := ev.Data.(events.CodeCallActivityData); ok && data.Kind == "agent" && data.Status == "progress" {
				actMu.Lock()
				progressCount++
				actMu.Unlock()
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	res, err := root.codeMode.AgentHost().Run(ctx, ctx, "outer-upd-1", "cell-upd-1", codemode.BridgeAgentRunRequest{
		Prompt: "run two updates then report",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"answer": map[string]any{"type": "integer"},
				"tag":    map[string]any{"type": "string"},
			},
			"required":             []any{"answer", "tag"},
			"additionalProperties": false,
		},
	})
	if err != nil {
		t.Fatalf("codeAgents.Run: %v", err)
	}
	if res.Status != "completed" {
		t.Fatalf("status = %q, want completed", res.Status)
	}
	if !res.StructuredValid {
		t.Fatalf("StructuredValid = false, want true")
	}
	dataMap, ok := res.Data.(map[string]any)
	if !ok {
		t.Fatalf("res.Data = %#v (%T), want map[string]any", res.Data, res.Data)
	}
	if gotTag, _ := dataMap["tag"].(string); gotTag != "ok-sentinel" {
		t.Fatalf("res.Data[tag] = %#v, want ok-sentinel", dataMap["tag"])
	}

	// Complete the queued outerCallID commits as appendToolResults would.
	commits := root.takeDelegateDeliveryCommits([]llm.ToolCallData{{ID: "outer-upd-1"}})
	if len(commits) != 1 {
		t.Fatalf("queued commits for outer-upd-1 = %d, want 1", len(commits))
	}
	for _, c := range commits {
		if _, err := c.commit.Complete(true); err != nil {
			t.Fatalf("commit.Complete(true): %v", err)
		}
	}

	// Flushing pending deliveries and replaying must emit zero parent L1 wakes.
	if err := root.flushPendingDelegateDeliveries(); err != nil {
		t.Fatalf("flushPendingDelegateDeliveries: %v", err)
	}
	if plans := root.delegateController.ReplayDeliveries(); len(plans) != 0 {
		t.Fatalf("ReplayDeliveries returned %d plans, want 0", len(plans))
	}
	if pending := rootPendingAttention(root); len(pending) != 0 {
		t.Fatalf("root pending L1 attention = %v, want empty", pending)
	}
	wakeMu.Lock()
	gotWakes := parentWakes
	wakeMu.Unlock()
	if gotWakes != 0 {
		t.Fatalf("parent L1 wakes = %d, want 0", gotWakes)
	}

	// Verify child generation recorded zero update packets in PendingDeliveries.
	agg := delegateAggregateSnapshot(t, root.delegateController, res.DelegateID)
	if len(agg.PendingDeliveries) != 0 {
		t.Fatalf("PendingDeliveries = %+v, want empty", agg.PendingDeliveries)
	}

	root.Close()
	<-evDone
	actMu.Lock()
	gotProgress := progressCount
	actMu.Unlock()
	if gotProgress < 2 {
		t.Fatalf("progress telemetry events = %d, want >= 2", gotProgress)
	}
}

// TestInlineDelegate_AbortedCommitAfterSettleDismissesInlinePendingDelivery
// proves that a turn interrupted after an inline child settled but before
// appendToolResults persisted its tool round does not strand the child's
// InlineOnly PendingDelivery at the head of the queue, where it would block
// tree retirement and later delegate_send deliveries.
func TestInlineDelegate_AbortedCommitAfterSettleDismissesInlinePendingDelivery(t *testing.T) {
	t.Parallel()
	adapter := &inlineBlockingAdapter{
		childScripts: []func(context.Context, llm.Request) (llm.Response, error){
			func(_ context.Context, _ llm.Request) (llm.Response, error) {
				return communicateOutputResponse("final", "settled-report", map[string]any{"answer": 42}), nil
			},
		},
	}
	root := newInlineTestSession(t, adapter, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	res, err := root.codeMode.AgentHost().Run(ctx, ctx, "outer-aborted-commit", "cell-aborted-commit", codemode.BridgeAgentRunRequest{
		Prompt: "settle then abandon",
	})
	if err != nil {
		t.Fatalf("codeAgents.Run: %v", err)
	}
	settled := delegateAggregateSnapshot(t, root.delegateController, res.DelegateID)
	if len(settled.PendingDeliveries) != 1 {
		t.Fatalf("PendingDeliveries after settle = %d, want 1", len(settled.PendingDeliveries))
	}

	// Cell teardown skips the settled handle, so its commit stays queued for
	// appendToolResults. Simulate the turn being interrupted before the tool
	// round is persisted.
	root.codeMode.AgentHost().TeardownCell(context.Background(), "cell-aborted-commit")
	root.abortDelegateDeliveryCommits()

	agg := delegateAggregateSnapshot(t, root.delegateController, res.DelegateID)
	if len(agg.PendingDeliveries) != 0 {
		t.Fatalf("PendingDeliveries after aborted commit = %+v, want empty", agg.PendingDeliveries)
	}
}

// TestInlineDelegate_ParallelSpawnAbortAvoidsStopSlotBusyAndDeliveriesSelfDeadlock
// spawns 3 parallel children; child A settles and queues its commit under
// outerCallID, then the cell times out while B and C are still running.
// Teardown must abort B/C commits first, serialize generation-fenced stops
// across the single c.stop slot without errDelegateTargetBusy or deadlock, keep
// A's commit intact on outerCallID, and leave zero running orphan children.
func TestInlineDelegate_ParallelSpawnAbortAvoidsStopSlotBusyAndDeliveriesSelfDeadlock(t *testing.T) {
	t.Parallel()
	bStarted := make(chan struct{})
	cStarted := make(chan struct{})
	var bOnce, cOnce sync.Once
	// Use a dedicated ctx-aware scripted adapter so B and C genuinely block on ctx.Done().
	ctxAdapter := &inlineBlockingAdapter{
		childScripts: []func(context.Context, llm.Request) (llm.Response, error){
			// Child A: completes right away.
			func(_ context.Context, _ llm.Request) (llm.Response, error) {
				return communicateOutputResponse("a-done", "child-A-finished", map[string]any{"data": map[string]any{"child": "A"}}), nil
			},
			// Child B: blocks on ctx.Done().
			func(ctx context.Context, _ llm.Request) (llm.Response, error) {
				bOnce.Do(func() { close(bStarted) })
				<-ctx.Done()
				return llm.Response{}, ctx.Err()
			},
			// Child C: blocks on ctx.Done().
			func(ctx context.Context, _ llm.Request) (llm.Response, error) {
				cOnce.Do(func() { close(cStarted) })
				<-ctx.Done()
				return llm.Response{}, ctx.Err()
			},
		},
	}
	root := newInlineTestSession(t, ctxAdapter, nil)

	const outerCallID = "outer-par-1"
	const cellID = "cell-par-1"

	cellCtx, cancelCell := context.WithCancel(context.Background())
	defer cancelCell()

	spawnA, err := root.codeMode.AgentHost().Spawn(cellCtx, context.Background(), outerCallID, cellID, codemode.BridgeAgentRunRequest{Prompt: "task A"})
	if err != nil {
		t.Fatalf("spawn A: %v", err)
	}
	spawnB, err := root.codeMode.AgentHost().Spawn(cellCtx, context.Background(), outerCallID, cellID, codemode.BridgeAgentRunRequest{Prompt: "task B"})
	if err != nil {
		t.Fatalf("spawn B: %v", err)
	}
	spawnC, err := root.codeMode.AgentHost().Spawn(cellCtx, context.Background(), outerCallID, cellID, codemode.BridgeAgentRunRequest{Prompt: "task C"})
	if err != nil {
		t.Fatalf("spawn C: %v", err)
	}

	// Wait for child A to settle (queueing its commit under outerCallID).
	resA, err := root.codeMode.AgentHost().Wait(cellCtx, spawnA.ID)
	if err != nil {
		t.Fatalf("wait A: %v", err)
	}
	if resA.Status != "completed" {
		t.Fatalf("A status = %q, want completed", resA.Status)
	}

	// Ensure B and C are actively running in-flight before cell timeout.
	<-bStarted
	<-cStarted

	// Simulate cell timeout cancelling cellCtx, then invoke TeardownCell.
	cancelCell()
	teardownDone := make(chan struct{})
	go func() {
		defer close(teardownDone)
		root.codeMode.AgentHost().TeardownCell(context.Background(), cellID)
	}()
	select {
	case <-teardownDone:
	case <-time.After(15 * time.Second):
		t.Fatal("TeardownCell deadlocked or timed out stopping parallel children B and C")
	}

	// Child A's commit must still be queued on outerCallID for appendToolResults.
	commits := root.takeDelegateDeliveryCommits([]llm.ToolCallData{{ID: outerCallID}})
	if len(commits) != 1 {
		t.Fatalf("remaining queued commits on outerCallID = %d, want 1 (child A only)", len(commits))
	}
	if commits[0].commit.deliveryID != delegatetree.DeliveryID(spawnA.ID, 1) {
		t.Fatalf("kept commit deliveryID = %q, want %q", commits[0].commit.deliveryID, delegatetree.DeliveryID(spawnA.ID, 1))
	}
	if _, err := commits[0].commit.Complete(true); err != nil {
		t.Fatalf("complete A commit: %v", err)
	}

	// Zero running orphan children remain: B and C must both be non-open/stopped.
	for _, id := range []string{spawnB.ID, spawnC.ID} {
		agg := delegateAggregateSnapshot(t, root.delegateController, id)
		if agg.CurrentRunOpen {
			t.Fatalf("child %s still has open run after TeardownCell", id)
		}
		if agg.LatestOutcome == nil || agg.LatestOutcome.Status != delegatestore.OutcomeStopped {
			t.Fatalf("child %s outcome = %+v, want stopped", id, agg.LatestOutcome)
		}
		if len(agg.PendingDeliveries) != 0 {
			t.Fatalf("child %s left PendingDeliveries = %+v, want empty", id, agg.PendingDeliveries)
		}
	}

	// Zero parent L1 wakes leaked.
	if err := root.flushPendingDelegateDeliveries(); err != nil {
		t.Fatalf("flushPendingDelegateDeliveries: %v", err)
	}
	if pending := rootPendingAttention(root); len(pending) != 0 {
		t.Fatalf("root pending L1 attention = %v, want empty", pending)
	}
}

// TestInlineDelegate_AncestorStopDuringNestedInlineAgentDoesNotDeadlock proves
// that an ancestor stop covering a child's whole subtree does not deadlock
// against the child's own run_code teardown of an in-flight inline grandchild.
//
// The ancestor stop installs a single stop whose target is the child and whose
// members are the child and grandchild. The child then unwinds a code cell
// exactly as execRunCode does on exit, tearing the cell down with
// TeardownCell. That teardown asks to stop the grandchild, which is already
// covered by the ancestor's stop: it must observe the cover and return at
// once rather than parking on the ancestor stop's done channel, which cannot
// close until the child's own lease leaves the stop.
func TestInlineDelegate_AncestorStopDuringNestedInlineAgentDoesNotDeadlock(t *testing.T) {
	t.Parallel()

	childSessReady := make(chan struct{})
	grandchildRunning := make(chan struct{})
	ancestorStopInstalled := make(chan struct{})
	childTeardownDone := make(chan struct{})
	var childSessPtr atomic.Pointer[Session]
	var grandchildOnce sync.Once

	adapter := &inlineBlockingAdapter{
		childScripts: []func(context.Context, llm.Request) (llm.Response, error){
			// Child turn: launch an inline grandchild that stays in flight,
			// then unwind its code cell once the ancestor stop is in place.
			func(ctx context.Context, _ llm.Request) (llm.Response, error) {
				<-childSessReady
				child := childSessPtr.Load()
				if child == nil {
					return llm.Response{}, errors.New("child session pointer was not set")
				}
				if _, err := child.codeMode.AgentHost().Spawn(ctx, ctx, "outer-nested", "cell-nested", codemode.BridgeAgentRunRequest{
					Prompt: "grandchild blocks until canceled",
				}); err != nil {
					return llm.Response{}, err
				}
				<-grandchildRunning
				<-ancestorStopInstalled
				child.codeMode.AgentHost().TeardownCell(ctx, "cell-nested")
				close(childTeardownDone)
				return communicateOutputResponse("child-final", "child unwound", nil), nil
			},
			// Grandchild: in flight until the ancestor stop cancels it.
			func(ctx context.Context, _ llm.Request) (llm.Response, error) {
				grandchildOnce.Do(func() { close(grandchildRunning) })
				<-ctx.Done()
				return llm.Response{}, ctx.Err()
			},
		},
	}
	root := newInlineTestSession(t, adapter, func(cfg *SessionConfig) {
		cfg.CodeMode = true
		cfg.codeWorkerPool = makeStubCodeWorkerPool(t, 4)
	})

	allowance := 1
	childHandle, err := root.codeMode.AgentHost().Spawn(context.Background(), context.Background(), "outer-root", "cell-root", codemode.BridgeAgentRunRequest{
		Prompt:              "child launches a nested inline agent and unwinds its cell",
		DelegationAllowance: &allowance,
	})
	if err != nil {
		t.Fatalf("spawn child: %v", err)
	}

	host, ok := root.codeMode.AgentHost().(*sessionCodeAgentHost)
	if !ok {
		t.Fatalf("root code agent host = %T, want *sessionCodeAgentHost", root.codeMode.AgentHost())
	}
	host.mu.Lock()
	stored := host.byID[childHandle.ID]
	host.mu.Unlock()
	if stored == nil || stored.state == nil || stored.state.childSession == nil {
		t.Fatal("spawned child handle has no child session")
	}
	childSess := stored.state.childSession
	childSessPtr.Store(childSess)
	close(childSessReady)

	select {
	case <-grandchildRunning:
	case <-time.After(testwait.Budget(t)):
		t.Fatal("grandchild never started")
	}

	// Stop the child from the parent while the grandchild is in flight. This
	// installs the single controller stop whose target is the child and whose
	// members cover the grandchild too.
	stopDone := make(chan struct{})
	var (
		stopResult any
		stopErr    error
	)
	go func() {
		defer close(stopDone)
		stopResult, stopErr = root.codeMode.AgentHost().Stop(context.Background(), childHandle.ID)
	}()
	testwait.Until(t, "ancestor stop installed over the child subtree", func() bool {
		root.delegateController.mu.Lock()
		defer root.delegateController.mu.Unlock()
		return root.delegateController.stopCoversLocked(childHandle.ID)
	})
	close(ancestorStopInstalled)

	select {
	case <-stopDone:
	case <-time.After(5 * time.Second):
		t.Fatal("ancestor Stop deadlocked while the child unwound its nested inline cell")
	}
	select {
	case <-childTeardownDone:
	case <-time.After(5 * time.Second):
		t.Fatal("child TeardownCell deadlocked behind the ancestor stop")
	}

	if stopErr != nil {
		t.Fatalf("ancestor Stop: %v", stopErr)
	}
	out, ok := stopResult.(map[string]any)
	if !ok {
		t.Fatalf("ancestor Stop result = %#v (%T), want map[string]any", stopResult, stopResult)
	}
	if got := out["status"]; got != "stopped" {
		t.Fatalf("ancestor Stop status = %v, want stopped", got)
	}

	// A covered teardown emits no warning at either level. Every warning the
	// sessions emit is buffered on their event channels, so draining them
	// after both paths settle observes every warning that was emitted.
	var warnings []events.WarningData
	warnings = append(warnings, drainWarningEvents(root.Events())...)
	warnings = append(warnings, drainWarningEvents(childSess.Events())...)
	if len(warnings) != 0 {
		t.Fatalf("ancestor-covered nested teardown emitted %d warning(s): %+v", len(warnings), warnings)
	}
}

func drainWarningEvents(ch <-chan events.SessionEvent) []events.WarningData {
	var warnings []events.WarningData
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return warnings
			}
			if w, isWarning := ev.Data.(events.WarningData); isWarning {
				warnings = append(warnings, w)
			}
		default:
			return warnings
		}
	}
}

// TestInlineDelegate_CompareAndStopRejectsStaleTeardownAfterDelegateSendReactivation
// proves that StopSubtreeGeneration with expectedGen=1 refuses to stop a child
// that has since been reactivated via delegate_send at generation 2, and that
// generation 2 runs as a normal non-InlineOnly generation.
func TestInlineDelegate_CompareAndStopRejectsStaleTeardownAfterDelegateSendReactivation(t *testing.T) {
	t.Parallel()
	gen2Started := make(chan struct{})
	gen2Release := make(chan struct{})
	var gen2Once sync.Once
	ctxAdapter := &inlineBlockingAdapter{
		childScripts: []func(context.Context, llm.Request) (llm.Response, error){
			// Generation 1 (InlineOnly): settles immediately.
			func(_ context.Context, _ llm.Request) (llm.Response, error) {
				return communicateOutputResponse("g1", "gen1-done", nil), nil
			},
			// Generation 2 (via delegate_send): waits on gen2Release, then finishes.
			func(ctx context.Context, _ llm.Request) (llm.Response, error) {
				gen2Once.Do(func() { close(gen2Started) })
				select {
				case <-gen2Release:
					return communicateOutputResponse("g2", "gen2-done", nil), nil
				case <-ctx.Done():
					return llm.Response{}, ctx.Err()
				}
			},
		},
	}
	root := newInlineTestSession(t, ctxAdapter, nil)

	res, err := root.codeMode.AgentHost().Run(context.Background(), context.Background(), "outer-gen-1", "cell-gen-1", codemode.BridgeAgentRunRequest{
		Prompt: "gen 1 inline",
	})
	if err != nil {
		t.Fatalf("gen1 Run: %v", err)
	}
	// Commit gen 1's inline delivery so the delegate is cleanly idle.
	for _, c := range root.takeDelegateDeliveryCommits([]llm.ToolCallData{{ID: "outer-gen-1"}}) {
		if _, err := c.commit.Complete(true); err != nil {
			t.Fatalf("complete gen1 commit: %v", err)
		}
	}
	testwait.Until(t, "gen1 finalization quiesced", func() bool {
		return root.delegateController.waitFinalizationQuiesced(context.Background(), res.DelegateID) == nil
	})

	// Reactivate the same delegate via normal delegate_send (generation 2).
	sendOut := (delegateRuntime{owner: root}).send(context.Background(), res.DelegateID, "gen 2 follow-up", 0)
	if sendOut.result.Err != nil {
		t.Fatalf("delegate_send gen2: %v", sendOut.result.Err)
	}
	<-gen2Started

	// Verify generation 2 is NOT InlineOnly (InlineOnly is generation-scoped, never descriptor-wide).
	agg := delegateAggregateSnapshot(t, root.delegateController, res.DelegateID)
	if agg.Generation != 2 {
		t.Fatalf("generation = %d, want 2", agg.Generation)
	}
	if agg.InlineOnly {
		t.Fatal("generation 2 reactivated via delegate_send has InlineOnly=true, want false")
	}

	// A stale compare-and-stop carrying expectedGen=1 must be rejected and leave gen 2 running!
	actor, err := root.delegateActor(context.Background())
	if err != nil {
		t.Fatalf("delegateActor: %v", err)
	}
	_, _, _, stopErr := root.delegateController.StopSubtreeGeneration(context.Background(), actor, res.DelegateID, 1)
	if !errors.Is(stopErr, errDelegateGenerationMismatch) {
		t.Fatalf("StopSubtreeGeneration(gen=1) err = %v, want errDelegateGenerationMismatch", stopErr)
	}
	aggAfter := delegateAggregateSnapshot(t, root.delegateController, res.DelegateID)
	if !aggAfter.CurrentRunOpen || aggAfter.Generation != 2 {
		t.Fatalf("gen 2 was affected by stale gen 1 stop: open=%t gen=%d", aggAfter.CurrentRunOpen, aggAfter.Generation)
	}

	// Let gen 2 finish cleanly as a normal generation.
	close(gen2Release)
	testwait.Until(t, "gen2 finished", func() bool {
		a := delegateAggregateSnapshot(t, root.delegateController, res.DelegateID)
		return !a.CurrentRunOpen && a.LatestOutcome != nil && a.LatestOutcome.Status == delegatestore.OutcomeCompleted
	})
}

// TestInlineDelegate_WorktreeTeardownClosesResidentSessionAndPreservesDirtyEdits
// proves that on aborted worktree-isolated InlineOnly children:
//   - a clean unchanged lane has its resident *Session unhooked & closed via
//     ClaimIdleRuntimeRelease + teardownChildSession and its worktree removed;
//   - a dirty lane is preserved on disk and its worktree info returned.
func TestInlineDelegate_WorktreeTeardownClosesResidentSessionAndPreservesDirtyEdits(t *testing.T) {
	t.Parallel()
	cleanStarted := make(chan struct{})
	dirtyReady := make(chan struct{})
	var cleanOnce, dirtyOnce sync.Once

	ctxAdapter := &inlineBlockingAdapter{
		childScripts: []func(context.Context, llm.Request) (llm.Response, error){
			// Child 1 (clean): blocks without modifying its worktree.
			func(ctx context.Context, _ llm.Request) (llm.Response, error) {
				cleanOnce.Do(func() { close(cleanStarted) })
				<-ctx.Done()
				return llm.Response{}, ctx.Err()
			},
			// Child 2 (dirty): writes a file via write_file then blocks on next turn.
			func(_ context.Context, _ llm.Request) (llm.Response, error) {
				raw, _ := json.Marshal(map[string]any{
					"file_path": "dirty_sentinel.txt",
					"content":   "uncommitted work",
				})
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "w1",
					Name:      "write_file",
					Arguments: raw,
					Type:      "function",
				}), nil
			},
			func(ctx context.Context, _ llm.Request) (llm.Response, error) {
				dirtyOnce.Do(func() { close(dirtyReady) })
				<-ctx.Done()
				return llm.Response{}, ctx.Err()
			},
		},
	}

	client := llm.NewClient()
	client.Register(ctxAdapter)
	r := newWorktreeRepoWithConfig(t, SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 2,
		testOnly:         testConfig{minimalSystemPrompt: true, noSyncJobStore: true},
	}, withClient(client), withProfile(withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2"))))
	ctxAdapter.setRootID(r.s.ID())

	// Spawn clean child in worktree.
	cleanSpawn, err := r.s.codeMode.AgentHost().Spawn(context.Background(), context.Background(), "outer-wt-1", "cell-wt-1", codemode.BridgeAgentRunRequest{
		Prompt:    "clean worktree child",
		Isolation: "worktree",
	})
	if err != nil {
		t.Fatalf("spawn clean worktree child: %v", err)
	}
	<-cleanStarted
	cleanAgg := delegateAggregateSnapshot(t, r.s.delegateController, cleanSpawn.ID)
	cleanPath := cleanAgg.Descriptor.WorkingDir
	if !worktree.CheckoutPresent(cleanPath) {
		t.Fatalf("clean worktree lane %s not present after spawn", cleanPath)
	}

	// Stop clean child: must close resident session AND remove the clean worktree.
	cleanStopRaw, err := r.s.codeMode.AgentHost().Stop(context.Background(), cleanSpawn.ID)
	if err != nil {
		t.Fatalf("stop clean worktree child: %v", err)
	}
	_ = cleanStopRaw
	if worktree.CheckoutPresent(cleanPath) {
		t.Fatalf("clean aborted worktree lane %s still exists after stop, want removed", cleanPath)
	}
	// Verify resident runtime was unhooked & closed.
	r.s.delegateController.mu.Lock()
	cleanLive := r.s.delegateController.live[cleanSpawn.ID]
	var cleanResident *Session
	if cleanLive != nil {
		cleanResident = cleanLive.runtime
	}
	r.s.delegateController.mu.Unlock()
	if cleanResident != nil {
		t.Fatalf("clean aborted child still has resident runtime %p, want unhooked/nil", cleanResident)
	}

	// Spawn dirty child in worktree, let it write dirty_sentinel.txt, then stop.
	dirtySpawn, err := r.s.codeMode.AgentHost().Spawn(context.Background(), context.Background(), "outer-wt-2", "cell-wt-2", codemode.BridgeAgentRunRequest{
		Prompt:    "dirty worktree child",
		Isolation: "worktree",
	})
	if err != nil {
		t.Fatalf("spawn dirty worktree child: %v", err)
	}
	<-dirtyReady
	dirtyAgg := delegateAggregateSnapshot(t, r.s.delegateController, dirtySpawn.ID)
	dirtyPath := dirtyAgg.Descriptor.WorkingDir
	if _, err := os.Stat(filepath.Join(dirtyPath, "dirty_sentinel.txt")); err != nil {
		t.Fatalf("dirty_sentinel.txt missing in %s: %v", dirtyPath, err)
	}

	stopOut, err := r.s.codeMode.AgentHost().Stop(context.Background(), dirtySpawn.ID)
	if err != nil {
		t.Fatalf("stop dirty worktree child: %v", err)
	}
	// Dirty lane must be preserved on disk and returned in stopOut["worktree"].
	if !worktree.CheckoutPresent(dirtyPath) {
		t.Fatalf("dirty aborted worktree lane %s was removed, want preserved", dirtyPath)
	}
	if _, err := os.Stat(filepath.Join(dirtyPath, "dirty_sentinel.txt")); err != nil {
		t.Fatalf("dirty_sentinel.txt lost after stop: %v", err)
	}
	stopMap, ok := stopOut.(map[string]any)
	if !ok {
		t.Fatalf("Stop return = %#v (%T), want map[string]any", stopOut, stopOut)
	}
	if gotWT, _ := stopMap["worktree"].(string); filepath.Clean(gotWT) != filepath.Clean(dirtyPath) {
		t.Fatalf("Stop returned worktree = %q, want %q", gotWT, dirtyPath)
	}
}

func TestInlineDelegate_ColdResumeRespectsRequestedTools(t *testing.T) {
	// Serial: the global MCP configuration changes between generations.
	bin := intg_buildMCPServer(t)
	configHome := t.TempDir()
	t.Setenv(envvars.XDGConfigHome.Name, configHome)
	adapter := &inlineBlockingAdapter{childScripts: []func(context.Context, llm.Request) (llm.Response, error){
		func(context.Context, llm.Request) (llm.Response, error) {
			return communicateOutputResponse("c1", "first", nil), nil
		},
		func(context.Context, llm.Request) (llm.Response, error) {
			return communicateOutputResponse("c2", "second", nil), nil
		},
	}}
	root := newInlineTestSession(t, adapter, func(cfg *SessionConfig) {
		// The launch probe must not run go env in the test's temporary config home.
		cfg.testOnly.skipGitSnapshot = true
		cfg.CodeMode = true
		cfg.ApproveProjectMCP = approveAll
		cfg.MCPInline = []string{"allowed:" + bin, "other:" + bin}
	})
	const allowed, other = "allowed__echo", "other__echo"
	if root.reg.Get(allowed) == nil || root.reg.Get(other) == nil {
		t.Fatal("expected both CLI tools in the parent")
	}
	ctx := tripwireCtx(t)
	res, err := root.codeMode.AgentHost().Run(ctx, ctx, "outer", "cell", codemode.BridgeAgentRunRequest{
		Prompt: "first", Tools: []string{"write_file", allowed},
	})
	if err != nil {
		t.Fatal(err)
	}
	desc := delegateAggregateSnapshot(t, root.delegateController, res.DelegateID).Descriptor
	if slices.Contains(desc.ToolNameCeiling, allowed) || slices.Contains(desc.ToolNameCeiling, other) {
		t.Fatalf("CLI tools already reachable at creation: %v", desc.ToolNameCeiling)
	}
	sub := root.getSub(desc.ChildSessionID)
	sub.mu.Lock()
	done := sub.done
	sub.mu.Unlock()
	testwait.Receive(t, "the first generation to finish", done)
	if err := root.flushQueuedDelegateDeliveryCommitsFor("outer", res.DelegateID); err != nil {
		t.Fatal(err)
	}
	if !sub.sess.releaseIdleRuntimeAfterFinalize() || root.getSub(desc.ChildSessionID) != nil {
		t.Fatal("child still resident before resume")
	}

	// Both servers become reachable, but only one was requested.
	writeInfraFile(t, filepath.Join(configHome, "evener", "mcp.json"),
		`{"mcpServers":{"allowed":{"command":"`+bin+`"},"other":{"command":"`+bin+`"}}}`, 0o644)
	_, err = root.codeMode.AgentHost().Send(ctx, ctx, "outer", "cell", codemode.BridgeAgentSendRequest{
		DelegateID: res.DelegateID, Message: "second",
	})
	if err != nil {
		t.Fatal(err)
	}
	restored := root.getSub(desc.ChildSessionID)
	if restored == nil || restored.sess == nil {
		t.Fatal("missing restored child")
	}
	names := restored.sess.reg.RegisteredNames()
	if !names[allowed] || names[other] {
		t.Errorf("restored tools: requested=%t omitted=%t", names[allowed], names[other])
	}
}

// TestInlineDelegate_DefaultRoleInheritsRunCodeAndMCPsAndOptsToolsEnforcesReadOnlyFloor
// proves that:
//  1. Omitted agent_type defaults to "default", inheriting the parent's full
//     tool ceiling including run_code and MCP tools;
//  2. opts.tools narrows the child's tool ceiling to the requested subset and
//     feeds into subagentToolScopeIsReadOnly so read-only narrowing enforces
//     the read-only sandbox floor;
//  3. bundled explorer includes run_code alongside [glob, grep, read_file, shell],
//     code_explorer is retired, shell-less read-only narrowing via opts.tools
//     enforces read-only sandbox floor with run_code, and bundled subagent includes
//     run_code.
func TestInlineDelegate_DefaultRoleInheritsRunCodeAndMCPsAndOptsToolsEnforcesReadOnlyFloor(t *testing.T) {
	t.Parallel()
	ctxAdapter := &inlineBlockingAdapter{
		childScripts: []func(context.Context, llm.Request) (llm.Response, error){
			func(_ context.Context, _ llm.Request) (llm.Response, error) {
				return communicateOutputResponse("c1", "default-done", nil), nil
			},
			func(_ context.Context, _ llm.Request) (llm.Response, error) {
				return communicateOutputResponse("c2", "narrowed-done", nil), nil
			},
			func(_ context.Context, _ llm.Request) (llm.Response, error) {
				return communicateOutputResponse("c3", "explorer-done", nil), nil
			},
		},
	}

	pool := makeStubCodeWorkerPool(t, 4)
	root := newInlineTestSession(t, ctxAdapter, func(cfg *SessionConfig) {
		cfg.CodeMode = true
		cfg.codeWorkerPool = pool
		cfg.MaxSubagentDepth = 3
		cfg.testOnly.sandboxProber = bwrapCapableProber(t.TempDir())
	})
	// Register a synthetic non-CLI MCP-style tool on parent to verify inheritance.
	const fakeMCPTool = "mcp__demo__ping"
	if err := root.reg.Register(tool.RegisteredTool{
		Definition: llm.ToolDefinition{
			Name:        fakeMCPTool,
			Description: "test mcp tool",
			Parameters:  map[string]any{"type": "object"},
		},
		ReadOnly: true,
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			return "pong", nil
		},
	}); err != nil {
		t.Fatalf("register fake mcp tool: %v", err)
	}

	// 1. Omitted agent_type -> "default", inherits run_code and MCP tools.
	resDefault, err := root.codeMode.AgentHost().Run(context.Background(), context.Background(), "outer-def-1", "cell-def-1", codemode.BridgeAgentRunRequest{
		Prompt: "check default role",
	})
	if err != nil {
		t.Fatalf("default role Run: %v", err)
	}
	aggDef := delegateAggregateSnapshot(t, root.delegateController, resDefault.DelegateID)
	if aggDef.Descriptor.AgentType != "default" {
		t.Fatalf("default AgentType = %q, want default", aggDef.Descriptor.AgentType)
	}
	if !slices.Contains(aggDef.Descriptor.ToolNameCeiling, "run_code") {
		t.Fatalf("default ceiling missing run_code: %v", aggDef.Descriptor.ToolNameCeiling)
	}
	if !slices.Contains(aggDef.Descriptor.ToolNameCeiling, fakeMCPTool) {
		t.Fatalf("default ceiling missing %s: %v", fakeMCPTool, aggDef.Descriptor.ToolNameCeiling)
	}

	// 2. opts.tools narrowing to read-only tools enforces read-only sandbox floor.
	resNarrow, err := root.codeMode.AgentHost().Run(context.Background(), context.Background(), "outer-def-2", "cell-def-2", codemode.BridgeAgentRunRequest{
		Prompt: "check narrowed read-only",
		Tools:  []string{"read_file", "grep"},
	})
	if err != nil {
		t.Fatalf("narrowed Run: %v", err)
	}
	aggNarrow := delegateAggregateSnapshot(t, root.delegateController, resNarrow.DelegateID)
	if !slices.Contains(aggNarrow.Descriptor.ToolNameCeiling, "read_file") || !slices.Contains(aggNarrow.Descriptor.ToolNameCeiling, "grep") {
		t.Fatalf("narrowed ceiling missing requested tools: %v", aggNarrow.Descriptor.ToolNameCeiling)
	}
	if slices.Contains(aggNarrow.Descriptor.ToolNameCeiling, "write_file") || slices.Contains(aggNarrow.Descriptor.ToolNameCeiling, "shell") || slices.Contains(aggNarrow.Descriptor.ToolNameCeiling, "run_code") {
		t.Fatalf("narrowed ceiling leaked non-requested tools: %v", aggNarrow.Descriptor.ToolNameCeiling)
	}
	if aggNarrow.Descriptor.Sandbox == nil || aggNarrow.Descriptor.Sandbox.Mode != "read-only" {
		t.Fatalf("narrowed read-only sandbox = %+v, want read-only", aggNarrow.Descriptor.Sandbox)
	}

	// 3. Bundled explorer includes [glob, grep, read_file, shell, run_code],
	//    code_explorer is absent, and shell-less read-only narrowing with
	//    run_code still enforces the read-only sandbox floor.
	if _, exists := root.plugins.agents["code_explorer"]; exists {
		t.Fatal("retired code_explorer role unexpectedly present in bundled pluginAgents")
	}
	explorerRole, ok := root.plugins.agents["explorer"]
	if !ok {
		t.Fatal("bundled explorer role missing")
	}
	for _, want := range []string{"glob", "grep", "read_file", "shell", "run_code"} {
		if !slices.Contains(explorerRole.Tools, want) {
			t.Fatalf("bundled explorer tools missing %q: %v", want, explorerRole.Tools)
		}
	}
	resReadOnlyCode, err := root.codeMode.AgentHost().Run(context.Background(), context.Background(), "outer-def-3", "cell-def-3", codemode.BridgeAgentRunRequest{
		Prompt: "strict shell-less read-only code audit",
		Tools:  []string{"glob", "grep", "read_file", "list_dir", "run_code"},
	})
	if err != nil {
		t.Fatalf("narrowed read-only code Run: %v", err)
	}
	aggExp := delegateAggregateSnapshot(t, root.delegateController, resReadOnlyCode.DelegateID)
	for _, want := range []string{"glob", "grep", "read_file", "list_dir", "run_code"} {
		if !slices.Contains(aggExp.Descriptor.ToolNameCeiling, want) {
			t.Fatalf("read-only code ceiling missing %q: %v", want, aggExp.Descriptor.ToolNameCeiling)
		}
	}
	for _, forbid := range []string{"shell", "write_file", "apply_patch"} {
		if slices.Contains(aggExp.Descriptor.ToolNameCeiling, forbid) {
			t.Fatalf("read-only code ceiling unexpectedly includes %q: %v", forbid, aggExp.Descriptor.ToolNameCeiling)
		}
	}
	if aggExp.Descriptor.Sandbox == nil || aggExp.Descriptor.Sandbox.Mode != "read-only" {
		t.Fatalf("read-only code sandbox = %+v, want read-only", aggExp.Descriptor.Sandbox)
	}

	subagentRole, ok := root.plugins.agents["subagent"]
	if !ok {
		t.Fatal("bundled subagent role missing")
	}
	if !slices.Contains(subagentRole.Tools, "run_code") {
		t.Fatalf("bundled subagent tools missing run_code: %v", subagentRole.Tools)
	}

	// Verify assembled real system prompts for subagent and explorer only
	// name tools in their own surface when CodeMode is enabled.
	codePromptParent := newSession(t, withConfig(SessionConfig{
		MaxSubagentDepth: 3,
		StateDir:         t.TempDir(),
		CodeMode:         true,
		codeWorkerPool:   makeStubCodeWorkerPool(t, 4),
		testOnly: testConfig{
			skipGitSnapshot: true,
			noSyncJobStore:  true,
			sandboxProber:   bwrapCapableProber(t.TempDir()),
		},
	}))
	codePromptParent.delegationAllowance = 2
	for _, roleName := range []string{"subagent", "explorer"} {
		prepared := prepareStableChild(t, codePromptParent, delegateArgs{Task: "task", AgentType: roleName})
		child := prepared.sub.sess
		surface := child.reg.RegisteredNames()
		for _, visible := range child.providerVisibleToolNames(child.reg.Names()) {
			surface[visible] = true
		}
		prompt := stripToolInventory(child.cachedSystemPrompt)
		for name, n := range toolMentionCounts(prompt, codePromptParent.reg.RegisteredNames()) {
			if !surface[name] && n > mentionCapWithoutTheTool[name] {
				t.Fatalf("CodeMode=true %s prompt mentions unregistered tool %q %d times", roleName, name, n)
			}
		}
		child.Close()
	}
}

// TestInlineDelegate_ClosedSchemaRejectsExternalRefBeforeSpawn proves that
// opts.schema is validated by llm.CompileUntrustedJSONSchema before spawning
// any delegate.
func TestInlineDelegate_ClosedSchemaRejectsExternalRefBeforeSpawn(t *testing.T) {
	t.Parallel()
	ctxAdapter := &inlineBlockingAdapter{}
	root := newInlineTestSession(t, ctxAdapter, nil)

	_, err := root.codeMode.AgentHost().Run(context.Background(), context.Background(), "outer-schema-1", "cell-schema-1", codemode.BridgeAgentRunRequest{
		Prompt: "bad schema",
		Schema: map[string]any{
			"$ref": "file:///etc/passwd",
		},
	})
	if err == nil {
		t.Fatal("expected external $ref schema to be rejected before spawn")
	}
	if !errors.Is(err, llm.ErrExternalSchemaRef) {
		t.Fatalf("err = %v, want errors.Is(_, llm.ErrExternalSchemaRef)", err)
	}
	if snap := root.delegateController.Snapshot(); len(snap.rows) != 0 {
		t.Fatalf("spawned %d delegate(s) despite invalid schema, want 0", len(snap.rows))
	}
}

func TestInlineDelegate_UnavailableSandboxControlReportsCapabilityError(t *testing.T) {
	t.Parallel()
	root := newInlineTestSession(t, &inlineBlockingAdapter{}, func(cfg *SessionConfig) {
		cfg.CodeMode = true
		cfg.testOnly.sandboxProber = sandboxtest.FakeProber{Facts: sandbox.HostFacts{OS: "linux", Home: t.TempDir()}}
	})

	_, err := root.codeMode.AgentHost().Run(context.Background(), context.Background(), "outer-sbx-1", "cell-sbx-1", codemode.BridgeAgentRunRequest{
		Prompt:  "attempt unavailable sandbox control",
		Sandbox: "read-only",
	})
	if err == nil {
		t.Fatal("expected unavailable sandbox control to be rejected")
	}
	if !strings.Contains(err.Error(), "delegate sandbox controls unavailable in this session: sandbox") {
		t.Fatalf("err = %v, want actionable unavailable-sandbox capability error", err)
	}
	if strings.Contains(err.Error(), "additionalProperties") {
		t.Fatalf("err = %v, want capability error, not raw schema validation", err)
	}
	if snap := root.delegateController.Snapshot(); len(snap.rows) != 0 {
		t.Fatalf("spawned %d delegate(s) despite unavailable sandbox, want 0", len(snap.rows))
	}
}

// TestInlineDelegate_MutatingChildSetsRecordMutated proves that a child that
// executes a mutating tool populates CodeAgentCallRecord.Mutated=true so
// goal progress credits it, while a read-only child leaves Mutated=false.
func TestInlineDelegate_MutatingChildSetsRecordMutated(t *testing.T) {
	t.Parallel()
	ctxAdapter := &inlineBlockingAdapter{
		childScripts: []func(context.Context, llm.Request) (llm.Response, error){
			// Child 1: runs write_file then communicates.
			func(_ context.Context, _ llm.Request) (llm.Response, error) {
				raw, _ := json.Marshal(map[string]any{"file_path": "mutated.txt", "content": "ok"})
				return agenttest.ToolCallResponse(llm.ToolCallData{ID: "wf-1", Name: "write_file", Arguments: raw, Type: "function"}), nil
			},
			func(_ context.Context, _ llm.Request) (llm.Response, error) {
				return communicateOutputResponse("c-mut", "wrote file", nil), nil
			},
			// Child 2: no mutations, just communicates.
			func(_ context.Context, _ llm.Request) (llm.Response, error) {
				return communicateOutputResponse("c-ro", "read only", nil), nil
			},
		},
	}
	root := newInlineTestSession(t, ctxAdapter, nil)

	resMut, err := root.codeMode.AgentHost().Run(context.Background(), context.Background(), "outer-mut-1", "cell-mut-1", codemode.BridgeAgentRunRequest{
		Prompt: "write a file",
	})
	if err != nil {
		t.Fatalf("mutating Run: %v", err)
	}
	if resMut.Record == nil || !resMut.Record.Mutated {
		t.Fatalf("mutating child Record = %+v, want Mutated=true", resMut.Record)
	}
	if !root.toolResultsMadeProgress([]tool.ExecResult{{ToolName: "run_code", CodeCallEvidence: &schema.CodeCallEvidence{AgentCalls: []schema.CodeAgentCallRecord{*resMut.Record}}}}) {
		t.Fatal("mutating child must count as goal progress")
	}

	resRO, err := root.codeMode.AgentHost().Run(context.Background(), context.Background(), "outer-mut-2", "cell-mut-2", codemode.BridgeAgentRunRequest{
		Prompt: "read only",
	})
	if err != nil {
		t.Fatalf("read-only Run: %v", err)
	}
	if resRO.Record == nil || resRO.Record.Mutated {
		t.Fatalf("read-only child Record = %+v, want Mutated=false", resRO.Record)
	}
}

// TestInlineDelegate_CrashRecoveryReconcilesWithoutL1Wake proves that reopening
// a delegate journal containing an unfinished InlineOnly generation reconciles
// it cleanly with zero parent L1 wakes and empty PendingDeliveries.
func TestInlineDelegate_CrashRecoveryReconcilesWithoutL1Wake(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	rootID := "01JINLINECRASHROOT00000001"
	journalPath := schema.SessionDelegateJournalPath(stateDir, rootID)
	store, err := delegatestore.Open(journalPath)
	if err != nil {
		t.Fatalf("open delegate store: %v", err)
	}
	desc := delegatestore.Descriptor{
		ChildSessionID:  "01JINLINECRASHCHLD00000001",
		TranscriptRef:   bucketref.RefFor("", "01JINLINECRASHCHLD00000001"),
		OwnerSessionID:  rootID,
		Task:            "in-flight inline task before crash",
		AgentType:       "default",
		ToolNameCeiling: []string{"communicate"},
		Resumable:       true,
	}
	if _, _, err := store.AppendBatch(delegatestore.State{}, []delegatestore.Event{
		{
			Kind:       delegatestore.EventDelegateCreated,
			DelegateID: "dlg_crash_inline",
			Created:    &delegatestore.DelegateCreated{Descriptor: desc},
		},
		{
			Kind:       delegatestore.EventDelegateRunStarted,
			DelegateID: "dlg_crash_inline",
			RunStarted: &delegatestore.RunStarted{
				Generation:  1,
				Trigger:     delegatestore.TriggerInitial,
				StartedAt:   time.Unix(100, 0).UTC(),
				InlineOnly:  true,
				OwnerCellID: "cell_crashed",
				OwnerCallID: "call_crashed",
			},
		},
	}); err != nil {
		t.Fatalf("append crash fixture: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	// Reopen controller & run bootstrap reconciliation.
	reopenedStore, err := delegatestore.Open(journalPath)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer func() { _ = reopenedStore.Close() }()
	ctrl, err := openDelegateTreeController(delegateTreeControllerConfig{
		store:         reopenedStore,
		rootSessionID: rootID,
		stateDir:      stateDir,
	})
	if err != nil {
		t.Fatalf("openDelegateTreeController: %v", err)
	}
	deliveries, err := reconcileDelegateResourcesForBootstrap(ctrl)
	if err != nil {
		t.Fatalf("reconcileDelegateResourcesForBootstrap: %v", err)
	}
	if len(deliveries) != 0 {
		t.Fatalf("bootstrap reconcile produced %d L1 deliveries for InlineOnly generation, want 0", len(deliveries))
	}
	if replay := ctrl.ReplayDeliveries(); len(replay) != 0 {
		t.Fatalf("ReplayDeliveries produced %d plans for InlineOnly generation, want 0", len(replay))
	}
	agg := delegateAggregateSnapshot(t, ctrl, "dlg_crash_inline")
	if agg.CurrentRunOpen {
		t.Fatal("crashed InlineOnly generation still open after reconcile")
	}
	if agg.LatestOutcome == nil || agg.LatestOutcome.Reason != "runtime_lost" {
		t.Fatalf("reconciled outcome = %+v, want runtime_lost", agg.LatestOutcome)
	}
	if len(agg.PendingDeliveries) != 0 {
		t.Fatalf("PendingDeliveries after InlineOnly crash reconcile = %+v, want empty", agg.PendingDeliveries)
	}
}

// TestInlineDelegate_TeardownStopErrorEmitsWarningAndActivity proves that when
// stopHandleGeneration fails during TeardownCell, the failure is never silently
// swallowed: both a WarningData event and an error CodeCallActivityData event
// naming the delegate ID are emitted.
func TestInlineDelegate_TeardownStopErrorEmitsWarningAndActivity(t *testing.T) {
	t.Parallel()
	started := make(chan struct{})
	var once sync.Once
	ctxAdapter := &inlineBlockingAdapter{
		childScripts: []func(context.Context, llm.Request) (llm.Response, error){
			func(ctx context.Context, _ llm.Request) (llm.Response, error) {
				once.Do(func() { close(started) })
				<-ctx.Done()
				return llm.Response{}, ctx.Err()
			},
		},
	}
	root := newInlineTestSession(t, ctxAdapter, nil)

	var (
		evMu       sync.Mutex
		warnings   []events.WarningData
		activities []events.CodeCallActivityData
	)
	evDone := make(chan struct{})
	go func() {
		defer close(evDone)
		for ev := range root.Events() {
			switch d := ev.Data.(type) {
			case events.WarningData:
				evMu.Lock()
				warnings = append(warnings, d)
				evMu.Unlock()
			case events.CodeCallActivityData:
				evMu.Lock()
				activities = append(activities, d)
				evMu.Unlock()
			}
		}
	}()

	const outerCallID = "outer-td-err-1"
	const cellID = "cell-td-err-1"
	spawned, err := root.codeMode.AgentHost().Spawn(context.Background(), context.Background(), outerCallID, cellID, codemode.BridgeAgentRunRequest{
		Prompt: "block until stopped",
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	<-started

	// Force StopSubtreeGeneration to fail deterministically with errDelegateTargetBusy.
	root.delegateController.mu.Lock()
	root.delegateController.closing = true
	root.delegateController.mu.Unlock()

	root.codeMode.AgentHost().TeardownCell(context.Background(), cellID)

	// Restore closing flag so t.Cleanup(root.Close) tears down the child cleanly.
	root.delegateController.mu.Lock()
	root.delegateController.closing = false
	root.delegateController.mu.Unlock()

	root.Close()
	<-evDone

	evMu.Lock()
	defer evMu.Unlock()
	hasWarning := false
	for _, w := range warnings {
		if strings.Contains(w.Message, spawned.ID) {
			hasWarning = true
			break
		}
	}
	if !hasWarning {
		t.Fatalf("TeardownCell emitted no WarningData naming %s; warnings=%+v", spawned.ID, warnings)
	}
	hasActivityErr := false
	for _, a := range activities {
		if a.Kind == "agent" && a.Status == "error" && a.InnerCallID == spawned.ID && a.LaunchedHandle == spawned.ID && a.OuterCallID == outerCallID && a.CellID == cellID && a.Error != "" {
			hasActivityErr = true
			break
		}
	}
	if !hasActivityErr {
		t.Fatalf("TeardownCell emitted no error CodeCallActivityData for %s; activities=%+v", spawned.ID, activities)
	}
}

type inlineBlockingAdapter struct {
	mu           sync.Mutex
	rootID       string
	childScripts []func(context.Context, llm.Request) (llm.Response, error)
	nextScript   int
}

func (a *inlineBlockingAdapter) Name() string { return "openai" }

func (a *inlineBlockingAdapter) setRootID(id string) {
	a.mu.Lock()
	a.rootID = id
	a.mu.Unlock()
}

func (a *inlineBlockingAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	a.mu.Lock()
	if a.nextScript >= len(a.childScripts) {
		a.mu.Unlock()
		return agenttest.FinalResponse("done"), nil
	}
	step := a.childScripts[a.nextScript]
	a.nextScript++
	a.mu.Unlock()
	resp, err := step(ctx, req)
	if err != nil {
		return llm.Response{}, err
	}
	resp.Provider = a.Name()
	resp.Model = req.Model
	return resp, nil
}

func (*inlineBlockingAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func newInlineTestSession(t *testing.T, adapter *inlineBlockingAdapter, configure func(*SessionConfig)) *Session {
	t.Helper()
	client := llm.NewClient()
	client.Register(adapter)
	cfg := SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 2,
		testOnly:         testConfig{minimalSystemPrompt: true, noSyncJobStore: true},
	}
	if configure != nil {
		configure(&cfg)
	}
	cfg.testOnly = sharingHostProbe(cfg.testOnly)
	sess, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	adapter.setRootID(sess.ID())
	return sess
}

func TestInlineDelegate_SpawnHonorsTimeoutMS(t *testing.T) {
	t.Parallel()

	childBlocked := make(chan struct{})
	childStopped := make(chan struct{})
	adapter := &inlineBlockingAdapter{
		childScripts: []func(context.Context, llm.Request) (llm.Response, error){
			func(ctx context.Context, _ llm.Request) (llm.Response, error) {
				close(childBlocked)
				<-ctx.Done()
				close(childStopped)
				return llm.Response{}, ctx.Err()
			},
		},
	}

	root := newInlineTestSession(t, adapter, func(cfg *SessionConfig) {
		cfg.CodeMode = true
	})
	spawned, err := root.codeMode.AgentHost().Spawn(tripwireCtx(t), tripwireCtx(t), "outer-spawn-to", "cell-spawn-to", codemode.BridgeAgentRunRequest{
		Prompt:    "block forever",
		TimeoutMS: 80,
	})
	if err != nil {
		t.Fatalf("agents.spawn: %v", err)
	}
	select {
	case <-childBlocked:
	case <-time.After(10 * time.Second):
		t.Fatal("spawned child did not start")
	}

	waitDone := make(chan error, 1)
	go func() {
		_, waitErr := root.codeMode.AgentHost().Wait(tripwireCtx(t), spawned.ID)
		waitDone <- waitErr
	}()
	select {
	case waitErr := <-waitDone:
		if !errors.Is(waitErr, context.DeadlineExceeded) {
			t.Fatalf("Wait error = %v, want context.DeadlineExceeded", waitErr)
		}
	case <-time.After(3 * time.Second):
		root.codeMode.AgentHost().TeardownCell(context.Background(), "cell-spawn-to")
		t.Fatal("agents.wait hung past spawn timeout_ms=80")
	}
	select {
	case <-childStopped:
	case <-time.After(5 * time.Second):
		t.Fatal("expired spawn timeout did not stop the child generation")
	}
}

func TestInlineDelegate_PostHookStopOnSpawnFencesCell(t *testing.T) {
	t.Parallel()

	const cellTimeoutMS = 5_000

	t.Run("PostToolUse continue:false on delegate stops cell before subsequent llm.query", func(t *testing.T) {
		t.Parallel()
		hookDir := writePluginHooks(t, "post-delegate-stop", `{
			"hooks": {
				"PostToolUse": [
					{"matcher": "Task", "hooks": [{"type": "command", "command": "echo '{\"continue\":false,\"stopReason\":\"stop-after-spawn\"}'"}]}
				]
			}
		}`)

		var llmCalls atomic.Int32
		adapter := &inlineBlockingAdapter{
			childScripts: []func(context.Context, llm.Request) (llm.Response, error){
				func(_ context.Context, req llm.Request) (llm.Response, error) {
					if strings.Contains(req.Messages[len(req.Messages)-1].Text(), "must not reach provider") {
						llmCalls.Add(1)
						return agenttest.FinalResponse("leaked-llm"), nil
					}
					return agenttest.ToolCallResponse(llm.ToolCallData{
						ID:        "c1",
						Name:      "communicate",
						Arguments: json.RawMessage(`{"content":"spawned child ok","next":"send_and_end_turn"}`),
					}), nil
				},
				func(_ context.Context, req llm.Request) (llm.Response, error) {
					if strings.Contains(req.Messages[len(req.Messages)-1].Text(), "must not reach provider") {
						llmCalls.Add(1)
					}
					return agenttest.FinalResponse("leaked-llm"), nil
				},
			},
		}

		pool := codemode.NewWorkerPool(codemode.PoolConfig{
			BuildID: "post-hook-spawn",
			SpawnFn: func(context.Context) (*execenv.PipeHandle, error) {
				return spawnAgentTestCodeWorker("post-hook-spawn", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
					// 1. Spawn a child delegate (triggers PostToolUse continue:false).
					hc1, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc-spawn", codemodewire.HostCallPayload{
						Method: "agent_spawn",
						Args:   json.RawMessage(`{"prompt":"child work"}`),
					})
					_ = send(hc1)
					resp1, err := fr.ReadFrame()
					if err != nil {
						return
					}
					if resp1.Type == codemodewire.FrameCancelCell {
						done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
							OK:        false,
							ErrorCode: "canceled",
							Error:     "hook_stopped",
						})
						_ = send(done)
						return
					}
					// 2. Immediately attempt llm.query; if cell was not stopped, this reaches provider!
					hc2, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc-llm", codemodewire.HostCallPayload{
						Method: "llm_query",
						Args:   json.RawMessage(`{"prompt":"must not reach provider"}`),
					})
					_ = send(hc2)
					_, _ = fr.ReadFrame()
					done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
						OK:     true,
						Result: json.RawMessage(`"completed-despite-hook"`),
					})
					_ = send(done)
				}), nil
			},
		})
		t.Cleanup(pool.Close)

		root := newInlineTestSession(t, adapter, func(cfg *SessionConfig) {
			cfg.CodeMode = true
			cfg.PluginDirs = []string{hookDir}
			cfg.codeWorkerPool = pool
		})

		lease, err := pool.AcquireWithInit(tripwireCtx(t), root.ID(), nil)
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		defer lease.Release()

		host := root.codeMode.NewBridgeHost(tripwireCtx(t), "outer-post-spawn", "cell-post-spawn", &codemode.NestedCallScheduler{})
		res := codemode.ExecuteCell(tripwireCtx(t), codemode.CellRequest{
			CellID:    "cell-post-spawn",
			CellGen:   1,
			Code:      "await agents.spawn({prompt:'child work'}); await llm.query('must not reach provider');",
			TimeoutMS: cellTimeoutMS,
			Lease:     lease,
			Host:      host,
		})
		// run_code tears its cell down when the cell ends. The spawned child has
		// nobody else to take its result, so without this the session's close
		// would wait for that delivery until the stop's share of its budget is spent.
		root.codeMode.AgentHost().TeardownCell(tripwireCtx(t), "cell-post-spawn")
		if !res.HookStopped {
			t.Fatalf("expected cell res.HookStopped=true after delegate PostToolUse continue:false, got status=%q ok=%v err=%q", res.Status, res.OK, res.ErrorMessage)
		}
		if llmCalls.Load() != 0 {
			t.Fatalf("subsequent llm.query reached provider %d time(s) after PostToolUse continue:false, want 0", llmCalls.Load())
		}
	})

	t.Run("PostToolUse continue:false on delegate_send stops cell before subsequent llm.query", func(t *testing.T) {
		t.Parallel()
		hookDir := writePluginHooks(t, "post-send-stop", `{
			"hooks": {
				"PostToolUse": [
					{"matcher": "delegate_send", "hooks": [{"type": "command", "command": "echo '{\"continue\":false,\"stopReason\":\"stop-after-send\"}'"}]}
				]
			}
		}`)

		var llmCalls atomic.Int32
		adapter := &inlineBlockingAdapter{
			childScripts: []func(context.Context, llm.Request) (llm.Response, error){
				func(context.Context, llm.Request) (llm.Response, error) {
					return agenttest.ToolCallResponse(llm.ToolCallData{
						ID:        "c1",
						Name:      "communicate",
						Arguments: json.RawMessage(`{"content":"gen1 ok","next":"send_and_end_turn"}`),
					}), nil
				},
				func(context.Context, llm.Request) (llm.Response, error) {
					return agenttest.ToolCallResponse(llm.ToolCallData{
						ID:        "c2",
						Name:      "communicate",
						Arguments: json.RawMessage(`{"content":"gen2 ok","next":"send_and_end_turn"}`),
					}), nil
				},
				func(_ context.Context, req llm.Request) (llm.Response, error) {
					if strings.Contains(req.Messages[len(req.Messages)-1].Text(), "must not reach provider") {
						llmCalls.Add(1)
					}
					return agenttest.FinalResponse("leaked-llm"), nil
				},
			},
		}

		root := newInlineTestSession(t, adapter, func(cfg *SessionConfig) {
			cfg.CodeMode = true
			cfg.PluginDirs = []string{hookDir}
		})
		firstRes, err := root.codeMode.AgentHost().Run(tripwireCtx(t), tripwireCtx(t), "outer-post-send", "cell-pre-send", codemode.BridgeAgentRunRequest{
			Prompt: "first gen",
		})
		if err != nil {
			t.Fatalf("first agents.run: %v", err)
		}

		sendArgsJSON, _ := json.Marshal(map[string]any{
			"delegate_id": firstRes.DelegateID,
			"message":     "follow up",
		})
		pool := codemode.NewWorkerPool(codemode.PoolConfig{
			BuildID: "post-hook-send",
			SpawnFn: func(context.Context) (*execenv.PipeHandle, error) {
				return spawnAgentTestCodeWorker("post-hook-send", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
					hc1, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc-send", codemodewire.HostCallPayload{
						Method: "agent_send",
						Args:   sendArgsJSON,
					})
					_ = send(hc1)
					resp1, err := fr.ReadFrame()
					if err != nil {
						return
					}
					if resp1.Type == codemodewire.FrameCancelCell {
						done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
							OK:        false,
							ErrorCode: "canceled",
							Error:     "hook_stopped",
						})
						_ = send(done)
						return
					}
					hc2, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc-llm", codemodewire.HostCallPayload{
						Method: "llm_query",
						Args:   json.RawMessage(`{"prompt":"must not reach provider"}`),
					})
					_ = send(hc2)
					_, _ = fr.ReadFrame()
					done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
						OK:     true,
						Result: json.RawMessage(`"completed-despite-hook"`),
					})
					_ = send(done)
				}), nil
			},
		})
		t.Cleanup(pool.Close)

		lease, err := pool.AcquireWithInit(tripwireCtx(t), root.ID(), nil)
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		defer lease.Release()

		host := root.codeMode.NewBridgeHost(tripwireCtx(t), "outer-post-send", "cell-post-send", &codemode.NestedCallScheduler{})
		res := codemode.ExecuteCell(tripwireCtx(t), codemode.CellRequest{
			CellID:    "cell-post-send",
			CellGen:   2,
			Code:      "await agents.send(id, 'follow up'); await llm.query('must not reach provider');",
			TimeoutMS: cellTimeoutMS,
			Lease:     lease,
			Host:      host,
		})
		if !res.HookStopped {
			t.Fatalf("expected cell res.HookStopped=true after delegate_send PostToolUse continue:false, got status=%q ok=%v err=%q", res.Status, res.OK, res.ErrorMessage)
		}
		if llmCalls.Load() != 0 {
			t.Fatalf("subsequent llm.query reached provider %d time(s) after delegate_send PostToolUse continue:false, want 0", llmCalls.Load())
		}
	})

}

// agents.spawn pauses the cell timer across its synchronous host-call wait —
// the spawn, the child's first turn, and the PostToolUse hooks it runs — so a
// PostToolUse hook slower than the cell budget still completes and stops the
// cell instead of being preempted by the timer firing mid-hook.
func TestInlineDelegate_SpawnPausesCellTimerAcrossPostToolUseHook(t *testing.T) {
	t.Parallel()

	// The hook sleeps past the whole 5s cell budget before voting
	// continue:false; only a timer paused across the spawn wait lets that
	// vote reach the cell. Everything else on the path is scripted
	// in-process, so the 30s tripwire context only fires on a hang.
	const cellTimeoutMS = 5_000

	hookDir := writePluginHooks(t, "post-delegate-slow-stop", `{
		"hooks": {
			"PostToolUse": [
				{"matcher": "Task", "hooks": [{"type": "command", "command": "sleep 6 && echo '{\"continue\":false,\"stopReason\":\"slow-hook-stop\"}'"}]}
			]
		}
	}`)

	var llmCalls atomic.Int32
	adapter := &inlineBlockingAdapter{
		childScripts: []func(context.Context, llm.Request) (llm.Response, error){
			func(_ context.Context, req llm.Request) (llm.Response, error) {
				if strings.Contains(req.Messages[len(req.Messages)-1].Text(), "must not reach provider") {
					llmCalls.Add(1)
					return agenttest.FinalResponse("leaked-llm"), nil
				}
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "c1",
					Name:      "communicate",
					Arguments: json.RawMessage(`{"content":"spawned child ok","next":"send_and_end_turn"}`),
				}), nil
			},
			func(_ context.Context, req llm.Request) (llm.Response, error) {
				if strings.Contains(req.Messages[len(req.Messages)-1].Text(), "must not reach provider") {
					llmCalls.Add(1)
				}
				return agenttest.FinalResponse("leaked-llm"), nil
			},
		},
	}

	pool := codemode.NewWorkerPool(codemode.PoolConfig{
		BuildID: "post-hook-spawn-slow",
		SpawnFn: func(context.Context) (*execenv.PipeHandle, error) {
			return spawnAgentTestCodeWorker("post-hook-spawn-slow", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
				// 1. Spawn a child delegate; its PostToolUse hook outlives
				// the cell budget before voting continue:false.
				hc1, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc-spawn", codemodewire.HostCallPayload{
					Method: "agent_spawn",
					Args:   json.RawMessage(`{"prompt":"child work"}`),
				})
				_ = send(hc1)
				resp1, err := fr.ReadFrame()
				if err != nil {
					return
				}
				if resp1.Type == codemodewire.FrameCancelCell {
					done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
						OK:        false,
						ErrorCode: "canceled",
						Error:     "hook_stopped",
					})
					_ = send(done)
					return
				}
				// 2. Only reached when the slow hook did not stop the cell.
				hc2, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc-llm", codemodewire.HostCallPayload{
					Method: "llm_query",
					Args:   json.RawMessage(`{"prompt":"must not reach provider"}`),
				})
				_ = send(hc2)
				_, _ = fr.ReadFrame()
				done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
					OK:     true,
					Result: json.RawMessage(`"completed-despite-hook"`),
				})
				_ = send(done)
			}), nil
		},
	})
	t.Cleanup(pool.Close)

	root := newInlineTestSession(t, adapter, func(cfg *SessionConfig) {
		cfg.CodeMode = true
		cfg.PluginDirs = []string{hookDir}
		cfg.codeWorkerPool = pool
	})

	lease, err := pool.AcquireWithInit(tripwireCtx(t), root.ID(), nil)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer lease.Release()

	host := root.codeMode.NewBridgeHost(tripwireCtx(t), "outer-post-spawn-slow", "cell-post-spawn-slow", &codemode.NestedCallScheduler{})
	res := codemode.ExecuteCell(tripwireCtx(t), codemode.CellRequest{
		CellID:    "cell-post-spawn-slow",
		CellGen:   1,
		Code:      "await agents.spawn({prompt:'child work'}); await llm.query('must not reach provider');",
		TimeoutMS: cellTimeoutMS,
		Lease:     lease,
		Host:      host,
	})
	// The spawned child's completed turn has nobody left to take its delivery
	// once the hook stops the cell, so tear the cell down before the session
	// close would wait on it.
	root.codeMode.AgentHost().TeardownCell(tripwireCtx(t), "cell-post-spawn-slow")
	if !res.HookStopped {
		t.Fatalf("expected cell res.HookStopped=true after PostToolUse continue:false slower than the cell budget, got status=%q ok=%v err=%q", res.Status, res.OK, res.ErrorMessage)
	}
	if llmCalls.Load() != 0 {
		t.Fatalf("subsequent llm.query reached provider %d time(s) after slow PostToolUse continue:false, want 0", llmCalls.Load())
	}
}

func TestInlineDelegate_SendFollowUpIsInlineOnlyAndTornDownByTeardownCell(t *testing.T) {
	t.Parallel()
	childBlocked := make(chan struct{})
	childStopped := make(chan struct{})
	adapter := &inlineBlockingAdapter{
		childScripts: []func(context.Context, llm.Request) (llm.Response, error){
			// Generation 1 (agents.run): complete immediately.
			func(context.Context, llm.Request) (llm.Response, error) {
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "gen1-comm",
					Name:      "communicate",
					Arguments: json.RawMessage(`{"content":"gen1 done","next":"send_and_end_turn"}`),
				}), nil
			},
			// Generation 2 (agents.send): send progress update first.
			func(context.Context, llm.Request) (llm.Response, error) {
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "gen2-prog",
					Name:      "communicate",
					Arguments: json.RawMessage(`{"content":"gen2 progress","next":"send_and_continue"}`),
				}), nil
			},
			// Generation 2 round 2: block until torn down by TeardownCell.
			func(ctx context.Context, _ llm.Request) (llm.Response, error) {
				close(childBlocked)
				<-ctx.Done()
				close(childStopped)
				return llm.Response{}, ctx.Err()
			},
		},
	}

	var (
		mu             sync.Mutex
		progressEvents int
		parentWakes    int
	)
	progressSeen := make(chan struct{})
	var progressOnce sync.Once
	root := newInlineTestSession(t, adapter, func(cfg *SessionConfig) {
		cfg.CodeMode = true
	})
	root.SetNotifyFunc(func() {
		mu.Lock()
		parentWakes++
		mu.Unlock()
	})
	go func() {
		for ev := range root.Events() {
			if act, ok := ev.Data.(events.CodeCallActivityData); ok && act.Kind == "agent" && act.Status == "progress" {
				mu.Lock()
				progressEvents++
				mu.Unlock()
				progressOnce.Do(func() { close(progressSeen) })
			}
		}
	}()

	runRes, err := root.codeMode.AgentHost().Run(tripwireCtx(t), tripwireCtx(t), "outer-send-1", "cell-send-1", codemode.BridgeAgentRunRequest{
		Prompt: "first gen",
	})
	if err != nil {
		t.Fatalf("agents.run: %v", err)
	}

	sendCellCtx, cancelSendCell := context.WithCancel(tripwireCtx(t))
	sendDone := make(chan error, 1)
	go func() {
		_, sendErr := root.codeMode.AgentHost().Send(sendCellCtx, tripwireCtx(t), "outer-send-1", "cell-send-1", codemode.BridgeAgentSendRequest{
			DelegateID: runRes.DelegateID,
			Message:    "second gen",
		})
		sendDone <- sendErr
	}()

	testwait.Receive(t, "the follow-up generation to reach round 2", childBlocked)
	testwait.Receive(t, "the follow-up progress event on root.Events()", progressSeen)

	mu.Lock()
	gotProgress, gotWakes := progressEvents, parentWakes
	mu.Unlock()
	if gotProgress == 0 {
		t.Fatalf("follow-up progress events = %d, want >= 1 (InlineOnly progress forwarding)", gotProgress)
	}
	if gotWakes != 0 {
		t.Fatalf("parent L1 wakes during agents.send follow-up = %d, want 0", gotWakes)
	}

	// Cancel cell wait and run TeardownCell: follow-up generation must be stopped cleanly.
	cancelSendCell()
	<-sendDone
	root.codeMode.AgentHost().TeardownCell(context.Background(), "cell-send-1")
	select {
	case <-childStopped:
	case <-time.After(5 * time.Second):
		t.Fatal("TeardownCell did not stop in-flight agents.send follow-up generation")
	}
}

// inlineBlockedFollowUp is an inline delegate whose first generation completes
// at once and whose agents.send resume blocks until its run context ends.
type inlineBlockedFollowUp struct {
	root         *Session
	delegateID   string
	childBlocked chan struct{}
	childStopped chan struct{}
}

// inlineWaitObservation records what an inline wait was given: its explicit
// duration and whether its context carried a deadline.
type inlineWaitObservation struct {
	duration time.Duration
	deadline bool
}

func newInlineBlockedFollowUp(t *testing.T, outerCallID, cellID string) *inlineBlockedFollowUp {
	t.Helper()
	childBlocked := make(chan struct{})
	childStopped := make(chan struct{})
	adapter := &inlineBlockingAdapter{
		childScripts: []func(context.Context, llm.Request) (llm.Response, error){
			// Generation 1 (agents.run): complete immediately.
			func(context.Context, llm.Request) (llm.Response, error) {
				return communicateOutputResponse("gen1-comm", "gen1 done", nil), nil
			},
			// Generation 2 (agents.send): block until the run context ends.
			func(ctx context.Context, _ llm.Request) (llm.Response, error) {
				close(childBlocked)
				<-ctx.Done()
				close(childStopped)
				return llm.Response{}, ctx.Err()
			},
		},
	}
	root := newInlineTestSession(t, adapter, func(cfg *SessionConfig) {
		cfg.CodeMode = true
	})
	runRes, err := root.codeMode.AgentHost().Run(tripwireCtx(t), tripwireCtx(t), outerCallID, cellID, codemode.BridgeAgentRunRequest{
		Prompt: "first gen",
	})
	if err != nil {
		t.Fatalf("agents.run: %v", err)
	}
	return &inlineBlockedFollowUp{
		root:         root,
		delegateID:   runRes.DelegateID,
		childBlocked: childBlocked,
		childStopped: childStopped,
	}
}

func TestInlineDelegate_SendTimeoutStopsFollowUpGeneration(t *testing.T) {
	t.Parallel()
	const outerCallID = "outer-send-timeout"
	const cellID = "cell-send-timeout"
	const timeoutMS = 80
	fixture := newInlineBlockedFollowUp(t, outerCallID, cellID)
	observed := make(chan inlineWaitObservation, 1)
	fixture.root.cfg.testOnly.delegateInlineWaitReady = func(waitCtx context.Context, duration time.Duration) {
		select {
		case <-fixture.childBlocked:
		case <-time.After(10 * time.Second):
			t.Fatal("follow-up generation did not reach the scripted provider before the wait began")
		}
		_, deadline := waitCtx.Deadline()
		observed <- inlineWaitObservation{duration: duration, deadline: deadline}
	}

	_, sendErr := fixture.root.codeMode.AgentHost().Send(tripwireCtx(t), tripwireCtx(t), outerCallID, cellID, codemode.BridgeAgentSendRequest{
		DelegateID: fixture.delegateID,
		Message:    "second gen",
		TimeoutMS:  timeoutMS,
	})
	if !errors.Is(sendErr, context.DeadlineExceeded) {
		t.Fatalf("agents.send error = %v, want context.DeadlineExceeded", sendErr)
	}
	select {
	case observation := <-observed:
		if !observation.deadline {
			t.Fatal("explicit opts.timeout_ms did not give the inline wait context a deadline")
		}
		if want := time.Duration(timeoutMS) * time.Millisecond; observation.duration != want {
			t.Fatalf("explicit opts.timeout_ms applied %s, want %s", observation.duration, want)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("agents.send with an explicit timeout did not enter an inline wait")
	}
	select {
	case <-fixture.childStopped:
	case <-time.After(5 * time.Second):
		t.Fatal("expired agents.send opts.timeout_ms left the follow-up generation running")
	}
}

// TestInlineDelegate_SendWaitCeiling proves agents.send with opts.timeout_ms
// omitted parks on the cell context alone, the way agents.run does, and that
// an explicit value above codemode.MaxTimeoutMS is still clamped to it.
func TestInlineDelegate_SendWaitCeiling(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		timeoutMS    int
		wantDuration time.Duration
		wantDeadline bool
	}{
		{name: "omitted waits on the cell context", wantDuration: 0, wantDeadline: false},
		{name: "above max clamps", timeoutMS: codemode.MaxTimeoutMS + 60_000, wantDuration: time.Duration(codemode.MaxTimeoutMS) * time.Millisecond, wantDeadline: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const outerCallID = "outer-send-wait-ceiling"
			const cellID = "cell-send-wait-ceiling"
			fixture := newInlineBlockedFollowUp(t, outerCallID, cellID)
			observed := make(chan inlineWaitObservation, 1)
			fixture.root.cfg.testOnly.delegateInlineWaitReady = func(waitCtx context.Context, duration time.Duration) {
				_, deadline := waitCtx.Deadline()
				observed <- inlineWaitObservation{duration: duration, deadline: deadline}
			}

			cellCtx, cancelCell := context.WithCancel(context.Background())
			defer cancelCell()
			sendDone := make(chan error, 1)
			go func() {
				_, sendErr := fixture.root.codeMode.AgentHost().Send(cellCtx, context.Background(), outerCallID, cellID, codemode.BridgeAgentSendRequest{
					DelegateID: fixture.delegateID,
					Message:    "second gen",
					TimeoutMS:  tc.timeoutMS,
				})
				sendDone <- sendErr
			}()

			select {
			case <-fixture.childBlocked:
			case <-time.After(10 * time.Second):
				t.Fatal("follow-up generation did not start")
			}
			var observation inlineWaitObservation
			select {
			case observation = <-observed:
			case <-time.After(10 * time.Second):
				t.Fatal("agents.send did not enter an inline wait")
			}
			if observation.duration != tc.wantDuration {
				t.Fatalf("opts.timeout_ms=%d applied a %s wait deadline, want %s", tc.timeoutMS, observation.duration, tc.wantDuration)
			}
			if observation.deadline != tc.wantDeadline {
				t.Fatalf("opts.timeout_ms=%d wait context deadline = %v, want %v", tc.timeoutMS, observation.deadline, tc.wantDeadline)
			}

			// Neither case ends on its own in the test: an omitted ceiling
			// waits for the cell context, and the clamped 30-minute ceiling is
			// far beyond it.
			cancelCell()
			select {
			case sendErr := <-sendDone:
				if !errors.Is(sendErr, context.Canceled) {
					t.Fatalf("agents.send error after cell cancellation = %v, want context.Canceled", sendErr)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("agents.send did not return when the cell context ended")
			}
			fixture.root.codeMode.AgentHost().TeardownCell(context.Background(), cellID)
			select {
			case <-fixture.childStopped:
			case <-time.After(5 * time.Second):
				t.Fatal("TeardownCell did not stop the blocked follow-up generation")
			}
		})
	}
}

// TestInlineDelegate_SendFailedFollowUpMarksHandleSettledForTeardown proves a
// resumed generation that settles failed (so agents.send itself returns an
// error) still leaves its handle settled: the failed generation's delivery
// commit is already queued under the outer call, and TeardownCell must leave
// that commit for appendToolResults instead of treating the child as in-flight
// and stalling on a stop that waits for the same uncommitted receipt.
func TestInlineDelegate_SendFailedFollowUpMarksHandleSettledForTeardown(t *testing.T) {
	t.Parallel()
	adapter := &inlineBlockingAdapter{
		childScripts: []func(context.Context, llm.Request) (llm.Response, error){
			// Generation 1 (agents.run): completes.
			func(context.Context, llm.Request) (llm.Response, error) {
				return communicateOutputResponse("gen1-fail", "gen1 done", nil), nil
			},
			// Generation 2 (agents.send): a permanent provider error ends the
			// resumed generation failed without retries.
			func(context.Context, llm.Request) (llm.Response, error) {
				return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 403, "gen2 provider failure", nil, nil)
			},
		},
	}
	root := newInlineTestSession(t, adapter, func(cfg *SessionConfig) {
		cfg.CodeMode = true
	})

	const outerCallID = "outer-send-failed"
	const cellID = "cell-send-failed"
	runRes, err := root.codeMode.AgentHost().Run(tripwireCtx(t), tripwireCtx(t), outerCallID, cellID, codemode.BridgeAgentRunRequest{
		Prompt: "first gen",
	})
	if err != nil {
		t.Fatalf("agents.run: %v", err)
	}

	sendRes, sendErr := root.codeMode.AgentHost().Send(tripwireCtx(t), tripwireCtx(t), outerCallID, cellID, codemode.BridgeAgentSendRequest{
		DelegateID: runRes.DelegateID,
		Message:    "second gen fails",
	})
	if sendErr == nil {
		t.Fatalf("agents.send of a failed resumed generation returned nil error, want failure (status=%q text=%q)", sendRes.Status, sendRes.Text)
	}

	teardownCtx, cancelTeardown := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelTeardown()
	teardownDone := make(chan []string, 1)
	go func() {
		teardownDone <- root.codeMode.AgentHost().TeardownCell(teardownCtx, cellID)
	}()
	var tornDown []string
	select {
	case tornDown = <-teardownDone:
	case <-teardownCtx.Done():
		t.Fatal("TeardownCell stalled on a settled failed agents.send child instead of returning promptly")
	}
	if len(tornDown) != 0 {
		t.Fatalf("TeardownCell reported torn-down agents %v, want none for a settled failed child", tornDown)
	}
	if warnings := drainWarningEvents(root.Events()); len(warnings) != 0 {
		t.Fatalf("TeardownCell emitted %d warning(s) for a settled failed child: %+v", len(warnings), warnings)
	}

	// The failed generation's delivery stays queued for appendToolResults, and
	// committing it clears the child's PendingDeliveries.
	commits := root.takeDelegateDeliveryCommits([]llm.ToolCallData{{ID: outerCallID}})
	if len(commits) != 1 {
		t.Fatalf("queued commits for %s = %d, want 1 (the failed generation's delivery)", outerCallID, len(commits))
	}
	if _, err := completeDelegateDeliveryCommits([]*delegateToolResultCommit{commits[0].commit}); err != nil {
		t.Fatalf("completeDelegateDeliveryCommits: %v", err)
	}
	agg := delegateAggregateSnapshot(t, root.delegateController, runRes.DelegateID)
	if len(agg.PendingDeliveries) != 0 {
		t.Fatalf("PendingDeliveries after committing the failed delivery = %+v, want empty", agg.PendingDeliveries)
	}
}

// TestInlineDelegate_SendRejectsUnawaitedSpawnHandle proves agents.send refuses
// a spawn handle whose first generation was never awaited. That handle's inline
// delivery receipt is still undrained, and resuming over it would leave the
// send parked on its wait ceiling with the cell timer paused. Settled handles
// (same cell, or settled in an earlier cell) must still resume.
func TestInlineDelegate_SendRejectsUnawaitedSpawnHandle(t *testing.T) {
	t.Parallel()

	t.Run("unawaited spawn handle is refused before a resumed generation starts", func(t *testing.T) {
		t.Parallel()
		var gen2Started atomic.Int32
		adapter := &inlineBlockingAdapter{
			childScripts: []func(context.Context, llm.Request) (llm.Response, error){
				func(context.Context, llm.Request) (llm.Response, error) {
					return communicateOutputResponse("gen1-unawaited", "gen1 done", nil), nil
				},
				func(context.Context, llm.Request) (llm.Response, error) {
					gen2Started.Add(1)
					return agenttest.FinalResponse("must not run"), nil
				},
			},
		}
		root := newInlineTestSession(t, adapter, func(cfg *SessionConfig) {
			cfg.CodeMode = true
		})

		const outerCallID = "outer-send-unawaited"
		const cellID = "cell-send-unawaited"
		spawned, err := root.codeMode.AgentHost().Spawn(tripwireCtx(t), tripwireCtx(t), outerCallID, cellID, codemode.BridgeAgentRunRequest{
			Prompt: "spawned but never awaited",
		})
		if err != nil {
			t.Fatalf("agents.spawn: %v", err)
		}
		// Let generation 1 settle without awaiting the handle: its inline
		// delivery receipt stays undrained in the waiter.
		testwait.Until(t, "spawned generation to settle unawaited", func() bool {
			return len(delegateAggregateSnapshot(t, root.delegateController, spawned.ID).PendingDeliveries) == 1
		})

		sendCtx, cancelSend := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancelSend()
		_, sendErr := root.codeMode.AgentHost().Send(sendCtx, tripwireCtx(t), outerCallID, cellID, codemode.BridgeAgentSendRequest{
			DelegateID: spawned.ID,
			Message:    "follow up",
		})
		if sendErr == nil {
			t.Fatal("agents.send on an unawaited spawn handle succeeded, want invalid_request")
		}
		if errors.Is(sendErr, context.DeadlineExceeded) {
			t.Fatalf("agents.send on an unawaited spawn handle blocked until its context deadline: %v", sendErr)
		}
		if gen2Started.Load() != 0 {
			t.Fatal("agents.send started a resumed generation for an unawaited spawn handle")
		}

		// The handle still belongs to Wait/TeardownCell: awaiting it now
		// consumes generation 1's delivery and settles the handle cleanly.
		res, err := root.codeMode.AgentHost().Wait(tripwireCtx(t), spawned.ID)
		if err != nil {
			t.Fatalf("agents.wait after the refused send: %v", err)
		}
		if res.Status != string(jobstore.StatusCompleted) {
			t.Fatalf("wait status = %q, want completed", res.Status)
		}
		if tornDown := root.codeMode.AgentHost().TeardownCell(context.Background(), cellID); len(tornDown) != 0 {
			t.Fatalf("TeardownCell reported torn-down agents %v after awaiting the refused handle, want none", tornDown)
		}
	})

	t.Run("settled same-cell handle still resumes", func(t *testing.T) {
		t.Parallel()
		adapter := &inlineBlockingAdapter{
			childScripts: []func(context.Context, llm.Request) (llm.Response, error){
				func(context.Context, llm.Request) (llm.Response, error) {
					return communicateOutputResponse("gen1-same-cell", "gen1 done", nil), nil
				},
				func(context.Context, llm.Request) (llm.Response, error) {
					return communicateOutputResponse("gen2-same-cell", "gen2 done", nil), nil
				},
			},
		}
		root := newInlineTestSession(t, adapter, func(cfg *SessionConfig) {
			cfg.CodeMode = true
		})
		const outerCallID = "outer-same-cell"
		const cellID = "cell-same-cell"
		runRes, err := root.codeMode.AgentHost().Run(tripwireCtx(t), tripwireCtx(t), outerCallID, cellID, codemode.BridgeAgentRunRequest{
			Prompt: "first gen",
		})
		if err != nil {
			t.Fatalf("agents.run: %v", err)
		}
		sendRes, err := root.codeMode.AgentHost().Send(tripwireCtx(t), tripwireCtx(t), outerCallID, cellID, codemode.BridgeAgentSendRequest{
			DelegateID: runRes.DelegateID,
			Message:    "second gen",
		})
		if err != nil {
			t.Fatalf("agents.send to a settled same-cell handle: %v", err)
		}
		if sendRes.Status != string(jobstore.StatusCompleted) {
			t.Fatalf("resumed status = %q, want completed", sendRes.Status)
		}
		for _, commit := range root.takeDelegateDeliveryCommits([]llm.ToolCallData{{ID: outerCallID}}) {
			if _, err := commit.commit.Complete(true); err != nil {
				t.Fatalf("complete resumed delivery: %v", err)
			}
		}
		if tornDown := root.codeMode.AgentHost().TeardownCell(context.Background(), cellID); len(tornDown) != 0 {
			t.Fatalf("TeardownCell reported torn-down agents %v, want none", tornDown)
		}
	})

	t.Run("delegate settled in an earlier cell still resumes", func(t *testing.T) {
		t.Parallel()
		adapter := &inlineBlockingAdapter{
			childScripts: []func(context.Context, llm.Request) (llm.Response, error){
				func(context.Context, llm.Request) (llm.Response, error) {
					return communicateOutputResponse("gen1-earlier", "gen1 done", nil), nil
				},
				func(context.Context, llm.Request) (llm.Response, error) {
					return communicateOutputResponse("gen2-earlier", "gen2 done", nil), nil
				},
			},
		}
		root := newInlineTestSession(t, adapter, func(cfg *SessionConfig) {
			cfg.CodeMode = true
		})
		runRes, err := root.codeMode.AgentHost().Run(tripwireCtx(t), tripwireCtx(t), "outer-earlier", "cell-earlier", codemode.BridgeAgentRunRequest{
			Prompt: "first gen",
		})
		if err != nil {
			t.Fatalf("agents.run: %v", err)
		}
		// The earlier cell's turn persisted, acknowledging generation 1, and its
		// teardown removed the cell's live handle.
		for _, commit := range root.takeDelegateDeliveryCommits([]llm.ToolCallData{{ID: "outer-earlier"}}) {
			if _, err := commit.commit.Complete(true); err != nil {
				t.Fatalf("complete generation 1 delivery: %v", err)
			}
		}
		root.codeMode.AgentHost().TeardownCell(context.Background(), "cell-earlier")

		sendRes, err := root.codeMode.AgentHost().Send(tripwireCtx(t), tripwireCtx(t), "outer-later", "cell-later", codemode.BridgeAgentSendRequest{
			DelegateID: runRes.DelegateID,
			Message:    "second gen",
		})
		if err != nil {
			t.Fatalf("agents.send to a delegate settled in an earlier cell: %v", err)
		}
		if sendRes.Status != string(jobstore.StatusCompleted) {
			t.Fatalf("resumed status = %q, want completed", sendRes.Status)
		}
		for _, commit := range root.takeDelegateDeliveryCommits([]llm.ToolCallData{{ID: "outer-later"}}) {
			if _, err := commit.commit.Complete(true); err != nil {
				t.Fatalf("complete resumed delivery: %v", err)
			}
		}
		if tornDown := root.codeMode.AgentHost().TeardownCell(context.Background(), "cell-later"); len(tornDown) != 0 {
			t.Fatalf("TeardownCell reported torn-down agents %v, want none", tornDown)
		}
	})
}

func TestInlineDelegate_StopUnblocksConcurrentWaitWithoutHanging(t *testing.T) {
	t.Parallel()

	childBlocked := make(chan struct{})
	adapter := &inlineBlockingAdapter{
		childScripts: []func(context.Context, llm.Request) (llm.Response, error){
			func(ctx context.Context, _ llm.Request) (llm.Response, error) {
				close(childBlocked)
				<-ctx.Done()
				return llm.Response{}, ctx.Err()
			},
		},
	}

	root := newInlineTestSession(t, adapter, func(cfg *SessionConfig) {
		cfg.CodeMode = true
	})

	spawned, err := root.codeMode.AgentHost().Spawn(tripwireCtx(t), tripwireCtx(t), "outer-stop-race", "cell-stop-race", codemode.BridgeAgentRunRequest{
		Prompt: "slow child",
	})
	if err != nil {
		t.Fatalf("agents.spawn: %v", err)
	}
	testwait.Receive(t, "the spawned child to reach its blocking round", childBlocked)

	waitCtx, cancelWait := context.WithCancel(tripwireCtx(t))
	defer cancelWait()
	waitDone := make(chan error, 1)
	go func() {
		_, waitErr := root.codeMode.AgentHost().Wait(waitCtx, spawned.ID)
		waitDone <- waitErr
	}()

	// Give Wait a brief moment to enter waitForDelegateInline, then stop the
	// handle and cancel the cell context (matching Promise.race([h.wait(), sleep]) -> h.stop() -> cell exit).
	time.Sleep(30 * time.Millisecond)
	if _, err := root.codeMode.AgentHost().Stop(tripwireCtx(t), spawned.ID); err != nil {
		t.Fatalf("agents.stop: %v", err)
	}
	cancelWait()

	select {
	case waitErr := <-waitDone:
		if !errors.Is(waitErr, context.Canceled) {
			t.Fatalf("Wait error after Stop = %v, want context.Canceled", waitErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Wait deadlocked forever after Stop withdrew its inline waiter without resolving it")
	}
}

// Two parallel Wait calls on one spawned handle both receive the settled result.
func TestInlineDelegate_ConcurrentWaitsShareSingleResult(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	adapter := &inlineBlockingAdapter{
		childScripts: []func(context.Context, llm.Request) (llm.Response, error){
			func(ctx context.Context, _ llm.Request) (llm.Response, error) {
				select {
				case <-release:
				case <-ctx.Done():
					return llm.Response{}, ctx.Err()
				}
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "c1",
					Name:      "communicate",
					Arguments: json.RawMessage(`{"content":"shared-wait-ok","next":"send_and_end_turn"}`),
				}), nil
			},
		},
	}
	root := newInlineTestSession(t, adapter, func(cfg *SessionConfig) {
		cfg.CodeMode = true
	})
	spawned, err := root.codeMode.AgentHost().Spawn(tripwireCtx(t), tripwireCtx(t), "outer-share-1", "cell-share-1", codemode.BridgeAgentRunRequest{
		Prompt: "parallel wait work",
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	type waitOut struct {
		res codemode.BridgeAgentResult
		err error
	}
	ch1 := make(chan waitOut, 1)
	ch2 := make(chan waitOut, 1)
	go func() {
		r, e := root.codeMode.AgentHost().Wait(tripwireCtx(t), spawned.ID)
		ch1 <- waitOut{r, e}
	}()
	go func() {
		r, e := root.codeMode.AgentHost().Wait(tripwireCtx(t), spawned.ID)
		ch2 <- waitOut{r, e}
	}()

	time.Sleep(30 * time.Millisecond)
	close(release)

	for idx, ch := range []chan waitOut{ch1, ch2} {
		out := testwait.Receive(t, fmt.Sprintf("the shared wait result for wait[%d]", idx), ch)
		if out.err != nil || out.res.Text != "shared-wait-ok" {
			t.Fatalf("wait[%d] = (text:%q err:%v), want shared-wait-ok", idx, out.res.Text, out.err)
		}
	}
}

// Stopping an inline worktree child, or tearing down its cell, disposes the
// lane on the lane cleanup budget. The stop's own deadline bounds the stop
// only. A caller that has gone away, as after an interrupt, does not end the
// disposal. A cleanup budget too short for the disposal leaves the lane in
// place: Stop reports it, and a dispose or the session's close finishes it.

func TestInlineDelegate_StopRemovesTheWorktreeLaneAfterTheCallerIsCancelled(t *testing.T) {
	t.Parallel()
	started := make(chan struct{})
	r := newInlineWorktreeRepo(t, blockingWorktreeChildren(started))
	spawned := spawnWorktreeChild(t, r, "outer-cancelled-stop", "cell-cancelled-stop", started)
	lanePath := worktreeChildLane(t, r, spawned)

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	stopOut, err := r.s.codeMode.AgentHost().Stop(cancelled, spawned.ID)
	if err != nil {
		t.Fatalf("stop worktree child: %v", err)
	}
	if worktree.CheckoutPresent(lanePath) {
		t.Fatalf("lane %s was kept after the caller was cancelled; the disposal ran on the caller's context instead of the cleanup budget", lanePath)
	}
	if got, _ := stopOut.(map[string]any)["worktree"]; got != nil {
		t.Fatalf("Stop reported a kept worktree %v; want none", got)
	}
	assertInlineChildReleased(t, r, spawned.ID)
}

func TestInlineDelegate_TeardownCellRemovesWorktreeLanesAfterTheCallerIsCancelled(t *testing.T) {
	t.Parallel()
	firstStarted := make(chan struct{})
	secondStarted := make(chan struct{})
	r := newInlineWorktreeRepo(t, blockingWorktreeChildren(firstStarted, secondStarted))
	const cellID = "cell-cancelled-teardown"
	first := spawnWorktreeChild(t, r, "outer-cancelled-teardown-1", cellID, firstStarted)
	second := spawnWorktreeChild(t, r, "outer-cancelled-teardown-2", cellID, secondStarted)
	lanes := []string{worktreeChildLane(t, r, first), worktreeChildLane(t, r, second)}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	r.s.codeMode.AgentHost().TeardownCell(cancelled, cellID)
	for _, lanePath := range lanes {
		if worktree.CheckoutPresent(lanePath) {
			t.Fatalf("lane %s was kept after the caller was cancelled; its disposal ran on the caller's context instead of the cleanup budget", lanePath)
		}
	}
}

func TestInlineDelegate_StopKeepsTheWorktreeLaneWhenTheCleanupBudgetRunsOut(t *testing.T) {
	started := make(chan struct{})
	r := newInlineWorktreeRepo(t, blockingWorktreeChildren(started))
	spawned := spawnWorktreeChild(t, r, "outer-short-budget-stop", "cell-short-budget-stop", started)
	lanePath := worktreeChildLane(t, r, spawned)

	// The cleanup budget has already run out, while the stop's own deadline has
	// plenty of time.
	shortenCloseCascadeBudget(t, 0)

	stopOut, err := r.s.codeMode.AgentHost().Stop(context.Background(), spawned.ID)
	if err != nil {
		t.Fatalf("stop worktree child: %v", err)
	}
	if !worktree.CheckoutPresent(lanePath) {
		t.Fatalf("lane %s was removed with no cleanup budget left; its disposal ran on the stop's own deadline instead of the cleanup budget", lanePath)
	}
	stopMap, ok := stopOut.(map[string]any)
	if !ok {
		t.Fatalf("Stop returned %T (%v), want map[string]any", stopOut, stopOut)
	}
	if got, _ := stopMap["worktree"].(string); filepath.Clean(got) != filepath.Clean(lanePath) {
		t.Fatalf("Stop reported worktree %q, want the lane it kept %q", got, lanePath)
	}
}

func TestInlineDelegate_TeardownCellKeepsWorktreeLanesWhenTheCleanupBudgetRunsOut(t *testing.T) {
	firstStarted := make(chan struct{})
	secondStarted := make(chan struct{})
	r := newInlineWorktreeRepo(t, blockingWorktreeChildren(firstStarted, secondStarted))
	const cellID = "cell-short-budget-teardown"
	first := spawnWorktreeChild(t, r, "outer-short-budget-teardown-1", cellID, firstStarted)
	second := spawnWorktreeChild(t, r, "outer-short-budget-teardown-2", cellID, secondStarted)
	lanes := []string{worktreeChildLane(t, r, first), worktreeChildLane(t, r, second)}

	// The cleanup budget has already run out, while the teardown's own deadline
	// has plenty of time.
	shortenCloseCascadeBudget(t, 0)

	r.s.codeMode.AgentHost().TeardownCell(context.Background(), cellID)
	for _, lanePath := range lanes {
		if !worktree.CheckoutPresent(lanePath) {
			t.Fatalf("lane %s was removed with no cleanup budget left; its disposal ran on the teardown's own deadline instead of the cleanup budget", lanePath)
		}
	}
}

// blockingWorktreeChildren scripts one waiting child per channel: the i-th
// child closes started[i] when it begins and waits until it is stopped.
func blockingWorktreeChildren(started ...chan struct{}) *inlineBlockingAdapter {
	scripts := make([]func(context.Context, llm.Request) (llm.Response, error), len(started))
	for i, begun := range started {
		scripts[i] = func(ctx context.Context, _ llm.Request) (llm.Response, error) {
			close(begun)
			<-ctx.Done()
			return llm.Response{}, ctx.Err()
		}
	}
	return &inlineBlockingAdapter{childScripts: scripts}
}

func newInlineWorktreeRepo(t *testing.T, adapter *inlineBlockingAdapter) *wtRepo {
	t.Helper()
	client := llm.NewClient()
	client.Register(adapter)
	r := newWorktreeRepoWithConfig(t, SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 2,
		testOnly:         testConfig{minimalSystemPrompt: true, noSyncJobStore: true},
	}, withClient(client), withProfile(withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2"))))
	adapter.setRootID(r.s.ID())
	return r
}

// spawnWorktreeChild starts an inline child in its own worktree and returns
// once the child is running.
func spawnWorktreeChild(t *testing.T, r *wtRepo, outerCallID, cellID string, started <-chan struct{}) codemode.BridgeAgentSpawnResult {
	t.Helper()
	spawned, err := r.s.codeMode.AgentHost().Spawn(context.Background(), context.Background(), outerCallID, cellID, codemode.BridgeAgentRunRequest{
		Prompt:    "worktree child",
		Isolation: "worktree",
	})
	if err != nil {
		t.Fatalf("spawn worktree child: %v", err)
	}
	<-started
	return spawned
}

func worktreeChildLane(t *testing.T, r *wtRepo, spawned codemode.BridgeAgentSpawnResult) string {
	t.Helper()
	lanePath := delegateAggregateSnapshot(t, r.s.delegateController, spawned.ID).Descriptor.WorkingDir
	if !worktree.CheckoutPresent(lanePath) {
		t.Fatalf("worktree lane %s is not present after spawn", lanePath)
	}
	return lanePath
}

// assertInlineChildReleased fails when a stopped child still holds a resident
// session.
func assertInlineChildReleased(t *testing.T, r *wtRepo, id string) {
	t.Helper()
	r.s.delegateController.mu.Lock()
	live := r.s.delegateController.live[id]
	r.s.delegateController.mu.Unlock()
	if live != nil && live.runtime != nil {
		t.Fatalf("stopped child %s still holds its resident session", id)
	}
}

// The parent and child use real sessions, tools and managed git worktrees; only
// model responses are scripted so both lifecycle branches stay deterministic.
func TestDelegateDisposalHint_DelegateSendReportsFinalWorktreeState(t *testing.T) {
	for _, dirty := range []bool{false, true} {
		name := "clean"
		if dirty {
			name = "dirty"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var childSteps []func(llm.Request) llm.Response
			if dirty {
				childSteps = append(childSteps,
					func(llm.Request) llm.Response {
						return agenttest.ToolCallResponse(writeFileCall("dirty-file", "CHILD_WORK.txt", "dirty worktree e2e"))
					},
					func(req llm.Request) llm.Response {
						if text := toolResultTextForCall(req, "dirty-file"); !strings.Contains(text, "wrote 18 bytes to CHILD_WORK.txt") {
							t.Errorf("write_file result = %q, want success", text)
						}
						return communicateWithDefaultOutput("created the uncommitted file")
					},
				)
			} else {
				childSteps = append(childSteps, func(llm.Request) llm.Response {
					return communicateWithDefaultOutput("made no worktree changes")
				})
			}
			childSteps = append(childSteps, func(llm.Request) llm.Response {
				return communicateWithDefaultOutput("follow-up complete")
			})
			childClient := llm.NewClient()
			childClient.Register(newFakeAdapter("openai", childSteps...))
			registerTestSessionNamer(childClient)

			repo := newRetirementWorktreeRepo(t)
			repo.s.cfg.testOnly.childClientFactory = func() *llm.Client { return childClient }

			var created delegateCreateResult
			var sendOutput string
			// sendRequested makes the fetch turn a one-shot: the product folds a
			// child's pending report into the next turn as a steering row, so the
			// fetch input need not be the request's last user message, and it never
			// leaves history once it has run.
			sendRequested := false
			createArgs, err := json.Marshal(map[string]any{
				"prompt":    "Create CHILD_WORK.txt in your worktree and report completion.",
				"isolation": "worktree",
				"name":      "disposal-hint-e2e",
			})
			if err != nil {
				t.Fatalf("marshal delegate args: %v", err)
			}
			parentAdapter := &agenttest.ScriptedAdapter{Provider: "openai", Responder: func(req llm.Request) llm.Response {
				if created.DelegateID == "" {
					if creationOutput := toolResultTextForCall(req, "create-worktree"); creationOutput != "" {
						if err := json.Unmarshal([]byte(creationOutput), &created); err != nil {
							t.Errorf("decode delegate creation result %q: %v", creationOutput, err)
							return communicateWithDefaultOutput("delegate creation result could not be decoded")
						}
						return communicateWithDefaultOutput("child created")
					}
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "create-worktree", Name: "delegate", Arguments: createArgs, Type: "function"})
				}
				if output := toolResultTextForCall(req, "send-worktree"); output != "" {
					sendOutput = output
					return communicateWithDefaultOutput("delegate result received")
				}
				if !sendRequested && requestContainsText(req, "fetch final child result") {
					sendRequested = true
					args, err := json.Marshal(map[string]any{
						"to":          created.DelegateID,
						"content":     "Report completion and make no further filesystem changes.",
						"max_wait_ms": 60_000,
					})
					if err != nil {
						t.Errorf("marshal delegate_send args: %v", err)
						return communicateWithDefaultOutput("delegate_send args could not be encoded")
					}
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "send-worktree", Name: "delegate_send", Arguments: args, Type: "function"})
				}
				return communicateWithDefaultOutput("delegate notification received")
			}}
			repo.s.client.Register(parentAdapter)

			turnCtx := tripwireCtx(t)
			if _, err := repo.s.ProcessInput(turnCtx, "create isolated child", nil); err != nil {
				t.Fatalf("create-child ProcessInput: %v", err)
			}
			if created.DelegateID == "" || created.ChildSessionID == "" {
				t.Fatalf("delegate creation result = %+v", created)
			}
			// Unchanged is what a finished run left, so a start never claims it.
			if created.Worktree != nil && created.Worktree.Unchanged {
				t.Fatalf("creation result says the lane is unchanged: %+v", created.Worktree)
			}
			if created.Worktree == nil || created.Worktree.Path == "" {
				t.Fatalf("delegate creation omitted its isolated worktree: %+v", created)
			}
			child := repo.s.subagents.get(created.ChildSessionID)
			if child == nil {
				t.Fatalf("created child session %q is missing", created.ChildSessionID)
			}
			waitSubagentRun(t, child)

			if _, err := repo.s.ProcessInput(turnCtx, "fetch final child result", nil); err != nil {
				t.Fatalf("delegate_send ProcessInput: %v", err)
			}
			if !strings.Contains(sendOutput, "dirty="+strconv.FormatBool(dirty)) {
				t.Fatalf("delegate_send output = %q, want dirty=%t", sendOutput, dirty)
			}
			if !strings.Contains(sendOutput, created.Worktree.Path) || !strings.Contains(sendOutput, created.Worktree.Branch) {
				t.Fatalf("delegate_send output omitted its worktree identity: %q", sendOutput)
			}
			status := strings.TrimSpace(wtGit(t, created.Worktree.Path, "status", "--short"))
			if dirty {
				contents, err := os.ReadFile(filepath.Join(created.Worktree.Path, "CHILD_WORK.txt"))
				if err != nil || string(contents) != "dirty worktree e2e" {
					t.Fatalf("child worktree file = %q, err=%v", contents, err)
				}
				if status != "?? CHILD_WORK.txt" {
					t.Fatalf("dirty child worktree status = %q, want untracked CHILD_WORK.txt", status)
				}
				lane := filepath.Join(repo.s.stateDir, "worktrees")
				if !strings.Contains(sendOutput, lane) {
					t.Fatalf("dirty delegate_send output omitted worktree location: %q", sendOutput)
				}
			} else if status != "" {
				t.Fatalf("clean child worktree status = %q, want clean", status)
			}
			// The finish result carries the signal the parent disposes on, and
			// finishing never removes the lane.
			finished := finishedDelegateWorktree(t, repo.s, created.DelegateID)
			if finished.Unchanged == dirty || finished.Dirty != dirty {
				t.Fatalf("finish result worktree = %+v, want unchanged=%t", finished, !dirty)
			}
			if !strings.Contains(finished.DisposalHint, created.DelegateID) {
				t.Fatalf("finish result omitted its disposal hint: %+v", finished)
			}
			if !worktree.CheckoutPresent(created.Worktree.Path) {
				t.Fatal("finishing removed the delegate's lane")
			}
		})
	}
}

func TestDelegateDisposalHint_UsesImmediateParentToolCapability(t *testing.T) {
	for _, parentCanManage := range []bool{false, true} {
		name := "parent-without-manage-worktree"
		if parentCanManage {
			name = "parent-with-manage-worktree"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			repo := newRetirementWorktreeRepo(t)
			root := repo.s
			if root.reg.Get("manage_worktree") == nil {
				t.Fatal("root session must retain manage_worktree for this scenario")
			}

			parentTools := []string{"delegate", "delegate_send", "write_file"}
			if parentCanManage {
				parentTools = append(parentTools, "manage_worktree")
			}
			const coordinatorType = "test:limited-coordinator"
			root.plugins.agents[coordinatorType] = plugin.Agent{
				Name:         "limited-coordinator",
				Model:        "inherit",
				Tools:        parentTools,
				SystemPrompt: "Use the supplied tools.",
				PluginName:   "test",
			}

			nestedArgs, err := json.Marshal(map[string]any{
				"prompt":    "Create a dirty isolated child worktree.",
				"isolation": "worktree",
				"name":      "nested-dirty-hint",
			})
			if err != nil {
				t.Fatalf("marshal nested delegate args: %v", err)
			}
			parentSteps := []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response {
					return communicateWithDefaultOutput("coordinator ready")
				},
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "create-nested", Name: "delegate", Arguments: nestedArgs, Type: "function"})
				},
				func(req llm.Request) llm.Response {
					if toolResultTextForCall(req, "create-nested") == "" {
						t.Error("coordinator did not receive its nested delegate creation result")
					}
					return communicateWithDefaultOutput("nested child launched")
				},
			}
			for range 4 {
				parentSteps = append(parentSteps, func(llm.Request) llm.Response {
					return communicateWithDefaultOutput("parent handled child notification")
				})
			}
			parentClient := llm.NewClient()
			parentClient.Register(newFakeAdapter("openai", parentSteps...))
			registerTestSessionNamer(parentClient)

			childClient := llm.NewClient()
			childClient.Register(newFakeAdapter("openai", func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(writeFileCall("dirty-file", "CHILD_WORK.txt", "nested dirty worktree"))
			}, func(req llm.Request) llm.Response {
				if toolResultTextForCall(req, "dirty-file") == "" {
					t.Error("child did not receive its file-write result")
				}
				return communicateWithDefaultOutput("child worktree updated")
			}))
			registerTestSessionNamer(childClient)

			clients := make(chan *llm.Client, 2)
			clients <- parentClient
			clients <- childClient
			root.cfg.testOnly.childClientFactory = func() *llm.Client { return <-clients }

			allowance := 1
			coordinator := root.createDelegate(context.Background(), delegateArgs{
				Task:                "coordinator startup",
				AgentType:           coordinatorType,
				DelegationAllowance: &allowance,
			})
			if coordinator.Err != nil {
				t.Fatalf("create coordinator: %v", coordinator.Err)
			}
			parent := root.subagents.get(coordinator.ChildSessionID)
			if parent == nil || parent.sess == nil {
				t.Fatalf("coordinator session %q is missing", coordinator.ChildSessionID)
			}
			if got := parent.sess.reg.Get("manage_worktree") != nil; got != parentCanManage {
				t.Fatalf("coordinator manage_worktree capability = %t, want %t", got, parentCanManage)
			}
			waitSubagentRun(t, parent)

			outcome := (delegateRuntime{owner: root}).send(context.Background(), coordinator.DelegateID, "create nested dirty child", 60_000)
			if outcome.result.Err != nil {
				t.Fatalf("send nested-create to coordinator: %v", outcome.result.Err)
			}
			settleSendDelivery(t, root, outcome)

			var nestedID string
			root.delegateController.mu.Lock()
			for id, aggregate := range root.delegateController.durable {
				if aggregate.Descriptor.ParentDelegateID == coordinator.DelegateID {
					nestedID = id
					break
				}
			}
			root.delegateController.mu.Unlock()
			if nestedID == "" {
				t.Fatalf("coordinator %q did not create a nested delegate", coordinator.DelegateID)
			}
			nested := delegateAggregateSnapshot(t, root.delegateController, nestedID)
			if nested.Descriptor.ParentDelegateID != coordinator.DelegateID {
				t.Fatalf("nested delegate parent = %q, want coordinator %q", nested.Descriptor.ParentDelegateID, coordinator.DelegateID)
			}
			child := parent.sess.subagents.get(nested.Descriptor.ChildSessionID)
			if child == nil {
				t.Fatalf("nested child session %q is missing", nested.Descriptor.ChildSessionID)
			}
			waitSubagentRun(t, child)

			nested = delegateAggregateSnapshot(t, root.delegateController, nestedID)
			if nested.LatestPacket == nil {
				t.Fatal("nested delegate has no terminal packet")
			}
			var metadata delegateTerminalPacketMetadata
			if err := json.Unmarshal(nested.LatestPacket.Metadata, &metadata); err != nil {
				t.Fatalf("decode nested terminal metadata: %v", err)
			}
			if metadata.Worktree == nil || !metadata.Worktree.Dirty {
				t.Fatalf("nested terminal worktree report = %+v, want dirty worktree", metadata.Worktree)
			}
			if got := metadata.Worktree.DisposalHint != ""; got != parentCanManage {
				t.Fatalf("nested disposal hint present = %t, want %t based on immediate parent's capability", got, parentCanManage)
			}
			worktreePath := nested.Descriptor.WorkingDir
			if contents, err := os.ReadFile(filepath.Join(worktreePath, "CHILD_WORK.txt")); err != nil || string(contents) != "nested dirty worktree" {
				t.Fatalf("nested worktree file = %q, err=%v", contents, err)
			}
			if status := strings.TrimSpace(wtGit(t, worktreePath, "status", "--short")); status != "?? CHILD_WORK.txt" {
				t.Fatalf("nested dirty worktree status = %q", status)
			}
		})
	}
}

func TestDisposalHint_StableOwnedDelegateDistinguishesDirtyWorktree(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	desc := delegatestore.Descriptor{OwnerSessionID: s.id}
	clean := s.delegateDisposalHint(desc, "dlg_01ISODISPOSALHINT0000001", false, false)
	dirty := s.delegateDisposalHint(desc, "dlg_01ISODISPOSALHINT0000001", true, false)
	if clean == "" || dirty == "" {
		t.Fatalf("clean hint %q and dirty hint %q must both be present", clean, dirty)
	}
	if clean == dirty {
		t.Fatalf("dirty hint must differ from clean disposal guidance: %q", dirty)
	}
	if !strings.Contains(dirty, "force_dirty") {
		t.Fatalf("dirty hint must identify the explicit discard option: %q", dirty)
	}
}

func TestDisposalHint_JSONRoundTripEmitsField(t *testing.T) {
	t.Parallel()
	in := &delegateWorktreeReport{Path: "/lane", Branch: "b", HeadSHA: "abc123", DisposalHint: "cleanup guidance"}
	blob, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(blob), `"disposal_hint":`) {
		t.Fatalf("JSON missing disposal_hint key: %s", blob)
	}
	var back delegateWorktreeReport
	if err := json.Unmarshal(blob, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if back.DisposalHint != in.DisposalHint || back.HeadSHA != "abc123" {
		t.Fatalf("round trip = %+v", back)
	}
}

func TestDisposalHint_EmptyHintOmittedFromJSON(t *testing.T) {
	t.Parallel()
	blob, err := json.Marshal(&delegateWorktreeReport{Path: "/lane", Branch: "b"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(blob), "disposal_hint") {
		t.Fatalf("empty hint must be omitted, got: %s", blob)
	}
}

func TestDisposalHint_StableOwnershipAndToolGate(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	id := "dlg_01ISODISPOSALHINT0000001"
	if got := s.delegateDisposalHint(delegatestore.Descriptor{OwnerSessionID: "another-session"}, id, true, false); got != "" {
		t.Fatalf("foreign descriptor hint = %q", got)
	}
	s.reg.Remove("manage_worktree")
	if got := s.delegateDisposalHint(delegatestore.Descriptor{OwnerSessionID: s.id}, id, true, false); got != "" {
		t.Fatalf("session without dispose tool hint = %q", got)
	}
}

func TestDisposalHint_UsesCreatorNotPhysicalOwner(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	id := "dlg_01ISODISPOSALHINT0000001"
	// A delegate this session created: the root admitted the runtime, so the
	// owner is someone else and only VisibleSessionID names this session.
	desc := delegatestore.Descriptor{OwnerSessionID: "root-session", VisibleSessionID: s.id}
	if got := s.delegateDisposalHint(desc, id, false, false); !strings.Contains(got, id) {
		t.Fatalf("creator disposal hint = %q, want one naming %s", got, id)
	}
	// The physical owner is not the creator and must not receive the hint.
	desc = delegatestore.Descriptor{OwnerSessionID: s.id, VisibleSessionID: "another-session"}
	if got := s.delegateDisposalHint(desc, id, false, false); got != "" {
		t.Fatalf("physical-owner hint = %q, want none", got)
	}
}

func TestDisposalHint_TerminalMetadataAndInlineResultPreserveHint(t *testing.T) {
	t.Parallel()
	hint := "inspect before disposal; force_dirty discards changes"
	inputs := delegateTerminalRunInputs{
		descriptor: delegatestore.Descriptor{OwnerSessionID: "owner"},
		worktree:   &delegateWorktreeReport{Path: "/lane", Branch: "feature", HeadSHA: "abc123", Ahead: 2, Dirty: true, Unchanged: true, DisposalHint: hint},
	}
	metadata := delegateTerminalMetadataFromRun(inputs)
	if metadata.Worktree == nil || metadata.Worktree.DisposalHint != hint || !metadata.Worktree.Dirty {
		t.Fatalf("terminal worktree metadata = %+v", metadata.Worktree)
	}
	rawMetadata, err := json.Marshal(metadata)
	if err != nil {
		t.Fatalf("marshal terminal metadata: %v", err)
	}
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Metadata: rawMetadata}
	var result sendMessageResult
	populateDelegateSendResult(&result, packet)
	if result.Worktree == nil || result.Worktree.DisposalHint != hint || !result.Worktree.Dirty || !result.Worktree.Unchanged {
		t.Fatalf("inline worktree result = %+v", result.Worktree)
	}
}

func TestDisposalHint_NonIsolatedDelegateHasNoReport(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	if report := s.descriptorWorktreeReport(delegatestore.Descriptor{OwnerSessionID: s.id}, false); report != nil {
		t.Fatalf("non-isolated delegate report = %+v", report)
	}
}

// finishedDelegateWorktree reads the worktree report in the delegate's settled
// terminal packet, the one its parent receives.
func finishedDelegateWorktree(t *testing.T, s *Session, delegateID string) delegateTerminalWorktreeReport {
	t.Helper()
	for _, row := range delegateRowsForSession(s, true) {
		if row.snapshot.id != delegateID || row.snapshot.latestPacket == nil {
			continue
		}
		var metadata delegateTerminalPacketMetadata
		if err := json.Unmarshal(row.snapshot.latestPacket.Metadata, &metadata); err != nil {
			t.Fatalf("decode terminal metadata: %v", err)
		}
		if metadata.Worktree != nil {
			return *metadata.Worktree
		}
	}
	t.Fatalf("delegate %s has no finished worktree report", delegateID)
	return delegateTerminalWorktreeReport{}
}

// keep_branch disposal against real git: the checkout goes, the branch stays.

func laneTip(t *testing.T, r *wtRepo, ref string) string {
	t.Helper()
	return strings.TrimSpace(wtGit(t, r.mainRoot, "rev-parse", ref))
}

func TestDisposeKeepBranch_UnmergedLaneKeepsItsCommits(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
	commitStableLaneChange(t, lanePath)
	tip := laneTip(t, r, canaryLaneBranch)

	res, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{KeepBranch: true})
	if err != nil {
		t.Fatalf("dispose keep_branch: %v", err)
	}
	if !res.BranchKept || res.Branch != canaryLaneBranch {
		t.Errorf("result = %+v, want kept branch %s", res, canaryLaneBranch)
	}
	if worktree.CheckoutPresent(lanePath) {
		t.Error("lane folder survived")
	}
	if got := laneTip(t, r, canaryLaneBranch); got != tip {
		t.Errorf("branch tip = %s, want %s", got, tip)
	}
	assertStableWorktreeResumable(t, r.s.delegateController, id, false)

	// Disposing again, after the branch has merged, leaves the kept branch alone.
	wtGit(t, r.mainRoot, "merge", "--ff-only", canaryLaneBranch)
	again, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{})
	if err != nil {
		t.Fatalf("second dispose: %v", err)
	}
	if !again.AlreadyDisposed || !again.BranchKept || !r.branchExists(t, canaryLaneBranch) {
		t.Errorf("second dispose = %+v, want already disposed with the branch kept", again)
	}
}

func TestDisposeKeepBranch_UncommittedChangesNeedForceDirty(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLane(t)
	if err := os.WriteFile(filepath.Join(lanePath, "dirty"), []byte("preserve"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{Force: true, KeepBranch: true}); err == nil {
		t.Fatal("dirty lane disposed without force_dirty")
	}
	if _, err := os.Stat(filepath.Join(lanePath, "dirty")); err != nil {
		t.Fatalf("refusal removed the uncommitted file: %v", err)
	}
	assertStableWorktreeResumable(t, r.s.delegateController, id, true)

	res, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{ForceDirty: true, KeepBranch: true})
	if err != nil {
		t.Fatalf("force_dirty: %v", err)
	}
	if worktree.CheckoutPresent(lanePath) || !r.branchExists(t, res.Branch) {
		t.Errorf("want folder gone and branch %s kept", res.Branch)
	}
}

// Commits reachable only from the lane's HEAD go away with the folder, so
// keeping the branch is not enough to keep the work.
func TestDisposeKeepBranch_RefusesCommitsTheBranchDoesNotHold(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLane(t)
	wtGit(t, lanePath, "checkout", "--detach")
	commitStableLaneChange(t, lanePath)

	// force_dirty discards uncommitted files, never commits.
	for _, forceDirty := range []bool{false, true} {
		if _, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{ForceDirty: forceDirty, KeepBranch: true}); err == nil {
			t.Fatalf("force_dirty=%t disposed a lane whose HEAD commits are not on its branch", forceDirty)
		}
	}
	if !worktree.CheckoutPresent(lanePath) {
		t.Fatal("refusal removed the lane")
	}
	assertStableWorktreeResumable(t, r.s.delegateController, id, true)
}

// keep_branch keeps the branch's commits whether or not the lane has them
// checked out.
func TestDisposeKeepBranch_BranchCommitsWithHeadAtBase(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, baseSHA := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
	commitStableLaneChange(t, lanePath)
	tip := laneTip(t, r, canaryLaneBranch)
	wtGit(t, lanePath, "checkout", "--detach", baseSHA)

	res, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{KeepBranch: true})
	if err != nil {
		t.Fatalf("dispose keep_branch: %v", err)
	}
	if !res.BranchKept || worktree.CheckoutPresent(lanePath) || laneTip(t, r, canaryLaneBranch) != tip {
		t.Errorf("result = %+v, want the folder gone and the branch kept at %s", res, tip)
	}
}

// Commits another branch or a tag holds outlive the folder, so they do not
// block disposal.
func TestDisposeKeepBranch_CommitsAnotherRefHolds(t *testing.T) {
	t.Parallel()
	for _, ref := range []string{"branch", "tag"} {
		t.Run(ref, func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
			wtGit(t, lanePath, "checkout", "--detach")
			commitStableLaneChange(t, lanePath)
			wtGit(t, lanePath, ref, "holds-head")

			if _, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{KeepBranch: true}); err != nil {
				t.Fatalf("dispose keep_branch: %v", err)
			}
			if worktree.CheckoutPresent(lanePath) || !r.branchExists(t, canaryLaneBranch) {
				t.Error("want the folder gone and the branch kept")
			}
		})
	}
}

// force drops commits only the lane's HEAD holds, and the result names that
// HEAD so they can be recovered.
func TestDisposeForce_NamesDiscardedHead(t *testing.T) {
	t.Parallel()
	for _, keepBranch := range []bool{false, true} {
		t.Run(fmt.Sprintf("keep_branch=%t", keepBranch), func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
			wtGit(t, lanePath, "checkout", "--detach")
			commitStableLaneChange(t, lanePath)
			head := laneTip(t, &wtRepo{mainRoot: lanePath}, "HEAD")

			out, err := r.removeOp(t, map[string]any{"operation": "dispose", "id": id, "force": true, "keep_branch": keepBranch})
			if err != nil {
				t.Fatalf("dispose force: %v", err)
			}
			if warning, _ := out["warning"].(string); !strings.Contains(warning, head) {
				t.Errorf("warning %q does not name %s", warning, head)
			}
			if worktree.CheckoutPresent(lanePath) {
				t.Error("lane folder survived")
			}
		})
	}
}

// With the folder deleted, git's worktree record is all that holds a detached
// HEAD: keep_branch refuses without force, as remove does.
func TestDisposeKeepBranch_DeletedFolderWithDetachedCommits(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
	wtGit(t, lanePath, "checkout", "--detach")
	commitStableLaneChange(t, lanePath)
	head := strings.TrimSpace(wtGit(t, lanePath, "rev-parse", "HEAD"))
	wtGit(t, r.mainRoot, "worktree", "unlock", lanePath)
	if err := os.RemoveAll(lanePath); err != nil {
		t.Fatal(err)
	}

	if _, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{KeepBranch: true}); err == nil {
		t.Fatal("disposed a lane whose record alone holds commits")
	}
	assertStableWorktreeResumable(t, r.s.delegateController, id, true)

	res, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{Force: true, KeepBranch: true})
	if err != nil {
		t.Fatalf("dispose force: %v", err)
	}
	if !strings.Contains(res.Warning, head) {
		t.Errorf("warning %q does not name %s", res.Warning, head)
	}
}

func TestDisposeKeepBranch_HalfRemovedUnmergedLane(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
	commitStableLaneChange(t, lanePath)
	tip := laneTip(t, r, canaryLaneBranch)
	halfRemoveLane(t, r, lanePath)

	res, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{KeepBranch: true})
	if err != nil {
		t.Fatalf("dispose keep_branch: %v", err)
	}
	if !res.BranchKept || laneTip(t, r, canaryLaneBranch) != tip {
		t.Errorf("result = %+v, want the branch kept at %s", res, tip)
	}
	sc, err := worktree.ReadSidecar(r.metaDir(t, r.canonicalMain(t)), id)
	if err != nil || !sc.WorktreeRemoved || sc.TipSHAAtRemoval != tip {
		t.Errorf("sidecar = %+v err=%v, want a removal record at %s", sc, err, tip)
	}
}

func TestDisposeKeepBranch_ToolArgumentAndResult(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
	commitStableLaneChange(t, lanePath)

	// removeOp runs any manage_worktree operation; the argument overrides it.
	out, err := r.removeOp(t, map[string]any{"operation": "dispose", "id": id, "keep_branch": true})
	if err != nil {
		t.Fatalf("dispose keep_branch: %v", err)
	}
	if out["branch"] != canaryLaneBranch || out["branch_kept"] != true {
		t.Errorf("tool result = %v, want branch %s kept", out, canaryLaneBranch)
	}
	if worktree.CheckoutPresent(lanePath) || !r.branchExists(t, canaryLaneBranch) {
		t.Error("want the folder gone and the branch kept")
	}
}

// keep_branch on a lane whose folder is already gone.

// deleteLaneFolder removes the folder by hand, leaving git's locked record.
func deleteLaneFolder(t *testing.T, lanePath string) {
	t.Helper()
	if err := os.RemoveAll(lanePath); err != nil {
		t.Fatal(err)
	}
}

func hasWorktreeRecord(t *testing.T, r *wtRepo, lanePath string) bool {
	t.Helper()
	porcelain := worktree.ParsePorcelain(wtGit(t, r.mainRoot, "worktree", "list", "--porcelain"))
	_, ok := worktree.EntryAt(porcelain, lanePath)
	return ok
}

func TestDisposeKeepBranch_DeletedFolderReleasesTheBranch(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
	commitStableLaneChange(t, lanePath)
	deleteLaneFolder(t, lanePath)

	var childID string
	for _, snap := range r.s.delegateController.ownedStableWorktreeSnapshots(r.s) {
		if snap.delegateID == id {
			childID = snap.descriptor.ChildSessionID
			break
		}
	}
	if childID == "" {
		t.Fatal("seeded lane did not record a child session ID")
	}
	parentScratch, err := sandbox.OpenSessionScratch("", r.s.scratchTreeRootID(), r.s.ID())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parentScratch.Dir, "keep.txt"), []byte("parent"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = parentScratch.Retain()
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(parentScratch.Dir)) })
	childScratch, err := sandbox.OpenSessionScratch("", r.s.scratchTreeRootID(), childID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(childScratch.Dir, "work.txt"), []byte("child"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = childScratch.Retain()

	if _, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{KeepBranch: true}); err != nil {
		t.Fatalf("dispose keep_branch: %v", err)
	}
	if hasWorktreeRecord(t, r, lanePath) {
		t.Fatal("git still records the dead worktree")
	}
	if _, err := os.Lstat(childScratch.Dir); !os.IsNotExist(err) {
		t.Errorf("deleted-checkout keep_branch left child scratch %s: %v", childScratch.Dir, err)
	}
	if _, err := os.Stat(filepath.Join(parentScratch.Dir, "keep.txt")); err != nil {
		t.Errorf("deleted-checkout keep_branch removed parent scratch: %v", err)
	}
	wtGit(t, r.mainRoot, "checkout", canaryLaneBranch)
}

func TestDisposeKeepBranch_DeletedFolderKeepsAForeignLock(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
	wtGit(t, r.mainRoot, "worktree", "unlock", lanePath)
	wtGit(t, r.mainRoot, "worktree", "lock", "--reason", "someone else's", lanePath)
	deleteLaneFolder(t, lanePath)

	if _, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{KeepBranch: true}); err != nil {
		t.Fatalf("dispose keep_branch: %v", err)
	}
	if !hasWorktreeRecord(t, r, lanePath) || !r.branchExists(t, canaryLaneBranch) {
		t.Error("want the foreign-locked record and the branch left alone")
	}
}

// A retry after a disposal that died before writing its removal record.
func TestDisposeKeepBranch_AlreadyDisposedWithoutRecordKeepsTheBranch(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	// No commits: the branch is merged, which plain disposal deletes.
	id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
	halfRemoveLane(t, r, lanePath)
	if _, _, _, err := r.s.delegateController.closeStableWorktreeResumability(r.s, id, stableWorktreeDisposalReason, false); err != nil {
		t.Fatal(err)
	}

	res, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{KeepBranch: true})
	if err != nil {
		t.Fatalf("dispose keep_branch: %v", err)
	}
	if !res.BranchKept || !r.branchExists(t, canaryLaneBranch) {
		t.Errorf("result = %+v, want the branch kept", res)
	}
}

// When git cannot confirm the branch, keep_branch reports that and deletes
// nothing.
func TestDisposeKeepBranch_HalfRemovedBranchCheckFailureDeletesNothing(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	failure := errors.New("git broke")
	var deleted bool
	run := worktree.GitRunner(func(args ...string) (string, error) {
		deleted = deleted || slices.Contains(args, "-D")
		if slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "refs/heads/") }) {
			return "", failure
		}
		return "", nil
	})
	metaDir := t.TempDir()
	lane := isolationLane{delegateID: "dlg_x", path: "/gone", branch: "work", keepBranch: true}
	if err := worktree.WriteSidecarExcl(metaDir, "dlg_x", worktree.Sidecar{Name: "dlg_x"}); err != nil {
		t.Fatal(err)
	}

	_, err := s.worktreeRuntime().KeepHalfRemovedBranch(run, execenv.NewLocalExecutionEnvironment(t.TempDir()), lane.toWorktree(), metaDir)
	if !errors.Is(err, failure) {
		t.Errorf("err = %v, want the git failure", err)
	}
	if deleted {
		t.Error("keep_branch deleted the branch")
	}
	if _, err := worktree.ReadSidecar(metaDir, "dlg_x"); err != nil {
		t.Errorf("the lane's record is gone: %v", err)
	}
}

// A disposal can die after it closed the delegate and before it released the
// lock. Disposing again still clears git's record of the deleted folder.
func TestDispose_AlreadyDisposedClearsItsOwnLock(t *testing.T) {
	t.Parallel()
	for _, keepBranch := range []bool{false, true} {
		t.Run(fmt.Sprintf("keep_branch=%t", keepBranch), func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
			if _, _, _, err := r.s.delegateController.closeStableWorktreeResumability(r.s, id, stableWorktreeDisposalReason, false); err != nil {
				t.Fatal(err)
			}
			deleteLaneFolder(t, lanePath)

			if _, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{KeepBranch: keepBranch}); err != nil {
				t.Fatalf("dispose: %v", err)
			}
			if hasWorktreeRecord(t, r, lanePath) {
				t.Error("git still records the dead worktree")
			}
			if r.branchExists(t, canaryLaneBranch) != keepBranch {
				t.Errorf("branch kept = %t, want %t", !keepBranch, keepBranch)
			}
		})
	}
}

// A worktree someone adds for the kept branch, where the lane was, is theirs.
func TestDispose_AgainKeepsAWorktreeAddedForTheKeptBranch(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
	if _, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{KeepBranch: true}); err != nil {
		t.Fatalf("dispose keep_branch: %v", err)
	}
	wtGit(t, r.mainRoot, "worktree", "add", lanePath, canaryLaneBranch)

	for _, opts := range []worktree.DisposeOptions{{}, {KeepBranch: true}, {Force: true, ForceDirty: true}} {
		_, _ = r.s.worktreeDispose(context.Background(), id, opts)
		if !worktree.CheckoutPresent(lanePath) || !hasWorktreeRecord(t, r, lanePath) || !r.branchExists(t, canaryLaneBranch) {
			t.Fatalf("dispose %+v took a worktree that is not the delegate's", opts)
		}
	}
}

// The divergent-branch lifecycle canary (the delegate-lane branch-names
// design): one lane shape — a git branch that differs from its directory name —
// driven through every branch-acting disposal surface. Every test cuts its lane
// on a mnemonic branch and asserts the surface deletes or reports THAT branch,
// never the delegate id, so a surface that regresses to the name fails
// behaviorally. This is the only enforcement available for a rule the Go
// compiler cannot check.
//
// REAL git throughout: each assertion is a registry or ref effect (a branch
// deleted, a worktree deregistered, a sidecar removed) only git can produce —
// exactly what the divergent shape stresses, because the branch the surface
// must act on is not the name it addresses the lane by.

const canaryLaneBranch = "canary-mnemonic-lane"

// halfRemoveLane takes a LOCKED lane out of band down to the half-removed
// residue shape: worktree gone, branch and sidecar remain (a crash between `git
// worktree remove` and the branch delete).
func halfRemoveLane(t *testing.T, r *wtRepo, lanePath string) {
	t.Helper()
	wtGit(t, r.mainRoot, "worktree", "unlock", lanePath)
	wtGit(t, r.mainRoot, "worktree", "remove", "--force", "--", lanePath)
}

func assertCanaryLaneGone(t *testing.T, r *wtRepo, delegateID, lanePath string) {
	t.Helper()
	assertNoDelegateLane(t, r, delegateID, lanePath)
	if r.branchExists(t, canaryLaneBranch) {
		t.Error("the named branch survived")
	}
}

// The full-lane dispose arm must delete the named branch and report it.
func TestDelegateLaneBranchCanary_DisposeFullLane(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)

	res, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{})
	if err != nil {
		t.Fatalf("dispose: %v", err)
	}
	if res.Branch != canaryLaneBranch {
		t.Errorf("result Branch = %q, want %q", res.Branch, canaryLaneBranch)
	}
	assertCanaryLaneGone(t, r, id, lanePath)
}

// A lane record that never resolved its branch (a future caller's omission)
// must not let the mechanics delete the sidecar and strand the real branch
// behind it: nothing is touched, and the lane stays exactly as it was.
func TestDelegateLaneBranchCanary_UnresolvedBranchLeavesLaneForSweep(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)

	local := r.s.currentEnv().(*execenv.LocalExecutionEnvironment)
	controlEnv, _, done, ok := worktree.LaneControlEnv(local, r.s.currentStateDir(), lanePath)
	if !ok {
		t.Fatal("LaneControlEnv failed")
	}
	defer done()
	run := r.s.newWorktreeGitRunner(context.Background(), controlEnv)
	metaDir := r.metaDir(t, r.canonicalMain(t))
	entry, lockErr := worktree.ReadEntry(run, lanePath)
	if lockErr != nil || !entry.Locked {
		t.Fatalf("lock state: locked=%v err=%v", entry.Locked, lockErr)
	}
	st := entry.LockState(r.s.id, id)

	outcome, _ := r.s.worktreeRuntime().DisposeUnchangedLaneMechanics(run, controlEnv, st, worktree.IsolationLane{DelegateID: id, Path: lanePath}, metaDir, downgradeUnlockKeep, false, r.s.worktree.Seams.DisposeBeforeRemove)

	if outcome != laneDeclined {
		t.Fatalf("outcome = %v, want laneDeclined (nothing touched)", outcome)
	}
	if !r.lanePresent(lanePath) {
		t.Error("the lane directory was touched")
	}
	if !r.branchExists(t, canaryLaneBranch) {
		t.Error("the named branch was touched")
	}
	if _, err := worktree.ReadSidecar(metaDir, id); err != nil {
		t.Errorf("the sidecar was deleted: %v", err)
	}
}
