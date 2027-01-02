package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/supervision/children"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// errDelegateLifecycleCanceled is the harness's stand-in for context.Canceled in the
// model's run-end taxonomy (the model file avoids importing context twice).
var errDelegateLifecycleCanceled = context.Canceled

// This file is the deterministic differential runner (spec: Project 1). It
// translates a byte sequence into an operation sequence, applies each
// operation to a real delegateTreeController, and asserts cross-layer
// agreement with the independent model (below in this file)
// plus invariants I1–I5 after every operation. Determinism: no wall-clock,
// no sleeps, no network; the controller harness uses a fixed clock; the
// runtime layer uses a scripted fake adapter and a FakeClock on the root.
//
// Operations are numbered per the spec's vocabulary. Op 13 (append failure)
// and op 14 (crash) are Task 2 and intentionally absent here.
//
// Single-delegate scope (spec: model state): the runner drives exactly one
// delegate's generation lifecycle, including steering and settlement-claim
// interactions, but not nested-delegate races.

// lifecycleOp identifies one decoded operation.
type lifecycleOp struct {
	code int // 1-12 per the spec vocabulary
	arg  int // sub-selection decoded from the same byte
}

// decodeDelegateLifecycleProgram maps a program of bytes onto the operation sequence. Each
// byte selects one operation (code 1-12, byte%12+1) and carries a sub-arg
// (byte/12) used by parameterized ops (run-end error class, finish flavor).
func decodeDelegateLifecycleProgram(program []byte) []lifecycleOp {
	ops := make([]lifecycleOp, 0, len(program))
	for _, b := range program {
		ops = append(ops, lifecycleOp{code: int(b%12) + 1, arg: int(b / 12)})
	}
	return ops
}

// delegateLifecycleRunEndErrorClass is op 8's selectable terminal error.
type delegateLifecycleRunEndErrorClass int

const (
	delegateLifecycleErrNil delegateLifecycleRunEndErrorClass = iota
	delegateLifecycleErrGeneric
	delegateLifecycleErrBudget
	delegateLifecycleErrCanceled
	delegateLifecycleErrJoinedBudgetCanceled
)

// lifecycleRunEndError returns the injected error for a class.
func delegateLifecycleRunEndError(class delegateLifecycleRunEndErrorClass) error {
	switch class {
	case delegateLifecycleErrGeneric:
		return errors.New("lifecycle: generic terminal failure")
	case delegateLifecycleErrBudget:
		return &budgetExhaustionError{Budget: exhaustedBudgetTurns, Limit: 23, Resumable: false}
	case delegateLifecycleErrCanceled:
		return context.Canceled
	case delegateLifecycleErrJoinedBudgetCanceled:
		return errors.Join(&budgetExhaustionError{Budget: exhaustedBudgetToolRounds, Limit: 17, Resumable: true}, context.Canceled)
	default:
		return nil
	}
}

// delegateLifecycleHarness is one differential run: a real controller, the model, and
// the observation plumbing. The controller harness matches
// FuzzDelegateControllerTransitions's shape: a real openDelegateTreeController
// over a delegatestore journal with a fixed clock and no goroutines.
type delegateLifecycleHarness struct {
	t          *testing.T
	c          *delegateTreeController
	model      delegateLifecycleModel
	delegateID string
	// root is the controller's root runtime: the receiver identity for
	// top-level deliveries (deliveryReceiverLocked("") returns
	// c.rootRuntime), with an attached root transcript so delivery
	// acknowledgements are durable.
	root *Session
	// runtime is the bound runtime session for steering paths.
	runtime *Session
	// stopDone is the current stop's done channel once a stop is requested.
	stopDone <-chan struct{}
}

// newDelegateLifecycleHarness seeds one delegate with the given binding kind and
// returns the harness with the model initialized from the same seed.
//
// Binding kinds (spec seed dimension):
//   - production start: evidence attached via the attention-evidence
//     CommitStart path (startDelegateAttentionEvidenceGeneration precedent),
//     requirement attention-only.
//   - legacy/manual binding: nil evidence (seedDelegateControllerRunningWithoutEvidence
//     precedent — the tolerance path in escalateCompletionRequirementLocked).
func newDelegateLifecycleHarness(t *testing.T, legacyBinding bool) *delegateLifecycleHarness {
	t.Helper()
	c, _ := newDelegateControllerTestHarness(t, 3, 2)
	h := &delegateLifecycleHarness{t: t, c: c, delegateID: "dlg_target"}
	// The root runtime is the delivery receiver for top-level delegates
	// (deliveryReceiverLocked("") → c.rootRuntime) and the root transcript
	// is the durable receiver identity (deliveryTranscriptIdentity uses
	// stateDir/rootSessionID). Without a root runtime, ReplayDeliveries
	// never returns a plan and op 12 would be dead.
	rootWriter, err := transcript.NewWriter(transcriptPath(c.stateDir, "root-session"), transcript.Header{SessionID: "root-session"})
	if err != nil {
		t.Fatalf("lifecycle root transcript: %v", err)
	}
	t.Cleanup(func() { _ = rootWriter.Close() })
	h.root = &Session{id: "root-session", stateDir: c.stateDir, delegateController: c}
	h.root.attachTranscript(rootWriter, nil)
	c.mu.Lock()
	c.rootRuntime = h.root
	c.mu.Unlock()
	if legacyBinding {
		seedDelegateControllerRunningWithoutEvidence(t, c, h.delegateID, "")
		attachDelegateSteerRuntime(t, c, h.delegateID, afero.NewMemMapFs())
		h.runtime = c.live[h.delegateID].runtime
		h.model = newDelegateLifecycleModel(false, false)
		// A legacy nil-evidence binding is running with no completion
		// requirement tracked (escalation is a no-op there).
		return h
	}
	seedDelegateControllerIdle(t, c, h.delegateID, "")
	lease := startDelegateAttentionEvidenceGeneration(t, c, h.delegateID)
	attachDelegateSteerRuntime(t, c, h.delegateID, afero.NewMemMapFs())
	h.runtime = c.live[h.delegateID].runtime
	h.model = newDelegateLifecycleModel(true, false)
	_ = lease
	return h
}

// observe reads the real controller state into a delegateLifecycleObservation.
func (h *delegateLifecycleHarness) observe() delegateLifecycleObservation {
	h.t.Helper()
	h.c.mu.Lock()
	defer h.c.mu.Unlock()
	obs := delegateLifecycleObservation{}
	aggregate := h.c.durable[h.delegateID]
	if aggregate != nil {
		obs.phase = aggregate.Phase
		obs.runOpen = aggregate.CurrentRunOpen
		obs.stopPending = aggregate.PendingStopSeq != 0
		obs.generation = aggregate.Generation
		if aggregate.LatestOutcome != nil {
			obs.lastOutcome = aggregate.LatestOutcome.Status
		}
		obs.exhausted = aggregate.LatestOutcome != nil && aggregate.LatestOutcome.Status == delegatestore.OutcomeExhausted
	}
	if live := h.c.live[h.delegateID]; live != nil && live.binding != nil {
		obs.evidencePresent = live.binding.evidence != nil
		if live.binding.evidence != nil {
			facts := live.binding.evidence.Facts()
			obs.reportRequired = facts.Requirement == children.ReportRequired
			obs.terminalSeen = facts.TerminalSeen
			obs.attentionNoAction = facts.Outcome == children.AttentionNoAction
		}
	}
	// I4: count acknowledged deliveries for the current generation.
	events, err := h.c.store.Load()
	if err != nil {
		h.t.Fatalf("lifecycle observe: load journal: %v", err)
	}
	acknowledged := map[string]bool{}
	for _, event := range events {
		if event.DelegateID != h.delegateID {
			continue
		}
		if event.DeliveryAcknowledged != nil {
			acknowledged[event.DeliveryAcknowledged.DeliveryID] = true
		}
	}
	delivered := 0
	// I4 is scoped to the model's current generation (opStartGeneration
	// resets the model; earlier generations carry their own deliveries).
	for _, event := range events {
		if event.DelegateID != h.delegateID || event.RunFinished == nil {
			continue
		}
		if event.RunFinished.Generation == h.model.generation && event.RunFinished.DeliveryID != "" && acknowledged[event.RunFinished.DeliveryID] {
			delivered++
		}
	}
	obs.deliveries = delivered
	obs.lastDisposition = delegateLifecycleLastDisposition(events, h.delegateID)
	return obs
}

// delegateLifecycleDispositionsAt returns the disposition for the most
// recent run-finished event of the delegate (observed directly from the
// journal), so the model's disposition agreement is read from the durable
// record rather than derived.
func delegateLifecycleLastDisposition(events []delegatestore.Event, delegateID string) delegatestore.RunDisposition {
	for _, event := range slices.Backward(events) {
		if event.DelegateID == delegateID && event.RunFinished != nil {
			return event.RunFinished.Disposition
		}
	}
	return ""
}

// check runs the per-op agreement check and invariants I1–I5.
func (h *delegateLifecycleHarness) check(opName string) {
	h.t.Helper()
	obs := h.observe()
	if err := h.model.agreeWithModel(opName, obs); err != nil {
		h.t.Fatal(err)
	}
	h.assertInvariants(obs)
}

// assertInvariants checks I1–I5 over the observation.
func (h *delegateLifecycleHarness) assertInvariants(obs delegateLifecycleObservation) {
	h.t.Helper()
	h.c.mu.Lock()
	defer h.c.mu.Unlock()

	// I1 — single authority: at most one open generation; CurrentRunOpen and
	// live-binding presence agree (outside the crash window, which Task 2
	// introduces — there is no crash here, so the agreement must always hold).
	aggregate := h.c.durable[h.delegateID]
	if aggregate == nil {
		h.t.Fatal("lifecycle I1: delegate aggregate disappeared")
	}
	live := h.c.live[h.delegateID]
	hasBinding := live != nil && live.binding != nil
	if aggregate.CurrentRunOpen && aggregate.Phase != delegatestore.PhaseRunning && aggregate.Phase != delegatestore.PhaseSettling && aggregate.Phase != delegatestore.PhaseStopping {
		h.t.Fatalf("lifecycle I1: run open in phase %s", aggregate.Phase)
	}
	if aggregate.CurrentRunOpen != hasBinding {
		h.t.Fatalf("lifecycle I1: CurrentRunOpen=%t but binding present=%t", aggregate.CurrentRunOpen, hasBinding)
	}
	if hasBinding && live.binding.Lease().generation != aggregate.Generation {
		h.t.Fatalf("lifecycle I1: binding generation %d != aggregate generation %d", live.binding.Lease().generation, aggregate.Generation)
	}

	// I2 — legal transitions: the durable phase sequence is a path in the
	// model's table. Replay the journal's phase sequence.
	events, err := h.c.store.Load()
	if err != nil {
		h.t.Fatalf("lifecycle I2: load journal: %v", err)
	}
	previous := delegatestore.Phase("")
	seen := false
	for _, event := range events {
		if event.DelegateID != h.delegateID {
			continue
		}
		next, ok := delegateLifecyclePhaseAfterEvent(event, previous)
		if !ok {
			continue // event does not move this delegate's phase
		}
		if !seen {
			// The first phase-moving event creates the delegate; there is no
			// prior phase to transition from.
			previous = next
			seen = true
			continue
		}
		if !legalDelegateLifecyclePhaseTransition(previous, next) {
			h.t.Fatalf("lifecycle I2: illegal phase transition %s -> %s (event %s)", previous, next, event.Kind)
		}
		previous = next
	}

	// I3 — stop precedence (event-scoped): a RunFinished journaled after a
	// covering stop request has outcome neither completed nor
	// completed_no_action. (A finish before the stop keeps its outcome.)
	var stopSeq uint64
	for _, event := range events {
		if event.DelegateID != h.delegateID {
			continue
		}
		if event.SubtreeStopRequested != nil {
			stopSeq = event.Seq
			continue
		}
		if event.SubtreeStopCompleted != nil {
			stopSeq = 0
			continue
		}
		if event.RunFinished != nil && stopSeq != 0 {
			status := event.RunFinished.Outcome.Status
			disposition := event.RunFinished.Disposition
			if status == delegatestore.OutcomeCompleted || disposition == delegatestore.DispositionCompletedNoAction {
				h.t.Fatalf("lifecycle I3: run finished after covering stop %d with outcome %s / disposition %s", stopSeq, status, disposition)
			}
		}
	}

	// I4 — delivery uniqueness: at most one parent delivery executed and
	// acknowledged per generation, and none for completed_no_action.
	acknowledged := map[string]bool{}
	for _, event := range events {
		if event.DelegateID == h.delegateID && event.DeliveryAcknowledged != nil {
			acknowledged[event.DeliveryAcknowledged.DeliveryID] = true
		}
	}
	perGeneration := map[uint64]int{}
	for _, event := range events {
		if event.DelegateID != h.delegateID || event.RunFinished == nil {
			continue
		}
		finished := event.RunFinished
		if finished.Disposition == delegatestore.DispositionCompletedNoAction {
			if finished.DeliveryID != "" {
				h.t.Fatal("lifecycle I4: completed_no_action finish carries a delivery id")
			}
			if acknowledged[finished.DeliveryID] {
				h.t.Fatal("lifecycle I4: completed_no_action finish acknowledged a delivery")
			}
			continue
		}
		if finished.DeliveryID == "" {
			continue
		}
		if !acknowledged[finished.DeliveryID] {
			continue // pending, not acknowledged
		}
		perGeneration[finished.Generation]++
		if perGeneration[finished.Generation] > 1 {
			h.t.Fatalf("lifecycle I4: generation %d acknowledged %d deliveries", finished.Generation, perGeneration[finished.Generation])
		}
	}

	// I5 — report requirement: if any report-requiring work was admitted
	// with evidence present, the final outcome is not completed_no_action.
	// With nil evidence, escalation is a no-op and legacy rules apply.
	if h.model.evidencePresent && h.model.reportRequired {
		for _, event := range events {
			if event.DelegateID != h.delegateID || event.RunFinished == nil {
				continue
			}
			// Only the model's current generation is bound to its
			// requirement state (opStartGeneration resets the model);
			// earlier generations carry their own.
			if event.RunFinished.Generation != h.model.generation {
				continue
			}
			if event.RunFinished.Disposition == delegatestore.DispositionCompletedNoAction {
				h.t.Fatal("lifecycle I5: report-requiring generation with evidence finished completed_no_action")
			}
		}
	}
}

// delegateLifecyclePhaseAfterEvent returns the delegate's phase after one journal
// event, mirroring the fold's per-event phase effects.
func delegateLifecyclePhaseAfterEvent(event delegatestore.Event, previous delegatestore.Phase) (delegatestore.Phase, bool) {
	switch event.Kind {
	case delegatestore.EventDelegateCreated:
		if event.Created != nil && !event.Created.Descriptor.Resumable {
			return delegatestore.PhaseClosed, true
		}
		return delegatestore.PhaseIdle, true
	case delegatestore.EventDelegateRunStarted:
		return delegatestore.PhaseRunning, true
	case delegatestore.EventDelegateTerminalPrepared:
		return delegatestore.PhaseSettling, true
	case delegatestore.EventDelegateRunFinished:
		// The fold keeps the aggregate's resumability: a resumable delegate
		// returns to idle, a non-resumable one to closed (op 8's
		// non-resumable budget class closes resumability alongside the finish).
		// The event carries no resumability, so the caller's replay tracks it:
		// a ResumabilityClosed event in the same batch tells closed from idle.
		return delegatestore.PhaseIdle, true
	case delegatestore.EventDelegateResumabilityClosed:
		if previous == delegatestore.PhaseIdle {
			return delegatestore.PhaseClosed, true
		}
		return previous, true
	case delegatestore.EventDelegateSubtreeStopRequested:
		if previous == delegatestore.PhaseClosed {
			// A stop request on a closed delegate journals legally but leaves
			// the phase unchanged (the fold skips Closed): there is no phase
			// transition to check.
			return previous, false
		}
		return delegatestore.PhaseStopping, true
	case delegatestore.EventDelegateSubtreeStopCompleted:
		if previous == delegatestore.PhaseIdle {
			// The covered member's run already finished back to idle before
			// the stop completed; the completion confirms idle (a no-op on
			// the phase — the fold re-assigns the same value).
			return previous, false
		}
		if previous == delegatestore.PhaseClosed {
			// The fold's applySubtreeStopCompleted keeps non-resumable members
			// closed (resumable members return to idle): the completion
			// confirms closed, a no-op on the phase.
			return previous, false
		}
		return delegatestore.PhaseIdle, true
	default:
		return previous, false
	}
}

// applyLifecycleOp applies one operation to the real controller and mirrors
// it in the model. Operations that are not applicable in the current state are
// no-ops in both layers (the controller rejects them; the model ignores them),
// which keeps a single byte program covering the whole state space.
func (h *delegateLifecycleHarness) applyLifecycleOp(op lifecycleOp) string {
	h.t.Helper()
	switch op.code {
	case 1: // start a generation (trigger: user work / shell attention)
		return h.opStartGeneration(op)
	case 2: // admit report-requiring work
		return h.opAdmitReportWork(op)
	case 3: // admit system-only work (attention, notification)
		return "admit-system-only"
	case 4: // bare attention response
		return h.opBareAttention()
	case 5: // terminal communicate
		return h.opTerminalCommunicate()
	case 6: // supervision-boundary decision
		return h.opSupervisionBoundary(op)
	case 7: // bounded nudge continuation
		return h.opNudgeContinuation(op)
	case 8: // run-end error injection
		return h.opRunEndError(op)
	case 9: // stop request
		return h.opStopRequest()
	case 10: // ordinary finish
		return h.opOrdinaryFinish(op)
	case 11: // no-action finish (claim path)
		return h.opNoActionFinish()
	case 12: // delivery execution + acknowledgment
		return h.opDelivery()
	default:
		return "unknown"
	}
}

// opStartGeneration starts a new generation when the delegate is idle
// (trigger attention keeps the evidence path reachable on restarts).
func (h *delegateLifecycleHarness) opStartGeneration(_ lifecycleOp) string {
	h.c.mu.Lock()
	aggregate := h.c.durable[h.delegateID]
	phase := delegatestore.PhaseIdle
	if aggregate != nil {
		phase = aggregate.Phase
	}
	h.c.mu.Unlock()
	if phase != delegatestore.PhaseIdle {
		return "start-suppressed"
	}
	lease := startDelegateAttentionEvidenceGeneration(h.t, h.c, h.delegateID)
	attachDelegateSteerRuntime(h.t, h.c, h.delegateID, afero.NewMemMapFs())
	h.runtime = h.c.live[h.delegateID].runtime
	// A fresh generation resets the model (the previous run finished back to
	// idle before this start).
	h.model = newDelegateLifecycleModel(true, false)
	h.model.generation = lease.generation
	return "start-generation"
}

// opAdmitReportWork admits report-requiring work via a steering bind (the
// evidence-path escalation trigger). On the legacy nil-evidence binding the
// production escalation is a no-op (the tolerance path).
func (h *delegateLifecycleHarness) opAdmitReportWork(_ lifecycleOp) string {
	if !h.currentRunOpen() {
		return "report-work-suppressed"
	}
	if _, err := h.c.Steer(h.t.Context(), rootDelegateActor("root-session"), h.delegateID, "lifecycle report work"); err != nil {
		return "report-work-rejected"
	}
	// Bind the steer through a model request so the escalation path runs
	// (CompleteModelRequest consumes admitted steering and escalates).
	if _, err := completeDelegateModelRequest(h.c, h.currentLease()); err != nil {
		return "report-work-unbound"
	}
	// B-S1 targeted assertion: production's evidence requirement must have
	// transitioned exactly as the model predicts — report-required when
	// evidence is present (escalateCompletionRequirementLocked), unchanged
	// when it is nil (the legacy tolerance path). A production
	// under-action here must fail this op, not just desync the mirror.
	h.c.mu.Lock()
	var requirement children.Requirement
	requirementSet := false
	if live := h.c.live[h.delegateID]; live != nil && live.binding != nil && live.binding.evidence != nil {
		requirement = live.binding.evidence.Facts().Requirement
		requirementSet = true
	}
	h.c.mu.Unlock()
	if h.model.evidencePresent {
		if !requirementSet || requirement != children.ReportRequired {
			h.t.Fatalf("lifecycle differential: report work: evidence requirement = %v (set:%t), want report-required on the evidence path", requirement, requirementSet)
		}
	} else if requirementSet && requirement == children.ReportRequired {
		h.t.Fatal("lifecycle differential: report work: legacy nil-evidence binding escalated to report-required")
	}
	h.model.admitReportRequiringWork()
	return "admit-report-work"
}

// opBareAttention records the attention no-action outcome when eligible
// (op 4).
func (h *delegateLifecycleHarness) opBareAttention() string {
	if !h.currentRunOpen() {
		return "bare-attention-suppressed"
	}
	lease := h.currentLease()
	// B-S1 targeted assertion input: predict eligibility from the model
	// before asking production, so the returned eligibility is checked
	// against an expectation rather than merely mirrored. The predicate is
	// production's exact shape: evidence present (completionEvidenceLocked
	// rejects nil evidence with a stale-lease error), requirement still
	// attention-only, and no terminal seen. Production re-records an
	// already-recorded outcome (it does not check the existing outcome), so
	// a prior no-action does not make the second call ineligible.
	wantRecorded := h.model.evidencePresent && !h.model.reportRequired && !h.model.terminalSeen
	recorded, err := h.c.recordAttentionNoAction(lease)
	if err != nil {
		return "bare-attention-rejected"
	}
	if recorded != wantRecorded {
		h.t.Fatalf("lifecycle differential: bare attention: recordAttentionNoAction recorded=%t, want %t (model eligibility)", recorded, wantRecorded)
	}
	if !recorded {
		return "bare-attention-ineligible"
	}
	h.model.recordAttentionNoAction()
	return "bare-attention-no-action"
}

// opTerminalCommunicate latches terminalSeen (op 5).
func (h *delegateLifecycleHarness) opTerminalCommunicate() string {
	if !h.currentRunOpen() {
		return "terminal-communicate-suppressed"
	}
	if err := h.c.recordTerminalSeen(h.currentLease()); err != nil {
		return "terminal-communicate-rejected"
	}
	h.model.recordTerminalSeen()
	return "terminal-communicate"
}

// opSupervisionBoundary drives the supervision-boundary decision (op 6):
// pending steers → continue; suppression arbitration.
func (h *delegateLifecycleHarness) opSupervisionBoundary(_ lifecycleOp) string {
	if !h.currentRunOpen() {
		return "supervision-suppressed"
	}
	boundary, err := h.c.SupervisionBoundary(h.currentLease(), delegateSettlementOrdinary)
	if err != nil {
		return "supervision-busy"
	}
	// B-S2 targeted assertion: with no pending steers, the boundary must
	// proceed (continue requires pending steers; suppress requires a
	// closing/stopping/recovery state the model would know about).
	if boundary == delegateSupervisionContinue && !h.modelHasPendingSteers() {
		h.t.Fatal("lifecycle differential: supervision: continue without pending steers")
	}
	switch boundary {
	case delegateSupervisionContinue:
		return "supervision-continue"
	case delegateSupervisionSuppress:
		return "supervision-suppress"
	default:
		return "supervision-proceed"
	}
}

// modelHasPendingSteers reports whether the model expects pending steers
// (admitted via op 2 and not yet bound). The controller-level harness binds
// steers synchronously in op 2, so the model tracks no persistent steers.
func (h *delegateLifecycleHarness) modelHasPendingSteers() bool {
	return false
}

// opNudgeContinuation drives the needs-nudge decision → nudge → outcome
// chain (op 7) at the controller level: the completion decision selects
// nudge, and a subsequent report work admission resolves it.
func (h *delegateLifecycleHarness) opNudgeContinuation(_ lifecycleOp) string {
	if !h.currentRunOpen() {
		return "nudge-suppressed"
	}
	decision, err := h.c.completionDecision(h.currentLease())
	if err != nil {
		return "nudge-decision-error"
	}
	// B-S2 targeted assertion: the decision must match the model's
	// prediction, so every branch (needs-nudge / finish-no-action /
	// existing-terminal) is checked against an expectation rather than
	// merely labeled.
	wantDecision := h.model.completionDecisionPrediction()
	if decision != wantDecision {
		h.t.Fatalf("lifecycle differential: nudge: completionDecision=%v, model=%v", decision, wantDecision)
	}
	switch decision {
	case children.NeedsNudge:
		// The bounded nudge fires when no report has landed yet. The model
		// records the requirement only when the run's entry kind actually
		// required a report; the attention trigger starts attention-only, so
		// a needs-nudge decision alone does not escalate the requirement —
		// the nudge's outcome (a report or bare response) decides.
		return "nudge-needs-report"
	case children.FinishNoAction:
		return "nudge-no-action"
	default:
		return "nudge-existing-terminal"
	}
}

// opRunEndError injects a selected terminal run error through the real
// subagent run path (op 8): BeginRunFinalization with the error bound, then
// the finish. This is what makes the exhaustion-overwrite class reachable.
func (h *delegateLifecycleHarness) opRunEndError(op lifecycleOp) string {
	if !h.currentRunOpen() {
		return "run-end-suppressed"
	}
	class := delegateLifecycleRunEndErrorClass(op.arg % 5)
	cancelRequested := (op.arg/5)%2 == 1
	err := delegateLifecycleRunEndError(class)
	lease := h.currentLease()

	// Mirror (*subagent).run's finalization. The settlement mode is predicted
	// by the model's own copy (settlementModeForRun) and asserted against
	// the production projection (delegateSettlementModeForRun) — B-S3: the
	// claim production granted must be the mode both copies predict.
	mode := h.model.settlementModeForRun(err, cancelRequested)
	if productionMode := delegateSettlementModeForRun(err, cancelRequested); productionMode != mode {
		h.t.Fatalf("lifecycle differential: run end: production settlement mode=%v, model=%v (settlement-mode divergence)", productionMode, mode)
	}
	claim, continued, beginErr := h.c.BeginRunFinalization(lease, mode, err)
	if beginErr != nil {
		return "run-end-begin-rejected"
	}
	if continued {
		return "run-end-continued"
	}
	<-claim.ready
	if _, err := h.c.AttentionResolutionsForFinalization(claim); err != nil {
		return "run-end-attention-error"
	}
	// The model predicts the finish outcome with its own independent copy of
	// the finish-path outcome selection (finishOutcomeFromRun) and the
	// run-end classification (classifyRunEnd); the finish handed to
	// production is built by the production finish-from-run builder from the
	// sampled error. The two copies must agree — including under the joined
	// budget+Canceled error, where the exhaustion-overwrite bug split them.
	modelStatus, exhaustionFromRunError := h.model.classifyRunEnd(err, cancelRequested)
	modelFinishStatus := h.model.finishOutcomeFromRun(err, false)
	// The two model copies intentionally differ on one input: the joined
	// budget+Canceled error under cancelRequested. classifyRunEnd (the run
	// loop's a.err/status projection) pins Cancelled there — the joined error
	// is kept verbatim and no exhaustion payload exists — while
	// finishOutcomeFromRun (the packet/outcome projection) still selects
	// exhausted because delegateFinishFromRun tests the budget
	// component before the canceled test. That split is the exhaustion-
	// overwrite boundary, so the harness pins each copy against its own
	// production counterpart below rather than against each other.
	finish := delegateFinishFromRun(delegateTerminalRunInputs{
		runErr:  err,
		endedAt: h.c.now(),
	})
	productionClass := classifyRunEnd(err, cancelRequested)
	if finish.outcome != modelFinishStatus {
		h.t.Fatalf("lifecycle differential: run end: production finish outcome=%s, model finish=%s (exhaustion-overwrite divergence)", finish.outcome, modelFinishStatus)
	}
	if delegatestore.OutcomeStatus(productionClass.status) != modelStatus {
		h.t.Fatalf("lifecycle differential: run end: production classifyRunEnd status=%s, model=%s (run-end classification divergence)", productionClass.status, modelStatus)
	}
	if (productionClass.exhaustion != nil) != exhaustionFromRunError {
		h.t.Fatalf("lifecycle differential: run end: production exhaustion payload=%t, model=%t (exhaustion-overwrite payload divergence)", productionClass.exhaustion != nil, exhaustionFromRunError)
	}
	if claim.mode == delegateSettlementTerminal {
		finishPlans, finishErr := h.c.FinishGeneration(lease, finish)
		if finishErr != nil {
			return "run-end-finish-error"
		}
		h.executeRunEndPlans(finishPlans)
		h.applyRunEndModelFinish(finish.outcome, finish.disposition, exhaustionFromRunError, nonResumableExhaustion(finish))
		h.reconcileModelStopAfterFinish()
		return "run-end-terminal"
	}
	// Ordinary settlement: prepare the packet through the claim, then finish.
	if _, settleErr := h.c.CompleteSettlement(claim, finish.packet); settleErr != nil {
		return "run-end-settle-error"
	}
	finishPlans, finishErr := h.c.FinishGeneration(lease, finish)
	if finishErr != nil {
		return "run-end-finish-error"
	}
	h.executeRunEndPlans(finishPlans)
	h.applyRunEndModelFinish(finish.outcome, finish.disposition, exhaustionFromRunError, nonResumableExhaustion(finish))
	h.reconcileModelStopAfterFinish()
	return "run-end-ordinary"
}

// executeRunEndPlans executes op 8's finish plans through the root runtime
// (M1: the plans are the parent-visible half of the run's terminal result;
// discarding them orphaned the delivery claim so op-8 deliveries only ever
// acknowledged through a later stop drain) and mirrors the acknowledged
// count in the model.
func (h *delegateLifecycleHarness) executeRunEndPlans(finishPlans delegateMutationPlans) {
	acknowledged, execErr := h.executeLifecyclePlans(finishPlans)
	if execErr != nil {
		h.t.Fatalf("lifecycle run end: execute plans: %v", execErr)
	}
	h.model.delivered += acknowledged
}

// nonResumableExhaustion reports whether the finish is a non-resumable
// exhaustion (which appends a resumability closure and ends in PhaseClosed).
func nonResumableExhaustion(finish delegateFinish) bool {
	return finish.outcome == delegatestore.OutcomeExhausted && finish.exhaustionResumable != nil && !*finish.exhaustionResumable
}

// applyRunEndModelFinish records a run-end finish in the model, including the
// exhaustion-payload source decision (the exhaustion-overwrite guard).
func (h *delegateLifecycleHarness) applyRunEndModelFinish(status delegatestore.OutcomeStatus, disposition delegatestore.RunDisposition, exhaustionFromRunError bool, nonResumableExhaustion bool) {
	if exhaustionFromRunError && status == delegatestore.OutcomeExhausted {
		h.model.setExhaustionFromRunError()
	}
	h.c.mu.Lock()
	stopSeq := uint64(0)
	if aggregate := h.c.durable[h.delegateID]; aggregate != nil {
		stopSeq = aggregate.PendingStopSeq
	}
	h.c.mu.Unlock()
	h.model.finish(status, disposition, stopSeq)
	if nonResumableExhaustion {
		// Non-resumable exhaustion closes the delegate (the finish appends a
		// resumability closure alongside the run-finished event).
		h.model.phase = delegatestore.PhaseClosed
	}
}

// reconcileModelStopAfterFinish aligns the model with the durable state
// after a run-end finish that landed under a pending stop: the fold records
// the finish and the stop keeps the phase in stopping with outcome stopped
// until SubtreeStopCompleted.
func (h *delegateLifecycleHarness) reconcileModelStopAfterFinish() {
	h.c.mu.Lock()
	aggregate := h.c.durable[h.delegateID]
	h.c.mu.Unlock()
	if aggregate == nil || aggregate.PendingStopSeq == 0 {
		return
	}
	h.model.stopPending = true
	h.model.phase = delegatestore.PhaseStopping
	h.model.lastOutcome = delegatestore.OutcomeStopped
	h.model.lastDisposition = delegatestore.DispositionTerminalError
	// The durable RunFinished.Outcome.Status is ground truth: a stop-covered
	// finish publishes stopped, so any exhaustion the pre-stop classification
	// predicted (including its payload source) no longer holds.
	h.model.exhausted = false
	h.model.exhaustionSource = delegateLifecycleExhaustionNone
}

// opStopRequest requests a subtree stop before finalization (op 9). The stop
// is drained synchronously through Reconcile — never StopSubtreeAndDrive.
func (h *delegateLifecycleHarness) opStopRequest() string {
	h.c.mu.Lock()
	aggregate := h.c.durable[h.delegateID]
	h.c.mu.Unlock()
	if aggregate == nil {
		return "stop-suppressed"
	}
	result, cancelPlan, plans, err := h.c.StopSubtree(rootDelegateActor("root-session"), h.delegateID)
	if err != nil {
		return "stop-rejected"
	}
	executeDelegateCancelPlan(cancelPlan)
	if _, err := h.executeLifecyclePlans(plans); err != nil {
		h.t.Fatalf("lifecycle stop: execute plans: %v", err)
	}
	h.model.requestStop()
	h.stopDone = result.done
	// Drain the stop synchronously via the real reconcile path. The drain
	// accumulates acknowledged deliveries (a drain pass may pump a pending
	// delivery through the root receiver), so the model's delivered count
	// must absorb them — R1: the previous inline loop discarded the count
	// and desynced the model.
	acknowledged, drainErr := h.drainPendingStop()
	if drainErr != nil {
		h.t.Fatalf("lifecycle stop: drain: %v", drainErr)
	}
	h.model.delivered += acknowledged
	h.c.mu.Lock()
	stopDone := h.c.stop == nil
	h.c.mu.Unlock()
	if !stopDone {
		// The stop is waiting on the open generation's finish (or an
		// in-flight runner this harness never launches). The pending stop
		// legitimately persists; the model keeps stopPending until the
		// stop completes.
		h.model.requestStop()
		return "stop-requested-pending"
	}
	h.model.completeStop()
	return "stop-requested"
}

// opOrdinaryFinish performs an ordinary FinishGeneration (op 10).
func (h *delegateLifecycleHarness) opOrdinaryFinish(op lifecycleOp) string {
	if !h.currentRunOpen() {
		return "finish-suppressed"
	}
	lease := h.currentLease()
	finish := delegateFinish{outcome: delegatestore.OutcomeCompleted, reason: "lifecycle ordinary finish", endedAt: h.c.now()}
	switch op.arg % 3 {
	case 0:
		packet := delegateControllerReportedPacket("lifecycle report")
		finish.packet = &packet
		finish.disposition = delegatestore.DispositionReported
	case 1:
		packet := delegatetree.TerminalErrorPacket("lifecycle terminal error")
		finish.packet = &packet
		finish.outcome = delegatestore.OutcomeFailed
		finish.disposition = delegatestore.DispositionTerminalError
	default:
		packet := delegatetree.TerminalErrorPacket("lifecycle missing terminal")
		finish.packet = &packet
		finish.outcome = delegatestore.OutcomeFailed
		finish.disposition = delegatestore.DispositionTerminalError
	}
	// The arg's deferred bit makes the root receiver "processing" during the
	// finish, so the finish's delivery plans are deferred into the root's
	// delivery queue (acceptDelegateDeliveryPlan's processing path) instead
	// of acknowledging inline — the state op 12 pumps.
	deferredReceiver := (op.arg/3)%2 == 1
	if deferredReceiver {
		h.root.mu.Lock()
		h.root.state = SessionProcessing
		h.root.mu.Unlock()
	}
	finishPlans, err := h.c.FinishGeneration(lease, finish)
	if err != nil {
		h.resetRootProcessing(deferredReceiver)
		return "finish-rejected"
	}
	// The finish's delivery plans are the parent-visible half of the
	// generation's terminal result; execute them through the root runtime
	// (full BeginDelivery → durable append → CompleteDelivery path) instead
	// of leaving a claim orphaned.
	acknowledged, execErr := h.executeLifecyclePlans(finishPlans)
	h.resetRootProcessing(deferredReceiver)
	if execErr != nil {
		h.t.Fatalf("lifecycle finish: execute plans: %v", execErr)
	}
	h.model.delivered += acknowledged
	h.c.mu.Lock()
	stopSeq := uint64(0)
	phase := delegatestore.PhaseIdle
	if aggregate := h.c.durable[h.delegateID]; aggregate != nil {
		stopSeq = aggregate.PendingStopSeq
		phase = aggregate.Phase
	}
	h.c.mu.Unlock()
	h.model.finish(finish.outcome, finish.disposition, stopSeq)
	if phase == delegatestore.PhaseStopping {
		// The finish landed under a covering stop that has not completed yet:
		// the fold forces the outcome to stopped and keeps the phase in
		// stopping until SubtreeStopCompleted. The model rewrite lives in
		// reconcileModelStopAfterFinish so both finish paths share it.
		h.reconcileModelStopAfterFinish()
		// The finish is what the pending stop was waiting on; drain it to
		// completion through the real reconcile path (production's stop
		// driver does this — StopSubtreeAndDrive — which this harness
		// replaces with a synchronous drain).
		acknowledgedByDrain, drainErr := h.drainPendingStop()
		if drainErr != nil {
			h.t.Fatalf("lifecycle finish: drain stop: %v", drainErr)
		}
		h.model.delivered += acknowledgedByDrain
		// The drain completed the stop (SubtreeStopCompleted): pending stop
		// clears and the phase returns to idle for the resumable delegate,
		// keeping the stopped outcome.
		h.model.completeStop()
	}
	if deferredReceiver {
		return "ordinary-finish-deferred-delivery"
	}
	return "ordinary-finish"
}

// resetRootProcessing restores the root receiver's idle state after a
// deferred finish, so subsequent operations see an idle receiver.
func (h *delegateLifecycleHarness) resetRootProcessing(deferred bool) {
	if !deferred {
		return
	}
	h.root.mu.Lock()
	h.root.state = SessionIdle
	h.root.mu.Unlock()
}

// drainPendingStop runs the real reconcile loop until the pending stop
// completes. It is the synchronous replacement for production's stop driver
// (StopSubtreeAndDrive's runStopReconcileDriver goroutine): op 9 issues the
// stop, and the finish that the stop was waiting on drains it here.
func (h *delegateLifecycleHarness) drainPendingStop() (int, error) {
	totalAcknowledged := 0
	for {
		h.c.mu.Lock()
		pending := h.c.stop
		h.c.mu.Unlock()
		if pending == nil {
			return totalAcknowledged, nil
		}
		evidence, err := collectDelegateReconcileEvidence(h.c.stateDir, h.c.ReconcileRequirements())
		if err != nil {
			return 0, err
		}
		reconcilePlans, err := h.c.Reconcile(evidence)
		if err != nil {
			return 0, err
		}
		progress := len(reconcilePlans.updates) != 0 || len(reconcilePlans.deliveries) != 0 ||
			len(reconcilePlans.attention) != 0 || len(reconcilePlans.shellRepairs) != 0 ||
			reconcilePlans.attentionFinalization != nil
		acknowledged, err := h.executeLifecyclePlans(reconcilePlans)
		if err != nil {
			return acknowledged, err
		}
		totalAcknowledged += acknowledged
		h.c.mu.Lock()
		stillPending := h.c.stop
		h.c.mu.Unlock()
		if stillPending == pending && !progress {
			// No progress: the stop is waiting on something this harness
			// never launches. Leave it pending (the model keeps stopPending).
			return totalAcknowledged, nil
		}
	}
}

// opNoActionFinish performs the no-action finish through the claim path
// (op 11): BeginRunFinalization with a nil run error, prepareNoAction, then
// FinishNoAction. This is the #580 no-action selection path.
func (h *delegateLifecycleHarness) opNoActionFinish() string {
	if !h.currentRunOpen() {
		return "no-action-suppressed"
	}
	lease := h.currentLease()
	claim, continued, err := h.c.BeginRunFinalization(lease, delegateSettlementOrdinary, nil)
	if err != nil {
		return "no-action-begin-rejected"
	}
	if continued {
		return "no-action-continued"
	}
	<-claim.ready
	if _, err := h.c.AttentionResolutionsForFinalization(claim); err != nil {
		return "no-action-attention-error"
	}
	fallback := delegateFinish{outcome: delegatestore.OutcomeCompleted, disposition: delegatestore.DispositionReported, reason: "lifecycle fallback", endedAt: h.c.now()}
	prepared, prepareErr := h.c.prepareNoAction(claim, fallback)
	if prepareErr != nil {
		return "no-action-prepare-error"
	}
	if !prepared {
		// Production refused the no-action finish the model says is
		// eligible: that refusal is the #580 no-action-selection defect
		// class (the durable store knew completed_no_action; the runtime
		// path could not select it).
		if h.model.noActionEligible(true) {
			h.t.Fatal("lifecycle differential: no-action: production refused an eligible no-action finish (#580 selection class)")
		}
		return "no-action-ineligible"
	}
	if !h.model.noActionEligible(true) {
		h.t.Fatal("lifecycle differential: no-action: production prepared but model ineligible")
	}
	if _, finishErr := h.c.FinishNoAction(claim, ""); finishErr != nil {
		// Production prepared the eligible no-action finish but could not
		// execute it: the durable store selected completed_no_action while
		// the finish path refused — the #580 no-action-selection defect class.
		h.t.Fatalf("lifecycle differential: no-action: FinishNoAction failed on an eligible prepared claim (#580 selection class): %v", finishErr)
	}
	h.c.mu.Lock()
	stopSeq := uint64(0)
	if aggregate := h.c.durable[h.delegateID]; aggregate != nil {
		stopSeq = aggregate.PendingStopSeq
	}
	h.c.mu.Unlock()
	h.model.finish(delegatestore.OutcomeCompleted, delegatestore.DispositionCompletedNoAction, stopSeq)
	return "no-action-finish"
}

// opDelivery executes and acknowledges a pending parent delivery (op 12):
// BeginDelivery then CompleteDelivery, both synchronous. This is I4's
// parent-visible half.
func (h *delegateLifecycleHarness) opDelivery() string {
	h.c.mu.Lock()
	deliveries := 0
	if aggregate := h.c.durable[h.delegateID]; aggregate != nil {
		deliveries = len(aggregate.PendingDeliveries)
	}
	h.c.mu.Unlock()
	if deliveries == 0 {
		return "delivery-none-pending"
	}
	// A pending delivery deferred by a processing receiver is pumped by the
	// root's delivery queue (flushPendingDelegateDeliveries); a fresh head
	// delivery is re-issued by ReplayDeliveries. Try the root's deferred
	// queue first (op 10 may have deferred the finish's delivery when the
	// root was processing), then ReplayDeliveries.
	before := h.acknowledgedDeliveryCount()
	h.root.delegateDeliveryMu.Lock()
	deferred := append([]delegateDeliveryPlan(nil), h.root.pendingDelegateDeliveries...)
	h.root.delegateDeliveryMu.Unlock()
	if len(deferred) != 0 {
		// The root's flush pumps the deferred queue through the production
		// delivery path (BeginDelivery → durable append → CompleteDelivery).
		if err := h.root.flushPendingDelegateDeliveries(); err != nil {
			return "delivery-rejected"
		}
		h.model.delivered += h.acknowledgedDeliveryCount() - before
		if h.acknowledgedDeliveryCount() == before {
			return "delivery-not-acknowledged"
		}
		return "delivery-acknowledged"
	}
	plans := h.c.ReplayDeliveries()
	if len(plans) == 0 {
		return "delivery-none-replayable"
	}
	plan := plans[0]
	// Drive the delivery through the harness's root runtime — the real
	// receiver, with a real transcript — so BeginDelivery, the durable
	// receiver-side attention append, and CompleteDelivery all execute
	// against production code (the fake receiver would bypass the
	// receiver-side durability I4's parent-visible half depends on).
	if _, err := deliverDelegatePacket(plan, h.root); err != nil {
		return "delivery-rejected"
	}
	h.model.delivered += h.acknowledgedDeliveryCount() - before
	if h.acknowledgedDeliveryCount() == before {
		return "delivery-not-acknowledged"
	}
	return "delivery-acknowledged"
}

// currentRunOpen reports whether the delegate's current run is open.
func (h *delegateLifecycleHarness) currentRunOpen() bool {
	h.c.mu.Lock()
	defer h.c.mu.Unlock()
	aggregate := h.c.durable[h.delegateID]
	return aggregate != nil && aggregate.CurrentRunOpen
}

// currentLease returns the current generation's lease from the live binding.
func (h *delegateLifecycleHarness) currentLease() delegateLease {
	h.c.mu.Lock()
	defer h.c.mu.Unlock()
	live := h.c.live[h.delegateID]
	if live == nil || live.binding == nil {
		h.t.Fatal("lifecycle: no live binding for current lease")
	}
	return live.binding.Lease()
}

// executeLifecyclePlans executes mutation plans through the harness's root
// runtime. Deliveries run the full production path (BeginDelivery → durable
// receiver-side attention append → CompleteDelivery) so no claim is
// orphaned; a BeginDelivery without its completion would fence the head
// delivery forever. It returns how many of the delegate's deliveries were
// acknowledged, so the model can mirror the parent-visible effect.
func (h *delegateLifecycleHarness) executeLifecyclePlans(plans delegateMutationPlans) (int, error) {
	before := h.acknowledgedDeliveryCount()
	for _, attention := range plans.attention {
		if err := h.c.executeDelegateAttentionCleanup(attention); err != nil {
			return 0, err
		}
	}
	if len(plans.deliveries) != 0 {
		if err := h.root.executeDelegateMutationPlans(plans); err != nil {
			return 0, err
		}
	}
	after := h.acknowledgedDeliveryCount()
	return after - before, nil
}

// acknowledgedDeliveryCount counts the model's current generation's
// finished deliveries that have a matching DeliveryAcknowledged event (I4's
// durable record). Earlier generations carry their own deliveries; the
// model resets per generation (opStartGeneration).
func (h *delegateLifecycleHarness) acknowledgedDeliveryCount() int {
	events, err := h.c.store.Load()
	if err != nil {
		h.t.Fatalf("lifecycle acknowledged count: load journal: %v", err)
	}
	acknowledged := map[string]bool{}
	for _, event := range events {
		if event.DelegateID == h.delegateID && event.DeliveryAcknowledged != nil {
			acknowledged[event.DeliveryAcknowledged.DeliveryID] = true
		}
	}
	count := 0
	for _, event := range events {
		if event.DelegateID == h.delegateID && event.RunFinished != nil && event.RunFinished.Generation == h.model.generation && event.RunFinished.DeliveryID != "" && acknowledged[event.RunFinished.DeliveryID] {
			count++
		}
	}
	return count
}

// runDelegateLifecycleProgram applies the whole decoded program, checking
// agreement and invariants after every operation, with panic recovery so a
// mid-program failure still reports the trace up to the failing operation.
func runDelegateLifecycleProgram(t *testing.T, program []byte, legacyBinding bool) (trace []string) {
	h := newDelegateLifecycleHarness(t, legacyBinding)
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("lifecycle panic after ops %v: %v", trace, r)
		}
	}()
	for _, op := range decodeDelegateLifecycleProgram(program) {
		name := h.applyLifecycleOp(op)
		trace = append(trace, name)
		h.check(name)
	}
	return trace
}

// lifecycleSeed is one fixed program with the defect class it targets.
type lifecycleSeed struct {
	name    string
	program []byte
	targets string
}

// delegateLifecycleSeedCorpus is the plan's eight fixed sequences plus the drivers
var delegateLifecycleSeedCorpus = []lifecycleSeed{
	{
		// bare-attention-then-queued-work: after a bare attention no-action
		// (op 4), report-requiring work (op 2) must escalate the requirement
		// so the generation cannot finish no-action (I5, #580 class).
		name:    "bare-attention-then-queued-work",
		program: []byte{op1(4), op1(2), op1(11), op1(10)},
		targets: "no-action selection after report work (I5)",
	},
	{
		// stop-before-finish: a stop request (op 9) before the finish means
		// the RunFinished is journaled after the covering stop, so the
		// outcome must be neither completed nor completed_no_action (I3).
		name:    "stop-before-finish",
		program: []byte{op1(9), op1(10)},
		targets: "stop precedence (I3)",
	},
	{
		// attention-no-action finish: bare attention (op 4) then the claim
		// path no-action finish (op 11) must select completed_no_action with
		// no delivery (I4) — the #580 no-action selection class.
		name:    "attention-no-action-finish",
		program: []byte{op1(4), op1(11)},
		targets: "no-action selection (#580, I4)",
	},
	{
		// terminal-communicate finish: a terminal communicate (op 5) makes
		// the completion decision use the existing terminal, and the
		// ordinary finish (op 10) settles reported (I2, I4).
		name:    "terminal-communicate-finish",
		program: []byte{op1(5), op1(6), op1(10)},
		targets: "terminal-seen finish path (I2, I4)",
	},
	{
		// nudge-then-report: the needs-nudge decision (op 7) escalates the
		// requirement, so the subsequent no-action attempt is ineligible and
		// the ordinary finish reports (I5).
		name:    "nudge-then-report",
		program: []byte{op1(7), op1(11), op1(10)},
		targets: "nudge escalation (I5)",
	},
	{
		// nil-evidence steering: on the legacy nil-evidence binding, steering
		// (op 2) is admitted but escalation is a no-op — the run still
		// finishes by the legacy outcome rules (the nil-evidence tolerance
		// class).
		name:    "nil-evidence-steering",
		program: []byte{op1(2), op1(4), op1(10)},
		targets: "nil-evidence escalation tolerance",
	},
	{
		// joined cancel+budget exhaustion: op 8 with the joined error under a
		// racing cancel publishes cancelled (never exhausted, never an
		// exhaustion payload) and keeps the joined error verbatim — the
		// exhaustion-overwrite class.
		name: "joined-cancel-budget-exhaustion",
		// arg 9: class 4 (joined budget+canceled) with the cancel bit set.
		program: []byte{opArg(8, 9)},
		targets: "exhaustion overwrite (joined cancel+budget)",
	},
	{
		// delivery execute+ack: after a reported finish (op 10), the pending
		// delivery is executed and acknowledged exactly once (op 12) (I4).
		name: "delivery-execute-ack",
		// Op 10 with the deferred-receiver bit (arg 3: flavor 0 + deferred)
		// leaves the finish's delivery in the root's deferred queue; op 12
		// then pumps it through the production delivery path
		// (BeginDelivery → durable append → CompleteDelivery), exercising
		// I4's parent-visible half in op 12's own right. The second op-12
		// byte proves no second acknowledgement occurs.
		program: []byte{op1(5), opArg(10, 3), op1(12), op1(12)},
		targets: "delivery uniqueness (I4)",
	},
	{
		// completion-decision branches: op 5 (terminal communicate) then op 7
		// asserts UseExistingTerminal; a fresh generation's op 4 (bare
		// attention) then op 7 asserts FinishNoAction; the fresh-start op 7
		// asserts NeedsNudge. All three completionDecision branches are
		// checked against the model's prediction (B-S2).
		name: "completion-decision-branches",
		program: []byte{
			op1(5), op1(7), op1(10), // terminal-seen → UseExistingTerminal, finish
			op1(1),                  // fresh generation
			op1(4), op1(7), op1(10), // bare attention → FinishNoAction, finish
			op1(1), // fresh generation
			op1(7), // nothing admitted → NeedsNudge
		},
		targets: "completion decision branches (UseExistingTerminal / FinishNoAction / NeedsNudge)",
	},
}

// op1 encodes one byte selecting operation code with arg 0.
func op1(code int) byte {
	return byte(code - 1)
}

// opArg encodes one byte selecting operation code with the given arg.
func opArg(code, arg int) byte {
	return byte((code - 1) + 12*arg)
}

// TestDelegateLifecycleDifferentialSeeds drives every fixed program through the
// real controller under both bindings (the evidence path and the legacy
// nil-evidence tolerance path) and asserts model agreement plus I1-I5 after
// every operation.
func TestDelegateLifecycleDifferentialSeeds(t *testing.T) {
	for _, seed := range delegateLifecycleSeedCorpus {
		for _, binding := range []struct {
			name   string
			legacy bool
		}{
			{"evidence", false},
			{"legacy", true},
		} {
			t.Run(seed.name+"/"+binding.name, func(t *testing.T) {
				runDelegateLifecycleProgram(t, seed.program, binding.legacy)
			})
		}
	}
}

// This file is the differential harness's independent model of a single
// delegate's generation lifecycle. It is intentionally a third, tiny, auditable
// copy of the decision logic — that is what differential testing is (spec:
// docs/superpowers/specs/2026-08-29-delegate-lifecycle-harness-reducer-design.md,
// "Model state"). It never constructs packets: phases, outcomes,
// exhaustion-payload source, and evidence presence only.
//
// The transition rules mirror the production pins the harness exists to guard:
//
//   - classifyRunEnd (agent/subagents.go): settlement mode is terminal when
//     cancelRequested regardless of err; SubagentCancelled additionally
//     requires errors.Is(err, context.Canceled); the exhaustion payload is
//     non-nil exactly when status is Exhausted, and a joined
//     exhaustion+Canceled under cancel publishes Cancelled with the joined
//     error kept verbatim (no exhaustion payload).
//   - escalateCompletionRequirementLocked (delegate_tree_controller.go):
//     nil-evidence legacy bindings make escalation a no-op — with nil evidence,
//     admitted steering does NOT make the run report-required.
//   - The completion decision / no-action eligibility chain
//     (completionDecision, noActionEvidenceEligible): no-action requires
//     attention-only requirement, the recorded attention-no-action outcome,
//     and no terminal seen; with evidence present, report-requiring work
//     escalates the requirement and blocks no-action.
//   - delegatestore's fold (internal/delegatestore/fold.go): the legal phase
//     sequence and stop/finish effects on the durable aggregate.

// delegateLifecycleExhaustionSource is the value-level dimension of the
// exhaustion-overwrite bug: where a terminal outcome's exhaustion payload
// came from.
type delegateLifecycleExhaustionSource uint8

const (
	// delegateLifecycleExhaustionNone: the terminal outcome is not exhausted.
	delegateLifecycleExhaustionNone delegateLifecycleExhaustionSource = iota
	// delegateLifecycleExhaustionFromRunError: the run error itself carried the budget
	// exhaustion (the payload exists and the run error is replaced by it).
	delegateLifecycleExhaustionFromRunError
	// delegateLifecycleExhaustionFromPreparedTerminal: the outcome was normalized from
	// a previously prepared terminal packet (settlement path), not from this
	// run error.
	delegateLifecycleExhaustionFromPreparedTerminal
)

// delegateLifecycleModel is the model state machine for one delegate's current
// generation. All fields are the spec's model state; the model never holds
// pointers into controller state.
type delegateLifecycleModel struct {
	// phase is the durable phase sequence position.
	phase delegatestore.Phase
	// runOpen mirrors Aggregate.CurrentRunOpen.
	runOpen bool
	// stopPending mirrors Aggregate.PendingStopSeq != 0.
	stopPending bool
	// reportRequired is the model of the live binding evidence requirement:
	// true when report-requiring work was admitted (evidence path) or the
	// generation started report-required (owner-input trigger).
	reportRequired bool
	// terminalSeen mirrors evidence.terminalSeen.
	terminalSeen bool
	// attentionNoAction mirrors evidence.outcome ==
	// children.AttentionNoAction.
	attentionNoAction bool
	// delivered counts parent deliveries executed+acknowledged for the
	// current generation (I4).
	delivered int
	// evidencePresent is the binding-kind seed: production start attaches
	// evidence, legacy/manual bindings do not.
	evidencePresent bool
	// generation is the current generation number.
	generation uint64
	// exhaustionSource records where a terminal exhaustion payload came from.
	exhaustionSource delegateLifecycleExhaustionSource
	// exhausted is true when the terminal outcome status is exhausted.
	exhausted bool
	// lastOutcome is the terminal outcome status of the most recent finished
	// generation (empty until one finishes).
	lastOutcome delegatestore.OutcomeStatus
	// lastDisposition is the terminal disposition of the most recent finished
	// generation.
	lastDisposition delegatestore.RunDisposition
	// stopCoveredFinish records whether the most recent RunFinished for the
	// delegate was journaled after a covering stop request (I3).
	stopCoveredFinish bool
	// finishAfterStopSeq is the pending-stop sequence in effect when the most
	// recent RunFinished was journaled (0 = no covering stop).
	finishAfterStopSeq uint64
}

// newDelegateLifecycleModel returns the model state after the binding-kind seed: a
// generation is open with the given evidence presence. Production starts
// (CommitStart) attach evidence with a requirement derived from the trigger;
// legacy/manual bindings have nil evidence.
func newDelegateLifecycleModel(evidencePresent bool, reportRequired bool) delegateLifecycleModel {
	return delegateLifecycleModel{
		phase:           delegatestore.PhaseRunning,
		runOpen:         true,
		reportRequired:  reportRequired,
		evidencePresent: evidencePresent,
		generation:      1,
	}
}

// admitReportRequiringWork models op 2 (user input, follow-up, goal
// continuation, steering bind, hook output). On the evidence path this
// escalates the requirement (escalateCompletionRequirementLocked); with nil
// evidence the escalation is a no-op and the legacy outcome rules apply.
func (m *delegateLifecycleModel) admitReportRequiringWork() {
	if m.evidencePresent {
		m.reportRequired = true
	}
}

// recordAttentionNoAction models op 4 (bare attention response): it records
// the attention no-action outcome only when the requirement is still
// attention-only and no terminal was seen (recordAttentionNoAction).
func (m *delegateLifecycleModel) recordAttentionNoAction() {
	if m.reportRequired || m.terminalSeen {
		return
	}
	m.attentionNoAction = true
}

// recordTerminalSeen models op 5 (terminal communicate): terminalSeen
// latches and clears the no-action outcome eligibility.
func (m *delegateLifecycleModel) recordTerminalSeen() {
	m.terminalSeen = true
}

// completionDecisionPrediction is the model's copy of completionDecision's
// branch order (delegate_tree_steer.go): terminal-seen wins (use the
// existing terminal); then attention-only with the recorded no-action
// outcome selects the packetless no-action finish; otherwise the run needs
// a nudge (a report).
func (m *delegateLifecycleModel) completionDecisionPrediction() children.CompletionDecision {
	if m.terminalSeen {
		return children.UseExistingTerminal
	}
	if !m.reportRequired && m.attentionNoAction {
		return children.FinishNoAction
	}
	return children.NeedsNudge
}

// classifyRunEnd mirrors the production classifier pins for op 8's outcome
// rules. It is a copy of the classifyRunEnd contract restricted to the
// harness's error vocabulary (nil / generic / budget / canceled /
// joined budget+canceled) so the harness can catch an exhaustion-overwrite
// divergence between the model and the real run path.
func (m *delegateLifecycleModel) classifyRunEnd(err error, cancelRequested bool) (status delegatestore.OutcomeStatus, exhaustionFromRunError bool) {
	budgetExhausted := isDelegateLifecycleBudgetExhaustion(err)
	canceled := errors.Is(err, errDelegateLifecycleCanceled)
	switch {
	case cancelRequested && canceled:
		// Cancelled keeps the joined error verbatim — never an exhaustion
		// payload, even when the error also carries a budget component.
		return delegatestore.OutcomeCancelled, false
	case budgetExhausted:
		return delegatestore.OutcomeExhausted, true
	case err != nil:
		return delegatestore.OutcomeFailed, false
	default:
		return delegatestore.OutcomeCompleted, false
	}
}

// isDelegateLifecycleBudgetExhaustion reports whether err carries a budget
// exhaustion component (errors.As over *budgetExhaustionError).
func isDelegateLifecycleBudgetExhaustion(err error) bool {
	var exhausted *budgetExhaustionError
	return errors.As(err, &exhausted)
}

// finish models the terminal effects of a RunFinished event on the durable
// aggregate (fold semantics): the run closes, the phase returns to idle
// (resumable delegates), and the outcome is recorded. stopPendingAtFinish
// is the pending-stop sequence in effect at journal time (I3's event order).
func (m *delegateLifecycleModel) finish(outcome delegatestore.OutcomeStatus, disposition delegatestore.RunDisposition, stopSeqAtFinish uint64) {
	m.runOpen = false
	m.phase = delegatestore.PhaseIdle
	m.lastOutcome = outcome
	m.lastDisposition = disposition
	m.finishAfterStopSeq = stopSeqAtFinish
	m.stopCoveredFinish = stopSeqAtFinish != 0
	m.exhausted = outcome == delegatestore.OutcomeExhausted
	if m.exhausted {
		if m.exhaustionSource == delegateLifecycleExhaustionNone {
			m.exhaustionSource = delegateLifecycleExhaustionFromPreparedTerminal
		}
	} else {
		m.exhaustionSource = delegateLifecycleExhaustionNone
	}
}

// setExhaustionFromRunError records that the terminal exhaustion payload
// came from the run error (the exhaustion-overwrite decision in
// (*subagent).run's finalization: a.err = runEnd.exhaustion).
func (m *delegateLifecycleModel) setExhaustionFromRunError() {
	m.exhaustionSource = delegateLifecycleExhaustionFromRunError
}

// finishOutcomeFromRun is the model's independent copy of the finish-path
// outcome selection (delegateFinishFromRun's branch order): a nil run
// error with a communicated report completes; otherwise a budget-exhaustion
// component wins (BEFORE the canceled test, so a joined budget+Canceled error
// finishes exhausted); otherwise context.Canceled cancels; otherwise the run
// failed. This is the value-level copy the exhaustion-overwrite bug lived in:
// the branch order here and the payload-presence decision in classifyRunEnd
// must not split under a joined error.
func (m *delegateLifecycleModel) finishOutcomeFromRun(err error, communicated bool) delegatestore.OutcomeStatus {
	if err == nil && communicated {
		return delegatestore.OutcomeCompleted
	}
	if isDelegateLifecycleBudgetExhaustion(err) {
		return delegatestore.OutcomeExhausted
	}
	if errors.Is(err, errDelegateLifecycleCanceled) {
		return delegatestore.OutcomeCancelled
	}
	return delegatestore.OutcomeFailed
}

// settlementModeForRun is the model's independent copy of
// delegateSettlementModeForRun (classifyRunEnd's mode projection): terminal
// iff cancelRequested, budget-exhausted, or any error outside the ordinary
// set; budget exhaustion is tested before the ordinary sentinels.
func (m *delegateLifecycleModel) settlementModeForRun(err error, cancelRequested bool) delegateSettlementMode {
	if !cancelRequested {
		ordinary := !isDelegateLifecycleBudgetExhaustion(err) && (err == nil ||
			errors.Is(err, errBareTextWithoutResultTool) || errors.Is(err, errEmptyResponseExhausted))
		if ordinary {
			return delegateSettlementOrdinary
		}
	}
	return delegateSettlementTerminal
}

// requestStop models op 9 (stop request before finalization): the pending
// stop latches and the phase moves to stopping for an open run.
func (m *delegateLifecycleModel) requestStop() {
	if !m.runOpen {
		return
	}
	m.stopPending = true
	if m.phase != delegatestore.PhaseClosed {
		m.phase = delegatestore.PhaseStopping
	}
}

// completeStop models the stop completion (SubtreeStopCompleted): pending
// stop clears and the phase returns to idle for resumable delegates.
func (m *delegateLifecycleModel) completeStop() {
	m.stopPending = false
	if m.phase == delegatestore.PhaseStopping {
		m.phase = delegatestore.PhaseIdle
	}
}

// noActionEligible mirrors the full production eligibility chain in
// prepareNoAction: the packetless no-action finish is reachable only with
// the aggregate still in the running phase (a pending stop request moves the
// aggregate to stopping, which refuses the finish), evidence present,
// attention-only requirement, the recorded no-action outcome, no terminal
// seen, and a retained fallback.
func (m *delegateLifecycleModel) noActionEligible(fallbackRetained bool) bool {
	return m.phase == delegatestore.PhaseRunning && m.evidencePresent && !m.reportRequired &&
		m.attentionNoAction && !m.terminalSeen && fallbackRetained
}

// legalPhaseTransition reports whether from → to is a path in the model's
// transition table (I2). The table mirrors delegatestore's fold: idle →
// running (run started), running → settling (terminal prepared), running |
// settling | stopping → idle or closed (run finished, resumable or not), any
// open phase → stopping (stop request), stopping → stopping (repeated stop),
// stopping → idle or closed (stop completed), idle → closed (resumability
// closed), and closed is terminal.
func legalDelegateLifecyclePhaseTransition(from, to delegatestore.Phase) bool {
	switch from {
	case delegatestore.PhaseIdle:
		// A stop request sets Stopping for every phase except Closed
		// (applySubtreeStopRequested), so idle → stopping is legal too.
		return to == delegatestore.PhaseRunning || to == delegatestore.PhaseClosed || to == delegatestore.PhaseStopping
	case delegatestore.PhaseRunning:
		return to == delegatestore.PhaseSettling || to == delegatestore.PhaseStopping ||
			to == delegatestore.PhaseIdle || to == delegatestore.PhaseClosed
	case delegatestore.PhaseSettling:
		return to == delegatestore.PhaseIdle || to == delegatestore.PhaseStopping ||
			to == delegatestore.PhaseClosed
	case delegatestore.PhaseStopping:
		return to == delegatestore.PhaseIdle || to == delegatestore.PhaseClosed ||
			to == delegatestore.PhaseStopping
	case delegatestore.PhaseClosed:
		return false
	default:
		return false
	}
}

// delegateLifecycleObservation is one observation of the real controller/runtime
// state, taken by the runner after each operation. The agreement checker
// compares it against the model.
type delegateLifecycleObservation struct {
	phase           delegatestore.Phase
	runOpen         bool
	stopPending     bool
	generation      uint64
	lastOutcome     delegatestore.OutcomeStatus
	lastDisposition delegatestore.RunDisposition
	// reportRequired and terminalSeen are read from the live binding evidence
	// when present; with nil evidence they are meaningless (legacy path).
	evidencePresent   bool
	reportRequired    bool
	terminalSeen      bool
	attentionNoAction bool
	// exhaustionBudgetPresent is true when the terminal outcome carries
	// exhaustion metadata (status exhausted implies payload present).
	exhausted bool
	// deliveries is the count of executed+acknowledged parent deliveries for
	// the current generation (I4).
	deliveries int
}

// agreeWithModel is the per-op agreement checker: the observation of the real
// controller must match the model's state. opName names the operation for
// failure messages. Legacy (nil-evidence) observations skip the
// evidence-dependent fields because production does not track them there.
func (m *delegateLifecycleModel) agreeWithModel(opName string, obs delegateLifecycleObservation) error {
	if obs.phase != m.phase {
		return &delegateLifecycleAgreementError{
			op:     opName,
			field:  "phase",
			model:  string(m.phase),
			actual: string(obs.phase),
		}
	}
	if obs.runOpen != m.runOpen {
		return &delegateLifecycleAgreementError{
			op:     opName,
			field:  "runOpen",
			model:  m.runOpen,
			actual: obs.runOpen,
		}
	}
	if obs.stopPending != m.stopPending {
		return &delegateLifecycleAgreementError{
			op:     opName,
			field:  "stopPending",
			model:  m.stopPending,
			actual: obs.stopPending,
		}
	}
	if obs.generation != m.generation {
		return &delegateLifecycleAgreementError{
			op:     opName,
			field:  "generation",
			model:  m.generation,
			actual: obs.generation,
		}
	}
	if m.evidencePresent && obs.evidencePresent {
		if obs.reportRequired != m.reportRequired {
			return &delegateLifecycleAgreementError{
				op:     opName,
				field:  "reportRequired",
				model:  m.reportRequired,
				actual: obs.reportRequired,
			}
		}
		if obs.terminalSeen != m.terminalSeen {
			return &delegateLifecycleAgreementError{
				op:     opName,
				field:  "terminalSeen",
				model:  m.terminalSeen,
				actual: obs.terminalSeen,
			}
		}
		if obs.attentionNoAction != m.attentionNoAction {
			return &delegateLifecycleAgreementError{
				op:     opName,
				field:  "attentionNoAction",
				model:  m.attentionNoAction,
				actual: obs.attentionNoAction,
			}
		}
	}
	if !m.runOpen {
		if obs.lastOutcome != m.lastOutcome {
			return &delegateLifecycleAgreementError{
				op:     opName,
				field:  "lastOutcome",
				model:  string(m.lastOutcome),
				actual: string(obs.lastOutcome),
			}
		}
		if obs.lastDisposition != m.lastDisposition {
			return &delegateLifecycleAgreementError{
				op:     opName,
				field:  "lastDisposition",
				model:  string(m.lastDisposition),
				actual: string(obs.lastDisposition),
			}
		}
		if obs.exhausted != m.exhausted {
			return &delegateLifecycleAgreementError{
				op:     opName,
				field:  "exhausted",
				model:  m.exhausted,
				actual: obs.exhausted,
			}
		}
		// A-M1: whenever the terminal outcome is exhausted, the payload
		// source must be asserted — run-error when the run error carried the
		// budget (the a.err overwrite), prepared-terminal when the outcome
		// was normalized from the prepared terminal packet. A tracked-but-
		// unasserted source is exactly the exhaustion-overwrite blind spot.
		if m.exhausted {
			if m.exhaustionSource != delegateLifecycleExhaustionFromRunError && m.exhaustionSource != delegateLifecycleExhaustionFromPreparedTerminal {
				return &delegateLifecycleAgreementError{
					op:     opName,
					field:  "exhaustionSource",
					model:  fmt.Sprintf("exhausted with source %v", m.exhaustionSource),
					actual: "none",
				}
			}
		} else if m.exhaustionSource != delegateLifecycleExhaustionNone {
			return &delegateLifecycleAgreementError{
				op:     opName,
				field:  "exhaustionSource",
				model:  fmt.Sprintf("not exhausted but source %v", m.exhaustionSource),
				actual: "none",
			}
		}
	}
	if obs.deliveries != m.delivered {
		return &delegateLifecycleAgreementError{
			op:     opName,
			field:  "delivered",
			model:  m.delivered,
			actual: obs.deliveries,
		}
	}
	return nil
}

// delegateLifecycleAgreementError is a differential failure: the model and the real
// controller disagree after an operation.
type delegateLifecycleAgreementError struct {
	op     string
	field  string
	model  any
	actual any
}

func (e *delegateLifecycleAgreementError) Error() string {
	return "lifecycle differential: " + e.op + ": " + e.field + ": model=" + formatDelegateLifecycleValue(e.model) + " actual=" + formatDelegateLifecycleValue(e.actual)
}

func formatDelegateLifecycleValue(v any) string {
	switch value := v.(type) {
	case string:
		return value
	case bool:
		if value {
			return "true"
		}
		return "false"
	case uint64:
		return strconv.FormatUint(value, 10)
	case int:
		return strconv.Itoa(value)
	default:
		return "?"
	}
}

// A delegate's child config is built twice: from the live parent when the
// delegate is created, and from the frozen descriptor plus the live parent when
// a cold restore rebuilds it. Every data field of the restored child's
// SessionConfig must equal the fresh child's, except the ones listed here.
// Funcs, channels and pointers to non-scalars are live wiring: only their
// presence is compared.
var freshVersusRestoredChildConfigExemptions = []string{
	// A restore announces itself to plugins as a resume; a fresh child does not.
	"cfg.SessionStartKind",
	// Only the child-ID input for NewSession; the restored child's ID comes
	// from its saved metadata instead.
	"cfg.spawn.sessionID",
}

// Pins that a cold-restored delegate runs with the same configuration it had
// when it was created, for every data field of SessionConfig and spawnConfig.
// A field the fresh path inherits from the parent but the restore path forgets
// shows up here as a difference.
func TestRestoredDelegateChildConfigMatchesFreshChild(t *testing.T) {
	t.Parallel()
	for _, shareTasks := range []bool{false, true} {
		t.Run(fmt.Sprintf("shareTasks=%v", shareTasks), func(t *testing.T) {
			t.Parallel()
			workspace := t.TempDir()
			stateDir := realTempDirForTest(t)
			agentsDoc := filepath.Join(t.TempDir(), "AGENTS.md")
			if err := os.WriteFile(agentsDoc, []byte("personal doc"), 0o644); err != nil {
				t.Fatal(err)
			}
			memoryRoot := t.TempDir()
			project := identifier.Project{ID: "proj-differential", CanonicalPath: workspace}
			adapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("child done") })
			client := llm.NewClient()
			client.Register(adapter)
			profile := withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2"))
			testOnly := testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, sandboxProber: bwrapCapableProber(workspace)}
			root, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(workspace), SessionConfig{
				StateDir:                stateDir,
				MaxSubagentDepth:        2,
				ForceRealIO:             true,
				MemoryStateRoot:         memoryRoot,
				MemoryProjectID:         "memory-project-differential",
				Project:                 project,
				AgentsDocPath:           agentsDoc,
				TurnEndsProcess:         true,
				ShareTasksWithChildren:  shareTasks,
				MaxToolRoundsPerInput:   7,
				UserInstructionOverride: "override",
				SystemPromptAppend:      []string{"append"},
				ModelFallbacks:          []string{"openai/gpt-5.2"},
				EnableLoopDetection:     new(true),
				SandboxNet:              new(true),
				testOnly:                testOnly,
			})
			if err != nil {
				t.Fatalf("NewSession: %v", err)
			}
			created := root.createDelegate(context.Background(), delegateArgs{
				Task:                "differential",
				DelegationAllowance: new(0),
				ResultSchema:        map[string]any{"type": "object", "properties": map[string]any{"answer": map[string]any{"type": "string"}}},
			})
			if created.Err != nil {
				t.Fatalf("createDelegate: %v", created.Err)
			}
			adapter.waitFirstRequest(t)
			children := root.subagents.sessions()
			if len(children) != 1 {
				t.Fatalf("tracked children = %d, want 1", len(children))
			}
			children[0].mu.Lock()
			freshCfg := children[0].cfg
			children[0].mu.Unlock()
			meta := root.Meta()
			if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
				t.Fatal(err)
			}
			root.Close()

			restoredRoot, err := RestoreSessionFromMetaWithConfig(client, profile, execenv.NewLocalExecutionEnvironment(workspace), meta, RestoreSessionConfig{
				StateDir:        stateDir,
				ForceRealIO:     true,
				MemoryStateRoot: memoryRoot,
				Project:         project,
				AgentsDocPath:   agentsDoc,
				TurnEndsProcess: true,
				testOnly:        testOnly,
			})
			if err != nil {
				t.Fatalf("restore root: %v", err)
			}
			t.Cleanup(restoredRoot.Close)
			restored := restoreFixtureDelegate(t, restoredRoot, created.DelegateID)
			restored.sess.mu.Lock()
			restoredCfg := restored.sess.cfg
			restored.sess.mu.Unlock()

			var diffs []string
			diffConfigData(reflect.ValueOf(freshCfg), reflect.ValueOf(restoredCfg), "cfg", &diffs)
			diffs = slices.DeleteFunc(diffs, func(path string) bool {
				return slices.Contains(freshVersusRestoredChildConfigExemptions, path)
			})
			slices.Sort(diffs)
			if len(diffs) != 0 {
				t.Fatalf("restored child config differs from the fresh child's at:\n%v", diffs)
			}
			// The tree's drive counter is shared by identity, not copied: the
			// budget only holds if the restored child draws on its root's counter.
			if restoredCfg.spawn.driveCounter != restoredRoot.driveCounter {
				t.Fatal("restored child does not share its root's drive counter")
			}
		})
	}
}

// diffConfigData appends the path of every data field that differs between a
// and b. Live wiring (funcs, channels, non-scalar pointers) is skipped.
func diffConfigData(a, b reflect.Value, path string, out *[]string) {
	switch a.Kind() {
	case reflect.Func, reflect.Chan, reflect.UnsafePointer:
		return
	case reflect.Pointer:
		// A pointer to a scalar is optional configuration; any other pointer is
		// live wiring and only its presence is compared.
		if a.IsNil() != b.IsNil() {
			*out = append(*out, path)
		} else if !a.IsNil() && a.Elem().Kind() <= reflect.Float64 {
			diffConfigData(a.Elem(), b.Elem(), path, out)
		}
	case reflect.Interface:
		// An interface holds either wiring (which recursion skips) or data such
		// as a decoded JSON schema, whose contents are compared.
		if a.IsNil() != b.IsNil() || (!a.IsNil() && a.Elem().Type() != b.Elem().Type()) {
			*out = append(*out, path)
		} else if !a.IsNil() {
			diffConfigData(a.Elem(), b.Elem(), path, out)
		}
	case reflect.Struct:
		for i := 0; i < a.NumField(); i++ {
			diffConfigData(a.Field(i), b.Field(i), path+"."+a.Type().Field(i).Name, out)
		}
	case reflect.Slice, reflect.Array:
		if a.Len() != b.Len() {
			*out = append(*out, path)
			return
		}
		for i := 0; i < a.Len(); i++ {
			diffConfigData(a.Index(i), b.Index(i), fmt.Sprintf("%s[%d]", path, i), out)
		}
	case reflect.Map:
		if a.Len() != b.Len() {
			*out = append(*out, path)
			return
		}
		for _, k := range a.MapKeys() {
			bv := b.MapIndex(k)
			if !bv.IsValid() {
				*out = append(*out, fmt.Sprintf("%s[%v]", path, k))
				continue
			}
			diffConfigData(a.MapIndex(k), bv, fmt.Sprintf("%s[%v]", path, k), out)
		}
	default:
		if fmt.Sprint(a) != fmt.Sprint(b) {
			*out = append(*out, path)
		}
	}
}

// TestColdResumeRestoresAReachabilityExcludedToolOnTheChild pins that a cold
// restore judges the child against the ceiling it was BUILT with.
//
// restoreIdle hands the child only the frozen ceiling; the child's NewSession
// widens it back with effectiveChildToolCeiling from its own registrations. A
// restore that then validated those registrations against the bare frozen list
// would discard exactly the names that widening restored, so the construction
// path would re-admit a reachability-excluded name and the cold path would throw
// it away again.
//
// The fixture uses "list_dir": a normal session tool that the frozen ceiling
// excludes for reachability only, so a child honoring the bare frozen list cannot
// hold it.
func TestColdResumeRestoresAReachabilityExcludedToolOnTheChild(t *testing.T) {
	t.Parallel()

	const (
		recovered  = "list_dir"   // reachability-excluded at creation, registrable now
		roleDenied = "job_status" // never in the ceiling and never registered
		ordinary   = "read_file"  // allowed and registered
	)

	restore := func(t *testing.T, reachabilityExcluded []string) (*subagent, error) {
		t.Helper()
		fixture := newColdDelegateFixtureConfigured(t, "", func(descriptor *delegatestore.Descriptor) {
			descriptor.ToolNameCeiling = []string{"communicate", ordinary}
			descriptor.CeilingReachabilityExcluded = reachabilityExcluded
		})
		root, err := restoreDelegateResourceBootstrapSessionWithTestConfig(
			fixture.client,
			fixture.profile,
			fixture.workspace,
			fixture.meta,
			fixture.stateDir,
			testConfig{},
		)
		if err != nil {
			t.Fatalf("restore root: %v", err)
		}
		t.Cleanup(root.Close)
		reservation, err := root.delegateController.ReserveStart(rootDelegateActor(root.id), fixture.delegateID)
		if err != nil {
			t.Fatalf("ReserveStart: %v", err)
		}
		started, err := root.delegateController.CommitStart(reservation)
		if err != nil {
			t.Fatalf("CommitStart: %v", err)
		}
		settleRestartBeforeClose(t, root, started.lease)
		sub, restored, restoreErr := (delegateRuntime{owner: root}).restoreIdle(started)
		if restored && sub != nil {
			t.Cleanup(func() { sub.sess.discardRestoredCandidate() })
		}
		return sub, restoreErr
	}

	// The defect itself: the frozen ceiling excluded the name only for
	// reachability, and the child registers it now. Without the fix, restoreIdle
	// rejects the restored candidate with "exceeds the committed ceiling".
	t.Run("a reachability-excluded name survives the cold restore", func(t *testing.T) {
		sub, err := restore(t, []string{recovered})
		if err != nil {
			t.Fatalf("cold restore rejected a name the child registers and the ceiling only excluded for reachability: %v", err)
		}
		if sub == nil {
			t.Fatal("cold restore admitted no subagent session")
		}
		// Both surfaces the child is judged on: its own registry, and the
		// model-facing cache the Restrict call rebuilds.
		if sub.sess.reg.Get(recovered) == nil {
			t.Errorf("the child's registry lost %q, which it registers and the ceiling only excluded for reachability", recovered)
		}
		if names := sub.sess.reg.RegisteredNames(); !names[recovered] {
			t.Errorf("the child's registered names omit %q: %v", recovered, names)
		}
		if sub.sess.reg.Get(ordinary) == nil {
			t.Errorf("the cold restore dropped an ordinary tool: %v", sub.sess.reg.RegisteredNames())
		}
	})

	// The other direction, and the reason the fix is not a general loosening.
	//
	// The exclusion set production records is diff(role ceiling, kept), so a name
	// the role never allowed cannot appear in it — that is what makes "the child
	// registers it" a sound test for re-admission. What must still hold is the
	// consequence: a name outside the role ceiling stays out of the restored
	// child even though every session registers it as a core tool.
	t.Run("a role-forbidden name stays out of the restored child", func(t *testing.T) {
		sub, err := restore(t, []string{recovered})
		if err != nil {
			t.Fatalf("cold restore: %v", err)
		}
		if sub == nil {
			t.Fatal("cold restore admitted no subagent session")
		}
		if names := sub.sess.reg.RegisteredNames(); names[roleDenied] {
			t.Errorf("a name outside the role's ceiling survived the restore: %v", names)
		}
	})

	// A descriptor written before the field existed carries nothing, and the
	// frozen ceiling must stay exactly what it was.
	t.Run("an empty exclusion list leaves the frozen ceiling unchanged", func(t *testing.T) {
		sub, err := restore(t, nil)
		if err != nil {
			t.Fatalf("cold restore: %v", err)
		}
		if sub == nil {
			t.Fatal("cold restore admitted no subagent session")
		}
		if sub.sess.reg.Get(recovered) != nil {
			t.Errorf("a descriptor with no reachability exclusions somehow re-admitted %q", recovered)
		}
	})
}

// settleRestartBeforeClose ends a committed restart that the test never runs.
// Nothing else finishes its generation, so closing root would wait for it until
// the stop's whole share of the close budget is spent. Call it after
// registering root's Close: cleanups run last registered first.
func settleRestartBeforeClose(t *testing.T, root *Session, lease delegateLease) {
	t.Helper()
	t.Cleanup(func() {
		if _, err := root.delegateController.FailCommittedRestart(lease, delegatePermanentStartFailure(context.Canceled, "test_cleanup")); err != nil {
			t.Errorf("settle the committed restart: %v", err)
		}
	})
}

// TestLiveConstructionHandsReachabilityExclusionsToTheChild pins that the
// frozen ceiling and the reachability half travel SEPARATELY out of live
// construction, exactly as they do out of cold restore.
//
// The ceiling records two different facts and only one of them can expire. A
// role denial is authorization and never expires. A reachability exclusion is a
// fact about the workspace the ceiling was computed in, and it stops holding as
// soon as a server it named becomes discoverable. The authority on "the child
// can register this now" is the CHILD's registry, so NewSession widens the
// ceiling with effectiveChildToolCeiling against its own registrations.
//
// Live construction used to answer that question from the PARENT's registry and
// fold the answer into the ceiling it handed over. The parent can hold a tool
// the child cannot construct, so a name would enter the child's ceiling on the
// parent's evidence; the child then could not register it, and the ceiling
// promised a capability that does not exist. This replaces the earlier
// assertion that the handed-over ceiling already carried the re-admitted name:
// the name still becomes callable, but only once the child's own registry says
// it can be.
func TestLiveConstructionHandsReachabilityExclusionsToTheChild(t *testing.T) {
	// Not parallel: hermeticInfraEnv calls t.Setenv.
	hermeticInfraEnv(t)

	const (
		recovered  = "svc__echo"  // CLI-only at creation, registered by the child now
		roleDenied = "job_status" // outside this role's allowance and never registered
		ordinary   = "read_file"  // allowed and registered
	)
	root := realTempDirForTest(t)
	s := &Session{env: execenv.NewLocalExecutionEnvironment(root)}
	s.mcp.SetManagerOnlyTools(nil)
	s.reg = tool.NewRegistry()
	// The PARENT has the tool that was unreachable at creation, which is what its
	// own project or global layer gaining the server produces. Registration here
	// must not be what admits the name into the child's ceiling.
	for _, name := range []string{recovered, ordinary} {
		if err := s.reg.Register(regTool(llm.ToolDefinition{Name: name, Description: "fixture"})); err != nil {
			t.Fatalf("register %q: %v", name, err)
		}
	}

	frozen := &delegatestore.Descriptor{
		ToolNameCeiling:             []string{ordinary},
		CeilingReachabilityExcluded: []string{recovered},
	}
	childConfig := &SessionConfig{}
	agent := &plugin.Agent{Name: "default"}

	if _, _, _, err := s.applyChildToolPolicy(childConfig, agent, frozen, false, nil); err != nil {
		t.Fatalf("applyChildToolPolicy: %v", err)
	}
	got := childConfig.spawn.toolNameCeiling

	if slices.Contains(got, recovered) {
		t.Errorf("%q was re-admitted into the handed-over ceiling from the PARENT's registry: %v", recovered, got)
	}
	if !slices.Equal(got, frozen.ToolNameCeiling) {
		t.Errorf("handed-over ceiling = %v, want the frozen list %v unchanged", got, frozen.ToolNameCeiling)
	}
	if !slices.Equal(childConfig.spawn.ceilingReachabilityExcluded, frozen.CeilingReachabilityExcluded) {
		t.Errorf("handed-over reachability exclusions = %v, want %v", childConfig.spawn.ceilingReachabilityExcluded, frozen.CeilingReachabilityExcluded)
	}
	if slices.Contains(got, roleDenied) {
		t.Errorf("%q was never in this role's ceiling, so construction must not admit it: %v", roleDenied, got)
	}

	// The name becomes callable exactly where it should: when the CHILD's own
	// registry registers it. This is the same function NewSession and the
	// post-restore check both call.
	effective := effectiveChildToolCeiling(childConfig.spawn.toolNameCeiling, childConfig.spawn.ceilingReachabilityExcluded, s.reg)
	if !slices.Contains(effective, recovered) {
		t.Errorf("%q is registered by the child and excluded only for reachability, so the effective ceiling must carry it: %v", recovered, effective)
	}
	if slices.Contains(effective, roleDenied) {
		t.Errorf("%q is outside the role ceiling and in no registry, so no ceiling may carry it: %v", roleDenied, effective)
	}
}

// TestRestoreDelegateWithoutCarrierKeepsRootAllowance is #4442's own
// measurement: RestoreSessionFromMetaWithConfig derives the delegation
// allowance from the spawn carrier alone, and cfg.spawn is never persisted
// (json:"-"), so a session whose persisted meta says IsSubagent with an empty
// restore carrier takes the ROOT branch — the root delegation allowance
// (MaxSubagentDepth) and the `delegate` tool — while isSubagentSession()
// reports a subagent.
//
// That contradiction is what the CLI refuses instead of restoring: a bare
// `serve --resume <delegate-id>` (and `run --resume`) now fails at the entry
// (cmd/evener/resume_guard.go), so this library state is unreachable from the
// resume operations. This test pins the library behavior the entry guard keeps
// users out of; it is deliberately NOT an assertion that the state is desired.
func TestRestoreDelegateWithoutCarrierKeepsRootAllowance(t *testing.T) {
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	meta := schema.SessionMeta{
		ID: "02wMz5Txv1C3Hut0M8GCeB", ProfileID: "openai", Model: "gpt-5.2",
		IsSubagent: true,
		Config:     (SessionConfig{MaxSubagentDepth: 1}).toSnapshot(),
	}
	restored, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta, RestoreSessionConfig{})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer restored.Close()

	if restored.cfg.spawn.parentSessionID != "" {
		t.Fatalf("test setup: spawn carrier %q, want the bare-resume shape", restored.cfg.spawn.parentSessionID)
	}
	if restored.delegationAllowance != 1 {
		t.Fatalf("delegationAllowance = %d, want the root MaxSubagentDepth 1", restored.delegationAllowance)
	}
	if restored.reg.Get("delegate") == nil {
		t.Fatal("delegate tool not registered: the empty carrier took the root branch")
	}
	if !restored.isSubagentSession() {
		t.Fatal("isSubagentSession() = false, want true from the persisted IsSubagent flag")
	}
}

func TestRetainedDelegateReservesSessionUntilOwnerReleases(t *testing.T) {
	t.Parallel()
	root, client, _ := newDelegateResourceBootstrapSession(t)
	logger, err := llm.NewSessionAPILogger(root.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logger.Close() })
	root.cfg.AcquireSessionOwnership = logger.ReserveSession
	adapter := newTask6FrozenDescriptorAdapter()
	client.Register(adapter)
	t.Cleanup(adapter.releaseRun)
	result := root.createDelegate(context.Background(), delegateArgs{Task: "finish the assigned work", DelegationAllowance: new(0)})
	if result.Err != nil {
		t.Fatal(result.Err)
	}
	testwait.Receive(t, "the child to reach the provider", adapter.entered)
	child := root.subagents.get(result.ChildSessionID)
	child.mu.Lock()
	done := child.done
	child.mu.Unlock()
	contender, err := llm.NewSessionAPILogger(root.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = contender.Close() })
	if err := contender.ReserveSession(result.ChildSessionID); !errors.Is(err, llm.ErrAPILogTargetLocked) {
		t.Fatalf("running child ownership = %v", err)
	}
	adapter.releaseRun()
	drainDone := make(chan struct{})
	defer close(drainDone)
	go func() {
		for {
			select {
			case <-adapter.entered:
			case <-drainDone:
				return
			}
		}
	}()
	testwait.Receive(t, "the child to complete", done)
	if err := contender.ReserveSession(result.ChildSessionID); !errors.Is(err, llm.ErrAPILogTargetLocked) {
		t.Fatalf("retained child ownership = %v", err)
	}
	root.Close()
	if err := logger.Close(); err != nil {
		t.Fatal(err)
	}
	if err := contender.ReserveSession(result.ChildSessionID); err != nil {
		t.Fatalf("released child ownership = %v", err)
	}
}

func TestCovResolveStableSharedTaskStore(t *testing.T) {
	t.Parallel()
	// nil session — error.
	_, err := (*Session)(nil).resolveStableSharedTaskStore("owner_1")
	if err == nil {
		t.Fatal("nil session should return error")
	}

	// nil controller — error.
	s := &Session{}
	_, err = s.resolveStableSharedTaskStore("owner_1")
	if err == nil {
		t.Fatal("nil controller should return error")
	}

	// Empty ownerSessionID — error.
	s.delegateController = &delegateTreeController{}
	_, err = s.resolveStableSharedTaskStore("")
	if err == nil {
		t.Fatal("empty owner should return error")
	}
	_, err = s.resolveStableSharedTaskStore("  ")
	if err == nil {
		t.Fatal("whitespace owner should return error")
	}

	// Controller with no matching owner — error.
	_, err = s.resolveStableSharedTaskStore("owner_nonexistent")
	if err == nil || !strings.Contains(err.Error(), "not resident") {
		t.Fatalf("non-existent owner: %v", err)
	}
}
