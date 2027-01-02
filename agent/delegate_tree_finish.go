package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/retirement"
	"primeradiant.com/evener/agent/internal/supervision/children"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
)

const delegateFinishReasonLimit = delegatetree.FinishReasonLimit

func cutFinishText(text string) string     { return delegatetree.CutFinishText(text) }
func boundedFinishText(text string) string { return delegatetree.BoundedFinishText(text) }

type delegateSupervisionBoundary = delegatetree.SupervisionBoundary

const (
	delegateSupervisionProceed  = delegatetree.SupervisionProceed
	delegateSupervisionContinue = delegatetree.SupervisionContinue
	delegateSupervisionSuppress = delegatetree.SupervisionSuppress
)

type delegateSettlementMode = delegatetree.SettlementMode

const (
	delegateSettlementOrdinary = delegatetree.SettlementOrdinary
	delegateSettlementTerminal = delegatetree.SettlementTerminal
)

type finishStalePolicy = delegatetree.FinishStalePolicy

const (
	finishStaleSuppress = delegatetree.FinishStaleSuppress
	finishStaleSwallow  = delegatetree.FinishStaleSwallow
)

type finishLatchShape = delegatetree.FinishLatchShape

const (
	finishLatchTriple       = delegatetree.FinishLatchTriple
	finishLatchRecoveryOnly = delegatetree.FinishLatchRecoveryOnly
	finishLatchNone         = delegatetree.FinishLatchNone
)

type settledFinishDecision struct {
	meta        delegateFinish
	prepared    delegateFinish
	outcome     delegatestore.OutcomeStatus
	disposition delegatestore.RunDisposition
	reason      string
}

func (f delegateFinish) toCore() delegatetree.Finish {
	return delegatetree.Finish{
		Outcome:             f.outcome,
		Disposition:         f.disposition,
		Reason:              f.reason,
		ErrorText:           f.errorText,
		Packet:              f.packet,
		EndedAt:             f.endedAt,
		ExhaustionBudget:    f.exhaustionBudget,
		ExhaustionLimit:     f.exhaustionLimit,
		ExhaustionResumable: f.exhaustionResumable,
		HoldAttentionID:     f.holdAttentionID,
	}
}

func delegateFinishFromCore(f delegatetree.Finish) delegateFinish {
	return delegateFinish{
		outcome:             f.Outcome,
		disposition:         f.Disposition,
		reason:              f.Reason,
		errorText:           f.ErrorText,
		packet:              f.Packet,
		endedAt:             f.EndedAt,
		exhaustionBudget:    f.ExhaustionBudget,
		exhaustionLimit:     f.ExhaustionLimit,
		exhaustionResumable: f.ExhaustionResumable,
		holdAttentionID:     f.HoldAttentionID,
	}
}

func delegateLeaseToCore(l delegateLease) delegatetree.Lease {
	return delegatetree.Lease{DelegateID: l.delegateID, Generation: l.generation}
}

type finishIntent struct {
	lease              delegateLease
	finish             delegateFinish
	cause              delegateCause
	authorizedNoAction bool
	stalePolicy        finishStalePolicy
	latch              finishLatchShape
}

func (intent finishIntent) resolveStalePolicy(err error) error {
	return delegatetree.ResolveStalePolicy(intent.stalePolicy, err)
}

type finishDecision struct {
	err               error
	events            []delegatestore.Event
	closure           bool
	lease             delegateLease
	latchLive         *delegateLiveState
	latch             finishLatchShape
	releaseClaim      *delegateSettlementClaim
	releaseGeneration bool
	deliveryID        string
	cause             delegateCause
	bumpEvidence      bool
	captureSnapshot   bool
	recorded          bool
	completion        children.CompletionDecision
}

type delegateCause struct {
	sessionID string
	lineage   *provenance.Causal
}

func (c *delegateTreeController) executeFinishDecisionLocked(decision finishDecision) (delegateMutationPlans, context.CancelFunc, error) {
	if decision.err != nil || decision.events == nil {
		return delegateMutationPlans{}, nil, decision.err
	}
	var appendErr error
	var closurePlan delegateUpdatePlan
	if decision.closure {
		closurePlan, appendErr = c.appendResumabilityClosureLocked(decision.lease.delegateID, decision.events...)
	} else {
		_, appendErr = c.appendLocked(decision.events...)
	}
	if appendErr != nil {
		if live := c.latchTargetLocked(decision); live != nil {
			switch decision.latch {
			case finishLatchRecoveryOnly:
				live.recoveryRequired = true
			case finishLatchNone:
			default:
				live.recoveryRequired = true
				live.finalizationRecoveryRequired = true
				live.recoveryRunnerPending = true
			}
		}
		return delegateMutationPlans{}, nil, appendErr
	}
	plans := delegateMutationPlans{}
	var cancel context.CancelFunc
	if decision.releaseClaim != nil {
		c.releaseSettlementClaimLocked(decision.releaseClaim.token)
	}
	if decision.releaseGeneration {
		plans, cancel = c.generationFinishedPlansLocked(decision.lease, decision.deliveryID)
		if decision.closure {
			plans.updates[0] = closurePlan
		}
		c.registerDeliveryCauseLocked(decision.lease, decision.deliveryID, decision.cause)
	}
	if decision.bumpEvidence {
		c.evidenceVersion++
	}
	if decision.captureSnapshot {
		plans.updates = append(plans.updates, c.capturedPlanLocked(decision.lease.delegateID))
	}
	return plans, cancel, nil
}

func (c *delegateTreeController) latchTargetLocked(decision finishDecision) *delegateLiveState {
	if decision.latchLive != nil {
		return decision.latchLive
	}
	if live := c.live[decision.lease.delegateID]; live != nil && live.binding != nil && live.binding.Lease() == decision.lease {
		return live
	}
	return nil
}

func (c *delegateTreeController) registerDeliveryCauseLocked(lease delegateLease, deliveryID string, cause delegateCause) {
	if deliveryID == "" || cause.lineage == nil || !c.deliveryPendingLocked(lease.delegateID, deliveryID) {
		return
	}
	c.rememberDeliveryCause(deliveryID, cause)
}

func (c *delegateTreeController) rememberDeliveryCause(deliveryID string, cause delegateCause) {
	attentionID := delegateAttentionID(deliveryID)
	c.attentionCauses.Remember(attentionID, provenance.WithMessage(cause.lineage, cause.sessionID, attentionID))
}

func (c *delegateTreeController) stopTracksFinalizationLocked(lease delegateLease) bool {
	if c.stop == nil {
		return false
	}
	if _, active := c.stop.active[lease]; !active {
		return false
	}
	_, covered := c.stop.members[lease.delegateID]
	return covered
}

func (c *delegateTreeController) authenticateSettlementClaimLocked(claim *delegateSettlementClaim) (*delegatestore.Aggregate, *delegateLiveState, error) {
	if claim == nil || c.settlementClaims[claim.token] != claim {
		return nil, nil, errDelegateStaleLease
	}
	if err := c.finalizationReadyLocked(claim); err != nil {
		return nil, nil, err
	}
	return c.exactLeaseLocked(claim.lease)
}

type noActionClaimState struct {
	ordinaryEligible bool
	aggregate        *delegatestore.Aggregate
	live             *delegateLiveState
}

func (c *delegateTreeController) authenticateNoActionClaimLocked(claim *delegateSettlementClaim, allowStopping bool, readyErr error) (noActionClaimState, error) {
	if claim == nil || c.settlementClaims[claim.token] != claim {
		return noActionClaimState{}, errDelegateStaleLease
	}
	if claim.mode != delegateSettlementOrdinary || !claim.runErrorKnown || claim.runErr != nil {
		return noActionClaimState{}, errDelegateTargetBusy
	}
	if readyErr != nil {
		return noActionClaimState{}, readyErr
	}
	aggregate, live, err := c.exactLeaseLocked(claim.lease)
	if err != nil {
		return noActionClaimState{}, err
	}
	phaseOK := aggregate.Phase == delegatestore.PhaseRunning || (allowStopping && aggregate.Phase == delegatestore.PhaseStopping)
	if !phaseOK || !c.noActionBaseEligibleLocked(aggregate, live) || !noActionEvidenceEligible(live.binding.evidence) {
		return noActionClaimState{}, errDelegateTargetBusy
	}
	return noActionClaimState{ordinaryEligible: true, aggregate: aggregate, live: live}, nil
}

func (c *delegateTreeController) reduceGenerationFinishIntent(intent finishIntent) finishDecision {
	lease := intent.lease
	aggregate, live, err := c.exactLeaseLocked(lease)
	if err != nil {
		return finishDecision{err: intent.resolveStalePolicy(err)}
	}
	if !intent.authorizedNoAction && aggregate.Phase == delegatestore.PhaseRunning && intent.finish.disposition == delegatestore.DispositionCompletedNoAction {
		return finishDecision{err: errDelegateTargetBusy}
	}
	if live.finalizationRecoveryRequired {
		return finishDecision{err: errDelegateTargetBusy}
	}
	if aggregate.Phase == delegatestore.PhaseRunning || aggregate.Phase == delegatestore.PhaseStopping {
		if err := c.finalizationReadyForLeaseLocked(lease, live); err != nil {
			return finishDecision{err: err}
		}
	}
	if aggregate.Phase != delegatestore.PhaseStopping && aggregate.Trigger == delegatestore.TriggerAttention && len(live.attentionIDs) != 0 {
		return finishDecision{err: errDelegateTargetBusy}
	}
	batch := delegatetree.BuildGenerationFinishBatch(delegateLeaseToCore(lease), aggregate, intent.finish.toCore(), c.now)
	if batch.Err != nil {
		return finishDecision{err: batch.Err}
	}
	latch, cause := intent.latch, intent.cause
	if batch.Stopped {
		// Match origin/main's PhaseStopping path, which omits intent.cause.
		latch, cause = finishLatchTriple, delegateCause{}
	}
	return finishDecision{
		events:            batch.Events,
		closure:           batch.Closure,
		latch:             latch,
		latchLive:         live,
		releaseGeneration: true,
		lease:             lease,
		deliveryID:        batch.DeliveryID,
		cause:             cause,
	}
}

func stoppedGenerationFinishEvent(lease delegateLease, packet *delegatestore.TerminalPacket, endedAt time.Time) (delegatestore.Event, string) {
	return delegatetree.StoppedGenerationFinishEvent(delegateLeaseToCore(lease), packet, endedAt)
}

func (c *delegateTreeController) reduceStoppedGenerationFinishIntent(intent finishIntent) finishDecision {
	events, deliveryID := delegatetree.StoppedFinishEvents(delegateLeaseToCore(intent.lease), intent.finish.toCore(), c.now)
	return finishDecision{
		events:            events,
		latch:             intent.latch,
		releaseGeneration: true,
		lease:             intent.lease,
		deliveryID:        deliveryID,
		cause:             intent.cause,
	}
}

func settledGenerationFinish(prepared delegatestore.TerminalPacket, incoming delegateFinish) settledFinishDecision {
	d := delegatetree.SettledGenerationFinish(prepared, incoming.toCore())
	return settledFinishDecision{meta: delegateFinishFromCore(d.Meta), prepared: delegateFinishFromCore(d.Prepared), outcome: d.Outcome, disposition: d.Disposition, reason: d.Reason}
}

func (c *delegateTreeController) reduceWorkAdmittedIntent(intent finishIntent) finishDecision {
	if _, live, err := c.exactLeaseLocked(intent.lease); err != nil {
		return finishDecision{err: err}
	} else if live.binding.evidence.RequireReport() {
		c.evidenceVersion++
	}
	return finishDecision{}
}

func (c *delegateTreeController) reduceCanAttentionNoActionIntent(intent finishIntent) finishDecision {
	evidence, err := c.completionEvidenceLocked(intent.lease)
	if err != nil {
		return finishDecision{err: err}
	}
	return finishDecision{recorded: evidence.Facts().CanRecordNoAction()}
}

func (c *delegateTreeController) reduceAttentionNoActionIntent(intent finishIntent) finishDecision {
	evidence, err := c.completionEvidenceLocked(intent.lease)
	if err != nil {
		return finishDecision{err: err}
	}
	if !evidence.RecordNoAction() {
		return finishDecision{}
	}
	c.evidenceVersion++
	return finishDecision{recorded: true}
}

func (c *delegateTreeController) reduceTerminalSeenIntent(intent finishIntent) finishDecision {
	evidence, err := c.completionEvidenceLocked(intent.lease)
	if err != nil {
		return finishDecision{err: err}
	}
	if evidence.RecordTerminal() {
		c.evidenceVersion++
	}
	return finishDecision{}
}

func (c *delegateTreeController) reduceCompletionDecisionIntent(intent finishIntent) finishDecision {
	evidence, err := c.completionEvidenceLocked(intent.lease)
	if err != nil {
		return finishDecision{completion: children.NeedsNudge, err: err}
	}
	return finishDecision{completion: evidence.Facts().Decision()}
}

type delegateSettlementClaim struct {
	token         uint64
	lease         delegateLease
	mode          delegateSettlementMode
	ready         <-chan struct{}
	runErrorKnown bool
	runErr        error
}

func (c *delegateTreeController) SupervisionBoundary(lease delegateLease, mode delegateSettlementMode) (delegateSupervisionBoundary, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	aggregate, live, err := c.exactLeaseLocked(lease)
	if err != nil {
		return delegateSupervisionSuppress, err
	}
	if c.supervisionSuppressedLocked(aggregate, live) {
		return delegateSupervisionSuppress, nil
	}
	return delegatetree.SupervisionDecision(aggregate.Phase, aggregate.Resumable, live.binding != nil && live.binding.Ready(), len(live.pendingSteers) != 0, mode)
}

func (c *delegateTreeController) supervisionSuppressedLocked(aggregate *delegatestore.Aggregate, live *delegateLiveState) bool {
	return c.closing || aggregate.Phase == delegatestore.PhaseStopping || aggregate.PendingStopSeq != 0 || live.recoveryRequired
}

func (c *delegateTreeController) BeginRunFinalization(lease delegateLease, mode delegateSettlementMode, runErr error) (*delegateSettlementClaim, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var live *delegateLiveState
	switch mode {
	case delegateSettlementOrdinary:
		_, admitted, err := c.admitLeaseLocked(lease, delegatestore.PhaseRunning)
		if err != nil {
			exactAggregate, exact, exactErr := c.exactLeaseLocked(lease)
			if exactErr != nil {
				return nil, false, exactErr
			}
			if c.stop == nil || exactAggregate.Phase != delegatestore.PhaseStopping || exactAggregate.PendingStopSeq != c.stop.requestSeq ||
				!c.stopTracksFinalizationLocked(lease) || exact.recoveryRequired || exact.binding == nil || !exact.binding.Ready() {
				return nil, false, err
			}
			admitted, mode = exact, delegateSettlementTerminal
		}
		live = admitted
		if mode == delegateSettlementOrdinary && (len(live.pendingSteers) != 0 || c.hasSteeringClaimLocked(lease)) {
			return nil, true, nil
		}
	case delegateSettlementTerminal:
		aggregate, exact, err := c.exactLeaseLocked(lease)
		if err != nil {
			return nil, false, err
		}
		if (aggregate.Phase != delegatestore.PhaseRunning && aggregate.Phase != delegatestore.PhaseStopping) ||
			exact.recoveryRequired || exact.binding == nil || !exact.binding.Ready() {
			return nil, false, errDelegateTargetBusy
		}
		live = exact
	default:
		return nil, false, errDelegateTargetBusy
	}
	if c.hasSettlementClaimLocked(lease) {
		return nil, false, errDelegateTargetBusy
	}
	c.nextToken++
	var ready <-chan struct{}
	if live.quietClaim != nil {
		ready = live.quietClaim.done
	} else {
		closed := make(chan struct{})
		close(closed)
		ready = closed
	}
	claim := &delegateSettlementClaim{token: c.nextToken, lease: lease, mode: mode, ready: ready, runErrorKnown: true, runErr: runErr}
	c.settlementClaims[claim.token] = claim
	if c.stopTracksFinalizationLocked(lease) {
		c.stop.settlementClaims[claim.token] = struct{}{}
		c.signalStopProgressLocked()
	}
	c.evidenceVersion++
	return claim, false, nil
}

func (c *delegateTreeController) CompleteSettlement(claim *delegateSettlementClaim, supplied *delegatestore.TerminalPacket) (delegateMutationPlans, error) {
	c.mu.Lock()
	var decision finishDecision
	switch {
	case claim == nil || claim.mode != delegateSettlementOrdinary || c.settlementClaims[claim.token] != claim:
		decision.err = errDelegateStaleLease
	default:
		if err := c.finalizationReadyLocked(claim); err != nil {
			decision.err = err
		} else if aggregate, live, err := c.admitLeaseLocked(claim.lease, delegatestore.PhaseRunning); err != nil {
			decision.err = err
		} else if aggregate.Trigger == delegatestore.TriggerAttention && len(live.attentionIDs) != 0 {
			decision.err = errDelegateTargetBusy
		} else {
			decision = finishDecision{
				events:          []delegatestore.Event{delegatetree.SettlementPreparedEvent(delegateLeaseToCore(claim.lease), supplied)},
				lease:           claim.lease,
				releaseClaim:    claim,
				bumpEvidence:    true,
				captureSnapshot: true,
			}
		}
	}
	plans, cancel, err := c.executeFinishDecisionLocked(decision)
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return plans, err
}

func (c *delegateTreeController) AttentionResolutionsForFinalization(claim *delegateSettlementClaim) (delegateMutationPlans, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	aggregate, live, err := c.authenticateSettlementClaimLocked(claim)
	if err != nil {
		return delegateMutationPlans{}, err
	}
	return delegateMutationPlans{
		attention:             c.attentionResolutionPlansLocked(claim.lease, aggregate, live),
		attentionFinalization: claim,
	}, nil
}

func (c *delegateTreeController) prepareNoAction(claim *delegateSettlementClaim, fallback delegateFinish) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if claim == nil || c.settlementClaims[claim.token] != claim {
		return false, errDelegateStaleLease
	}
	if err := c.finalizationReadyLocked(claim); err != nil {
		if errors.Is(err, errDelegateTargetBusy) {
			return false, nil
		}
		return false, err
	}
	state, err := c.authenticateNoActionClaimLocked(claim, false, nil)
	if errors.Is(err, errDelegateTargetBusy) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	state.live.binding.evidence.RetainFallback(fallback)
	c.evidenceVersion++
	return true, nil
}

func (c *delegateTreeController) noActionBaseEligibleLocked(aggregate *delegatestore.Aggregate, live *delegateLiveState) bool {
	return aggregate.Trigger == delegatestore.TriggerAttention && aggregate.PreparedTerminal == nil &&
		!live.recoveryRequired && live.binding.Ready() && len(live.attentionIDs) == 0
}

func noActionEvidenceEligible(evidence *children.Evidence[delegateFinish]) bool {
	return evidence != nil && evidence.Facts().Decision() == children.FinishNoAction
}

func (c *delegateTreeController) RequireFinalizationRecovery(claim *delegateSettlementClaim) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if claim == nil || c.settlementClaims[claim.token] != claim {
		return errDelegateStaleLease
	}
	_, live, err := c.exactLeaseLocked(claim.lease)
	if err != nil {
		return err
	}
	live.recoveryRequired = true
	live.finalizationRecoveryRequired = true
	live.recoveryRunnerPending = true
	c.evidenceVersion++
	if c.stopTracksFinalizationLocked(claim.lease) {
		c.signalStopProgressLocked()
	}
	return nil
}

func (c *delegateTreeController) ReportFinalizationQuiesced(lease delegateLease, runtime *Session) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if live := c.live[lease.delegateID]; live != nil && live.finalizing.Matches(lease, runtime) {
		c.releaseFinalizationLocked(live)
	}
	_, live, err := c.exactLeaseLocked(lease)
	if err != nil {
		return delegatetree.ResolveStalePolicy(finishStaleSwallow, err)
	}
	if live.binding == nil || live.binding.Runtime() != runtime {
		return errDelegateStaleLease
	}
	if live.recoveryRequired && live.recoveryRunnerPending {
		live.recoveryRunnerPending = false
		c.evidenceVersion++
		if c.stopTracksFinalizationLocked(lease) {
			c.signalStopProgressLocked()
		}
	}
	return nil
}

func (c *delegateTreeController) attentionResolutionPlansLocked(lease delegateLease, aggregate *delegatestore.Aggregate, live *delegateLiveState) []delegateAttentionCleanupPlan {
	if aggregate == nil || aggregate.Phase == delegatestore.PhaseStopping || aggregate.Trigger != delegatestore.TriggerAttention || live == nil || len(live.attentionIDs) == 0 {
		return nil
	}
	plans := make([]delegateAttentionCleanupPlan, 0, len(live.attentionIDs))
	for _, attentionID := range live.attentionIDs {
		plans = append(plans, delegateAttentionCleanupPlan{
			lease:         lease,
			delegateID:    lease.delegateID,
			transcriptRef: aggregate.Descriptor.TranscriptRef,
			attentionID:   attentionID,
			disposition:   attentionfold.Consumed,
			runtime:       live.runtime,
		})
	}
	return plans
}

func (c *delegateTreeController) finalizationReadyLocked(claim *delegateSettlementClaim) error {
	if claim == nil || c.settlementClaims[claim.token] != claim {
		return errDelegateStaleLease
	}
	select {
	case <-claim.ready:
	default:
		return errDelegateTargetBusy
	}
	live := c.live[claim.lease.delegateID]
	if live == nil || live.binding == nil || live.binding.Lease() != claim.lease {
		return errDelegateStaleLease
	}
	if live.quietClaim != nil {
		return errDelegateTargetBusy
	}
	return nil
}

func (c *delegateTreeController) finalizationReadyForLeaseLocked(lease delegateLease, live *delegateLiveState) error {
	if live != nil && live.quietClaim != nil {
		return errDelegateTargetBusy
	}
	for _, claim := range c.settlementClaims {
		if claim != nil && claim.lease == lease {
			return c.finalizationReadyLocked(claim)
		}
	}
	return nil
}

func (c *delegateTreeController) releaseSettlementClaimLocked(token uint64) {
	delete(c.settlementClaims, token)
	untrackStopLocked(c, func(s *delegateStopState) map[uint64]struct{} { return s.settlementClaims }, token)
}

func (c *delegateTreeController) releaseSettlementClaimsForLeaseLocked(lease delegateLease) {
	for token, claim := range c.settlementClaims {
		if claim != nil && claim.lease == lease {
			c.releaseSettlementClaimLocked(token)
		}
	}
}

func (c *delegateTreeController) hasSettlementClaimLocked(lease delegateLease) bool {
	for _, claim := range c.settlementClaims {
		if claim != nil && claim.lease == lease {
			return true
		}
	}
	return false
}

func (c *delegateTreeController) hasSteeringClaimLocked(lease delegateLease) bool {
	for _, claim := range c.steeringClaims {
		if claim != nil && claim.lease == lease {
			return true
		}
	}
	return false
}

// setResidentRuntimeLocked makes runtime live's resident runtime. A finished
// generation still finalizing on the runtime it replaces no longer holds the
// delegate (see finalizingLocked), so its finalization is released here and
// a send waiting on it tries again at once. The caller holds c.mu.
func (c *delegateTreeController) setResidentRuntimeLocked(live *delegateLiveState, runtime *Session) {
	if live.finalizing != nil && !live.finalizing.On(runtime) {
		c.releaseFinalizationLocked(live)
	}
	live.runtime = runtime
}

// clearResidentRuntimeIfExactLocked clears the resident pointer only when it
// still names runtime and no open binding owns it. A replacement runtime
// installed after a release survives. The caller holds c.mu and bumps the
// evidence version according to its own path.
func (c *delegateTreeController) clearResidentRuntimeIfExactLocked(delegateID string, runtime *Session) bool {
	if runtime == nil {
		return false
	}
	live := c.live[delegateID]
	if live == nil || live.binding != nil || live.runtime != runtime {
		return false
	}
	c.setResidentRuntimeLocked(live, nil)
	return true
}

// stillFinalizing reports whether delegateID's finished generation is still
// finalizing on its resident runtime: the delegate isn't released, and its
// result may not be announced yet.
func (c *delegateTreeController) stillFinalizing(delegateID string) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.finalizingLocked(delegateID) != nil
}

// finalizationRecoveryHolds reports whether delegateID's last generation failed
// its finish append and is still held behind the recovery latch
// (finalizationRecoveryRequired) or in a retry of it, or whether its committed
// start failed and still owes that to the journal. The delegate's own run
// flags read quiet in that window — the run ended and its finalize tail cleared
// finalizing — yet the durable generation never left PhaseRunning, so the
// delegate still owes drain
// work. The drain consults this so a stranded finalization is outstanding (a
// stall the watchdog can eventually give up on) rather than invisible
// quiescence. It deliberately does NOT make the delegate live: the runner's own
// finalize tail already reports active ownership through the subagent's
// finalizing flag, and holding a latched recovery live forever would trade a
// false quiescence for an unbounded hang (issue #179 item b).
func (c *delegateTreeController) finalizationRecoveryHolds(delegateID string) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	live := c.live[delegateID]
	return live != nil && (live.finalizationRecoveryRequired || live.recoveryRunnerPending || live.failedStart != nil)
}

// finalizationRetryOwed reports whether lease's generation is held behind the
// finalization recovery latch by cause, a failure that can pass.
func (c *delegateTreeController) finalizationRetryOwed(lease delegateLease, cause error) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	aggregate, live, err := c.exactLeaseLocked(lease)
	return err == nil && live.finalizationRecoveryRequired && c.finalizationRetryableLocked(aggregate) && delegateJournalCanRecover(cause)
}

// finalizationRetryableLocked reports whether a retry may settle aggregate's
// generation: no close or stop owns it. The caller holds c.mu.
func (c *delegateTreeController) finalizationRetryableLocked(aggregate *delegatestore.Aggregate) bool {
	return !c.closing && aggregate.PendingStopSeq == 0 &&
		(aggregate.Phase == delegatestore.PhaseRunning || aggregate.Phase == delegatestore.PhaseSettling)
}

// delegateJournalCanRecover reports whether err leaves the journal able to take
// a later append. Only a closed store refuses every one: a disk may take a write
// after it refused one.
func delegateJournalCanRecover(err error) bool {
	return !errors.Is(err, delegatestore.ErrStoreClosed)
}

// resumeFinalization hands a generation held behind the finalization recovery
// latch back to its runner for one retry. recoveryRunnerPending stays set for
// the retry's length, so a stop that lands meanwhile waits for the runner. It
// refuses once a stop, a close or another generation owns the delegate.
func (c *delegateTreeController) resumeFinalization(lease delegateLease, runtime *Session) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	aggregate, live, err := c.exactLeaseLocked(lease)
	if err != nil || live.binding.Runtime() != runtime || !live.finalizationRecoveryRequired ||
		live.recoveryRunnerPending || !c.finalizationRetryableLocked(aggregate) {
		return false
	}
	live.recoveryRequired = false
	live.finalizationRecoveryRequired = false
	live.recoveryRunnerPending = true
	return true
}

// suspendFinalization latches a generation whose retry did not settle it, with
// its runner quiesced so a stop can close it, and reports whether another retry
// is due.
func (c *delegateTreeController) suspendFinalization(lease delegateLease, cause error) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	aggregate, live, err := c.exactLeaseLocked(lease)
	if err != nil {
		return false
	}
	live.recoveryRequired = true
	live.finalizationRecoveryRequired = true
	live.recoveryRunnerPending = false
	c.evidenceVersion++
	if c.stopTracksFinalizationLocked(lease) {
		c.signalStopProgressLocked()
	}
	return c.finalizationRetryableLocked(aggregate) && delegateJournalCanRecover(cause)
}

// releaseFinalizationLocked releases live's finalization, if any, waking
// every send waiting on it. The root's attention drive skips a delegate
// while it finalizes, and nothing else wakes the drive for attention it
// skipped, so a release that leaves attention owed to the delegate wakes the
// drive here. The caller holds c.mu, and the drive re-enters the controller,
// so the wake runs on its own goroutine.
//
// A job-tree drain also waits for a delegate while it finalizes (see
// subagentActive), and the release can be the last thing it waits for. Only a
// session above the delegate waits for it, so only those drains are woken.
func (c *delegateTreeController) releaseFinalizationLocked(live *delegateLiveState) {
	finalizing := live.finalizing
	if finalizing == nil {
		return
	}
	lease := finalizing.Release()
	live.finalizing = nil
	if aggregate := c.durable[lease.delegateID]; aggregate != nil && len(aggregate.PendingAttention) != 0 {
		if root := c.rootRuntime; root != nil {
			go root.notify()
		}
	}
	for aggregate := c.durable[lease.delegateID]; aggregate != nil; {
		ownerID := aggregate.Descriptor.ParentDelegateID
		if owner, _ := c.deliveryReceiverLocked(ownerID).(*Session); owner != nil && owner.jobTreeDraining.Load() {
			go owner.notify()
		}
		aggregate = c.durable[ownerID]
	}
}

// finalizingLocked is delegateID's finished generation still finalizing on
// its resident runtime, which holds the delegate from any new generation
// until the finalize tail releases it; nil otherwise. A finalizing runtime a
// restore replaced, or that was released as idle, no longer holds it. The
// caller holds c.mu.
func (c *delegateTreeController) finalizingLocked(delegateID string) *children.Finalization[delegateLease, *Session] {
	live := c.live[delegateID]
	if live == nil || !live.finalizing.On(live.runtime) {
		return nil
	}
	return live.finalizing
}

// finishGenerationLocked executes a generation finish and, when it finished
// the generation, marks that generation's runtime as finalizing until its
// finalize tail (or, for a generation no run finalizes, its caller) reports
// quiescence for that runtime and generation. A finalization it replaces is
// released first, so nothing waits on it forever. The caller holds c.mu.
func (c *delegateTreeController) finishGenerationLocked(intent finishIntent) (delegateMutationPlans, context.CancelFunc, error) {
	var runtime *Session
	if live := c.live[intent.lease.delegateID]; live != nil && live.binding != nil && live.binding.Lease() == intent.lease {
		runtime = live.binding.Runtime()
	}
	decision := c.reduceGenerationFinishIntent(intent)
	plans, cancel, err := c.executeFinishDecisionLocked(decision)
	if err == nil && runtime != nil && decision.releaseGeneration && decision.events != nil {
		if live := c.live[intent.lease.delegateID]; live != nil {
			c.releaseFinalizationLocked(live)
			live.finalizing = children.NewFinalization(intent.lease, runtime)
		}
	}
	return plans, cancel, err
}

func (c *delegateTreeController) FinishGeneration(lease delegateLease, finish delegateFinish) (delegateMutationPlans, error) {
	c.mu.Lock()
	c.drainWatchProducersLocked(lease)
	plans, cancel, err := c.finishGenerationLocked(finishIntent{
		lease:       lease,
		finish:      finish,
		cause:       finish.cause,
		stalePolicy: finishStaleSuppress,
	})
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return plans, err
}

// FinishNoAction is the sole authority for a packetless completed attention
// generation. Its exact ordinary claim and retained fallback were fenced by
// prepareNoAction before process-local terminal state publication.
// holdAttentionID rides the fallback's finish: a stop that superseded the
// no-action completion still holds the trigger in the same batch as the
// outcome that quieted it.
func (c *delegateTreeController) FinishNoAction(claim *delegateSettlementClaim, holdAttentionID string) (delegateMutationPlans, error) {
	c.mu.Lock()
	if claim == nil || c.settlementClaims[claim.token] != claim {
		c.mu.Unlock()
		return delegateMutationPlans{}, errDelegateStaleLease
	}
	c.drainWatchProducersLocked(claim.lease)
	state, err := c.authenticateNoActionClaimLocked(claim, true, c.finalizationReadyLocked(claim))
	if err != nil {
		c.mu.Unlock()
		return delegateMutationPlans{}, err
	}
	fallback := state.live.binding.evidence.Fallback()
	if fallback == nil {
		c.mu.Unlock()
		return delegateMutationPlans{}, errDelegateTargetBusy
	}
	finish := *fallback
	if state.aggregate.Phase != delegatestore.PhaseStopping {
		finish = delegateFinish{outcome: delegatestore.OutcomeCompleted, disposition: delegatestore.DispositionCompletedNoAction, reason: "attention_consumed_without_report", endedAt: fallback.endedAt}
	}
	finish.holdAttentionID = holdAttentionID
	plans, cancel, err := c.finishGenerationLocked(finishIntent{lease: claim.lease, finish: finish, authorizedNoAction: true})
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return plans, err
}

func (f delegateFinish) Clone() delegateFinish {
	cloned := f
	if f.exhaustionResumable != nil {
		resumable := *f.exhaustionResumable
		cloned.exhaustionResumable = &resumable
	}
	if f.packet != nil {
		packet := delegatetree.CloneTerminalPacket(*f.packet)
		cloned.packet = &packet
	}
	return cloned
}

func delegateFinishMetadataEvents(events []delegatestore.Event, lease delegateLease, finish delegateFinish, outcome delegatestore.OutcomeStatus, reason string) []delegatestore.Event {
	return delegatetree.FinishMetadataEvents(events, delegateLeaseToCore(lease), finish.toCore(), outcome, reason)
}

func (c *delegateTreeController) generationFinishedPlansLocked(lease delegateLease, deliveryID string) (delegateMutationPlans, context.CancelFunc) {
	c.releaseSettlementClaimsForLeaseLocked(lease)
	untrackStopLocked(c, func(s *delegateStopState) map[delegateLease]struct{} { return s.active }, lease)
	handoff := c.reserveWatchRunEndLocked(lease)
	cancel := c.releaseGenerationLocked(lease)
	if handoff != nil {
		release := cancel
		cancel = func() {
			handoff()
			if release != nil {
				release()
			}
		}
	}
	c.evidenceVersion++
	plan := c.capturedPlanLocked(lease.delegateID)
	plans := delegateMutationPlans{updates: []delegateUpdatePlan{plan}}
	if delivery := c.newHeadDeliveryPlanLocked(lease.delegateID, deliveryID); delivery != nil {
		plans.deliveries = append(plans.deliveries, *delivery)
	}
	// An InlineOnly generation whose waiter was already withdrawn before finish
	// must never leave a stale PendingDelivery blocking future delegate_send or
	// idle runtime reclamation.
	if agg := c.durable[lease.delegateID]; agg != nil && agg.InlineOnly && deliveryID != "" {
		_, _ = c.dismissInlineOnlyPendingDeliveriesLocked(lease.delegateID, lease.generation)
	}
	plans.deliveries = append(plans.deliveries, c.replayDeliveriesForOwnerLocked(lease.delegateID)...)
	return plans, cancel
}

// The root runtime is immutable for the lifetime of a delegate controller.
// Its atomic process pointer may be published later by AttachRoot.
func (c *delegateTreeController) beginRetirementMutation() (func(), error) {
	if c != nil && c.rootRuntime != nil {
		return c.rootRuntime.beginRetirementMutation("delegate")
	}
	return func() {}, nil
}

func (c *delegateTreeController) retirementChanged() {
	if c != nil && c.rootRuntime != nil {
		if outer := c.rootRuntime.retirementController.Load(); outer != nil {
			outer.Changed()
		}
	}
}

// setRetirementFence is called only after the outer controller has closed
// admission. The exact claim, not a durable phase, owns this process fence.
func (c *delegateTreeController) setRetirementFence(claim *RetirementClaim) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.retirementClaim != nil && c.retirementClaim != claim {
		return ErrRetirementUnavailable
	}
	c.retirementClaim = claim
	return nil
}

func (c *delegateTreeController) clearRetirementFence(claim *RetirementClaim) {
	c.mu.Lock()
	if c.retirementClaim == claim {
		c.retirementClaim = nil
	}
	c.mu.Unlock()
}

// retirementEvidence scans the shared owner once, including durable-only
// members. Session and filesystem evidence is deliberately read after mu drops.
func (c *delegateTreeController) retirementEvidence() ([]RetirementBlocker, []*Session, error) {
	if c == nil {
		return nil, nil, errors.New("delegate controller is unavailable")
	}
	c.mu.Lock()
	version, fence := c.evidenceVersion, c.retirementClaim
	members := make(map[string]struct{}, len(c.durable))
	for id := range c.durable {
		members[id] = struct{}{}
	}
	blockers, sessions, exact, descriptors, ids := c.retirementOwnerScanLocked(members)
	// The store queue is durable state FinishGeneration mutates under c.mu:
	// snapshot which members still owe unheld attention before the lock drops.
	unheldAttention := make(map[string]bool, len(ids))
	for _, id := range ids {
		unheldAttention[id] = c.delegateOwesUnheldAttentionLocked(id)
	}
	c.mu.Unlock()
	for _, id := range ids {
		d, ok := descriptors[id]
		if !ok {
			continue
		}
		if d.ChildSessionID == "" || d.TranscriptRef == "" || d.OwnerSessionID != c.rootSessionID {
			blockers = append(blockers, RetirementBlocker{Category: "delegate", SessionID: c.rootSessionID, DelegateID: id})
			continue
		}
		path, sessionID, refErr := delivery.DelegateTranscriptPathFromRef(c.stateDir, d.TranscriptRef)
		if refErr != nil || sessionID != d.ChildSessionID {
			blockers = append(blockers, RetirementBlocker{Category: "delegate", SessionID: c.rootSessionID, DelegateID: id})
			continue
		}
		// Resident or cold, the delegate's store queue decides whether
		// attention is still owed: only an unheld row can be presented, and a
		// stop-held row must never block retirement.
		if unheldAttention[id] {
			blockers = append(blockers, RetirementBlocker{Category: "delegate", SessionID: c.rootSessionID, DelegateID: id})
		}
		if exact[id] == nil {
			meta, err := schema.LoadSessionMeta(c.stateDir, d.ChildSessionID)
			info, statErr := os.Stat(path)
			if err != nil || meta.ID != d.ChildSessionID || statErr != nil || !info.Mode().IsRegular() {
				blockers = append(blockers, RetirementBlocker{Category: "delegate", SessionID: c.rootSessionID, DelegateID: id})
				continue
			}
			// The store queue no longer proves the transcript readable, and a
			// present-but-corrupt transcript cannot be restored: block here
			// rather than fail the next restore.
			if _, foldErr := attentionReader.Existing(path, d.ChildSessionID); foldErr != nil {
				blockers = append(blockers, RetirementBlocker{Category: "delegate", SessionID: c.rootSessionID, DelegateID: id})
				continue
			}
			if meta.Goal != nil && meta.Goal.Status == "active" {
				blockers = append(blockers, RetirementBlocker{Category: "autonomous", SessionID: d.ChildSessionID, DelegateID: id})
			}
			local, err := retirement.ColdEvidence(c.stateDir, d.ChildSessionID, id)
			blockers = append(blockers, local...)
			if err != nil {
				return blockers, nil, err
			}
		}
	}
	for _, s := range sessions {
		local, err := s.retirementEvidence()
		blockers = append(blockers, local...)
		if err != nil {
			return blockers, nil, err
		}
	}
	if c.rootRuntime != nil {
		local, err := c.rootRuntime.retirementEvidence()
		blockers = append(blockers, local...)
		if err != nil {
			return blockers, nil, err
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.evidenceVersion != version || c.retirementClaim != fence {
		return blockers, nil, errDelegateTargetBusy
	}
	for id, s := range exact {
		if live := c.live[id]; live == nil || live.runtime != s {
			return blockers, nil, errDelegateTargetBusy
		}
	}
	return blockers, sessions, nil
}

// retirementOwnerScanLocked performs the in-memory owner scan shared by the full
// and non-blocking reads. The caller must hold c.mu; it does no filesystem or
// per-Session work. It returns the owner blockers, the live sessions for members
// with a resident runtime, the exact runtime pointer per member (the full read
// revalidates these after dropping mu), the durable descriptors, and the sorted
// member ids. The full check also snapshots unheld queue rows for every
// member. The nonblocking check uses retirementWakeBlockersLocked instead.
func (c *delegateTreeController) retirementOwnerScanLocked(members map[string]struct{}) (
	blockers []RetirementBlocker,
	sessions []*Session,
	exact map[string]*Session,
	descriptors map[string]delegatestore.Descriptor,
	ids []string,
) {
	block := func(id string) {
		blockers = append(blockers, RetirementBlocker{Category: "delegate", SessionID: c.rootSessionID, DelegateID: id})
	}
	for id := range c.watchRunEnds {
		block(id)
	}
	// Root-owned and not-yet-durable registrations must also block an empty tree.
	if c.closing || c.stop != nil || len(c.reclamations) != 0 || len(c.reclaiming) != 0 || len(c.reservations) != 0 || c.inputClaims.Len() != 0 || len(c.steeringClaims) != 0 || len(c.modelClaims) != 0 || len(c.settlementClaims) != 0 || len(c.work) != 0 || len(c.deliveries) != 0 || len(c.deliveryClaims) != 0 || len(c.quietClaims) != 0 || len(c.watchEnqueues) != 0 || len(c.watchDeliveries) != 0 || len(c.reconcileOrder) != 0 || c.owedAdmission || c.turnsInUse != 0 || c.drivesInUse != 0 || c.runtimeReclamationIntersectsProcessWorkLocked(members) {
		block("")
	}
	if c.stopDriver != nil {
		select {
		case <-c.stopDriver.done:
		default:
			block("")
		}
	}
	ids = make([]string, 0, len(members))
	for id := range members {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	// Validate ancestry before using postorder; corrupt cycles must not loop.
	ordered := make([]string, 0, len(ids))
	visited := make(map[string]bool)
	visiting := make(map[string]bool)
	var visit func(string)
	visit = func(id string) {
		if visiting[id] {
			block(id)
			return
		}
		if visited[id] {
			return
		}
		visiting[id] = true
		if a := c.durable[id]; a != nil && a.Descriptor.ParentDelegateID != "" {
			if _, ok := members[a.Descriptor.ParentDelegateID]; !ok {
				block(id)
			} else {
				visit(a.Descriptor.ParentDelegateID)
			}
		}
		visiting[id] = false
		visited[id] = true
		ordered = append(ordered, id)
	}
	for _, id := range ids {
		visit(id)
	}
	exact = make(map[string]*Session)
	descriptors = make(map[string]delegatestore.Descriptor)
	for _, id := range slices.Backward(ordered) {
		a := c.durable[id]
		if a == nil {
			block(id)
			continue
		}
		descriptors[id] = a.Descriptor
		if a.CurrentRunOpen || a.Phase != delegatestore.PhaseIdle && a.Phase != delegatestore.PhaseClosed || len(a.PendingDeliveries) != 0 || a.PendingStopSeq != 0 || a.PreparedTerminal != nil {
			block(id)
		}
		if live := c.live[id]; live != nil {
			if live.binding != nil || live.recoveryRequired || live.finalizationRecoveryRequired || live.recoveryRunnerPending || liveGenerationOwesSteering(live) || len(live.waiters) != 0 || live.quietClaim != nil || len(live.attentionIDs) != 0 {
				block(id)
			}
			if live.runtime != nil {
				exact[id] = live.runtime
				sessions = append(sessions, live.runtime)
			}
		}
	}
	for id := range c.live {
		if _, ok := members[id]; !ok {
			block(id)
		}
	}
	return blockers, sessions, exact, descriptors, ids
}

// delegateOwesUnheldAttentionLocked reports whether the delegate's durable
// queue still holds a row a generation could present. A stop-held row is
// deliberately quiet: it must neither re-drive the delegate nor block its
// tree's retirement until a fresh wake or an explicit send releases it.
// Callers must hold c.mu.
func (c *delegateTreeController) delegateOwesUnheldAttentionLocked(delegateID string) bool {
	return len(c.delegateAttentionUnheldIDsLocked(delegateID)) != 0
}

// retirementWakeBlockersLocked reports unheld queue rows on resumable
// delegates for the nonblocking diagnostic. The full retirement check also
// checks closed delegates for rows and verifies cold transcripts are readable.
// Resumable alone excludes a closed delegate: every fold transition into
// PhaseClosed requires !Resumable. Callers must hold c.mu.
func (c *delegateTreeController) retirementWakeBlockersLocked() []RetirementBlocker {
	var blockers []RetirementBlocker
	for id, aggregate := range c.durable {
		if aggregate == nil || !aggregate.Resumable {
			continue
		}
		if c.delegateOwesUnheldAttentionLocked(id) {
			blockers = append(blockers, RetirementBlocker{Category: "delegate", SessionID: c.rootSessionID, DelegateID: id})
		}
	}
	return blockers
}

// retirementNonBlockingEvidenceRead reads the shared tree's in-memory owner state and
// every live member's non-blocking Session obligations. It deliberately skips the
// durable-only member validation the full read performs after dropping mu:
// schema.LoadSessionMeta, os.Stat, attentionReader.Existing and
// retirement.ColdEvidence (including its background-context jobs.jsonl scan) all do
// unbounded filesystem I/O, which an attempt may not wait on while work is
// admitted. The in-memory owner state is kept because it carries obligations that
// are not lease-backed (reconciliation, stop, owed admission, in-use turns and
// drives, claimed deliveries); the full read re-checks the cold members once
// nothing is admitted, which is the only time the complete set is required.
//
// The owner scan is taken with TryLock, not Lock: c.mu is itself held across a
// durable delegate-store append (appendResumabilityClosureLocked ->
// appendLocked -> store.AppendBatch, delegate_tree_controller.go:830,303,309),
// so blocking on it would wait on admitted work. When the owner is mid-append the
// in-memory owner state cannot be read, and it carries obligations that are not
// lease-backed, so returning nothing would silently under-report a possible
// blocker. This fails closed with a placeholder rather than asserting the tree is
// clear.
//
// includeNaming keeps every member's own naming.pending contribution (#4055):
// true for the claim snapshot; false for the manual retire's wait pre-check.
// When c.mu is busy the owner scan and the members cannot be read, but the root
// runtime is read without c.mu and still counts; the unread part must not
// fabricate a reason to skip a wait, so the pre-check keeps today's wait on it
// and the snapshot keeps the fail-closed placeholder.
func (c *delegateTreeController) retirementNonBlockingEvidenceRead(includeNaming bool) []RetirementBlocker {
	if c == nil {
		return nil
	}
	if !c.mu.TryLock() {
		// The owner scan needs c.mu, so the tree's own owner state and every
		// member are unreadable now. The root runtime is read without c.mu, so its
		// obligations stay readable and still count. The wait pre-check must not
		// skip a wait on the unread part, so it returns only the root's evidence
		// and otherwise keeps today's wait; the decision snapshot also adds the
		// fail-closed placeholder below.
		var root []RetirementBlocker
		if c.rootRuntime != nil {
			root = c.rootRuntime.retirementNonBlockingEvidenceWithNaming(includeNaming)
		}
		if !includeNaming {
			return root
		}
		// The placeholder is deliberately shape-honest: an empty DelegateID names
		// no specific delegate, because none was read. It states that root-owned
		// tree state exists and could not be inspected, not that a particular
		// delegate is blocked. It never gates the retire/refuse decision, which
		// uses retirementEvidence (blocks for c.mu); it can only add a caution to
		// an already-refusing diagnostic snapshot.
		return append(root, RetirementBlocker{Category: "delegate", SessionID: c.rootSessionID})
	}
	members := make(map[string]struct{}, len(c.durable))
	for id := range c.durable {
		members[id] = struct{}{}
	}
	blockers, sessions, _, _, _ := c.retirementOwnerScanLocked(members)
	blockers = append(blockers, c.retirementWakeBlockersLocked()...)
	c.mu.Unlock()
	for _, s := range sessions {
		blockers = append(blockers, s.retirementNonBlockingEvidenceWithNaming(includeNaming)...)
	}
	if c.rootRuntime != nil {
		blockers = append(blockers, c.rootRuntime.retirementNonBlockingEvidenceWithNaming(includeNaming)...)
	}
	return blockers
}

// releaseRetiredRuntimes changes only exact process pointers after their owner
// reports release. It never closes resumability or appends durable events.
func (c *delegateTreeController) releaseRetiredRuntimes(exact map[string]*Session) error {
	defer c.retirementChanged()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.retirementClaim == nil {
		return ErrRetirementUnavailable
	}
	for id, s := range exact {
		c.clearResidentRuntimeIfExactLocked(id, s)
	}
	c.evidenceVersion++
	return nil
}

// runEndClass is the shared classification of a delegate run's terminal error.
type runEndClass struct {
	mode   delegateSettlementMode
	fatal  bool
	status SubagentStatus
	// exhaustion is non-nil exactly when status == SubagentExhausted; its
	// presence is the caller's decision to replace the run error, so a
	// cancelled run whose error also carries a budget component never sees it.
	exhaustion *budgetExhaustionError
}

// classifyRunEnd maps a run error plus the local cancel request onto the
// settlement-mode, fatality, and status projections in one pattern-match over
// the run-end taxonomy. It is pure: no locking, I/O, Session, or controller
// access. Load-bearing pins:
//
//   - Settlement mode is terminal when cancelRequested regardless of err,
//     while SubagentCancelled additionally requires errors.Is(err,
//     context.Canceled): "this runtime can no longer settle ordinarily" vs
//     "the user stopped this run".
//   - Budget exhaustion is tested BEFORE the bare-text/empty-response
//     sentinels (so Join(bareText, exhaustion) settles terminally), and a
//     joined exhaustion+Canceled under cancel still publishes Cancelled with
//     no exhaustion payload — the error is kept verbatim there.
//   - context.Canceled is never fatal even when cancelRequested is false —
//     a host interrupt, not a user stop.
//   - errors.Is/errors.As semantics are preserved for wrapped and joined
//     (errors.Join) error values.
func classifyRunEnd(err error, cancelRequested bool) runEndClass {
	exhaustion, budgetExhausted := budgetExhaustionFromError(err)
	ordinary := !budgetExhausted && (err == nil ||
		errors.Is(err, errBareTextWithoutResultTool) || errors.Is(err, errEmptyResponseExhausted))
	nonFatal := ordinary || budgetExhausted || errors.Is(err, context.Canceled)
	var cls runEndClass
	if !cancelRequested && ordinary {
		cls.mode = delegateSettlementOrdinary
	} else {
		cls.mode = delegateSettlementTerminal
	}
	cls.fatal = !nonFatal
	switch {
	case cancelRequested && errors.Is(err, context.Canceled):
		cls.status = SubagentCancelled
	case budgetExhausted:
		cls.status = SubagentExhausted
		cls.exhaustion = exhaustion
	case err != nil:
		cls.status = SubagentFailed
	default:
		cls.status = SubagentCompleted
	}
	return cls
}

func delegateSettlementModeForRun(err error, cancelRequested bool) delegateSettlementMode {
	return classifyRunEnd(err, cancelRequested).mode
}

func delegateFatalRun(err error) bool {
	return classifyRunEnd(err, false).fatal
}

func buildDelegateFinish(sess *Session, result string, runErr error) delegateFinish {
	inputs := delegateTerminalRunInputs{session: sess, result: result, runErr: runErr}
	inputs.captureCommunicateReport(sess)
	finish := delegateFinishFromRun(inputs)
	return finish
}

// buildDelegateFinish constructs the run's terminal finish. runDiagnostics is
// the run's per-run evidence: a silent finish reports its final attempt and
// reminder facts, while a reported, exhausted or errored finish keeps the
// existing packet.
func (a *subagent) buildDelegateFinish(result string, runErr error, runDiagnostics *children.RunDiagnostics) delegateFinish {
	if a == nil || a.sess == nil {
		return buildDelegateFinish(nil, result, runErr)
	}
	a.mu.Lock()
	hookStopped := a.hookStopped
	a.mu.Unlock()
	a.sess.mu.Lock()
	stopReplacedReply := a.sess.stopHookReplacedReply
	stoppedInput := a.sess.hookStoppedInput
	a.sess.mu.Unlock()
	// A prompt stop on the child's own input is the third way a hook ends this
	// run, after SubagentStop and Stop. Without it the packet reads
	// failed/ended_without_report with an empty message while finalizeRun marks
	// the run completed.
	if stopReplacedReply || stoppedInput {
		// A Stop hook vetoed the reply this turn would have delivered, so the
		// run's result (the hook's text) is the packet's message. Capturing the
		// communicate report here would hand the parent the vetoed reply.
		if strings.TrimSpace(result) == "" {
			a.sess.mu.Lock()
			if reason := a.sess.hookStopReason; reason != "" {
				result = reason
			}
			a.sess.mu.Unlock()
		}
		return a.hookStoppedFinish(result, runErr)
	}
	if hookStopped {
		// The hook ended this run, so its reason IS the result. captureCommunicateReport
		// would replace it with a report the child made on an earlier turn.
		return a.hookStoppedFinish(result, runErr)
	}
	inputs := a.delegateTerminalRunInputs(result, runErr)
	inputs.captureCommunicateReport(a.sess)
	inputs.silentFailure = runDiagnostics
	finish := delegateFinishFromRun(inputs)
	if finish.outcome == delegatestore.OutcomeFailed && a.sess.hasSalvageFromFinalRound() && finish.packet != nil {
		finish.packet.Warnings = appendUniqueStrings(finish.packet.Warnings, delegateSalvagedDraftNote)
	}
	return finish
}

// delegateTerminalRunInputs snapshots everything a terminal packet reports about
// this run except its result text: the descriptor, the run's times, usage,
// worktree and scratch path. It reads no communicate state, so a caller that
// must not report a previous run's reply (a hook-stopped launch on a child that
// already reported) can build its own packet from it.
func (a *subagent) delegateTerminalRunInputs(result string, runErr error) delegateTerminalRunInputs {
	endedAt := a.sess.sclock().Now()
	a.mu.Lock()
	startedAt := a.startedAt
	stoppedByUser := a.userStopRequested
	var descriptor delegatestore.Descriptor
	if a.stableDescriptor != nil {
		descriptor = cloneDelegateStartDescriptor(*a.stableDescriptor)
	}
	a.mu.Unlock()
	inputs := delegateTerminalRunInputs{
		session:          a.sess,
		result:           result,
		runErr:           runErr,
		descriptor:       descriptor,
		startedAt:        startedAt,
		endedAt:          endedAt,
		latestActivityAt: endedAt,
		usage:            cumulativeUsageSnapshot(a.sess.CumulativeUsageSnapshot()),
		stoppedByUser:    stoppedByUser,
	}
	reporter := a.sess
	if controller := a.sess.delegateController; controller != nil {
		controller.mu.Lock()
		for _, live := range controller.live {
			if live != nil && live.runtime == a.sess && !live.activityAt.IsZero() {
				inputs.latestActivityAt = live.activityAt
				break
			}
		}
		if controller.rootRuntime != nil {
			reporter = controller.rootRuntime
		}
		controller.mu.Unlock()
	}
	inputs.worktree = reporter.descriptorWorktreeReport(descriptor, false)
	// SessionScratchDir is a reporting-only accessor (never provisions), so this
	// is safe to read even on an externally cancelled run — it costs nothing and
	// carries no side effect, matching the worktree report above.
	if le, ok := a.sess.currentEnv().(*execenv.LocalExecutionEnvironment); ok {
		inputs.scratchPath = le.SessionScratchDir()
	}
	return inputs
}

// stopHookReplacedReplyNow reports whether a Stop hook vetoed this turn's reply.
func (s *Session) stopHookReplacedReplyNow() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopHookReplacedReply
}

// hookStoppedRun reports whether a SubagentStop continue:false ended this run.
func (a *subagent) hookStoppedRun() bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.hookStopped
}

// hookStoppedFinish is the terminal result of a child run a hook's
// continue:false ended: a SubagentStart stop that kept the launch from
// starting, a SubagentStop stop, or a Stop that vetoed the reply. The hook's
// reason IS the run's result.
//
// runErr is the run's own error, so a stop that followed a provider failure
// still settles failed, cancelled or exhausted. Only a hook that ended a
// healthy run yields a completed outcome.
//
// It deliberately does not read the child's communicate state: a resumed child
// that reported on an earlier run still carries that report, and
// captureCommunicateReport would replace the stop reason with it. For the same
// reason it never reports the earlier run's structured result.
func (a *subagent) hookStoppedFinish(stopReason string, runErr error) delegateFinish {
	inputs := a.delegateTerminalRunInputs(stopReason, runErr)
	inputs.completedWithoutReport = true
	finish := delegateFinishFromRun(inputs)
	if finish.outcome == delegatestore.OutcomeFailed && a.sess.hasSalvageFromFinalRound() && finish.packet != nil {
		finish.packet.Warnings = appendUniqueStrings(finish.packet.Warnings, delegateSalvagedDraftNote)
	}
	return finish
}

// delegateTerminalRunInputs is the immutable run evidence used to construct a
// stable delegate's terminal result. The packet builder consumes this snapshot
// after the run has finished all provider, transcript, and worktree activity.
type delegateTerminalRunInputs struct {
	session      *Session
	result       string
	runErr       error
	communicated bool
	// completedWithoutReport marks a run that completed with the result it
	// carries and no communicate report: a SubagentStart hook's continue:false
	// ends the run before it launches, and the hook's stop reason is its result.
	// Without this, a nil-error run with no report reads as ended_without_report.
	completedWithoutReport  bool
	structuredResult        any
	structuredResultPresent bool
	descriptor              delegatestore.Descriptor
	startedAt               time.Time
	endedAt                 time.Time
	latestActivityAt        time.Time
	usage                   schema.CumulativeUsage
	worktree                *delegateWorktreeReport
	scratchPath             string
	// stoppedByUser: the run was cancelled on request (requestRunCancel), so a
	// cancelled run with nothing to report tells its coordinator so.
	stoppedByUser bool
	// silentFailure is the run's evidence for an ended_without_report
	// terminal record; delegateFinishFromRun attaches it only to that outcome.
	silentFailure *children.RunDiagnostics
}

// captureCommunicateReport keeps the accepted human report and structured value
// paired without changing the generic reply or a failed run's diagnostic text.
func (inputs *delegateTerminalRunInputs) captureCommunicateReport(sess *Session) {
	if sess == nil {
		return
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	settled := sess.communicatedSettledLocked()
	inputs.communicated = settled
	if settled {
		inputs.structuredResult = sess.comm.structured
		inputs.structuredResultPresent = sess.comm.structured != nil
		if inputs.runErr == nil {
			inputs.result = sess.comm.text
		}
	}
}

type delegateTerminalPacketMetadata = delegatetree.TerminalPacketMetadata

type delegateTerminalWorktreeReport = delegatetree.TerminalWorktreeReport

// delegateFinishFromRun constructs the one immutable packet used by
// settlement, crash replay, and owner delivery.
func delegateFinishFromRun(inputs delegateTerminalRunInputs) delegateFinish {
	message := strings.TrimSpace(inputs.result)
	if message == "" && inputs.runErr != nil {
		message = inputs.runErr.Error()
	}
	rawMessage, _ := json.Marshal(message)
	packet := delegatestore.TerminalPacket{
		Kind:    delegatestore.PacketTerminalError,
		Message: rawMessage,
	}
	// A failure's reason says which failure it was; the branches below
	// replace it for a run that reported, exhausted, or was cancelled.
	reason := "ended_without_report"
	if inputs.runErr != nil {
		reason = "run_error"
	}
	finish := delegateFinish{
		outcome:     delegatestore.OutcomeFailed,
		disposition: delegatestore.DispositionTerminalError,
		reason:      reason,
		packet:      &packet,
		endedAt:     inputs.endedAt,
	}
	metadata := delegateTerminalMetadataFromRun(inputs)
	if inputs.runErr == nil && (inputs.communicated || inputs.completedWithoutReport) {
		packet.Kind = delegatestore.PacketReported
		finish.outcome = delegatestore.OutcomeCompleted
		finish.disposition = delegatestore.DispositionReported
		finish.reason = ""
		if inputs.communicated {
			children.CaptureStructuredResult(&packet, inputs.descriptor.ResultSchema, inputs.structuredResult, inputs.structuredResultPresent)
		}
	} else if exhaustion, exhausted := budgetExhaustionFromError(inputs.runErr); exhausted {
		finish.outcome = delegatestore.OutcomeExhausted
		finish.reason = exhaustion.reason()
		finish.exhaustionBudget = delegatestore.ExhaustionBudget(exhaustion.Budget)
		finish.exhaustionLimit = exhaustion.Limit
		resumable := exhaustion.Resumable
		finish.exhaustionResumable = &resumable
		metadata.ExhaustionBudget = finish.exhaustionBudget
		metadata.ExhaustionLimit = exhaustion.Limit
		metadata.ExhaustionResumable = &resumable
	} else if errors.Is(inputs.runErr, context.Canceled) {
		finish.outcome = delegatestore.OutcomeCancelled
		finish.reason = "cancelled"
		if inputs.stoppedByUser && strings.TrimSpace(inputs.result) == "" {
			packet.Message, _ = json.Marshal(delegateUserStopMessage)
		}
	}
	if finish.outcome == delegatestore.OutcomeFailed && inputs.runErr != nil {
		firstLine, _, _ := strings.Cut(strings.TrimSpace(inputs.runErr.Error()), "\n")
		finish.errorText = boundedFinishText(firstLine)
	}
	if finish.reason == "ended_without_report" {
		metadata.SilentFailure = inputs.silentFailure
	}
	metadata.Outcome = finish.outcome
	metadata.Reason = finish.reason
	metadata.Error = finish.errorText
	if raw, err := json.Marshal(metadata); err == nil && string(raw) != "{}" {
		packet.Metadata = raw
	}
	return finish
}

func delegateTerminalMetadataFromRun(inputs delegateTerminalRunInputs) delegateTerminalPacketMetadata {
	metadata := delegateTerminalPacketMetadata{
		Name:              inputs.descriptor.Name,
		Task:              inputs.descriptor.Task,
		Description:       inputs.descriptor.Description,
		AgentType:         inputs.descriptor.AgentType,
		Tools:             append([]string(nil), inputs.descriptor.ToolNameCeiling...),
		RequestedModel:    inputs.descriptor.RequestedModel,
		ResolvedProfileID: inputs.descriptor.ResolvedProfileID,
		ResolvedModel:     inputs.descriptor.ResolvedModel,
		ReasoningEffort:   inputs.descriptor.Config.ReasoningEffort,
	}
	if !inputs.startedAt.IsZero() {
		metadata.RunStartedAt = inputs.startedAt.UTC().Format(time.RFC3339Nano)
	}
	if !inputs.endedAt.IsZero() {
		metadata.RunEndedAt = inputs.endedAt.UTC().Format(time.RFC3339Nano)
	}
	if !inputs.latestActivityAt.IsZero() {
		metadata.LatestActivityAt = inputs.latestActivityAt.UTC().Format(time.RFC3339Nano)
	}
	if inputs.usage != (schema.CumulativeUsage{}) {
		usage := inputs.usage
		metadata.CumulativeUsage = &usage
	}
	if inputs.worktree != nil {
		metadata.Worktree = &delegateTerminalWorktreeReport{
			Path:         inputs.worktree.Path,
			Branch:       inputs.worktree.Branch,
			HeadSHA:      inputs.worktree.HeadSHA,
			Ahead:        inputs.worktree.Ahead,
			Dirty:        inputs.worktree.Dirty,
			Unchanged:    inputs.worktree.Unchanged,
			DisposalHint: inputs.worktree.DisposalHint,
		}
	}
	metadata.ScratchPath = inputs.scratchPath
	return metadata
}

// stopHookOwed reports whether this generation reached a stop the SubagentStop
// hook has not already reviewed. A generation the delegate's own job completion
// woke presents that completion and continues a delegate whose report stands:
// presenting it is not a new stop, so the hook runs again only when the
// generation has something new to review — an assistant turn of its own, a
// report of its own, or a failure. Without that, the completion wakes the
// delegate a second time and a stop-blocking hook decides the same stop twice,
// with nothing in the payload to review.
func (a *subagent) stopHookOwed(ctx context.Context, attentionRow string, reportBefore bool, err error) bool {
	if !strings.HasPrefix(attentionRow, "shell:") || !reportBefore || err != nil {
		return true
	}
	// A draft the reply Stop hook blocked never survives in the transcript, so
	// text the assistant turn still carries is what this generation said. A
	// generation that only acknowledged the completion ends on a tool-only
	// turn, whose text is empty.
	if a.sess.spokeInRun() {
		return true
	}
	// A report of this generation is the lease's own terminal evidence.
	if lease, ok := ctx.Value(delegateRunLeaseContextKey{}).(delegateLease); ok && a.sess.delegateController != nil {
		if decision, decisionErr := a.sess.delegateController.completionDecision(lease); decisionErr == nil && decision == children.UseExistingTerminal {
			return true
		}
	}
	return false
}

func (a *subagent) runSubagentStopHook(ctx context.Context, res string, err error, inputProvenance *provenance.Causal) (string, error) {
	if a.sess == nil || a.sess.hookRunner == nil {
		return res, err
	}
	input := a.sess.hookInput(plugin.HookSubagentStop)
	if err != nil {
		input.Reason = err.Error()
	} else {
		input.Reason = "complete"
	}
	// The matcher target and the input's agent_type are the same value: the type
	// SubagentStart reported for this child, normalized once by
	// subagentHookAgentType so neither can be empty.
	agentType := subagentHookAgentType(a.agentTypeName(), "")
	input.AgentType = agentType
	// stop_hook_active is always false here. Claude sets it when a Stop-type hook
	// is dispatched again after its own block; a SubagentStop block is surfaced
	// as the run's next input from inside this same dispatch (the caller never
	// dispatches the hook twice), so no continuation dispatch exists to report.
	// The field is still present, as false, so a hook reading it sees Claude's
	// type rather than an absence.
	stopHookActive := false
	input.StopHookActive = &stopHookActive
	// last_assistant_message is the child's last ASSISTANT turn, which is what
	// the child said. The delivered report is not the same thing: a run that
	// ends on a nudge or an empty result can deliver text that no assistant turn
	// carries.
	input.LastAssistantMessage = a.lastAssistantText()
	stopResult := a.sess.hookRunner.RunSubagentStopFor(a.sess.apiLogContext(ctx), input, agentType)
	for _, m := range stopResult.ModelContext {
		if steerErr := a.sess.deliverHookContext(m); steerErr != nil {
			return res, errors.Join(err, steerErr)
		}
	}
	for _, m := range stopResult.UserMessages {
		a.sess.deliverHookUserMessage(m)
	}
	// continue:false ends the child run instead of starting a continuation. A
	// block asks the child to keep working; a stop says the action itself is
	// over, so it wins over a block and its reason becomes the run's result —
	// the same value a completed run reports, so no model turn follows for the
	// hook's own reason. The run's error is returned unchanged: a stop ends the
	// run, it does not launder a failed one into a completed one.
	if stopResult.Stopped {
		reason := a.sess.hookStopText(stopResult.StopReason, "SubagentStop hook stopped this run")
		a.sess.deliverHookUserMessage(reason)
		a.mu.Lock()
		a.hookStopped = true
		a.mu.Unlock()
		return reason, err
	}
	if stopResult.Blocked || len(stopResult.ModelContext) != 0 || len(stopResult.UserMessages) != 0 {
		if lease, stableRun := ctx.Value(delegateRunLeaseContextKey{}).(delegateLease); stableRun && a.sess.delegateController != nil {
			if escalationErr := a.sess.delegateController.escalateCompletionRequirement(lease); escalationErr != nil {
				return res, errors.Join(err, escalationErr)
			}
		}
	}
	if !stopResult.Blocked {
		return res, err
	}
	if a.sess.hookStoppedTheInput() {
		// The continuation below starts a user-input turn, whose per-turn reset
		// clears the stopped marker, so a SessionStart stop would stop applying
		// and the original assignment would reach the model.
		return res, err
	}
	reason := strings.TrimSpace(stopResult.BlockReason)
	if reason == "" {
		reason = "SubagentStop hook blocked completion. Continue and address the hook feedback before stopping."
	}
	return a.sess.processInputWithProvenance(ctx, reason, nil, inputProvenance)
}

// lastAssistantText is the child's most recent ASSISTANT turn text, or "" when
// it has none. It is SubagentStop's last_assistant_message.
func (a *subagent) lastAssistantText() string {
	if a == nil || a.sess == nil {
		return ""
	}
	turn, ok := a.sess.hydrateResidentTurn(true, func(t schema.Turn) bool { return t.Kind == schema.TurnAssistant })
	if !ok {
		return ""
	}
	return turn.Message.Text()
}

func (a *subagent) followUpProvenance(inputProvenance *provenance.Causal) *provenance.Causal {
	if a == nil || a.sess == nil {
		return provenance.Clone(inputProvenance)
	}
	return provenance.Union(inputProvenance, a.sess.activeCausalProvenance(), a.sess.completedCausalProvenance())
}

func (a *subagent) resultSnapshotLocked() subagentResult {
	output := a.result
	if strings.TrimSpace(output) == "" && a.err != nil {
		output = a.err.Error()
	}
	return subagentResult{
		AgentID:       a.id,
		Status:        a.status,
		Closed:        a.closed,
		Output:        output,
		Success:       a.status == SubagentCompleted,
		TurnsUsed:     a.turnsUsed,
		TranscriptRef: bucketref.RefFor("", a.sess.ID()),
	}
}
