package agent

import (
	"context"
	"errors"
	"time"

	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/supervision/children"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	"primeradiant.com/evener/agent/provenance"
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
		packet := cloneDelegateTerminalPacket(*f.packet)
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

func delegateRunFinishedEvent(lease delegateLease, outcome delegatestore.OutcomeStatus, disposition delegatestore.RunDisposition, reason string, endedAt time.Time, deliveryID string, packet *delegatestore.TerminalPacket) delegatestore.Event {
	return delegatetree.RunFinishedEvent(delegateLeaseToCore(lease), outcome, disposition, reason, endedAt, deliveryID, packet)
}
func delegateDeliveryID(delegateID string, generation uint64) string {
	return delegatetree.DeliveryID(delegateID, generation)
}
func delegateMissingTerminalPacket() delegatestore.TerminalPacket {
	return delegatetree.MissingTerminalPacket()
}
func delegateStoppedTerminalPacket() delegatestore.TerminalPacket {
	return delegatetree.StoppedTerminalPacket()
}
func delegateStoppedRunPacket(packet delegatestore.TerminalPacket) delegatestore.TerminalPacket {
	return delegatetree.StoppedRunPacket(packet)
}
func delegateIsMissingTerminalPacket(packet delegatestore.TerminalPacket) bool {
	return delegatetree.IsMissingTerminalPacket(packet)
}
func delegateTerminalErrorPacket(reason string) delegatestore.TerminalPacket {
	return delegatetree.TerminalErrorPacket(reason)
}
func delegatePacketDisposition(packet delegatestore.TerminalPacket) delegatestore.RunDisposition {
	return delegatetree.PacketDisposition(packet)
}
func delegatePreparedFinish(packet delegatestore.TerminalPacket) delegateFinish {
	return delegateFinishFromCore(delegatetree.PreparedFinish(packet))
}
func cloneDelegateTerminalPacket(packet delegatestore.TerminalPacket) delegatestore.TerminalPacket {
	return delegatetree.CloneTerminalPacket(packet)
}
