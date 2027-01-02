package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/supervision/children"
	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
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
	evidence.Attention["dlg_target"] = []string{"attention-1"}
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
	if _, err := c.ReportAttentionResolved(result.requestSeq, evidence.EvidenceVersion, "dlg_target", "attention-1", attentionfold.Discarded, nil); err != nil {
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
// stop / delivery / cancel predicates
// ---------------------------------------------------------------------------

func TestStopReceiptIntersectsMembersLocked(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		receipt *delegateWatchReceipt
		members map[string]struct{}
		want    bool
	}{
		{name: "nil", receipt: nil, members: map[string]struct{}{"dlg_1": {}}, want: false},
		{name: "source_covered", receipt: &delegateWatchReceipt{sourceDelegateID: "dlg_1"}, members: map[string]struct{}{"dlg_1": {}}, want: true},
		{name: "receiver_covered", receipt: &delegateWatchReceipt{receiverDelegateID: "dlg_2"}, members: map[string]struct{}{"dlg_2": {}}, want: true},
		{name: "neither_covered", receipt: &delegateWatchReceipt{sourceDelegateID: "dlg_1", receiverDelegateID: "dlg_2"}, members: map[string]struct{}{"dlg_3": {}}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := &delegateTreeController{}
			if got := c.stopReceiptIntersectsMembersLocked(tc.receipt, tc.members); got != tc.want {
				t.Fatalf("stopReceiptIntersectsMembersLocked() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestStopCoversLocked(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		stop *delegateStopState
		want bool
	}{
		{name: "no_stop", stop: nil, want: false},
		{name: "covered", stop: &delegateStopState{members: map[string]struct{}{"dlg_1": {}}}, want: true},
		{name: "not_covered", stop: &delegateStopState{members: map[string]struct{}{"dlg_2": {}}}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := &delegateTreeController{stop: tc.stop}
			if got := c.stopCoversLocked("dlg_1"); got != tc.want {
				t.Fatalf("stopCoversLocked() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDeliveryIntersectsMembersLocked(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		receipt *delegateDeliveryAdmission
		members map[string]struct{}
		want    bool
	}{
		{name: "nil", receipt: nil, members: map[string]struct{}{"dlg_1": {}}, want: false},
		{name: "sender_covered", receipt: &delegateDeliveryAdmission{delegateID: "dlg_1"}, members: map[string]struct{}{"dlg_1": {}}, want: true},
		{name: "owner_covered", receipt: &delegateDeliveryAdmission{ownerID: "dlg_2"}, members: map[string]struct{}{"dlg_2": {}}, want: true},
		{name: "neither_covered", receipt: &delegateDeliveryAdmission{delegateID: "dlg_1", ownerID: "dlg_2"}, members: map[string]struct{}{"dlg_3": {}}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := &delegateTreeController{}
			if got := c.deliveryIntersectsMembersLocked(tc.receipt, tc.members); got != tc.want {
				t.Fatalf("deliveryIntersectsMembersLocked() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSignalStopProgressLocked(t *testing.T) {
	t.Parallel()
	t.Run("no_stop", func(t *testing.T) {
		t.Parallel()
		c := &delegateTreeController{}
		c.signalStopProgressLocked()
	})
	t.Run("signals", func(t *testing.T) {
		t.Parallel()
		c := &delegateTreeController{stop: &delegateStopState{progress: make(chan struct{}, 1)}}
		c.signalStopProgressLocked()
		select {
		case <-c.stop.progress:
		default:
			t.Fatalf("expected signal to be sent")
		}
	})
	t.Run("full_does_not_block", func(t *testing.T) {
		t.Parallel()
		c := &delegateTreeController{stop: &delegateStopState{progress: make(chan struct{}, 1)}}
		c.stop.progress <- struct{}{}
		c.signalStopProgressLocked()
	})
}

func TestDelegateStopDone(t *testing.T) {
	t.Parallel()
	t.Run("nil", func(t *testing.T) {
		t.Parallel()
		if !delegateStopDone(nil) {
			t.Fatalf("expected true for nil stop")
		}
	})
	t.Run("done", func(t *testing.T) {
		t.Parallel()
		stop := &delegateStopState{done: make(chan struct{})}
		close(stop.done)
		if !delegateStopDone(stop) {
			t.Fatalf("expected true for done stop")
		}
	})
	t.Run("not_done", func(t *testing.T) {
		t.Parallel()
		stop := &delegateStopState{done: make(chan struct{})}
		if delegateStopDone(stop) {
			t.Fatalf("expected false for not-done stop")
		}
	})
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

func TestExecuteDelegateCancelPlan(t *testing.T) {
	t.Parallel()
	t.Run("empty", func(t *testing.T) {
		t.Parallel()
		executeDelegateCancelPlan(delegateCancelPlan{})
	})
	t.Run("with_cancel", func(t *testing.T) {
		t.Parallel()
		cancelled := false
		executeDelegateCancelPlan(delegateCancelPlan{cancel: []context.CancelFunc{func() { cancelled = true }}})
		if !cancelled {
			t.Fatalf("expected cancel to be called")
		}
	})
	t.Run("nil_cancel", func(t *testing.T) {
		t.Parallel()
		executeDelegateCancelPlan(delegateCancelPlan{cancel: []context.CancelFunc{nil}})
	})
}

func TestWaitForDelegateStopProgress(t *testing.T) {
	t.Parallel()
	t.Run("done", func(t *testing.T) {
		t.Parallel()
		stop := &delegateStopState{done: make(chan struct{}), progress: make(chan struct{}, 1)}
		close(stop.done)
		if err := waitForDelegateStopProgress(context.Background(), stop); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	t.Run("progress", func(t *testing.T) {
		t.Parallel()
		stop := &delegateStopState{done: make(chan struct{}), progress: make(chan struct{}, 1)}
		stop.progress <- struct{}{}
		if err := waitForDelegateStopProgress(context.Background(), stop); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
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
// watch validation / stop intersection / lifecycle
// ---------------------------------------------------------------------------

func TestValidateWatchReceiptLocked(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name           string
		c              *delegateTreeController
		sourceID       string
		sourceGen      uint64
		receiverID     string
		terminalSource bool
		wantErr        error
	}{
		{name: "closing", c: &delegateTreeController{closing: true}, sourceID: "dlg_1", sourceGen: 1, receiverID: "dlg_2", wantErr: errDelegateTargetBusy},
		{name: "source_not_found", c: &delegateTreeController{durable: map[string]*delegatestore.Aggregate{}}, sourceID: "dlg_missing", sourceGen: 1, wantErr: errDelegateStaleLease},
		{name: "source_generation_mismatch", c: &delegateTreeController{durable: map[string]*delegatestore.Aggregate{"dlg_1": {Generation: 2}}}, sourceID: "dlg_1", sourceGen: 1, wantErr: errDelegateStaleLease},
		{name: "source_not_running", c: &delegateTreeController{durable: map[string]*delegatestore.Aggregate{"dlg_1": {Generation: 1, CurrentRunOpen: false}}}, sourceID: "dlg_1", sourceGen: 1, wantErr: errDelegateStaleLease},
		{name: "terminal_source", c: &delegateTreeController{durable: map[string]*delegatestore.Aggregate{"dlg_1": {Generation: 1, CurrentRunOpen: false}}}, sourceID: "dlg_1", sourceGen: 1, terminalSource: true},
		{name: "receiver_not_found", c: &delegateTreeController{durable: map[string]*delegatestore.Aggregate{"dlg_1": {Generation: 1, CurrentRunOpen: true}}}, sourceID: "dlg_1", sourceGen: 1, receiverID: "dlg_missing", wantErr: errDelegateNotControllable},
		{name: "valid", c: &delegateTreeController{durable: map[string]*delegatestore.Aggregate{"dlg_1": {Generation: 1, CurrentRunOpen: true}, "dlg_2": {Generation: 1}}}, sourceID: "dlg_1", sourceGen: 1, receiverID: "dlg_2"},
		{name: "empty_source_and_receiver", c: &delegateTreeController{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := tc.c.validateWatchReceiptLocked(tc.sourceID, tc.sourceGen, tc.receiverID, tc.terminalSource)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("validateWatchReceiptLocked() = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestStopIntersectsWatchLocked(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		stop *delegateStopState
		want bool
	}{
		{name: "no_stop", stop: nil, want: false},
		{name: "source_covered", stop: &delegateStopState{members: map[string]struct{}{"dlg_1": {}}}, want: true},
		{name: "receiver_covered", stop: &delegateStopState{members: map[string]struct{}{"dlg_2": {}}}, want: true},
		{name: "neither_covered", stop: &delegateStopState{members: map[string]struct{}{"dlg_other": {}}}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := &delegateTreeController{stop: tc.stop}
			if got := c.stopIntersectsWatchLocked("dlg_1", "dlg_2"); got != tc.want {
				t.Fatalf("stopIntersectsWatchLocked() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAcquireWatchDelivery(t *testing.T) {
	t.Run("new_delivery", func(t *testing.T) {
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
	})
	t.Run("idempotent", func(t *testing.T) {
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
	})
	t.Run("stale_lease_mismatch", func(t *testing.T) {
		c, _ := newControllerWithRunningDelegate(t, "dlg_source")
		seedDelegateControllerRunning(t, c, "dlg_recv", "")
		seedDelegateControllerRunning(t, c, "dlg_other", "")
		if _, err := c.AcquireWatchDelivery("dlg_source", 1, "dlg_recv", "delivery-1", 1, false); err != nil {
			t.Fatalf("first AcquireWatchDelivery: %v", err)
		}
		if _, err := c.AcquireWatchDelivery("dlg_other", 1, "dlg_recv", "delivery-1", 1, false); err == nil {
			t.Fatal("expected stale lease error for mismatched source")
		}
	})
	t.Run("stop_intersects", func(t *testing.T) {
		c, _ := newControllerWithRunningDelegate(t, "dlg_source")
		seedDelegateControllerRunning(t, c, "dlg_recv", "")
		if _, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_source"); err != nil {
			t.Fatalf("StopSubtree: %v", err)
		}
		if _, err := c.AcquireWatchDelivery("dlg_source", 1, "dlg_recv", "delivery-1", 1, false); err == nil {
			t.Fatal("expected target busy error for stop intersection")
		}
	})
	t.Run("validation_error", func(t *testing.T) {
		c, _ := newDelegateControllerTestHarness(t, 1, 1)
		if _, err := c.AcquireWatchDelivery("dlg_nonexistent", 1, "", "delivery-1", 1, false); err == nil {
			t.Fatal("expected validation error for nonexistent source")
		}
	})
}

func TestCompleteWatchDelivery(t *testing.T) {
	t.Parallel()
	t.Run("nil_receipt", func(t *testing.T) {
		t.Parallel()
		c := &delegateTreeController{}
		if err := c.CompleteWatchDelivery(nil); err != nil {
			t.Fatalf("expected no error for nil receipt, got %v", err)
		}
	})
	t.Run("wrong_controller", func(t *testing.T) {
		t.Parallel()
		c := &delegateTreeController{}
		receipt := &delegateWatchReceipt{controller: &delegateTreeController{}, token: 1}
		if err := c.CompleteWatchDelivery(receipt); !errors.Is(err, errDelegateStaleLease) {
			t.Fatalf("expected errDelegateStaleLease, got %v", err)
		}
	})
	t.Run("not_found", func(t *testing.T) {
		t.Parallel()
		c := &delegateTreeController{watchDeliveries: map[uint64]*delegateWatchReceipt{}}
		receipt := &delegateWatchReceipt{controller: c, token: 1}
		if err := c.CompleteWatchDelivery(receipt); !errors.Is(err, errDelegateStaleLease) {
			t.Fatalf("expected errDelegateStaleLease for not found, got %v", err)
		}
	})
	t.Run("found", func(t *testing.T) {
		t.Parallel()
		c := &delegateTreeController{watchDeliveries: map[uint64]*delegateWatchReceipt{}}
		receipt := &delegateWatchReceipt{controller: c, token: 1}
		c.watchDeliveries[1] = receipt
		if err := c.CompleteWatchDelivery(receipt); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if _, exists := c.watchDeliveries[1]; exists {
			t.Fatalf("expected receipt to be deleted")
		}
	})
	t.Run("with_stop", func(t *testing.T) {
		t.Parallel()
		c := &delegateTreeController{
			watchDeliveries: map[uint64]*delegateWatchReceipt{},
			stop:            &delegateStopState{watchDeliveries: map[uint64]struct{}{1: {}}},
		}
		receipt := &delegateWatchReceipt{controller: c, token: 1}
		c.watchDeliveries[1] = receipt
		if err := c.CompleteWatchDelivery(receipt); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if _, exists := c.stop.watchDeliveries[1]; exists {
			t.Fatalf("expected receipt to be deleted from stop.watchDeliveries")
		}
	})
}

func TestAbortWatchEnqueue(t *testing.T) {
	t.Parallel()
	t.Run("nil", func(t *testing.T) {
		t.Parallel()
		c := &delegateTreeController{}
		c.AbortWatchEnqueue(nil)
	})
	t.Run("wrong_controller", func(t *testing.T) {
		t.Parallel()
		c := &delegateTreeController{watchEnqueues: map[uint64]*delegateWatchReceipt{}}
		c.AbortWatchEnqueue(&delegateWatchReceipt{controller: &delegateTreeController{}, token: 1})
	})
	t.Run("not_found", func(t *testing.T) {
		t.Parallel()
		c := &delegateTreeController{watchEnqueues: map[uint64]*delegateWatchReceipt{}}
		c.AbortWatchEnqueue(&delegateWatchReceipt{controller: c, token: 1})
	})
	t.Run("found", func(t *testing.T) {
		t.Parallel()
		c := &delegateTreeController{watchEnqueues: map[uint64]*delegateWatchReceipt{}}
		receipt := &delegateWatchReceipt{controller: c, token: 1}
		c.watchEnqueues[1] = receipt
		c.AbortWatchEnqueue(receipt)
		if _, exists := c.watchEnqueues[1]; exists {
			t.Fatalf("expected receipt to be deleted")
		}
	})
	t.Run("with_stop", func(t *testing.T) {
		t.Parallel()
		c := &delegateTreeController{
			watchEnqueues: map[uint64]*delegateWatchReceipt{},
			stop:          &delegateStopState{watchEnqueues: map[uint64]struct{}{1: {}}},
		}
		receipt := &delegateWatchReceipt{controller: c, token: 1}
		c.watchEnqueues[1] = receipt
		c.AbortWatchEnqueue(receipt)
		if _, exists := c.stop.watchEnqueues[1]; exists {
			t.Fatalf("expected receipt to be deleted from stop.watchEnqueues")
		}
	})
}

func TestWatchSourceSessionsEmpty(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	if sessions := c.watchSourceSessions(); len(sessions) != 0 {
		t.Fatalf("expected 0 sessions, got %d", len(sessions))
	}
}

func TestStableWatchReceiver(t *testing.T) {
	t.Run("root_receiver", func(t *testing.T) {
		c, _ := newDelegateControllerTestHarness(t, 1, 1)
		if _, err := c.stableWatchReceiver("root-session", ""); err == nil {
			t.Fatal("expected error for root receiver without root runtime")
		}
	})
	t.Run("non_root_empty_id", func(t *testing.T) {
		c, _ := newDelegateControllerTestHarness(t, 1, 1)
		if _, err := c.stableWatchReceiver("other-session", ""); err == nil {
			t.Fatal("expected error for non-root empty receiver ID")
		}
	})
	t.Run("delegate_not_found", func(t *testing.T) {
		c, _ := newDelegateControllerTestHarness(t, 1, 1)
		if _, err := c.stableWatchReceiver("any-session", "dlg_nonexistent"); err == nil {
			t.Fatal("expected error for nonexistent delegate receiver")
		}
	})
	t.Run("session_mismatch", func(t *testing.T) {
		c, _ := newControllerWithIdleDelegate(t, "dlg_target")
		if _, err := c.stableWatchReceiver("wrong-session", "dlg_target"); err == nil {
			t.Fatal("expected error for session mismatch")
		}
	})
}

func TestStableWatchBootstrapSnapshot(t *testing.T) {
	t.Run("includes_root_and_delegate", func(t *testing.T) {
		c, _ := newControllerWithIdleDelegate(t, "dlg_target")
		snapshot := c.stableWatchBootstrapSnapshot()
		if snapshot.StateDir == "" {
			t.Fatal("expected non-empty stateDir")
		}
		if len(snapshot.StorePaths) == 0 {
			t.Fatal("expected at least one store path")
		}
		if _, ok := snapshot.ReceiverByID[""]; !ok {
			t.Fatal("expected root receiver")
		}
		if _, ok := snapshot.ReceiverByID["dlg_target"]; !ok {
			t.Fatal("expected delegate receiver")
		}
	})
	t.Run("skips_nil_aggregate", func(t *testing.T) {
		c, _ := newDelegateControllerTestHarness(t, 1, 1)
		c.mu.Lock()
		c.durable["dlg_nil"] = nil
		c.mu.Unlock()
		snapshot := c.stableWatchBootstrapSnapshot()
		if _, ok := snapshot.ReceiverByID["dlg_nil"]; ok {
			t.Fatal("expected nil aggregate to be skipped")
		}
	})
}

func TestRepairStableWatchDeliveriesForBootstrapNil(t *testing.T) {
	t.Parallel()
	if err := repairStableWatchDeliveriesForBootstrap(nil); err == nil {
		t.Fatalf("expected error for nil controller")
	}
}

func waitForIdleReleaseRunner(t *testing.T, sub *subagent, label string) {
	t.Helper()
	sub.mu.Lock()
	done := sub.done
	sub.mu.Unlock()
	select {
	case <-done:
	case <-time.After(idleReleaseFirstGenerationTripwire):
		t.Fatalf("%s did not finish", label)
	}
}

// TestDelegateIdleRelease_ReleasesWholeSubtreeLeafFirst pins the depth-2
// contract of the idle release: a terminal delegate whose own child delegate
// is also terminal must release BOTH resident runtimes. The release enumerates
// the subtree itself because the parent's retirement teardown deliberately
// never drains its own children (session_lifecycle's !retirement guards), so a
// release touching only the delegate's own session would strand the
// grandchild's process-local resources — stdio MCP servers included — for the
// life of the daemon. That was the reviews' worst finding against a naive
// option B, and both assertions here fail against it: the claim entries would
// be the delegate alone, and the grandchild's teardown pass would still be
// unspent.
//
// Teardown itself is asserted through the single-pass contract: a runtime
// already released under releaseRetirement answers a second
// releaseRuntime(releaseRetirement) with errRetirementTeardownSpent.
//
// The finalize tail's scheduling hook is disabled through the testOnly seam so
// this test drives releaseIdleRuntimeAfterFinalize directly and observes the
// two-member claim deterministically instead of racing a grace timer; the
// scheduled path end to end is TestIntg_DelegateIdleReleasesStdioMCPServer.
func TestDelegateIdleRelease_ReleasesWholeSubtreeLeafFirst(t *testing.T) {
	workspace := t.TempDir()
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(llm.ToolCallData{
			ID:        "call_spawn_child",
			Name:      "delegate",
			Arguments: json.RawMessage(`{"prompt":"grandchild sentinel task"}`),
			Type:      "function",
		})
	}, func(llm.Request) llm.Response { return agenttest.FinalResponse("grandchild done") }, func(llm.Request) llm.Response { return agenttest.FinalResponse("parent done") })
	client := llm.NewClient()
	client.Register(adapter)
	profile := withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2"))
	sess, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(workspace), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 2,
		ForceRealIO:      true,
		testOnly: testConfig{
			skipGitSnapshot:            true,
			minimalSystemPrompt:        true,
			sandboxProber:              bwrapCapableProber(workspace),
			disableDelegateIdleRelease: true,
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)

	one := 1
	parentRes := sess.createDelegate(context.Background(), delegateArgs{
		Task:                "spawn one child delegate, then finish",
		DelegationAllowance: &one,
	})
	if parentRes.Err != nil {
		t.Fatalf("createDelegate: %v (status=%s reason=%s)", parentRes.Err, parentRes.Status, parentRes.Reason)
	}
	sub := sess.subagents.get(parentRes.ChildSessionID)
	if sub == nil {
		t.Fatalf("parent delegate missing from root manager: %+v", parentRes)
	}
	waitForIdleReleaseRunner(t, sub, "parent delegate runner")

	tree := sess.delegateController
	tree.mu.Lock()
	var grandchildID, grandchildChildID string
	children := 0
	for id, agg := range tree.durable {
		if agg.Descriptor.ParentDelegateID == parentRes.DelegateID {
			children++
			grandchildID, grandchildChildID = id, agg.Descriptor.ChildSessionID
		}
	}
	parentLive := tree.live[parentRes.DelegateID]
	grandchildLive := tree.live[grandchildID]
	tree.mu.Unlock()
	if children != 1 {
		t.Fatalf("parent delegate has %d child delegates, want exactly 1 (fixture script derailed)", children)
	}
	if parentLive == nil || parentLive.runtime == nil || grandchildLive == nil || grandchildLive.runtime == nil {
		t.Fatal("expected both subtree runtimes resident before the release")
	}
	parentSess, grandchildSess := parentLive.runtime, grandchildLive.runtime
	grandchildSub := parentSess.subagents.get(grandchildChildID)
	if grandchildSub == nil {
		t.Fatal("grandchild record missing from the parent runtime's manager before the release")
	}
	// The grandchild runs on its own runner; its result reaches the parent
	// before that runner reports done, which claimSettledIdleSubtree relies on.
	waitForIdleReleaseRunner(t, grandchildSub, "grandchild delegate runner")

	claim := claimSettledIdleSubtree(t, tree, parentRes.DelegateID, parentSess, grandchildSess)
	if got, want := reclamationDelegateIDs(claim), []string{grandchildID, parentRes.DelegateID}; !reflect.DeepEqual(got, want) {
		t.Fatalf("claim entries = %v, want leaf-first %v", got, want)
	}
	if err := tree.AbortRuntimeReclamation(claim); err != nil {
		t.Fatalf("AbortRuntimeReclamation: %v", err)
	}

	// The production entrypoint: the parent runtime's own finalize-tail call.
	if !parentSess.releaseIdleRuntimeAfterFinalize() {
		t.Fatal("releaseIdleRuntimeAfterFinalize refused the terminal two-member subtree")
	}

	if got := sess.subagents.get(parentRes.ChildSessionID); got != nil {
		t.Fatal("released parent's record still hooked into the root manager")
	}
	if got := parentSess.subagents.get(grandchildChildID); got != nil {
		t.Fatal("released grandchild's record still hooked into the parent runtime's manager")
	}
	tree.mu.Lock()
	parentLive = tree.live[parentRes.DelegateID]
	grandchildLive = tree.live[grandchildID]
	aggregates := []*delegatestore.Aggregate{tree.durable[parentRes.DelegateID], tree.durable[grandchildID]}
	tree.mu.Unlock()
	if parentLive == nil || parentLive.runtime != nil || grandchildLive == nil || grandchildLive.runtime != nil {
		t.Fatalf("live runtime pointers after release: parent=%+v grandchild=%+v", parentLive, grandchildLive)
	}
	for _, agg := range aggregates {
		if agg == nil || agg.Phase != delegatestore.PhaseIdle || agg.LatestOutcome == nil {
			t.Fatalf("released delegate lost durable identity for cold restore: %+v", agg)
		}
	}
	// Both teardown passes spent: the release tore down each member itself,
	// leaf-first — which the parent's retirement teardown alone never would.
	if err := parentSess.releaseRuntime(context.Background(), closeOptions{}, releaseRetirement); !errors.Is(err, errRetirementTeardownSpent) {
		t.Fatalf("parent runtime teardown pass after release: err = %v, want errRetirementTeardownSpent", err)
	}
	if err := grandchildSess.releaseRuntime(context.Background(), closeOptions{}, releaseRetirement); !errors.Is(err, errRetirementTeardownSpent) {
		t.Fatalf("grandchild runtime teardown pass after release: err = %v, want errRetirementTeardownSpent (a depth-2 release must tear the descendant down itself)", err)
	}
}

// wideSubtreeReleaseProbe records what the idle release's member-teardown
// probes observed over one driven wide-subtree release: which members'
// teardowns started and settled, in what order, and how many same-depth
// children were mid-teardown at once.
type wideSubtreeReleaseProbe struct {
	parentSess    *Session
	childRuntimes map[string]*Session
	childIDs      []string
	// parentSeq is the claim root's member-teardown start sequence number.
	parentSeq   uint64
	parentStart bool
	maxInFlight int
	settledAt   map[string]uint64 // keyed by runtime session id
}

// driveWideSubtreeIdleRelease builds a depth-2 delegate tree — one parent
// delegate whose single scripted turn spawns wideChildren leaf delegates —
// waits for every member to finalize, claims the subtree, and drives the
// parent runtime's own finalize-tail release. The member-teardown probes
// hold each CHILD's teardown until all wideChildren are in flight or
// parkDeadline passes, so the concurrency the release chose is observable
// rather than racy: a wave that launches the whole depth at once reaches
// the rendezvous, while a serial or capped one burns the deadline batch
// by batch. Everything the callers assert on is captured after the
// release fully drained, so the returned state is quiescent.
func driveWideSubtreeIdleRelease(t *testing.T, wideChildren, limit int, parkDeadline time.Duration) *wideSubtreeReleaseProbe {
	t.Helper()

	workspace := t.TempDir()
	// The adapter scripts the parent's turn as ONE response carrying
	// every delegate spawn. The spawns all fire inside the parent's first
	// turn, so the tree's SHAPE is fixed before any follow-up call
	// happens. Every later turn is answered by agenttest.ExecutionAdapter's
	// exhausted-script fallback, a terminal communicate: the parent's
	// post-tool call and each child's first call end their member's turn
	// in whatever global order they race, and a wake that presents a
	// report ends it with a result tool call rather than bare text.
	// Spawning from a finished parent is not an option (its lease is
	// spent), and spawning one-at-a-time across turns lets the parent eat
	// a child's finish — the one-response spawn wave avoids both.
	adapter := &agenttest.ExecutionAdapter{}
	adapter.Script(func(context.Context) (llm.Response, error) {
		calls := make([]llm.ToolCallData, wideChildren)
		for i := range calls {
			calls[i] = llm.ToolCallData{
				ID:        fmt.Sprintf("call_spawn_child_%d", i),
				Name:      "delegate",
				Arguments: json.RawMessage(`{"prompt":"wide child sentinel task","delegation_allowance":0}`),
				Type:      "function",
			}
		}
		return agenttest.ToolCallResponse(calls...), nil
	})
	client := llm.NewClient()
	client.Register(adapter)
	profile := withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2"))

	// The probe's rendezvous state, shared with the teardown goroutines the
	// release spawns. Everything it touches is mutex- or atomic-guarded.
	var probeMu sync.Mutex
	var probeSeq atomic.Uint64
	var childInFlight, childMaxInFlight int
	childSessions := make(map[string]bool)
	startedAt := make(map[string]uint64)
	settledAt := make(map[string]uint64)
	memberStarted := func(s *Session) {
		probeMu.Lock()
		seq := probeSeq.Add(1)
		startedAt[s.id] = seq
		isChild := childSessions[s.id]
		if isChild {
			childInFlight++
			if childInFlight > childMaxInFlight {
				childMaxInFlight = childInFlight
			}
		}
		probeMu.Unlock()
		if !isChild {
			return
		}
		deadline := time.Now().Add(parkDeadline)
		for {
			probeMu.Lock()
			inFlight := childInFlight
			probeMu.Unlock()
			if inFlight == wideChildren || time.Now().After(deadline) {
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
	memberSettled := func(s *Session) {
		probeMu.Lock()
		defer probeMu.Unlock()
		settledAt[s.id] = probeSeq.Add(1)
		if childSessions[s.id] {
			childInFlight--
		}
	}

	sess, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(workspace), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 5,
		ForceRealIO:      true,
		testOnly: testConfig{
			skipGitSnapshot:            true,
			minimalSystemPrompt:        true,
			sandboxProber:              bwrapCapableProber(workspace),
			disableDelegateIdleRelease: true,
			idleTeardownConcurrency:    &limit,
			idleTeardownMemberStarted:  memberStarted,
			idleTeardownMemberSettled:  memberSettled,
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)

	allowance := wideChildren
	parentRes := sess.createDelegate(context.Background(), delegateArgs{
		Task:                "spawn leaf children, then finish",
		DelegationAllowance: &allowance,
	})
	if parentRes.Err != nil {
		t.Fatalf("createDelegate: %v (status=%s reason=%s)", parentRes.Err, parentRes.Status, parentRes.Reason)
	}
	sub := sess.subagents.get(parentRes.ChildSessionID)
	if sub == nil {
		t.Fatalf("parent delegate missing from root manager: %+v", parentRes)
	}
	waitForIdleReleaseRunner(t, sub, "parent delegate runner")

	// The parent's single scripted turn spawned the whole wave, so the
	// tree's shape is already fixed; the children finish on their own
	// runners. Wait for each through the parent runtime's manager.
	tree := sess.delegateController
	tree.mu.Lock()
	parentLive := tree.live[parentRes.DelegateID]
	var childIDs []string
	childSessionIDs := make([]string, 0, wideChildren)
	for id, agg := range tree.durable {
		if agg.Descriptor.ParentDelegateID == parentRes.DelegateID {
			childIDs = append(childIDs, id)
			childSessionIDs = append(childSessionIDs, agg.Descriptor.ChildSessionID)
			childSessions[agg.Descriptor.ChildSessionID] = true
		}
	}
	tree.mu.Unlock()
	if parentLive == nil || parentLive.runtime == nil {
		t.Fatal("expected the parent runtime resident before the children settle")
	}
	parentSess := parentLive.runtime
	if len(childIDs) != wideChildren {
		t.Fatalf("parent delegate has %d child delegates, want %d (fixture script derailed)", len(childIDs), wideChildren)
	}
	for i, csid := range childSessionIDs {
		childSub := parentSess.subagents.get(csid)
		if childSub == nil {
			t.Fatalf("child %s missing from the parent runtime's manager", csid)
		}
		waitForIdleReleaseRunner(t, childSub, fmt.Sprintf("child delegate runner %d", i))
	}

	childRuntimes := make(map[string]*Session, wideChildren)
	tree.mu.Lock()
	for _, id := range childIDs {
		if live := tree.live[id]; live != nil {
			childRuntimes[id] = live.runtime
		}
	}
	tree.mu.Unlock()
	slices.Sort(childIDs)
	for _, id := range childIDs {
		if childRuntimes[id] == nil {
			t.Fatalf("expected child %s runtime resident before the release", id)
		}
	}

	members := []*Session{parentSess}
	for _, id := range childIDs {
		members = append(members, childRuntimes[id])
	}
	claim := claimSettledIdleSubtree(t, tree, parentRes.DelegateID, members...)
	want := append([]string(nil), childIDs...)
	want = append(want, parentRes.DelegateID)
	if got := reclamationDelegateIDs(claim); !reflect.DeepEqual(got, want) {
		t.Fatalf("claim entries = %v, want leaf-first %v", got, want)
	}
	if err := tree.AbortRuntimeReclamation(claim); err != nil {
		t.Fatalf("AbortRuntimeReclamation: %v", err)
	}

	// The production entrypoint: the parent runtime's own finalize-tail call.
	if !parentSess.releaseIdleRuntimeAfterFinalize() {
		t.Fatal("releaseIdleRuntimeAfterFinalize refused the terminal wide subtree")
	}

	// The release drained before returning (every batch joined), so the
	// probe state is quiescent.
	probeMu.Lock()
	defer probeMu.Unlock()
	parentSeq, parentStart := startedAt[parentRes.ChildSessionID]
	return &wideSubtreeReleaseProbe{
		parentSess:    parentSess,
		childRuntimes: childRuntimes,
		childIDs:      childIDs,
		parentSeq:     parentSeq,
		parentStart:   parentStart,
		maxInFlight:   childMaxInFlight,
		settledAt:     settledAt,
	}
}

// assertWideSubtreeReleaseSettled pins the shared post-release contracts:
// the claim root's teardown ran, every child's teardown settled before the
// root started (leaf-first held across the wave or batch boundary), and
// every member's retirement teardown pass is spent — the release tore each
// member down itself.
func assertWideSubtreeReleaseSettled(t *testing.T, probe *wideSubtreeReleaseProbe) {
	t.Helper()
	if !probe.parentStart {
		t.Fatal("the claim root's member teardown never started")
	}
	for _, id := range probe.childIDs {
		childSettled, settled := probe.settledAt[probe.childRuntimes[id].id]
		if !settled {
			t.Fatalf("child %s teardown never settled", id)
		}
		if childSettled >= probe.parentSeq {
			t.Fatalf("claim root started its teardown at seq %d before descendant %s settled at seq %d: leaf-first violated", probe.parentSeq, id, childSettled)
		}
	}

	// Every teardown body ran to completion: each member's pass is spent.
	if err := probe.parentSess.releaseRuntime(context.Background(), closeOptions{}, releaseRetirement); !errors.Is(err, errRetirementTeardownSpent) {
		t.Fatalf("parent runtime teardown pass after release: err = %v, want errRetirementTeardownSpent", err)
	}
	for _, id := range probe.childIDs {
		if err := probe.childRuntimes[id].releaseRuntime(context.Background(), closeOptions{}, releaseRetirement); !errors.Is(err, errRetirementTeardownSpent) {
			t.Fatalf("child %s teardown pass after release: err = %v, want errRetirementTeardownSpent", id, err)
		}
	}
}

// TestDelegateIdleRelease_TeardownsSameDepthMembersConcurrently pins the
// bounded-parallel contract of the idle release's member teardown. A member
// teardown is wait-dominated — the runtime close signals processes and honors
// bounded waits, and a stdio MCP member's close can take seconds — so a
// serial release makes a wide subtree's wall clock the member count times one
// member's close. The four same-depth children here must settle CONCURRENTLY
// (the probe holds each child's teardown until all four are in flight, so the
// assertion is a rendezvous, not a scheduling race), while the claim root
// itself never starts before every descendant settled: the leaf-first
// ordering the depth-2 contract test pins, held across the wave boundary.
func TestDelegateIdleRelease_TeardownsSameDepthMembersConcurrently(t *testing.T) {
	const (
		wideChildren = 4
		limit        = wideChildren
	)
	probe := driveWideSubtreeIdleRelease(t, wideChildren, limit, 3*time.Second)
	if probe.maxInFlight != wideChildren {
		t.Fatalf("idle release settled the same-depth members serially: max concurrent child teardowns = %d, want %d", probe.maxInFlight, wideChildren)
	}
	assertWideSubtreeReleaseSettled(t, probe)
}

// TestDelegateIdleRelease_CapsConcurrentMemberTeardown pins the bound
// itself: no more than idleTeardownConcurrency same-depth members may be
// mid-teardown at once. The concurrency test above runs one batch (four
// members, limit four), which cannot tell a bounded wave from an unbounded
// one; three same-depth children under a limit of two here force the
// multi-batch path, and the probe's rendezvous makes the cap observable in
// both directions — an unbounded wave launches all three before any settles
// (max in flight 3), while the capped one parks each batch at the rendezvous
// and never holds more than two. Leaf-first still holds across the batches:
// the claim root waits for the last batch to drain.
func TestDelegateIdleRelease_CapsConcurrentMemberTeardown(t *testing.T) {
	const (
		wideChildren = 3
		limit        = 2
	)
	probe := driveWideSubtreeIdleRelease(t, wideChildren, limit, 500*time.Millisecond)
	if probe.maxInFlight > limit {
		t.Fatalf("idle release tore down %d same-depth members at once, want at most %d", probe.maxInFlight, limit)
	}
	assertWideSubtreeReleaseSettled(t, probe)
}

// TestDelegateIdleRelease_RefusesSharedTaskStoreOwner: releasing a subtree
// that owns a shared task store would strand the resolver's next cold
// restore on the owner-residency check, so the claim must refuse —
// terminally, with no retry.
func TestDelegateIdleRelease_RefusesSharedTaskStoreOwner(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 8, 4)
	seedDelegateReclaimRuntime(t, c, "dlg_owner", "", time.Unix(10, 0).UTC(), false, false)
	seedDelegateReclaimRuntime(t, c, "dlg_resolver", "", time.Unix(5, 0).UTC(), false, false)
	c.mu.Lock()
	c.durable["dlg_resolver"].Descriptor.SharedTaskStoreOwnerSessionID = c.durable["dlg_owner"].Descriptor.ChildSessionID
	c.mu.Unlock()
	claim, retryable, err := c.ClaimIdleRuntimeRelease("dlg_owner")
	if err != nil {
		t.Fatalf("ClaimIdleRuntimeRelease: %v", err)
	}
	if claim != nil {
		t.Fatal("claim admitted a subtree owning a shared task store")
	}
	if retryable {
		t.Fatal("shared-task-store refusal must be terminal, not retried")
	}
}

// TestDelegateIdleRelease_RefusesWhileManagerChildRuns: a manager child the
// durable subtree never tracked must not be abandoned mid-run by an
// opportunistic release of its owner — the pre-gate refuses while it runs,
// and once it finishes, the release settles the child with the member
// instead of leaving the record to outlive the runtime that held it.
func TestDelegateIdleRelease_RefusesWhileManagerChildRuns(t *testing.T) {
	t.Parallel()
	_, tree, result, runtime := newResidentRetirementIdleDelegate(t)

	// The manager-only child: a record no durable delegate backs, still
	// running. No production spawn creates these today — every manager
	// insertion is the stable-delegate machinery — so this pins the
	// invariant a stray one cannot violate.
	legacyDone := make(chan struct{})
	legacy := &subagent{id: "legacy-child-sentinel", sess: newSession(t), done: legacyDone}
	runtime.subagents.mu.Lock()
	runtime.subagents.children.Track(legacy.id, legacy)
	runtime.subagents.mu.Unlock()

	if runtime.releaseIdleRuntimeAfterFinalize() {
		t.Fatal("release succeeded while a manager child was still running")
	}
	tree.mu.Lock()
	stillResident := tree.live[result.DelegateID].runtime
	tree.mu.Unlock()
	if stillResident != runtime {
		t.Fatal("refused release changed residency")
	}

	close(legacyDone)
	if !runtime.releaseIdleRuntimeAfterFinalize() {
		t.Fatal("release refused after the manager child finished")
	}
	if err := legacy.sess.releaseRuntime(context.Background(), closeOptions{}, releaseRetirement); !errors.Is(err, errRetirementTeardownSpent) {
		t.Fatalf("manager child was not settled with the release: err = %v, want errRetirementTeardownSpent", err)
	}
	if err := runtime.releaseRuntime(context.Background(), closeOptions{}, releaseRetirement); !errors.Is(err, errRetirementTeardownSpent) {
		t.Fatalf("owner runtime teardown pass after release: err = %v, want errRetirementTeardownSpent", err)
	}
}

func queueIdleReleaseJob(runtime *Session) func() {
	runtime.pendingJobNotifsMu.Lock()
	runtime.jobNotifs.Enqueue(delivery.JobNotification{
		Kind:   delivery.JobNotificationKindTerminal,
		JobID:  "job-residue-sentinel",
		Status: "completed",
	})
	runtime.pendingJobNotifsMu.Unlock()
	return func() {
		runtime.pendingJobNotifsMu.Lock()
		runtime.jobNotifs.Drain()
		runtime.pendingJobNotifsMu.Unlock()
	}
}

// newResidentRetirementIdleDelegate builds the live retirement fixture with one
// terminal-idle delegate whose runtime is still resident, returning that
// runtime for the production release entrypoint under test.
func newResidentRetirementIdleDelegate(t *testing.T) (*Session, *delegateTreeController, delegateResult, *Session) {
	t.Helper()
	root, tree, _ := newRetirementDelegateController(t)
	t.Cleanup(func() { root.Close() })
	result := retirementIdleDelegate(t, root)
	tree.mu.Lock()
	live := tree.live[result.DelegateID]
	tree.mu.Unlock()
	if live == nil || live.runtime == nil {
		t.Fatal("fixture delegate is not resident before the release")
	}
	return root, tree, result, live.runtime
}

// TestDelegateIdleRelease_PregateRefusalLeavesRuntimeWarm: the pre-gates
// exist so a mid-release refusal can never strand an already-spent teardown
// pass, so a refusal must leave everything untouched — the runtime resident,
// the record hooked, no claim held — and the same entrypoint must succeed
// once the residue settles. The fixture disables the scheduled release, so
// the refusal here cannot re-arm a retry timer behind the test's back.
func TestDelegateIdleRelease_PregateRefusalLeavesRuntimeWarm(t *testing.T) {
	t.Parallel()
	root, tree, result, runtime := newResidentRetirementIdleDelegate(t)

	// Plant exactly the residue the first pre-gate refuses on: a queued job
	// notification no turn has accepted yet.
	drain := queueIdleReleaseJob(runtime)

	if runtime.releaseIdleRuntimeAfterFinalize() {
		t.Fatal("release succeeded with queued residue; the pre-gate must refuse")
	}
	tree.mu.Lock()
	stillResident := tree.live[result.DelegateID].runtime
	held := len(tree.reclaiming)
	tree.mu.Unlock()
	if stillResident != runtime {
		t.Fatalf("refused release changed residency: got %p, want the exact warm runtime %p", stillResident, runtime)
	}
	if held != 0 {
		t.Fatalf("refused release left %d claim(s) held", held)
	}
	if got := root.subagents.get(result.ChildSessionID); got == nil || got.sess != runtime {
		t.Fatal("refused release unhooked the delegate record")
	}

	// Once the residue settles, the same entrypoint releases the runtime.
	drain()
	if !runtime.releaseIdleRuntimeAfterFinalize() {
		t.Fatal("release refused after residue settled")
	}
	tree.mu.Lock()
	released := tree.live[result.DelegateID].runtime
	tree.mu.Unlock()
	if released != nil {
		t.Fatal("release after residue settled left the runtime resident")
	}
}

func newIdleReleaseSession(t *testing.T, afterRestore func(string, *subagent)) (*Session, *agenttest.FakeClock) {
	t.Helper()
	workspace := t.TempDir()
	adapter := &fakeAdapter{name: "openai"}
	client := llm.NewClient()
	client.Register(adapter)
	profile := withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2"))
	fake := agenttest.NewFakeClock()
	sess, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(workspace), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		ForceRealIO:      true,
		clock:            fake,
		testOnly: testConfig{
			skipGitSnapshot:               true,
			minimalSystemPrompt:           true,
			sandboxProber:                 bwrapCapableProber(workspace),
			afterDelegateAttentionRestore: afterRestore,
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	return sess, fake
}

func runIdleReleaseDelegate(t *testing.T, sess *Session) (delegateResult, *subagent) {
	t.Helper()
	res := sess.createDelegate(context.Background(), delegateArgs{Task: "idle sentinel"})
	if res.Err != nil {
		t.Fatalf("createDelegate: %v (status=%s reason=%s)", res.Err, res.Status, res.Reason)
	}
	sub := sess.subagents.get(res.ChildSessionID)
	if sub == nil {
		t.Fatalf("delegate missing from manager: %+v", res)
	}
	waitForIdleReleaseRunner(t, sub, "delegate runner")
	return res, sub
}

// TestDelegateIdleRelease_RetriesAfterPregateRefusal: a grace timer that
// fires into residue must not lose the release to a one-shot refusal — the
// refusal re-arms one more grace window, and the retry, not any caller,
// releases the runtime once the residue settles. The session clock is the
// package's fake, so the grace timers fire only when the test advances
// virtual time: the residue plant can never race the first timer.
func TestDelegateIdleRelease_RetriesAfterPregateRefusal(t *testing.T) {
	t.Parallel()
	sess, fake := newIdleReleaseSession(t, nil)
	res, sub := runIdleReleaseDelegate(t, sess)
	tree := sess.delegateController

	// Plant the residue, then force the refusal through the same entrypoint
	// the timer fires into: the refusal itself re-arms the retry. Virtual
	// time has not moved, so no grace timer can fire behind the plant.
	runtime := sub.sess
	drain := queueIdleReleaseJob(runtime)
	if runtime.releaseIdleRuntimeAfterFinalize() {
		t.Fatal("release succeeded with queued residue; the pre-gate must refuse")
	}
	tree.mu.Lock()
	stillResident := tree.live[res.DelegateID].runtime
	tree.mu.Unlock()
	if stillResident == nil {
		t.Fatal("refused release released the runtime anyway")
	}

	// The residue settles; the re-armed retry — not this test — must do the
	// release. The re-arm replaced the original timer, so one advance past
	// the grace fires the single outstanding retry, which releases the
	// runtime.
	drain()
	fake.Advance(delegateIdleReleaseDelayDefault + time.Second)
	testwait.Until(t, "re-armed retry to release the runtime after residue settled", func() bool {
		tree.mu.Lock()
		released := tree.live[res.DelegateID] == nil || tree.live[res.DelegateID].runtime == nil
		tree.mu.Unlock()
		return released
	})
}

func TestDelegateIdleRelease_RetriesPreserveRetirementDeadline(t *testing.T) {
	t.Parallel()
	root, fake := newIdleReleaseSession(t, nil)
	res := retirementIdleDelegate(t, root)
	tree := root.delegateController
	tree.mu.Lock()
	tree.holdAttentionRestoreLocked(res.DelegateID)
	child := tree.live[res.DelegateID].runtime
	token := tree.nextToken
	arm := tree.idleReleaseTimers[res.DelegateID].arm
	tree.mu.Unlock()

	// Drive grace callbacks before the coincident retirement tick.
	clk := newRetirementAckClock()
	clk.FakeClock = fake
	ctrl, err := NewRetirementController(time.Minute, clk)
	if err != nil {
		t.Fatal(err)
	}
	startRetirementRun(t, ctrl, commitClaim(ctrl))
	if err := ctrl.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	clk.awaitArm(t)
	deadline := fake.Now().Add(time.Minute)
	advanceGrace := func(wantClaim bool) {
		t.Helper()
		fake.Advance(delegateIdleReleaseDelayDefault)
		fake.Drain()
		tree.mu.Lock()
		next := tree.idleReleaseTimers[res.DelegateID].arm
		claimed := tree.nextToken != token
		tree.mu.Unlock()
		if claimed != wantClaim {
			t.Fatalf("grace callback at %v claimed subtree: %v", fake.Now(), claimed)
		}
		if next <= arm {
			t.Fatalf("grace timer did not rearm: %d -> %d", arm, next)
		}
		arm = next
		if got := ctrl.Snapshot().Deadline; !got.Equal(deadline) {
			t.Errorf("after grace callback at %v, deadline = %v, want %v", fake.Now(), got, deadline)
		}
	}
	advanceGrace(false) // Attention restore refuses before claiming.
	tree.releaseAttentionRestoreHold(res.DelegateID)
	// A detached watch's terminal flush reserves the local runtime even
	// when it has no pending sends. Leave it in place through TryClaim.
	jm := child.jobManager
	jm.mu.Lock()
	jm.rememberDetachedPendingLocked(&watchConfig{})
	jm.mu.Unlock()
	advanceGrace(true) // The local pre-gate aborts the provisional claim.
	claim, snapshot, err := ctrl.TryClaim(false)
	if err != nil || claim == nil {
		t.Fatalf("automatic claim at original deadline: %+v, %v", snapshot, err)
	}
	if err := ctrl.Abort(claim, ""); err != nil {
		t.Fatal(err)
	}
}

// TestDelegateIdleRelease_RefusalsKeepSingleGraceTimer: every transient
// refusal re-arms the grace window through the same funnel the finalize tail
// armed, and the re-arm must REPLACE the outstanding timer, never stack a
// second one — at most one grace timer per delegate is ever armed, however
// many refusals intervene. The single surviving timer still owns the
// release: once the residue settles, one advance releases the runtime
// exactly once, and the success re-arms nothing.
func TestDelegateIdleRelease_RefusalsKeepSingleGraceTimer(t *testing.T) {
	t.Parallel()
	sess, fake := newIdleReleaseSession(t, nil)

	// Grace windows are one-shot AfterFunc callbacks. The delegate also parks a
	// quiet-watchdog ticker on this clock, and that ticker's Stop runs on a
	// context.AfterFunc goroutine nothing here can await, so a count of every
	// waiter is racy; PendingCallbacks counts only the grace windows.
	callbacksBefore := fake.PendingCallbacks()
	res, sub := runIdleReleaseDelegate(t, sess)
	tree := sess.delegateController
	runtime := sub.sess
	// The finalize tail arms the grace timer after the done handshake, and
	// installs it as the delegate's one timer in a second step. The clock
	// already counts the timer in between, where a refusal's own timer would
	// stand beside it until the tail stopped the older one.
	testwait.Until(t, "finalize tail to install the grace timer", func() bool {
		tree.mu.Lock()
		defer tree.mu.Unlock()
		return tree.idleReleaseTimers[res.DelegateID].timer != nil
	})
	if got := fake.PendingCallbacks() - callbacksBefore; got != 1 {
		t.Fatalf("the finalize tail left %d grace timers armed, want 1", got)
	}

	// Plant the residue and refuse twice through the entrypoint the timer
	// fires into: each refusal re-arms through the same funnel, so the two
	// retries must collapse onto the one outstanding grace timer.
	drain := queueIdleReleaseJob(runtime)
	for range 2 {
		if runtime.releaseIdleRuntimeAfterFinalize() {
			t.Fatal("release succeeded with queued residue; the pre-gate must refuse")
		}
	}
	if got := fake.PendingCallbacks() - callbacksBefore; got != 1 {
		t.Fatalf("two transient refusals left %d grace timers armed, want the single re-armed one", got)
	}

	// The residue settles; the one surviving timer — not any caller — must
	// release the runtime exactly once, and the success re-arms nothing.
	drain()
	fake.Advance(delegateIdleReleaseDelayDefault + time.Second)
	testwait.Until(t, "surviving grace timer to release the runtime after residue settled", func() bool {
		tree.mu.Lock()
		released := tree.live[res.DelegateID] == nil || tree.live[res.DelegateID].runtime == nil
		tree.mu.Unlock()
		return released
	})
	fake.Drain()
	if got := fake.PendingCallbacks() - callbacksBefore; got != 0 {
		t.Fatalf("successful release left %d grace timers armed, want none", got)
	}
}

// TestDelegateIdleRelease_PregateRefusesLocalRetirementResidue: the idle
// release pre-gate must refuse on the same session-local residue retirement
// refuses on — a delegate-delivery parcel the pump has not consumed and a
// manager that has begun closing — because a teardown through either would
// abandon work mid-flight. Each refusal re-arms the retry, so the settled
// runtime still releases through the timer, never through a forced teardown.
func TestDelegateIdleRelease_PregateRefusesLocalRetirementResidue(t *testing.T) {
	t.Parallel()
	sess, fake := newIdleReleaseSession(t, nil)
	res, sub := runIdleReleaseDelegate(t, sess)
	tree := sess.delegateController
	runtime := sub.sess

	stillResident := func() bool {
		tree.mu.Lock()
		defer tree.mu.Unlock()
		return tree.live[res.DelegateID] != nil && tree.live[res.DelegateID].runtime != nil
	}

	// Residue 1: a queued delegate-delivery parcel the pump has not consumed.
	// Virtual time has not moved, so the finalize-armed grace timer cannot
	// fire behind the plant.
	runtime.delegateDeliveryMu.Lock()
	runtime.pendingDelegateDeliveries = append(runtime.pendingDelegateDeliveries, delegateDeliveryPlan{})
	runtime.delegateDeliveryMu.Unlock()
	if runtime.releaseIdleRuntimeAfterFinalize() {
		t.Fatal("release succeeded with a queued delegate delivery; the pre-gate must refuse")
	}
	if !stillResident() {
		t.Fatal("refused release released the runtime anyway")
	}
	runtime.delegateDeliveryMu.Lock()
	runtime.pendingDelegateDeliveries = nil
	runtime.delegateDeliveryMu.Unlock()

	// Residue 2: the manager has begun closing.
	runtime.subagents.mu.Lock()
	open := runtime.subagents.children
	runtime.subagents.children = children.Registry[*subagent]{}
	runtime.subagents.children.DrainForClose()
	runtime.subagents.mu.Unlock()
	if runtime.releaseIdleRuntimeAfterFinalize() {
		t.Fatal("release succeeded with the manager closing; the pre-gate must refuse")
	}
	if !stillResident() {
		t.Fatal("refused release released the runtime anyway")
	}
	runtime.subagents.mu.Lock()
	runtime.subagents.children = open
	runtime.subagents.mu.Unlock()

	// Every refusal re-armed a retry; one advance past the grace fires the
	// single outstanding retry the re-arms converged on, and it releases the
	// now-quiescent runtime.
	fake.Advance(delegateIdleReleaseDelayDefault + time.Second)
	testwait.Until(t, "re-armed retry to release the runtime after local retirement residue settled", func() bool {
		tree.mu.Lock()
		defer tree.mu.Unlock()
		return tree.live[res.DelegateID] == nil || tree.live[res.DelegateID].runtime == nil
	})
}

// TestDelegateAttentionRestore_HoldsOffIdleReleaseMidWake pins the one window
// a grace timer can reap a runtime the attention wake is about to use: a cold
// restoration installs the runtime with no generation advance, so until the
// reservation commits the runtime reads as plain terminal-idle to the release
// claims. The wake pass must hold the delegate off ClaimIdleRuntimeRelease for
// the whole restore-to-decision span — a claim landing first commits the
// reservation against a husk and the wake retry pays a second cold restore —
// and must release the hold at pass exit, declined or not, so a declined wake
// leaves the restored runtime reapable instead of pinned warm forever.
func TestDelegateAttentionRestore_HoldsOffIdleReleaseMidWake(t *testing.T) {
	t.Parallel()
	var wakeHook func(delegateID string, restored *subagent)
	sess, _ := newIdleReleaseSession(t, func(delegateID string, restored *subagent) {
		if wakeHook != nil {
			wakeHook(delegateID, restored)
		}
	})
	res, sub := runIdleReleaseDelegate(t, sess)
	runtime := sub.sess
	if !runtime.releaseIdleRuntimeAfterFinalize() {
		t.Fatal("fixture: idle release refused; setup broken")
	}
	tree := sess.delegateController
	if _, err := tree.openDelegateAttention(res.DelegateID, "delegate:mid-wake-sentinel"); err != nil {
		t.Fatalf("open delegate attention: %v", err)
	}

	hookFired := false
	var restoredSub *subagent
	wakeHook = func(delegateID string, restored *subagent) {
		hookFired = true
		restoredSub = restored
		if delegateID != res.DelegateID {
			t.Errorf("wake pass restored %q, want %q", delegateID, res.DelegateID)
		}
		// The mid-wake claim must refuse: the wake pass owns this runtime
		// until it reserves or declines.
		claim, _, err := tree.ClaimIdleRuntimeRelease(res.DelegateID)
		if err != nil {
			t.Fatalf("claim during attention wake: %v", err)
		}
		if claim != nil {
			_ = tree.AbortRuntimeReclamation(claim)
			t.Fatalf("idle release claimed a runtime mid attention wake; the pass must hold the delegate until the wake decides")
		}
		// Decline the drive so the pass exits without a reservation; the
		// pending attention stays durable for the wake retry to re-drive.
		restored.mu.Lock()
		restored.running = true
		restored.mu.Unlock()
		// A second, overlapping wake pass selects the same delegate: holds
		// must count, so this pass's exit cannot drop the other pass's hold.
		tree.mu.Lock()
		tree.holdAttentionRestoreLocked(res.DelegateID)
		tree.mu.Unlock()
	}
	sess.drivePendingDelegateAttention()
	if !hookFired {
		t.Fatal("wake pass restored nothing; fixture setup broken")
	}
	if restoredSub == nil {
		t.Fatal("wake pass reported no restored subagent")
	}
	restoredSub.mu.Lock()
	restoredSub.running = false
	restoredSub.mu.Unlock()

	// This pass exited, but the overlapping pass still holds the delegate:
	// the claim must keep refusing.
	claim, _, err := tree.ClaimIdleRuntimeRelease(res.DelegateID)
	if err != nil {
		t.Fatalf("claim while an overlapping wake pass still holds: %v", err)
	}
	if claim != nil {
		_ = tree.AbortRuntimeReclamation(claim)
		t.Fatal("a pass exit dropped an overlapping pass's hold; holds must count")
	}
	// The overlapping pass finishes: its release reopens the claim window,
	// so the restored runtime is plain terminal-idle again and the claim
	// succeeds; the abort hands residency straight back.
	tree.releaseAttentionRestoreHold(res.DelegateID)
	claim, _, err = tree.ClaimIdleRuntimeRelease(res.DelegateID)
	if err != nil {
		t.Fatalf("claim after the last overlapping pass exited: %v", err)
	}
	if claim == nil {
		t.Fatal("released holds left the delegate unclaimable; the last pass's exit must reopen the claim window")
	}
	_ = tree.AbortRuntimeReclamation(claim)
}

// TestDelegateAttentionRestoreHold_RefusesSubtreeBeforeLiveEntry: a held
// delegate with no live entry yet — a cold restore mid-install, before the
// runtime publishes — must still refuse reclamation of any subtree
// containing it, so the restored parent a chain restore is still using
// cannot be swept by a grace timer while the child install is in flight.
func TestDelegateAttentionRestoreHold_RefusesSubtreeBeforeLiveEntry(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	seedDelegateControllerIdle(t, c, "dlg_parent", "")
	seedDelegateControllerIdle(t, c, "dlg_child", "dlg_parent")
	// The child's generation must run under a live parent, so interleave:
	// start the parent, finish the child, then finish the parent.
	parent := startHarnessDelegateGeneration(t, c, rootDelegateActor("root-session"), "dlg_parent", &Session{})
	finishHarnessDelegateGeneration(t, c, delegateActor{lease: &parent}, "dlg_child")
	if _, err := c.FinishGeneration(parent, delegateFinish{outcome: delegatestore.OutcomeCompleted, reason: "fixture"}); err != nil {
		t.Fatalf("finish parent generation: %v", err)
	}
	// The parent is now genuinely resident terminal-idle: one finished
	// generation, a published runtime, no run binding. The harness finishes
	// leave the terminal-packet deliveries unaccepted; abort them so the
	// fixture is plain idle. The child is mid cold restore: its durable
	// generation finished terminal-idle, and its previous runtime was
	// released — the pre-install span, before the restored runtime publishes
	// to the live map.
	c.mu.Lock()
	tokens := make([]delegateDeliveryToken, 0, len(c.deliveries))
	for _, receipt := range c.deliveries {
		tokens = append(tokens, receipt.token)
	}
	c.mu.Unlock()
	for _, token := range tokens {
		if _, err := c.CompleteDelivery(token, false); err != nil {
			t.Fatalf("abort harness delivery: %v", err)
		}
	}
	c.mu.Lock()
	c.live["dlg_child"] = nil
	// The harness has no parent pump to consume the terminal-packet
	// delivery admissions its direct FinishGeneration calls create; drop
	// them to simulate the delivered state.
	c.deliveryClaims = nil
	c.mu.Unlock()
	c.mu.Lock()
	c.holdAttentionRestoreLocked("dlg_child")
	c.mu.Unlock()
	defer c.releaseAttentionRestoreHold("dlg_child")
	claim, _, err := c.ClaimIdleRuntimeRelease("dlg_parent")
	if err != nil {
		t.Fatalf("claim parent subtree with held child: %v", err)
	}
	if claim != nil {
		_ = c.AbortRuntimeReclamation(claim)
		t.Fatal("claim swept a subtree whose member is held mid cold restore; the hold must refuse before the live-entry check")
	}
}

// finishHarnessDelegateGeneration drives one harness delegate through a
// completed generation — reserve, commit, attach, admit, finish — leaving it
// durable terminal-idle with a published live runtime.
func finishHarnessDelegateGeneration(t *testing.T, c *delegateTreeController, actor delegateActor, id string) {
	t.Helper()
	lease := startHarnessDelegateGeneration(t, c, actor, id, &Session{})
	if _, err := c.FinishGeneration(lease, delegateFinish{outcome: delegatestore.OutcomeCompleted, reason: "fixture"}); err != nil {
		t.Fatalf("finish %s generation: %v", id, err)
	}
}

// newIdleReleaseTimerFixture owns the controller and fake clock the grace
// timer arms run on.
func newIdleReleaseTimerFixture(t *testing.T) (*delegateTreeController, *agenttest.FakeClock) {
	t.Helper()
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	return c, agenttest.NewFakeClock()
}

func newIdleReleaseTimerSession(c *delegateTreeController, fake *agenttest.FakeClock) *Session {
	return &Session{delegateController: c, owningDelegateID: "dlg_x", clock: fake}
}

// TestDelegateIdleRelease_CrossSessionArmReplacesPriorWindow pins the
// controller-side keying: a cold restore installs a new *Session for the same
// delegate, and the restored runtime's finalize must retire the window the
// previous runtime armed. Arming from two distinct sessions for one delegate
// leaves exactly one armed timer — the first session's handle stopped, not
// merely superseded at fire time — where a session-keyed map would leave both
// armed.
func TestDelegateIdleRelease_CrossSessionArmReplacesPriorWindow(t *testing.T) {
	c, fake := newIdleReleaseTimerFixture(t)
	timersBefore := fake.BlockedCount()
	newIdleReleaseTimerSession(c, fake).scheduleIdleRuntimeRelease(1)
	if got := fake.BlockedCount() - timersBefore; got != 1 {
		t.Fatalf("first arm parked %d grace timers, want 1", got)
	}
	newIdleReleaseTimerSession(c, fake).scheduleIdleRuntimeRelease(2)
	if got := fake.BlockedCount() - timersBefore; got != 1 {
		t.Fatalf("cross-session arm parked %d grace timers, want the single replaced one", got)
	}
}

// TestDelegateIdleRelease_TestOverrideSetsArmedDelay pins the test-only grace
// override at the arm site. The integration waits that rely on the override
// share testwait's 30s ceiling with the production default, so an arm that
// ignored the override would still pass them once the real default fired; the
// fake clock makes the armed delay itself observable. The callback must stay
// armed just short of the override and fire at it, which only holds when the
// arm reads the override rather than delegateIdleReleaseDelayDefault.
func TestDelegateIdleRelease_TestOverrideSetsArmedDelay(t *testing.T) {
	c, fake := newIdleReleaseTimerFixture(t)
	override := 250 * time.Millisecond
	s := newIdleReleaseTimerSession(c, fake)
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.delegateIdleReleaseDelay = &override
	})

	callbacksBefore := fake.PendingCallbacks()
	s.scheduleIdleRuntimeRelease(1)
	if got := fake.PendingCallbacks() - callbacksBefore; got != 1 {
		t.Fatalf("arm parked %d grace callbacks, want 1", got)
	}
	fake.Advance(override - time.Millisecond)
	fake.Drain()
	if got := fake.PendingCallbacks() - callbacksBefore; got != 1 {
		t.Fatalf("grace callback fired %s before the override; want it still armed", time.Millisecond)
	}
	fake.Advance(time.Millisecond)
	fake.Drain()
	if got := fake.PendingCallbacks() - callbacksBefore; got != 0 {
		t.Fatalf("grace callback still armed at the override; the arm did not use the override delay")
	}
}

// TestDelegateIdleRelease_StaleArmDoesNotDisplaceNewerGeneration pins the
// generation check in the timer swap: arming a timer and installing it are two
// steps, so an older retry paused between them can resume after a newer
// generation's finalize installed its own. The stale install must be
// rejected — the stale callback would decline on the generation guard and
// leave the newer generation with no grace timer at all — and the stale timer
// is the one stopped.
func TestDelegateIdleRelease_StaleArmDoesNotDisplaceNewerGeneration(t *testing.T) {
	c, fake := newIdleReleaseTimerFixture(t)
	s := newIdleReleaseTimerSession(c, fake)
	timersBefore := fake.BlockedCount()
	s.scheduleIdleRuntimeRelease(2)

	// The paused older retry (generation 1) completes its arm after the newer
	// generation installed its own. Its callback is the spy: it must never
	// fire, because the swap hands the stale timer back and the caller stops
	// it instead of displacing the newer generation's window.
	staleFired := false
	stale := fake.AfterFunc(time.Hour, func() { staleFired = true })
	displaced := c.swapIdleReleaseTimer("dlg_x", stale, 1, 99, new(atomic.Bool))
	if displaced == nil {
		t.Fatal("stale arm displaced nothing; the swap must hand a timer back for stopping")
	}
	if displaced != stale {
		t.Fatal("the swap handed the newer generation's timer back for stopping; a stale arm must not displace it")
	}
	displaced.Stop()
	fake.Advance(time.Hour + time.Second)
	fake.Drain()
	if staleFired {
		t.Fatal("a stale generation's arm displaced the newer generation's grace timer; the stale callback fired an hour later")
	}
	if got := fake.BlockedCount() - timersBefore; got != 0 {
		t.Fatalf("stale-arm probe left %d grace timers parked, want none after the advance", got)
	}
}

func TestDelegateControllerStartInputClaimStopWinsBeforeCompletion(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	started, _ := commitAttachedDelegateControllerStart(t, c, "dlg_target")
	claim, err := c.BeginStartInput(started.lease)
	if err != nil {
		t.Fatalf("BeginStartInput: %v", err)
	}
	_, cancelPlan, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	executeDelegateCancelPlan(cancelPlan)

	plans, err := c.CompleteStartInput(claim, true, delegateFinish{})
	if !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("CompleteStartInput after stop error = %v, want target busy", err)
	}
	if len(plans.updates) != 1 {
		t.Fatalf("CompleteStartInput after stop plans = %#v, want stopped update", plans)
	}
	aggregate := c.durable["dlg_target"]
	if aggregate == nil || aggregate.CurrentRunOpen || aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeStopped {
		t.Fatalf("input-claim stop aggregate = %#v, want durably stopped generation", aggregate)
	}
	if live := c.live["dlg_target"]; live == nil || live.binding != nil {
		t.Fatalf("input-claim stop live state = %#v, want released binding", live)
	}
	if turns, _ := c.capacityInUse(); turns != 0 {
		t.Fatalf("input-claim stop retained capacity = %d, want zero", turns)
	}
}

func TestDelegateControllerRuntimeAttachmentIsOneToOne(t *testing.T) {
	t.Run("retained runtime is not replaced", func(t *testing.T) {
		c, _ := newControllerWithIdleDelegate(t, "dlg_target")
		first, retained := commitAttachedDelegateControllerStart(t, c, "dlg_target")
		if _, err := c.AdmitStartInput(first.lease, func() error { return nil }); err != nil {
			t.Fatalf("AdmitStartInput: %v", err)
		}
		if _, err := c.FinishGeneration(first.lease, delegateFinish{outcome: delegatestore.OutcomeCompleted, reason: "completed"}); err != nil {
			t.Fatalf("FinishGeneration: %v", err)
		}
		reportFinalizeTailDone(t, c, first.lease, retained)

		second := commitUnattachedDelegateStart(t, c, "dlg_target")
		if err := c.AttachRuntime(second.lease, &Session{}); !errors.Is(err, errDelegateTargetBusy) {
			t.Fatalf("AttachRuntime replacement error = %v, want busy", err)
		}
		live := c.live["dlg_target"]
		if live.runtime != retained || live.binding == nil || live.binding.Runtime() != nil {
			t.Fatalf("live state after rejected replacement = %#v, want retained runtime and unattached binding", live)
		}
		if err := c.AttachRuntime(second.lease, retained); err != nil {
			t.Fatalf("AttachRuntime exact retained runtime: %v", err)
		}
	})

	t.Run("one runtime cannot attach to two delegates", func(t *testing.T) {
		c, _ := newDelegateControllerTestHarness(t, 2, 1)
		seedDelegateControllerIdle(t, c, "dlg_first", "")
		seedDelegateControllerIdle(t, c, "dlg_second", "")
		first := commitUnattachedDelegateStart(t, c, "dlg_first")
		second := commitUnattachedDelegateStart(t, c, "dlg_second")

		runtime := &Session{}
		if err := c.AttachRuntime(first.lease, runtime); err != nil {
			t.Fatalf("AttachRuntime first: %v", err)
		}
		if err := c.AttachRuntime(second.lease, runtime); !errors.Is(err, errDelegateTargetBusy) {
			t.Fatalf("AttachRuntime second owner error = %v, want busy", err)
		}
		if live := c.live["dlg_second"]; live.runtime != nil || live.binding == nil || live.binding.Runtime() != nil {
			t.Fatalf("second live state after rejected attachment = %#v", live)
		}
	})

	t.Run("ambiguous resident ownership is rejected", func(t *testing.T) {
		c, _ := newDelegateControllerTestHarness(t, 2, 1)
		seedDelegateControllerIdle(t, c, "dlg_first", "")
		seedDelegateControllerIdle(t, c, "dlg_second", "")
		runtime := &Session{}
		c.mu.Lock()
		c.live["dlg_first"] = &delegateLiveState{runtime: runtime}
		c.live["dlg_second"] = &delegateLiveState{runtime: runtime}
		c.mu.Unlock()

		reservation, err := c.ReserveAttention(runtime, "attention-exact")
		if reservation != nil {
			_ = c.AbortStart(reservation)
		}
		if !errors.Is(err, errDelegateTargetBusy) {
			t.Fatalf("ReserveAttention ambiguous owner error = %v, want busy", err)
		}
	})
}

func TestDelegateControllerReserveAttentionRequiresResidentRuntime(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	started, runtime := commitAttachedDelegateControllerStart(t, c, "dlg_target")
	if _, err := c.AdmitStartInput(started.lease, func() error { return nil }); err != nil {
		t.Fatalf("AdmitStartInput: %v", err)
	}
	if _, err := c.FinishGeneration(started.lease, delegateFinish{outcome: delegatestore.OutcomeCompleted, reason: "completed"}); err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	reportFinalizeTailDone(t, c, started.lease, runtime)

	if _, err := c.ReserveAttention(&Session{}, "attention-1"); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("ReserveAttention foreign runtime error = %v, want exact-runtime rejection", err)
	}
	if _, err := c.ReserveAttention(runtime, ""); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("ReserveAttention empty ID error = %v, want busy", err)
	}
	// ReserveAttention admits only a row the durable queue holds unheld.
	c.mu.Lock()
	_, err := c.appendLocked(attentionQueuedEvent("dlg_target", "attention-1", true))
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("queue attention-1: %v", err)
	}
	reservation, err := c.ReserveAttention(runtime, "attention-1")
	if err != nil {
		t.Fatalf("ReserveAttention exact runtime: %v", err)
	}
	if turns, drives := c.capacityInUse(); turns != 0 || drives != 1 {
		t.Fatalf("attention capacity = (%d, %d), want (0, 1)", turns, drives)
	}
	// Option 2 commits straight from the durable queue row: a start no longer
	// has to prepare or consume the trigger in the transcript first.
	attention, err := c.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart attention: %v", err)
	}
	if aggregate := c.durable["dlg_target"]; aggregate.Trigger != delegatestore.TriggerAttention || aggregate.Generation != 2 {
		t.Fatalf("attention aggregate = %#v, want generation 2 attention", aggregate)
	}
	live := c.live["dlg_target"]
	if live.binding == nil || live.binding.Runtime() != runtime || !live.binding.Ready() {
		t.Fatalf("attention binding = %#v, want exact ready resident runtime", live.binding)
	}
	if _, err := completeDelegateModelRequest(c, attention.lease); err != nil {
		t.Fatalf("BeginModelRequest attention: %v", err)
	}
}

func TestDelegateControllerReservationReceiptCannotRedirectCommit(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	descriptor := delegateControllerCreateDescriptor()
	loopDetection := false
	descriptor.TaskTemplates = []taskpkg.TaskTemplate{{Title: "frozen", Prompt: "frozen prompt", ReasoningEffort: "high", Type: "verify", Insert: "parent_tasks"}}
	descriptor.ToolNameCeiling = []string{"communicate"}
	descriptor.ResultSchema = json.RawMessage(`{"type":"object"}`)
	descriptor.Config = schema.ConfigSnapshot{
		ToolOutputLimits:       map[string]schema.ToolOutputLimit{"read_file": {MaxChars: 111}},
		AgentName:              "controller-agent",
		ReasoningEffort:        "high",
		ModelFallbacks:         []string{"openai/frozen"},
		ShareTasksWithChildren: true,
		EnableLoopDetection:    &loopDetection,
	}
	descriptor.SharedTaskStoreOwnerSessionID = "root-session"
	reservation, err := c.ReserveCreate(rootDelegateActor("root-session"), descriptor)
	if err != nil {
		t.Fatalf("ReserveCreate: %v", err)
	}
	wantID := reservation.delegateID
	wantTranscriptRef := reservation.descriptor.TranscriptRef
	wantWorkingDir := reservation.descriptor.WorkingDir
	wantTask := reservation.descriptor.Task
	wantTaskTemplates := append([]taskpkg.TaskTemplate(nil), reservation.descriptor.TaskTemplates...)
	wantSchema := append(json.RawMessage(nil), reservation.descriptor.ResultSchema...)
	wantConfig := reservation.descriptor.Config.Clone()
	wantSharedTaskStoreOwner := reservation.descriptor.SharedTaskStoreOwnerSessionID
	wantTranscriptPath := reservation.transcriptPath
	wantWorktreePath := reservation.worktreePath

	forged := *reservation
	if err := c.AbortStart(&forged); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("AbortStart copied receipt error = %v, want busy", err)
	}
	if turns, drives := c.capacityInUse(); turns != 1 || drives != 0 {
		t.Fatalf("capacity after forged abort = (%d,%d), want (1,0)", turns, drives)
	}

	descriptor.ToolNameCeiling[0] = "caller-mutated"
	descriptor.TaskTemplates[0].Prompt = "caller-mutated"
	descriptor.Config.ToolOutputLimits["read_file"] = schema.ToolOutputLimit{MaxChars: 999}
	descriptor.Config.ModelFallbacks[0] = "openai/caller-mutated"
	*descriptor.Config.EnableLoopDetection = true
	reservation.delegateID = "dlg_redirected"
	reservation.descriptor.Task = "redirected task"
	reservation.descriptor.TaskTemplates[0].Prompt = "receipt-mutated"
	reservation.descriptor.ToolNameCeiling[0] = "receipt-mutated"
	reservation.descriptor.TranscriptRef = "local:redirected"
	reservation.descriptor.WorkingDir = filepath.Join(t.TempDir(), "redirected")
	reservation.descriptor.ResultSchema = json.RawMessage(`{"type":"number"}`)
	reservation.descriptor.Config.ToolOutputLimits["read_file"] = schema.ToolOutputLimit{MaxChars: 777}
	reservation.descriptor.Config.ModelFallbacks[0] = "openai/receipt-mutated"
	*reservation.descriptor.Config.EnableLoopDetection = true
	reservation.descriptor.SharedTaskStoreOwnerSessionID = "redirected-owner"
	reservation.transcriptPath = filepath.Join(t.TempDir(), "redirected.transcript.jsonl")
	reservation.worktreePath = filepath.Join(t.TempDir(), "redirected-worktree")

	started, err := c.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	if started.lease.delegateID != wantID {
		t.Fatalf("committed delegate ID = %q, want reserved %q", started.lease.delegateID, wantID)
	}
	if started.ctx == nil || started.ctx.Err() != nil || started.transcriptPath != wantTranscriptPath || started.worktreePath != wantWorktreePath || started.descriptor.Task != wantTask || !reflect.DeepEqual(started.descriptor.TaskTemplates, wantTaskTemplates) || started.descriptor.TranscriptRef != wantTranscriptRef || started.descriptor.WorkingDir != wantWorkingDir || !bytes.Equal(started.descriptor.ResultSchema, wantSchema) || !reflect.DeepEqual(started.descriptor.Config, wantConfig) || started.descriptor.SharedTaskStoreOwnerSessionID != wantSharedTaskStoreOwner {
		t.Fatalf("committed construction outputs = %#v, want authoritative reserved descriptor and paths", started)
	}
	if c.durable["dlg_redirected"] != nil || c.live["dlg_redirected"] != nil {
		t.Fatalf("caller-mutated target became authoritative: durable=%#v live=%#v", c.durable["dlg_redirected"], c.live["dlg_redirected"])
	}
	aggregate := c.durable[wantID]
	if aggregate == nil {
		t.Fatalf("reserved delegate %q was not committed", wantID)
	}
	if got := aggregate.Descriptor; got.Task != wantTask || !reflect.DeepEqual(got.TaskTemplates, wantTaskTemplates) || got.TranscriptRef != wantTranscriptRef || got.WorkingDir != wantWorkingDir || !reflect.DeepEqual(got.ToolNameCeiling, []string{"communicate"}) || !bytes.Equal(got.ResultSchema, wantSchema) || !reflect.DeepEqual(got.Config, wantConfig) || got.SharedTaskStoreOwnerSessionID != wantSharedTaskStoreOwner {
		t.Fatalf("committed descriptor trusted caller mutation:\n got %#v\nwant task=%q transcript=%q working_dir=%q tools=[communicate] schema=%s", got, wantTask, wantTranscriptRef, wantWorkingDir, wantSchema)
	}
	if turns, drives := c.capacityInUse(); turns != 1 || drives != 0 {
		t.Fatalf("capacity after authoritative commit = (%d,%d), want (1,0)", turns, drives)
	}
}

// A recovered legacy owed generation whose identity a pre-queue journal never
// carried is queued in the same batch that commits its start. The journal then
// governs its later resolution, hold, or transient-failure retry even though
// the transcript still holds the old consumed marker.
func TestOwedLegacyCommitQueuesItsAttentionRowInTheStartBatch(t *testing.T) {
	t.Parallel()
	c, _ := newControllerWithIdleDelegate(t, "dlg_owed")
	path := transcriptPath(c.stateDir, "child-dlg_owed")
	writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg_owed", "att_legacy")
	appendColdConsumedClaim(t, path, "child-dlg_owed", "att_legacy", 1)
	owed, err := c.owedAttentionStartsFromTranscripts()
	if err != nil || len(owed) != 1 || owed[0].attentionID != "att_legacy" {
		t.Fatalf("owed starts = %#v (err %v), want the legacy claim", owed, err)
	}
	reservation, err := c.reserveOwedAttentionStart("dlg_owed", "att_legacy", 1)
	if err != nil {
		t.Fatalf("reserveOwedAttentionStart: %v", err)
	}
	c.mu.Lock()
	record, recordErr := c.reservationRecordLocked(reservation)
	queuesOnCommit := record != nil && record.queueAttentionOnCommit
	c.mu.Unlock()
	if recordErr != nil || !queuesOnCommit {
		t.Fatalf("owed reservation queues on commit = %t (%v), want the missing legacy row queued in the start batch", queuesOnCommit, recordErr)
	}
	if _, err := c.CommitStart(reservation); err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	// Bootstrap's next step reconciles the queue with the transcripts. The
	// legacy consumed marker keeps the recovered row out of the transcript's
	// pending set, so the reconcile must preserve what the owed start queued.
	if err := c.reconcileDelegateAttentionFromTranscriptsPreserving(owedAttentionPreserveSet(owed)); err != nil {
		t.Fatalf("reconcile after the owed commit: %v", err)
	}
	rows := pendingAttentionRowsForTest(t, c, "dlg_owed")
	if len(rows) != 1 || rows[0].AttentionID != "att_legacy" || rows[0].HeldThrough != 0 {
		t.Fatalf("pending rows after the owed commit = %#v, want the legacy row queued unheld", rows)
	}
	if !needsAttentionForTest(t, c, "dlg_owed") {
		t.Fatal("NeedsAttention = false, want the committed legacy row to be runnable")
	}

	// A first request that fails before settling keeps the row pending and
	// unheld, so the ordinary drive retries it.
	sess := &Session{delegateController: c, owningDelegateID: "dlg_owed"}
	sess.holdAcceptedTrigger("att_legacy")
	sess.settleUnpresentedDelegateTrigger(0, "", true)
	rows = pendingAttentionRowsForTest(t, c, "dlg_owed")
	if len(rows) != 1 || rows[0].AttentionID != "att_legacy" || rows[0].HeldThrough != 0 {
		t.Fatalf("pending rows after a pre-settlement failure = %#v, want the legacy row unheld for retry", rows)
	}
}

// An owed identity the journal already carries is not queued a second time:
// the commit batch leaves the existing row as it was.
func TestOwedLegacyCommitDoesNotRequeueAPendingRow(t *testing.T) {
	t.Parallel()
	c, _ := newControllerWithIdleDelegate(t, "dlg_owed")
	c.mu.Lock()
	if _, err := c.appendLocked(attentionQueuedEvent("dlg_owed", "att_legacy", true)); err != nil {
		c.mu.Unlock()
		t.Fatalf("queue the existing legacy row: %v", err)
	}
	c.mu.Unlock()
	reservation, err := c.reserveOwedAttentionStart("dlg_owed", "att_legacy", 1)
	if err != nil {
		t.Fatalf("reserveOwedAttentionStart: %v", err)
	}
	c.mu.Lock()
	record, recordErr := c.reservationRecordLocked(reservation)
	queuesOnCommit := record != nil && record.queueAttentionOnCommit
	c.mu.Unlock()
	if recordErr != nil || queuesOnCommit {
		t.Fatalf("owed reservation queues on commit = %t (%v), want no duplicate event for a row the journal holds", queuesOnCommit, recordErr)
	}
	if _, err := c.CommitStart(reservation); err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	if rows := pendingAttentionRowsForTest(t, c, "dlg_owed"); len(rows) != 1 || rows[0].AttentionID != "att_legacy" {
		t.Fatalf("pending rows after the owed commit = %#v, want the single existing row", rows)
	}
}

// The controller refuses a start from the moment FinishGeneration makes the
// delegate idle until the finished generation's runtime reports quiescence.
func TestDelegateControllerRefusesAStartUntilTheFinishedRuntimeQuiesces(t *testing.T) {
	c, lease, runtime := finishedDelegateStillFinalizing(t)
	assertStartRefused(t, c, "dlg_target", "while the finished runtime finalizes")
	reportFinalizeTailDone(t, c, lease, runtime)
	assertStartAdmitted(t, c, "dlg_target", "once the finished runtime has quiesced")
}

// A report for an earlier generation can't release a later generation that
// is still finalizing on the same runtime.
func TestDelegateControllerIgnoresAnEarlierGenerationsQuiescence(t *testing.T) {
	c, first, runtime := finishedDelegateStillFinalizing(t)
	reportFinalizeTailDone(t, c, first, runtime)
	reservation, err := c.ReserveStart(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("ReserveStart second: %v", err)
	}
	second, err := c.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart second: %v", err)
	}
	if err := c.AttachRuntime(second.lease, runtime); err != nil {
		t.Fatalf("AttachRuntime second: %v", err)
	}
	if _, err := c.AdmitStartInput(second.lease, func() error { return nil }); err != nil {
		t.Fatalf("AdmitStartInput second: %v", err)
	}
	if _, err := c.FinishGeneration(second.lease, delegateFinish{outcome: delegatestore.OutcomeCompleted, reason: "completed"}); err != nil {
		t.Fatalf("FinishGeneration second: %v", err)
	}
	reportFinalizeTailDone(t, c, first, runtime)
	assertStartRefused(t, c, "dlg_target", "after only the earlier generation's report")
	reportFinalizeTailDone(t, c, second.lease, runtime)
	assertStartAdmitted(t, c, "dlg_target", "once the later generation has quiesced")
}

// A finished runtime that is no longer the resident one (a restore replaced
// it) no longer holds the delegate: the gate is about that runtime.
func TestDelegateControllerAdmitsAStartOnceTheFinishedRuntimeIsReplaced(t *testing.T) {
	c, _, _ := finishedDelegateStillFinalizing(t)
	assertStartRefused(t, c, "dlg_target", "while the finished runtime is resident")
	c.mu.Lock()
	c.setResidentRuntimeLocked(c.live["dlg_target"], &Session{})
	c.mu.Unlock()
	assertStartAdmitted(t, c, "dlg_target", "once another runtime is resident")
}

// A generation whose input was admitted but whose run never launched has no
// finalize tail: the durable repair finishes it directly, handing back the
// generation's announcements for the caller to execute, and its release lets
// the delegate take its next start.
func TestDelegateControllerAUnlaunchedGenerationLeavesTheDelegateStartable(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 2, 2)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	started, runtime := commitAttachedDelegateControllerStart(t, c, "dlg_target")
	if _, err := c.AdmitStartInput(started.lease, func() error { return nil }); err != nil {
		t.Fatalf("AdmitStartInput: %v", err)
	}
	plans, err := c.FinishGeneration(started.lease, delegatePermanentStartFailure(errors.New("plans failed"), "launch_failed"))
	if err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	if len(plans.updates) == 0 {
		t.Fatal("the unlaunched generation's plans carry no idle snapshot to announce")
	}
	assertStartRefused(t, c, "dlg_target", "before the unlaunched generation is released")
	reportFinalizeTailDone(t, c, started.lease, runtime)
	if got := delegateAggregateSnapshot(t, c, "dlg_target"); got.LatestOutcome == nil || got.LatestOutcome.Reason != "launch_failed" {
		t.Fatalf("latest outcome = %+v, want launch_failed", got.LatestOutcome)
	}
	assertStartAdmitted(t, c, "dlg_target", "after an unlaunched generation failed")
}

// A finalize tail whose announcement fails still releases the delegate: the
// release doesn't depend on the result reaching anyone.
func TestDelegateTailReleasesADelegateWhoseAnnouncementFails(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 2, 2)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	runtime := sessionOnHarness(t, c)
	lease := finishGenerationOn(t, c, runtime)
	assertStartRefused(t, c, "dlg_target", "before the tail announces")
	// A delivery with no controller fails outright (stale lease).
	failing := delegateMutationPlans{deliveries: []delegateDeliveryPlan{{receiver: committedCallerDeliveryReceiver{}, deliveryID: "dlg_target/delivery/1"}}}
	if err := runtime.executeDelegateMutationPlans(failing); err == nil {
		t.Fatal("the failing announcement didn't fail")
	}
	(&subagent{sess: runtime}).announceFinishedGeneration(lease, failing)
	assertStartAdmitted(t, c, "dlg_target", "after the tail released, though announcing failed")
}

// A finalizing runtime that stops being the delegate's resident runtime no
// longer holds it, and a send already waiting on its release is let go at
// once rather than at the wait's ceiling.
func TestDelegateControllerReleasesAFinalizationWhoseRuntimeIsReplaced(t *testing.T) {
	c, _, _ := finishedDelegateStillFinalizing(t)
	_, err := c.ReserveStart(rootDelegateActor(c.rootSessionID), "dlg_target")
	finalizing, ok := errors.AsType[delegateFinalizingError](err)
	if !ok {
		t.Fatalf("ReserveStart while finalizing = %v, want a finalizing refusal", err)
	}
	c.mu.Lock()
	c.setResidentRuntimeLocked(c.live["dlg_target"], &Session{})
	c.mu.Unlock()
	select {
	case <-finalizing.released:
	default:
		t.Fatal("the replaced runtime's finalization was not released")
	}
	assertStartAdmitted(t, c, "dlg_target", "once the finalizing runtime was replaced")
}

// sessionOnHarness is a session whose delegate controller is the harness's,
// for driving the send's reservation directly. Its own controller goes back
// before it closes (cleanups run last-registered first), or closing would
// tear down the harness tree.
func sessionOnHarness(t *testing.T, c *delegateTreeController) *Session {
	t.Helper()
	s := newSession(t)
	own := s.delegateController
	s.delegateController = c
	t.Cleanup(func() { s.delegateController = own })
	return s
}

// A send that waited out one finalization and finds the delegate finalizing
// again (another generation finished in the gap) waits again rather than
// refusing, within the same ceiling.
func TestDelegateSendWaitsOutAFinalizationThatFollowsTheOneItWaitedFor(t *testing.T) {
	c, first, runtime := finishedDelegateStillFinalizing(t)
	s := sessionOnHarness(t, c)
	var second delegateLease
	waits := 0
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.delegateSendAwaitingFinalization = func() {
			waits++
			switch waits {
			case 1:
				// Release the first generation, and let another run and
				// finish before the send reserves again.
				reportFinalizeTailDone(t, c, first, runtime)
				second = finishGenerationOn(t, c, runtime)
			case 2:
				reportFinalizeTailDone(t, c, second, runtime)
			}
		}
	})
	reservation, err := s.reserveStartAfterFinalization(context.Background(), rootDelegateActor(c.rootSessionID), "dlg_target")
	if err != nil {
		t.Fatalf("reserve after two finalizations: %v (waited %d times)", err, waits)
	}
	if err := c.AbortStart(reservation); err != nil {
		t.Fatalf("AbortStart: %v", err)
	}
	if waits != 2 {
		t.Fatalf("the send waited %d times, want once for each finalization", waits)
	}
}

// A release that is ready wins over a cancellation (or ceiling) that is
// ready at the same moment: the delegate is sendable, so the send reserves.
func TestDelegateSendTakesAReleaseReadyAlongsideItsCancellation(t *testing.T) {
	c, lease, runtime := finishedDelegateStillFinalizing(t)
	s := sessionOnHarness(t, c)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.delegateSendAwaitingFinalization = func() {
			cancel()
			reportFinalizeTailDone(t, c, lease, runtime)
		}
	})
	reservation, err := s.reserveStartAfterFinalization(ctx, rootDelegateActor(c.rootSessionID), "dlg_target")
	if err != nil {
		t.Fatalf("reserve with the release and the cancellation both ready = %v, want the release taken", err)
	}
	if err := c.AbortStart(reservation); err != nil {
		t.Fatalf("AbortStart: %v", err)
	}
}
