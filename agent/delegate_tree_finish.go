package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/runetrim"
)

const delegateFinishReasonLimit = 512

// cutFinishText bounds text a finish records to delegateFinishReasonLimit
// bytes, cutting at a rune boundary so the journal and the wire never carry
// half a character.
func cutFinishText(text string) string {
	return runetrim.Cut(text, delegateFinishReasonLimit)
}

// boundedFinishText is a finish's reason or error as recorded: trimmed, then
// bounded (cutFinishText).
func boundedFinishText(text string) string {
	return cutFinishText(strings.TrimSpace(text))
}

type delegateSupervisionBoundary uint8

const (
	delegateSupervisionProceed delegateSupervisionBoundary = iota
	delegateSupervisionContinue
	delegateSupervisionSuppress
)

type delegateSettlementMode uint8

const (
	delegateSettlementOrdinary delegateSettlementMode = iota
	delegateSettlementTerminal
)

type delegateSettlementClaim struct {
	token         uint64
	lease         delegateLease
	mode          delegateSettlementMode
	ready         <-chan struct{}
	runErrorKnown bool
	runErr        error
}

// SupervisionBoundary linearizes pending-steer and stop precedence before
// ordinary nudge and hook work begins outside the controller mutex.
func (c *delegateTreeController) SupervisionBoundary(lease delegateLease, mode delegateSettlementMode) (delegateSupervisionBoundary, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	decision := c.reduceSupervisionBoundaryIntent(finishIntent{lease: lease, mode: mode})
	return decision.boundary, decision.err
}

// supervisionSuppressedLocked reports whether ordinary supervision must be suppressed
// (controller closing, generation stopping or stop-pending, or recovery required).
// The not-running/not-ready path (errDelegateTargetBusy) is not part of this predicate.
// Caller holds c.mu.
func (c *delegateTreeController) supervisionSuppressedLocked(aggregate *delegatestore.Aggregate, live *delegateLiveState) bool {
	return c.closing || aggregate.Phase == delegatestore.PhaseStopping || aggregate.PendingStopSeq != 0 || live.recoveryRequired
}

// BeginSettlement makes the final pending-steer decision and fences new work
// while the runtime performs its last cleanup and samples terminal evidence.
func (c *delegateTreeController) BeginSettlement(lease delegateLease) (*delegateSettlementClaim, bool, error) {
	return c.BeginFinalization(lease, delegateSettlementOrdinary)
}

// BeginFinalization fences new runtime work and joins any quiet-attention write
// that was already admitted for the exact generation. Only ordinary
// finalization arbitrates pending steering.
func (c *delegateTreeController) BeginFinalization(lease delegateLease, mode delegateSettlementMode) (*delegateSettlementClaim, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	decision := c.reduceBeginFinalizationIntent(finishIntent{lease: lease, mode: mode})
	return decision.claim, decision.continued, decision.err
}

// BeginRunFinalization binds the sampled run error to the exact settlement
// claim. Packetless no-action authority requires this fact to be known and nil;
// generic controller callers cannot obtain that authority through a claim whose
// run result was not supplied.
func (c *delegateTreeController) BeginRunFinalization(lease delegateLease, mode delegateSettlementMode, runErr error) (*delegateSettlementClaim, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	decision := c.reduceBeginFinalizationIntent(finishIntent{lease: lease, mode: mode, runErrorKnown: true, runErr: runErr})
	return decision.claim, decision.continued, decision.err
}

func (c *delegateTreeController) CompleteSettlement(claim *delegateSettlementClaim, supplied *delegatestore.TerminalPacket) (delegateMutationPlans, error) {
	c.mu.Lock()
	plans, cancel, err := c.executeFinishDecisionLocked(c.reduceCompleteSettlementIntent(finishIntent{claim: claim, packet: supplied}))
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return plans, err
}

func (c *delegateTreeController) AttentionResolutionsForFinalization(claim *delegateSettlementClaim) (delegateMutationPlans, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	decision := c.reduceAttentionResolutionsIntent(finishIntent{claim: claim})
	if decision.err != nil {
		return delegateMutationPlans{}, decision.err
	}
	return delegateMutationPlans{
		attention:             decision.attentionPlans,
		attentionFinalization: claim,
	}, nil
}

// prepareNoAction binds the run's ordinary terminal fallback to the exact
// eligible attention claim before process-local terminal state is published.
// The claim stays live so only FinishNoAction can consume this authority.
func (c *delegateTreeController) prepareNoAction(claim *delegateSettlementClaim, fallback delegateFinish) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	decision := c.reducePrepareNoActionIntent(finishIntent{claim: claim, finish: fallback})
	return decision.recorded, decision.err
}

func (c *delegateTreeController) noActionBaseEligibleLocked(aggregate *delegatestore.Aggregate, live *delegateLiveState) bool {
	return aggregate.Trigger == delegatestore.TriggerAttention && aggregate.PreparedTerminal == nil &&
		!live.recoveryRequired && live.binding.ready && len(live.attentionIDs) == 0
}

func noActionEvidenceEligible(evidence *delegateGenerationEvidence) bool {
	return evidence != nil && evidence.requirement == delegateCompletionAttentionOnly &&
		evidence.outcome == delegateCompletionOutcomeAttentionNoAction && !evidence.terminalSeen
}

// RequireFinalizationRecovery latches an exact finalization whose external
// attention persistence failed. The claim remains fenced until a durable stop
// can atomically close the open generation and then discard pending attention.
func (c *delegateTreeController) RequireFinalizationRecovery(claim *delegateSettlementClaim) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	decision := c.reduceRequireFinalizationRecoveryIntent(finishIntent{claim: claim})
	return decision.err
}

// ReportFinalizationQuiesced releases only the process-local runner fence for
// the exact generation and resident runtime. Durable recovery authority remains
// latched until reconciliation closes or repairs that generation. It is also
// the finalization's release: the delegate takes its next start from here.
func (c *delegateTreeController) ReportFinalizationQuiesced(lease delegateLease, runtime *Session) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	// The finished generation's lease is no longer exact here, so the
	// finalizing runtime is released by identity before the lease check.
	if live := c.live[lease.delegateID]; live != nil && live.finalizing != nil && live.finalizing.runtime == runtime && live.finalizing.generation == lease.generation {
		c.releaseFinalizationLocked(live)
	}
	decision := c.reduceReportQuiescedIntent(finishIntent{lease: lease, runtime: runtime, stalePolicy: finishStaleSwallow})
	return decision.err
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
			disposition:   delegateAttentionConsumed,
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
	if live == nil || live.binding == nil || live.binding.lease != claim.lease {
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
	if live.finalizing != nil && live.finalizing.runtime != runtime {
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
	if err != nil || live.binding.runtime != runtime || !live.finalizationRecoveryRequired ||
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
// drive here, except for a barred delegate, which the drive would only refuse.
// The caller holds c.mu, and the drive re-enters the controller, so the wake
// runs on its own goroutine.
//
// A job-tree drain also waits for a delegate while it finalizes (see
// subagentActive), and the release can be the last thing it waits for. Only a
// session above the delegate waits for it, so only those drains are woken.
func (c *delegateTreeController) releaseFinalizationLocked(live *delegateLiveState) {
	finalizing := live.finalizing
	if finalizing == nil {
		return
	}
	close(finalizing.released)
	live.finalizing = nil
	if aggregate := c.durable[finalizing.delegateID]; aggregate != nil && len(aggregate.PendingAttention) != 0 && c.runBarLocked(finalizing.delegateID) == nil {
		if root := c.rootRuntime; root != nil {
			go root.notify()
		}
	}
	for aggregate := c.durable[finalizing.delegateID]; aggregate != nil; {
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
func (c *delegateTreeController) finalizingLocked(delegateID string) *delegateFinalization {
	live := c.live[delegateID]
	if live == nil || live.finalizing == nil || live.finalizing.runtime != live.runtime {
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
	if live := c.live[intent.lease.delegateID]; live != nil && live.binding != nil && live.binding.lease == intent.lease {
		runtime = live.binding.runtime
	}
	decision := c.reduceGenerationFinishIntent(intent)
	plans, cancel, err := c.executeFinishDecisionLocked(decision)
	if err == nil && runtime != nil && decision.releaseGeneration && decision.events != nil {
		if live := c.live[intent.lease.delegateID]; live != nil {
			c.releaseFinalizationLocked(live)
			live.finalizing = &delegateFinalization{
				delegateID: intent.lease.delegateID,
				runtime:    runtime,
				generation: intent.lease.generation,
				released:   make(chan struct{}),
			}
		}
	}
	return plans, cancel, err
}

func (c *delegateTreeController) FinishGeneration(lease delegateLease, finish delegateFinish) (delegateMutationPlans, error) {
	c.mu.Lock()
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
	noAction := c.reduceNoActionFinishIntent(finishIntent{claim: claim})
	if noAction.err != nil {
		c.mu.Unlock()
		return delegateMutationPlans{}, noAction.err
	}
	noAction.finish.holdAttentionID = holdAttentionID
	plans, cancel, err := c.finishGenerationLocked(finishIntent{
		lease:              claim.lease,
		finish:             noAction.finish,
		authorizedNoAction: true,
	})
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return plans, err
}

func cloneDelegateFinish(finish delegateFinish) delegateFinish {
	cloned := finish
	if finish.exhaustionResumable != nil {
		resumable := *finish.exhaustionResumable
		cloned.exhaustionResumable = &resumable
	}
	if finish.packet != nil {
		packet := cloneDelegateTerminalPacket(*finish.packet)
		cloned.packet = &packet
	}
	return cloned
}

func delegateFinishMetadataEvents(events []delegatestore.Event, lease delegateLease, finish delegateFinish, outcome delegatestore.OutcomeStatus, reason string) []delegatestore.Event {
	if outcome == delegatestore.OutcomeFailed && finish.errorText != "" {
		for i := range events {
			if events[i].RunFinished != nil {
				events[i].RunFinished.Outcome.Error = finish.errorText
			}
		}
	}
	if outcome != delegatestore.OutcomeExhausted {
		return events
	}
	for i := range events {
		if events[i].RunFinished == nil {
			continue
		}
		events[i].RunFinished.Outcome.ExhaustionBudget = finish.exhaustionBudget
		events[i].RunFinished.Outcome.ExhaustionLimit = finish.exhaustionLimit
		if finish.exhaustionResumable != nil {
			resumable := *finish.exhaustionResumable
			events[i].RunFinished.Outcome.Resumable = &resumable
		}
	}
	if finish.exhaustionResumable != nil && !*finish.exhaustionResumable {
		events = append(events, delegatestore.Event{
			Kind:       delegatestore.EventDelegateResumabilityClosed,
			DelegateID: lease.delegateID,
			ResumabilityClosed: &delegatestore.ResumabilityClosed{
				Reason: reason,
			},
		})
	}
	return events
}

func (c *delegateTreeController) generationFinishedPlansLocked(lease delegateLease, deliveryID string) (delegateMutationPlans, context.CancelFunc) {
	c.releaseSettlementClaimsForLeaseLocked(lease)
	untrackStopLocked(c, func(s *delegateStopState) map[delegateLease]struct{} { return s.active }, lease)
	cancel := c.releaseGenerationLocked(lease)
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
	return delegatestore.Event{
		Kind:       delegatestore.EventDelegateRunFinished,
		DelegateID: lease.delegateID,
		RunFinished: &delegatestore.RunFinished{
			Generation: lease.generation,
			Outcome: delegatestore.Outcome{
				Status:  outcome,
				Reason:  reason,
				EndedAt: endedAt,
			},
			Disposition: disposition,
			DeliveryID:  deliveryID,
			Packet:      packet,
		},
	}
}

func delegateDeliveryID(delegateID string, generation uint64) string {
	return delegateID + "/delivery/" + strconv.FormatUint(generation, 10)
}

func delegateMissingTerminalPacket() delegatestore.TerminalPacket {
	return delegateTerminalErrorPacket("delegate completed without an accepted communicate result")
}

// delegateStoppedTerminalPacket is the packet a parent's stop settles when the
// run left none. Its metadata carries the same outcome and reason as the
// RunFinished event it rides (stoppedGenerationFinishEvent), so the owner's
// delegate-notification frame says the subagent was stopped instead of
// leaving clients to read a bare terminal_error as a failure.
func delegateStoppedTerminalPacket() delegatestore.TerminalPacket {
	packet := delegateTerminalErrorPacket("stopped by parent")
	// Marshal cannot fail on a struct of strings.
	packet.Metadata, _ = json.Marshal(delegateTerminalPacketMetadata{
		Outcome: delegatestore.OutcomeStopped,
		Reason:  delegatestore.ReasonStoppedByParent,
	})
	return packet
}

// delegateStoppedRunPacket is the packet a parent's stop settles over a run
// that reported before the stop landed. The report — its message, structured
// result, warnings and evidence metadata — is kept; only the outcome and
// reason are restamped as stopped, so the owner's frame reads the stop instead
// of the report's own "completed". The kind becomes terminal_error to match
// the stop finish's disposition, which also stops the fold (applyRunFinished)
// from replacing it with its bare stop literal (#3114). A packet the run
// already ended as is cloned untouched.
func delegateStoppedRunPacket(packet delegatestore.TerminalPacket) delegatestore.TerminalPacket {
	stopped := cloneDelegateTerminalPacket(packet)
	if stopped.Kind != delegatestore.PacketReported {
		return stopped
	}
	stopped.Kind = delegatestore.PacketTerminalError
	// Rewrite only the outcome and reason so every other key the run wrote —
	// name, task, worktree, scratch path, and any key this build does not know
	// — survives. Malformed metadata cannot come from this process's own
	// packets; a fresh stamp is still the right fallback if it somehow does.
	metadata := map[string]json.RawMessage{}
	if len(stopped.Metadata) > 0 {
		if err := json.Unmarshal(stopped.Metadata, &metadata); err != nil {
			metadata = map[string]json.RawMessage{}
		}
	}
	// JSON null is valid terminal-packet metadata and unmarshals to a nil map;
	// the assignments below would panic on it.
	if metadata == nil {
		metadata = map[string]json.RawMessage{}
	}
	metadata["outcome"], _ = json.Marshal(delegatestore.OutcomeStopped)
	metadata["reason"], _ = json.Marshal(delegatestore.ReasonStoppedByParent)
	if raw, err := json.Marshal(metadata); err == nil {
		stopped.Metadata = raw
	}
	return stopped
}

func delegateIsMissingTerminalPacket(packet delegatestore.TerminalPacket) bool {
	want := delegateMissingTerminalPacket()
	return packet.Kind == want.Kind &&
		string(packet.Message) == string(want.Message) &&
		len(packet.StructuredResult) == 0 &&
		packet.StructuredResultValid == nil &&
		packet.StructuredResultReason == "" &&
		len(packet.Warnings) == 0 &&
		len(packet.Metadata) == 0
}

func delegateTerminalErrorPacket(reason string) delegatestore.TerminalPacket {
	message := reason
	if message == "" {
		message = "delegate generation ended before reporting a result"
	}
	raw, _ := json.Marshal(cutFinishText(message))
	return delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError, Message: raw}
}

func delegatePacketDisposition(packet delegatestore.TerminalPacket) delegatestore.RunDisposition {
	if packet.Kind == delegatestore.PacketReported {
		return delegatestore.DispositionReported
	}
	return delegatestore.DispositionTerminalError
}

func delegatePreparedFinish(packet delegatestore.TerminalPacket) delegateFinish {
	finish := delegateFinish{outcome: delegatestore.OutcomeFailed, disposition: delegatestore.DispositionTerminalError, reason: "terminal_error"}
	if packet.Kind == delegatestore.PacketReported {
		finish = delegateFinish{outcome: delegatestore.OutcomeCompleted, disposition: delegatestore.DispositionReported}
	}
	if delegateIsMissingTerminalPacket(packet) {
		return delegateFinish{outcome: delegatestore.OutcomeFailed, disposition: delegatestore.DispositionTerminalError, reason: "missing_terminal"}
	}
	if len(packet.Metadata) == 0 {
		return finish
	}
	var metadata delegateTerminalPacketMetadata
	if err := json.Unmarshal(packet.Metadata, &metadata); err != nil {
		return finish
	}
	if endedAt, err := time.Parse(time.RFC3339Nano, metadata.RunEndedAt); err == nil {
		finish.endedAt = endedAt
	}
	if packet.Kind == delegatestore.PacketReported {
		return finish
	}
	switch metadata.Outcome {
	case delegatestore.OutcomeCancelled:
		if metadata.Reason == "cancelled" {
			finish.outcome = delegatestore.OutcomeCancelled
			finish.reason = metadata.Reason
		}
		return finish
	case delegatestore.OutcomeFailed:
		if reason := boundedFinishText(metadata.Reason); reason != "" {
			finish.reason = reason
		}
		finish.errorText = boundedFinishText(metadata.Error)
		return finish
	case delegatestore.OutcomeExhausted:
	default:
		return finish
	}
	if metadata.ExhaustionLimit <= 0 || metadata.ExhaustionResumable == nil {
		return finish
	}
	resumable := *metadata.ExhaustionResumable
	switch metadata.ExhaustionBudget {
	case delegatestore.ExhaustionBudgetToolRounds:
		if !resumable {
			return finish
		}
		finish.reason = "tool_round_budget_exhausted"
	case delegatestore.ExhaustionBudgetServerContinuations:
		if !resumable {
			return finish
		}
		finish.reason = "server_continuation_budget_exhausted"
	case delegatestore.ExhaustionBudgetTurns:
		if resumable {
			return finish
		}
		finish.reason = "turn_budget_exhausted"
	default:
		return finish
	}
	finish.outcome = delegatestore.OutcomeExhausted
	finish.exhaustionBudget = metadata.ExhaustionBudget
	finish.exhaustionLimit = metadata.ExhaustionLimit
	finish.exhaustionResumable = &resumable
	return finish
}

func cloneDelegateTerminalPacket(packet delegatestore.TerminalPacket) delegatestore.TerminalPacket {
	clone := packet
	clone.Message = append(json.RawMessage(nil), packet.Message...)
	clone.StructuredResult = append(json.RawMessage(nil), packet.StructuredResult...)
	clone.Warnings = append([]string(nil), packet.Warnings...)
	clone.Metadata = append(json.RawMessage(nil), packet.Metadata...)
	if packet.StructuredResultValid != nil {
		valid := *packet.StructuredResultValid
		clone.StructuredResultValid = &valid
	}
	return clone
}
