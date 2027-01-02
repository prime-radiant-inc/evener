package agent

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/model/replay"
)

func TestDelegateControllerStopPersistsBeforeCancellationPlan(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	cancelled := false
	c.live["dlg_target"].binding.cancel = func() { cancelled = true }
	result, plan, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	events, err := c.store.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(events) == 0 || events[len(events)-1].Kind != delegatestore.EventDelegateSubtreeStopRequested || events[len(events)-1].Seq != result.requestSeq {
		t.Fatalf("last event = %#v, want durable stop request %d", events, result.requestSeq)
	}
	if cancelled || len(plan.cancel) != 1 {
		t.Fatalf("cancellation before plan execution = %t, plan=%#v", cancelled, plan)
	}
	plan.cancel[0]()
	if !cancelled {
		t.Fatal("captured cancellation plan did not cancel exact runtime")
	}
}

func TestDelegateControllerStopDrainsSteeringAndModelClaims(t *testing.T) {
	c, _ := newControllerWithSteerRuntime(t)
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	steeringClaim, err := c.BeginSteerPersistence(rootDelegateActor("root-session"), lease.delegateID)
	if err != nil {
		t.Fatalf("BeginSteerPersistence: %v", err)
	}
	steeringEntry, err := steeringClaim.runtime.appendDelegateSteeringDurably("stop-racing steer", steeringClaim.entryID)
	if err != nil {
		t.Fatalf("append steering: %v", err)
	}
	modelClaim, err := c.BeginModelRequest(lease)
	if err != nil {
		t.Fatalf("BeginModelRequest: %v", err)
	}
	modelSnapshot := modelClaim.runtime.delegateModelHistorySnapshot()
	result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), lease.delegateID)
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	if _, err := c.BeginSteerPersistence(rootDelegateActor("root-session"), lease.delegateID); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("BeginSteerPersistence after stop error = %v, want target busy", err)
	}
	if _, err := c.FinishGeneration(lease, delegateFinish{}); err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	reportFinalizeTailDone(t, c, lease, steeringClaim.runtime)
	if _, err := c.Reconcile(emptyDelegateReconcileEvidence(c)); err != nil {
		t.Fatalf("Reconcile with claims in flight: %v", err)
	}
	select {
	case <-result.done:
		t.Fatal("stop completed before steering and model claims drained")
	default:
	}
	if _, err := c.CompleteSteerPersistence(steeringClaim, steeringEntry); err != nil {
		t.Fatalf("CompleteSteerPersistence for fsynced pre-stop steer: %v", err)
	}
	if _, _, err := c.CompleteModelRequest(modelClaim, modelSnapshot, replay.Scope{}); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("CompleteModelRequest after stop error = %v, want stale lease", err)
	}
	if _, err := c.Reconcile(emptyDelegateReconcileEvidence(c)); err != nil {
		t.Fatalf("Reconcile after claim drain: %v", err)
	}
	select {
	case <-result.done:
	default:
		t.Fatal("stop remained pending after steering and model claims drained")
	}

	reservation, err := c.ReserveStart(rootDelegateActor("root-session"), lease.delegateID)
	if err != nil {
		t.Fatalf("ReserveStart successor: %v", err)
	}
	started, err := c.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart successor: %v", err)
	}
	if err := c.AttachRuntime(started.lease, steeringClaim.runtime); err != nil {
		t.Fatalf("AttachRuntime successor: %v", err)
	}
	inputClaim, err := c.BeginStartInput(started.lease)
	if err != nil {
		t.Fatalf("BeginStartInput successor: %v", err)
	}
	if _, err := c.CompleteStartInput(inputClaim, true, delegateFinish{}); err != nil {
		t.Fatalf("CompleteStartInput successor: %v", err)
	}
	history, err := completeDelegateModelRequest(c, started.lease)
	if err != nil {
		t.Fatalf("successor model request: %v", err)
	}
	if got := countMessageText(history, parentMessageAttribution+"stop-racing steer"); got != 1 {
		t.Fatalf("successor replay contains accepted pre-stop steer %d times, want once: %#v", got, history)
	}
}

func TestDelegateControllerStopCancellationPlanIsLeafFirst(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 3, 1)
	seedDelegateControllerRunning(t, c, "dlg_parent", "")
	seedDelegateControllerRunning(t, c, "dlg_child", "dlg_parent")
	seedDelegateControllerRunning(t, c, "dlg_grandchild", "dlg_child")
	order := make([]string, 0, 3)
	for _, id := range []string{"dlg_parent", "dlg_child", "dlg_grandchild"} {
		delegateID := id
		c.live[id].binding.cancel = func() { order = append(order, delegateID) }
	}
	_, plan, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_parent")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	executeDelegateCancelPlan(plan)
	want := []string{"dlg_grandchild", "dlg_child", "dlg_parent"}
	if !reflect.DeepEqual(order, want) {
		t.Fatalf("cancellation order = %#v, want leaf-first %#v", order, want)
	}
}

func TestDelegateControllerSameTargetStopRetryJoins(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	first, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("first StopSubtree: %v", err)
	}
	second, plan, plans, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("second StopSubtree: %v", err)
	}
	if second.requestSeq != first.requestSeq || second.done != first.done || len(plan.cancel) != 1 || len(plans.updates) != 0 {
		t.Fatalf("joined stop = %#v plan=%#v plans=%#v, want same durable operation", second, plan, plans)
	}
}

func TestDelegateControllerDifferentTargetStopIsBusy(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 2, 1)
	seedDelegateControllerIdle(t, c, "dlg_first", "")
	seedDelegateControllerIdle(t, c, "dlg_second", "")
	if _, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_first"); err != nil {
		t.Fatalf("first StopSubtree: %v", err)
	}
	if _, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_second"); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("different stop error = %v, want busy", err)
	}
}

func TestDelegateControllerCoveringAndIntersectingStopAreBusy(t *testing.T) {
	for _, targetFirst := range []string{"dlg_parent", "dlg_child"} {
		t.Run(targetFirst, func(t *testing.T) {
			c, _ := newDelegateControllerTestHarness(t, 2, 1)
			if targetFirst == "dlg_child" {
				seedDelegateControllerRunning(t, c, "dlg_parent", "")
			} else {
				seedDelegateControllerIdle(t, c, "dlg_parent", "")
			}
			seedDelegateControllerIdle(t, c, "dlg_child", "dlg_parent")
			actor := rootDelegateActor("root-session")
			if targetFirst == "dlg_child" {
				lease := delegateLease{delegateID: "dlg_parent", generation: 1}
				actor = delegateActor{lease: &lease}
			}
			if _, _, _, err := c.StopSubtree(actor, targetFirst); err != nil {
				t.Fatalf("first StopSubtree: %v", err)
			}
			other := "dlg_parent"
			if targetFirst == other {
				other = "dlg_child"
			}
			if _, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), other); !errors.Is(err, errDelegateTargetBusy) {
				t.Fatalf("overlapping stop error = %v, want busy", err)
			}
		})
	}
}

func TestDelegateControllerSuccessorWaitsForStopCompletion(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	if _, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target"); err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	if _, err := c.ReserveStart(rootDelegateActor("root-session"), "dlg_target"); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("ReserveStart before completion = %v, want busy", err)
	}
	if _, err := c.Reconcile(emptyDelegateReconcileEvidence(c)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if _, err := c.ReserveStart(rootDelegateActor("root-session"), "dlg_target"); err != nil {
		t.Fatalf("ReserveStart after completion: %v", err)
	}
}

func TestDelegateControllerRestartThenStopUsesNewRequestSequence(t *testing.T) {
	c, path := newControllerWithIdleDelegate(t, "dlg_target")
	first, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("first StopSubtree: %v", err)
	}
	if _, err := c.Reconcile(emptyDelegateReconcileEvidence(c)); err != nil {
		t.Fatalf("first Reconcile: %v", err)
	}
	restarted := restartDelegateDeliveryController(t, c, path)
	second, _, _, err := restarted.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("second StopSubtree: %v", err)
	}
	if second.requestSeq <= first.requestSeq {
		t.Fatalf("restart request seq = %d, want > %d", second.requestSeq, first.requestSeq)
	}
}

func TestDelegateControllerStopRescansCancellationAttentionBeforeCompletion(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	evidence := emptyDelegateReconcileEvidence(c)
	evidence.attention["dlg_target"] = []string{"attention-1"}
	plans, err := c.Reconcile(evidence)
	if err != nil {
		t.Fatalf("Reconcile attention: %v", err)
	}
	if len(plans.attention) != 1 || plans.attention[0].attentionID != "attention-1" {
		t.Fatalf("attention plans = %#v", plans.attention)
	}
	select {
	case <-result.done:
		t.Fatal("stop completed before attention resolution")
	default:
	}
	if _, err := c.ReportAttentionResolved(result.requestSeq, evidence.evidenceVersion, "dlg_target", "attention-1", attentionfold.Discarded, nil); err != nil {
		t.Fatalf("ReportAttentionResolved: %v", err)
	}
	if _, err := c.Reconcile(evidence); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("stale Reconcile error = %v, want busy", err)
	}
	if _, err := c.Reconcile(emptyDelegateReconcileEvidence(c)); err != nil {
		t.Fatalf("fresh Reconcile: %v", err)
	}
	select {
	case <-result.done:
	default:
		t.Fatal("stop remained pending after fresh empty attention fold")
	}
}

func TestDelegateControllerStopPreservesOwnerDeliveryOutsideSubtree(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 2, 1)
	seedDelegateControllerRunning(t, c, "dlg_parent", "")
	seedDelegateControllerIdle(t, c, "dlg_child", "dlg_parent")
	seedDelegateControllerDelivery(t, c, "dlg_child")
	parentRuntime := &Session{}
	c.mu.Lock()
	c.live["dlg_parent"].bindFixtureRuntime(parentRuntime)
	c.mu.Unlock()
	parentLease := delegateLease{delegateID: "dlg_parent", generation: 1}
	if _, _, _, err := c.StopSubtree(delegateActor{lease: &parentLease}, "dlg_child"); err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	plans, err := c.Reconcile(emptyDelegateReconcileEvidence(c))
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(c.durable["dlg_child"].PendingDeliveries) != 1 || len(plans.deliveries) != 1 || plans.deliveries[0].receiver != parentRuntime {
		t.Fatalf("outside-owner delivery = pending:%#v plans:%#v", c.durable["dlg_child"].PendingDeliveries, plans.deliveries)
	}
}

func TestDelegateControllerStopSuppressesCoveredOwnerDelivery(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 2, 1)
	seedDelegateControllerIdle(t, c, "dlg_parent", "")
	seedDelegateControllerIdle(t, c, "dlg_child", "dlg_parent")
	seedDelegateControllerDelivery(t, c, "dlg_child")
	if _, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_parent"); err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	plans, err := c.Reconcile(emptyDelegateReconcileEvidence(c))
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(c.durable["dlg_child"].PendingDeliveries) != 0 || len(plans.deliveries) != 0 {
		t.Fatalf("covered-owner delivery survived = pending:%#v plans:%#v", c.durable["dlg_child"].PendingDeliveries, plans.deliveries)
	}
}

func TestDelegateControllerStopDefersExternalOwnerDeliveryUntilCompletion(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	seedDelegateControllerDelivery(t, c, "dlg_target")
	if _, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target"); err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	if plans := c.ReplayDeliveries(); len(plans) != 0 {
		t.Fatalf("delivery released during stop: %#v", plans)
	}
	plans, err := c.Reconcile(emptyDelegateReconcileEvidence(c))
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(plans.deliveries) != 1 || plans.deliveries[0].deliveryID != "dlg_target/delivery/1" {
		t.Fatalf("post-completion plans = %#v", plans.deliveries)
	}
}

func TestDelegateControllerIdleStopWithPendingDeliveryPersistsAndSuppresses(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	seedDelegateControllerDelivery(t, c, "dlg_target")
	result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	if result.requestSeq == 0 || c.durable["dlg_target"].PendingStopSeq != result.requestSeq || len(c.ReplayDeliveries()) != 0 {
		t.Fatalf("idle stop result=%#v aggregate=%#v", result, c.durable["dlg_target"])
	}
}

func TestDelegateControllerStopRequestAppendFailureDispatchesNothing(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	cancelled := false
	c.live["dlg_target"].binding.cancel = func() { cancelled = true }
	if err := c.store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	_, plan, plans, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err == nil {
		t.Fatal("StopSubtree succeeded after store close")
	}
	if cancelled || len(plan.cancel) != 0 || len(plans.updates) != 0 || c.stop != nil {
		t.Fatalf("failed request dispatched state cancelled=%t plan=%#v plans=%#v stop=%#v", cancelled, plan, plans, c.stop)
	}
}

func TestDelegateControllerStopCompletionAppendFailureKeepsFence(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	if err := c.store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := c.Reconcile(emptyDelegateReconcileEvidence(c)); err == nil {
		t.Fatal("Reconcile completion succeeded after store close")
	}
	select {
	case <-result.done:
		t.Fatal("failed completion closed stop")
	default:
	}
	if _, err := c.ReserveStart(rootDelegateActor("root-session"), "dlg_target"); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("ReserveStart after failed completion = %v, want busy", err)
	}
}

func TestDelegateControllerStopReconcilesRecoveryRequiredInputFailure(t *testing.T) {
	c, path := newControllerWithIdleDelegate(t, "dlg_target")
	started, _ := commitAttachedDelegateControllerStart(t, c, "dlg_target")
	reopened := failStopStartInputRecovery(t, c, path, started.lease)
	t.Cleanup(func() { _ = reopened.Close() })

	result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	if _, err := c.Reconcile(emptyDelegateReconcileEvidence(c)); err != nil {
		t.Fatalf("Reconcile recovery-required input: %v", err)
	}
	if aggregate := c.durable["dlg_target"]; aggregate.CurrentRunOpen || aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeStopped {
		t.Fatalf("aggregate after recovery reconciliation = %#v, want stopped closed run", aggregate)
	}
	if live := c.live["dlg_target"]; live == nil || live.binding != nil || live.recoveryRequired {
		t.Fatalf("live state after recovery reconciliation = %#v, want released binding and latch", live)
	}
	if turns, _ := c.capacityInUse(); turns != 0 {
		t.Fatalf("turn capacity after recovery reconciliation = %d, want zero", turns)
	}
	if _, err := c.Reconcile(emptyDelegateReconcileEvidence(c)); err != nil {
		t.Fatalf("Reconcile stop completion: %v", err)
	}
	select {
	case <-result.done:
	default:
		t.Fatal("stop did not complete after fresh reconciliation evidence")
	}
}

func TestDelegateControllerStopReconcilesRecoveryRequiredSettlementFailure(t *testing.T) {
	c, path := newControllerWithRunningDelegate(t, "dlg_target")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	claim, continueRun, err := c.BeginRunFinalization(lease, delegateSettlementOrdinary, nil)
	if err != nil || continueRun || claim == nil {
		t.Fatalf("BeginRunFinalization = claim:%#v continue:%t err:%v", claim, continueRun, err)
	}
	if err := c.store.Close(); err != nil {
		t.Fatalf("Close store before settlement failure: %v", err)
	}
	if _, err := c.CompleteSettlement(claim, nil); err == nil {
		t.Fatal("CompleteSettlement succeeded after store close")
	}
	if _, err := c.FinishGeneration(lease, delegateFinish{outcome: delegatestore.OutcomeFailed, reason: "settlement persistence failed"}); err == nil {
		t.Fatal("fallback FinishGeneration succeeded after store close")
	}
	reopenStopControllerStore(t, c, path)

	result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), lease.delegateID)
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	c.mu.Lock()
	runtime := c.live[lease.delegateID].binding.Runtime()
	c.mu.Unlock()
	reportFinalizeTailDone(t, c, lease, runtime)
	c.mu.Lock()
	claimRetained := c.hasSettlementClaimLocked(lease)
	c.mu.Unlock()
	if !claimRetained {
		t.Fatal("durable stop released the failed settlement claim before recovery fsync")
	}
	if _, err := c.Reconcile(emptyDelegateReconcileEvidence(c)); err != nil {
		t.Fatalf("Reconcile recovery-required settlement: %v", err)
	}
	if aggregate := c.durable[lease.delegateID]; aggregate.CurrentRunOpen || aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeStopped {
		t.Fatalf("aggregate after recovery reconciliation = %#v, want stopped closed run", aggregate)
	}
	c.mu.Lock()
	claimRetained = c.hasSettlementClaimLocked(lease)
	c.mu.Unlock()
	if claimRetained {
		t.Fatal("successful recovery retained the settlement claim")
	}
	if _, err := c.Reconcile(emptyDelegateReconcileEvidence(c)); err != nil {
		t.Fatalf("Reconcile stop completion: %v", err)
	}
	select {
	case <-result.done:
	default:
		t.Fatal("stop did not complete after settlement recovery")
	}
}

func TestDelegateControllerRecoveryStabilizationWaitsForAdmittedSteer(t *testing.T) {
	c, runtime := newControllerWithSteerRuntime(t)
	lease := delegateLease{delegateID: "dlg_target", generation: 1}

	steeringClaim, err := c.BeginSteerPersistence(rootDelegateActor("root-session"), lease.delegateID)
	if err != nil {
		t.Fatalf("BeginSteerPersistence: %v", err)
	}
	finalizationClaim, continueRun, err := c.BeginRunFinalization(lease, delegateSettlementTerminal, nil)
	if err != nil || continueRun || finalizationClaim == nil {
		t.Fatalf("BeginRunFinalization = claim:%#v continue:%t err:%v", finalizationClaim, continueRun, err)
	}
	c.mu.Lock()
	c.live[lease.delegateID].attentionIDs = []string{"attention-recovery"}
	c.mu.Unlock()
	if err := c.RequireFinalizationRecovery(finalizationClaim); err != nil {
		t.Fatalf("RequireFinalizationRecovery: %v", err)
	}
	reportFinalizeTailDone(t, c, lease, runtime)
	if _, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), lease.delegateID); err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}

	plans, err := c.Reconcile(emptyDelegateReconcileEvidence(c))
	if err != nil {
		t.Fatalf("Reconcile with admitted steer: %v", err)
	}
	if len(plans.attention) != 0 {
		t.Fatalf("recovery produced stabilization before admitted steer drained: %#v", plans.attention)
	}
	if err := c.AbortSteerPersistence(steeringClaim); err != nil {
		t.Fatalf("AbortSteerPersistence: %v", err)
	}
	plans, err = c.Reconcile(emptyDelegateReconcileEvidence(c))
	if err != nil {
		t.Fatalf("Reconcile after steer drain: %v", err)
	}
	if len(plans.attention) != 1 || !plans.attention[0].stabilize || plans.attention[0].attentionID != "attention-recovery" {
		t.Fatalf("recovery stabilization plans = %#v, want exact attention after steer drain", plans.attention)
	}
}

func TestDelegateControllerRecoveryStopAppendFailureReturnsAndRetries(t *testing.T) {
	c, path := newControllerWithIdleDelegate(t, "dlg_target")
	started, _ := commitAttachedDelegateControllerStart(t, c, "dlg_target")
	reopened := failStopStartInputRecovery(t, c, path, started.lease)
	result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), started.lease.delegateID)
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatalf("Close store before recovery append: %v", err)
	}

	if _, err := c.Reconcile(emptyDelegateReconcileEvidence(c)); err == nil {
		t.Fatal("Reconcile recovery append succeeded after store close")
	}
	select {
	case <-result.done:
		t.Fatal("failed recovery append completed stop")
	default:
	}
	if live := c.live[started.lease.delegateID]; live == nil || live.binding == nil || !live.recoveryRequired {
		t.Fatalf("failed recovery append released exact state: %#v", live)
	}
	if turns, _ := c.capacityInUse(); turns != 1 {
		t.Fatalf("turn capacity after failed recovery append = %d, want one", turns)
	}

	reopenStopControllerStore(t, c, path)
	if _, err := c.Reconcile(emptyDelegateReconcileEvidence(c)); err != nil {
		t.Fatalf("retry recovery append: %v", err)
	}
	if _, err := c.Reconcile(emptyDelegateReconcileEvidence(c)); err != nil {
		t.Fatalf("retry stop completion: %v", err)
	}
	select {
	case <-result.done:
	default:
		t.Fatal("same stop did not complete after recovery append retry")
	}
}

// A steer whose transcript fsync landed under a covering stop is recorded as an
// admission that carries across the generation being released. The successor's
// first model claim binds it, clears it from pendingSteers, and returns its
// text exactly once. The two orderings are the two legal interleavings of the
// steer's completion and the stop's FinishGeneration.
func TestDelegateControllerStopFencedSteerReachesSuccessorWhenCompletedAfterFinish(t *testing.T) {
	assertStopFencedSteerReachesSuccessor(t, false)
}

// completedBeforeFinish: releaseGenerationLocked drops the generation's own
// admissions, and only the carry marking keeps this one.
func TestDelegateControllerStopFencedSteerReachesSuccessorWhenCompletedBeforeFinish(t *testing.T) {
	assertStopFencedSteerReachesSuccessor(t, true)
}

func assertStopFencedSteerReachesSuccessor(t *testing.T, completedBeforeFinish bool) {
	t.Helper()
	const text = "stop-fenced steer"
	c, _ := newControllerWithSteerRuntime(t)
	lease := delegateLease{delegateID: "dlg_target", generation: 1}

	steeringClaim, err := c.BeginSteerPersistence(rootDelegateActor("root-session"), lease.delegateID)
	if err != nil {
		t.Fatalf("BeginSteerPersistence: %v", err)
	}
	steeringEntry, err := steeringClaim.runtime.appendDelegateSteeringDurably(text, steeringClaim.entryID)
	if err != nil {
		t.Fatalf("append steering: %v", err)
	}

	result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), lease.delegateID)
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	complete := func() {
		t.Helper()
		if _, err := c.CompleteSteerPersistence(steeringClaim, steeringEntry); err != nil {
			t.Fatalf("CompleteSteerPersistence for fsynced pre-stop steer: %v", err)
		}
	}
	finish := func() {
		t.Helper()
		if _, err := c.FinishGeneration(lease, delegateFinish{}); err != nil {
			t.Fatalf("FinishGeneration: %v", err)
		}
		reportFinalizeTailDone(t, c, lease, steeringClaim.runtime)
	}
	if completedBeforeFinish {
		complete()
		finish()
	} else {
		finish()
		complete()
	}
	c.mu.Lock()
	carried := append([]delegateSteeringAdmission(nil), c.live[lease.delegateID].pendingSteers...)
	c.mu.Unlock()
	if len(carried) != 1 || carried[0].entryID != steeringClaim.entryID || !carried[0].carriesAcrossGeneration {
		t.Fatalf("pending admissions after the stop released the generation = %#v, want the carried steer %s", carried, steeringClaim.entryID)
	}
	if _, err := c.Reconcile(emptyDelegateReconcileEvidence(c)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	<-result.done

	successor := startDelegateSuccessorGeneration(t, c, lease.delegateID, steeringClaim.runtime)
	history, err := completeDelegateModelRequest(c, successor)
	if err != nil {
		t.Fatalf("successor model request: %v", err)
	}
	seen := 0
	for _, message := range history {
		if strings.Contains(message.Text(), text) {
			seen++
		}
	}
	if seen != 1 {
		t.Fatalf("successor history carries the stop-fenced steer %d times, want once", seen)
	}
	c.mu.Lock()
	remaining := c.live[lease.delegateID].pendingSteers
	c.mu.Unlock()
	if len(remaining) != 0 {
		t.Fatalf("pending admissions after the successor bound the steer = %#v", remaining)
	}
}

// startDelegateSuccessorGeneration drives a fresh generation for delegateID onto
// runtime and returns its lease.
func startDelegateSuccessorGeneration(t *testing.T, c *delegateTreeController, delegateID string, runtime *Session) delegateLease {
	t.Helper()
	reservation, err := c.ReserveStart(rootDelegateActor("root-session"), delegateID)
	if err != nil {
		t.Fatalf("ReserveStart successor: %v", err)
	}
	started, err := c.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart successor: %v", err)
	}
	if err := c.AttachRuntime(started.lease, runtime); err != nil {
		t.Fatalf("AttachRuntime successor: %v", err)
	}
	inputClaim, err := c.BeginStartInput(started.lease)
	if err != nil {
		t.Fatalf("BeginStartInput successor: %v", err)
	}
	if _, err := c.CompleteStartInput(inputClaim, true, delegateFinish{}); err != nil {
		t.Fatalf("CompleteStartInput successor: %v", err)
	}
	return started.lease
}

// ---------------------------------------------------------------------------
// stopReceiptIntersectsMembersLocked
// ---------------------------------------------------------------------------

func TestStopReceiptIntersectsMembersLockedNil(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	if c.stopReceiptIntersectsMembersLocked(nil, map[string]struct{}{"dlg_1": {}}) {
		t.Fatalf("expected false for nil receipt")
	}
}

func TestStopReceiptIntersectsMembersLockedSourceCovered(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	receipt := &delegateWatchReceipt{sourceDelegateID: "dlg_1"}
	if !c.stopReceiptIntersectsMembersLocked(receipt, map[string]struct{}{"dlg_1": {}}) {
		t.Fatalf("expected true for source covered")
	}
}

func TestStopReceiptIntersectsMembersLockedReceiverCovered(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	receipt := &delegateWatchReceipt{receiverDelegateID: "dlg_2"}
	if !c.stopReceiptIntersectsMembersLocked(receipt, map[string]struct{}{"dlg_2": {}}) {
		t.Fatalf("expected true for receiver covered")
	}
}

func TestStopReceiptIntersectsMembersLockedNeitherCovered(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	receipt := &delegateWatchReceipt{sourceDelegateID: "dlg_1", receiverDelegateID: "dlg_2"}
	if c.stopReceiptIntersectsMembersLocked(receipt, map[string]struct{}{"dlg_3": {}}) {
		t.Fatalf("expected false for neither covered")
	}
}

// ---------------------------------------------------------------------------
// classifyDelegateStopAdmission
// ---------------------------------------------------------------------------

func TestClassifyDelegateStopAdmissionAlreadyIdle(t *testing.T) {
	t.Parallel()
	state := delegatestore.State{
		"dlg_1": &delegatestore.Aggregate{CurrentRunOpen: false},
	}
	members := map[string]struct{}{"dlg_1": {}}
	lifecycle, outcome := classifyDelegateStopAdmission(state, "dlg_1", members)
	if lifecycle != delegateLifecycleIdle {
		t.Fatalf("expected idle lifecycle, got %v", lifecycle)
	}
	if outcome != "already_idle" {
		t.Fatalf("expected 'already_idle', got %q", outcome)
	}
}

func TestClassifyDelegateStopAdmissionCancelledByRequest(t *testing.T) {
	t.Parallel()
	state := delegatestore.State{
		"dlg_1": &delegatestore.Aggregate{CurrentRunOpen: true},
	}
	members := map[string]struct{}{"dlg_1": {}}
	lifecycle, outcome := classifyDelegateStopAdmission(state, "dlg_1", members)
	if lifecycle != delegateLifecycleRunning {
		t.Fatalf("expected running lifecycle, got %v", lifecycle)
	}
	if outcome != "cancelled_by_request" {
		t.Fatalf("expected 'cancelled_by_request', got %q", outcome)
	}
}

func TestClassifyDelegateStopAdmissionTargetRunningMemberIdle(t *testing.T) {
	t.Parallel()
	state := delegatestore.State{
		"dlg_1": &delegatestore.Aggregate{CurrentRunOpen: true},
		"dlg_2": &delegatestore.Aggregate{CurrentRunOpen: false},
	}
	members := map[string]struct{}{"dlg_1": {}, "dlg_2": {}}
	lifecycle, outcome := classifyDelegateStopAdmission(state, "dlg_1", members)
	if lifecycle != delegateLifecycleRunning {
		t.Fatalf("expected running lifecycle (target is running), got %v", lifecycle)
	}
	if outcome != "cancelled_by_request" {
		t.Fatalf("expected 'cancelled_by_request' (target running), got %q", outcome)
	}
}

func TestClassifyDelegateStopAdmissionNilTarget(t *testing.T) {
	t.Parallel()
	state := delegatestore.State{}
	members := map[string]struct{}{"dlg_1": {}}
	lifecycle, outcome := classifyDelegateStopAdmission(state, "dlg_missing", members)
	if lifecycle != delegateLifecycleIdle {
		t.Fatalf("expected idle for nil target, got %v", lifecycle)
	}
	if outcome != "already_idle" {
		t.Fatalf("expected 'already_idle' for nil target, got %q", outcome)
	}
}

// ---------------------------------------------------------------------------
// stopCoversLocked
// ---------------------------------------------------------------------------

func TestStopCoversLockedNoStop(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	if c.stopCoversLocked("dlg_1") {
		t.Fatalf("expected false with no stop")
	}
}

func TestStopCoversLockedCovered(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		stop: &delegateStopState{members: map[string]struct{}{"dlg_1": {}}},
	}
	if !c.stopCoversLocked("dlg_1") {
		t.Fatalf("expected true for covered delegate")
	}
}

func TestStopCoversLockedNotCovered(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		stop: &delegateStopState{members: map[string]struct{}{"dlg_2": {}}},
	}
	if c.stopCoversLocked("dlg_1") {
		t.Fatalf("expected false for not covered")
	}
}

// ---------------------------------------------------------------------------
// deliveryIntersectsMembersLocked
// ---------------------------------------------------------------------------

func TestDeliveryIntersectsMembersLockedNil(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	if c.deliveryIntersectsMembersLocked(nil, map[string]struct{}{"dlg_1": {}}) {
		t.Fatalf("expected false for nil receipt")
	}
}

func TestDeliveryIntersectsMembersLockedSenderCovered(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	receipt := &delegateDeliveryAdmission{delegateID: "dlg_1"}
	if !c.deliveryIntersectsMembersLocked(receipt, map[string]struct{}{"dlg_1": {}}) {
		t.Fatalf("expected true for sender covered")
	}
}

func TestDeliveryIntersectsMembersLockedOwnerCovered(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	receipt := &delegateDeliveryAdmission{ownerID: "dlg_2"}
	if !c.deliveryIntersectsMembersLocked(receipt, map[string]struct{}{"dlg_2": {}}) {
		t.Fatalf("expected true for owner covered")
	}
}

func TestDeliveryIntersectsMembersLockedNeither(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	receipt := &delegateDeliveryAdmission{delegateID: "dlg_1", ownerID: "dlg_2"}
	if c.deliveryIntersectsMembersLocked(receipt, map[string]struct{}{"dlg_3": {}}) {
		t.Fatalf("expected false for neither covered")
	}
}

// ---------------------------------------------------------------------------
// signalStopProgressLocked
// ---------------------------------------------------------------------------

func TestSignalStopProgressLockedNoStop(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	c.signalStopProgressLocked() // should be a no-op
}

func TestSignalStopProgressLocked(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		stop: &delegateStopState{progress: make(chan struct{}, 1)},
	}
	c.signalStopProgressLocked()
	select {
	case <-c.stop.progress:
		// good
	default:
		t.Fatalf("expected signal to be sent")
	}
}

func TestSignalStopProgressLockedFull(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		stop: &delegateStopState{progress: make(chan struct{}, 1)},
	}
	c.stop.progress <- struct{}{} // fill the channel
	c.signalStopProgressLocked()  // should not block
}

// ---------------------------------------------------------------------------
// delegateStopDone
// ---------------------------------------------------------------------------

func TestDelegateStopDoneNil(t *testing.T) {
	t.Parallel()
	if !delegateStopDone(nil) {
		t.Fatalf("expected true for nil stop")
	}
}

func TestDelegateStopDoneDone(t *testing.T) {
	t.Parallel()
	stop := &delegateStopState{done: make(chan struct{})}
	close(stop.done)
	if !delegateStopDone(stop) {
		t.Fatalf("expected true for done stop")
	}
}

func TestDelegateStopDoneNotDone(t *testing.T) {
	t.Parallel()
	stop := &delegateStopState{done: make(chan struct{})}
	if delegateStopDone(stop) {
		t.Fatalf("expected false for not-done stop")
	}
}

// ---------------------------------------------------------------------------
// stopResultLocked
// ---------------------------------------------------------------------------

func TestStopResultLocked(t *testing.T) {
	t.Parallel()
	stop := &delegateStopState{
		targetID:          "dlg_1",
		previousLifecycle: delegateLifecycleRunning,
		outcome:           "cancelled_by_request",
		requestSeq:        5,
		done:              make(chan struct{}),
	}
	c := &delegateTreeController{}
	result := c.stopResultLocked(stop)
	if result.id != "dlg_1" {
		t.Fatalf("id = %q", result.id)
	}
	if result.previousLifecycle != delegateLifecycleRunning {
		t.Fatalf("previousLifecycle = %v", result.previousLifecycle)
	}
	if result.lifecycle != delegateLifecycleIdle {
		t.Fatalf("lifecycle = %v", result.lifecycle)
	}
	if result.outcome != "cancelled_by_request" {
		t.Fatalf("outcome = %q", result.outcome)
	}
	if result.requestSeq != 5 {
		t.Fatalf("requestSeq = %d", result.requestSeq)
	}
}

// ---------------------------------------------------------------------------
// executeDelegateCancelPlan
// ---------------------------------------------------------------------------

func TestExecuteDelegateCancelPlanEmpty(t *testing.T) {
	t.Parallel()
	executeDelegateCancelPlan(delegateCancelPlan{}) // should be a no-op
}

func TestExecuteDelegateCancelPlanWithCancel(t *testing.T) {
	t.Parallel()
	cancelled := false
	plan := delegateCancelPlan{
		cancel: []context.CancelFunc{func() { cancelled = true }},
	}
	executeDelegateCancelPlan(plan)
	if !cancelled {
		t.Fatalf("expected cancel to be called")
	}
}

func TestExecuteDelegateCancelPlanNilCancel(t *testing.T) {
	t.Parallel()
	plan := delegateCancelPlan{
		cancel: []context.CancelFunc{nil},
	}
	executeDelegateCancelPlan(plan) // should not panic
}

// ---------------------------------------------------------------------------
// waitForDelegateStopProgress
// ---------------------------------------------------------------------------

func TestWaitForDelegateStopProgressDone(t *testing.T) {
	t.Parallel()
	stop := &delegateStopState{done: make(chan struct{}), progress: make(chan struct{}, 1)}
	close(stop.done)
	if err := waitForDelegateStopProgress(context.Background(), stop); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestWaitForDelegateStopProgressProgress(t *testing.T) {
	t.Parallel()
	stop := &delegateStopState{done: make(chan struct{}), progress: make(chan struct{}, 1)}
	stop.progress <- struct{}{}
	if err := waitForDelegateStopProgress(context.Background(), stop); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// Releasing a runtime claim untracks it from an in-flight stop and wakes the
// stop drain; releasing a claim the stop never tracked leaves the drain parked.
func TestClaimReleaseUntracksFromStopAndSignals(t *testing.T) {
	t.Parallel()
	const token = uint64(7)
	cases := []struct {
		name    string
		seed    func(*delegateTreeController)
		release func(*delegateTreeController, uint64)
		tracked func(*delegateStopState) bool
	}{
		{
			name:    "steering",
			seed:    func(c *delegateTreeController) { c.stop.steeringClaims[token] = struct{}{} },
			release: (*delegateTreeController).releaseSteeringClaimLocked,
			tracked: func(s *delegateStopState) bool { _, ok := s.steeringClaims[token]; return ok },
		},
		{
			name:    "model",
			seed:    func(c *delegateTreeController) { c.stop.modelClaims[token] = struct{}{} },
			release: (*delegateTreeController).releaseModelClaimLocked,
			tracked: func(s *delegateStopState) bool { _, ok := s.modelClaims[token]; return ok },
		},
		{
			name:    "settlement",
			seed:    func(c *delegateTreeController) { c.stop.settlementClaims[token] = struct{}{} },
			release: (*delegateTreeController).releaseSettlementClaimLocked,
			tracked: func(s *delegateStopState) bool { _, ok := s.settlementClaims[token]; return ok },
		},
	}
	newController := func() *delegateTreeController {
		return &delegateTreeController{
			steeringClaims:   map[uint64]*delegateSteeringClaim{},
			modelClaims:      map[uint64]*delegateModelRequestClaim{},
			settlementClaims: map[uint64]*delegateSettlementClaim{},
			stop: &delegateStopState{
				steeringClaims:   map[uint64]struct{}{},
				modelClaims:      map[uint64]struct{}{},
				settlementClaims: map[uint64]struct{}{},
				progress:         make(chan struct{}, 1),
			},
		}
	}
	for _, tc := range cases {
		t.Run(tc.name+"/tracked", func(t *testing.T) {
			t.Parallel()
			c := newController()
			tc.seed(c)
			tc.release(c, token)
			if tc.tracked(c.stop) {
				t.Fatal("claim still tracked by the stop after release")
			}
			select {
			case <-c.stop.progress:
			default:
				t.Fatal("release did not wake the stop drain")
			}
		})
		t.Run(tc.name+"/untracked", func(t *testing.T) {
			t.Parallel()
			c := newController()
			tc.release(c, token)
			select {
			case <-c.stop.progress:
				t.Fatal("release of an untracked claim woke the stop drain")
			default:
			}
		})
		t.Run(tc.name+"/no stop", func(t *testing.T) {
			t.Parallel()
			c := newController()
			c.stop = nil
			tc.release(c, token)
		})
	}
}

func TestUntrackStopLockedEachStopMap(t *testing.T) {
	t.Parallel()
	lease := delegateLease{delegateID: "dlg_1", generation: 1}
	work := delegateWorkToken{}
	delivery := delegateDeliveryToken{}
	newController := func() *delegateTreeController {
		return &delegateTreeController{stop: &delegateStopState{
			active:      map[delegateLease]struct{}{lease: {}},
			starts:      map[uint64]struct{}{1: {}},
			work:        map[delegateWorkToken]string{work: "job"},
			deliveries:  map[delegateDeliveryToken]struct{}{delivery: {}},
			quietClaims: map[uint64]struct{}{1: {}},
			progress:    make(chan struct{}, 1),
		}}
	}
	woke := func(c *delegateTreeController) bool {
		select {
		case <-c.stop.progress:
			return true
		default:
			return false
		}
	}
	t.Run("active", func(t *testing.T) {
		c := newController()
		untrackStopLocked(c, func(s *delegateStopState) map[delegateLease]struct{} { return s.active }, lease)
		if len(c.stop.active) != 0 || !woke(c) {
			t.Fatal("active lease not untracked and signalled")
		}
	})
	t.Run("starts", func(t *testing.T) {
		c := newController()
		untrackStopLocked(c, func(s *delegateStopState) map[uint64]struct{} { return s.starts }, 1)
		if len(c.stop.starts) != 0 || !woke(c) {
			t.Fatal("start not untracked and signalled")
		}
	})
	t.Run("work", func(t *testing.T) {
		c := newController()
		untrackStopLocked(c, func(s *delegateStopState) map[delegateWorkToken]string { return s.work }, work)
		if len(c.stop.work) != 0 || !woke(c) {
			t.Fatal("work not untracked and signalled")
		}
	})
	t.Run("deliveries", func(t *testing.T) {
		c := newController()
		untrackStopLocked(c, func(s *delegateStopState) map[delegateDeliveryToken]struct{} { return s.deliveries }, delivery)
		if len(c.stop.deliveries) != 0 || !woke(c) {
			t.Fatal("delivery not untracked and signalled")
		}
	})
	t.Run("quiet claims", func(t *testing.T) {
		c := newController()
		untrackStopLocked(c, func(s *delegateStopState) map[uint64]struct{} { return s.quietClaims }, 1)
		if len(c.stop.quietClaims) != 0 || !woke(c) {
			t.Fatal("quiet claim not untracked and signalled")
		}
	})
	t.Run("untracked key does not signal", func(t *testing.T) {
		c := newController()
		untrackStopLocked(c, func(s *delegateStopState) map[uint64]struct{} { return s.starts }, 99)
		if len(c.stop.starts) != 1 || woke(c) {
			t.Fatal("untracked key changed the stop")
		}
	})
	t.Run("no stop in flight", func(t *testing.T) {
		untrackStopLocked(&delegateTreeController{}, func(s *delegateStopState) map[uint64]struct{} { return s.starts }, 1)
	})
}

func TestDelegateControllerCloseDrainProgressCoversBothWaitOrders(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*testing.T) (*delegateTreeController, *delegateStopState, func(), func())
	}{
		{
			name: "generation finish",
			setup: func(t *testing.T) (*delegateTreeController, *delegateStopState, func(), func()) {
				c, _ := newDelegateControllerTestHarness(t, 2, 1)
				seedDelegateControllerIdle(t, c, "dlg_target", "")
				seedDelegateControllerRunning(t, c, "dlg_first", "dlg_target")
				seedDelegateControllerRunning(t, c, "dlg_second", "dlg_target")
				result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
				if err != nil {
					t.Fatalf("StopSubtree: %v", err)
				}
				finish := func(id string) func() {
					return func() {
						_, err := c.FinishGeneration(delegateLease{delegateID: id, generation: 1}, delegateFinish{
							outcome:     delegatestore.OutcomeCompleted,
							disposition: delegatestore.DispositionCompletedNoAction,
						})
						if err != nil {
							t.Fatalf("FinishGeneration(%s): %v", id, err)
						}
					}
				}
				stop := c.stopForResult(result)
				return c, stop, finish("dlg_first"), finish("dlg_second")
			},
		},
		{
			name: "start release",
			setup: func(t *testing.T) (*delegateTreeController, *delegateStopState, func(), func()) {
				c, _ := newDelegateControllerTestHarness(t, 3, 1)
				seedDelegateControllerRunning(t, c, "dlg_target", "")
				seedDelegateControllerIdle(t, c, "dlg_first", "dlg_target")
				seedDelegateControllerIdle(t, c, "dlg_second", "dlg_target")
				lease := delegateLease{delegateID: "dlg_target", generation: 1}
				actor := delegateActor{lease: &lease}
				first, err := c.ReserveStart(actor, "dlg_first")
				if err != nil {
					t.Fatalf("ReserveStart(first): %v", err)
				}
				second, err := c.ReserveStart(actor, "dlg_second")
				if err != nil {
					t.Fatalf("ReserveStart(second): %v", err)
				}
				if _, err := c.FinishGeneration(lease, delegateFinish{
					outcome: delegatestore.OutcomeFailed,
					reason:  "test parent setup",
				}); err != nil {
					t.Fatalf("FinishGeneration(parent): %v", err)
				}
				result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
				if err != nil {
					t.Fatalf("StopSubtree: %v", err)
				}
				abort := func(reservation *delegateStartReservation) func() {
					return func() {
						if err := c.AbortStart(reservation); err != nil {
							t.Fatalf("AbortStart: %v", err)
						}
					}
				}
				stop := c.stopForResult(result)
				return c, stop, abort(first), abort(second)
			},
		},
		{
			name: "shell finish",
			setup: func(t *testing.T) (*delegateTreeController, *delegateStopState, func(), func()) {
				c, _ := newControllerWithRunningDelegate(t, "dlg_target")
				lease := delegateLease{delegateID: "dlg_target", generation: 1}
				first, err := c.BeginShellWork(lease)
				if err != nil {
					t.Fatalf("BeginShellWork(first): %v", err)
				}
				second, err := c.BeginShellWork(lease)
				if err != nil {
					t.Fatalf("BeginShellWork(second): %v", err)
				}
				if cancelNow, err := c.CommitShellWork(first, "job-first", func() {}); err != nil || cancelNow {
					t.Fatalf("CommitShellWork(first) = cancel:%t err:%v", cancelNow, err)
				}
				if cancelNow, err := c.CommitShellWork(second, "job-second", func() {}); err != nil || cancelNow {
					t.Fatalf("CommitShellWork(second) = cancel:%t err:%v", cancelNow, err)
				}
				if _, err := c.FinishGeneration(lease, delegateFinish{
					outcome: delegatestore.OutcomeFailed,
					reason:  "test parent setup",
				}); err != nil {
					t.Fatalf("FinishGeneration(parent): %v", err)
				}
				result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
				if err != nil {
					t.Fatalf("StopSubtree: %v", err)
				}
				finish := func(token delegateWorkToken, jobID string) func() {
					return func() {
						if _, err := c.ReportShellFinished(token, jobID); err != nil {
							t.Fatalf("ReportShellFinished(%s): %v", jobID, err)
						}
					}
				}
				stop := c.stopForResult(result)
				return c, stop, finish(first, "job-first"), finish(second, "job-second")
			},
		},
		{
			name: "delivery completion",
			setup: func(t *testing.T) (*delegateTreeController, *delegateStopState, func(), func()) {
				c, _ := newControllerWithIdleDelegate(t, "dlg_target")
				seedDelegateControllerIdle(t, c, "dlg_first", "dlg_target")
				seedDelegateControllerIdle(t, c, "dlg_second", "dlg_target")
				c.mu.Lock()
				c.live["dlg_target"] = &delegateLiveState{runtime: &Session{}}
				c.mu.Unlock()
				seedDelegateControllerDelivery(t, c, "dlg_first")
				seedDelegateControllerDelivery(t, c, "dlg_second")
				plans := c.ReplayDeliveries()
				if len(plans) != 2 {
					t.Fatalf("ReplayDeliveries count = %d, want 2", len(plans))
				}
				first, admitted, err := c.BeginDelivery(plans[0])
				if err != nil || !admitted {
					t.Fatalf("BeginDelivery(first) = admitted:%t err:%v", admitted, err)
				}
				second, admitted, err := c.BeginDelivery(plans[1])
				if err != nil || !admitted {
					t.Fatalf("BeginDelivery(second) = admitted:%t err:%v", admitted, err)
				}
				result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
				if err != nil {
					t.Fatalf("StopSubtree: %v", err)
				}
				complete := func(token delegateDeliveryToken) func() {
					return func() {
						if _, err := c.CompleteDelivery(token, false); err != nil {
							t.Fatalf("CompleteDelivery: %v", err)
						}
					}
				}
				stop := c.stopForResult(result)
				return c, stop, complete(first), complete(second)
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			c, stop, mutateBeforeWait, mutateAfterWait := test.setup(t)
			mutateBeforeWait()
			ctx := newDelegateStopWaitBarrierContext()
			result := make(chan error, 1)
			go func() { result <- c.drainStopForClose(ctx, stop) }()
			<-ctx.entered
			mutateAfterWait()
			ctx.cancel()
			if err := <-result; err != nil {
				t.Fatalf("drainStopForClose after exact progress = %v", err)
			}
			select {
			case <-stop.done:
			default:
				t.Fatal("stop did not complete after both exact drain orders")
			}
		})
	}
}

// An admitted attention start whose drive never commits or aborts must not
// spend the whole close cascade budget before the stop is even admitted. The
// pre-admission wait takes the stop-join half, leaving the bounded joins and
// teardown that follow the stop a budget of their own (issue #5957).
func TestDelegateCloseStopAdmissionWaitUsesStopJoinBudget(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 2, 1)
	const targetID = "dlg_close_admission"
	seedDelegateControllerIdle(t, c, targetID, "")

	blocker := make(chan struct{})
	c.mu.Lock()
	c.reservations[1] = &delegateStartRecord{
		token:      1,
		delegateID: targetID,
		trigger:    delegatestore.TriggerAttention,
		done:       blocker,
	}
	c.mu.Unlock()
	defer close(blocker)

	// Mint the cascade context the way Session.Close does, rather than
	// hand-building its private budget value, so the test follows the
	// production mint if that changes.
	shortenCloseCascadeBudget(t, time.Second)
	cascade, cancel := ensureCloseBudget(context.Background())
	defer cancel()
	cascadeDeadline, ok := cascade.Deadline()
	if !ok {
		t.Fatal("ensureCloseBudget minted no deadline: the cascade budget is gone")
	}

	type observation struct {
		stopDeadline    time.Time
		cascadeDeadline time.Time
		budget          time.Duration
	}
	observed := make(chan observation, 1)
	previous := ObserveCloseStopJoinBudget
	ObserveCloseStopJoinBudget = func(stopDeadline, cascadeDeadline time.Time, budget time.Duration) {
		select {
		case observed <- observation{stopDeadline: stopDeadline, cascadeDeadline: cascadeDeadline, budget: budget}:
		default:
		}
	}
	t.Cleanup(func() { ObserveCloseStopJoinBudget = previous })

	_, _, _, err := c.stopSubtreeForClose(cascade, targetID)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("close stop admission wait = %v, want the stop-join deadline", err)
	}
	select {
	case got := <-observed:
		budget := laneClosePassBudget()
		if got.budget != budget {
			t.Fatalf("observed cascade budget = %v, want %v", got.budget, budget)
		}
		if got.cascadeDeadline != cascadeDeadline {
			t.Fatalf("observed cascade deadline = %v, want the minted %v", got.cascadeDeadline, cascadeDeadline)
		}
		// As in TestCloseStopJoin_HopelessStopLeavesHalfBudget, the two
		// deadlines are minted back to back; 250ms absorbs scheduling skew
		// while still rejecting a full-budget wait (which would reserve 0).
		want := budget / 2
		reserved := got.cascadeDeadline.Sub(got.stopDeadline)
		if delta := reserved - want; delta < -250*time.Millisecond || delta > 250*time.Millisecond {
			t.Fatalf("stop admission reserves %s of a %s cascade budget; want %s within 250ms", reserved, budget, want)
		}
	default:
		t.Fatal("close stop admission waited on the full cascade context")
	}
}

func TestDelegateControllerCloseRetriesFailedStopDriver(t *testing.T) {
	c, path := newControllerWithIdleDelegate(t, "dlg_target")
	started, _ := commitAttachedDelegateControllerStart(t, c, "dlg_target")
	reopened := failStopStartInputRecovery(t, c, path, started.lease)
	result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), started.lease.delegateID)
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	stop := c.stopForResult(result)
	if err := reopened.Close(); err != nil {
		t.Fatalf("Close store before driver recovery append: %v", err)
	}
	driver := &delegateStopDriver{done: make(chan struct{}), err: errors.New("recovery append failed")}
	close(driver.done)
	c.mu.Lock()
	stop.driver = driver
	c.stopDriver = driver
	c.mu.Unlock()
	reopenStopControllerStore(t, c, path)

	if err := c.joinOrDrainStopForClose(context.Background(), stop); err != nil {
		t.Fatalf("joinOrDrainStopForClose did not retry failed driver: %v", err)
	}
	select {
	case <-result.done:
	default:
		t.Fatal("close retry did not complete the same pending stop")
	}
	if joined, err := c.joinStopReconcileDriver(context.Background()); !joined || err != nil {
		t.Fatalf("recovered driver remained a failed close result: joined=%t err=%v", joined, err)
	}
}

func TestDelegateControllerResumabilityAppendFailureMutatesNothing(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	before := cloneDelegateControllerState(t, c.durable)
	if err := c.store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	plans, err := c.CloseResumability(rootDelegateActor("root-session"), "dlg_target", "retired")
	if err == nil {
		t.Fatal("CloseResumability succeeded after store close")
	}
	if len(plans.updates) != 0 || !reflect.DeepEqual(c.durable, before) {
		t.Fatalf("failed resumability closure mutated state plans=%#v durable=%#v", plans, c.durable)
	}
}

func TestDelegateControllerRootCloseJoinsPendingStopWithoutSecondIdentity(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	if err := c.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-result.done:
	default:
		t.Fatal("Close did not join pending stop")
	}
	events, err := c.store.Load()
	if err == nil {
		t.Fatal("Load after Close succeeded, want closed store")
	}
	_ = events
	raw := readDelegateControllerFile(t, filepath.Join(c.stateDir, "delegate-events.jsonl"))
	if got := bytes.Count(raw, []byte(`"delegate_subtree_stop_requested"`)); got != 1 {
		t.Fatalf("stop request count = %d, want 1\n%s", got, raw)
	}
}

// TestDelegateControllerCloseWakesParkedStopReconcileDriver pins #1538: the
// process-only stop reconcile driver that StopSubtreeAndDrive launches must be
// woken when the controller closes, even when the bounded close join cannot
// wait for a stop that never completes. Before the fix the driver drained on
// context.Background() and nothing signalled it when closing was set, so a stop
// parked on delegate progress stayed parked for the life of the process once the
// store was closed.
func TestDelegateControllerCloseWakesParkedStopReconcileDriver(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	c.rootRuntime = &Session{delegateController: c}
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	// An attached, active generation keeps stop.active non-empty, so Reconcile
	// can never complete the stop and the driver parks on stop progress.
	commitAttachedDelegateControllerStart(t, c, "dlg_target")
	// Await the driver's own park signal rather than a wall-clock guess: a
	// driver that never parked would let the assertion below pass vacuously.
	savedWait := observeDelegateStopWait.Load()
	parked := make(chan struct{})
	var parkedOnce sync.Once
	hook := func() { parkedOnce.Do(func() { close(parked) }) }
	observeDelegateStopWait.Store(&hook)
	t.Cleanup(func() { observeDelegateStopWait.Store(savedWait) })
	_, cancelPlan, _, err := c.StopSubtreeAndDrive(context.Background(), rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("StopSubtreeAndDrive: %v", err)
	}
	executeDelegateCancelPlan(cancelPlan)

	c.mu.Lock()
	driver := c.stopDriver
	c.mu.Unlock()
	if driver == nil {
		t.Fatal("StopSubtreeAndDrive started no reconcile driver")
	}
	select {
	case <-parked:
	case <-time.After(5 * time.Second):
		t.Fatal("stop reconcile driver never parked on stop progress")
	}

	// An already-expired close budget is the production shape where the bounded
	// join cannot wait for the pending stop: close gives up on the join and, once
	// the store is closed, no further progress can ever arrive for the driver.
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if err := c.closeRuntimeTree(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("closeRuntimeTree error = %v, want the bounded join's context.DeadlineExceeded", err)
	}

	select {
	case <-driver.done:
	case <-time.After(5 * time.Second):
		t.Fatal("stop reconcile driver was orphaned by close: driver.done never closed")
	}
}

// TestDelegateStopDrainObservesCancellationAtBusyBoundaries pins the abandon
// coverage of the driver drain's non-waiting branches: when a stop can never
// reconcile -- the requirements have gone stale, or Reconcile rejects the
// evidence as busy every pass -- an abandoned driver (driver.ctx cancelled by a
// close join timeout) must still exit rather than spin forever.
func TestDelegateStopDrainObservesCancellationAtBusyBoundaries(t *testing.T) {
	t.Run("reconcile-busy", func(t *testing.T) {
		c, _ := newControllerWithIdleDelegate(t, "dlg_target")
		stop := &delegateStopState{
			requestSeq: 42,
			targetID:   "dlg_target",
			// An empty member the durable state cannot cover makes
			// delegateStopReconcileEvidenceMatchesState reject every pass as
			// busy, so the loop can only leave by observing cancellation.
			members:  map[string]struct{}{"dlg_target": {}, "dlg_ghost": {}},
			done:     make(chan struct{}),
			progress: make(chan struct{}, 1),
		}
		c.mu.Lock()
		c.stop = stop
		c.mu.Unlock()
		t.Cleanup(func() {
			c.mu.Lock()
			if c.stop == stop {
				c.stop = nil
			}
			c.mu.Unlock()
		})
		requireDrainStopsUnderCancellation(t, c, stop)
	})

	t.Run("stale-requirements", func(t *testing.T) {
		c, _ := newDelegateControllerTestHarness(t, 1, 1)
		// c.stop is nil, so this stop is never the current one and every pass
		// takes the stale-requirements branch.
		foreign := &delegateStopState{done: make(chan struct{}), progress: make(chan struct{}, 1)}
		requireDrainStopsUnderCancellation(t, c, foreign)
	})
}

// requireDrainStopsUnderCancellation runs the driver's drain on an
// already-cancelled context and fails unless it returns the cancellation error
// instead of spinning on a busy branch. The driver's drain passes its own
// context's Done channel as the abandon signal, exactly as runStopReconcileDriver
// does.
func requireDrainStopsUnderCancellation(t *testing.T, c *delegateTreeController, stop *delegateStopState) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan error, 1)
	go func() { done <- c.drainStopAbandonable(ctx, stop, nil, ctx.Done(), false) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("drainStop error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("drainStop spun on a busy boundary after its context was cancelled")
	}
}

func TestDelegateControllerRootCloseFencesAdmissionWhileReceiptDrains(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	seedDelegateControllerDelivery(t, c, "dlg_target")
	plan := c.ReplayDeliveries()[0]
	token, admitted, err := c.BeginDelivery(plan)
	if err != nil || !admitted {
		t.Fatalf("BeginDelivery = admitted:%t err:%v", admitted, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Close(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Close with outstanding receipt = %v, want canceled", err)
	}
	if _, err := c.ReserveStart(rootDelegateActor("root-session"), "dlg_target"); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("ReserveStart after close fence = %v, want busy", err)
	}
	if _, err := c.CompleteDelivery(token, false); err != nil {
		t.Fatalf("CompleteDelivery cleanup: %v", err)
	}
}

func TestDelegateControllerRootCloseDoesNotClaimRetainedDelivery(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	seedDelegateControllerDelivery(t, c, "dlg_target")
	if err := c.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if len(c.deliveryClaims) != 0 || len(c.deliveries) != 0 {
		t.Fatalf("close manufactured delivery work: claims=%#v receipts=%#v", c.deliveryClaims, c.deliveries)
	}
}

func TestDelegateControllerRootCloseInvalidatesCollectedEvidence(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	evidence := emptyDelegateReconcileEvidence(c)
	if err := c.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := c.Reconcile(evidence); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("pre-close evidence after close = %v, want busy", err)
	}
}

func TestDelegateControllerRootCloseReconcilesClosedRootDescendantWork(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 3, 1)
	seedDelegateControllerIdle(t, c, "dlg_root", "")
	seedDelegateControllerRunning(t, c, "dlg_running", "dlg_root")
	seedDelegateControllerIdle(t, c, "dlg_delivery", "dlg_root")
	seedDelegateControllerIdle(t, c, "dlg_attention", "dlg_root")

	lease := delegateLease{delegateID: "dlg_running", generation: 1}
	workToken, err := c.BeginShellWork(lease)
	if err != nil {
		t.Fatalf("BeginShellWork: %v", err)
	}
	if cancelNow, err := c.CommitShellWork(workToken, "job-running", func() {}); err != nil || cancelNow {
		t.Fatalf("CommitShellWork = cancel:%t err:%v", cancelNow, err)
	}
	seedDelegateControllerDelivery(t, c, "dlg_delivery")
	deliveryPlans := c.ReplayDeliveries()
	if len(deliveryPlans) != 1 {
		t.Fatalf("ReplayDeliveries count = %d, want 1", len(deliveryPlans))
	}
	deliveryToken, admitted, err := c.BeginDelivery(deliveryPlans[0])
	if err != nil || !admitted {
		t.Fatalf("BeginDelivery = admitted:%t err:%v", admitted, err)
	}
	writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg_attention", "attention-close-closed-root")
	if _, err := c.CloseResumability(rootDelegateActor("root-session"), "dlg_root", "root retired"); err != nil {
		t.Fatalf("CloseResumability: %v", err)
	}
	if phase := c.durable["dlg_root"].Phase; phase != delegatestore.PhaseClosed {
		t.Fatalf("root phase before Close = %s, want closed", phase)
	}

	var cancellationErr error
	cancellationRan := false
	c.live["dlg_running"].binding.cancel = func() {
		if cancellationRan {
			return
		}
		cancellationRan = true
		_, finishErr := c.FinishGeneration(lease, delegateFinish{
			outcome:     delegatestore.OutcomeCompleted,
			disposition: delegatestore.DispositionCompletedNoAction,
		})
		_, shellErr := c.ReportShellFinished(workToken, "job-running")
		_, deliveryErr := c.CompleteDelivery(deliveryToken, false)
		cancellationErr = errors.Join(finishErr, shellErr, deliveryErr)
	}
	if err := c.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if cancellationErr != nil {
		t.Fatalf("descendant cancellation cleanup: %v", cancellationErr)
	}
	if aggregate := c.durable["dlg_running"]; aggregate.CurrentRunOpen || aggregate.PendingStopSeq != 0 {
		t.Fatalf("running descendant after Close = %#v", aggregate)
	}
	if len(c.work) != 0 || len(c.deliveries) != 0 {
		t.Fatalf("process receipts after Close: work=%#v deliveries=%#v", c.work, c.deliveries)
	}
	// Close resolves the closed root's descendant attention in delegatestore.
	// The descendant transcript keeps the rendered message and gets no marker.
	c.mu.Lock()
	_, attentionResolved := c.durable["dlg_attention"].ResolvedAttention["attention-close-closed-root"]
	pendingRows := append([]delegatestore.PendingAttention(nil), c.durable["dlg_attention"].PendingAttention...)
	c.mu.Unlock()
	if !attentionResolved || len(pendingRows) != 0 {
		t.Fatalf("attention after Close resolved=%t pending=%#v, want the journal resolution", attentionResolved, pendingRows)
	}
	raw := readDelegateControllerFile(t, filepath.Join(c.stateDir, "delegate-events.jsonl"))
	if got := bytes.Count(raw, []byte(`"delegate_subtree_stop_requested"`)); got != 1 {
		t.Fatalf("root stop request count = %d, want 1\n%s", got, raw)
	}
}

func failStopStartInputRecovery(t *testing.T, c *delegateTreeController, path string, lease delegateLease) *delegatestore.Store {
	t.Helper()
	if err := c.store.Close(); err != nil {
		t.Fatalf("Close store before input failure: %v", err)
	}
	if _, err := c.AdmitStartInput(lease, func() error { return errors.New("input persistence failed") }); err == nil {
		t.Fatal("AdmitStartInput double failure returned nil")
	}
	reopened, err := delegatestore.Open(path)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	c.mu.Lock()
	c.store = reopened
	c.mu.Unlock()
	return reopened
}

func reopenStopControllerStore(t *testing.T, c *delegateTreeController, path string) {
	t.Helper()
	store, err := delegatestore.Open(path)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	c.mu.Lock()
	c.store = store
	c.mu.Unlock()
}

// ---------------------------------------------------------------------------
// validateWatchReceiptLocked
// ---------------------------------------------------------------------------

func TestValidateWatchReceiptLockedClosing(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{closing: true}
	if err := c.validateWatchReceiptLocked("dlg_1", 1, "dlg_2", false); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("expected errDelegateTargetBusy for closing, got %v", err)
	}
}

func TestValidateWatchReceiptLockedSourceNotFound(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{},
	}
	if err := c.validateWatchReceiptLocked("dlg_missing", 1, "", false); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("expected errDelegateStaleLease for missing source, got %v", err)
	}
}

func TestValidateWatchReceiptLockedSourceGenerationMismatch(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1": {Generation: 2},
		},
	}
	if err := c.validateWatchReceiptLocked("dlg_1", 1, "", false); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("expected errDelegateStaleLease for generation mismatch, got %v", err)
	}
}

func TestValidateWatchReceiptLockedSourceNotRunning(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1": {Generation: 1, CurrentRunOpen: false},
		},
	}
	if err := c.validateWatchReceiptLocked("dlg_1", 1, "", false); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("expected errDelegateStaleLease for non-running source, got %v", err)
	}
}

func TestValidateWatchReceiptLockedTerminalSource(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1": {Generation: 1, CurrentRunOpen: false},
		},
	}
	// terminalSource=true bypasses CurrentRunOpen check
	if err := c.validateWatchReceiptLocked("dlg_1", 1, "", true); err != nil {
		t.Fatalf("expected no error for terminal source, got %v", err)
	}
}

func TestValidateWatchReceiptLockedReceiverNotFound(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1": {Generation: 1, CurrentRunOpen: true},
		},
	}
	if err := c.validateWatchReceiptLocked("dlg_1", 1, "dlg_missing", false); !errors.Is(err, errDelegateNotControllable) {
		t.Fatalf("expected errDelegateNotControllable for missing receiver, got %v", err)
	}
}

func TestValidateWatchReceiptLockedValid(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1": {Generation: 1, CurrentRunOpen: true},
			"dlg_2": {Generation: 1},
		},
	}
	if err := c.validateWatchReceiptLocked("dlg_1", 1, "dlg_2", false); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidateWatchReceiptLockedEmptySourceAndReceiver(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	if err := c.validateWatchReceiptLocked("", 0, "", false); err != nil {
		t.Fatalf("expected no error for empty source and receiver, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// stopIntersectsWatchLocked
// ---------------------------------------------------------------------------

func TestStopIntersectsWatchLockedNoStop(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	if c.stopIntersectsWatchLocked("dlg_1", "dlg_2") {
		t.Fatalf("expected false with no stop")
	}
}

func TestStopIntersectsWatchLockedSourceCovered(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		stop: &delegateStopState{
			members: map[string]struct{}{"dlg_1": {}},
		},
	}
	if !c.stopIntersectsWatchLocked("dlg_1", "dlg_2") {
		t.Fatalf("expected true for source covered by stop")
	}
}

func TestStopIntersectsWatchLockedReceiverCovered(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		stop: &delegateStopState{
			members: map[string]struct{}{"dlg_2": {}},
		},
	}
	if !c.stopIntersectsWatchLocked("dlg_1", "dlg_2") {
		t.Fatalf("expected true for receiver covered by stop")
	}
}

func TestStopIntersectsWatchLockedNeitherCovered(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		stop: &delegateStopState{
			members: map[string]struct{}{"dlg_other": {}},
		},
	}
	if c.stopIntersectsWatchLocked("dlg_1", "dlg_2") {
		t.Fatalf("expected false for neither covered")
	}
}

// TestAcquireWatchDelivery_NewDelivery covers the new-delivery path
// (lines 156-164) where a delivery is created from scratch.
func TestAcquireWatchDelivery_NewDelivery(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_source")
	seedDelegateControllerRunning(t, c, "dlg_recv", "")

	receipt, err := c.AcquireWatchDelivery("dlg_source", 1, "dlg_recv", "delivery-1", 1, false)
	if err != nil {
		t.Fatalf("AcquireWatchDelivery: %v", err)
	}
	if receipt == nil || receipt.deliveryID != "delivery-1" {
		t.Fatalf("unexpected receipt: %#v", receipt)
	}
	if receipt.sourceDelegateID != "dlg_source" || receipt.receiverDelegateID != "dlg_recv" {
		t.Fatalf("receipt source/receiver wrong: %#v", receipt)
	}
}

// TestAcquireWatchDelivery_Idempotent covers the idempotent return path
// (lines 145-152) where the same delivery is requested again.
func TestAcquireWatchDelivery_Idempotent(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_source")
	seedDelegateControllerRunning(t, c, "dlg_recv", "")

	first, err := c.AcquireWatchDelivery("dlg_source", 1, "dlg_recv", "delivery-1", 1, false)
	if err != nil {
		t.Fatalf("first AcquireWatchDelivery: %v", err)
	}
	second, err := c.AcquireWatchDelivery("dlg_source", 1, "dlg_recv", "delivery-1", 1, false)
	if err != nil {
		t.Fatalf("second AcquireWatchDelivery: %v", err)
	}
	if first != second {
		t.Fatalf("expected idempotent return of same receipt, got %#v vs %#v", first, second)
	}
}

// TestAcquireWatchDelivery_StaleLeaseMismatch covers the stale-lease path
// (lines 147-149) where a matching deliveryID/updateSeq has different source.
func TestAcquireWatchDelivery_StaleLeaseMismatch(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_source")
	seedDelegateControllerRunning(t, c, "dlg_recv", "")
	seedDelegateControllerRunning(t, c, "dlg_other", "")

	_, err := c.AcquireWatchDelivery("dlg_source", 1, "dlg_recv", "delivery-1", 1, false)
	if err != nil {
		t.Fatalf("first AcquireWatchDelivery: %v", err)
	}
	// Same deliveryID and updateSeq but different source — should return stale lease error.
	_, err = c.AcquireWatchDelivery("dlg_other", 1, "dlg_recv", "delivery-1", 1, false)
	if err == nil {
		t.Fatal("expected stale lease error for mismatched source")
	}
}

// TestAcquireWatchDelivery_StopIntersects covers the stop-intersection path
// (lines 153-155).
func TestAcquireWatchDelivery_StopIntersects(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_source")
	seedDelegateControllerRunning(t, c, "dlg_recv", "")

	// Start a stop that covers the source.
	_, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_source")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	_, err = c.AcquireWatchDelivery("dlg_source", 1, "dlg_recv", "delivery-1", 1, false)
	if err == nil {
		t.Fatal("expected target busy error for stop intersection")
	}
}

// TestAcquireWatchDelivery_ValidationError covers the validation error path
// (lines 142-143).
func TestAcquireWatchDelivery_ValidationError(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	// No delegates seeded — source not found.
	_, err := c.AcquireWatchDelivery("dlg_nonexistent", 1, "", "delivery-1", 1, false)
	if err == nil {
		t.Fatal("expected validation error for nonexistent source")
	}
}

// ---------------------------------------------------------------------------
// CompleteWatchDelivery
// ---------------------------------------------------------------------------

func TestCompleteWatchDeliveryNilReceipt(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	if err := c.CompleteWatchDelivery(nil); err != nil {
		t.Fatalf("expected no error for nil receipt, got %v", err)
	}
}

func TestCompleteWatchDeliveryWrongController(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	receipt := &delegateWatchReceipt{controller: &delegateTreeController{}, token: 1}
	if err := c.CompleteWatchDelivery(receipt); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("expected errDelegateStaleLease, got %v", err)
	}
}

func TestCompleteWatchDeliveryNotFound(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		watchDeliveries: map[uint64]*delegateWatchReceipt{},
	}
	receipt := &delegateWatchReceipt{controller: c, token: 1}
	if err := c.CompleteWatchDelivery(receipt); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("expected errDelegateStaleLease for not found, got %v", err)
	}
}

func TestCompleteWatchDeliveryFound(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		watchDeliveries: map[uint64]*delegateWatchReceipt{},
	}
	receipt := &delegateWatchReceipt{controller: c, token: 1}
	c.watchDeliveries[1] = receipt
	if err := c.CompleteWatchDelivery(receipt); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, exists := c.watchDeliveries[1]; exists {
		t.Fatalf("expected receipt to be deleted")
	}
}

func TestCompleteWatchDeliveryWithStop(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		watchDeliveries: map[uint64]*delegateWatchReceipt{},
		stop: &delegateStopState{
			watchDeliveries: map[uint64]struct{}{1: {}},
		},
	}
	receipt := &delegateWatchReceipt{controller: c, token: 1}
	c.watchDeliveries[1] = receipt
	if err := c.CompleteWatchDelivery(receipt); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, exists := c.stop.watchDeliveries[1]; exists {
		t.Fatalf("expected receipt to be deleted from stop.watchDeliveries")
	}
}

// ---------------------------------------------------------------------------
// AbortWatchEnqueue
// ---------------------------------------------------------------------------

func TestAbortWatchEnqueueNil(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	c.AbortWatchEnqueue(nil) // should be a no-op
}

func TestAbortWatchEnqueueWrongController(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		watchEnqueues: map[uint64]*delegateWatchReceipt{},
	}
	receipt := &delegateWatchReceipt{controller: &delegateTreeController{}, token: 1}
	c.AbortWatchEnqueue(receipt) // should be a no-op (wrong controller)
}

func TestAbortWatchEnqueueNotFound(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		watchEnqueues: map[uint64]*delegateWatchReceipt{},
	}
	receipt := &delegateWatchReceipt{controller: c, token: 1}
	c.AbortWatchEnqueue(receipt) // should be a no-op (not in map)
}

func TestAbortWatchEnqueueFound(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		watchEnqueues: map[uint64]*delegateWatchReceipt{},
	}
	receipt := &delegateWatchReceipt{controller: c, token: 1}
	c.watchEnqueues[1] = receipt
	c.AbortWatchEnqueue(receipt)
	if _, exists := c.watchEnqueues[1]; exists {
		t.Fatalf("expected receipt to be deleted")
	}
}

func TestAbortWatchEnqueueWithStop(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		watchEnqueues: map[uint64]*delegateWatchReceipt{},
		stop: &delegateStopState{
			watchEnqueues: map[uint64]struct{}{1: {}},
		},
	}
	receipt := &delegateWatchReceipt{controller: c, token: 1}
	c.watchEnqueues[1] = receipt
	c.AbortWatchEnqueue(receipt)
	if _, exists := c.stop.watchEnqueues[1]; exists {
		t.Fatalf("expected receipt to be deleted from stop.watchEnqueues")
	}
}

// ---------------------------------------------------------------------------
// watchSourceSessions
// ---------------------------------------------------------------------------

func TestWatchSourceSessionsEmpty(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	sessions := c.watchSourceSessions()
	if len(sessions) != 0 {
		t.Fatalf("expected 0 sessions, got %d", len(sessions))
	}
}

func TestWatchSourceSessionsWithRoot(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	sessions := c.watchSourceSessions()
	if len(sessions) != 0 {
		t.Fatalf("expected 0 sessions (rootRuntime is nil), got %d", len(sessions))
	}
}

// TestStableWatchReceiver_RootReceiver covers the root receiver path
// (lines 188-193).
func TestStableWatchReceiver_RootReceiver(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	// Root runtime is not set up in the test harness, so it should fail.
	_, err := c.stableWatchReceiver("root-session", "")
	if err == nil {
		t.Fatal("expected error for root receiver without root runtime")
	}
}

// TestStableWatchReceiver_NonRootEmptyID covers the non-root empty-id path
// (lines 188-191).
func TestStableWatchReceiver_NonRootEmptyID(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	_, err := c.stableWatchReceiver("other-session", "")
	if err == nil {
		t.Fatal("expected error for non-root empty receiver ID")
	}
}

// TestStableWatchReceiver_DelegateNotFound covers the delegate-not-found path
// (lines 194-197).
func TestStableWatchReceiver_DelegateNotFound(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	_, err := c.stableWatchReceiver("any-session", "dlg_nonexistent")
	if err == nil {
		t.Fatal("expected error for nonexistent delegate receiver")
	}
}

// TestStableWatchReceiver_SessionMismatch covers the session-mismatch path
// (lines 195-197).
func TestStableWatchReceiver_SessionMismatch(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	// The child session ID is "child-dlg_target", so a different session ID should fail.
	_, err := c.stableWatchReceiver("wrong-session", "dlg_target")
	if err == nil {
		t.Fatal("expected error for session mismatch")
	}
}

// TestStableWatchBootstrapSnapshot covers the snapshot function (lines 342-374).
func TestStableWatchBootstrapSnapshot(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	snapshot := c.stableWatchBootstrapSnapshot()
	if snapshot.StateDir == "" {
		t.Fatal("expected non-empty stateDir")
	}
	if len(snapshot.StorePaths) == 0 {
		t.Fatal("expected at least one store path")
	}
	// Should include root session and the delegate.
	if _, ok := snapshot.ReceiverByID[""]; !ok {
		t.Fatal("expected root receiver")
	}
	if _, ok := snapshot.ReceiverByID["dlg_target"]; !ok {
		t.Fatal("expected delegate receiver")
	}
}

// TestStableWatchBootstrapSnapshot_NilAggregate covers the nil-aggregate skip
// (line 352-353).
func TestStableWatchBootstrapSnapshot_NilAggregate(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	c.mu.Lock()
	c.durable["dlg_nil"] = nil
	c.mu.Unlock()
	snapshot := c.stableWatchBootstrapSnapshot()
	// The nil aggregate should be skipped — no receiver for it.
	if _, ok := snapshot.ReceiverByID["dlg_nil"]; ok {
		t.Fatal("expected nil aggregate to be skipped")
	}
}

// ---------------------------------------------------------------------------
// repairStableWatchDeliveriesForBootstrap nil controller
// ---------------------------------------------------------------------------

func TestRepairStableWatchDeliveriesForBootstrapNil(t *testing.T) {
	t.Parallel()
	if err := repairStableWatchDeliveriesForBootstrap(nil); err == nil {
		t.Fatalf("expected error for nil controller")
	}
}

func TestRepairStableWatchDeliveriesForBootstrap_NilController(t *testing.T) {
	t.Parallel()
	var c *delegateTreeController
	err := repairStableWatchDeliveriesForBootstrap(c)
	if err == nil {
		t.Fatalf("expected nil controller error, got %v", err)
	}
}
