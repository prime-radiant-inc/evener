package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/children"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/internal/testwait"
)

func TestDelegateControllerFinishGenerationUsesCanonicalAtomicTerminalBatch(t *testing.T) {
	c, path := newControllerWithIdleDelegate(t, "dlg_target")
	started := commitDelegateControllerStart(t, c, "dlg_target")
	if _, err := c.FinishGeneration(started.lease, delegateFinish{outcome: delegatestore.OutcomeFailed, reason: "construction_failed"}); err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	raw := readDelegateControllerFile(t, path)
	lines := bytes.Split(bytes.TrimSuffix(raw, []byte{'\n'}), []byte{'\n'})
	if len(lines) != 4 || !bytes.Contains(lines[3], []byte(`"delegate_terminal_prepared"`)) || !bytes.Contains(lines[3], []byte(`"delegate_run_finished"`)) {
		t.Fatalf("finish batch is not canonical terminal+finish:\n%s", raw)
	}
}

func TestDelegateControllerFinishGenerationEscapesArbitraryReasonAsJSON(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	started := commitDelegateControllerStart(t, c, "dlg_target")
	reason := "construction failed: \x01"
	plan, err := c.FinishGeneration(started.lease, delegateFinish{outcome: delegatestore.OutcomeFailed, reason: reason})
	if err != nil {
		t.Fatalf("FinishGeneration arbitrary reason: %v", err)
	}
	if got := plan.updates[0].rows[0].lastOutcome; got == nil || got.Reason != reason {
		t.Fatalf("last outcome = %#v, want exact reason %q", got, reason)
	}
}

func TestDelegateControllerNormalSettlementDefersEarlierSteer(t *testing.T) {
	c, _ := newControllerWithSteerRuntime(t)
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	if _, err := c.Steer(context.Background(), rootDelegateActor("root-session"), "dlg_target", "earlier"); err != nil {
		t.Fatalf("Steer: %v", err)
	}

	continueRun, plans, err := c.prepareSettlementForTest(lease, nil)
	if err != nil {
		t.Fatalf("BeginRunFinalization: %v", err)
	}
	if !continueRun || len(plans.updates) != 0 || c.durable["dlg_target"].Phase != delegatestore.PhaseRunning || c.durable["dlg_target"].PreparedTerminal != nil {
		t.Fatalf("settlement with earlier steer = continue:%t plans:%#v aggregate:%#v", continueRun, plans, c.durable["dlg_target"])
	}
}

func TestDelegateControllerCommunicateSettlementDefersEarlierSteer(t *testing.T) {
	c, _ := newControllerWithSteerRuntime(t)
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	if _, err := c.Steer(context.Background(), rootDelegateActor("root-session"), "dlg_target", "earlier"); err != nil {
		t.Fatalf("Steer: %v", err)
	}
	packet := delegateControllerReportedPacket("must defer")

	continueRun, plans, err := c.prepareSettlementForTest(lease, &packet)
	if err != nil {
		t.Fatalf("BeginRunFinalization: %v", err)
	}
	if !continueRun || len(plans.updates) != 0 || c.durable["dlg_target"].PreparedTerminal != nil {
		t.Fatalf("communicate settlement with earlier steer = continue:%t plans:%#v aggregate:%#v", continueRun, plans, c.durable["dlg_target"])
	}
}

func TestDelegateControllerSettlementClaimFencesNewWorkUntilPreparation(t *testing.T) {
	c, _ := newControllerWithSteerRuntime(t)
	lease := delegateLease{delegateID: "dlg_target", generation: 1}

	claim, continueRun, err := c.BeginRunFinalization(lease, delegateSettlementOrdinary, nil)
	if err != nil {
		t.Fatalf("BeginRunFinalization: %v", err)
	}
	if claim == nil || continueRun {
		t.Fatalf("BeginRunFinalization = claim:%#v continue:%t, want claim", claim, continueRun)
	}
	aggregate := c.durable[lease.delegateID]
	if aggregate.Phase != delegatestore.PhaseRunning || aggregate.PreparedTerminal != nil {
		t.Fatalf("claimed settlement changed durable state: %#v", aggregate)
	}
	if _, err := c.BeginSteerPersistence(rootDelegateActor("root-session"), lease.delegateID); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("BeginSteerPersistence after settlement claim error = %v, want target busy", err)
	}
	if _, err := c.BeginModelRequest(lease); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("BeginModelRequest after settlement claim error = %v, want target busy", err)
	}
	packet := delegateControllerReportedPacket("sampled after cleanup")
	plans, err := c.CompleteSettlement(claim, &packet)
	if err != nil {
		t.Fatalf("CompleteSettlement: %v", err)
	}
	aggregate = c.durable[lease.delegateID]
	if len(plans.updates) != 1 || aggregate.Phase != delegatestore.PhaseSettling || !reflect.DeepEqual(aggregate.PreparedTerminal, &packet) {
		t.Fatalf("completed settlement = plans:%#v aggregate:%#v", plans, aggregate)
	}
}

func TestDelegateControllerNormalSettlementPreparesMissingTerminal(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}

	continueRun, plans, err := c.prepareSettlementForTest(lease, nil)
	if err != nil {
		t.Fatalf("BeginRunFinalization: %v", err)
	}
	aggregate := c.durable["dlg_target"]
	if continueRun || len(plans.updates) != 1 || aggregate.Phase != delegatestore.PhaseSettling || aggregate.PreparedTerminal == nil || aggregate.PreparedTerminal.Kind != delegatestore.PacketTerminalError {
		t.Fatalf("missing-terminal settlement = continue:%t plans:%#v aggregate:%#v", continueRun, plans, aggregate)
	}
	if got := string(aggregate.PreparedTerminal.Message); got != `"delegate completed without an accepted communicate result"` {
		t.Fatalf("missing-terminal message = %s", got)
	}
}

func TestDelegateControllerSettlingReportedPacketOverridesLaterRuntimeError(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	wantPacket := delegateControllerReportedPacket("accepted before runtime error")
	if _, _, err := c.prepareSettlementForTest(lease, &wantPacket); err != nil {
		t.Fatalf("BeginRunFinalization: %v", err)
	}
	endedAt := time.Unix(250, 0).UTC()
	misleadingPacket := delegatetree.TerminalErrorPacket("late runtime error")
	plans, err := c.FinishGeneration(lease, delegateFinish{
		outcome:     delegatestore.OutcomeFailed,
		disposition: delegatestore.DispositionTerminalError,
		reason:      "late_runtime_error",
		packet:      &misleadingPacket,
		endedAt:     endedAt,
	})
	if err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	aggregate := c.durable["dlg_target"]
	if aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeCompleted || aggregate.LatestOutcome.Reason != "" || !aggregate.LatestOutcome.EndedAt.Equal(endedAt) {
		t.Fatalf("reported prepared outcome = %#v, want completed at supplied end time", aggregate.LatestOutcome)
	}
	if len(plans.deliveries) != 1 || len(aggregate.PendingDeliveries) != 1 || !reflect.DeepEqual(aggregate.PendingDeliveries[0].Packet, wantPacket) {
		t.Fatalf("reported prepared delivery plans=%#v pending=%#v", plans, aggregate.PendingDeliveries)
	}
	if finish := latestDelegateControllerRunFinished(t, c, "dlg_target"); finish.Disposition != delegatestore.DispositionReported {
		t.Fatalf("reported prepared disposition = %q", finish.Disposition)
	}
}

func TestDelegateControllerSettlingMissingPacketOverridesMisleadingFinish(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	if _, _, err := c.prepareSettlementForTest(lease, nil); err != nil {
		t.Fatalf("BeginRunFinalization: %v", err)
	}
	endedAt := time.Unix(251, 0).UTC()
	plans, err := c.FinishGeneration(lease, delegateFinish{
		outcome:     delegatestore.OutcomeCompleted,
		disposition: delegatestore.DispositionReported,
		reason:      "misleading_success",
		packet:      &delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Message: json.RawMessage(`"ignore me"`)},
		endedAt:     endedAt,
	})
	if err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	aggregate := c.durable["dlg_target"]
	if aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeFailed || aggregate.LatestOutcome.Reason != "missing_terminal" || !aggregate.LatestOutcome.EndedAt.Equal(endedAt) {
		t.Fatalf("missing prepared outcome = %#v", aggregate.LatestOutcome)
	}
	if len(plans.deliveries) != 1 || len(aggregate.PendingDeliveries) != 1 || !delegatetree.IsMissingTerminalPacket(aggregate.PendingDeliveries[0].Packet) {
		t.Fatalf("missing prepared delivery plans=%#v pending=%#v", plans, aggregate.PendingDeliveries)
	}
	if finish := latestDelegateControllerRunFinished(t, c, "dlg_target"); finish.Disposition != delegatestore.DispositionTerminalError {
		t.Fatalf("missing prepared disposition = %q", finish.Disposition)
	}
}

func TestDelegateControllerFatalFinishPreparesAndFinishesAtomically(t *testing.T) {
	c, path := newControllerWithRunningDelegate(t, "dlg_target")
	before := bytes.Count(readDelegateControllerFile(t, path), []byte{'\n'})

	plans, err := c.FinishGeneration(delegateLease{delegateID: "dlg_target", generation: 1}, delegateFinish{
		outcome: delegatestore.OutcomeFailed,
		reason:  "provider_failed",
	})
	if err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	raw := readDelegateControllerFile(t, path)
	after := bytes.Count(raw, []byte{'\n'})
	if after != before+1 || !bytes.Contains(raw, []byte(`"delegate_terminal_prepared"`)) || !bytes.Contains(raw, []byte(`"delegate_run_finished"`)) {
		t.Fatalf("fatal finish was not one prepare+finish batch:\n%s", raw)
	}
	if len(plans.updates) != 1 || len(plans.deliveries) != 1 {
		t.Fatalf("fatal finish plans = %#v", plans)
	}
}

func TestDelegateControllerTerminalPreparedAppendFailureKeepsRunning(t *testing.T) {
	c, path := newControllerWithRunningDelegate(t, "dlg_target")
	attachDelegateSteerRuntime(t, c, "dlg_target", afero.NewMemMapFs())
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	claim, continueRun, err := c.BeginRunFinalization(lease, delegateSettlementOrdinary, nil)
	if err != nil || continueRun || claim == nil {
		t.Fatalf("BeginRunFinalization = claim:%#v continue:%t err:%v", claim, continueRun, err)
	}
	before := readDelegateControllerFile(t, path)
	if err := c.store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	plans, err := c.CompleteSettlement(claim, nil)
	if err == nil {
		t.Fatal("CompleteSettlement succeeded after store close")
	}
	aggregate := c.durable["dlg_target"]
	if len(plans.updates) != 0 || aggregate.Phase != delegatestore.PhaseRunning || aggregate.PreparedTerminal != nil {
		t.Fatalf("failed settlement mutated state = plans:%#v aggregate:%#v", plans, aggregate)
	}
	if got := readDelegateControllerFile(t, path); !bytes.Equal(got, before) {
		t.Fatalf("failed settlement changed bytes:\n got %q\nwant %q", got, before)
	}
	c.mu.Lock()
	claimRetained := c.hasSettlementClaimLocked(lease)
	c.mu.Unlock()
	if !claimRetained {
		t.Fatal("failed settlement released its admission fence")
	}
	if _, err := c.BeginSteerPersistence(rootDelegateActor("root-session"), lease.delegateID); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("BeginSteerPersistence after failed settlement error = %v, want target busy", err)
	}
	if _, err := c.BeginModelRequest(lease); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("BeginModelRequest after failed settlement error = %v, want target busy", err)
	}

	reopened, err := delegatestore.Open(path)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	c.mu.Lock()
	c.store = reopened
	c.mu.Unlock()
	result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), lease.delegateID)
	if err != nil {
		t.Fatalf("StopSubtree after failed settlement: %v", err)
	}
	c.mu.Lock()
	runtime := c.live[lease.delegateID].binding.Runtime()
	c.mu.Unlock()
	reportFinalizeTailDone(t, c, lease, runtime)
	c.mu.Lock()
	claimRetained = c.hasSettlementClaimLocked(lease)
	c.mu.Unlock()
	if !claimRetained {
		t.Fatal("durable stop released failed settlement claim before recovery fsync")
	}
	if _, err := c.Reconcile(emptyDelegateReconcileEvidence(c)); err != nil {
		t.Fatalf("Reconcile failed settlement: %v", err)
	}
	c.mu.Lock()
	claimRetained = c.hasSettlementClaimLocked(lease)
	c.mu.Unlock()
	if claimRetained {
		t.Fatal("successful stopped finish retained failed settlement claim")
	}
	if _, err := c.Reconcile(emptyDelegateReconcileEvidence(c)); err != nil {
		t.Fatalf("Reconcile stop completion: %v", err)
	}
	select {
	case <-result.done:
	default:
		t.Fatal("stop remained pending after failed settlement recovery")
	}
}

func TestDelegateControllerStopOverridesPreparedNormalPacket(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	packet := delegateControllerReportedPacket("normal")
	if _, _, err := c.prepareSettlementForTest(lease, &packet); err != nil {
		t.Fatalf("BeginRunFinalization: %v", err)
	}
	requestSeq := appendDelegateControllerStopRequest(t, c, "dlg_target")

	plans, err := c.FinishGeneration(lease, delegateFinish{outcome: delegatestore.OutcomeCompleted, disposition: delegatestore.DispositionReported})
	if err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	aggregate := c.durable["dlg_target"]
	if aggregate.Phase != delegatestore.PhaseStopping || aggregate.PendingStopSeq != requestSeq || aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeStopped || !reflect.DeepEqual(aggregate.PreparedTerminal, &packet) {
		t.Fatalf("stop-selected finish aggregate = %#v", aggregate)
	}
	if len(plans.deliveries) != 0 || len(aggregate.PendingDeliveries) != 1 || aggregate.PendingDeliveries[0].Packet.Kind != delegatestore.PacketTerminalError {
		t.Fatalf("stop-selected delivery state plans=%#v aggregate=%#v", plans, aggregate)
	}
}

func TestDelegateControllerStoppedFinishRemainsStoppingWithDiagnostic(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	packet := delegateControllerReportedPacket("diagnostic")
	if _, _, err := c.prepareSettlementForTest(lease, &packet); err != nil {
		t.Fatalf("BeginRunFinalization: %v", err)
	}
	appendDelegateControllerStopRequest(t, c, "dlg_target")
	if _, err := c.FinishGeneration(lease, delegateFinish{outcome: delegatestore.OutcomeCancelled, reason: "cancelled"}); err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	aggregate := c.durable["dlg_target"]
	if aggregate.Phase != delegatestore.PhaseStopping || aggregate.CurrentRunOpen || !reflect.DeepEqual(aggregate.PreparedTerminal, &packet) {
		t.Fatalf("stopped finish discarded diagnostic or left stopping: %#v", aggregate)
	}
}

func TestDelegateControllerStopCompletedClearsPreparedDiagnostic(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	packet := delegateControllerReportedPacket("diagnostic")
	if _, _, err := c.prepareSettlementForTest(lease, &packet); err != nil {
		t.Fatalf("BeginRunFinalization: %v", err)
	}
	requestSeq := appendDelegateControllerStopRequest(t, c, "dlg_target")
	if _, err := c.FinishGeneration(lease, delegateFinish{outcome: delegatestore.OutcomeCancelled, reason: "cancelled"}); err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	c.mu.Lock()
	_, err := c.appendLocked(delegatestore.Event{
		Kind:       delegatestore.EventDelegateSubtreeStopCompleted,
		DelegateID: "dlg_target",
		SubtreeStopCompleted: &delegatestore.SubtreeStopCompleted{
			RequestSeq: requestSeq,
		},
	})
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("append stop completion: %v", err)
	}
	aggregate := c.durable["dlg_target"]
	if aggregate.Phase != delegatestore.PhaseIdle || aggregate.PreparedTerminal != nil || aggregate.PendingStopSeq != 0 {
		t.Fatalf("stop-completed aggregate = %#v", aggregate)
	}
}

func TestDelegateControllerFinishNoActionRequiresExactEligibleClaim(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	claim := eligibleDelegateNoActionClaim(t, c, "dlg_target")
	fallback := delegateFinishFromRun(delegateTerminalRunInputs{result: "bare attention response"})
	prepared, err := c.prepareNoAction(claim, fallback)
	if err != nil {
		t.Fatalf("prepareNoAction: %v", err)
	}
	if !prepared {
		t.Fatal("prepareNoAction rejected exact eligible claim")
	}
	plans, err := c.FinishNoAction(claim, "")
	if err != nil {
		t.Fatalf("FinishNoAction: %v", err)
	}
	aggregate := c.durable["dlg_target"]
	finished := latestDelegateControllerRunFinished(t, c, "dlg_target")
	if len(plans.deliveries) != 0 || len(aggregate.PendingDeliveries) != 0 || aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeCompleted ||
		finished.Disposition != delegatestore.DispositionCompletedNoAction || finished.DeliveryID != "" || finished.Packet != nil {
		t.Fatalf("completed-no-action leaked publicly: plans=%#v aggregate=%#v", plans, aggregate)
	}
	c.mu.Lock()
	_, claimLive := c.settlementClaims[claim.token]
	live := c.live["dlg_target"]
	drives := c.drivesInUse
	c.mu.Unlock()
	if claimLive || (live != nil && live.binding != nil) || drives != 0 {
		t.Fatalf("no-action finish retained authority/capacity: claim=%t live=%#v drives=%d", claimLive, live, drives)
	}
}

func TestDelegateControllerFinishNoActionRejectsMissingStaleMismatchedAndUnreadyClaims(t *testing.T) {
	t.Run("missing preparation", func(t *testing.T) {
		c, _ := newDelegateControllerTestHarness(t, 1, 1)
		claim := eligibleDelegateNoActionClaim(t, c, "dlg_target")
		if _, err := c.FinishNoAction(claim, ""); !errors.Is(err, errDelegateTargetBusy) {
			t.Fatalf("FinishNoAction without preparation error = %v, want busy", err)
		}
	})

	t.Run("stale and mismatched", func(t *testing.T) {
		c, _ := newDelegateControllerTestHarness(t, 1, 1)
		claim := eligibleDelegateNoActionClaim(t, c, "dlg_target")
		if prepared, err := c.prepareNoAction(claim, delegateFinish{}); err != nil || !prepared {
			t.Fatalf("prepareNoAction = %t, %v", prepared, err)
		}
		if _, err := c.FinishNoAction(nil, ""); !errors.Is(err, errDelegateStaleLease) {
			t.Fatalf("FinishNoAction(nil) error = %v, want stale lease", err)
		}
		forged := *claim
		forged.lease.generation++
		if _, err := c.FinishNoAction(&forged, ""); !errors.Is(err, errDelegateStaleLease) {
			t.Fatalf("FinishNoAction(mismatched) error = %v, want stale lease", err)
		}
	})

	t.Run("unready", func(t *testing.T) {
		c, _ := newDelegateControllerTestHarness(t, 1, 1)
		claim := eligibleDelegateNoActionClaim(t, c, "dlg_target")
		if prepared, err := c.prepareNoAction(claim, delegateFinish{}); err != nil || !prepared {
			t.Fatalf("prepareNoAction = %t, %v", prepared, err)
		}
		claim.ready = make(chan struct{})
		if _, err := c.FinishNoAction(claim, ""); !errors.Is(err, errDelegateTargetBusy) {
			t.Fatalf("FinishNoAction(unready) error = %v, want busy", err)
		}
	})
}

func TestDelegateControllerFinishNoActionRejectsReportRequiredTerminalAndPreparedState(t *testing.T) {
	t.Run("non-nil run error", func(t *testing.T) {
		for name, runErr := range map[string]error{
			"cancellation": context.Canceled,
			"failure":      errors.New("run failed"),
		} {
			t.Run(name, func(t *testing.T) {
				c, _ := newDelegateControllerTestHarness(t, 1, 1)
				claim := eligibleDelegateNoActionClaimForRun(t, c, "dlg_target", runErr)
				fallback := delegateFinishFromRun(delegateTerminalRunInputs{result: "error fallback", runErr: runErr})
				if prepared, err := c.prepareNoAction(claim, fallback); err != nil || prepared {
					t.Fatalf("prepareNoAction(non-nil run error) = %t, %v, want false/nil", prepared, err)
				}
			})
		}
	})

	t.Run("report required", func(t *testing.T) {
		c, _ := newControllerWithRunningDelegate(t, "dlg_target")
		claim, continued, err := c.BeginRunFinalization(delegateLease{delegateID: "dlg_target", generation: 1}, delegateSettlementOrdinary, nil)
		if err != nil || continued {
			t.Fatalf("BeginRunFinalization = claim:%#v continued:%t err:%v", claim, continued, err)
		}
		if prepared, err := c.prepareNoAction(claim, delegateFinish{}); err != nil || prepared {
			t.Fatalf("prepareNoAction(report required) = %t, %v, want false/nil", prepared, err)
		}
		if _, err := c.FinishNoAction(claim, ""); !errors.Is(err, errDelegateTargetBusy) {
			t.Fatalf("FinishNoAction(report required) error = %v, want busy", err)
		}
	})

	t.Run("terminal claim", func(t *testing.T) {
		c, _ := newControllerWithRunningDelegate(t, "dlg_target")
		lease := delegateLease{delegateID: "dlg_target", generation: 1}
		claim, continued, err := c.BeginRunFinalization(lease, delegateSettlementTerminal, nil)
		if err != nil || continued {
			t.Fatalf("BeginRunFinalization(terminal) = claim:%#v continued:%t err:%v", claim, continued, err)
		}
		if prepared, err := c.prepareNoAction(claim, delegateFinish{}); err != nil || prepared {
			t.Fatalf("prepareNoAction(terminal) = %t, %v, want false/nil", prepared, err)
		}
		if _, err := c.FinishNoAction(claim, ""); !errors.Is(err, errDelegateTargetBusy) {
			t.Fatalf("FinishNoAction(terminal) error = %v, want busy", err)
		}
	})

	t.Run("prepared terminal", func(t *testing.T) {
		c, _ := newDelegateControllerTestHarness(t, 1, 1)
		claim := eligibleDelegateNoActionClaim(t, c, "dlg_target")
		c.mu.Lock()
		_, appendErr := c.appendLocked(delegatestore.Event{
			Kind:       delegatestore.EventDelegateTerminalPrepared,
			DelegateID: "dlg_target",
			TerminalPrepared: &delegatestore.TerminalPrepared{
				Generation: 1,
				Packet:     delegatetree.MissingTerminalPacket(),
			},
		})
		c.mu.Unlock()
		if appendErr != nil {
			t.Fatalf("append prepared terminal: %v", appendErr)
		}
		if prepared, err := c.prepareNoAction(claim, delegateFinish{}); err != nil || prepared {
			t.Fatalf("prepareNoAction(prepared terminal) = %t, %v, want false/nil", prepared, err)
		}
		if _, err := c.FinishNoAction(claim, ""); !errors.Is(err, errDelegateTargetBusy) {
			t.Fatalf("FinishNoAction(prepared terminal) error = %v, want busy", err)
		}
	})
}

func TestDelegateControllerFinishNoActionStopUsesRetainedFallback(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	claim := eligibleDelegateNoActionClaim(t, c, "dlg_target")
	startedAt := time.Date(2026, 8, 29, 1, 2, 3, 0, time.UTC)
	endedAt := startedAt.Add(4 * time.Minute)
	activityAt := startedAt.Add(3 * time.Minute)
	fallback := delegateFinishFromRun(delegateTerminalRunInputs{
		result:           "retained fallback",
		descriptor:       delegatestore.Descriptor{Task: "inspect task", Description: "inspect description"},
		startedAt:        startedAt,
		endedAt:          endedAt,
		latestActivityAt: activityAt,
		usage:            schema.CumulativeUsage{InputTokens: 11, OutputTokens: 7, CacheReadTokens: 3, TotalTokens: 21},
		worktree:         &delegateWorktreeReport{Path: "/tmp/worktree", Branch: "task-3", HeadSHA: "deadbeef", Ahead: 2, Dirty: true},
		scratchPath:      "/tmp/scratch",
	})
	fallback.packet.Warnings = []string{"retained warning"}
	if prepared, err := c.prepareNoAction(claim, fallback); err != nil || !prepared {
		t.Fatalf("prepareNoAction = %t, %v", prepared, err)
	}
	// The stopping finish must use the controller-retained clone, not this caller value.
	fallback.packet.Warnings[0] = "mutated warning"
	fallback.packet.Metadata[0] = 'X'
	appendDelegateControllerStopRequest(t, c, "dlg_target")

	plans, err := c.FinishNoAction(claim, "")
	if err != nil {
		t.Fatalf("FinishNoAction under stop: %v", err)
	}
	finished := latestDelegateControllerRunFinished(t, c, "dlg_target")
	if finished.Outcome.Status != delegatestore.OutcomeStopped {
		t.Fatalf("stopped outcome = %q, want %q", finished.Outcome.Status, delegatestore.OutcomeStopped)
	}
	if finished.Outcome.Reason != "stopped_by_parent" {
		t.Fatalf("stopped reason = %q, want stopped_by_parent", finished.Outcome.Reason)
	}
	if finished.Disposition != delegatestore.DispositionTerminalError {
		t.Fatalf("stopped disposition = %q, want %q", finished.Disposition, delegatestore.DispositionTerminalError)
	}
	if finished.DeliveryID == "" {
		t.Fatal("stopped delivery ID is empty")
	}
	if len(plans.deliveries) != 0 {
		t.Fatalf("stopped delivery plans = %#v, want none for covered owner", plans.deliveries)
	}
	if finished.Packet == nil {
		t.Fatal("stopped packet is nil")
	}
	if finished.Packet.Kind != delegatestore.PacketTerminalError {
		t.Fatalf("stopped packet kind = %q, want %q", finished.Packet.Kind, delegatestore.PacketTerminalError)
	}
	var metadata delegateTerminalPacketMetadata
	if err := json.Unmarshal(finished.Packet.Metadata, &metadata); err != nil {
		t.Fatalf("decode retained fallback metadata: %v", err)
	}
	if metadata.Task != "inspect task" {
		t.Fatalf("retained task = %q, want inspect task", metadata.Task)
	}
	if metadata.Worktree == nil {
		t.Fatal("retained worktree is nil")
	}
	if metadata.Worktree.Path != "/tmp/worktree" {
		t.Fatalf("retained worktree path = %q, want /tmp/worktree", metadata.Worktree.Path)
	}
	if metadata.Worktree.Branch != "task-3" {
		t.Fatalf("retained worktree branch = %q, want task-3", metadata.Worktree.Branch)
	}
	if metadata.Worktree.HeadSHA != "deadbeef" {
		t.Fatalf("retained worktree head = %q, want deadbeef", metadata.Worktree.HeadSHA)
	}
	if metadata.Worktree.Ahead != 2 {
		t.Fatalf("retained worktree ahead = %d, want 2", metadata.Worktree.Ahead)
	}
	if !metadata.Worktree.Dirty {
		t.Fatal("retained worktree dirty = false, want true")
	}
	if metadata.ScratchPath != "/tmp/scratch" {
		t.Fatalf("retained scratch path = %q, want /tmp/scratch", metadata.ScratchPath)
	}
	if metadata.CumulativeUsage == nil {
		t.Fatal("retained cumulative usage is nil")
	}
	if metadata.CumulativeUsage.InputTokens != 11 {
		t.Fatalf("retained input tokens = %d, want 11", metadata.CumulativeUsage.InputTokens)
	}
	if metadata.CumulativeUsage.OutputTokens != 7 {
		t.Fatalf("retained output tokens = %d, want 7", metadata.CumulativeUsage.OutputTokens)
	}
	if metadata.CumulativeUsage.CacheReadTokens != 3 {
		t.Fatalf("retained cache-read tokens = %d, want 3", metadata.CumulativeUsage.CacheReadTokens)
	}
	if metadata.CumulativeUsage.TotalTokens != 21 {
		t.Fatalf("retained total tokens = %d, want 21", metadata.CumulativeUsage.TotalTokens)
	}
	if metadata.RunStartedAt != startedAt.Format(time.RFC3339Nano) {
		t.Fatalf("retained start time = %q, want %q", metadata.RunStartedAt, startedAt.Format(time.RFC3339Nano))
	}
	if metadata.RunEndedAt != endedAt.Format(time.RFC3339Nano) {
		t.Fatalf("retained end time = %q, want %q", metadata.RunEndedAt, endedAt.Format(time.RFC3339Nano))
	}
	if metadata.LatestActivityAt != activityAt.Format(time.RFC3339Nano) {
		t.Fatalf("retained latest activity = %q, want %q", metadata.LatestActivityAt, activityAt.Format(time.RFC3339Nano))
	}
	if !reflect.DeepEqual(finished.Packet.Warnings, []string{"retained warning"}) {
		t.Fatalf("retained warnings = %#v, want retained warning", finished.Packet.Warnings)
	}
}

func TestDelegateControllerFinishNoActionAppendFailureRetainsRecoveryState(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	claim := eligibleDelegateNoActionClaim(t, c, "dlg_target")
	if prepared, err := c.prepareNoAction(claim, delegateFinishFromRun(delegateTerminalRunInputs{result: "fallback"})); err != nil || !prepared {
		t.Fatalf("prepareNoAction = %t, %v", prepared, err)
	}
	if err := c.store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	if _, err := c.FinishNoAction(claim, ""); err == nil {
		t.Fatal("FinishNoAction succeeded after store close")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	live := c.live["dlg_target"]
	if c.settlementClaims[claim.token] != claim || live == nil || live.binding == nil || live.binding.evidence == nil || live.binding.evidence.Fallback() == nil ||
		!live.recoveryRequired || !live.finalizationRecoveryRequired || !live.recoveryRunnerPending || c.drivesInUse != 1 || !c.durable["dlg_target"].CurrentRunOpen {
		t.Fatalf("append failure recovery state = claim:%#v live:%#v drives:%d aggregate:%#v", c.settlementClaims[claim.token], live, c.drivesInUse, c.durable["dlg_target"])
	}
}

func TestDelegateControllerFinishGenerationCannotForgeNoAction(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	plans, err := c.FinishGeneration(lease, delegateFinish{
		outcome:     delegatestore.OutcomeCompleted,
		disposition: delegatestore.DispositionCompletedNoAction,
	})
	if !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("FinishGeneration forged no-action error = %v, want busy", err)
	}
	if len(plans.deliveries) != 0 || !c.durable["dlg_target"].CurrentRunOpen || c.live["dlg_target"].binding == nil {
		t.Fatalf("forged no-action mutated controller: plans=%#v aggregate=%#v live=%#v", plans, c.durable["dlg_target"], c.live["dlg_target"])
	}
}

func commitDelegateControllerStart(t *testing.T, c *delegateTreeController, delegateID string) delegateStartCommit {
	t.Helper()
	reservation, err := c.ReserveStart(rootDelegateActor("root-session"), delegateID)
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	started, err := c.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	return started
}

func eligibleDelegateNoActionClaim(t *testing.T, c *delegateTreeController, delegateID string) *delegateSettlementClaim {
	return eligibleDelegateNoActionClaimForRun(t, c, delegateID, nil)
}

func eligibleDelegateNoActionClaimForRun(t *testing.T, c *delegateTreeController, delegateID string, runErr error) *delegateSettlementClaim {
	t.Helper()
	seedDelegateControllerIdle(t, c, delegateID, "")
	lease := startDelegateAttentionEvidenceGeneration(t, c, delegateID)
	if recorded, err := c.recordAttentionNoAction(lease); err != nil || !recorded {
		t.Fatalf("recordAttentionNoAction = %t, %v", recorded, err)
	}
	claim, continued, err := c.BeginRunFinalization(lease, delegateSettlementOrdinary, runErr)
	if err != nil || continued {
		t.Fatalf("BeginRunFinalization = claim:%#v continued:%t err:%v", claim, continued, err)
	}
	<-claim.ready
	c.mu.Lock()
	c.live[delegateID].attentionIDs = nil
	c.mu.Unlock()
	return claim
}

func TestDelegateControllerOwnerInputWithoutCommunicateFailsMissingTerminal(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	if _, _, err := c.prepareSettlementForTest(lease, nil); err != nil {
		t.Fatalf("BeginRunFinalization: %v", err)
	}
	plans, err := c.FinishGeneration(lease, delegateFinish{outcome: delegatestore.OutcomeCompleted})
	if err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	aggregate := c.durable["dlg_target"]
	if aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeFailed || aggregate.LatestOutcome.Reason != "missing_terminal" || len(aggregate.PendingDeliveries) != 1 || aggregate.PendingDeliveries[0].Packet.Kind != delegatestore.PacketTerminalError || len(plans.deliveries) != 1 {
		t.Fatalf("missing-terminal finish = plans:%#v aggregate:%#v", plans, aggregate)
	}
}

func TestDelegateGenerationEvidenceInitialRequirement(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 2, 1)
	seedDelegateControllerIdle(t, c, "dlg_attention", "")
	attentionLease := startDelegateAttentionEvidenceGeneration(t, c, "dlg_attention")
	attention, err := c.completionSnapshot(attentionLease)
	if err != nil {
		t.Fatalf("attention completionSnapshot: %v", err)
	}
	if attention.requirement != children.AttentionOnly || attention.outcome != children.NoOutcome || attention.terminalSeen {
		t.Fatalf("attention evidence = %#v, want attention-only, empty, terminal-unseen", attention)
	}

	seedDelegateControllerIdle(t, c, "dlg_owner", "")
	ownerLease, _ := startDelegateDeliveryGeneration(t, c, "dlg_owner", false)
	owner, err := c.completionSnapshot(ownerLease)
	if err != nil {
		t.Fatalf("owner completionSnapshot: %v", err)
	}
	if owner.requirement != children.ReportRequired || owner.outcome != children.NoOutcome || owner.terminalSeen {
		t.Fatalf("owner evidence = %#v, want report-required, empty, terminal-unseen", owner)
	}

	c.mu.Lock()
	before := c.evidenceVersion
	c.mu.Unlock()
	for range 2 {
		if err := c.escalateCompletionRequirement(attentionLease); err != nil {
			t.Fatal(err)
		}
	}
	if recorded, err := c.recordAttentionNoAction(attentionLease); err != nil || recorded {
		t.Fatalf("no-action after escalation: recorded=%t err=%v", recorded, err)
	}
	escalated, err := c.completionSnapshot(attentionLease)
	if err != nil || escalated != owner {
		t.Fatalf("escalated evidence = %#v, err=%v, want %#v", escalated, err, owner)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.evidenceVersion != before+1 {
		t.Fatalf("repeated escalation moved evidence version from %d to %d", before, c.evidenceVersion)
	}
}

func TestDelegateEntryRequiresReport(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		kind EntryKind
		want bool
	}{
		{name: "user input", kind: EntryUserInput, want: true},
		{name: "continuation", kind: EntryContinuation, want: true},
		{name: "notification", kind: EntryNotification, want: false},
		{name: "delegate attention", kind: EntryDelegateAttention, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := delegateEntryRequiresReport(tt.kind); got != tt.want {
				t.Fatalf("delegateEntryRequiresReport(%v) = %t, want %t", tt.kind, got, tt.want)
			}
		})
	}
}

func TestDelegateGenerationEvidenceRejectsStaleLease(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	first, _ := startDelegateDeliveryGeneration(t, c, "dlg_target", false)
	finishDelegateDeliveryGeneration(t, c, first, "first")
	second, _ := startDelegateDeliveryGeneration(t, c, "dlg_target", false)
	before, err := c.completionSnapshot(second)
	if err != nil {
		t.Fatalf("generation 2 completionSnapshot: %v", err)
	}

	if err := c.escalateCompletionRequirement(first); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("stale escalation error = %v, want stale lease", err)
	}
	if _, err := c.recordAttentionNoAction(first); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("stale no-action error = %v, want stale lease", err)
	}
	if err := c.recordTerminalSeen(first); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("stale terminal error = %v, want stale lease", err)
	}
	if _, err := c.completionSnapshot(first); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("stale snapshot error = %v, want stale lease", err)
	}

	after, err := c.completionSnapshot(second)
	if err != nil {
		t.Fatalf("generation 2 completionSnapshot after stale mutations: %v", err)
	}
	if after != before {
		t.Fatalf("generation 2 evidence changed after stale mutations: before=%#v after=%#v", before, after)
	}
}

func TestDelegateGenerationEvidenceClearsOnRelease(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	lease, _ := startDelegateDeliveryGeneration(t, c, "dlg_target", false)
	if err := c.recordTerminalSeen(lease); err != nil {
		t.Fatalf("record terminal: %v", err)
	}
	if _, err := c.FinishGeneration(lease, delegateFinish{outcome: delegatestore.OutcomeCompleted}); err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	if _, err := c.completionSnapshot(lease); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("released snapshot error = %v, want stale lease", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if live := c.live[lease.delegateID]; live != nil && live.binding != nil {
		t.Fatalf("released generation retained binding: %#v", live.binding)
	}
}

func TestDelegateGenerationEvidenceSnapshotDeepClonesFallback(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	lease, _ := startDelegateDeliveryGeneration(t, c, "dlg_target", false)
	resumable := true
	valid := true
	c.mu.Lock()
	c.live[lease.delegateID].binding.evidence.RetainFallback(delegateFinish{
		outcome:             delegatestore.OutcomeExhausted,
		disposition:         delegatestore.DispositionReported,
		reason:              "original reason",
		packet:              &delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Message: json.RawMessage(`"original message"`), StructuredResult: json.RawMessage(`{"original":true}`), StructuredResultValid: &valid, Warnings: []string{"original warning"}, Metadata: json.RawMessage(`{"original":true}`)},
		exhaustionBudget:    delegatestore.ExhaustionBudgetTurns,
		exhaustionLimit:     3,
		exhaustionResumable: &resumable,
	})
	c.mu.Unlock()

	snapshot, err := c.completionSnapshot(lease)
	if err != nil {
		t.Fatalf("first completionSnapshot: %v", err)
	}
	snapshot.fallback.reason = "mutated reason"
	*snapshot.fallback.exhaustionResumable = false
	*snapshot.fallback.packet.StructuredResultValid = false
	snapshot.fallback.packet.Message[0] = 'X'
	snapshot.fallback.packet.StructuredResult[0] = 'X'
	snapshot.fallback.packet.Warnings[0] = "mutated warning"
	snapshot.fallback.packet.Metadata[0] = 'X'

	second, err := c.completionSnapshot(lease)
	if err != nil {
		t.Fatalf("second completionSnapshot: %v", err)
	}
	if second.fallback == nil || second.fallback.reason != "original reason" || second.fallback.exhaustionResumable == nil || !*second.fallback.exhaustionResumable {
		t.Fatalf("controller fallback changed through snapshot: %#v", second.fallback)
	}
	if second.fallback.packet == nil || string(second.fallback.packet.Message) != `"original message"` || string(second.fallback.packet.StructuredResult) != `{"original":true}` || second.fallback.packet.StructuredResultValid == nil || !*second.fallback.packet.StructuredResultValid || second.fallback.packet.Warnings[0] != "original warning" || string(second.fallback.packet.Metadata) != `{"original":true}` {
		t.Fatalf("controller fallback packet changed through snapshot: %#v", second.fallback.packet)
	}
}

func setDelegatePhase(c *delegateTreeController, id string, phase delegatestore.Phase) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.durable[id].Phase = phase
}

// TestSupervisionBoundary_StaleLease covers the exactLease error path
// (lines 44-46).
func TestSupervisionBoundary_StaleLease(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	lease := delegateLease{delegateID: "nonexistent", generation: 1}
	_, err := c.SupervisionBoundary(lease, delegateSettlementOrdinary)
	if !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("err = %v, want errDelegateStaleLease", err)
	}
}

// TestSupervisionBoundary_Closing covers the closing/stopping path
// (lines 48-50).
func TestSupervisionBoundary_Closing(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	c.mu.Lock()
	c.closing = true
	c.mu.Unlock()
	boundary, err := c.SupervisionBoundary(delegateLease{delegateID: "dlg_target", generation: 1}, delegateSettlementOrdinary)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if boundary != delegateSupervisionSuppress {
		t.Fatalf("expected suppress for closing, got %v", boundary)
	}
}

// A run that is already settling holds a current lease but takes no supervision.
func TestSupervisionBoundary_NotRunning(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	setDelegatePhase(c, "dlg_target", delegatestore.PhaseSettling)
	_, err := c.SupervisionBoundary(delegateLease{delegateID: "dlg_target", generation: 1}, delegateSettlementOrdinary)
	if !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("err = %v, want errDelegateTargetBusy", err)
	}
}

// TestSubagentSupervisionBoundaryAppliesControllerPrecedence pins the run's
// boundary transition: pending steering continues an ordinary run but not a
// terminal settlement, suppression cancels, and every failure except the busy
// latch joins the run error.
func TestSubagentSupervisionBoundaryAppliesControllerPrecedence(t *testing.T) {
	t.Parallel()
	runErr := errors.New("run failure")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	sub := &subagent{sess: &Session{delegateController: c}}

	boundary, joinedErr := sub.supervisionBoundary(lease, delegateSettlementOrdinary, nil)
	if boundary != delegateSupervisionProceed || joinedErr != nil {
		t.Fatalf("running boundary = %v, %v, want proceed", boundary, joinedErr)
	}
	c.mu.Lock()
	c.live["dlg_target"].pendingSteers = []delegateSteeringAdmission{{entryID: "steer"}}
	c.mu.Unlock()
	boundary, joinedErr = sub.supervisionBoundary(lease, delegateSettlementOrdinary, nil)
	if boundary != delegateSupervisionContinue || joinedErr != nil {
		t.Fatalf("ordinary pending steer = %v, %v, want continue", boundary, joinedErr)
	}
	boundary, joinedErr = sub.supervisionBoundary(lease, delegateSettlementTerminal, nil)
	if boundary != delegateSupervisionProceed || joinedErr != nil {
		t.Fatalf("terminal pending steer = %v, %v, want proceed", boundary, joinedErr)
	}

	closingLease := delegateLease{delegateID: "dlg_closing", generation: 1}
	closing, _ := newControllerWithRunningDelegate(t, "dlg_closing")
	closing.mu.Lock()
	closing.closing = true
	closing.mu.Unlock()
	boundary, joinedErr = (&subagent{sess: &Session{delegateController: closing}}).supervisionBoundary(closingLease, delegateSettlementOrdinary, nil)
	if boundary != delegateSupervisionSuppress || joinedErr != nil {
		t.Fatalf("closing boundary = %v, %v, want suppress", boundary, joinedErr)
	}

	busyLease := delegateLease{delegateID: "dlg_busy", generation: 1}
	busy, _ := newControllerWithRunningDelegate(t, "dlg_busy")
	setDelegatePhase(busy, "dlg_busy", delegatestore.PhaseSettling)
	boundary, joinedErr = (&subagent{sess: &Session{delegateController: busy}}).supervisionBoundary(busyLease, delegateSettlementOrdinary, runErr)
	if boundary != delegateSupervisionSuppress || !reflect.ValueOf(joinedErr).Equal(reflect.ValueOf(runErr)) {
		t.Fatalf("busy boundary = %v, %v, want original run error with suppression", boundary, joinedErr)
	}

	boundary, joinedErr = sub.supervisionBoundary(delegateLease{delegateID: "dlg_missing", generation: 1}, delegateSettlementOrdinary, runErr)
	if boundary != delegateSupervisionSuppress || !errors.Is(joinedErr, errDelegateStaleLease) || !errors.Is(joinedErr, runErr) {
		t.Fatalf("stale boundary = %v, %v, want suppression and joined stale failure", boundary, joinedErr)
	}
}

// TestBeginFinalization_InvalidMode covers the default switch case
// (lines 109-110).
func TestBeginFinalization_InvalidMode(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	_, _, err := c.BeginRunFinalization(delegateLease{delegateID: "dlg_target", generation: 1}, delegateSettlementMode(99), nil)
	if !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("expected errDelegateTargetBusy, got %v", err)
	}
}

// TestBeginFinalization_StaleLease_Terminal covers the exactLease error path
// for terminal mode (lines 98-100).
func TestBeginFinalization_StaleLease_Terminal(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	_, _, err := c.BeginRunFinalization(delegateLease{delegateID: "nonexistent", generation: 1}, delegateSettlementTerminal, nil)
	if !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("err = %v, want errDelegateStaleLease", err)
	}
}

// TestBeginFinalization_StaleLease_Ordinary covers the admitLease error path
// for ordinary mode with no stop (lines 75-82).
func TestBeginFinalization_StaleLease_Ordinary(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	_, _, err := c.BeginRunFinalization(delegateLease{delegateID: "nonexistent", generation: 1}, delegateSettlementOrdinary, nil)
	if !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("err = %v, want errDelegateStaleLease", err)
	}
}

// A terminal finish needs a running or stopping run, and a settling one is
// neither.
func TestBeginFinalization_TerminalNotRunningOrStopping(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	setDelegatePhase(c, "dlg_target", delegatestore.PhaseSettling)
	_, _, err := c.BeginRunFinalization(delegateLease{delegateID: "dlg_target", generation: 1}, delegateSettlementTerminal, nil)
	if !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("err = %v, want errDelegateTargetBusy", err)
	}
}

// TestCompleteSettlement_NilClaim covers the nil-claim path.
func TestCompleteSettlement_NilClaim(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	_, err := c.CompleteSettlement(nil, nil)
	if !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("err = %v, want errDelegateStaleLease", err)
	}
}

// TestCompleteSettlement_StaleClaim covers the stale-claim path.
func TestCompleteSettlement_StaleClaim(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	claim := &delegateSettlementClaim{token: 99999, lease: delegateLease{delegateID: "dlg_target", generation: 1}}
	_, err := c.CompleteSettlement(claim, nil)
	if !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("err = %v, want errDelegateStaleLease", err)
	}
}

// ---------------------------------------------------------------------------
// attentionResolutionPlansLocked
// ---------------------------------------------------------------------------

func TestAttentionResolutionPlansLocked_NilAggregate(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	plans := c.attentionResolutionPlansLocked(delegateLease{delegateID: "dlg_1"}, nil, nil)
	if plans != nil {
		t.Fatalf("expected nil for nil aggregate, got %#v", plans)
	}
}

func TestAttentionResolutionPlansLocked_PhaseStopping(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	agg := &delegatestore.Aggregate{Phase: delegatestore.PhaseStopping}
	lease := delegateLease{delegateID: "dlg_1"}
	plans := c.attentionResolutionPlansLocked(lease, agg, &delegateLiveState{})
	if plans != nil {
		t.Fatalf("expected nil for stopping phase, got %#v", plans)
	}
}

func TestAttentionResolutionPlansLocked_NotAttentionTrigger(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	agg := &delegatestore.Aggregate{Phase: delegatestore.PhaseRunning, Trigger: delegatestore.TriggerInitial}
	lease := delegateLease{delegateID: "dlg_1"}
	plans := c.attentionResolutionPlansLocked(lease, agg, &delegateLiveState{attentionIDs: []string{"att-1"}})
	if plans != nil {
		t.Fatalf("expected nil for non-attention trigger, got %#v", plans)
	}
}

func TestAttentionResolutionPlansLocked_NoAttentionIDs(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	agg := &delegatestore.Aggregate{Phase: delegatestore.PhaseRunning, Trigger: delegatestore.TriggerAttention}
	lease := delegateLease{delegateID: "dlg_1"}
	live := &delegateLiveState{}
	plans := c.attentionResolutionPlansLocked(lease, agg, live)
	if plans != nil {
		t.Fatalf("expected nil for no attention IDs, got %#v", plans)
	}
}

func TestAttentionResolutionPlansLocked_WithIDs(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	agg := &delegatestore.Aggregate{
		Phase:   delegatestore.PhaseRunning,
		Trigger: delegatestore.TriggerAttention,
		Descriptor: delegatestore.Descriptor{
			TranscriptRef: "local:child-sess",
		},
	}
	lease := delegateLease{delegateID: "dlg_1"}
	live := &delegateLiveState{attentionIDs: []string{"att-1", "att-2"}}
	plans := c.attentionResolutionPlansLocked(lease, agg, live)
	if len(plans) != 2 {
		t.Fatalf("expected 2 plans, got %d", len(plans))
	}
	if plans[0].attentionID != "att-1" || plans[1].attentionID != "att-2" {
		t.Fatalf("unexpected plan order: %#v", plans)
	}
	if plans[0].transcriptRef != "local:child-sess" {
		t.Fatalf("unexpected transcript ref: %q", plans[0].transcriptRef)
	}
	if plans[0].disposition != attentionfold.Consumed {
		t.Fatalf("expected consumed disposition, got %v", plans[0].disposition)
	}
}

// ---------------------------------------------------------------------------
// finalizationReadyLocked
// ---------------------------------------------------------------------------

func TestFinalizationReadyLocked_NilClaim(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	if err := c.finalizationReadyLocked(nil); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("expected stale lease for nil claim, got %v", err)
	}
}

func TestFinalizationReadyLocked_ClaimNotInMap(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		settlementClaims: map[uint64]*delegateSettlementClaim{},
	}
	claim := &delegateSettlementClaim{token: 1}
	if err := c.finalizationReadyLocked(claim); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("expected stale lease, got %v", err)
	}
}

func TestFinalizationReadyLocked_NotReady(t *testing.T) {
	t.Parallel()
	ready := make(chan struct{})
	claim := &delegateSettlementClaim{token: 1, lease: delegateLease{delegateID: "dlg_1"}, ready: ready}
	c := &delegateTreeController{
		settlementClaims: map[uint64]*delegateSettlementClaim{1: claim},
	}
	if err := c.finalizationReadyLocked(claim); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("expected target busy, got %v", err)
	}
}

func TestFinalizationReadyLocked_NoLiveBinding(t *testing.T) {
	t.Parallel()
	ready := make(chan struct{})
	close(ready)
	claim := &delegateSettlementClaim{token: 1, lease: delegateLease{delegateID: "dlg_1"}, ready: ready}
	c := &delegateTreeController{
		settlementClaims: map[uint64]*delegateSettlementClaim{1: claim},
	}
	if err := c.finalizationReadyLocked(claim); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("expected stale lease for no live binding, got %v", err)
	}
}

func readySettlementFixture() (*delegateTreeController, *delegateSettlementClaim) {
	ready := make(chan struct{})
	close(ready)
	lease := delegateLease{delegateID: "dlg_1", generation: 1}
	claim := &delegateSettlementClaim{token: 1, lease: lease, ready: ready}
	c := &delegateTreeController{
		settlementClaims: map[uint64]*delegateSettlementClaim{1: claim},
		live: map[string]*delegateLiveState{
			"dlg_1": {binding: &delegateRuntimeBinding{Generation: children.Bind(lease, (*Session)(nil), false)}},
		},
	}
	return c, claim
}

func TestFinalizationReadyLocked_LeaseMismatch(t *testing.T) {
	t.Parallel()
	c, claim := readySettlementFixture()
	c.live["dlg_1"].binding.Generation = children.Bind(delegateLease{delegateID: "dlg_1", generation: 2}, (*Session)(nil), false)
	if err := c.finalizationReadyLocked(claim); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("expected stale lease for lease mismatch, got %v", err)
	}
}

func TestFinalizationReadyLocked_QuietClaimActive(t *testing.T) {
	t.Parallel()
	c, claim := readySettlementFixture()
	c.live["dlg_1"].quietClaim = &delegateQuietAttentionClaim{}
	if err := c.finalizationReadyLocked(claim); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("expected target busy for quiet claim, got %v", err)
	}
}

func TestFinalizationReadyLocked_Ready(t *testing.T) {
	t.Parallel()
	c, claim := readySettlementFixture()
	if err := c.finalizationReadyLocked(claim); err != nil {
		t.Fatalf("expected nil, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// finalizationReadyForLeaseLocked
// ---------------------------------------------------------------------------

func TestFinalizationReadyForLeaseLocked_QuietClaimActive(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	live := &delegateLiveState{quietClaim: &delegateQuietAttentionClaim{}}
	if err := c.finalizationReadyForLeaseLocked(delegateLease{delegateID: "dlg_1"}, live); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("expected target busy, got %v", err)
	}
}

func TestFinalizationReadyForLeaseLocked_NoClaim(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		settlementClaims: map[uint64]*delegateSettlementClaim{},
	}
	if err := c.finalizationReadyForLeaseLocked(delegateLease{delegateID: "dlg_1"}, &delegateLiveState{}); err != nil {
		t.Fatalf("expected nil for no claim, got %v", err)
	}
}

func TestFinalizationReadyForLeaseLocked_WithClaim(t *testing.T) {
	t.Parallel()
	c, claim := readySettlementFixture()
	if err := c.finalizationReadyForLeaseLocked(claim.lease, c.live["dlg_1"]); err != nil {
		t.Fatalf("expected nil, got %v", err)
	}
}

// TestHasSettlementClaimLocked covers the hasSettlementClaimLocked method.
func TestHasSettlementClaimLocked(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.hasSettlementClaimLocked(delegateLease{delegateID: "dlg_target", generation: 1}) {
		t.Fatal("expected false with no settlement claim")
	}
}

// TestHasSteeringClaimLocked covers the hasSteeringClaimLocked method.
func TestHasSteeringClaimLocked(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.hasSteeringClaimLocked(delegateLease{delegateID: "dlg_target", generation: 1}) {
		t.Fatal("expected false with no steering claim")
	}
}

// ---------------------------------------------------------------------------
// hasSettlementClaimLocked
// ---------------------------------------------------------------------------

func TestHasSettlementClaimLockedEmpty(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{settlementClaims: map[uint64]*delegateSettlementClaim{}}
	if c.hasSettlementClaimLocked(delegateLease{delegateID: "dlg_1", generation: 1}) {
		t.Fatalf("expected false for empty claims")
	}
}

func TestHasSettlementClaimLockedFound(t *testing.T) {
	t.Parallel()
	lease := delegateLease{delegateID: "dlg_1", generation: 1}
	c := &delegateTreeController{
		settlementClaims: map[uint64]*delegateSettlementClaim{
			1: {lease: lease},
		},
	}
	if !c.hasSettlementClaimLocked(lease) {
		t.Fatalf("expected true for found claim")
	}
}

func TestHasSettlementClaimLockedDifferentGeneration(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		settlementClaims: map[uint64]*delegateSettlementClaim{
			1: {lease: delegateLease{delegateID: "dlg_1", generation: 1}},
		},
	}
	if c.hasSettlementClaimLocked(delegateLease{delegateID: "dlg_1", generation: 2}) {
		t.Fatalf("expected false for different generation")
	}
}

func TestHasSettlementClaimLockedNilClaim(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		settlementClaims: map[uint64]*delegateSettlementClaim{1: nil},
	}
	if c.hasSettlementClaimLocked(delegateLease{delegateID: "dlg_1", generation: 1}) {
		t.Fatalf("expected false for nil claim")
	}
}

// ---------------------------------------------------------------------------
// hasSteeringClaimLocked
// ---------------------------------------------------------------------------

func TestHasSteeringClaimLockedEmpty(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{steeringClaims: map[uint64]*delegateSteeringClaim{}}
	if c.hasSteeringClaimLocked(delegateLease{delegateID: "dlg_1", generation: 1}) {
		t.Fatalf("expected false for empty claims")
	}
}

func TestHasSteeringClaimLockedFound(t *testing.T) {
	t.Parallel()
	lease := delegateLease{delegateID: "dlg_1", generation: 1}
	c := &delegateTreeController{
		steeringClaims: map[uint64]*delegateSteeringClaim{
			1: {lease: lease},
		},
	}
	if !c.hasSteeringClaimLocked(lease) {
		t.Fatalf("expected true for found claim")
	}
}

func TestHasSteeringClaimLockedNilClaim(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		steeringClaims: map[uint64]*delegateSteeringClaim{1: nil},
	}
	if c.hasSteeringClaimLocked(delegateLease{delegateID: "dlg_1", generation: 1}) {
		t.Fatalf("expected false for nil claim")
	}
}

// ---------------------------------------------------------------------------
// releaseSettlementClaimLocked
// ---------------------------------------------------------------------------

func TestReleaseSettlementClaimLocked(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		settlementClaims: map[uint64]*delegateSettlementClaim{1: {}},
	}
	c.releaseSettlementClaimLocked(1)
	if _, exists := c.settlementClaims[1]; exists {
		t.Fatalf("expected claim to be deleted")
	}
}

func TestReleaseSettlementClaimLockedWithStop(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		settlementClaims: map[uint64]*delegateSettlementClaim{1: {}},
		stop:             &delegateStopState{settlementClaims: map[uint64]struct{}{1: {}}},
	}
	c.releaseSettlementClaimLocked(1)
	if _, exists := c.stop.settlementClaims[1]; exists {
		t.Fatalf("expected claim to be deleted from stop")
	}
}

func TestReleaseSettlementClaimLockedNonExistent(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		settlementClaims: map[uint64]*delegateSettlementClaim{},
	}
	c.releaseSettlementClaimLocked(999) // should be a no-op
}

// ---------------------------------------------------------------------------
// releaseSettlementClaimsForLeaseLocked
// ---------------------------------------------------------------------------

func TestReleaseSettlementClaimsForLeaseLocked(t *testing.T) {
	t.Parallel()
	lease := delegateLease{delegateID: "dlg_1", generation: 1}
	c := &delegateTreeController{
		settlementClaims: map[uint64]*delegateSettlementClaim{
			1: {lease: lease},
			2: {lease: delegateLease{delegateID: "dlg_2", generation: 1}},
		},
	}
	c.releaseSettlementClaimsForLeaseLocked(lease)
	if _, exists := c.settlementClaims[1]; exists {
		t.Fatalf("expected claim 1 to be deleted")
	}
	if _, exists := c.settlementClaims[2]; !exists {
		t.Fatalf("expected claim 2 to remain")
	}
}

// TestStoppedGenerationFinishEventIsTheSingleHome pins the stop-finish decision
// that the generation finish reducer and the start-failure and recovery
// finishers now share. Rebuilding the stopped outcome, reason, packet, or
// delivery ID by hand at any site is how the copies drift, so this is the
// regression test for the fold. It fails to build before the shared home
// exists.
func TestStoppedGenerationFinishEventIsTheSingleHome(t *testing.T) {
	lease := delegateLease{delegateID: "dlg_target", generation: 3}
	endedAt := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
	wantDelivery := "dlg_target/delivery/3"

	t.Run("synthetic stopped packet", func(t *testing.T) {
		event, deliveryID := stoppedGenerationFinishEvent(lease, nil, endedAt)
		if deliveryID != wantDelivery {
			t.Fatalf("deliveryID = %q, want %q", deliveryID, wantDelivery)
		}
		assertStoppedGenerationFinishEvent(t, event, lease, endedAt, wantDelivery, delegatetree.StoppedTerminalPacket())
	})

	t.Run("run-loop packet is carried", func(t *testing.T) {
		supplied := delegatetree.TerminalErrorPacket("cancelled on the way out")
		event, _ := stoppedGenerationFinishEvent(lease, &supplied, endedAt)
		assertStoppedGenerationFinishEvent(t, event, lease, endedAt, wantDelivery, supplied)
	})
}

func assertStoppedGenerationFinishEvent(t *testing.T, event delegatestore.Event, lease delegateLease, endedAt time.Time, deliveryID string, packet delegatestore.TerminalPacket) {
	t.Helper()
	if event.Kind != delegatestore.EventDelegateRunFinished || event.DelegateID != lease.delegateID || event.RunFinished == nil {
		t.Fatalf("event = %#v, want a RunFinished for %s", event, lease.delegateID)
	}
	finished := event.RunFinished
	if finished.Generation != lease.generation ||
		finished.Outcome.Status != delegatestore.OutcomeStopped ||
		finished.Outcome.Reason != "stopped_by_parent" ||
		!finished.Outcome.EndedAt.Equal(endedAt) ||
		finished.Disposition != delegatestore.DispositionTerminalError ||
		finished.DeliveryID != deliveryID {
		t.Fatalf("finished = %#v, want stopped/terminal_error/stopped_by_parent at %v", finished, endedAt)
	}
	if finished.Packet == nil || !reflect.DeepEqual(*finished.Packet, packet) {
		t.Fatalf("finished.Packet = %#v, want %#v", finished.Packet, packet)
	}
}

// TestReduceStoppedGenerationFinishIntentCarriesReleaseAndLatch pins that the
// stop-finish decision asks for the generation release and carries the site's
// append-failure latch shape, so a site cannot silently drop either.
func TestReduceStoppedGenerationFinishIntentCarriesReleaseAndLatch(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	decision := c.reduceStoppedGenerationFinishIntent(finishIntent{lease: lease, latch: finishLatchRecoveryOnly})
	if len(decision.events) != 1 {
		t.Fatalf("events = %#v, want one RunFinished", decision.events)
	}
	if !decision.releaseGeneration || decision.deliveryID != "dlg_target/delivery/1" || decision.latch != finishLatchRecoveryOnly {
		t.Fatalf("decision = %#v, want releaseGeneration with delivery ID and recovery-only latch", decision)
	}
}

// TestSettledGenerationFinishMatchesPreFoldNormalization pins that the shared
// prepared-terminal normalization reproduces, input for input, the outcome
// selection the generation finish's Settling branch used before the fold. The
// reference is an independent copy of that pre-fold logic, so any divergence in
// the shared home fails here.
func TestSettledGenerationFinishMatchesPreFoldNormalization(t *testing.T) {
	resumable := true
	terminalErrorMetadata, _ := json.Marshal(delegateTerminalPacketMetadata{
		Outcome:    delegatestore.OutcomeFailed,
		Reason:     "runtime_exploded",
		RunEndedAt: "2026-09-28T11:59:00Z",
	})
	exhaustedMetadata, _ := json.Marshal(delegateTerminalPacketMetadata{
		Outcome:             delegatestore.OutcomeExhausted,
		RunEndedAt:          "2026-09-28T11:59:00Z",
		ExhaustionBudget:    delegatestore.ExhaustionBudgetToolRounds,
		ExhaustionLimit:     7,
		ExhaustionResumable: &resumable,
	})
	reportedMetadata, _ := json.Marshal(delegateTerminalPacketMetadata{
		Outcome:    delegatestore.OutcomeCompleted,
		RunEndedAt: "2026-09-28T11:58:00Z",
	})
	terminalError := delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError, Metadata: terminalErrorMetadata}
	exhausted := delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError, Metadata: exhaustedMetadata}
	reported := delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Metadata: reportedMetadata}

	cases := []struct {
		name     string
		prepared delegatestore.TerminalPacket
		incoming delegateFinish
	}{
		{"reported", reported, delegateFinish{}},
		{"missing terminal", delegatetree.MissingTerminalPacket(), delegateFinish{}},
		{"terminal error takes incoming failure", terminalError, delegateFinish{outcome: delegatestore.OutcomeFailed, reason: "run_loop_failed"}},
		{"terminal error ignores incoming completion", terminalError, delegateFinish{outcome: delegatestore.OutcomeCompleted}},
		{"terminal error ignores empty incoming", terminalError, delegateFinish{}},
		{"exhausted carries through", exhausted, delegateFinish{}},
		{"exhausted outranks incoming failure", exhausted, delegateFinish{outcome: delegatestore.OutcomeFailed, reason: "run_loop_failed"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := settledGenerationFinish(tc.prepared, tc.incoming)
			wantMeta, wantOutcome, wantDisposition, wantReason := preFoldSettledGenerationFinish(tc.prepared, tc.incoming)
			if !reflect.DeepEqual(got.meta, wantMeta) {
				t.Fatalf("meta = %#v, want %#v", got.meta, wantMeta)
			}
			if got.outcome != wantOutcome || got.disposition != wantDisposition || got.reason != wantReason {
				t.Fatalf("outcome/disposition/reason = %q/%q/%q, want %q/%q/%q",
					got.outcome, got.disposition, got.reason, wantOutcome, wantDisposition, wantReason)
			}
			if !reflect.DeepEqual(got.prepared, delegateFinishFromCore(delegatetree.PreparedFinish(tc.prepared))) {
				t.Fatalf("prepared = %#v, want delegatePreparedFinish result", got.prepared)
			}
		})
	}
}

// preFoldSettledGenerationFinish is the generation finish's Settling-branch
// normalization as it read before the fold. It is the independent reference the
// shared home must reproduce.
func preFoldSettledGenerationFinish(prepared delegatestore.TerminalPacket, incoming delegateFinish) (delegateFinish, delegatestore.OutcomeStatus, delegatestore.RunDisposition, string) {
	finish := incoming
	preparedFinish := delegateFinishFromCore(delegatetree.PreparedFinish(prepared))
	outcome, disposition, reason := preparedFinish.outcome, preparedFinish.disposition, preparedFinish.reason
	if prepared.Kind == delegatestore.PacketTerminalError && !delegatetree.IsMissingTerminalPacket(prepared) &&
		incoming.outcome != "" && incoming.outcome != delegatestore.OutcomeCompleted {
		outcome = incoming.outcome
		disposition = delegatestore.DispositionTerminalError
		reason = incoming.reason
	} else if preparedFinish.outcome == delegatestore.OutcomeExhausted {
		finish = preparedFinish
	}
	return finish, outcome, disposition, reason
}

// ---------------------------------------------------------------------------
// delegateDeliveryID
// ---------------------------------------------------------------------------

func TestDelegateDeliveryID(t *testing.T) {
	t.Parallel()
	id := delegatetree.DeliveryID("dlg_1", 3)
	if id != "dlg_1/delivery/3" {
		t.Fatalf("deliveryID = %q, want 'dlg_1/delivery/3'", id)
	}
}

func TestDelegateDeliveryIDZeroGeneration(t *testing.T) {
	t.Parallel()
	id := delegatetree.DeliveryID("dlg_1", 0)
	if id != "dlg_1/delivery/0" {
		t.Fatalf("deliveryID = %q", id)
	}
}

// ---------------------------------------------------------------------------
// delegateMissingTerminalPacket
// ---------------------------------------------------------------------------

func TestDelegateMissingTerminalPacket(t *testing.T) {
	t.Parallel()
	packet := delegatetree.MissingTerminalPacket()
	if packet.Kind != delegatestore.PacketTerminalError {
		t.Fatalf("kind = %v", packet.Kind)
	}
	var msg string
	if err := json.Unmarshal(packet.Message, &msg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !strings.Contains(msg, "without an accepted communicate result") {
		t.Fatalf("unexpected message: %q", msg)
	}
}

// ---------------------------------------------------------------------------
// delegateStoppedTerminalPacket
// ---------------------------------------------------------------------------

func TestDelegateStoppedTerminalPacket(t *testing.T) {
	t.Parallel()
	packet := delegatetree.StoppedTerminalPacket()
	if packet.Kind != delegatestore.PacketTerminalError {
		t.Fatalf("kind = %v", packet.Kind)
	}
	var msg string
	if err := json.Unmarshal(packet.Message, &msg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if msg != "stopped by parent" {
		t.Fatalf("expected 'stopped by parent', got %q", msg)
	}
	// The packet says how the run ended, the way its RunFinished event does
	// (stoppedGenerationFinishEvent), so a client reading the owner's
	// delegate-notification frame says "stopped" rather than falling back to
	// the terminal_error kind's "failed".
	var metadata delegateTerminalPacketMetadata
	if err := json.Unmarshal(packet.Metadata, &metadata); err != nil {
		t.Fatalf("metadata: %v (%s)", err, packet.Metadata)
	}
	if metadata.Outcome != delegatestore.OutcomeStopped || metadata.Reason != "stopped_by_parent" {
		t.Fatalf("metadata = %+v, want outcome stopped, reason stopped_by_parent", metadata)
	}
}

// TestStoppedGenerationFinishOverReportedRunReadsStopped covers the fold's
// bare-literal hole (#3114): a parent's stop that lands after the run already
// reported must still reach its owner reading "stopped", and must keep the
// report and its evidence rather than replacing them with the bare stop
// literal. The fold delivers the packet the stop finish records, so the
// recorded packet is what both the live frame and a replay read.
func TestStoppedGenerationFinishOverReportedRunReadsStopped(t *testing.T) {
	t.Parallel()
	reported := delegateFinishFromRun(delegateTerminalRunInputs{
		result:       "the settle pass now waits for the drain",
		communicated: true,
		descriptor:   notificationWireDescriptor("Fix race in tree settle"),
		startedAt:    time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC),
		endedAt:      time.Date(2026, 9, 1, 10, 2, 0, 0, time.UTC),
	}).packet
	if reported.Kind != delegatestore.PacketReported {
		t.Fatalf("run packet kind = %q, want reported", reported.Kind)
	}
	event, deliveryID := stoppedGenerationFinishEvent(
		delegateLease{delegateID: "dlg_stop_report", generation: 1},
		reported,
		time.Date(2026, 9, 1, 10, 3, 0, 0, time.UTC),
	)
	if deliveryID != "dlg_stop_report/delivery/1" {
		t.Fatalf("delivery id = %q, want dlg_stop_report/delivery/1", deliveryID)
	}
	packet := event.RunFinished.Packet
	if packet == nil {
		t.Fatal("stopped-reported finish carries no packet")
	}
	var metadata delegateTerminalPacketMetadata
	if err := json.Unmarshal(packet.Metadata, &metadata); err != nil {
		t.Fatalf("packet metadata: %v (%s)", err, packet.Metadata)
	}
	if metadata.Outcome != delegatestore.OutcomeStopped || metadata.Reason != delegatestore.ReasonStoppedByParent {
		t.Fatalf("recorded packet metadata = %+v, want outcome stopped, reason stopped_by_parent", metadata)
	}
	var message string
	if err := json.Unmarshal(packet.Message, &message); err != nil {
		t.Fatalf("packet message: %v", err)
	}
	if message != "the settle pass now waits for the drain" {
		t.Fatalf("recorded packet lost the report: message = %q", message)
	}
	if metadata.Name != "Fix race in tree settle" || metadata.Task == "" {
		t.Fatalf("recorded packet lost the run's evidence: %+v", metadata)
	}

	state := foldedStopAfterReport(t, event)
	deliveries := state["dlg_stop_report"].PendingDeliveries
	if len(deliveries) != 1 {
		t.Fatalf("deliveries = %#v, want the stopped report queued once", deliveries)
	}
	// The fold must deliver the recorded report, not synthesize its own bare
	// stop packet: a bare literal also reads outcome stopped, so only the
	// message and evidence prove the fold kept this packet.
	var deliveredMessage string
	if err := json.Unmarshal(deliveries[0].Packet.Message, &deliveredMessage); err != nil {
		t.Fatalf("delivered packet message: %v", err)
	}
	if deliveredMessage != message {
		t.Fatalf("delivered packet message = %q, want the run's report %q", deliveredMessage, message)
	}
	var delivered delegateTerminalPacketMetadata
	if err := json.Unmarshal(deliveries[0].Packet.Metadata, &delivered); err != nil {
		t.Fatalf("delivered packet metadata: %v", err)
	}
	if delivered.Outcome != delegatestore.OutcomeStopped || delivered.Reason != delegatestore.ReasonStoppedByParent {
		t.Fatalf("delivered packet = %+v, want outcome stopped, reason stopped_by_parent", delivered)
	}
	if delivered.Name != metadata.Name || delivered.Task != metadata.Task {
		t.Fatalf("delivered packet lost the run's evidence: %+v", delivered)
	}
}

// TestDelegateStoppedRunPacket pins the restamp itself: a reported run keeps
// every metadata key it wrote while only outcome and reason change, and a run
// that already ended (a terminal-error packet) is cloned untouched.
func TestDelegateStoppedRunPacket(t *testing.T) {
	t.Parallel()

	t.Run("reported run keeps its report and evidence", func(t *testing.T) {
		rawMessage, err := json.Marshal("the settle pass now waits for the drain")
		if err != nil {
			t.Fatalf("marshal message: %v", err)
		}
		packet := delegatestore.TerminalPacket{
			Kind:     delegatestore.PacketReported,
			Message:  rawMessage,
			Metadata: json.RawMessage(`{"outcome":"completed","name":"Fix race","task":"settle","future_key":"kept"}`),
		}
		got := delegatetree.StoppedRunPacket(packet)
		if got.Kind != delegatestore.PacketTerminalError {
			t.Fatalf("kind = %q, want terminal_error", got.Kind)
		}
		var message string
		if err := json.Unmarshal(got.Message, &message); err != nil || message != "the settle pass now waits for the drain" {
			t.Fatalf("message = %q (err %v), want the run's report", message, err)
		}
		var metadata map[string]json.RawMessage
		if err := json.Unmarshal(got.Metadata, &metadata); err != nil {
			t.Fatalf("metadata: %v (%s)", err, got.Metadata)
		}
		if string(metadata["outcome"]) != `"stopped"` || string(metadata["reason"]) != `"stopped_by_parent"` {
			t.Fatalf("metadata = %s, want outcome stopped, reason stopped_by_parent", got.Metadata)
		}
		if string(metadata["name"]) != `"Fix race"` || string(metadata["task"]) != `"settle"` {
			t.Fatalf("restamp lost the run's evidence: %s", got.Metadata)
		}
		if string(metadata["future_key"]) != `"kept"` {
			t.Fatalf("restamp dropped an unknown metadata key: %s", got.Metadata)
		}
		if packet.Kind != delegatestore.PacketReported {
			t.Fatalf("restamp mutated its input: kind = %q", packet.Kind)
		}
	})

	t.Run("already-terminal packet is cloned untouched", func(t *testing.T) {
		original := delegatetree.TerminalErrorPacket("cancelled on the way out")
		got := delegatetree.StoppedRunPacket(original)
		if got.Kind != original.Kind || string(got.Message) != string(original.Message) ||
			string(got.Metadata) != string(original.Metadata) {
			t.Fatalf("got %#v, want the terminal-error packet untouched", got)
		}
	})

	t.Run("null metadata is replaced, not panicked on", func(t *testing.T) {
		rawMessage, err := json.Marshal("a report with null metadata")
		if err != nil {
			t.Fatalf("marshal message: %v", err)
		}
		got := delegatetree.StoppedRunPacket(delegatestore.TerminalPacket{
			Kind:     delegatestore.PacketReported,
			Message:  rawMessage,
			Metadata: json.RawMessage(`null`),
		})
		var metadata delegateTerminalPacketMetadata
		if err := json.Unmarshal(got.Metadata, &metadata); err != nil {
			t.Fatalf("metadata: %v (%s)", err, got.Metadata)
		}
		if metadata.Outcome != delegatestore.OutcomeStopped || metadata.Reason != delegatestore.ReasonStoppedByParent {
			t.Fatalf("metadata = %+v, want outcome stopped, reason stopped_by_parent", metadata)
		}
	})
}

// foldedStopAfterReport folds the one sequence the hole needs: a root delegate
// that reported, then a subtree stop rooted at itself (its owner is outside
// the stop), then its stopped finish.
func foldedStopAfterReport(t *testing.T, finish delegatestore.Event) delegatestore.State {
	t.Helper()
	finish.Seq = 4
	events := []delegatestore.Event{
		{
			Kind:       delegatestore.EventDelegateCreated,
			Seq:        1,
			DelegateID: "dlg_stop_report",
			Created: &delegatestore.DelegateCreated{Descriptor: delegatestore.Descriptor{
				ChildSessionID:  "session_dlg_stop_report",
				TranscriptRef:   "transcript:dlg_stop_report",
				OwnerSessionID:  "root_session",
				Task:            "fix the race in tree settle",
				AgentType:       "worker",
				ToolNameCeiling: []string{"communicate"},
				Resumable:       true,
			}},
		},
		{
			Kind:       delegatestore.EventDelegateRunStarted,
			Seq:        2,
			DelegateID: "dlg_stop_report",
			RunStarted: &delegatestore.RunStarted{
				Generation: 1,
				Trigger:    delegatestore.TriggerInitial,
				StartedAt:  time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC),
			},
		},
		{
			Kind:       delegatestore.EventDelegateSubtreeStopRequested,
			Seq:        3,
			DelegateID: "dlg_stop_report",
			SubtreeStopRequested: &delegatestore.SubtreeStopRequested{
				TargetDelegateID: "dlg_stop_report",
			},
		},
		finish,
	}
	state, err := delegatestore.Fold(events)
	if err != nil {
		t.Fatalf("Fold stop-after-report: %v", err)
	}
	return state
}

// ---------------------------------------------------------------------------
// delegateIsMissingTerminalPacket
// ---------------------------------------------------------------------------

func TestDelegateIsMissingTerminalPacketTrue(t *testing.T) {
	t.Parallel()
	packet := delegatetree.MissingTerminalPacket()
	if !delegatetree.IsMissingTerminalPacket(packet) {
		t.Fatalf("expected true for missing terminal packet")
	}
}

func TestDelegateIsMissingTerminalPacketFalse(t *testing.T) {
	t.Parallel()
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketReported}
	if delegatetree.IsMissingTerminalPacket(packet) {
		t.Fatalf("expected false for reported packet")
	}
}

func TestDelegateIsMissingTerminalPacketWithStructuredResult(t *testing.T) {
	t.Parallel()
	packet := delegatetree.MissingTerminalPacket()
	packet.StructuredResult = json.RawMessage(`{}`)
	if delegatetree.IsMissingTerminalPacket(packet) {
		t.Fatalf("expected false for packet with structured result")
	}
}

func TestDelegateIsMissingTerminalPacketWithWarnings(t *testing.T) {
	t.Parallel()
	packet := delegatetree.MissingTerminalPacket()
	packet.Warnings = []string{"warning"}
	if delegatetree.IsMissingTerminalPacket(packet) {
		t.Fatalf("expected false for packet with warnings")
	}
}

func TestDelegateIsMissingTerminalPacketWithMetadata(t *testing.T) {
	t.Parallel()
	packet := delegatetree.MissingTerminalPacket()
	packet.Metadata = json.RawMessage(`{}`)
	if delegatetree.IsMissingTerminalPacket(packet) {
		t.Fatalf("expected false for packet with metadata")
	}
}

// ---------------------------------------------------------------------------
// delegateTerminalErrorPacket
// ---------------------------------------------------------------------------

func TestDelegateTerminalErrorPacket(t *testing.T) {
	t.Parallel()
	packet := delegatetree.TerminalErrorPacket("some error")
	if packet.Kind != delegatestore.PacketTerminalError {
		t.Fatalf("kind = %v", packet.Kind)
	}
	var msg string
	if err := json.Unmarshal(packet.Message, &msg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if msg != "some error" {
		t.Fatalf("expected 'some error', got %q", msg)
	}
}

func TestDelegateTerminalErrorPacketEmpty(t *testing.T) {
	t.Parallel()
	packet := delegatetree.TerminalErrorPacket("")
	var msg string
	if err := json.Unmarshal(packet.Message, &msg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if msg != "delegate generation ended before reporting a result" {
		t.Fatalf("expected default message for empty reason, got %q", msg)
	}
}

func TestDelegateTerminalErrorPacketTruncation(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", delegateFinishReasonLimit+100)
	packet := delegatetree.TerminalErrorPacket(long)
	var msg string
	if err := json.Unmarshal(packet.Message, &msg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(msg) > delegateFinishReasonLimit {
		t.Fatalf("expected truncation to %d, got %d", delegateFinishReasonLimit, len(msg))
	}
}

// ---------------------------------------------------------------------------
// delegatePacketDisposition
// ---------------------------------------------------------------------------

func TestDelegatePacketDispositionReported(t *testing.T) {
	t.Parallel()
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketReported}
	if d := delegatetree.PacketDisposition(packet); d != delegatestore.DispositionReported {
		t.Fatalf("expected reported, got %v", d)
	}
}

func TestDelegatePacketDispositionTerminalError(t *testing.T) {
	t.Parallel()
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError}
	if d := delegatetree.PacketDisposition(packet); d != delegatestore.DispositionTerminalError {
		t.Fatalf("expected terminal_error, got %v", d)
	}
}

// ---------------------------------------------------------------------------
// delegatePreparedFinish
// ---------------------------------------------------------------------------

func TestDelegatePreparedFinishReported(t *testing.T) {
	t.Parallel()
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketReported}
	finish := delegateFinishFromCore(delegatetree.PreparedFinish(packet))
	if finish.outcome != delegatestore.OutcomeCompleted {
		t.Fatalf("expected completed, got %v", finish.outcome)
	}
	if finish.disposition != delegatestore.DispositionReported {
		t.Fatalf("expected reported, got %v", finish.disposition)
	}
}

func TestDelegatePreparedFinishMissingTerminal(t *testing.T) {
	t.Parallel()
	packet := delegatetree.MissingTerminalPacket()
	finish := delegateFinishFromCore(delegatetree.PreparedFinish(packet))
	if finish.outcome != delegatestore.OutcomeFailed {
		t.Fatalf("expected failed, got %v", finish.outcome)
	}
	if finish.reason != "missing_terminal" {
		t.Fatalf("expected 'missing_terminal', got %q", finish.reason)
	}
}

func TestDelegatePreparedFinishTerminalErrorNoMetadata(t *testing.T) {
	t.Parallel()
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError}
	finish := delegateFinishFromCore(delegatetree.PreparedFinish(packet))
	if finish.outcome != delegatestore.OutcomeFailed {
		t.Fatalf("expected failed, got %v", finish.outcome)
	}
	if finish.reason != "terminal_error" {
		t.Fatalf("expected 'terminal_error', got %q", finish.reason)
	}
}

func TestDelegatePreparedFinishWithMetadata(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	metadata := delegateTerminalPacketMetadata{
		RunEndedAt: now.Format(time.RFC3339Nano),
		Outcome:    delegatestore.OutcomeFailed,
		Reason:     "custom failure",
	}
	raw, _ := json.Marshal(metadata)
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError, Metadata: raw}
	finish := delegateFinishFromCore(delegatetree.PreparedFinish(packet))
	if finish.outcome != delegatestore.OutcomeFailed {
		t.Fatalf("expected failed, got %v", finish.outcome)
	}
	if finish.reason != "custom failure" {
		t.Fatalf("expected 'custom failure', got %q", finish.reason)
	}
	if !finish.endedAt.Equal(now) {
		t.Fatalf("expected endedAt = %v, got %v", now, finish.endedAt)
	}
}

func TestDelegatePreparedFinishCancelled(t *testing.T) {
	t.Parallel()
	metadata := delegateTerminalPacketMetadata{
		Outcome: delegatestore.OutcomeCancelled,
		Reason:  "cancelled",
	}
	raw, _ := json.Marshal(metadata)
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError, Metadata: raw}
	finish := delegateFinishFromCore(delegatetree.PreparedFinish(packet))
	if finish.outcome != delegatestore.OutcomeCancelled {
		t.Fatalf("expected cancelled, got %v", finish.outcome)
	}
	if finish.reason != "cancelled" {
		t.Fatalf("expected 'cancelled', got %q", finish.reason)
	}
}

func TestDelegatePreparedFinishServerContinuationExhaustion(t *testing.T) {
	t.Parallel()
	resumable := true
	metadata := delegateTerminalPacketMetadata{
		Outcome:             delegatestore.OutcomeExhausted,
		ExhaustionBudget:    delegatestore.ExhaustionBudgetServerContinuations,
		ExhaustionLimit:     8,
		ExhaustionResumable: &resumable,
	}
	raw, _ := json.Marshal(metadata)
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError, Metadata: raw}
	finish := delegateFinishFromCore(delegatetree.PreparedFinish(packet))
	if finish.outcome != delegatestore.OutcomeExhausted {
		t.Fatalf("expected exhausted, got %v", finish.outcome)
	}
	if finish.reason != "server_continuation_budget_exhausted" {
		t.Fatalf("expected server-continuation reason, got %q", finish.reason)
	}
	if finish.exhaustionBudget != delegatestore.ExhaustionBudgetServerContinuations || finish.exhaustionLimit != 8 ||
		finish.exhaustionResumable == nil || !*finish.exhaustionResumable {
		t.Fatalf("restored exhaustion = budget %q limit %d resumable %v", finish.exhaustionBudget, finish.exhaustionLimit, finish.exhaustionResumable)
	}
}

func TestDelegatePreparedFinishCancelledWrongReason(t *testing.T) {
	t.Parallel()
	metadata := delegateTerminalPacketMetadata{
		Outcome: delegatestore.OutcomeCancelled,
		Reason:  "other_reason",
	}
	raw, _ := json.Marshal(metadata)
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError, Metadata: raw}
	finish := delegateFinishFromCore(delegatetree.PreparedFinish(packet))
	if finish.outcome != delegatestore.OutcomeFailed {
		t.Fatalf("expected failed (wrong reason for cancelled), got %v", finish.outcome)
	}
}

func TestDelegatePreparedFinishInvalidMetadata(t *testing.T) {
	t.Parallel()
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError, Metadata: json.RawMessage("invalid")}
	finish := delegateFinishFromCore(delegatetree.PreparedFinish(packet))
	if finish.outcome != delegatestore.OutcomeFailed {
		t.Fatalf("expected failed for invalid metadata, got %v", finish.outcome)
	}
	if finish.reason != "terminal_error" {
		t.Fatalf("expected 'terminal_error' default, got %q", finish.reason)
	}
}

// ---------------------------------------------------------------------------
// cloneDelegateTerminalPacket
// ---------------------------------------------------------------------------

func TestCloneDelegateTerminalPacket(t *testing.T) {
	t.Parallel()
	original := delegatestore.TerminalPacket{
		Kind:     delegatestore.PacketTerminalError,
		Message:  json.RawMessage(`"original"`),
		Warnings: []string{"w1"},
		Metadata: json.RawMessage(`{"key":"val"}`),
	}
	clone := delegatetree.CloneTerminalPacket(original)
	if clone.Kind != original.Kind {
		t.Fatalf("kind mismatch")
	}
	// Modify clone
	clone.Message[0] = 'X'
	if original.Message[0] == 'X' {
		t.Fatalf("expected Message to be deep-copied")
	}
	clone.Warnings[0] = "modified"
	if original.Warnings[0] == "modified" {
		t.Fatalf("expected Warnings to be deep-copied")
	}
}

func TestCloneDelegateTerminalPacketWithStructuredResultValid(t *testing.T) {
	t.Parallel()
	valid := true
	original := delegatestore.TerminalPacket{
		StructuredResult:      json.RawMessage(`{}`),
		StructuredResultValid: &valid,
	}
	clone := delegatetree.CloneTerminalPacket(original)
	if clone.StructuredResultValid == nil || *clone.StructuredResultValid != true {
		t.Fatalf("expected StructuredResultValid to be cloned")
	}
	// Modify clone
	*clone.StructuredResultValid = false
	if *original.StructuredResultValid == false {
		t.Fatalf("expected original to be unaffected")
	}
}

func TestCloneDelegateTerminalPacketNilStructuredResultValid(t *testing.T) {
	t.Parallel()
	original := delegatestore.TerminalPacket{
		StructuredResultValid: nil,
	}
	clone := delegatetree.CloneTerminalPacket(original)
	if clone.StructuredResultValid != nil {
		t.Fatalf("expected nil preserved")
	}
}

// ---------------------------------------------------------------------------
// delegateRunFinishedEvent
// ---------------------------------------------------------------------------

func TestDelegateRunFinishedEvent(t *testing.T) {
	t.Parallel()
	lease := delegateLease{delegateID: "dlg_1", generation: 5}
	now := time.Date(2025, 6, 15, 10, 0, 0, 0, time.UTC)
	packet := &delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError, Message: json.RawMessage(`"err"`)}
	event := delegatetree.RunFinishedEvent(delegateLeaseToCore(lease), delegatestore.OutcomeFailed, delegatestore.DispositionTerminalError, "test_reason", now, "del_1", packet)
	if event.Kind != delegatestore.EventDelegateRunFinished {
		t.Fatalf("kind = %v", event.Kind)
	}
	if event.DelegateID != "dlg_1" {
		t.Fatalf("delegateID = %q", event.DelegateID)
	}
	if event.RunFinished == nil {
		t.Fatalf("expected RunFinished")
	}
	if event.RunFinished.Generation != 5 {
		t.Fatalf("generation = %d", event.RunFinished.Generation)
	}
	if event.RunFinished.Outcome.Status != delegatestore.OutcomeFailed {
		t.Fatalf("outcome = %v", event.RunFinished.Outcome.Status)
	}
	if event.RunFinished.Outcome.Reason != "test_reason" {
		t.Fatalf("reason = %q", event.RunFinished.Outcome.Reason)
	}
	if !event.RunFinished.Outcome.EndedAt.Equal(now) {
		t.Fatalf("endedAt = %v", event.RunFinished.Outcome.EndedAt)
	}
	if event.RunFinished.Disposition != delegatestore.DispositionTerminalError {
		t.Fatalf("disposition = %v", event.RunFinished.Disposition)
	}
	if event.RunFinished.DeliveryID != "del_1" {
		t.Fatalf("deliveryID = %q", event.RunFinished.DeliveryID)
	}
	if event.RunFinished.Packet == nil {
		t.Fatalf("expected packet")
	}
}

func TestDelegateRunFinishedEventNilPacket(t *testing.T) {
	t.Parallel()
	lease := delegateLease{delegateID: "dlg_1", generation: 1}
	event := delegatetree.RunFinishedEvent(delegateLeaseToCore(lease), delegatestore.OutcomeCompleted, delegatestore.DispositionReported, "done", time.Now(), "del_1", nil)
	if event.RunFinished.Packet != nil {
		t.Fatalf("expected nil packet")
	}
}

// ---------------------------------------------------------------------------
// delegateFinishMetadataEvents
// ---------------------------------------------------------------------------

func TestDelegateFinishMetadataEventsNonExhausted(t *testing.T) {
	t.Parallel()
	events := []delegatestore.Event{
		{Kind: delegatestore.EventDelegateRunFinished, RunFinished: &delegatestore.RunFinished{}},
	}
	result := delegateFinishMetadataEvents(events, delegateLease{delegateID: "dlg_1"}, delegateFinish{}, delegatestore.OutcomeCompleted, "test")
	if len(result) != 1 {
		t.Fatalf("expected 1 event (non-exhausted, no change)")
	}
}

func TestDelegateFinishMetadataEventsExhausted(t *testing.T) {
	t.Parallel()
	events := []delegatestore.Event{
		{Kind: delegatestore.EventDelegateRunFinished, RunFinished: &delegatestore.RunFinished{}},
	}
	finish := delegateFinish{
		exhaustionBudget: delegatestore.ExhaustionBudgetTurns,
		exhaustionLimit:  10,
	}
	result := delegateFinishMetadataEvents(events, delegateLease{delegateID: "dlg_1"}, finish, delegatestore.OutcomeExhausted, "test")
	if len(result) != 1 {
		t.Fatalf("expected 1 event")
	}
	if result[0].RunFinished.Outcome.ExhaustionBudget != delegatestore.ExhaustionBudgetTurns {
		t.Fatalf("expected budget set")
	}
	if result[0].RunFinished.Outcome.ExhaustionLimit != 10 {
		t.Fatalf("expected limit set")
	}
}

func TestDelegateFinishMetadataEventsExhaustedNonResumable(t *testing.T) {
	t.Parallel()
	events := []delegatestore.Event{
		{Kind: delegatestore.EventDelegateRunFinished, RunFinished: &delegatestore.RunFinished{}},
	}
	resumable := false
	finish := delegateFinish{exhaustionResumable: &resumable}
	result := delegateFinishMetadataEvents(events, delegateLease{delegateID: "dlg_1"}, finish, delegatestore.OutcomeExhausted, "reason")
	if len(result) != 2 {
		t.Fatalf("expected 2 events (run finished + resumability closed)")
	}
	if result[1].Kind != delegatestore.EventDelegateResumabilityClosed {
		t.Fatalf("expected resumability closed event")
	}
}

func TestDelegateFinishMetadataEventsExhaustedResumable(t *testing.T) {
	t.Parallel()
	events := []delegatestore.Event{
		{Kind: delegatestore.EventDelegateRunFinished, RunFinished: &delegatestore.RunFinished{}},
	}
	resumable := true
	finish := delegateFinish{exhaustionResumable: &resumable}
	result := delegateFinishMetadataEvents(events, delegateLease{delegateID: "dlg_1"}, finish, delegatestore.OutcomeExhausted, "reason")
	if len(result) != 1 {
		t.Fatalf("expected 1 event (resumable, no closure)")
	}
	if result[0].RunFinished.Outcome.Resumable == nil || !*result[0].RunFinished.Outcome.Resumable {
		t.Fatalf("expected resumable=true set on outcome")
	}
}

func TestDelegateFinishMetadataEventsNoRunFinished(t *testing.T) {
	t.Parallel()
	events := []delegatestore.Event{
		{Kind: delegatestore.EventDelegateResumabilityClosed},
	}
	result := delegateFinishMetadataEvents(events, delegateLease{delegateID: "dlg_1"}, delegateFinish{}, delegatestore.OutcomeExhausted, "reason")
	if len(result) != 1 {
		t.Fatalf("expected 1 event unchanged (no RunFinished)")
	}
}

// ---------------------------------------------------------------------------
// terminalFinishBatch
// ---------------------------------------------------------------------------

func TestTerminalFinishBatch(t *testing.T) {
	t.Parallel()
	lease := delegateLease{delegateID: "dlg_1", generation: 3}
	now := time.Date(2025, 6, 15, 10, 30, 0, 0, time.UTC)
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError, Message: json.RawMessage(`"test"`)}

	terminal, finish := terminalFinishBatch(lease, delegatestore.OutcomeFailed, "test_reason", now, packet)

	if terminal.Kind != delegatestore.EventDelegateTerminalPrepared {
		t.Fatalf("terminal kind = %v", terminal.Kind)
	}
	if terminal.DelegateID != "dlg_1" {
		t.Fatalf("delegateID = %q", terminal.DelegateID)
	}
	if terminal.TerminalPrepared == nil {
		t.Fatalf("expected TerminalPrepared")
	}
	if terminal.TerminalPrepared.Generation != 3 {
		t.Fatalf("generation = %d", terminal.TerminalPrepared.Generation)
	}
	if terminal.TerminalPrepared.Packet.Kind != delegatestore.PacketTerminalError {
		t.Fatalf("packet kind = %v", terminal.TerminalPrepared.Packet.Kind)
	}

	if finish.Kind != delegatestore.EventDelegateRunFinished {
		t.Fatalf("finish kind = %v", finish.Kind)
	}
	if finish.RunFinished == nil {
		t.Fatalf("expected RunFinished")
	}
	if finish.RunFinished.Outcome.Status != delegatestore.OutcomeFailed {
		t.Fatalf("outcome = %v", finish.RunFinished.Outcome.Status)
	}
	if finish.RunFinished.Outcome.Reason != "test_reason" {
		t.Fatalf("reason = %q", finish.RunFinished.Outcome.Reason)
	}
	if !finish.RunFinished.Outcome.EndedAt.Equal(now) {
		t.Fatalf("endedAt = %v", finish.RunFinished.Outcome.EndedAt)
	}
	if finish.RunFinished.Disposition != delegatestore.DispositionTerminalError {
		t.Fatalf("disposition = %v", finish.RunFinished.Disposition)
	}
	if finish.RunFinished.DeliveryID != delegatetree.DeliveryID("dlg_1", 3) {
		t.Fatalf("deliveryID = %q", finish.RunFinished.DeliveryID)
	}
}

func TestDelegateWatch_FinishModes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		disposition delegatestore.RunDisposition
		emit        bool
		every       int
		wantNotice  bool
	}{
		{"reported/frame", delegatestore.DispositionReported, true, 1, false},
		{"reported/silent", delegatestore.DispositionReported, false, 1, true},
		{"reported/suppressed", delegatestore.DispositionReported, true, 2, true},
		{"failed/frame", delegatestore.DispositionTerminalError, true, 1, false},
		{"failed/silent", delegatestore.DispositionTerminalError, false, 1, true},
		{"quiet/frame", delegatestore.DispositionCompletedNoAction, true, 1, false},
		{"quiet/silent", delegatestore.DispositionCompletedNoAction, false, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var f *stableWatchRuntimeFixture
			if tc.disposition == delegatestore.DispositionCompletedNoAction {
				c, path := newControllerWithIdleDelegate(t, "dlg_source")
				startDelegateAttentionEvidenceGeneration(t, c, "dlg_source")
				f = bindStableWatchRuntime(t, nil, c, path)
			} else {
				f = newStableWatchRuntimeBase(t, nil)
			}
			_, err := jobWatchToolWithContext(t.Context(), f.root, map[string]any{
				"operation": "create", "source": "dlg_source", "events": []any{"assistant.tool"}, "every": tc.every,
			}, 4096)
			if err != nil {
				t.Fatal(err)
			}
			cfg := f.onlyWatchConfig(t)
			lease := leaseForRun(cfg.sourceDelegateID, cfg.sourceGeneration)
			if tc.emit {
				onSessionEventKD(f.sourceJM, events.EventToolCallEnd, events.ToolCallEndData{ToolName: "read_file"})
				if _, err := f.sourceJM.drainWatchSends(""); err != nil {
					t.Fatal(err)
				}
			}

			var plans delegateMutationPlans
			switch tc.disposition {
			case delegatestore.DispositionReported:
				packet := delegateControllerReportedPacket("result")
				if continued, _, err := f.controller.prepareSettlementForTest(lease, &packet); err != nil || continued {
					t.Fatalf("prepare reported result: continued=%t err=%v", continued, err)
				}
				plans, err = f.controller.FinishGeneration(lease, delegateFinish{})
			case delegatestore.DispositionTerminalError:
				plans, err = f.controller.FinishGeneration(lease, delegateFinish{outcome: delegatestore.OutcomeFailed, reason: "provider_failed"})
			case delegatestore.DispositionCompletedNoAction:
				plans, err = finishQuietWatchRun(t, f.controller, lease)
			}
			if err != nil {
				t.Fatal(err)
			}
			finish := latestDelegateControllerRunFinished(t, f.controller, lease.delegateID)
			if finish.Disposition != tc.disposition {
				t.Fatalf("disposition = %s, want %s", finish.Disposition, tc.disposition)
			}
			var want []string
			if tc.disposition != delegatestore.DispositionCompletedNoAction {
				want = append(want, delegateAttentionID(finish.DeliveryID))
			}
			got := drainWatchRunAttention(t, f, plans, len(want))
			clears := storedWatchSendEvents(t, f.sourceJM, jobstore.EventWatchCleared)
			if len(clears) != 1 || clears[0].WatchID != cfg.watchID || clears[0].Watch.Generation != cfg.generation {
				t.Fatalf("watch clears = %+v", clears)
			}
			sends := storedWatchSendEvents(t, f.sourceJM, jobstore.EventWatchSendDelivered)
			if len(sends) != 1 {
				t.Fatalf("watch deliveries = %d, want 1", len(sends))
			}
			send := sends[0].WatchSend
			if send.EndNotice != tc.wantNotice || send.Key.WatchID != cfg.watchID || send.Key.WatchGeneration != cfg.generation {
				t.Fatalf("unexpected delivery: %+v", send)
			}
			id := watch.StableAttentionID(*send)
			if tc.wantNotice {
				want = append(want, id)
			} else {
				want = append([]string{id}, want...)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("receiver attention = %v, want %v", got, want)
			}
		})
	}
}

func finishQuietWatchRun(t *testing.T, c *delegateTreeController, lease delegateLease) (delegateMutationPlans, error) {
	t.Helper()
	if recorded, err := c.recordAttentionNoAction(lease); err != nil || !recorded {
		t.Fatalf("record no action: recorded=%t err=%v", recorded, err)
	}
	claim, continued, err := c.BeginRunFinalization(lease, delegateSettlementOrdinary, nil)
	if err != nil || continued {
		t.Fatalf("begin finalization: continued=%t err=%v", continued, err)
	}
	testwait.Receive(t, "quiet finalization", claim.ready)
	if prepared, err := c.prepareNoAction(claim, delegateFinishFromRun(delegateTerminalRunInputs{})); err != nil || !prepared {
		t.Fatalf("prepare no action: prepared=%t err=%v", prepared, err)
	}
	return c.FinishNoAction(claim, "")
}

func TestDelegateWatch_FinishFailedStartOnlyReportsFailure(t *testing.T) {
	t.Parallel()
	c, path := newControllerWithIdleDelegate(t, "dlg_source")
	started := commitDelegateControllerStart(t, c, "dlg_source")
	f := bindStableWatchRuntime(t, nil, c, path)
	// A committed start cannot promise an end notice before it becomes ready.
	if _, err := jobWatchToolWithContext(t.Context(), f.root, map[string]any{
		"operation": "create", "source": "dlg_source", "events": []any{"assistant.tool"},
	}, 4096); err == nil {
		t.Fatal("watch accepted before input admission")
	}
	plans, _, err := c.FailCommittedStart(started.lease, delegateFinish{}, "construction_failed", nil)
	if err != nil {
		t.Fatal(err)
	}
	finish := latestDelegateControllerRunFinished(t, c, started.lease.delegateID)
	got := drainWatchRunAttention(t, f, plans, 1)
	if finish.Outcome.Status != delegatestore.OutcomeFailed || !slices.Equal(got, []string{delegateAttentionID(finish.DeliveryID)}) {
		t.Fatalf("outcome = %s, receiver attention = %v", finish.Outcome.Status, got)
	}
}

func drainWatchRunAttention(t *testing.T, f *stableWatchRuntimeFixture, plans delegateMutationPlans, wantPackets int) []string {
	t.Helper()
	if len(plans.deliveries) != wantPackets {
		t.Fatalf("ordinary packets = %d, want %d", len(plans.deliveries), wantPackets)
	}
	for _, plan := range plans.deliveries {
		if _, deferred, err := f.root.acceptDelegateDeliveryPlan(plan); err != nil || deferred {
			t.Fatalf("deliver packet: deferred=%t err=%v", deferred, err)
		}
	}
	if err := f.root.drainPendingWatchSends(t.Context()); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, e := range readAttentionTranscriptEntries(t, f.rootTranscriptPath) {
		ids = append(ids, e.Turn.AttentionID)
	}
	return ids
}
