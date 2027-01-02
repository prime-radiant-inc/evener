package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	"primeradiant.com/evener/agent/schema"
)

const (
	// delegateAttentionDiscardUnlessResolved is a resolver mode, never a
	// recordable disposition: the resolver keeps the transcript's own recorded
	// resolution when it has one, and records discarded with no resume
	// generation otherwise.
	delegateAttentionDiscardUnlessResolved attentionfold.Resolution = "discard-unless-resolved"
)

type shellNotificationIdentity struct {
	jobID              string
	terminalGeneration string
}

type shellRuntimeLossEvidence struct {
	runningJobIDs       []string
	pendingNotification []shellNotificationIdentity
	terminalWatchJobIDs []string
	unnotifiedTerminal  []shellNotificationIdentity
}

type shellEvidenceMemo = delegatetree.ShellEvidenceMemo

func toCoreShellIDs(in []shellNotificationIdentity) []delegatetree.ShellNotificationIdentity {
	out := make([]delegatetree.ShellNotificationIdentity, len(in))
	for i, id := range in {
		out[i] = delegatetree.ShellNotificationIdentity{JobID: id.jobID, TerminalGeneration: id.terminalGeneration}
	}
	return out
}

func fromCoreShellIDs(in []delegatetree.ShellNotificationIdentity) []shellNotificationIdentity {
	out := make([]shellNotificationIdentity, len(in))
	for i, id := range in {
		out[i] = shellNotificationIdentity{jobID: id.JobID, terminalGeneration: id.TerminalGeneration}
	}
	return out
}

func repairStableShellAttentionForBootstrap(c *delegateTreeController) error {
	if c == nil {
		return errors.New("stable shell bootstrap controller is nil")
	}
	c.mu.Lock()
	stateDir, now, open := c.stateDir, c.now, c.attentionOpen.OrDefault()
	targets := make([]delegatetree.ShellAttentionBootstrapTarget, 0, len(c.durable))
	for delegateID, aggregate := range c.durable {
		if aggregate == nil || !aggregate.Resumable || aggregate.PendingStopSeq != 0 || aggregate.Phase == delegatestore.PhaseClosed {
			continue
		}
		descriptor := cloneDelegateStartDescriptor(aggregate.Descriptor)
		targets = append(targets, delegatetree.ShellAttentionBootstrapTarget{
			DelegateID: delegateID,
			Descriptor: descriptor,
			StorePath:  filepath.Join(jobsDir(stateDir, descriptor.ChildSessionID), "jobs.jsonl"),
		})
	}
	c.mu.Unlock()
	return delegatetree.RepairStableShellAttentionForTargets(targets, stateDir, now, open)
}

func collectDelegateReconcileEvidence(stateDir string, requirements delegateReconcileRequirements) (delegateReconcileEvidence, error) {
	raw, err := delegatetree.CollectReconcileEvidence(stateDir, delegatetree.ReconcileRequirements{
		EvidenceVersion:      requirements.evidenceVersion,
		StopRequestSeq:       requirements.stopRequestSeq,
		ShellStores:          requirements.shellStores,
		AttentionTranscripts: requirements.attentionTranscripts,
		ShellEvidence:        requirements.shellEvidence,
	}, attentionReader)
	if err != nil {
		return delegateReconcileEvidence{}, err
	}
	shells := make(map[string]shellRuntimeLossEvidence, len(raw.Shells))
	for id, ev := range raw.Shells {
		shells[id] = shellRuntimeLossEvidence{
			runningJobIDs:       ev.RunningJobIDs,
			pendingNotification: fromCoreShellIDs(ev.PendingNotification),
			terminalWatchJobIDs: ev.TerminalWatchJobIDs,
			unnotifiedTerminal:  fromCoreShellIDs(ev.UnnotifiedTerminal),
		}
	}
	return delegateReconcileEvidence{evidenceVersion: raw.EvidenceVersion, stopRequestSeq: raw.StopRequestSeq, shells: shells, attention: raw.Attention}, nil
}

func executeDelegateShellRepair(plan delegateShellRepairPlan, now time.Time) error {
	return delegatetree.ExecuteShellRepair(delegatetree.ShellRepairPlan{
		DelegateID:          plan.delegateID,
		StorePath:           plan.storePath,
		RunningJobIDs:       plan.runningJobIDs,
		PendingNotification: toCoreShellIDs(plan.pendingNotification),
		TerminalWatchJobIDs: plan.terminalWatchJobIDs,
		UnnotifiedTerminal:  toCoreShellIDs(plan.unnotifiedTerminal),
		SuppressOwnerNotify: plan.suppressOwnerNotify,
		OwnerRests:          plan.ownerRests,
	}, now)
}

type delegateAttentionCleanupPlan struct {
	requestSeq      uint64
	evidenceVersion uint64
	lease           delegateLease
	delegateID      string
	transcriptRef   string
	attentionID     string
	disposition     attentionfold.Resolution
	runtime         *Session
	stabilize       bool
}

type delegateShellRepairPlan struct {
	delegateID          string
	storePath           string
	runningJobIDs       []string
	pendingNotification []shellNotificationIdentity
	terminalWatchJobIDs []string
	unnotifiedTerminal  []shellNotificationIdentity
	suppressOwnerNotify bool
	// ownerRests leaves everything but the end of a running command to the
	// opening of the delegate, which tells it.
	ownerRests bool
}

type delegateReconcileRequirements struct {
	evidenceVersion      uint64
	stopRequestSeq       uint64 // Zero requests general, full-tree attention evidence.
	shellStores          map[string]string
	attentionTranscripts map[string]string
	shellEvidence        *shellEvidenceMemo
}

type delegateReconcileEvidence struct {
	evidenceVersion uint64
	stopRequestSeq  uint64
	shells          map[string]shellRuntimeLossEvidence
	attention       map[string][]string
}

type delegateAttentionTransferPlan struct {
	sourceDelegateID string
	sourceRef        string
	targetDelegateID string
	targetRef        string
}

type delegateOwedAttentionStart struct {
	delegateID  string
	parentID    string
	attentionID string
	generation  uint64
	// turns are the durable turns behind the trigger and the pending items,
	// read by the same scan that found the generation, so recovery needs no
	// transcript read after the start commits.
	turns []schema.Turn
}

func (c *delegateTreeController) takeOwedAttentionAdmission() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.owedAdmission {
		return false
	}
	c.owedAdmission = false
	return true
}

// owedAttentionStartsFromTranscripts finds accepted attention generations that
// survived in a child transcript but not in the delegate journal. A zero
// generation is historical resolution metadata and never creates work.
func (c *delegateTreeController) owedAttentionStartsFromTranscripts() ([]delegateOwedAttentionStart, error) {
	if c == nil {
		return nil, errors.New("delegate controller is nil")
	}
	c.mu.Lock()
	refs := make([]coldDelegateAttentionRef, 0, len(c.durable))
	generations := make(map[string]uint64, len(c.durable))
	parents := make(map[string]string, len(c.durable))
	runStarts := make(map[delegateLease]delegatestore.RunTrigger, len(c.runStarts))
	maps.Copy(runStarts, c.runStarts)
	stateDir := c.stateDir
	for id, aggregate := range c.durable {
		if aggregate == nil || aggregate.Phase != delegatestore.PhaseIdle || !delegatestore.AttentionProjectionEligible(c.durable, id) {
			continue
		}
		refs = append(refs, coldDelegateAttentionRef{delegateID: id, transcriptRef: aggregate.Descriptor.TranscriptRef})
		generations[id] = aggregate.Generation
		parents[id] = aggregate.Descriptor.ParentDelegateID
	}
	c.mu.Unlock()
	slices.SortFunc(refs, func(a, b coldDelegateAttentionRef) int { return cmp.Compare(a.delegateID, b.delegateID) })

	owed := make([]delegateOwedAttentionStart, 0)
	for _, ref := range refs {
		path, sessionID, err := delivery.DelegateTranscriptPathFromRef(stateDir, ref.transcriptRef)
		if err != nil {
			return nil, err
		}
		fold, err := attentionReader.Existing(path, sessionID)
		if err != nil {
			return nil, fmt.Errorf("delegate %s attention transcript: %w", ref.delegateID, err)
		}
		type owedResume struct {
			attentionID string
			generation  uint64
		}
		resumes := make([]owedResume, 0, len(fold.ResumeGenerations))
		for attentionID, generation := range fold.ResumeGenerations {
			if generation != 0 {
				resumes = append(resumes, owedResume{attentionID: attentionID, generation: generation})
			}
		}
		slices.SortFunc(resumes, func(a, b owedResume) int {
			if a.generation != b.generation {
				return cmp.Compare(a.generation, b.generation)
			}
			return cmp.Compare(a.attentionID, b.attentionID)
		})
		journalGeneration := generations[ref.delegateID]
		for _, resume := range resumes {
			// A claim superseded by its own reopen owes nothing: the failed
			// start re-delivered the same report under the fresh identity the
			// reopen minted, and that pending row reaches its presentation
			// through the ordinary pending path. Admitting the superseded
			// claim instead would double-present the report, and a chained
			// refusal's next claim would read as a second owed generation for
			// one delegate.
			if _, reopened := fold.Content[conversation.ReopenID(resume.attentionID, resume.generation)]; reopened {
				continue
			}
			lease := delegateLease{delegateID: ref.delegateID, generation: resume.generation}
			if trigger, exists := runStarts[lease]; exists {
				if trigger != delegatestore.TriggerAttention {
					return nil, fmt.Errorf("delegate %s attention %q resume generation %d matches run trigger %q, want %q", ref.delegateID, resume.attentionID, resume.generation, trigger, delegatestore.TriggerAttention)
				}
				continue
			}
			if resume.generation <= journalGeneration {
				return nil, fmt.Errorf("delegate %s attention %q resume generation %d has no exact RunStarted at journal generation %d", ref.delegateID, resume.attentionID, resume.generation, journalGeneration)
			}
			if resume.generation != journalGeneration+1 {
				return nil, fmt.Errorf("delegate %s attention %q owes generation %d after journal generation %d", ref.delegateID, resume.attentionID, resume.generation, journalGeneration)
			}
			if len(owed) != 0 && owed[len(owed)-1].delegateID == ref.delegateID {
				return nil, fmt.Errorf("delegate %s owes multiple attention generations", ref.delegateID)
			}
			owed = append(owed, delegateOwedAttentionStart{
				delegateID:  ref.delegateID,
				parentID:    parents[ref.delegateID],
				attentionID: resume.attentionID,
				generation:  resume.generation,
				turns:       fold.PendingTurns(resume.attentionID),
			})
		}
	}
	return owed, nil
}

func (c *delegateTreeController) ReconcileRequirements() delegateReconcileRequirements {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reconcileRequirementsLocked(nil)
}

func (c *delegateTreeController) stopReconcileRequirements(stop *delegateStopState) (delegateReconcileRequirements, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if stop == nil || c.stop != stop {
		return delegateReconcileRequirements{}, false
	}
	return c.reconcileRequirementsLocked(stop), true
}

func (c *delegateTreeController) reconcileRequirementsLocked(stop *delegateStopState) delegateReconcileRequirements {
	requirements := delegateReconcileRequirements{
		evidenceVersion:      c.evidenceVersion,
		shellStores:          make(map[string]string),
		attentionTranscripts: make(map[string]string),
		shellEvidence:        &c.shellEvidence,
	}
	if stop != nil {
		requirements.stopRequestSeq = stop.requestSeq
	}
	for id, aggregate := range c.durable {
		if aggregate == nil {
			continue
		}
		requirements.shellStores[id] = filepath.Join(jobsDir(c.stateDir, aggregate.Descriptor.ChildSessionID), "jobs.jsonl")
		if stop != nil {
			if _, member := stop.members[id]; !member {
				continue
			}
		}
		requirements.attentionTranscripts[id] = aggregate.Descriptor.TranscriptRef
	}
	return requirements
}

func (c *delegateTreeController) Reconcile(evidence delegateReconcileEvidence) (result delegateMutationPlans, resultErr error) {
	release, err := c.beginRetirementMutation()
	if err != nil {
		return delegateMutationPlans{}, err
	}
	defer func() {
		if resultErr == nil && (len(result.updates) != 0 || len(result.deliveries) != 0 || len(result.attention) != 0 || len(result.shellRepairs) != 0 || result.attentionFinalization != nil) {
			result.retirementRelease = release
		} else {
			release()
		}
	}()
	c.mu.Lock()
	var cancel context.CancelFunc
	var wakeAfterUnlock func() error
	var watchHandoffs []func()
	defer func() {
		c.mu.Unlock()
		for _, handoff := range watchHandoffs {
			handoff()
		}
		if cancel != nil {
			cancel()
		}
		if wakeAfterUnlock != nil {
			// A wake failure must not drop the batch's plans: they carry
			// replayed deliveries and their claims, and the attention arm
			// retries on its own.
			if wakeErr := wakeAfterUnlock(); wakeErr != nil {
				c.reportDelegateWakeError(wakeErr)
			}
		}
	}()
	if evidence.evidenceVersion != c.evidenceVersion {
		return delegateMutationPlans{}, errDelegateTargetBusy
	}
	if evidence.stopRequestSeq != 0 {
		if !delegateStopReconcileEvidenceMatchesState(evidence, c.durable, c.stop) {
			return delegateMutationPlans{}, errDelegateTargetBusy
		}
	} else if !delegateReconcileEvidenceMatchesState(evidence, c.durable) {
		return delegateMutationPlans{}, errDelegateTargetBusy
	}
	plans, generationCancel, err := c.reconcileRecoveryRequiredStopLocked()
	if err != nil {
		return delegateMutationPlans{}, err
	}
	if generationCancel != nil {
		cancel = generationCancel
	}
	if len(plans.updates) != 0 || len(plans.attention) != 0 {
		return plans, nil
	}
	plans, err = c.reconcileRuntimeLostFromEvidenceLocked()
	if err != nil {
		return delegateMutationPlans{}, err
	}
	if evidence.evidenceVersion != c.evidenceVersion {
		return plans, nil
	}
	allIDs := make([]string, 0, len(c.durable))
	for id := range c.durable {
		allIDs = append(allIDs, id)
	}
	// A parent's journal copies its delegates' commands, so theirs come first.
	slices.SortFunc(allIDs, func(a, b string) int {
		return compareDelegateLeafFirst(c.delegateDepthLocked(a), a, c.delegateDepthLocked(b), b)
	})
	for _, id := range allIDs {
		covered := c.stopCoversLocked(id)
		// A running delegate settles its own commands, and what its journal does
		// not say yet is no loss. Only the stop that covers it settles them for it.
		if live := c.live[id]; !covered && live != nil && live.runtime != nil {
			continue
		}
		shell, known := c.repairableShellEvidenceLocked(id, evidence.shells[id])
		if !known {
			continue
		}
		// A delegate that lost its run rests until somebody needs it, and news
		// would wake it. Its commands get their end; opening it tells it of them.
		latest := c.durable[id].LatestOutcome
		ownerRests := !covered && latest != nil && latest.Reason == delegateRuntimeLost
		if ownerRests {
			shell = shellRuntimeLossEvidence{runningJobIDs: shell.runningJobIDs}
		}
		// A plan must have work to do. A pending notification alone outside a
		// stop is not work: the notification stays pending by design and only a
		// terminal watch that is still active needs clearing. Planning an empty
		// repair would make the stop and bootstrap drains treat it as progress
		// and spin.
		if len(shell.runningJobIDs) == 0 && len(shell.terminalWatchJobIDs) == 0 && len(shell.unnotifiedTerminal) == 0 &&
			(!covered || len(shell.pendingNotification) == 0) {
			continue
		}
		plans.shellRepairs = append(plans.shellRepairs, delegateShellRepairPlan{
			delegateID:          id,
			storePath:           filepath.Join(jobsDir(c.stateDir, c.durable[id].Descriptor.ChildSessionID), "jobs.jsonl"),
			runningJobIDs:       append([]string(nil), shell.runningJobIDs...),
			pendingNotification: append([]shellNotificationIdentity(nil), shell.pendingNotification...),
			terminalWatchJobIDs: append([]string(nil), shell.terminalWatchJobIDs...),
			unnotifiedTerminal:  append([]shellNotificationIdentity(nil), shell.unnotifiedTerminal...),
			suppressOwnerNotify: covered,
			ownerRests:          ownerRests,
		})
	}
	if c.stop == nil {
		return plans, nil
	}
	stop := c.stop
	// A pending journal entry outlives its enqueue receipt. Only an admitted
	// publisher can still touch the receiver while this stop is in force.
	for token := range stop.watchDeliveries {
		if receipt := c.watchDeliveries[token]; receipt != nil && receipt.parked {
			delete(c.watchDeliveries, token)
			delete(stop.watchDeliveries, token)
			c.evidenceVersion++
		}
	}
	if len(stop.active) != 0 || len(stop.starts) != 0 || len(stop.work) != 0 || len(stop.quietClaims) != 0 || len(stop.steeringClaims) != 0 || len(stop.modelClaims) != 0 || len(stop.settlementClaims) != 0 || len(stop.watchEnqueues) != 0 || len(stop.watchDeliveries) != 0 {
		return plans, nil
	}
	if stop.cleaningWatches {
		return plans, nil
	}
	if !stop.watchesCleaned {
		version := c.evidenceVersion
		if err := c.discardStoppedWatchesLocked(stop); err != nil {
			return plans, err
		}
		stop.watchesCleaned = true
		if version != c.evidenceVersion {
			return plans, errDelegateTargetBusy
		}
	}
	// Every generation has settled; only tracked delivery admissions remain.
	deliveryPlans, deliveryWakes, deliveryErr := c.acknowledgeRetryableStopDeliveriesLocked(stop)
	if len(deliveryWakes) != 0 {
		wakeAfterUnlock = func() error {
			var wakeErrs []error
			for _, wake := range deliveryWakes {
				wakeErrs = append(wakeErrs, c.wakeDeliveryReceiverAt(wake.receiver, wake.attentionIDs))
			}
			return errors.Join(wakeErrs...)
		}
	}
	if deliveryErr != nil {
		// The delivery acknowledgments failed, but the warnings this pass already
		// settled are not part of that failure. Each one names a receipt that was
		// abandoned during this pass and cannot be settled again, so returning
		// empty plans here would erase the only record of a lost result. Hand the
		// warnings back with the error: the drain publishes them before it
		// returns, and every caller that would execute plans returns on the
		// error instead.
		return delegateMutationPlans{warnings: deliveryPlans.warnings}, deliveryErr
	}
	plans.updates = append(plans.updates, deliveryPlans.updates...)
	plans.deliveries = append(plans.deliveries, deliveryPlans.deliveries...)
	plans.warnings = append(plans.warnings, deliveryPlans.warnings...)
	if len(stop.deliveries) != 0 {
		// A receipt still in flight will untrack itself when its executor
		// commits or abandons it, waking this drain.
		return plans, nil
	}
	ids := make([]string, 0, len(stop.members))
	for id := range stop.members {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		attention := append([]string(nil), evidence.attention[id]...)
		// A wake noted after the evidence snapshot was taken is bound to this
		// stop member exactly the same way: its transcript open is already
		// durable (the arm paths append before they note), so the same discard
		// machinery resolves it. The controller mutex is held across this
		// check and the completion append below, so a wake cannot slip into
		// that window twice and leak past the completed stop.
		if aggregate := c.durable[id]; aggregate != nil {
			// The queue is the single authority for owed attention. A transcript
			// row the queue already resolved is history, not work: child
			// resolutions are store-only now, so no marker retires it and the
			// stop must not plan its discard forever.
			owed := attention[:0]
			for _, attentionID := range attention {
				if _, resolved := aggregate.ResolvedAttention[attentionID]; resolved {
					continue
				}
				owed = append(owed, attentionID)
			}
			attention = owed
			for _, row := range aggregate.PendingAttention {
				attentionID := row.AttentionID
				if !slices.Contains(attention, attentionID) {
					attention = append(attention, attentionID)
				}
			}
		}
		slices.Sort(attention)
		for _, attentionID := range attention {
			if attentionID == "" {
				continue
			}
			var runtime *Session
			if live := c.live[id]; live != nil {
				runtime = live.runtime
			}
			plans.attention = append(plans.attention, delegateAttentionCleanupPlan{
				requestSeq:      stop.requestSeq,
				evidenceVersion: evidence.evidenceVersion,
				delegateID:      id,
				transcriptRef:   c.durable[id].Descriptor.TranscriptRef,
				attentionID:     attentionID,
				disposition:     attentionfold.Discarded,
				runtime:         runtime,
			})
			return plans, nil
		}
	}
	if len(plans.shellRepairs) != 0 || len(plans.attention) != 0 {
		return plans, nil
	}
	if _, err := c.appendLocked(delegatestore.Event{
		Kind:       delegatestore.EventDelegateSubtreeStopCompleted,
		DelegateID: stop.targetID,
		SubtreeStopCompleted: &delegatestore.SubtreeStopCompleted{
			RequestSeq: stop.requestSeq,
		},
	}); err != nil {
		// The plans are returned WITH the error, not instead of it. A lost result
		// is discovered by removing the receipt that can no longer be answered,
		// so the warning that records it exists only in this pass: the receipt is
		// gone from memory and no later pass can settle it again. Returning empty
		// plans here would make the one fact worth reporting depend on a journal
		// append that just failed.
		//
		// Callers that execute plans return on error and discard them, so nothing
		// here is delivered twice; the close drain publishes the warnings before
		// it returns this error.
		return plans, err
	}
	close(stop.done)
	c.stop = nil
	c.evidenceVersion++
	for _, id := range ids {
		// Reserve before a successor can start. Only watches whose receiver
		// survived the stop can still owe a run-end notice.
		lease := delegateLease{delegateID: id, generation: c.durable[id].Generation}
		if handoff := c.reserveWatchRunEndLocked(lease); handoff != nil {
			watchHandoffs = append(watchHandoffs, handoff)
		}
		plans.updates = append(plans.updates, c.capturedPlanLocked(id))
	}
	allIDs = make([]string, 0, len(c.durable))
	for id := range c.durable {
		allIDs = append(allIDs, id)
	}
	slices.Sort(allIDs)
	for _, id := range allIDs {
		aggregate := c.durable[id]
		if aggregate == nil || len(aggregate.PendingDeliveries) == 0 {
			continue
		}
		if plan := c.newHeadDeliveryPlanLocked(id, aggregate.PendingDeliveries[0].DeliveryID); plan != nil {
			plans.deliveries = append(plans.deliveries, *plan)
		}
	}
	return plans, nil
}

func (c *delegateTreeController) reconcileRecoveryRequiredStopLocked() (delegateMutationPlans, context.CancelFunc, error) {
	if c.stop == nil {
		return delegateMutationPlans{}, nil, nil
	}
	stop := c.stop
	// A tracked delivery receipt is not generation work. The recovered
	// generation must finalize even while an independent delivery admission
	// outlives it; Reconcile retries that receipt's acknowledgment once every
	// generation has settled.
	if len(stop.starts) != 0 || len(stop.work) != 0 || len(stop.quietClaims) != 0 || len(stop.steeringClaims) != 0 || len(stop.modelClaims) != 0 || len(stop.watchEnqueues) != 0 || len(stop.watchDeliveries) != 0 {
		return delegateMutationPlans{}, nil, nil
	}
	leases := make([]delegateLease, 0, len(stop.active))
	for lease := range stop.active {
		leases = append(leases, lease)
	}
	slices.SortFunc(leases, func(a, b delegateLease) int {
		if c := cmp.Compare(a.delegateID, b.delegateID); c != 0 {
			return c
		}
		return cmp.Compare(a.generation, b.generation)
	})
	for _, lease := range leases {
		if _, covered := stop.members[lease.delegateID]; !covered {
			continue
		}
		aggregate, live, err := c.exactLeaseLocked(lease)
		if err != nil || aggregate.Phase != delegatestore.PhaseStopping || aggregate.PendingStopSeq != stop.requestSeq || !live.recoveryRequired {
			continue
		}
		if live.recoveryRunnerPending {
			continue
		}
		if len(live.attentionIDs) != 0 {
			return delegateMutationPlans{attention: []delegateAttentionCleanupPlan{{
				lease:         lease,
				delegateID:    lease.delegateID,
				transcriptRef: aggregate.Descriptor.TranscriptRef,
				attentionID:   live.attentionIDs[0],
				runtime:       live.runtime,
				stabilize:     true,
			}}}, nil, nil
		}
		plans, cancel, finishErr := c.executeFinishDecisionLocked(c.reduceStoppedGenerationFinishIntent(finishIntent{
			lease: lease,
			latch: finishLatchNone,
		}))
		if finishErr != nil {
			return delegateMutationPlans{}, nil, fmt.Errorf("reconcile delegate %s recovery-required stop: %w", lease.delegateID, finishErr)
		}
		return plans, cancel, nil
	}
	return delegateMutationPlans{}, nil, nil
}

// delegateDeliveryWake is one grouped post-commit wake for the acknowledgments
// the stop retried itself: one per receiver, carrying every attention ID that
// receiver must arm.
type delegateDeliveryWake struct {
	receiver     delegateDeliveryReceiver
	attentionIDs []string
}

// acknowledgeRetryableStopDeliveriesLocked retries the durable acknowledgment
// for retryable admissions the stop tracks: their receiver-side write already
// committed and only the acknowledgment append failed, while the executor that
// owned the plan has returned. Without the retry the stop waits on a receipt
// no plan can resolve. In-flight receipts are left to their owners; an inline
// receipt whose owning tool commit is gone is abandoned and its lost result
// recorded.
//
// The acks commit one receipt at a time, but the snapshots, owner replays, and
// wakes are planned once per touched delegate, owner, and receiver after the
// loop: the common case is several receipts under one owner, where a plan per
// receipt would rescan the whole store under c.mu and wake the same receiver
// once per receipt. The returned wakes mirror deliverDelegatePacket's
// post-commit wake for the caller to run outside c.mu. The caller holds c.mu.
func (c *delegateTreeController) acknowledgeRetryableStopDeliveriesLocked(stop *delegateStopState) (delegateMutationPlans, []delegateDeliveryWake, error) {
	tokens := slices.Collect(maps.Keys(stop.deliveries))
	slices.SortFunc(tokens, func(a, b delegateDeliveryToken) int { return cmp.Compare(a.processID, b.processID) })
	updated := make(map[string]struct{})
	owners := make(map[string]struct{})
	var lost []events.WarningData
	liveOrder := make([]*Session, 0)
	liveIDs := make(map[*Session][]string)
	cold := false
	buildPlans := func() delegateMutationPlans {
		plans := c.deliveryAckPlansLocked(
			slices.Sorted(maps.Keys(updated)),
			slices.Sorted(maps.Keys(owners)),
		)
		plans.warnings = append(plans.warnings, lost...)
		return plans
	}
	buildWakes := func() []delegateDeliveryWake {
		wakes := make([]delegateDeliveryWake, 0, len(liveOrder)+1)
		for _, receiver := range liveOrder {
			wakes = append(wakes, delegateDeliveryWake{
				receiver:     receiver,
				attentionIDs: liveIDs[receiver],
			})
		}
		if cold {
			wakes = append(wakes, delegateDeliveryWake{receiver: coldDelegateDeliveryReceiver{}})
		}
		return wakes
	}
	for _, token := range tokens {
		receipt := c.deliveries[token.processID]
		if receipt == nil || receipt.token != token {
			continue
		}
		// A caller-committed inline receipt already persisted its result in
		// the caller's tool round; only its store acknowledgment is
		// outstanding, so it falls through to the ordinary retry.
		if receipt.inline {
			if receipt.commitQueued || (receipt.callerCommitted && !receipt.retryable) {
				// A live tool round still owns the reply and will complete it.
				continue
			}
			if !receipt.retryable {
				if owner, ok := c.deliveryReceiverLocked(receipt.ownerID).(*Session); ok && owner != nil {
					// The reply has not queued its commit yet; wait for it.
					continue
				}
				// No owner can complete the receipt: it was never answered by
				// its tool round. Abandon it and record the lost result.
				_, _ = c.completeDeliveryAckLocked(token, false)
				lost = append(lost, events.WarningData{
					Message:    fmt.Sprintf("delegate %s delivery %s result lost: its owning tool commit is gone", receipt.delegateID, token.deliveryID),
					Source:     "delegate",
					Code:       events.WarningCodeDelegateDeliveryResultLost,
					DelegateID: receipt.delegateID,
				})
				continue
			}
			// A retryable reply already persisted the receipt's result; only
			// its acknowledgment failed, so retry it like a non-inline receipt.
		} else if !receipt.retryable {
			continue
		}
		ack, err := c.completeDeliveryAckLocked(token, true)
		if err != nil {
			if errors.Is(err, errDelegateStaleLease) {
				continue
			}
			if errors.Is(err, errDelegateNotControllable) || !delegateJournalCanRecover(err) {
				// A closed store joins errDelegateNotControllable: production
				// never swaps c.store, so the retry would poll forever.
				//
				// The lost-result warnings already accumulated above still ride
				// this result. They are NOT delivery replay plans -- the pass is
				// abandoning this receipt's acknowledgment, not replaying any --
				// but they are news about receipts that are already gone from the
				// store, so no later pass can rediscover them. Throwing them away
				// here would discard a finding this same pass had proved.
				plans := delegateMutationPlans{warnings: append([]events.WarningData(nil), lost...)}
				return plans, buildWakes(), fmt.Errorf("acknowledge stopped delegate delivery %s: %w", token.deliveryID, err)
			}
			// A transient append failure keeps the receipt tracked. Re-arm the
			// stop's progress so the parked drain retries after the store
			// returns instead of exiting with the driver. Replay the owners
			// touched before the failure and give their claims back, as a
			// per-receipt retry did: dropping a claim resolves the inline
			// waiter it took, so no waiter is stranded across the retry.
			plans := buildPlans()
			c.dropDeliveryPlanClaimsLocked(plans)
			plans.deliveries = nil
			c.rearmStopDeliveryRetryLocked(stop)
			return plans, buildWakes(), nil
		}
		if !ack.planned {
			continue
		}
		if ack.ownerChanged {
			updated[ack.ownerID] = struct{}{}
		}
		updated[ack.delegateID] = struct{}{}
		owners[ack.ownerID] = struct{}{}
		if receiver := c.deliveryReceiverLocked(ack.ownerID); receiver != nil {
			switch receiver := receiver.(type) {
			case *Session:
				if _, seen := liveIDs[receiver]; !seen {
					liveOrder = append(liveOrder, receiver)
				}
				liveIDs[receiver] = append(liveIDs[receiver], delegateAttentionID(token.deliveryID))
			case coldDelegateDeliveryReceiver:
				cold = true
			}
		}
	}
	return buildPlans(), buildWakes(), nil
}

// noteDelegateDeliveryCommitQueued records that an inline receipt's owning
// tool commit is queued on its session and can still complete it. The caller
// holds no session lock. c.mu is the only lock taken here: a session pumping
// deliveries holds its delivery mutex across BeginDelivery, so reading that
// session's map from Reconcile would invert the lock order.
func (c *delegateTreeController) noteDelegateDeliveryCommitQueued(token delegateDeliveryToken) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if receipt := c.deliveries[token.processID]; receipt != nil && receipt.token == token {
		receipt.commitQueued = true
	}
}

// noteDelegateDeliveryCommitTaken clears the queued mark when the tool round
// takes its commit: the round now owns the reply and will complete the receipt
// or leave it retryable for the acknowledgment.
func (c *delegateTreeController) noteDelegateDeliveryCommitTaken(token delegateDeliveryToken) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if receipt := c.deliveries[token.processID]; receipt != nil && receipt.token == token {
		receipt.commitQueued = false
	}
}

// delegateStopDeliveryRetryDelay spaces retries of a stop delivery
// acknowledgment whose append failed, so a store outage does not hot-loop the
// drain.
const delegateStopDeliveryRetryDelay = 50 * time.Millisecond

// rearmStopDeliveryRetryLocked schedules one wake for a transient stop-delivery
// acknowledgment failure. The caller holds c.mu; the drain parks on progress
// until that wake, so repeated failures do not stack timers.
func (c *delegateTreeController) rearmStopDeliveryRetryLocked(stop *delegateStopState) {
	if stop == nil {
		return
	}
	// Take back the progress signal the failed attempt just queued: the drain
	// must park until this retry rather than spin on the same store error.
	// Drain it even when a retry is already armed: the failed attempt queued
	// its own token, and leaving it would let the drain spin to the armed
	// timer instead of parking.
	select {
	case <-stop.progress:
	default:
	}
	if stop.retryArmed {
		return
	}
	stop.retryArmed = true
	time.AfterFunc(delegateStopDeliveryRetryDelay, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.stop != stop {
			return
		}
		stop.retryArmed = false
		c.signalStopProgressLocked()
	})
}

// dropDeliveryPlanClaimsLocked gives back the claims a replay created: a
// claimed delivery is never re-planned, so an abandoned batch must release
// them, and releasing a plan's claim resolves the inline waiter it took.
func (c *delegateTreeController) dropDeliveryPlanClaimsLocked(plans delegateMutationPlans) {
	for _, plan := range plans.deliveries {
		c.dropDeliveryClaimLocked(plan)
	}
}

// reportDelegateWakeError logs a best-effort delivery wake failure. The
// attention arm retries on its own.
func (c *delegateTreeController) reportDelegateWakeError(err error) {
	if c == nil || err == nil {
		return
	}
	c.mu.Lock()
	root := c.rootRuntime
	c.mu.Unlock()
	if root != nil {
		root.emit(delivery.WarningDataFromError("delegate delivery wake failed", err))
	}
}

// wakeDeliveryReceiverAt posts the wake for attentionIDs. The committed queue
// events it journals clear every user-stop hold in the same store Apply.
func (c *delegateTreeController) wakeDeliveryReceiverAt(receiver delegateDeliveryReceiver, attentionIDs []string) error {
	switch receiver := receiver.(type) {
	case *Session:
		if receiver == nil {
			return nil
		}
		if receiver.isRootDelegateAttentionReceiver() {
			return receiver.armDelegateAttentions(attentionIDs)
		}
		// A non-root receiver gets the same durable arm the root gets
		// (#6330): armDelegateAttentions opens the receiver's attention
		// in the controller, waits out a racing attention start, and
		// paces a retry of its own when the arm refuses, so the wake
		// outlives the one-shot notify that stranded a parked lane
		// whenever its next drive was refused. The arm wakes the
		// receiver once for the batch when it arms anything; when it
		// refuses before that wake, the committed delivery still wakes
		// the receiver exactly once, as it did before the arm — the
		// wake is the delivery's own, and the arm's paced retry owns
		// only the re-arm.
		if err := receiver.armDelegateAttentions(attentionIDs); err != nil {
			c.reportDelegateWakeError(err)
			receiver.notify()
		}
		// The lane's own wake cannot start its consumption generation —
		// that drive is gated to the root — so the root's attention
		// drive is poked and its paced retry armed: a selection or start
		// guard that refuses now (a finishing generation, a leftover
		// binding) is retried with backoff while the receiver still owes
		// attention, instead of stranding silently.
		c.retryDelegateAttentionLater()
		c.notifyDelegateAttention()
	case coldDelegateDeliveryReceiver:
		c.retryDelegateAttentionLater()
		c.notifyDelegateAttention()
	}
	return nil
}

func (c *delegateTreeController) closeMissingRestoreInputs(reasons map[string]string) (delegateMutationPlans, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ids := make([]string, 0, len(reasons))
	for id := range reasons {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	plans := delegateMutationPlans{}
	for _, id := range ids {
		reason := reasons[id]
		aggregate := c.durable[id]
		if aggregate == nil || aggregate.Phase != delegatestore.PhaseIdle || !aggregate.Resumable || strings.TrimSpace(reason) == "" {
			continue
		}
		plan, err := c.appendResumabilityClosureLocked(id, delegatestore.Event{
			Kind:               delegatestore.EventDelegateResumabilityClosed,
			DelegateID:         id,
			ResumabilityClosed: &delegatestore.ResumabilityClosed{Reason: reason},
		})
		if err != nil {
			return delegateMutationPlans{}, err
		}
		c.evidenceVersion++
		plans.updates = append(plans.updates, plan)
	}
	return plans, nil
}

// repairPermanentlyUnreachableDelegateAttention transfers pending model-bound
// input only after resumability has closed monotonically. Transcript I/O is
// performed from an immutable tree snapshot without the controller mutex. It
// also transfers the attention of live descendants that a permanently closed
// ancestor fences off to the root session -- each message under its own
// original identity, so nothing is lost silently and no wake retries forever.
func repairPermanentlyUnreachableDelegateAttention(c *delegateTreeController) error {
	if c == nil {
		return errors.New("delegate controller is nil")
	}
	c.mu.Lock()
	stateDir := c.stateDir
	rootSessionID := c.rootSessionID
	open := c.attentionOpen.OrDefault()
	now := c.now
	ids := make([]string, 0, len(c.durable))
	for id, aggregate := range c.durable {
		if aggregate != nil && !aggregate.Resumable && aggregate.Phase == delegatestore.PhaseClosed {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	plans := make([]delegateAttentionTransferPlan, 0, len(ids))
	for _, id := range ids {
		aggregate := c.durable[id]
		targetID := c.durable.NearestReachableAttentionAncestor(aggregate.Descriptor.ParentDelegateID)
		targetRef := ""
		if targetID != "" {
			targetRef = c.durable[targetID].Descriptor.TranscriptRef
		}
		plans = append(plans, delegateAttentionTransferPlan{
			sourceDelegateID: id,
			sourceRef:        aggregate.Descriptor.TranscriptRef,
			targetDelegateID: targetID,
			targetRef:        targetRef,
		})
	}
	fencedIDs := make([]string, 0, len(c.durable))
	for id, aggregate := range c.durable {
		if aggregate == nil || !aggregate.Resumable || aggregate.Phase != delegatestore.PhaseIdle || aggregate.PendingStopSeq != 0 {
			continue
		}
		blocked, closedAncestorID := c.ancestorFenceLocked(aggregate.Descriptor.ParentDelegateID)
		if !blocked || closedAncestorID == "" {
			continue
		}
		fencedIDs = append(fencedIDs, id)
	}
	slices.Sort(fencedIDs)
	for _, id := range fencedIDs {
		// A live descendant fenced off permanently transfers straight to the
		// root: an empty target is the existing "escalate to root" shape below.
		plans = append(plans, delegateAttentionTransferPlan{
			sourceDelegateID: id,
			sourceRef:        c.durable[id].Descriptor.TranscriptRef,
		})
	}
	// A source transcript keeps the rendered message after a journal resolution,
	// because a child delegate's resolution is store-only. Transfer only what the
	// journal still owes, or a discarded row would be delivered again.
	resolved := make(map[string]map[string]struct{}, len(plans))
	for _, plan := range plans {
		if aggregate := c.durable[plan.sourceDelegateID]; aggregate != nil && len(aggregate.ResolvedAttention) != 0 {
			set := make(map[string]struct{}, len(aggregate.ResolvedAttention))
			for attentionID := range aggregate.ResolvedAttention {
				set[attentionID] = struct{}{}
			}
			resolved[plan.sourceDelegateID] = set
		}
	}
	c.mu.Unlock()
	for _, plan := range plans {
		sourcePath, sourceSessionID, err := delivery.DelegateTranscriptPathFromRef(stateDir, plan.sourceRef)
		if err != nil {
			return fmt.Errorf("delegate %s source transcript: %w", plan.sourceDelegateID, err)
		}
		targetPath := transcriptPath(stateDir, rootSessionID)
		targetSessionID := rootSessionID
		if plan.targetDelegateID != "" {
			targetPath, targetSessionID, err = delivery.DelegateTranscriptPathFromRef(stateDir, plan.targetRef)
			if err != nil {
				return fmt.Errorf("delegate %s ancestor %s transcript: %w", plan.sourceDelegateID, plan.targetDelegateID, err)
			}
		}
		fold, err := attentionfold.Read(sourcePath, sourceSessionID)
		if err != nil {
			return fmt.Errorf("delegate %s attention fold: %w", plan.sourceDelegateID, err)
		}
		for _, attentionID := range fold.PendingIDs() {
			if _, done := resolved[plan.sourceDelegateID][attentionID]; done {
				continue
			}
			message := fold.Content[attentionID]
			if _, err := delivery.AppendColdAttentionMessage(targetPath, targetSessionID, attentionID, message, now(), open); err != nil {
				return fmt.Errorf("delegate %s transfer attention %s: %w", plan.sourceDelegateID, attentionID, err)
			}
			// The source is resolved in the journal alone: its transcript keeps
			// the rendered message, and a read-only source still transfers.
			if err := c.forgetTransferredDelegateAttention(plan.sourceDelegateID, attentionID); err != nil {
				return fmt.Errorf("delegate %s discard transferred attention %s: %w", plan.sourceDelegateID, attentionID, err)
			}
		}
	}
	return nil
}

// repairableShellEvidenceLocked removes process work that still has an exact
// live receipt. A delegate's journal also holds the commands its own delegates
// run, so a receipt counts whoever owns it. An uncommitted receipt of the
// delegate or of one it owns defers the delegate because the durable job
// identity is not known yet and therefore cannot be excluded safely.
func (c *delegateTreeController) repairableShellEvidenceLocked(delegateID string, evidence shellRuntimeLossEvidence) (shellRuntimeLossEvidence, bool) {
	liveJobIDs := make(map[string]struct{})
	for _, work := range c.work {
		if work == nil {
			continue
		}
		if work.committed {
			liveJobIDs[work.jobID] = struct{}{}
			continue
		}
		owner := c.durable[work.owner.delegateID]
		if work.owner.delegateID == delegateID || owner != nil && owner.Descriptor.ParentDelegateID == delegateID {
			return shellRuntimeLossEvidence{}, false
		}
	}
	if len(liveJobIDs) == 0 {
		return evidence, true
	}
	filtered := shellRuntimeLossEvidence{}
	for _, jobID := range evidence.runningJobIDs {
		if _, live := liveJobIDs[jobID]; !live {
			filtered.runningJobIDs = append(filtered.runningJobIDs, jobID)
		}
	}
	for _, notification := range evidence.pendingNotification {
		if _, live := liveJobIDs[notification.jobID]; !live {
			filtered.pendingNotification = append(filtered.pendingNotification, notification)
		}
	}
	for _, jobID := range evidence.terminalWatchJobIDs {
		if _, live := liveJobIDs[jobID]; !live {
			filtered.terminalWatchJobIDs = append(filtered.terminalWatchJobIDs, jobID)
		}
	}
	for _, notification := range evidence.unnotifiedTerminal {
		if _, live := liveJobIDs[notification.jobID]; !live {
			filtered.unnotifiedTerminal = append(filtered.unnotifiedTerminal, notification)
		}
	}
	return filtered, true
}

// Scoped evidence proves every shell ledger and exactly the current stop's
// attention membership. An omitted member is not an empty pending-attention set.
func delegateStopReconcileEvidenceMatchesState(evidence delegateReconcileEvidence, state delegatestore.State, stop *delegateStopState) bool {
	if stop == nil || evidence.stopRequestSeq != stop.requestSeq || len(evidence.shells) != len(state) || len(evidence.attention) != len(stop.members) {
		return false
	}
	for id, aggregate := range state {
		if aggregate == nil {
			return false
		}
		if _, exists := evidence.shells[id]; !exists {
			return false
		}
	}
	for id := range stop.members {
		if state[id] == nil {
			return false
		}
		if _, exists := evidence.attention[id]; !exists {
			return false
		}
	}
	return true
}

func delegateReconcileEvidenceMatchesState(evidence delegateReconcileEvidence, state delegatestore.State) bool {
	if len(evidence.shells) != len(state) || len(evidence.attention) != len(state) {
		return false
	}
	for id, aggregate := range state {
		if aggregate == nil {
			return false
		}
		if _, exists := evidence.shells[id]; !exists {
			return false
		}
		if _, exists := evidence.attention[id]; !exists {
			return false
		}
	}
	return true
}

func (c *delegateTreeController) ReportAttentionResolved(requestSeq, evidenceVersion uint64, delegateID, attentionID string, disposition attentionfold.Resolution, runtime *Session) (delegateMutationPlans, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stop == nil || c.stop.requestSeq != requestSeq || c.evidenceVersion != evidenceVersion || attentionID == "" || disposition != attentionfold.Discarded {
		return delegateMutationPlans{}, errDelegateStaleLease
	}
	if _, covered := c.stop.members[delegateID]; !covered {
		return delegateMutationPlans{}, errDelegateStaleLease
	}
	var currentRuntime *Session
	if live := c.live[delegateID]; live != nil {
		currentRuntime = live.runtime
	}
	if currentRuntime != runtime {
		return delegateMutationPlans{}, errDelegateStaleLease
	}
	if err := c.forgetDelegateAttentionLocked(delegateID, attentionID); err != nil {
		return delegateMutationPlans{}, err
	}
	c.evidenceVersion++
	return delegateMutationPlans{}, nil
}

func (c *delegateTreeController) ReportAttentionConsumed(lease delegateLease, attentionID string, runtime *Session) (delegateMutationPlans, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	aggregate, live, err := c.exactLeaseLocked(lease)
	if err != nil || attentionID == "" || aggregate.Trigger != delegatestore.TriggerAttention || live.runtime != runtime {
		return delegateMutationPlans{}, errDelegateStaleLease
	}
	index := -1
	for i, id := range live.attentionIDs {
		if id == attentionID {
			index = i
			break
		}
	}
	if index < 0 {
		return delegateMutationPlans{}, errDelegateStaleLease
	}
	live.attentionIDs = append(live.attentionIDs[:index], live.attentionIDs[index+1:]...)
	if err := c.forgetDelegateAttentionLocked(lease.delegateID, attentionID); err != nil {
		return delegateMutationPlans{}, err
	}
	c.evidenceVersion++
	return delegateMutationPlans{updates: []delegateUpdatePlan{c.capturedPlanLocked(lease.delegateID)}}, nil
}

func (c *delegateTreeController) ReportAttentionStabilized(lease delegateLease, attentionID string, runtime *Session) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	aggregate, live, err := c.exactLeaseLocked(lease)
	if err != nil || attentionID == "" || aggregate.Phase != delegatestore.PhaseStopping || !live.recoveryRequired || live.runtime != runtime {
		return errDelegateStaleLease
	}
	index := -1
	for i, id := range live.attentionIDs {
		if id == attentionID {
			index = i
			break
		}
	}
	if index < 0 {
		return errDelegateStaleLease
	}
	live.attentionIDs = append(live.attentionIDs[:index], live.attentionIDs[index+1:]...)
	c.evidenceVersion++
	c.signalStopProgressLocked()
	return nil
}

func (c *delegateTreeController) executeDelegateAttentionCleanup(plan delegateAttentionCleanupPlan) error {
	if plan.stabilize {
		if plan.runtime == nil {
			return errDelegateDeliveryReceiverUnavailable
		}
		if err := plan.runtime.stabilizeAttentionForStop(plan.attentionID); err != nil {
			return err
		}
		return c.ReportAttentionStabilized(plan.lease, plan.attentionID, plan.runtime)
	}
	// The queue is the only authority: ReportAttentionConsumed and
	// ReportAttentionResolved each resolve the row in delegatestore, and a
	// repeat forget of an already-resolved row appends nothing. No
	// child transcript marker is written, so a stop resolves cleanly with no
	// attached transcript writer.
	if plan.disposition == attentionfold.Consumed {
		_, err := c.ReportAttentionConsumed(plan.lease, plan.attentionID, plan.runtime)
		return err
	}
	_, err := c.ReportAttentionResolved(plan.requestSeq, plan.evidenceVersion, plan.delegateID, plan.attentionID, plan.disposition, plan.runtime)
	return err
}

// delegateRuntimeLost is the outcome reason of a run whose daemon died.
const delegateRuntimeLost = "runtime_lost"

func (c *delegateTreeController) reconcileRuntimeLostFromEvidenceLocked() (delegateMutationPlans, error) {
	plans := delegateMutationPlans{}
	remaining := c.reconcileOrder[:0]
	for _, lease := range c.reconcileOrder {
		aggregate := c.durable[lease.delegateID]
		if aggregate == nil || !aggregate.CurrentRunOpen || aggregate.Generation != lease.generation {
			continue
		}
		if live := c.live[lease.delegateID]; live != nil && live.binding != nil && live.binding.Lease() == lease {
			remaining = append(remaining, lease)
			continue
		}
		endedAt := c.now()
		inlineOnly := aggregate.InlineOnly
		deliveryID := delegateDeliveryID(lease.delegateID, lease.generation)
		var events []delegatestore.Event
		switch aggregate.Phase {
		case delegatestore.PhaseRunning:
			packet := delegatestore.TerminalPacket{
				Kind:    delegatestore.PacketTerminalError,
				Message: json.RawMessage(`"delegate runtime was lost before the generation settled"`),
			}
			terminal, finish := terminalFinishBatch(lease, delegatestore.OutcomeFailed, delegateRuntimeLost, endedAt, packet)
			events = []delegatestore.Event{terminal, finish}
			if inlineOnly {
				events = append(events, delegatestore.Event{
					Kind:       delegatestore.EventDelegateDeliveryAcknowledged,
					DelegateID: lease.delegateID,
					DeliveryAcknowledged: &delegatestore.DeliveryAcknowledged{
						DeliveryID: deliveryID,
					},
				})
			}
		case delegatestore.PhaseSettling:
			if aggregate.PreparedTerminal == nil {
				return delegateMutationPlans{}, fmt.Errorf("reconcile delegate %s: settling without prepared terminal", lease.delegateID)
			}
			settled := settledGenerationFinish(*aggregate.PreparedTerminal, delegateFinish{})
			if !settled.prepared.endedAt.IsZero() {
				endedAt = settled.prepared.endedAt
			}
			events = []delegatestore.Event{delegateRunFinishedEvent(
				lease,
				settled.outcome,
				settled.disposition,
				settled.reason,
				endedAt,
				deliveryID,
				nil,
			)}
			events = delegateFinishMetadataEvents(events, lease, settled.meta, settled.outcome, settled.reason)
			if inlineOnly && settled.disposition != delegatestore.DispositionCompletedNoAction {
				events = append(events, delegatestore.Event{
					Kind:       delegatestore.EventDelegateDeliveryAcknowledged,
					DelegateID: lease.delegateID,
					DeliveryAcknowledged: &delegatestore.DeliveryAcknowledged{
						DeliveryID: deliveryID,
					},
				})
			}
		case delegatestore.PhaseStopping:
			event, _ := stoppedGenerationFinishEvent(lease, nil, endedAt)
			events = []delegatestore.Event{event}
		default:
			return delegateMutationPlans{}, fmt.Errorf("reconcile delegate %s: open run has phase %s", lease.delegateID, aggregate.Phase)
		}
		if _, err := c.appendLocked(events...); err != nil {
			return delegateMutationPlans{}, fmt.Errorf("reconcile delegate %s runtime loss: %w", lease.delegateID, err)
		}
		c.evidenceVersion++
		plans.updates = append(plans.updates, c.capturedPlanLocked(lease.delegateID))
		if !inlineOnly {
			if delivery := c.newHeadDeliveryPlanLocked(lease.delegateID, deliveryID); delivery != nil {
				plans.deliveries = append(plans.deliveries, *delivery)
			}
		}
		plans.deliveries = append(plans.deliveries, c.replayDeliveriesForOwnerLocked(lease.delegateID)...)
	}
	c.reconcileOrder = remaining
	// Dismiss any orphaned InlineOnly pending deliveries left behind by a crash
	// after RunFinished so they never emit an L1 wake or block later generations.
	hasInlinePending := false
	for _, agg := range c.durable {
		if agg != nil && !agg.CurrentRunOpen && len(agg.PendingDeliveries) > 0 && agg.PendingDeliveries[0].InlineOnly {
			hasInlinePending = true
			break
		}
	}
	if hasInlinePending {
		for _, id := range slices.Sorted(maps.Keys(c.durable)) {
			agg := c.durable[id]
			if agg == nil || agg.CurrentRunOpen {
				continue
			}
			n, err := c.dismissInlineOnlyPendingDeliveriesLocked(id, 0)
			if err != nil {
				return delegateMutationPlans{}, fmt.Errorf("reconcile orphan inline delivery for %s: %w", id, err)
			}
			if n > 0 {
				c.signalStopProgressLocked()
			}
		}
	}
	return plans, nil
}

func (c *delegateTreeController) restorePendingStop(events []delegatestore.Event) error {
	var requestSeq uint64
	for _, aggregate := range c.durable {
		if aggregate == nil || aggregate.PendingStopSeq == 0 {
			continue
		}
		if requestSeq != 0 && requestSeq != aggregate.PendingStopSeq {
			return fmt.Errorf("restore delegate stops %d and %d", requestSeq, aggregate.PendingStopSeq)
		}
		requestSeq = aggregate.PendingStopSeq
	}
	if requestSeq == 0 {
		return nil
	}
	targetID, stateAtAdmission, err := delegatestore.StopAdmission(events, requestSeq)
	if err != nil {
		return err
	}
	members := make(map[string]struct{})
	for id, aggregate := range c.durable {
		if aggregate != nil && aggregate.PendingStopSeq == requestSeq {
			members[id] = struct{}{}
		}
	}
	previousLifecycle, outcome := classifyDelegateStopAdmission(stateAtAdmission, targetID, members)
	c.stop = &delegateStopState{
		requestSeq:        requestSeq,
		targetID:          targetID,
		previousLifecycle: previousLifecycle,
		outcome:           outcome,
		members:           members,
		active:            make(map[delegateLease]struct{}),
		starts:            make(map[uint64]struct{}),
		work:              make(map[delegateWorkToken]string),
		deliveries:        make(map[delegateDeliveryToken]struct{}),
		quietClaims:       make(map[uint64]struct{}),
		steeringClaims:    make(map[uint64]struct{}),
		modelClaims:       make(map[uint64]struct{}),
		settlementClaims:  make(map[uint64]struct{}),
		watchEnqueues:     make(map[uint64]struct{}),
		watchDeliveries:   make(map[uint64]struct{}),
		done:              make(chan struct{}),
		progress:          make(chan struct{}, 1),
	}
	return nil
}
