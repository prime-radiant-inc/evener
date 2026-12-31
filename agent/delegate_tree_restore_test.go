package agent

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/delegatestore"
)

// ---------------------------------------------------------------------------
// delegateRunStartIndex
// ---------------------------------------------------------------------------

func TestDelegateRunStartIndex(t *testing.T) {
	t.Parallel()
	t.Run("empty", func(t *testing.T) {
		index := delegateRunStartIndex(nil)
		if len(index) != 0 {
			t.Fatalf("expected 0 entries")
		}
	})
	t.Run("with RunStarted events", func(t *testing.T) {
		events := []delegatestore.Event{
			{DelegateID: "dlg_1", RunStarted: &delegatestore.RunStarted{Generation: 1, Trigger: delegatestore.TriggerAttention}},
			{DelegateID: "dlg_2", RunStarted: &delegatestore.RunStarted{Generation: 3, Trigger: delegatestore.TriggerOwnerInput}},
			{DelegateID: "dlg_1", RunStarted: nil}, // skipped
		}
		index := delegateRunStartIndex(events)
		if len(index) != 2 {
			t.Fatalf("expected 2 entries, got %d", len(index))
		}
		trigger, ok := index[delegateLease{delegateID: "dlg_1", generation: 1}]
		if !ok || trigger != delegatestore.TriggerAttention {
			t.Fatalf("dlg_1 gen 1 = %v ok=%v", trigger, ok)
		}
		trigger2, ok2 := index[delegateLease{delegateID: "dlg_2", generation: 3}]
		if !ok2 || trigger2 != delegatestore.TriggerOwnerInput {
			t.Fatalf("dlg_2 gen 3 = %v ok=%v", trigger2, ok2)
		}
	})
	t.Run("no RunStarted events", func(t *testing.T) {
		events := []delegatestore.Event{
			{DelegateID: "dlg_1"},
			{DelegateID: "dlg_2", RunStarted: nil},
		}
		index := delegateRunStartIndex(events)
		if len(index) != 0 {
			t.Fatalf("expected 0 entries, got %d", len(index))
		}
	})
}

// ---------------------------------------------------------------------------
// delegateOpenRunOrder
// ---------------------------------------------------------------------------

func TestDelegateOpenRunOrder(t *testing.T) {
	t.Parallel()
	t.Run("empty", func(t *testing.T) {
		order := delegateOpenRunOrder(nil, delegatestore.State{})
		if len(order) != 0 {
			t.Fatalf("expected 0 entries")
		}
	})
	t.Run("with open runs", func(t *testing.T) {
		events := []delegatestore.Event{
			{Seq: 1, DelegateID: "dlg_1", RunStarted: &delegatestore.RunStarted{Generation: 1}},
			{Seq: 2, DelegateID: "dlg_2", RunStarted: &delegatestore.RunStarted{Generation: 1}},
		}
		state := delegatestore.State{
			"dlg_1": &delegatestore.Aggregate{CurrentRunOpen: true, Generation: 1},
			"dlg_2": &delegatestore.Aggregate{CurrentRunOpen: true, Generation: 1},
		}
		order := delegateOpenRunOrder(events, state)
		if len(order) != 2 {
			t.Fatalf("expected 2 entries, got %d", len(order))
		}
		if order[0].delegateID != "dlg_1" || order[0].generation != 1 {
			t.Fatalf("order[0] = %+v", order[0])
		}
	})
	t.Run("skips closed runs", func(t *testing.T) {
		events := []delegatestore.Event{
			{Seq: 1, DelegateID: "dlg_1", RunStarted: &delegatestore.RunStarted{Generation: 1}},
		}
		state := delegatestore.State{
			"dlg_1": &delegatestore.Aggregate{CurrentRunOpen: false, Generation: 1},
		}
		order := delegateOpenRunOrder(events, state)
		if len(order) != 0 {
			t.Fatalf("expected 0 entries for closed run, got %d", len(order))
		}
	})
	t.Run("skips nil aggregate", func(t *testing.T) {
		events := []delegatestore.Event{
			{Seq: 1, DelegateID: "dlg_1", RunStarted: &delegatestore.RunStarted{Generation: 1}},
		}
		state := delegatestore.State{
			"dlg_1": nil,
		}
		order := delegateOpenRunOrder(events, state)
		if len(order) != 0 {
			t.Fatalf("expected 0 entries for nil aggregate, got %d", len(order))
		}
	})
	t.Run("skips mismatched generation", func(t *testing.T) {
		events := []delegatestore.Event{
			{Seq: 1, DelegateID: "dlg_1", RunStarted: &delegatestore.RunStarted{Generation: 1}},
		}
		state := delegatestore.State{
			"dlg_1": &delegatestore.Aggregate{CurrentRunOpen: true, Generation: 2},
		}
		order := delegateOpenRunOrder(events, state)
		if len(order) != 0 {
			t.Fatalf("expected 0 entries for mismatched generation, got %d", len(order))
		}
	})
}

// ---------------------------------------------------------------------------
// delegateReconcileEvidenceMatchesState
// ---------------------------------------------------------------------------

func TestDelegateReconcileEvidenceMatchesState(t *testing.T) {
	t.Parallel()
	t.Run("matching", func(t *testing.T) {
		state := delegatestore.State{
			"dlg_1": &delegatestore.Aggregate{},
			"dlg_2": &delegatestore.Aggregate{},
		}
		evidence := delegateReconcileEvidence{
			shells:    map[string]shellRuntimeLossEvidence{"dlg_1": {}, "dlg_2": {}},
			attention: map[string][]string{"dlg_1": {}, "dlg_2": {}},
		}
		if !delegateReconcileEvidenceMatchesState(evidence, state) {
			t.Fatalf("expected match")
		}
	})
	t.Run("shell count mismatch", func(t *testing.T) {
		state := delegatestore.State{
			"dlg_1": &delegatestore.Aggregate{},
		}
		evidence := delegateReconcileEvidence{
			shells:    map[string]shellRuntimeLossEvidence{"dlg_1": {}, "dlg_2": {}},
			attention: map[string][]string{"dlg_1": {}},
		}
		if delegateReconcileEvidenceMatchesState(evidence, state) {
			t.Fatalf("expected no match for shell count mismatch")
		}
	})
	t.Run("attention count mismatch", func(t *testing.T) {
		state := delegatestore.State{
			"dlg_1": &delegatestore.Aggregate{},
		}
		evidence := delegateReconcileEvidence{
			shells:    map[string]shellRuntimeLossEvidence{"dlg_1": {}},
			attention: map[string][]string{"dlg_1": {}, "dlg_2": {}},
		}
		if delegateReconcileEvidenceMatchesState(evidence, state) {
			t.Fatalf("expected no match for attention count mismatch")
		}
	})
	t.Run("nil aggregate in state", func(t *testing.T) {
		state := delegatestore.State{
			"dlg_1": nil,
		}
		evidence := delegateReconcileEvidence{
			shells:    map[string]shellRuntimeLossEvidence{"dlg_1": {}},
			attention: map[string][]string{"dlg_1": {}},
		}
		if delegateReconcileEvidenceMatchesState(evidence, state) {
			t.Fatalf("expected no match for nil aggregate")
		}
	})
	t.Run("missing shell evidence", func(t *testing.T) {
		state := delegatestore.State{
			"dlg_1": &delegatestore.Aggregate{},
			"dlg_2": &delegatestore.Aggregate{},
		}
		evidence := delegateReconcileEvidence{
			shells:    map[string]shellRuntimeLossEvidence{"dlg_1": {}},
			attention: map[string][]string{"dlg_1": {}, "dlg_2": {}},
		}
		if delegateReconcileEvidenceMatchesState(evidence, state) {
			t.Fatalf("expected no match for missing shell evidence")
		}
	})
	t.Run("missing attention evidence", func(t *testing.T) {
		state := delegatestore.State{
			"dlg_1": &delegatestore.Aggregate{},
			"dlg_2": &delegatestore.Aggregate{},
		}
		evidence := delegateReconcileEvidence{
			shells:    map[string]shellRuntimeLossEvidence{"dlg_1": {}, "dlg_2": {}},
			attention: map[string][]string{"dlg_1": {}},
		}
		if delegateReconcileEvidenceMatchesState(evidence, state) {
			t.Fatalf("expected no match for missing attention evidence")
		}
	})
	t.Run("both empty", func(t *testing.T) {
		if !delegateReconcileEvidenceMatchesState(delegateReconcileEvidence{}, delegatestore.State{}) {
			t.Fatalf("expected match for both empty")
		}
	})
}

func TestDelegateControllerRestartThreeLevelTreeIsProviderFree(t *testing.T) {
	c, path := newDelegateControllerTestHarness(t, 3, 1)
	seedDelegateControllerRunning(t, c, "dlg_parent", "")
	seedDelegateControllerRunning(t, c, "dlg_child", "dlg_parent")
	seedDelegateControllerRunning(t, c, "dlg_grandchild", "dlg_child")
	restarted := reopenDelegateController(t, c, path)
	for _, id := range []string{"dlg_parent", "dlg_child", "dlg_grandchild"} {
		if !restarted.durable[id].CurrentRunOpen {
			t.Fatalf("%s was reconciled before external evidence collection", id)
		}
	}
	evidence, err := collectDelegateReconcileEvidence(restarted.stateDir, restarted.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence: %v", err)
	}
	if _, err := restarted.Reconcile(evidence); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	for _, id := range []string{"dlg_parent", "dlg_child", "dlg_grandchild"} {
		aggregate := restarted.durable[id]
		if aggregate.CurrentRunOpen || aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeFailed || aggregate.LatestOutcome.Reason != "runtime_lost" {
			t.Fatalf("%s restart aggregate = %#v", id, aggregate)
		}
	}
	if len(restarted.live) != 0 {
		t.Fatalf("restart constructed live runtimes: %#v", restarted.live)
	}
}

func TestDelegateControllerRestartRepairsPreparedTerminalOnce(t *testing.T) {
	c, path := newControllerWithRunningDelegate(t, "dlg_target")
	packet := delegateControllerReportedPacket("prepared")
	if _, _, err := c.prepareSettlementForTest(delegateLease{delegateID: "dlg_target", generation: 1}, &packet); err != nil {
		t.Fatalf("BeginRunFinalization: %v", err)
	}
	restarted := reopenDelegateController(t, c, path)
	if aggregate := restarted.durable["dlg_target"]; !aggregate.CurrentRunOpen || aggregate.Phase != delegatestore.PhaseSettling {
		t.Fatalf("prepared run changed before Reconcile: %#v", aggregate)
	}
	if _, err := restarted.Reconcile(emptyDelegateReconcileEvidence(restarted)); err != nil {
		t.Fatalf("first Reconcile: %v", err)
	}
	firstCount := countDelegateRunFinished(t, restarted, "dlg_target")
	if firstCount != 1 || restarted.durable["dlg_target"].LatestOutcome == nil || restarted.durable["dlg_target"].LatestOutcome.Status != delegatestore.OutcomeCompleted {
		t.Fatalf("prepared repair count=%d aggregate=%#v", firstCount, restarted.durable["dlg_target"])
	}
	if _, err := restarted.Reconcile(emptyDelegateReconcileEvidence(restarted)); err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}
	if got := countDelegateRunFinished(t, restarted, "dlg_target"); got != firstCount {
		t.Fatalf("run-finished count after second reconcile = %d, want %d", got, firstCount)
	}
}

// A run that failed and prepared its terminal packet, then lost its process
// before settling, keeps its cause through the restart's repair (#3327): the
// packet's metadata carries the error, and the repaired outcome has it.
func TestDelegateControllerRestartRepairKeepsAFailedRunsError(t *testing.T) {
	c, path := newControllerWithRunningDelegate(t, "dlg_target")
	finish := delegateFinishFromRun(delegateTerminalRunInputs{runErr: errors.New("provider returned 500\nretry-after: 30")})
	if _, _, err := c.prepareSettlementForTest(delegateLease{delegateID: "dlg_target", generation: 1}, finish.packet); err != nil {
		t.Fatalf("BeginRunFinalization: %v", err)
	}
	restarted := reopenDelegateController(t, c, path)
	if _, err := restarted.Reconcile(emptyDelegateReconcileEvidence(restarted)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	outcome := restarted.durable["dlg_target"].LatestOutcome
	if outcome == nil || outcome.Status != delegatestore.OutcomeFailed || outcome.Error != "provider returned 500" {
		t.Fatalf("repaired outcome = %#v, want failed with the run's error", outcome)
	}
}

func TestDelegateControllerRestartCompletesStopBeforeAdmission(t *testing.T) {
	c, path := newControllerWithRunningDelegate(t, "dlg_target")
	requestSeq := appendDelegateControllerStopRequest(t, c, "dlg_target")
	restarted := reopenDelegateController(t, c, path)
	if restarted.stop == nil || restarted.stop.requestSeq != requestSeq {
		t.Fatalf("restored stop = %#v, want request %d", restarted.stop, requestSeq)
	}
	if _, err := restarted.ReserveStart(rootDelegateActor("root-session"), "dlg_target"); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("ReserveStart before reconcile = %v, want busy", err)
	}
	preRepairEvidence := emptyDelegateReconcileEvidence(restarted)
	if _, err := restarted.Reconcile(preRepairEvidence); err != nil {
		t.Fatalf("runtime-loss Reconcile: %v", err)
	}
	if restarted.stop == nil || restarted.durable["dlg_target"].CurrentRunOpen {
		t.Fatalf("runtime repair used pre-repair evidence to complete stop: stop=%#v aggregate=%#v", restarted.stop, restarted.durable["dlg_target"])
	}
	if _, err := restarted.Reconcile(preRepairEvidence); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("pre-repair evidence reuse error = %v, want busy", err)
	}
	if _, err := restarted.Reconcile(emptyDelegateReconcileEvidence(restarted)); err != nil {
		t.Fatalf("fresh Reconcile: %v", err)
	}
	if restarted.stop != nil || restarted.durable["dlg_target"].PendingStopSeq != 0 {
		t.Fatalf("restart stop remained pending: stop=%#v aggregate=%#v", restarted.stop, restarted.durable["dlg_target"])
	}
	if _, err := restarted.ReserveStart(rootDelegateActor("root-session"), "dlg_target"); err != nil {
		t.Fatalf("ReserveStart after completion: %v", err)
	}
}

func TestDelegateControllerReconcileRequiresExactEvidenceSnapshot(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	complete := emptyDelegateReconcileEvidence(c)
	tests := map[string]func(delegateReconcileEvidence) delegateReconcileEvidence{
		"missing shell": func(e delegateReconcileEvidence) delegateReconcileEvidence {
			delete(e.shells, "dlg_target")
			return e
		},
		"missing attention": func(e delegateReconcileEvidence) delegateReconcileEvidence {
			delete(e.attention, "dlg_target")
			return e
		},
		"extra shell": func(e delegateReconcileEvidence) delegateReconcileEvidence {
			e.shells["dlg_extra"] = shellRuntimeLossEvidence{}
			return e
		},
		"extra attention": func(e delegateReconcileEvidence) delegateReconcileEvidence {
			e.attention["dlg_extra"] = nil
			return e
		},
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			evidence := delegateReconcileEvidence{
				evidenceVersion: complete.evidenceVersion,
				shells:          map[string]shellRuntimeLossEvidence{"dlg_target": {}},
				attention:       map[string][]string{"dlg_target": nil},
			}
			if _, err := c.Reconcile(mutate(evidence)); !errors.Is(err, errDelegateTargetBusy) {
				t.Fatalf("Reconcile error = %v, want exact-snapshot rejection", err)
			}
		})
	}
}

func TestDelegateControllerRestartAfterStoppedFinishDoesNotFinishTwice(t *testing.T) {
	c, path := newControllerWithRunningDelegate(t, "dlg_target")
	if _, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target"); err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	if _, err := c.FinishGeneration(delegateLease{delegateID: "dlg_target", generation: 1}, delegateFinish{}); err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	before := countDelegateRunFinished(t, c, "dlg_target")
	restarted := reopenDelegateController(t, c, path)
	if _, err := restarted.Reconcile(emptyDelegateReconcileEvidence(restarted)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if got := countDelegateRunFinished(t, restarted, "dlg_target"); got != before {
		t.Fatalf("restart finished stopped generation twice: before=%d after=%d", before, got)
	}
}

func TestDelegateControllerRestartPreservesStopAdmissionClassificationAfterRunClosure(t *testing.T) {
	c, path := newControllerWithRunningDelegate(t, "dlg_target")
	first, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	if _, err := c.FinishGeneration(delegateLease{delegateID: "dlg_target", generation: 1}, delegateFinish{}); err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	restarted := reopenDelegateController(t, c, path)
	second, _, _, err := restarted.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("retry restored StopSubtree: %v", err)
	}
	if second.requestSeq != first.requestSeq || second.previousLifecycle != delegateLifecycleRunning || second.outcome != "cancelled_by_request" {
		t.Fatalf("restored stop classification = %#v, want request %d running/cancelled_by_request", second, first.requestSeq)
	}
}

func TestDelegateControllerRestartPreservesSubtreeStopAdmissionClassification(t *testing.T) {
	c, path := newDelegateControllerTestHarness(t, 2, 1)
	seedDelegateControllerIdle(t, c, "dlg_parent", "")
	seedDelegateControllerRunning(t, c, "dlg_child", "dlg_parent")

	first, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_parent")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	if first.previousLifecycle != delegateLifecycleIdle || first.outcome != "cancelled_by_request" {
		t.Fatalf("stop classification = %#v, want idle/cancelled_by_request", first)
	}

	restarted := reopenDelegateController(t, c, path)
	second, _, _, err := restarted.StopSubtree(rootDelegateActor("root-session"), "dlg_parent")
	if err != nil {
		t.Fatalf("retry restored StopSubtree: %v", err)
	}
	if second.requestSeq != first.requestSeq || second.previousLifecycle != delegateLifecycleIdle || second.outcome != "cancelled_by_request" {
		t.Fatalf("restored stop classification = %#v, want request %d idle/cancelled_by_request", second, first.requestSeq)
	}
}

func TestDelegateControllerRestartCleansAttentionWithoutRuntime(t *testing.T) {
	c, path := newControllerWithIdleDelegate(t, "dlg_target")
	requestSeq := appendDelegateControllerStopRequest(t, c, "dlg_target")
	writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg_target", "attention-1")
	restarted := reopenDelegateController(t, c, path)
	requirements := restarted.ReconcileRequirements()
	evidence, err := collectDelegateReconcileEvidence(restarted.stateDir, requirements)
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence: %v", err)
	}
	if got := evidence.attention["dlg_target"]; len(got) != 1 || got[0] != "attention-1" {
		t.Fatalf("pending attention = %#v", got)
	}
	plans, err := restarted.Reconcile(evidence)
	if err != nil || len(plans.attention) != 1 || plans.attention[0].runtime != nil {
		t.Fatalf("cold attention plans = %#v err=%v", plans.attention, err)
	}
	appendColdAttentionResolutionMarker(t, transcriptPath(restarted.stateDir, "child-dlg_target"), "child-dlg_target", "attention-1", attentionfold.Discarded, 0)
	if _, err := restarted.ReportAttentionResolved(requestSeq, evidence.evidenceVersion, "dlg_target", "attention-1", attentionfold.Discarded, nil); err != nil {
		t.Fatalf("ReportAttentionResolved: %v", err)
	}
	evidence, err = collectDelegateReconcileEvidence(restarted.stateDir, restarted.ReconcileRequirements())
	if err != nil {
		t.Fatalf("recollect evidence: %v", err)
	}
	if _, err := restarted.Reconcile(evidence); err != nil {
		t.Fatalf("final Reconcile: %v", err)
	}
	if restarted.stop != nil {
		t.Fatalf("stop remained after attention cleanup: %#v", restarted.stop)
	}
}

func TestDelegateControllerRestartRepairsDescendantShellBeforeStopCompletion(t *testing.T) {
	c, path := newDelegateControllerTestHarness(t, 2, 1)
	seedDelegateControllerIdle(t, c, "dlg_parent", "")
	seedDelegateControllerIdle(t, c, "dlg_child", "dlg_parent")
	appendDelegateControllerStopRequest(t, c, "dlg_parent")
	shellPath := filepath.Join(jobsDir(c.stateDir, "child-dlg_child"), "jobs.jsonl")
	seedDelegateShellStoreAt(t, shellPath)
	restarted := reopenDelegateController(t, c, path)
	evidence, err := collectDelegateReconcileEvidence(restarted.stateDir, restarted.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence: %v", err)
	}
	plans, err := restarted.Reconcile(evidence)
	if err != nil || len(plans.shellRepairs) != 1 {
		t.Fatalf("shell repair plans = %#v err=%v", plans.shellRepairs, err)
	}
	if restarted.stop == nil {
		t.Fatal("stop completed before shell repair")
	}
	if err := executeDelegateShellRepair(plans.shellRepairs[0], time.Unix(20, 0).UTC()); err != nil {
		t.Fatalf("executeDelegateShellRepair: %v", err)
	}
	evidence, err = collectDelegateReconcileEvidence(restarted.stateDir, restarted.ReconcileRequirements())
	if err != nil {
		t.Fatalf("recollect: %v", err)
	}
	if _, err := restarted.Reconcile(evidence); err != nil {
		t.Fatalf("final Reconcile: %v", err)
	}
	if restarted.stop != nil {
		t.Fatalf("stop remained after shell repair: %#v", restarted.stop)
	}
}

func TestDelegateControllerReconcileRejectsStaleExternalEvidence(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	seedDelegateControllerDelivery(t, c, "dlg_target")
	evidence := emptyDelegateReconcileEvidence(c)
	plan := c.ReplayDeliveries()[0]
	token, admitted, err := c.BeginDelivery(plan)
	if err != nil || !admitted {
		t.Fatalf("BeginDelivery = admitted:%t err:%v", admitted, err)
	}
	if _, err := c.Reconcile(evidence); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("stale Reconcile error = %v, want busy", err)
	}
	if _, err := c.CompleteDelivery(token, false); err != nil {
		t.Fatalf("CompleteDelivery: %v", err)
	}
}

func TestDelegateControllerRestartPreservesOrderedDeliveries(t *testing.T) {
	c, path := newDelegateControllerTestHarness(t, 2, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	seedDelegateControllerDelivery(t, c, "dlg_target")
	seedDelegateControllerDelivery(t, c, "dlg_target")
	restarted := reopenDelegateController(t, c, path)
	plans := restarted.ReplayDeliveries()
	if len(plans) != 1 || plans[0].deliveryID != "dlg_target/delivery/1" {
		t.Fatalf("restart delivery head = %#v", plans)
	}
	token, admitted, err := restarted.BeginDelivery(plans[0])
	if err != nil || !admitted {
		t.Fatalf("BeginDelivery = admitted:%t err:%v", admitted, err)
	}
	next, err := restarted.CompleteDelivery(token, true)
	if err != nil || len(next.deliveries) != 1 || next.deliveries[0].deliveryID != "dlg_target/delivery/2" {
		t.Fatalf("next ordered delivery = %#v err=%v", next.deliveries, err)
	}
}

func TestDelegateControllerRestartDefersExternalStopDeliveryUntilCompletion(t *testing.T) {
	c, path := newControllerWithIdleDelegate(t, "dlg_target")
	seedDelegateControllerDelivery(t, c, "dlg_target")
	appendDelegateControllerStopRequest(t, c, "dlg_target")
	restarted := reopenDelegateController(t, c, path)
	if plans := restarted.ReplayDeliveries(); len(plans) != 0 {
		t.Fatalf("delivery replayed before stop completion: %#v", plans)
	}
	plans, err := restarted.Reconcile(emptyDelegateReconcileEvidence(restarted))
	if err != nil || len(plans.deliveries) != 1 {
		t.Fatalf("completion deliveries = %#v err=%v", plans.deliveries, err)
	}
}

func TestDelegateControllerRestartIdleStopFencesQueuedCoveredDelivery(t *testing.T) {
	c, path := newDelegateControllerTestHarness(t, 2, 1)
	seedDelegateControllerIdle(t, c, "dlg_parent", "")
	seedDelegateControllerIdle(t, c, "dlg_child", "dlg_parent")
	seedDelegateControllerDelivery(t, c, "dlg_child")
	appendDelegateControllerStopRequest(t, c, "dlg_parent")
	restarted := reopenDelegateController(t, c, path)
	plans, err := restarted.Reconcile(emptyDelegateReconcileEvidence(restarted))
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(plans.deliveries) != 0 || len(restarted.durable["dlg_child"].PendingDeliveries) != 0 {
		t.Fatalf("covered delivery survived restart stop: plans=%#v pending=%#v", plans.deliveries, restarted.durable["dlg_child"].PendingDeliveries)
	}
}

func TestDelegateControllerRestartCannotCollideStopOrDeliveryIdentity(t *testing.T) {
	c, path := newControllerWithIdleDelegate(t, "dlg_target")
	seedDelegateControllerDelivery(t, c, "dlg_target")
	firstSeq := appendDelegateControllerStopRequest(t, c, "dlg_target")
	restarted := reopenDelegateController(t, c, path)
	plans, err := restarted.Reconcile(emptyDelegateReconcileEvidence(restarted))
	if err != nil || len(plans.deliveries) != 1 {
		t.Fatalf("Reconcile: plans=%#v err=%v", plans.deliveries, err)
	}
	token, admitted, err := restarted.BeginDelivery(plans.deliveries[0])
	if err != nil || !admitted || token.deliveryID == "" || token.processID == 0 {
		t.Fatalf("delivery token = %#v admitted=%t err=%v", token, admitted, err)
	}
	if _, err := restarted.CompleteDelivery(token, false); err != nil {
		t.Fatalf("CompleteDelivery: %v", err)
	}
	second, _, _, err := restarted.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("second StopSubtree: %v", err)
	}
	if second.requestSeq <= firstSeq {
		t.Fatalf("new stop seq = %d, want > %d", second.requestSeq, firstSeq)
	}
}

// TestReplayDeliveries covers the ReplayDeliveries method.
func TestReplayDeliveries(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	deliveries := c.ReplayDeliveries()
	// Should return empty slice for a delegate with no deliveries.
	if deliveries == nil {
		t.Fatal("expected non-nil slice")
	}
}

// Settlement recovery needs only the durable log, root identity and clock.
func reopenSettlingDelegateController(t *testing.T, c *delegateTreeController, path string) *delegateTreeController {
	t.Helper()
	if err := c.store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	reopened, err := delegatestore.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	restarted, err := openDelegateTreeController(delegateTreeControllerConfig{store: reopened, rootSessionID: "root-session", now: c.now})
	if err != nil {
		t.Fatalf("openDelegateTreeController: %v", err)
	}
	return restarted
}

func TestDelegateControllerCrashAfterNormalSettlementFinishesPreparedOnce(t *testing.T) {
	c, path := newControllerWithRunningDelegate(t, "dlg_target")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	if _, _, err := c.prepareSettlementForTest(lease, nil); err != nil {
		t.Fatalf("BeginRunFinalization: %v", err)
	}
	restarted := reopenSettlingDelegateController(t, c, path)
	if _, err := restarted.Reconcile(emptyDelegateReconcileEvidence(restarted)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	aggregate := restarted.durable["dlg_target"]
	if aggregate.Phase != delegatestore.PhaseIdle || aggregate.CurrentRunOpen || aggregate.PreparedTerminal != nil || len(aggregate.PendingDeliveries) != 1 {
		t.Fatalf("reconciled aggregate = %#v", aggregate)
	}
	raw := readDelegateControllerFile(t, path)
	if got := bytes.Count(raw, []byte(`"delegate_terminal_prepared"`)); got != 1 {
		t.Fatalf("terminal-prepared event count = %d, want 1\n%s", got, raw)
	}
}

func TestDelegateControllerCrashAfterReportedSettlementPreservesPacket(t *testing.T) {
	c, path := newControllerWithRunningDelegate(t, "dlg_target")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	want := delegateControllerReportedPacket("accepted")
	if _, _, err := c.prepareSettlementForTest(lease, &want); err != nil {
		t.Fatalf("BeginRunFinalization: %v", err)
	}
	restarted := reopenSettlingDelegateController(t, c, path)
	if _, err := restarted.Reconcile(emptyDelegateReconcileEvidence(restarted)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	aggregate := restarted.durable["dlg_target"]
	if len(aggregate.PendingDeliveries) != 1 || !reflect.DeepEqual(aggregate.PendingDeliveries[0].Packet, want) {
		t.Fatalf("reported crash delivery = %#v, want %#v", aggregate.PendingDeliveries, want)
	}
}

func TestDelegateControllerRestartFinishesEachPreparedPacketShape(t *testing.T) {
	tests := []struct {
		name            string
		packet          *delegatestore.TerminalPacket
		wantPacket      delegatestore.TerminalPacket
		wantOutcome     delegatestore.OutcomeStatus
		wantReason      string
		wantDisposition delegatestore.RunDisposition
	}{
		{
			name: "reported",
			packet: func() *delegatestore.TerminalPacket {
				packet := delegateControllerReportedPacket("accepted")
				return &packet
			}(),
			wantPacket:      delegateControllerReportedPacket("accepted"),
			wantOutcome:     delegatestore.OutcomeCompleted,
			wantDisposition: delegatestore.DispositionReported,
		},
		{
			name:            "missing terminal",
			wantPacket:      delegateMissingTerminalPacket(),
			wantOutcome:     delegatestore.OutcomeFailed,
			wantReason:      "missing_terminal",
			wantDisposition: delegatestore.DispositionTerminalError,
		},
		{
			name: "terminal error",
			packet: func() *delegatestore.TerminalPacket {
				packet := delegateTerminalErrorPacket("provider rejected request")
				return &packet
			}(),
			wantPacket:      delegateTerminalErrorPacket("provider rejected request"),
			wantOutcome:     delegatestore.OutcomeFailed,
			wantReason:      "terminal_error",
			wantDisposition: delegatestore.DispositionTerminalError,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			c, path := newControllerWithRunningDelegate(t, "dlg_target")
			lease := delegateLease{delegateID: "dlg_target", generation: 1}
			if _, _, err := c.prepareSettlementForTest(lease, test.packet); err != nil {
				t.Fatalf("BeginRunFinalization: %v", err)
			}
			restarted := reopenSettlingDelegateController(t, c, path)
			if _, err := restarted.Reconcile(emptyDelegateReconcileEvidence(restarted)); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			aggregate := restarted.durable["dlg_target"]
			if aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != test.wantOutcome || aggregate.LatestOutcome.Reason != test.wantReason {
				t.Fatalf("restart outcome = %#v, want status=%q reason=%q", aggregate.LatestOutcome, test.wantOutcome, test.wantReason)
			}
			if len(aggregate.PendingDeliveries) != 1 || !reflect.DeepEqual(aggregate.PendingDeliveries[0].Packet, test.wantPacket) {
				t.Fatalf("restart delivery = %#v, want packet %#v", aggregate.PendingDeliveries, test.wantPacket)
			}
			if finish := latestDelegateControllerRunFinished(t, restarted, "dlg_target"); finish.Disposition != test.wantDisposition {
				t.Fatalf("restart disposition = %q, want %q", finish.Disposition, test.wantDisposition)
			}
		})
	}
}

func TestDelegateControllerRestartStoppingFinishUsesCanonicalPacket(t *testing.T) {
	live, _ := newControllerWithRunningDelegate(t, "dlg_live")
	liveLease := delegateLease{delegateID: "dlg_live", generation: 1}
	liveDiagnostic := delegateControllerReportedPacket("live diagnostic")
	if _, _, err := live.prepareSettlementForTest(liveLease, &liveDiagnostic); err != nil {
		t.Fatalf("live BeginRunFinalization: %v", err)
	}
	appendDelegateControllerStopRequest(t, live, "dlg_live")
	if _, err := live.FinishGeneration(liveLease, delegateFinish{outcome: delegatestore.OutcomeCompleted}); err != nil {
		t.Fatalf("live FinishGeneration: %v", err)
	}
	liveAggregate := live.durable["dlg_live"]
	if len(liveAggregate.PendingDeliveries) != 1 {
		t.Fatalf("live pending deliveries = %#v, want one", liveAggregate.PendingDeliveries)
	}

	restarting, path := newControllerWithRunningDelegate(t, "dlg_restart")
	restartLease := delegateLease{delegateID: "dlg_restart", generation: 1}
	restartDiagnostic := delegateControllerReportedPacket("restart diagnostic")
	if _, _, err := restarting.prepareSettlementForTest(restartLease, &restartDiagnostic); err != nil {
		t.Fatalf("restart BeginRunFinalization: %v", err)
	}
	appendDelegateControllerStopRequest(t, restarting, "dlg_restart")
	restarted := reopenSettlingDelegateController(t, restarting, path)
	evidence := emptyDelegateReconcileEvidence(restarted)
	evidence.attention["dlg_restart"] = []string{"hold-stop-open"}
	if _, err := restarted.Reconcile(evidence); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	restartedAggregate := restarted.durable["dlg_restart"]
	if len(restartedAggregate.PendingDeliveries) != 1 {
		t.Fatalf("restart pending deliveries = %#v, want one", restartedAggregate.PendingDeliveries)
	}
	if got, want := restartedAggregate.PendingDeliveries[0].Packet, liveAggregate.PendingDeliveries[0].Packet; !reflect.DeepEqual(got, want) {
		t.Fatalf("restart stopped packet = %#v, want live canonical packet %#v", got, want)
	}
	if !reflect.DeepEqual(liveAggregate.PreparedTerminal, &liveDiagnostic) || !reflect.DeepEqual(restartedAggregate.PreparedTerminal, &restartDiagnostic) {
		t.Fatalf("prepared diagnostics changed: live=%#v restart=%#v", liveAggregate.PreparedTerminal, restartedAggregate.PreparedTerminal)
	}
	for name, aggregate := range map[string]*delegatestore.Aggregate{"live": liveAggregate, "restart": restartedAggregate} {
		if aggregate.Phase != delegatestore.PhaseStopping || aggregate.CurrentRunOpen || aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeStopped || aggregate.LatestOutcome.Reason != "stopped_by_parent" {
			t.Fatalf("%s stopped aggregate = %#v", name, aggregate)
		}
	}
}

func TestDelegateControllerCrashBeforeCreateCommitLeavesNoChildArtifacts(t *testing.T) {
	c, path := newDelegateControllerTestHarness(t, 1, 1)
	reservation, err := c.ReserveCreate(rootDelegateActor("root-session"), delegateControllerCreateDescriptor())
	if err != nil {
		t.Fatalf("ReserveCreate: %v", err)
	}
	assertDelegateControllerPathAbsent(t, reservation.transcriptPath)
	assertDelegateControllerPathAbsent(t, reservation.worktreePath)
	restarted := reopenDelegateController(t, c, path)
	if len(restarted.durable) != 0 || len(restarted.live) != 0 {
		t.Fatalf("pre-commit reservation survived restart: durable=%#v live=%#v", restarted.durable, restarted.live)
	}
	assertDelegateControllerPathAbsent(t, reservation.transcriptPath)
	assertDelegateControllerPathAbsent(t, reservation.worktreePath)
}

func TestDelegateControllerCrashAfterCreateCommitReconcilesOwnedPartialArtifacts(t *testing.T) {
	c, path := newDelegateControllerTestHarness(t, 1, 1)
	reservation, err := c.ReserveCreate(rootDelegateActor("root-session"), delegateControllerCreateDescriptor())
	if err != nil {
		t.Fatalf("ReserveCreate: %v", err)
	}
	started, err := c.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	if got := c.durable[started.lease.delegateID].Descriptor; got.TranscriptRef != reservation.descriptor.TranscriptRef || got.WorkingDir != reservation.worktreePath {
		t.Fatalf("committed descriptor = %#v, want reserved deterministic paths", got)
	}
	assertDelegateControllerPathAbsent(t, reservation.transcriptPath)
	assertDelegateControllerPathAbsent(t, reservation.worktreePath)
	restarted := reopenDelegateController(t, c, path)
	if _, err := restarted.Reconcile(emptyDelegateReconcileEvidence(restarted)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	aggregate := restarted.durable[started.lease.delegateID]
	if aggregate == nil || aggregate.Phase != delegatestore.PhaseIdle || aggregate.CurrentRunOpen {
		t.Fatalf("reconciled aggregate = %#v, want idle closed run", aggregate)
	}
	if aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeFailed || aggregate.LatestOutcome.Reason != "runtime_lost" {
		t.Fatalf("reconciled outcome = %#v, want failed/runtime_lost", aggregate.LatestOutcome)
	}
	if aggregate.Descriptor.TranscriptRef != reservation.descriptor.TranscriptRef || aggregate.Descriptor.WorkingDir != reservation.worktreePath {
		t.Fatalf("reconciled descriptor lost path ownership: %#v", aggregate.Descriptor)
	}
	events, err := restarted.store.Load()
	if err != nil {
		t.Fatalf("Load restarted store: %v", err)
	}
	folded, err := delegatestore.Fold(events)
	if err != nil {
		t.Fatalf("Fold restarted store: %v", err)
	}
	if !reflect.DeepEqual(folded, restarted.durable) {
		t.Fatalf("persisted fold differs from controller durable:\n got %#v\nwant %#v", folded, restarted.durable)
	}
}

func assertDelegateControllerPathAbsent(t *testing.T, path string) {
	t.Helper()
	if path == "" {
		t.Fatal("expected a deterministic non-empty path")
	}
	if _, err := os.Lstat(filepath.Clean(path)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("path %s exists or has unexpected error: %v", path, err)
	}
}
