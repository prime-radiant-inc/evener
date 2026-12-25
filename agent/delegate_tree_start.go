package agent

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/identifier"
)

type delegateCapacityKind uint8

const (
	delegateTurnCapacity delegateCapacityKind = iota
	delegateDriveCapacity
)

type delegateStartReservation struct {
	delegateID     string
	descriptor     delegatestore.Descriptor
	transcriptPath string
	worktreePath   string
}

type delegateStartRecord struct {
	receipt        *delegateStartReservation
	token          uint64
	delegateID     string
	generation     uint64
	trigger        delegatestore.RunTrigger
	capacityKind   delegateCapacityKind
	ctx            context.Context
	cancel         context.CancelFunc
	create         bool
	descriptor     delegatestore.Descriptor
	transcriptPath string
	worktreePath   string
	runtime        *Session
	attentionID    string
	// queueAttentionOnCommit marks a recovered legacy owed attention claim
	// whose identity a pre-queue journal never carried. The start commit queues
	// it in the same batch that opens the generation, so the journal governs
	// its later resolution, hold, or transient-failure retry even though the
	// transcript still carries the old consumed marker.
	queueAttentionOnCommit bool
	waiter                 *delegateInlineWaiter
	inlineOnly             bool
	ownerCellID            string
	ownerCallID            string
	done                   chan struct{}
}

type delegateStartCommit struct {
	lease          delegateLease
	plan           delegateUpdatePlan
	ctx            context.Context
	descriptor     delegatestore.Descriptor
	startedAt      time.Time
	transcriptPath string
	worktreePath   string
}

type delegateFinish struct {
	outcome             delegatestore.OutcomeStatus
	disposition         delegatestore.RunDisposition
	reason              string
	errorText           string
	packet              *delegatestore.TerminalPacket
	endedAt             time.Time
	exhaustionBudget    delegatestore.ExhaustionBudget
	exhaustionLimit     int
	exhaustionResumable *bool
	// cause is the producing run's lineage, registered as the cause of the
	// report this finish queues. It rides the finish rather than the delivery
	// plan because a report queued behind an undelivered head gets no plan.
	cause delegateCause
	// holdAttentionID is the accepted trigger this run never presented. A stop
	// finish holds it in the same atomic batch that records the outcome, so a
	// journal that accepts the outcome cannot leave the row unheld for the next
	// drive to relaunch. Empty means no hold belongs to this finish.
	holdAttentionID string
}

type delegateCommittedStartFailureDisposition uint8

const (
	delegateCommittedStartFailureStopWon delegateCommittedStartFailureDisposition = iota + 1
	delegateCommittedStartFailureAppendFailed
)

type delegateCommittedStartFailureError struct {
	disposition delegateCommittedStartFailureDisposition
	cause       error
}

func (e *delegateCommittedStartFailureError) Error() string {
	return e.cause.Error()
}

func (e *delegateCommittedStartFailureError) Unwrap() error {
	return e.cause
}

func committedStartFailureDisposition(err error) delegateCommittedStartFailureDisposition {
	if failure, ok := errors.AsType[*delegateCommittedStartFailureError](err); ok {
		return failure.disposition
	}
	return 0
}

type delegateInputClaim struct {
	lease delegateLease
	token uint64
}

func (c *delegateTreeController) ReserveCreate(actor delegateActor, descriptor delegatestore.Descriptor) (*delegateStartReservation, error) {
	retirementRelease, retirementErr := c.beginRetirementMutation()
	if retirementErr != nil {
		return nil, retirementErr
	}
	defer retirementRelease()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return nil, errDelegateTargetBusy
	}
	parentID := ""
	if actor.lease == nil {
		if actor.rootSessionID != c.rootSessionID {
			return nil, errDelegateNotControllable
		}
	} else {
		if _, _, err := c.admitLeaseLocked(*actor.lease, delegatestore.PhaseRunning); err != nil {
			return nil, err
		}
		parentID = actor.lease.delegateID
	}
	if c.laneHandoffCoversLocked(parentID) {
		return nil, errDelegateTargetBusy
	}
	if strings.TrimSpace(descriptor.Task) == "" || strings.TrimSpace(descriptor.AgentType) == "" || !descriptor.Resumable {
		return nil, errDelegateTargetBusy
	}
	if len(descriptor.ResultSchema) > 0 && !json.Valid(descriptor.ResultSchema) {
		return nil, errDelegateTargetBusy
	}
	if !c.reserveCapacityLocked(delegateTurnCapacity) {
		return nil, errTreeAtCapacity
	}
	delegateID := c.newDelegateID()
	childSessionID := identifier.MustNewSessionID()
	descriptor.ParentDelegateID = parentID
	descriptor.OwnerSessionID = c.rootSessionID
	descriptor.ChildSessionID = childSessionID
	descriptor.TranscriptRef = encodeRef("", childSessionID)
	worktreePath := ""
	if descriptor.Isolation == "worktree" {
		worktreeRoot := strings.TrimSpace(descriptor.WorkingDir)
		if worktreeRoot == "" {
			worktreeRoot = c.worktreeRoot
		}
		worktreePath = filepath.Join(worktreeRoot, delegateID)
		descriptor.WorkingDir = worktreePath
	}
	ctx, cancel := context.WithCancel(context.Background())
	c.nextToken++
	transcriptPath := schema.SessionTranscriptPath(c.stateDir, childSessionID)
	storedDescriptor := cloneDelegateStartDescriptor(descriptor)
	reservation := &delegateStartReservation{
		delegateID:     delegateID,
		descriptor:     cloneDelegateStartDescriptor(storedDescriptor),
		transcriptPath: transcriptPath,
		worktreePath:   worktreePath,
	}
	record := &delegateStartRecord{
		receipt:        reservation,
		token:          c.nextToken,
		delegateID:     delegateID,
		generation:     1,
		trigger:        delegatestore.TriggerInitial,
		capacityKind:   delegateTurnCapacity,
		ctx:            ctx,
		cancel:         cancel,
		create:         true,
		descriptor:     storedDescriptor,
		transcriptPath: transcriptPath,
		worktreePath:   worktreePath,
		done:           make(chan struct{}),
	}
	c.reservations[record.token] = record
	c.evidenceVersion++
	return reservation, nil
}

// markReservationInlineOnly stamps generation-scoped inline ownership metadata
// onto an uncommitted start reservation so CommitStart persists it on the
// generation's RunStarted event without tainting the durable Descriptor.
func (c *delegateTreeController) markReservationInlineOnly(reservation *delegateStartReservation, cellID, outerCallID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return errDelegateTargetBusy
	}
	record, err := c.reservationRecordLocked(reservation)
	if err != nil {
		return err
	}
	record.inlineOnly = true
	record.ownerCellID = cellID
	record.ownerCallID = outerCallID
	return nil
}

// ReserveAttention trusts attentionID only after its caller has folded the
// receiver transcript outside c.mu. The locked work authenticates the exact
// resident runtime and reserves drive capacity; it performs no transcript I/O.
func (c *delegateTreeController) ReserveAttention(runtime *Session, attentionID string) (*delegateStartReservation, error) {
	release, err := c.beginRetirementMutation()
	if err != nil {
		return nil, err
	}
	defer release()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return nil, errDelegateTargetBusy
	}
	if runtime == nil {
		return nil, errDelegateStaleLease
	}
	delegateID, live, err := c.runtimeOwnerLocked(runtime)
	if err != nil {
		return nil, err
	}
	if live == nil {
		return nil, errDelegateStaleLease
	}
	aggregate := c.durable[delegateID]
	if attentionID == "" || aggregate == nil {
		return nil, errDelegateTargetBusy
	}
	for _, record := range c.reservations {
		if record.delegateID != delegateID {
			continue
		}
		if record.trigger == delegatestore.TriggerAttention && record.runtime == runtime && record.attentionID == attentionID {
			return record.receipt, nil
		}
		return nil, errDelegateTargetBusy
	}
	if !c.delegateAttentionWakeEligibleLocked(delegateID) || c.hasDeliveryWorkForOwnerLocked(delegateID) {
		return nil, errDelegateTargetBusy
	}
	if blocked, _ := c.ancestorFenceLocked(aggregate.Descriptor.ParentDelegateID); blocked {
		return nil, errDelegateTargetBusy
	}
	if c.laneHandoffCoversLocked(delegateID) {
		return nil, errDelegateTargetBusy
	}
	// The drive picked attentionID before taking this lock; a stop admitted
	// since may have discarded or held the row. Reserve only a row the journal
	// still lists unheld, so a stale selection cannot pin a dead identity.
	if _, queued := c.delegateAttentionUnheldIDsLocked(delegateID)[attentionID]; !queued {
		return nil, errDelegateTargetBusy
	}
	return c.reserveAttentionStartLocked(aggregate, attentionID, aggregate.Generation+1, runtime)
}

// reserveOwedAttentionStart is bootstrap-only admission for a consumed marker
// whose nonzero generation is absent from the delegate journal. The transcript
// has already made the acceptance durable, so the reservation launches the
// generation that presents the report; the store row is queued by the ordinary
// drive when the resumed run settles.
func (c *delegateTreeController) reserveOwedAttentionStart(delegateID, attentionID string, generation uint64) (*delegateStartReservation, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing || delegateID == "" || attentionID == "" || generation == 0 || c.stop != nil || c.reclamationCoversLocked(delegateID) {
		return nil, errDelegateTargetBusy
	}
	aggregate := c.durable[delegateID]
	if aggregate == nil || aggregate.Phase != delegatestore.PhaseIdle || !aggregate.Resumable || aggregate.PendingStopSeq != 0 || aggregate.Generation+1 != generation {
		return nil, errDelegateTargetBusy
	}
	if blocked, _ := c.ancestorFenceLocked(aggregate.Descriptor.ParentDelegateID); blocked {
		return nil, errDelegateTargetBusy
	}
	if c.laneHandoffCoversLocked(delegateID) {
		return nil, errDelegateTargetBusy
	}
	for _, record := range c.reservations {
		if record.delegateID == delegateID {
			return nil, errDelegateTargetBusy
		}
	}
	if c.hasDeliveryWorkForOwnerLocked(delegateID) {
		return nil, errDelegateTargetBusy
	}
	reservation, err := c.reserveAttentionStartLocked(aggregate, attentionID, generation, nil)
	if err != nil {
		return nil, err
	}
	if record, recordErr := c.reservationRecordLocked(reservation); recordErr == nil && record != nil {
		record.queueAttentionOnCommit = !aggregateHasPendingAttention(aggregate, attentionID)
	}
	return reservation, nil
}

func aggregateHasPendingAttention(aggregate *delegatestore.Aggregate, attentionID string) bool {
	if aggregate == nil {
		return false
	}
	for _, row := range aggregate.PendingAttention {
		if row.AttentionID == attentionID {
			return true
		}
	}
	return false
}

func (c *delegateTreeController) reserveAttentionStartLocked(aggregate *delegatestore.Aggregate, attentionID string, generation uint64, runtime *Session) (*delegateStartReservation, error) {
	if !c.reserveCapacityLocked(delegateDriveCapacity) {
		return nil, errTreeAtCapacity
	}
	delegateID := aggregate.DelegateID
	descriptor := cloneDelegateStartDescriptor(aggregate.Descriptor)
	transcriptPath := schema.SessionTranscriptPath(c.stateDir, descriptor.ChildSessionID)
	worktreePath := ""
	if descriptor.Isolation == "worktree" {
		worktreePath = descriptor.WorkingDir
	}
	ctx, cancel := context.WithCancel(context.Background())
	c.nextToken++
	reservation := &delegateStartReservation{
		delegateID:     delegateID,
		descriptor:     cloneDelegateStartDescriptor(descriptor),
		transcriptPath: transcriptPath,
		worktreePath:   worktreePath,
	}
	record := &delegateStartRecord{
		receipt:        reservation,
		token:          c.nextToken,
		delegateID:     delegateID,
		generation:     generation,
		trigger:        delegatestore.TriggerAttention,
		capacityKind:   delegateDriveCapacity,
		ctx:            ctx,
		cancel:         cancel,
		descriptor:     descriptor,
		transcriptPath: transcriptPath,
		worktreePath:   worktreePath,
		runtime:        runtime,
		attentionID:    attentionID,
		done:           make(chan struct{}),
	}
	c.reservations[record.token] = record
	c.evidenceVersion++
	return reservation, nil
}

func (c *delegateTreeController) AttachRuntime(lease delegateLease, runtime *Session) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return errDelegateTargetBusy
	}
	if c.laneHandoffCoversLocked(lease.delegateID) {
		return errDelegateTargetBusy
	}
	aggregate, live, err := c.exactLeaseLocked(lease)
	if err != nil {
		return err
	}
	if runtime == nil || aggregate.Phase != delegatestore.PhaseRunning || aggregate.PendingStopSeq != 0 || live.recoveryRequired || live.binding.ready && aggregate.Trigger != delegatestore.TriggerAttention {
		return errDelegateTargetBusy
	}
	if live.runtime != nil && live.runtime != runtime || live.binding.runtime != nil && live.binding.runtime != runtime {
		return errDelegateTargetBusy
	}
	ownerID, _, err := c.runtimeOwnerLocked(runtime)
	if err != nil || ownerID != "" && ownerID != lease.delegateID {
		return errDelegateTargetBusy
	}
	c.setResidentRuntimeLocked(live, runtime)
	live.binding.runtime = runtime
	c.evidenceVersion++
	return nil
}

func (c *delegateTreeController) runtimeOwnerLocked(runtime *Session) (string, *delegateLiveState, error) {
	var ownerID string
	var owner *delegateLiveState
	for id, candidate := range c.live {
		if candidate == nil || candidate.runtime != runtime && (candidate.binding == nil || candidate.binding.runtime != runtime) {
			continue
		}
		if owner != nil && ownerID != id {
			return "", nil, errDelegateTargetBusy
		}
		ownerID = id
		owner = candidate
	}
	return ownerID, owner, nil
}

func (c *delegateTreeController) BeginStartInput(lease delegateLease) (delegateInputClaim, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	aggregate, live, err := c.exactLeaseLocked(lease)
	if err != nil {
		return delegateInputClaim{}, err
	}
	if aggregate.Phase != delegatestore.PhaseRunning || aggregate.PendingStopSeq != 0 || live.recoveryRequired || live.binding.ready || live.binding.runtime == nil || live.binding.inputClaim != 0 || aggregate.Trigger == delegatestore.TriggerAttention {
		return delegateInputClaim{}, errDelegateTargetBusy
	}
	c.nextToken++
	claim := delegateInputClaim{lease: lease, token: c.nextToken}
	c.inputClaims[claim.token] = lease
	live.binding.inputClaim = claim.token
	c.evidenceVersion++
	return claim, nil
}

func (c *delegateTreeController) CompleteStartInput(claim delegateInputClaim, committed bool, failure delegateFinish) (delegateMutationPlans, error) {
	defer c.retirementChanged()
	c.mu.Lock()
	var cancel context.CancelFunc
	defer func() {
		c.mu.Unlock()
		if cancel != nil {
			cancel()
		}
	}()
	lease, exists := c.inputClaims[claim.token]
	if claim.token == 0 || !exists || lease != claim.lease {
		return delegateMutationPlans{}, errDelegateStaleLease
	}
	aggregate, live, err := c.exactLeaseLocked(lease)
	if err != nil {
		return delegateMutationPlans{}, err
	}
	if live.binding.inputClaim != claim.token {
		return delegateMutationPlans{}, errDelegateStaleLease
	}
	delete(c.inputClaims, claim.token)
	live.binding.inputClaim = 0
	if aggregate.Phase == delegatestore.PhaseStopping {
		plans, generationCancel, _, finishErr := c.finishStoppedStartLocked(lease, live)
		cancel = generationCancel
		return plans, finishErr
	}
	if aggregate.Phase != delegatestore.PhaseRunning || live.recoveryRequired || live.binding.ready || live.binding.runtime == nil || aggregate.Trigger == delegatestore.TriggerAttention {
		return delegateMutationPlans{}, errDelegateTargetBusy
	}
	if !committed {
		terminal, finish := c.startInputFailureBatch(lease, failure)
		plans, generationCancel, finishErr := c.settleFailedStartLocked(lease, live, &delegateFailedStart{events: []delegatestore.Event{terminal, finish}})
		cancel = generationCancel
		return plans, finishErr
	}
	live.binding.ready = true
	live.activityAt = c.now()
	live.productiveActivityAt = live.activityAt
	c.evidenceVersion++
	plans := delegateMutationPlans{updates: []delegateUpdatePlan{c.capturedPlanLocked(lease.delegateID)}}
	plans.deliveries = append(plans.deliveries, c.replayDeliveriesForOwnerLocked(lease.delegateID)...)
	return plans, nil
}

func (c *delegateTreeController) FailCommittedStart(lease delegateLease, failure delegateFinish, closeReason string, runtimeForClose *Session) (delegateMutationPlans, bool, error) {
	c.mu.Lock()
	var cancel context.CancelFunc
	defer func() {
		c.mu.Unlock()
		if cancel != nil {
			cancel()
		}
	}()
	aggregate, live, err := c.exactLeaseLocked(lease)
	if err != nil {
		return delegateMutationPlans{}, false, err
	}
	if aggregate.Phase == delegatestore.PhaseStopping {
		claimable := false
		if runtimeForClose != nil && live.binding != nil {
			ownerID, owner, ownerErr := c.runtimeOwnerLocked(runtimeForClose)
			claimable = ownerErr == nil && ownerID == lease.delegateID && owner == live && live.runtime == runtimeForClose && live.binding.runtime == runtimeForClose
		}
		plans, generationCancel, disposition, finishErr := c.finishStoppedStartLocked(lease, live)
		cancel = generationCancel
		claimedForClose := false
		if disposition == delegateCommittedStartFailureStopWon && claimable {
			settled := c.live[lease.delegateID]
			if settled != nil && settled.binding == nil && settled.runtime == runtimeForClose {
				settled.runtime = nil
				c.evidenceVersion++
				claimedForClose = true
			}
		}
		return plans, claimedForClose, &delegateCommittedStartFailureError{disposition: disposition, cause: finishErr}
	}
	closeReason = strings.TrimSpace(closeReason)
	if closeReason == "" || aggregate.Phase != delegatestore.PhaseRunning || live.recoveryRequired || live.binding.ready {
		return delegateMutationPlans{}, false, errDelegateTargetBusy
	}
	terminal, finish := c.committedStartFailureBatch(lease, failure)
	closure := delegatestore.Event{
		Kind:               delegatestore.EventDelegateResumabilityClosed,
		DelegateID:         lease.delegateID,
		ResumabilityClosed: &delegatestore.ResumabilityClosed{Reason: closeReason},
	}
	plans, generationCancel, appendErr := c.settleFailedStartLocked(lease, live, &delegateFailedStart{
		events:             []delegatestore.Event{terminal, finish, closure},
		closesResumability: true,
	})
	if appendErr != nil {
		return plans, false, &delegateCommittedStartFailureError{
			disposition: delegateCommittedStartFailureAppendFailed,
			cause:       appendErr,
		}
	}
	cancel = generationCancel
	return plans, false, nil
}

func (c *delegateTreeController) FailCommittedRestart(lease delegateLease, failure delegateFinish) (delegateMutationPlans, error) {
	c.mu.Lock()
	var cancel context.CancelFunc
	defer func() {
		c.mu.Unlock()
		if cancel != nil {
			cancel()
		}
	}()
	aggregate, live, err := c.exactLeaseLocked(lease)
	if err != nil {
		return delegateMutationPlans{}, err
	}
	if aggregate.Phase == delegatestore.PhaseStopping {
		plans, generationCancel, _, finishErr := c.finishStoppedStartLocked(lease, live)
		cancel = generationCancel
		return plans, finishErr
	}
	if aggregate.Phase != delegatestore.PhaseRunning || live.recoveryRequired || live.binding.ready {
		return delegateMutationPlans{}, errDelegateTargetBusy
	}
	terminal, finish := c.committedStartFailureBatch(lease, failure)
	plans, generationCancel, appendErr := c.settleFailedStartLocked(lease, live, &delegateFailedStart{events: []delegatestore.Event{terminal, finish}})
	cancel = generationCancel
	return plans, appendErr
}

// delegateFailedStart is the journal batch that settles a committed start as
// failed.
type delegateFailedStart struct {
	events             []delegatestore.Event
	closesResumability bool
}

// settleFailedStartLocked appends failed and releases its generation. A journal
// that refuses the batch leaves the generation open behind the recovery latch,
// and keeps the batch for retryFailedStart while the journal can recover. The
// caller holds c.mu, and runs the returned cancel after releasing it.
func (c *delegateTreeController) settleFailedStartLocked(lease delegateLease, live *delegateLiveState, failed *delegateFailedStart) (delegateMutationPlans, context.CancelFunc, error) {
	var closurePlan delegateUpdatePlan
	var err error
	if failed.closesResumability {
		closurePlan, err = c.appendResumabilityClosureLocked(lease.delegateID, failed.events...)
	} else {
		_, err = c.appendLocked(failed.events...)
	}
	if err != nil {
		live.recoveryRequired = true
		live.failedStart = nil
		if delegateJournalCanRecover(err) {
			live.failedStart = failed
		}
		return delegateMutationPlans{updates: []delegateUpdatePlan{c.capturedPlanLocked(lease.delegateID)}}, nil, err
	}
	plans, cancel := c.generationFinishedPlansLocked(lease, delegateDeliveryID(lease.delegateID, lease.generation))
	if failed.closesResumability {
		plans.updates[0] = closurePlan
	}
	return plans, cancel, nil
}

// failedStartOwedLocked reports whether lease's start still owes its failure to
// the journal and a retry may append it: no stop or close owns the generation.
// The caller holds c.mu.
func (c *delegateTreeController) failedStartOwedLocked(lease delegateLease) (*delegateLiveState, bool) {
	aggregate, live, err := c.exactLeaseLocked(lease)
	return live, err == nil && live.failedStart != nil && c.finalizationRetryableLocked(aggregate)
}

func (c *delegateTreeController) failedStartOwed(lease delegateLease) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, owed := c.failedStartOwedLocked(lease)
	return owed
}

// retryFailedStart appends the failure lease's start still owes. It reports
// whether this call settled the generation.
func (c *delegateTreeController) retryFailedStart(lease delegateLease) (delegateMutationPlans, bool) {
	c.mu.Lock()
	live, owed := c.failedStartOwedLocked(lease)
	if !owed {
		c.mu.Unlock()
		return delegateMutationPlans{}, false
	}
	plans, cancel, err := c.settleFailedStartLocked(lease, live, live.failedStart)
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return plans, err == nil
}

// discardStartOnceSettled has discard run once lease's failed start is settled,
// by a retry or by a stop. A stop that has settled it already keeps the child as
// the stopped delegate's own, since the next start may be using it.
func (c *delegateTreeController) discardStartOnceSettled(lease delegateLease, discard func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, live, err := c.exactLeaseLocked(lease); err == nil {
		live.discardStart = discard
	}
}

// discardStartRuntime forgets the runtime of a failed start that its delegate
// kept, so the delegate's next start restores one of its own.
func (c *delegateTreeController) discardStartRuntime(delegateID string, runtime *Session) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.clearResidentRuntimeIfExactLocked(delegateID, runtime) {
		c.evidenceVersion++
	}
}

// finishStoppedStartLocked closes the generation a covering stop is ending, and
// reports which of its two outcomes happened. Both return
// errDelegateTargetBusy -- the caller's contract for "this lease is no longer
// yours" -- so the disposition is returned alongside rather than re-derived from
// the error: the failure path joins the append error onto that sentinel, and
// errors.Is walks a join, so no inspection of the error can tell them apart.
func (c *delegateTreeController) finishStoppedStartLocked(lease delegateLease, live *delegateLiveState) (delegateMutationPlans, context.CancelFunc, delegateCommittedStartFailureDisposition, error) {
	decision := c.reduceStoppedGenerationFinishIntent(finishIntent{
		lease: lease,
		latch: finishLatchRecoveryOnly,
	})
	// Latch the caller's authenticated live state on a failed append; the
	// reduce step carries no controller state.
	decision.latchLive = live
	plans, cancel, finishErr := c.executeFinishDecisionLocked(decision)
	if finishErr != nil {
		// The start will not come back to this generation, so only the stop that
		// waits for it can append its end again.
		if c.stopTracksFinalizationLocked(lease) {
			c.signalStopProgressLocked()
		}
		failurePlans := delegateMutationPlans{updates: []delegateUpdatePlan{c.capturedPlanLocked(lease.delegateID)}}
		return failurePlans, nil, delegateCommittedStartFailureAppendFailed, errors.Join(errDelegateTargetBusy, finishErr)
	}
	return plans, cancel, delegateCommittedStartFailureStopWon, errDelegateTargetBusy
}

func (c *delegateTreeController) ReserveStart(actor delegateActor, delegateID string) (*delegateStartReservation, error) {
	retirementRelease, retirementErr := c.beginRetirementMutation()
	if retirementErr != nil {
		return nil, retirementErr
	}
	defer retirementRelease()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return nil, busyBecause(delegateBusyClosing)
	}
	if err := c.authorizeMutationLocked(actor, delegateID); err != nil {
		return nil, err
	}
	if actor.lease != nil {
		if _, _, err := c.admitLeaseLocked(*actor.lease, delegatestore.PhaseRunning); err != nil {
			return nil, err
		}
	}
	aggregate := c.durable[delegateID]
	switch {
	case aggregate.PendingStopSeq != 0 || aggregate.Phase == delegatestore.PhaseStopping:
		return nil, busyBecause(delegateBusyStopping)
	case !aggregate.Resumable || aggregate.Phase == delegatestore.PhaseClosed:
		return nil, busyBecause(delegateBusyNotResumable)
	}
	if err := c.storageBlockLocked(delegateID); err != nil {
		return nil, err
	}
	switch {
	case aggregate.Phase != delegatestore.PhaseIdle:
		return nil, busyBecause(delegateBusyConcurrentSend)
	case c.reclamationCoversLocked(delegateID):
		return nil, busyBecause(delegateBusyReclaiming)
	case c.laneHandoffCoversLocked(delegateID):
		return nil, busyBecause(delegateBusyLaneHandoff)
	}
	// Idle but still finalizing: the finished generation's runtime has not
	// reported quiescence, so it can't take another generation yet. Refusing
	// here, under the lock the start commits under, leaves nothing written.
	if finalizing := c.finalizingLocked(delegateID); finalizing != nil {
		return nil, delegateFinalizingError{released: finalizing.released}
	}
	for _, existing := range c.reservations {
		if existing.delegateID == delegateID {
			return nil, busyBecause(delegateBusyConcurrentSend)
		}
	}
	if !c.reserveCapacityLocked(delegateTurnCapacity) {
		return nil, errTreeAtCapacity
	}
	ctx, cancel := context.WithCancel(context.Background())
	c.nextToken++
	descriptor := cloneDelegateStartDescriptor(aggregate.Descriptor)
	transcriptPath := schema.SessionTranscriptPath(c.stateDir, descriptor.ChildSessionID)
	worktreePath := ""
	if descriptor.Isolation == "worktree" {
		worktreePath = descriptor.WorkingDir
	}
	reservation := &delegateStartReservation{
		delegateID:     delegateID,
		descriptor:     cloneDelegateStartDescriptor(descriptor),
		transcriptPath: transcriptPath,
		worktreePath:   worktreePath,
	}
	record := &delegateStartRecord{
		receipt:        reservation,
		token:          c.nextToken,
		delegateID:     delegateID,
		generation:     aggregate.Generation + 1,
		trigger:        delegatestore.TriggerOwnerInput,
		capacityKind:   delegateTurnCapacity,
		ctx:            ctx,
		cancel:         cancel,
		descriptor:     descriptor,
		transcriptPath: transcriptPath,
		worktreePath:   worktreePath,
		done:           make(chan struct{}),
	}
	c.reservations[record.token] = record
	c.evidenceVersion++
	return reservation, nil
}

func (c *delegateTreeController) AbortStart(reservation *delegateStartReservation) error {
	defer c.retirementChanged()
	c.mu.Lock()
	record, err := c.reservationRecordLocked(reservation)
	if err != nil {
		c.mu.Unlock()
		return err
	}
	cancel := c.releaseReservationLocked(record)
	c.mu.Unlock()
	cancel()
	return nil
}

func (c *delegateTreeController) reservationRecordLocked(reservation *delegateStartReservation) (*delegateStartRecord, error) {
	if reservation == nil {
		return nil, errDelegateTargetBusy
	}
	for _, record := range c.reservations {
		if record.receipt == reservation {
			return record, nil
		}
	}
	return nil, errDelegateTargetBusy
}

func (c *delegateTreeController) hasAttentionStartReservationLocked(delegateID string) bool {
	for _, record := range c.reservations {
		if record != nil && record.delegateID == delegateID && record.trigger == delegatestore.TriggerAttention {
			return true
		}
	}
	return false
}

func (c *delegateTreeController) releaseReservationLocked(record *delegateStartRecord) context.CancelFunc {
	delete(c.reservations, record.token)
	if record.done != nil {
		close(record.done)
		record.done = nil
	}
	untrackStopLocked(c, func(s *delegateStopState) map[uint64]struct{} { return s.starts }, record.token)
	c.releaseCapacityLocked(record.capacityKind)
	c.evidenceVersion++
	return record.cancel
}

// CommitStart records the start durably and then, off this controller's lock,
// persists any activity-clock move the append made: the save takes the root
// session's own locks, which must never be waited on from behind this one.
func (c *delegateTreeController) CommitStart(reservation *delegateStartReservation) (delegateStartCommit, error) {
	commit, err := c.commitStart(reservation)
	c.rootRuntime.persistJobTreeShapeChange()
	return commit, err
}

func (c *delegateTreeController) commitStart(reservation *delegateStartReservation) (delegateStartCommit, error) {
	c.mu.Lock()
	var cancel context.CancelFunc
	defer func() {
		c.mu.Unlock()
		if cancel != nil {
			cancel()
		}
	}()
	record, err := c.reservationRecordLocked(reservation)
	if err != nil {
		return delegateStartCommit{}, errDelegateTargetBusy
	}
	if record.ctx.Err() != nil || c.stopCoversLocked(record.delegateID) || c.closing && record.trigger != delegatestore.TriggerAttention {
		cancel = c.releaseReservationLocked(record)
		return delegateStartCommit{}, errDelegateTargetBusy
	}
	aggregate := c.durable[record.delegateID]
	if record.create {
		if aggregate != nil || record.generation != 1 {
			cancel = c.releaseReservationLocked(record)
			return delegateStartCommit{}, errDelegateTargetBusy
		}
	} else if aggregate == nil || aggregate.Phase != delegatestore.PhaseIdle || aggregate.Generation+1 != record.generation {
		cancel = c.releaseReservationLocked(record)
		return delegateStartCommit{}, errDelegateTargetBusy
	} else if blocked, _ := c.ancestorFenceLocked(aggregate.Descriptor.ParentDelegateID); blocked {
		// Re-check the ancestor chain: an ancestor that closed between reserve
		// and commit would make every model request of this generation fail.
		cancel = c.releaseReservationLocked(record)
		return delegateStartCommit{}, errDelegateTargetBusy
	}
	if c.laneHandoffCoversLocked(record.delegateID) ||
		(record.create && c.laneHandoffCoversLocked(record.descriptor.ParentDelegateID)) {
		cancel = c.releaseReservationLocked(record)
		return delegateStartCommit{}, errDelegateTargetBusy
	}
	// A claim the transient delivery arm kept for its retry is deferred
	// delivery, not work in flight: counting it would abort the attention start
	// whose reservation deferred that delivery.
	if c.hasDeliveryWorkForOwnerBlockingStartLocked(record.delegateID) {
		cancel = c.releaseReservationLocked(record)
		return delegateStartCommit{}, errDelegateTargetBusy
	}
	if record.waiter != nil {
		if live := c.live[record.delegateID]; live != nil && live.waiters != nil && live.waiters[record.generation] != nil {
			cancel = c.releaseReservationLocked(record)
			return delegateStartCommit{}, errDelegateTargetBusy
		}
	}
	startedAt := c.now()
	events := make([]delegatestore.Event, 0, 2)
	runStartedEv := delegateControllerRunStartedEvent(
		record.delegateID,
		record.generation,
		record.trigger,
		startedAt,
	)
	if record.inlineOnly {
		runStartedEv.RunStarted.InlineOnly = true
		runStartedEv.RunStarted.OwnerCellID = record.ownerCellID
		runStartedEv.RunStarted.OwnerCallID = record.ownerCallID
	}
	events = append(events, runStartedEv)
	if record.queueAttentionOnCommit && record.attentionID != "" {
		events = append(events, attentionQueuedEvent(record.delegateID, record.attentionID, true))
	}
	if record.create {
		events = append([]delegatestore.Event{{
			Kind:       delegatestore.EventDelegateCreated,
			DelegateID: record.delegateID,
			Created:    &delegatestore.DelegateCreated{Descriptor: record.descriptor},
		}}, events...)
	}
	_, err = c.appendLocked(events...)
	if err != nil {
		if record.trigger == delegatestore.TriggerAttention {
			return delegateStartCommit{}, err
		}
		cancel = c.releaseReservationLocked(record)
		return delegateStartCommit{}, err
	}
	delete(c.runBars, record.delegateID)
	delete(c.reservations, record.token)
	if record.done != nil {
		close(record.done)
		record.done = nil
	}
	untrackStopLocked(c, func(s *delegateStopState) map[uint64]struct{} { return s.starts }, record.token)
	live := c.live[record.delegateID]
	if live == nil {
		live = &delegateLiveState{}
		c.live[record.delegateID] = live
	}
	lease := delegateLease{delegateID: record.delegateID, generation: record.generation}
	requirement := delegateCompletionReportRequired
	if record.trigger == delegatestore.TriggerAttention {
		requirement = delegateCompletionAttentionOnly
	}
	live.binding = &delegateRuntimeBinding{
		lease:    lease,
		runtime:  record.runtime,
		cancel:   record.cancel,
		ready:    record.trigger == delegatestore.TriggerAttention,
		evidence: &delegateGenerationEvidence{requirement: requirement},
	}
	if record.runtime != nil {
		c.setResidentRuntimeLocked(live, record.runtime)
	}
	if record.waiter != nil {
		if live.waiters == nil {
			live.waiters = make(map[uint64]*delegateInlineWaiter)
		}
		live.waiters[record.generation] = record.waiter
	}
	live.activityAt = startedAt
	live.productiveActivityAt = startedAt
	live.quietSequence = 1
	live.quietNotified = false
	live.quietNotifiedAt = time.Time{}
	live.quietClaim = nil
	live.intent = ""
	c.evidenceVersion++
	return delegateStartCommit{
		lease:          lease,
		plan:           c.capturedPlanLocked(record.delegateID),
		ctx:            record.ctx,
		descriptor:     cloneDelegateStartDescriptor(record.descriptor),
		startedAt:      startedAt,
		transcriptPath: record.transcriptPath,
		worktreePath:   record.worktreePath,
	}, nil
}

func (c *delegateTreeController) releaseGenerationLocked(lease delegateLease) context.CancelFunc {
	live := c.live[lease.delegateID]
	if live == nil || live.binding == nil || live.binding.lease != lease {
		return nil
	}
	cancel := live.binding.cancel
	if live.binding.inputClaim != 0 {
		delete(c.inputClaims, live.binding.inputClaim)
	}
	c.dropRuntimeClaimsForMembersLocked(map[string]struct{}{lease.delegateID: {}})
	if live.binding.runtime != nil {
		c.setResidentRuntimeLocked(live, live.binding.runtime)
	}
	live.binding = nil
	// A steer accepted under the covering stop outlives the generation it was
	// aimed at: that generation is over, and the successor is the only turn left
	// that can consume it. Everything else belongs to the generation being
	// released and goes with it.
	live.pendingSteers = slices.DeleteFunc(live.pendingSteers, func(admission delegateSteeringAdmission) bool {
		return !admission.carriesAcrossGeneration
	})
	live.attentionIDs = nil
	live.recoveryRequired = false
	live.finalizationRecoveryRequired = false
	live.recoveryRunnerPending = false
	live.failedStart = nil
	if discard := live.discardStart; discard != nil {
		live.discardStart = nil
		// A close takes the child down itself and leaves the lane to the sweep.
		if !c.closing {
			generationCancel := cancel
			cancel = func() {
				generationCancel()
				discard()
			}
		}
	}
	live.intent = ""
	live.quietSequence = 0
	live.quietNotified = false
	live.quietNotifiedAt = time.Time{}
	live.quietClaim = nil
	if c.durable[lease.delegateID].Trigger == delegatestore.TriggerAttention {
		c.releaseCapacityLocked(delegateDriveCapacity)
	} else {
		c.releaseCapacityLocked(delegateTurnCapacity)
	}
	return cancel
}

func (c *delegateTreeController) beginRuntimeBoundary(lease delegateLease) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, _, err := c.admitLeaseLocked(lease, delegatestore.PhaseRunning)
	return err
}

func (c *delegateTreeController) startInputFailureBatch(lease delegateLease, failure delegateFinish) (delegatestore.Event, delegatestore.Event) {
	failure = normalizeDelegateStartFailure(failure, delegatestore.ReasonInputPersistFailed, "input persistence failed", c.now())
	return terminalFinishBatch(lease, failure.outcome, failure.reason, failure.endedAt, *failure.packet)
}

func (c *delegateTreeController) committedStartFailureBatch(lease delegateLease, failure delegateFinish) (delegatestore.Event, delegatestore.Event) {
	failure = normalizeDelegateStartFailure(failure, "construction_failed", "delegate construction failed", c.now())
	return terminalFinishBatch(lease, failure.outcome, failure.reason, failure.endedAt, *failure.packet)
}

func normalizeDelegateStartFailure(failure delegateFinish, fallbackReason, fallbackMessage string, now time.Time) delegateFinish {
	if failure.outcome == "" {
		failure.outcome = delegatestore.OutcomeFailed
	}
	if strings.TrimSpace(failure.reason) == "" {
		failure.reason = fallbackReason
	}
	if failure.endedAt.IsZero() {
		failure.endedAt = now
	}
	if failure.packet == nil {
		message, _ := json.Marshal(fallbackMessage)
		failure.packet = &delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError, Message: message}
	}
	return failure
}

func terminalFinishBatch(lease delegateLease, status delegatestore.OutcomeStatus, reason string, endedAt time.Time, packet delegatestore.TerminalPacket) (delegatestore.Event, delegatestore.Event) {
	prepared := delegatestore.Event{
		Kind:       delegatestore.EventDelegateTerminalPrepared,
		DelegateID: lease.delegateID,
		TerminalPrepared: &delegatestore.TerminalPrepared{
			Generation: lease.generation,
			Packet:     packet,
		},
	}
	finished := delegatestore.Event{
		Kind:       delegatestore.EventDelegateRunFinished,
		DelegateID: lease.delegateID,
		RunFinished: &delegatestore.RunFinished{
			Generation: lease.generation,
			Outcome: delegatestore.Outcome{
				Status:  status,
				Reason:  reason,
				EndedAt: endedAt,
			},
			Disposition: delegatestore.DispositionTerminalError,
			DeliveryID:  delegateDeliveryID(lease.delegateID, lease.generation),
		},
	}
	return prepared, finished
}

func (c *delegateTreeController) reserveCapacityLocked(kind delegateCapacityKind) bool {
	if kind == delegateDriveCapacity {
		if c.driveLimit > 0 && c.drivesInUse >= c.driveLimit {
			return false
		}
		c.drivesInUse++
		return true
	}
	if c.turnLimit > 0 && c.turnsInUse >= c.turnLimit {
		return false
	}
	c.turnsInUse++
	return true
}

func (c *delegateTreeController) releaseCapacityLocked(kind delegateCapacityKind) {
	if kind == delegateDriveCapacity {
		if c.drivesInUse > 0 {
			c.drivesInUse--
		}
		return
	}
	if c.turnsInUse > 0 {
		c.turnsInUse--
	}
}

func cloneDelegateStartDescriptor(descriptor delegatestore.Descriptor) delegatestore.Descriptor {
	clone := descriptor
	clone.TaskTemplates = append([]task.TaskTemplate(nil), descriptor.TaskTemplates...)
	clone.ToolNameCeiling = append([]string(nil), descriptor.ToolNameCeiling...)
	clone.CeilingReachabilityExcluded = append([]string(nil), descriptor.CeilingReachabilityExcluded...)
	clone.FrozenSkillNames = append([]string(nil), descriptor.FrozenSkillNames...)
	clone.FrozenSkillBodies = append([]string(nil), descriptor.FrozenSkillBodies...)
	// FrozenSkillPreload is all immutable string fields, so copying the
	// slice's backing array deep-copies every element.
	clone.FrozenSkillMetadata = append([]schema.FrozenSkillPreload(nil), descriptor.FrozenSkillMetadata...)
	clone.ResultSchema = append(json.RawMessage(nil), descriptor.ResultSchema...)
	clone.ExplicitToolGrants = append([]string(nil), descriptor.ExplicitToolGrants...)
	clone.Config = descriptor.Config.Clone()
	clone.Provenance = provenance.Clone(descriptor.Provenance)
	if descriptor.Sandbox != nil {
		sandbox := *descriptor.Sandbox
		if descriptor.Sandbox.Network != nil {
			network := *descriptor.Sandbox.Network
			sandbox.Network = &network
		}
		sandbox.DenylistAdd = append([]string(nil), descriptor.Sandbox.DenylistAdd...)
		sandbox.DenylistRemove = append([]string(nil), descriptor.Sandbox.DenylistRemove...)
		sandbox.ExtraWritableRoots = append([]string(nil), descriptor.Sandbox.ExtraWritableRoots...)
		sandbox.ExtraReadRoots = append([]string(nil), descriptor.Sandbox.ExtraReadRoots...)
		clone.Sandbox = &sandbox
	}
	return clone
}

func delegateControllerRunStartedEvent(id string, generation uint64, trigger delegatestore.RunTrigger, startedAt time.Time) delegatestore.Event {
	return delegatestore.Event{
		Kind:       delegatestore.EventDelegateRunStarted,
		DelegateID: id,
		RunStarted: &delegatestore.RunStarted{
			Generation: generation,
			Trigger:    trigger,
			StartedAt:  startedAt,
		},
	}
}
