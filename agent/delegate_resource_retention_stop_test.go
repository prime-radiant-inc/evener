package agent

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/llm"
)

func TestDelegateResourceStop_StableStopIsAlwaysRecursive(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 3, 1)
	seedDelegateControllerRunning(t, c, "dlg_parent", "")
	seedDelegateControllerRunning(t, c, "dlg_child", "dlg_parent")
	seedDelegateControllerRunning(t, c, "dlg_grandchild", "dlg_child")
	var order []string
	for _, id := range []string{"dlg_parent", "dlg_child", "dlg_grandchild"} {
		c.live[id].binding.cancel = func() { order = append(order, id) }
	}

	result, cancelPlan, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_parent")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	executeDelegateCancelPlan(cancelPlan)
	if got, want := order, []string{"dlg_grandchild", "dlg_child", "dlg_parent"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("recursive stop cancellation order = %v, want leaf-first %v", got, want)
	}
	c.mu.Lock()
	members := len(c.stop.members)
	requestSeq := c.stop.requestSeq
	c.mu.Unlock()
	if members != 3 || requestSeq != result.requestSeq {
		t.Fatalf("recursive stop members=%d request=%d, want three members on request %d", members, requestSeq, result.requestSeq)
	}
}

func TestDelegateResourceStop_IncludeChildrenFalseIsIgnoredForDelegate(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 2, 1)
	root := &Session{id: "root-session", delegateRootSessionID: "root-session", delegateController: c}
	c.rootRuntime = root
	seedDelegateControllerRunning(t, c, "dlg_parent", "")
	seedDelegateControllerRunning(t, c, "dlg_child", "dlg_parent")

	value, err := jobStopTool(context.Background(), root, map[string]any{
		"job_id":           "dlg_parent",
		"include_children": false,
	}, jobToolResultDefaultMaxChar)
	if err != nil {
		t.Fatalf("job_stop stable delegate: %v", err)
	}
	assertStableStopPending(t, stableJobStopInvocation{value: value}, "dlg_parent")
	c.mu.Lock()
	stop := c.stop
	_, childCovered := stop.members["dlg_child"]
	c.mu.Unlock()
	if !childCovered {
		t.Fatal("include_children=false excluded a stable delegate descendant")
	}
	if _, err := c.FinishGeneration(delegateLease{delegateID: "dlg_child", generation: 1}, delegateFinish{}); err != nil {
		t.Fatalf("finish child: %v", err)
	}
	if _, err := c.FinishGeneration(delegateLease{delegateID: "dlg_parent", generation: 1}, delegateFinish{}); err != nil {
		t.Fatalf("finish parent: %v", err)
	}
	<-stop.done
}

func TestDelegateResourceStop_RequestFsyncPrecedesExternalCancellation(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, "dlg_target", "")
	fsyncedBeforeCancel := false
	c.live["dlg_target"].binding.cancel = func() {
		events, err := c.store.Load()
		if err != nil {
			return
		}
		fsyncedBeforeCancel = len(events) != 0 && events[len(events)-1].SubtreeStopRequested != nil
	}
	_, plan, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	executeDelegateCancelPlan(plan)
	if !fsyncedBeforeCancel {
		t.Fatal("external cancellation ran before the durable stop request was readable")
	}
}

// TestDelegateResourceStop_ExternalCancellationPreservesRunEvidence proves kata
// tpb0's premise: FinishGeneration's PhaseStopping branch previously discarded
// whatever the run loop had already captured (task, worktree, scratch path) and
// replaced it with the synthetic "stopped by parent" packet, which carries none
// of that evidence. An externally cancelled delegate must retain that partial evidence so a
// later job_status/delegate_send read can show it, instead of only "cancelled".
func TestDelegateResourceStop_ExternalCancellationPreservesRunEvidence(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, "dlg_target", "")
	cancelDelegateWithRunEvidence(t, c, "dlg_target")

	c.mu.Lock()
	aggregate := c.durable["dlg_target"]
	c.mu.Unlock()
	if aggregate == nil || aggregate.LatestPacket == nil {
		t.Fatal("externally cancelled delegate has no latest terminal packet")
	}
	got := decodeDelegatePacketMetadata(t, *aggregate.LatestPacket)
	if got["task"] != "rebuild the search index" {
		t.Fatalf("externally cancelled delegate lost its task evidence: %#v", got)
	}
	if got["scratch_path"] != "/abs/scratch/dlg_target" {
		t.Fatalf("externally cancelled delegate lost its scratch path evidence: %#v", got)
	}
	worktree, _ := got["worktree"].(map[string]any)
	if worktree == nil || worktree["path"] != "/abs/worktree/dlg_target" {
		t.Fatalf("externally cancelled delegate lost its worktree evidence: %#v", got)
	}
}

// cancelDelegateWithRunEvidence stops a running delegate and finishes its
// generation the way an externally cancelled run loop does: with a terminal
// packet that already carries the task, scratch path, and worktree it gathered
// before the cancellation landed.
func cancelDelegateWithRunEvidence(t *testing.T, c *delegateTreeController, delegateID string) {
	t.Helper()
	rawMetadata, err := json.Marshal(delegateTerminalPacketMetadata{
		Task:        "rebuild the search index",
		ScratchPath: "/abs/scratch/" + delegateID,
		Worktree:    &delegateTerminalWorktreeReport{Path: "/abs/worktree/" + delegateID, Branch: "work", HeadSHA: "deadbeef"},
	})
	if err != nil {
		t.Fatalf("marshal metadata: %v", err)
	}
	rawMessage, err := json.Marshal("partial output gathered before cancellation")
	if err != nil {
		t.Fatalf("marshal message: %v", err)
	}
	if _, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), delegateID); err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	if _, err := c.FinishGeneration(delegateLease{delegateID: delegateID, generation: 1}, delegateFinish{
		outcome:     delegatestore.OutcomeCancelled,
		disposition: delegatestore.DispositionTerminalError,
		reason:      "cancelled",
		packet: &delegatestore.TerminalPacket{
			Kind:     delegatestore.PacketTerminalError,
			Message:  rawMessage,
			Metadata: rawMetadata,
		},
	}); err != nil {
		t.Fatalf("FinishGeneration for externally cancelled delegate: %v", err)
	}
}

// completedDelegateStopResult builds the jobStopResult stopDelegate
// hands to the evidence projection once a delegate stop has completed.
func completedDelegateStopResult(delegateID string, actor delegateActor) jobStopResult {
	reason := "stopped_by_parent"
	return jobStopResult{
		ID:             delegateID,
		JobID:          delegateID,
		Type:           "delegate",
		Status:         string(delegateLifecycleIdle),
		Reason:         &reason,
		PreviousStatus: string(delegateLifecycleRunning),
		Outcome:        "cancelled_by_request",
		RequestedBy:    actor.describe(),
	}
}

// TestDelegateResourceStop_JobStopProjectsPreservedEvidence closes the second
// half of kata tpb0: retaining the packet is worth nothing unless job_stop's own
// result carries that evidence and its footer renders it, so this drives the
// exact projection and renderer the tool uses over real controller state.
func TestDelegateResourceStop_JobStopProjectsPreservedEvidence(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	root := &Session{id: "root-session", delegateRootSessionID: "root-session", delegateController: c}
	c.rootRuntime = root
	seedDelegateControllerRunning(t, c, "dlg_target", "")
	cancelDelegateWithRunEvidence(t, c, "dlg_target")

	stop := completedDelegateStopResult("dlg_target", rootDelegateActor("root-session"))
	populateDelegateStopEvidence(&stop, root, "dlg_target")
	if stop.ScratchPath != "/abs/scratch/dlg_target" {
		t.Fatalf("job_stop scratch_path = %q, want the cancelled run's scratch dir", stop.ScratchPath)
	}
	if stop.Worktree == nil || stop.Worktree.Path != "/abs/worktree/dlg_target" ||
		stop.Worktree.Branch != "work" || stop.Worktree.HeadSHA != "deadbeef" {
		t.Fatalf("job_stop worktree = %#v, want the cancelled run's worktree", stop.Worktree)
	}
	if stop.Resumable == nil || !*stop.Resumable {
		t.Fatalf("job_stop resumable = %#v, want true for a still-resumable delegate", stop.Resumable)
	}

	output := formatJobStop(stop)
	for _, want := range []string{
		"was running",
		"requested by: root session root-session",
		"resumable: yes",
		"scratch: /abs/scratch/dlg_target",
		"worktree: path=/abs/worktree/dlg_target, branch=work, head=deadbeef, 0 commits ahead, dirty=false",
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("job_stop footer %q omits %q", output, want)
		}
	}
}

// TestDelegateResourceStop_JobStopReportsClosedResumability covers the other
// resumable classification kata tpb0 promises: a delegate whose resumability is
// already closed must say so, with the recorded reason, rather than leaving the
// parent to guess whether retrying is even possible.
func TestDelegateResourceStop_JobStopReportsClosedResumability(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	root := &Session{id: "root-session", delegateRootSessionID: "root-session", delegateController: c}
	c.rootRuntime = root
	seedDelegateControllerRunning(t, c, "dlg_target", "")
	cancelDelegateWithRunEvidence(t, c, "dlg_target")
	c.mu.Lock()
	_, err := c.appendLocked(delegatestore.Event{
		Kind:               delegatestore.EventDelegateResumabilityClosed,
		DelegateID:         "dlg_target",
		ResumabilityClosed: &delegatestore.ResumabilityClosed{Reason: "turn_budget_exhausted"},
	})
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("close delegate resumability: %v", err)
	}

	stop := completedDelegateStopResult("dlg_target", rootDelegateActor("root-session"))
	populateDelegateStopEvidence(&stop, root, "dlg_target")
	if stop.Resumable == nil || *stop.Resumable {
		t.Fatalf("job_stop resumable = %#v, want false for a closed delegate", stop.Resumable)
	}
	if stop.NotResumableReason != "turn_budget_exhausted" {
		t.Fatalf("job_stop not_resumable_reason = %q, want the recorded close reason", stop.NotResumableReason)
	}
	if output := formatJobStop(stop); !strings.Contains(output, "resumable: no (turn_budget_exhausted)") {
		t.Fatalf("job_stop footer %q omits the closed-resumability reason", output)
	}
}

// TestDelegateResourceStop_ShellStopFooterCarriesNoDelegateProvenance holds the
// line the delegate footer must not cross: a shell job_stop renders exactly the
// one-line job-family footer, with no cancellation provenance appended.
func TestDelegateResourceStop_ShellStopFooterCarriesNoDelegateProvenance(t *testing.T) {
	t.Parallel()
	reason := "stopped_by_parent"
	shell := jobStopResult{
		ID:             "job_1",
		JobID:          "job_1",
		Type:           string(jobstore.JobShell),
		Status:         string(jobstore.StatusCancelled),
		Reason:         &reason,
		PreviousStatus: string(jobstore.StatusRunning),
		Outcome:        "cancelled_by_request",
	}
	want := "[shell job_1 · cancelled · cancelled_by_request · stopped_by_parent]"
	if got := formatJobStop(shell); got != want {
		t.Fatalf("shell job_stop footer = %q, want %q", got, want)
	}
}

// TestDelegateResourceStop_CancellingActorIsNamed pins the provenance string
// job_stop reports for each actor authorizeMutationLocked admits: the tree's
// root session, or the exact parent delegate.
func TestDelegateResourceStop_CancellingActorIsNamed(t *testing.T) {
	t.Parallel()
	if got, want := rootDelegateActor("root-session").describe(), "root session root-session"; got != want {
		t.Fatalf("root actor describe() = %q, want %q", got, want)
	}
	parent := delegateActor{lease: &delegateLease{delegateID: "dlg_parent", generation: 2}}
	if got, want := parent.describe(), "delegate dlg_parent"; got != want {
		t.Fatalf("parent delegate actor describe() = %q, want %q", got, want)
	}
	if got := (delegateActor{}).describe(); got != "" {
		t.Fatalf("unadmitted actor describe() = %q, want an empty description", got)
	}
}

func TestDelegateResourceStop_DrainsRuntimeShellWatchAttentionAndDeliveryReceipts(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 3, 1)
	rootRuntime := &Session{}
	c.rootRuntime = rootRuntime
	seedDelegateControllerRunning(t, c, "dlg_target", "")
	c.live["dlg_target"].bindFixtureRuntime(rootRuntime)
	seedDelegateControllerIdle(t, c, "dlg_delivery", "dlg_target")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}

	work, err := c.BeginShellWork(lease)
	if err != nil {
		t.Fatalf("BeginShellWork: %v", err)
	}
	if cancelNow, err := c.CommitShellWork(work, "job_shell", func() {}); err != nil || cancelNow {
		t.Fatalf("CommitShellWork = cancel:%t err:%v", cancelNow, err)
	}
	seedDelegateControllerDelivery(t, c, "dlg_delivery")
	deliveryPlans := c.ReplayDeliveries()
	if len(deliveryPlans) != 1 {
		t.Fatalf("delivery plans = %d, want one", len(deliveryPlans))
	}
	delivery, admitted, err := c.BeginDelivery(deliveryPlans[0])
	if err != nil || !admitted {
		t.Fatalf("BeginDelivery = admitted:%t err:%v", admitted, err)
	}
	watch, err := c.BeginWatchEnqueue("dlg_target", 1, "dlg_delivery", "watch-delivery", 1, false)
	if err != nil {
		t.Fatalf("BeginWatchEnqueue: %v", err)
	}
	c.mu.Lock()
	c.nextToken++
	quiet := &delegateQuietAttentionClaim{token: c.nextToken, lease: lease, receiver: rootRuntime, done: make(chan struct{})}
	c.quietClaims[quiet.token] = quiet
	c.live["dlg_target"].quietClaim = quiet
	c.mu.Unlock()

	result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	if _, err := c.Reconcile(emptyDelegateReconcileEvidence(c)); err != nil {
		t.Fatalf("Reconcile with receipts: %v", err)
	}
	select {
	case <-result.done:
		t.Fatal("stop completed with runtime or process receipts still admitted")
	default:
	}
	if _, err := c.ReportShellFinished(work, "job_shell"); err != nil {
		t.Fatalf("ReportShellFinished: %v", err)
	}
	if _, err := c.CompleteDelivery(delivery, false); err != nil {
		t.Fatalf("CompleteDelivery: %v", err)
	}
	if err := c.CompleteQuietAttention(quiet, false); err != nil {
		t.Fatalf("CompleteQuietAttention: %v", err)
	}
	c.AbortWatchEnqueue(watch)
	if _, err := c.FinishGeneration(lease, delegateFinish{}); err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	if _, err := c.Reconcile(emptyDelegateReconcileEvidence(c)); err != nil {
		t.Fatalf("Reconcile after receipt drain: %v", err)
	}
	select {
	case <-result.done:
	default:
		t.Fatal("stop remained pending after exact runtime and receipt drain")
	}
}

func TestDelegateResourceStop_SameTargetRetryJoinsDifferentTargetIsBusy(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 2, 1)
	seedDelegateControllerRunning(t, c, "dlg_first", "")
	seedDelegateControllerIdle(t, c, "dlg_second", "")
	first, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_first")
	if err != nil {
		t.Fatalf("first StopSubtree: %v", err)
	}
	retry, _, plans, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_first")
	if err != nil || retry.requestSeq != first.requestSeq || retry.done != first.done || len(plans.updates) != 0 {
		t.Fatalf("same-target retry = %#v plans=%#v err=%v, want exact join", retry, plans, err)
	}
	if _, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_second"); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("different-target stop error = %v, want target busy", err)
	}
}

func TestDelegateResourceStop_PositiveWaitCannotOwnOrCancelDriver(t *testing.T) {
	harness := newStableStopRuntimeHarness(t)
	waitCtx := newDelegateStopWaitBarrierContext()
	result := make(chan stableJobStopInvocation, 1)
	go func() {
		value, err := jobStopTool(waitCtx, harness.root, map[string]any{
			"job_id":      harness.fixture.delegateID,
			"max_wait_ms": 60_000,
		}, jobToolResultDefaultMaxChar)
		result <- stableJobStopInvocation{value: value, err: err}
	}()
	<-waitCtx.entered
	stop := currentDelegateStop(t, harness.root.delegateController)
	harness.root.delegateController.mu.Lock()
	driver := stop.driver
	harness.root.delegateController.mu.Unlock()
	waitCtx.cancel()
	assertStableStopPending(t, <-result, harness.fixture.delegateID)
	select {
	case <-driver.done:
		t.Fatal("canceling one positive wait canceled or completed the reconcile driver")
	default:
	}
	harness.release()
	waitForStableSupervisionRun(t, harness.root, harness.fixture.childID)
	<-stop.done
	harness.root.delegateController.mu.Lock()
	gotDriver := stop.driver
	harness.root.delegateController.mu.Unlock()
	if gotDriver != driver {
		t.Fatal("positive wait replaced the controller-owned reconcile driver")
	}
}

func TestDelegateResourceStop_RestartCompletesPendingStopProviderFree(t *testing.T) {
	c, path := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	if _, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target"); err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	if err := c.store.Close(); err != nil {
		t.Fatalf("close original store: %v", err)
	}
	reopened, err := delegatestore.Open(path)
	if err != nil {
		t.Fatalf("reopen delegate store: %v", err)
	}
	restarted, err := openDelegateTreeController(delegateTreeControllerConfig{store: reopened, rootSessionID: "root-session", stateDir: c.stateDir, now: c.now})
	if err != nil {
		t.Fatalf("open restarted controller: %v", err)
	}
	if _, err := reconcileDelegateResourcesForBootstrap(restarted); err != nil {
		t.Fatalf("provider-free bootstrap reconciliation: %v", err)
	}
	restarted.mu.Lock()
	stop := restarted.stop
	aggregate := restarted.durable["dlg_target"]
	restarted.mu.Unlock()
	if stop != nil || aggregate.PendingStopSeq != 0 {
		t.Fatalf("restart stop state = stop:%#v aggregate:%#v", stop, aggregate)
	}
	events, err := restarted.store.Load()
	if err != nil {
		t.Fatalf("load restarted stop events: %v", err)
	}
	if len(events) == 0 || events[len(events)-1].SubtreeStopCompleted == nil {
		t.Fatalf("restart did not durably complete pending stop: %#v", events)
	}
	if err := reopened.Close(); err != nil {
		t.Fatalf("close restarted store: %v", err)
	}
}

func TestDelegateResourceStop_CompletionAppendFailureKeepsAdmissionClosed(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	if err := c.store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	if _, err := c.Reconcile(emptyDelegateReconcileEvidence(c)); err == nil {
		t.Fatal("stop completion append unexpectedly succeeded on a closed store")
	}
	select {
	case <-result.done:
		t.Fatal("failed completion released the stop fence")
	default:
	}
	if _, err := c.ReserveStart(rootDelegateActor("root-session"), "dlg_target"); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("ReserveStart after failed stop completion = %v, want busy", err)
	}
}

func TestDelegateResourceStop_RootCloseJoinsStopAndTeardownPostorder(t *testing.T) {
	harness := newStableStopRuntimeHarness(t)
	root := harness.root
	fixture := harness.fixture
	child := root.subagents.get(fixture.childID)
	if child == nil || child.sess == nil {
		t.Fatal("blocking stable delegate has no resident child Session")
	}
	type observation struct {
		source  string
		fsynced bool
	}
	observed := make(chan observation, 2)
	observe := func(source string) {
		root.delegateController.mu.Lock()
		aggregate := root.delegateController.durable[fixture.delegateID]
		fsynced := aggregate != nil && aggregate.PendingStopSeq != 0
		root.delegateController.mu.Unlock()
		select {
		case observed <- observation{source: source, fsynced: fsynced}:
		default:
		}
		harness.release()
	}

	root.delegateController.mu.Lock()
	originalBindingCancel := root.delegateController.live[fixture.delegateID].binding.cancel
	root.delegateController.live[fixture.delegateID].binding.cancel = func() {
		observe("controller_stop")
		originalBindingCancel()
	}
	root.delegateController.mu.Unlock()
	originalSessionCancel := child.sess.cancelFunc
	child.sess.cancelFunc = func() {
		observe("session_teardown")
		originalSessionCancel()
	}

	closed := make(chan struct{})
	go func() {
		root.Close()
		close(closed)
	}()
	first := <-observed
	<-closed
	if first.source != "controller_stop" || !first.fsynced {
		t.Fatalf("first child shutdown boundary = %+v, want durable controller stop before Session teardown", first)
	}
	root.delegateController.mu.Lock()
	aggregate := root.delegateController.durable[fixture.delegateID]
	stop := root.delegateController.stop
	root.delegateController.mu.Unlock()
	if stop != nil || aggregate == nil || aggregate.PendingStopSeq != 0 || aggregate.CurrentRunOpen {
		t.Fatalf("root close returned before stable stop join: stop=%#v aggregate=%#v", stop, aggregate)
	}
}

func TestDelegateResourceStop_RootCloseAbortsUnpersistedInlineDeliveryCommit(t *testing.T) {
	fixture := newColdDelegateFixtureConfigured(t, "", func(descriptor *delegatestore.Descriptor) {
		descriptor.Config.MaxToolRoundsPerInput = 1
	})
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.CommunicateResponse(false, "continue") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "exhaust", 60_000)
	if outcome.result.Err != nil || outcome.result.Status != jobstore.StatusExhausted || outcome.commit == nil {
		t.Fatalf("exhausted stable delegate = %#v", outcome.result)
	}
	root.queueDelegateDeliveryCommit("delegate-send", outcome.commit)

	c := root.delegateController
	// Run the close with its normal, live budget. An already-cancelled budget
	// makes every bounded join in close give up at once, so the child's run
	// finalization and its session namer can still be writing under the state
	// dir after close returns; their write then races t.TempDir's RemoveAll and
	// fails the cleanup with "directory not empty". The abort this test asserts
	// does not depend on the budget: close releases the queued inline commit
	// synchronously, and joins the writers here.
	root.Close()
	c.mu.Lock()
	stop := c.stop
	aggregate := c.durable[fixture.delegateID]
	deliveries := len(c.deliveries)
	c.mu.Unlock()
	if stop != nil || aggregate == nil || aggregate.PendingStopSeq != 0 || deliveries != 0 {
		t.Fatalf("close with unpersisted inline result = stop:%#v aggregate:%#v deliveries:%d", stop, aggregate, deliveries)
	}
}

func TestDelegateResourceStop_ForegroundShellTimeoutAbortsUncommittedReceipt(t *testing.T) {
	c, jm, lease, clock := newStableShellReceiptHarness(t)
	failAppendN(jm, jobstore.EventJobStarted, 1)
	executor := newDelayedSuccessStreamingExecutor()
	t.Cleanup(func() {
		select {
		case <-executor.release:
		default:
			close(executor.release)
		}
	})
	beforeToken := c.nextToken
	result := make(chan shelltool.Result, 1)
	go func() {
		result <- runShell(context.Background(), jm, executor, shelltool.Request{Command: "timeout before commit", BlockTimeoutMS: shellReceiptBlockTimeoutMS})
	}()
	clock.Advance(clock.awaitBlockTimer(t))
	got := <-result
	if got.Reason != "start_failed" {
		t.Fatalf("foreground timeout commit failure = %+v, want start_failed", got)
	}
	c.mu.Lock()
	workCount := len(c.work)
	afterToken := c.nextToken
	c.mu.Unlock()
	if afterToken != beforeToken+1 || workCount != 0 {
		t.Fatalf("uncommitted timeout receipt token %d→%d work=%d, want one Begin followed by exact Abort", beforeToken, afterToken, workCount)
	}
	if _, err := c.FinishGeneration(lease, delegateFinish{outcome: delegatestore.OutcomeFailed, reason: "test complete"}); err != nil {
		t.Fatalf("finish stable owner: %v", err)
	}
}

func TestDelegateResourceStop_ForegroundShellTimeoutReportsCommittedShellOnce(t *testing.T) {
	c, jm, lease, clock := newStableShellReceiptHarness(t)
	// The decoy is a sentry: it is a parked waiter of the class that stole the
	// old count-based advance (#6003). The duration wait below cannot consume
	// it; a revert to BlockUntil(1) can. See shellReceiptClock.
	decoy := clock.AfterFunc(time.Hour, func() {})
	defer decoy.Stop()
	executor := newDelayedSuccessStreamingExecutor()
	result := make(chan shelltool.Result, 1)
	go func() {
		result <- runShell(context.Background(), jm, executor, shelltool.Request{Command: "promote then finish", BlockTimeoutMS: shellReceiptBlockTimeoutMS})
	}()
	clock.Advance(clock.awaitBlockTimer(t))
	var got shelltool.Result
	select {
	case got = <-result:
	case <-time.After(30 * time.Second):
		t.Fatal("runShell did not return after the block timer advanced")
	}
	if got.JobID == "" || got.Reason != "foreground_timeout" {
		t.Fatalf("foreground timeout = %+v, want promoted shell", got)
	}
	c.mu.Lock()
	var token delegateWorkToken
	for _, work := range c.work {
		if work.committed && work.jobID == got.JobID {
			token = work.token
		}
	}
	c.mu.Unlock()
	if token == (delegateWorkToken{}) {
		t.Fatalf("promoted shell %q has no committed controller receipt", got.JobID)
	}
	// Rebinding the resident child affects new starts only. The promoted
	// shell still belongs to the run that admitted it.
	finishDelegateDeliveryGeneration(t, c, lease, "first")
	next := startDelegateSuccessorGeneration(t, c, lease.delegateID, &Session{jobManager: jm})
	defer finishDelegateDeliveryGeneration(t, c, next, "second")
	jm.bindDelegateParent(c, next.delegateID, c.shellAdmission(next), nil, nil)
	c.mu.Lock()
	work := c.work[token.processID]
	pinned := work != nil && work.owner == lease
	c.mu.Unlock()
	close(executor.release)
	waitForShellDone(t, jm, got.JobID)
	if !pinned {
		t.Fatal("rebind lost the original generation's shell reservation")
	}
	c.mu.Lock()
	workCount := len(c.work)
	c.mu.Unlock()
	if workCount != 0 {
		t.Fatalf("finished promoted shell retained %d controller receipts", workCount)
	}
	if _, err := c.ReportShellFinished(token, got.JobID); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("second ReportShellFinished = %v, want exact-once stale receipt", err)
	}
}

// A finalizing shell leaves jm.running before it resolves its stable-delegate
// receipt, so a wait that reads only the running map reports a shell finished
// while the controller still holds its process receipt. The wait must outlive
// the running-map entry and settle on the receipt.
func TestDelegateResourceStop_FinishedShellWaitOutlivesRunningMapRemoval(t *testing.T) {
	c, jm, _, _ := newStableShellReceiptHarness(t)
	const jobID = "job_finalizing"
	_, _, begin := jm.currentJobParent()
	receipt, err := begin(jobID)
	if err != nil {
		t.Fatalf("begin stable shell receipt: %v", err)
	}
	if err := receipt.Commit(func() {}); err != nil {
		t.Fatalf("commit stable shell receipt: %v", err)
	}

	// jm.running deliberately holds no entry for jobID: this is the exact
	// finalization window, after the removal and before the receipt is dropped.
	// The receipt is released on the wait's own look at it, so only a wait that
	// looks past the running map at all can settle here.
	setShellReceiptPollHook(t, func(polled string) {
		if polled == jobID {
			receipt.Finish()
		}
	})

	waitForShellDone(t, jm, jobID)

	c.mu.Lock()
	workCount := len(c.work)
	c.mu.Unlock()
	if workCount != 0 {
		t.Fatalf("wait settled with %d controller receipts still held", workCount)
	}
}

func TestDelegateResourceStop_ShellAdmissionSurvivesWatchDetachAndClose(t *testing.T) {
	c, jm, _, _ := newStableShellReceiptHarness(t)
	// Shell admission belongs to the bound generation, independent of the
	// controller used for watches.
	jm.mu.Lock()
	jm.watchTree = nil
	jm.mu.Unlock()
	run, err := jm.newDelayedShell(shelltool.Request{Command: "true"})
	if err != nil {
		t.Fatal(err)
	}
	if run.delegateShell == nil {
		jm.discardDelayedShell(run)
		t.Fatal("shell started without a reservation")
	}
	// A close can abandon the running entry as the start commits. Either
	// ordering must settle the original reservation exactly once.
	go jm.abandonRunningJobs()
	if err := run.delegateShell.Commit(run.signal); err != nil {
		t.Error(err)
	}
	select {
	case <-run.done:
	case <-time.After(30 * time.Second):
		t.Fatal("close did not resolve the shell")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.work) != 0 {
		t.Fatalf("close left %d shell reservations", len(c.work))
	}
}

func TestDelegateResourceStop_TimeoutRaceCannotLeakStopMembership(t *testing.T) {
	c, jm, lease, clock := newStableShellReceiptHarness(t)
	executor := newSignalCompletesStreamingExecutor()
	result := make(chan shelltool.Result, 1)
	go func() {
		result <- runShell(context.Background(), jm, executor, shelltool.Request{Command: "timeout races stop", BlockTimeoutMS: shellReceiptBlockTimeoutMS})
	}()
	clock.awaitBlockTimer(t)
	// Capture the exact completion before cancellation. Finalization removes the
	// job from jm.running before it resolves the stable-delegate receipt and
	// closes done, so a lookup after the race can mistake "removed" for "done".
	jm.mu.Lock()
	runningJobs := len(jm.running)
	var shellDone <-chan struct{}
	for _, run := range jm.running {
		shellDone = run.done
	}
	jm.mu.Unlock()
	if runningJobs != 1 || shellDone == nil {
		t.Fatalf("running shells before stop = %d, want one completion signal", runningJobs)
	}
	stopResult, cancelPlan, _, err := c.StopSubtree(rootDelegateActor("root-session"), lease.delegateID)
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	c.mu.Lock()
	workMembership := len(c.stop.work)
	c.mu.Unlock()
	if workMembership != 1 {
		t.Fatalf("stop captured %d foreground shell receipts, want one uncommitted receipt", workMembership)
	}
	executeDelegateCancelPlan(cancelPlan)
	clock.Advance(shellReceiptBlockTimeout)
	got := <-result
	if got.Settle != nil {
		got.JobID = got.Settle(true)
	}
	select {
	case <-shellDone:
	case <-time.After(30 * time.Second):
		t.Fatal("timeout-race shell did not finish")
	}
	if _, err := c.FinishGeneration(lease, delegateFinish{}); err != nil {
		t.Fatalf("FinishGeneration after shell race: %v", err)
	}
	if _, err := c.Reconcile(emptyDelegateReconcileEvidence(c)); err != nil {
		t.Fatalf("Reconcile after timeout race: %v", err)
	}
	select {
	case <-stopResult.done:
	default:
		t.Fatal("timeout race leaked stop membership")
	}
	c.mu.Lock()
	workCount := len(c.work)
	c.mu.Unlock()
	if workCount != 0 {
		t.Fatalf("timeout race retained %d controller shell receipts", workCount)
	}
}

// shellReceiptClock signals every timer runShell arms. BlockUntil(n) accepts
// any parked waiter — a reminder AfterFunc, a finalize backoff sleep — so a
// test that advances the clock after it can fire before runShell arms its
// block timer, leaving runShell parked in its select forever (#6003). These
// fixtures wait on the block timer's own creation instead.
type shellReceiptClock struct {
	*agenttest.FakeClock
	timers chan time.Duration
}

// shellReceiptBlockTimeoutMS is the foreground block request these fixtures
// pass to runShell. The request is rounded up to job.MinBlockTimeoutMS, and
// that floor is the duration runShell arms.
const shellReceiptBlockTimeoutMS = 1

const shellReceiptBlockTimeout = time.Duration(job.MinBlockTimeoutMS) * time.Millisecond

func newShellReceiptClock() *shellReceiptClock {
	return &shellReceiptClock{FakeClock: agenttest.NewFakeClock(), timers: make(chan time.Duration, 1)}
}

func (c *shellReceiptClock) NewTimer(d time.Duration) clock.Timer {
	timer := c.FakeClock.NewTimer(d)
	select {
	case c.timers <- d:
	default:
		// One slot holds the only timer these fixtures arm. A dropped signal
		// fails awaitBlockTimer loudly instead of parking runShell here.
	}
	return timer
}

// awaitBlockTimer waits until runShell arms its foreground block timer. These
// fixtures pass MaxRuntimeMS zero, so runShell creates no other timer before
// the block timeout; a different timer being armed first is reported rather
// than silently advanced past.
func (c *shellReceiptClock) awaitBlockTimer(t *testing.T) time.Duration {
	t.Helper()
	select {
	case armed := <-c.timers:
		if armed != shellReceiptBlockTimeout {
			t.Fatalf("shell armed timer %s, want the %s block timeout", armed, shellReceiptBlockTimeout)
		}
		return armed
	case <-time.After(30 * time.Second):
		t.Fatalf("runShell never armed its %s block timeout", shellReceiptBlockTimeout)
		return 0
	}
}

func newStableShellReceiptHarness(t *testing.T) (*delegateTreeController, *jobManager, delegateLease, *shellReceiptClock) {
	t.Helper()
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, "dlg_target", "")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	jm := newTestJM(t)
	clock := newShellReceiptClock()
	jm.clock = clock
	jm.bindDelegateParent(c, lease.delegateID, c.shellAdmission(lease), nil, nil)
	return c, jm, lease, clock
}
