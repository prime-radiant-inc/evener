package agent

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/provenance"
)

// takeSendDriveGuard takes sub's drive guard for a send's start: it sets
// driving unless the child can't take a new generation now (a run, a drive
// or a finalizer in flight, or worktree disposal holding it), and reports
// whether it did. The sibling guard in driveDelegateAttention routes
// through startBlockedLocked too, and also refuses a closed or fatally gated
// child and a committed-send claim, which a send has already settled by this
// point.
// `running` goes false at the top of a run's finalize block, before
// FinishGeneration moves the aggregate back to idle and before finalizing is
// cleared, so the finalizer and dispose flags are read under the same sub.mu
// hold as running and driving.
func (s *Session) takeSendDriveGuard(sub *subagent) bool {
	if observer := s.cfg.testOnly.delegateSendChildResolved; observer != nil {
		observer(sub)
	}
	sub.mu.Lock()
	defer sub.mu.Unlock()
	if sub.startBlockedLocked() {
		return false
	}
	sub.driving = true
	return true
}

// releaseDriveGuard gives back a child's drive guard (sub.driving) that no run
// took over, and reports whether an attention drive was refused on the guard
// while it was held. An attention drive or notification turn that gets true
// re-drives the child (#3723). A send ignores the report: a send that fails
// re-drives the child in its rollback, and one that succeeds hands the child
// to a run that drains it.
func releaseDriveGuard(sub *subagent) bool {
	sub.mu.Lock()
	defer sub.mu.Unlock()
	sub.driving = false
	refused := sub.attentionDriveRefused
	sub.attentionDriveRefused = false
	return refused
}

// delegateFinalizationWaitCeiling bounds how long a send waits for a finished
// generation's finalize tail to release the delegate.
//
// TRIPWIRE: a hang guard only. The release is the tail's last local step
// (announce the result, then release), so it follows within milliseconds;
// this fires only when a tail never releases, and the send then refuses
// cleanly with target_busy.
const delegateFinalizationWaitCeiling = 10 * time.Second

// reserveStartAfterFinalization reserves a start for delegateID. A delegate
// whose finished generation is still finalizing is announced idle only as
// its finalize tail's last step, so while ReserveStart refuses for that
// reason alone the send waits for the release and reserves again, until it
// reserves, is refused for another reason, its context ends (the context's
// error), or delegateFinalizationWaitCeiling passes over the whole attempt
// (target_busy). A release that is ready wins over a context or ceiling that
// is ready at the same moment. This waits for admission, not for the
// delegate's reply, so max_wait_ms (which bounds the reply wait) doesn't
// govern it: a finalize tail releases within milliseconds.
func (s *Session) reserveStartAfterFinalization(ctx context.Context, actor delegateActor, delegateID string) (*delegateStartReservation, error) {
	reservation, err := s.delegateController.ReserveStart(actor, delegateID)
	finalizing, ok := errors.AsType[delegateFinalizingError](err)
	if !ok {
		return reservation, err
	}
	ceiling := delegateFinalizationWaitCeiling
	if override := s.cfg.testOnly.delegateFinalizationWaitCeiling; override != nil {
		ceiling = *override
	}
	timer := s.sclock().NewTimer(ceiling)
	defer timer.Stop()
	expired := false
	for ok {
		if !supervision.ChannelClosed(finalizing.released) {
			if expired {
				return nil, finalizationOutwaited()
			}
			if observe := s.cfg.testOnly.delegateSendAwaitingFinalization; observe != nil {
				observe()
			}
			select {
			case <-finalizing.released:
			case <-ctx.Done():
				if !supervision.ChannelClosed(finalizing.released) {
					return nil, ctx.Err()
				}
			case <-timer.C():
				// The ceiling covers the whole attempt: it fires once.
				expired = true
				if !supervision.ChannelClosed(finalizing.released) {
					return nil, finalizationOutwaited()
				}
			}
		}
		reservation, err = s.delegateController.ReserveStart(actor, delegateID)
		finalizing, ok = errors.AsType[delegateFinalizingError](err)
	}
	return reservation, err
}

// withBusyReason gives a target_busy refusal that reached the send without a
// reason (a race after the reservation, in CommitStart or AttachRuntime) the
// concurrent_send reason. Any other error, and a busy error that already
// carries a reason, is returned as is.
func withBusyReason(err error) error {
	if !errors.Is(err, errDelegateTargetBusy) {
		return err
	}
	if _, typed := errors.AsType[delegateBusyError](err); typed {
		return err
	}
	return busyBecause(delegateBusyConcurrentSend)
}

func finalizationOutwaited() error {
	return busyBecause(delegateBusyFinalizing)
}

// releaseFinishedGeneration releases runtime's finished generation so the
// delegate takes its next start, warning if the report fails.
func (s *Session) releaseFinishedGeneration(lease delegateLease, runtime *Session) {
	if err := s.delegateController.ReportFinalizationQuiesced(lease, runtime); err != nil {
		s.emit(delivery.WarningDataFromError("delegate finalization quiescence report failed", err))
	}
}

// send resumes delegateID with message. An inline agents.send supplies its
// send spec through ctx: it waits for the generation's reply even when
// maxWaitMS is zero, in which case only ctx bounds the wait, matching
// agents.run with no timeout. A direct delegate_send with maxWaitMS zero
// steers a running delegate instead, and a positive maxWaitMS bounds the wait.
func (runtime delegateRuntime) send(ctx context.Context, delegateID, message string, maxWaitMS int) delegateSendOutcome {
	s := runtime.owner
	sendSpec, _ := ctx.Value(ctxInlineDelegateSendSpecKey{}).(*inlineDelegateSendSpec)
	if sendSpec != nil {
		maxWaitMS = sendSpec.waitMS
	}
	failed := func(err error) delegateSendOutcome {
		return delegateSendOutcome{result: sendMessageFailed(delegateID, withBusyReason(err))}
	}
	if s == nil || s.delegateController == nil {
		return failed(errors.New("delegate controller is unavailable"))
	}
	retirementRelease, retirementErr := s.beginRetirementMutation("delegate")
	if retirementErr != nil {
		return failed(retirementErr)
	}
	defer retirementRelease()
	if delegateID == "" || message == "" {
		return failed(errors.New("invalid_request: delegate_id and message are required"))
	}
	actor, err := s.delegateActor(ctx)
	if err != nil {
		return failed(err)
	}
	if maxWaitMS > 0 {
		if observe := s.cfg.testOnly.delegateSendBeforePositiveWaitAdmission; observe != nil {
			observe()
		}
	}
	inline := sendSpec != nil || maxWaitMS > 0
	if !inline {
		if plans, steerErr := s.delegateController.Steer(ctx, actor, delegateID, message); steerErr == nil {
			_ = s.executeDelegateMutationPlans(plans)
			name := ""
			for _, update := range plans.updates {
				for _, row := range update.rows {
					if row.id == delegateID {
						name = row.descriptor.Name
						break
					}
				}
				if name != "" {
					break
				}
			}
			return delegateSendOutcome{result: sendMessageResult{
				Target:              delegateID,
				DelegateID:          delegateID,
				Type:                jobstore.DelegateResourceType,
				Status:              jobstore.StatusRunning,
				Name:                name,
				RunningInBackground: true,
				Action:              "steered",
			}}
		} else if !errors.Is(steerErr, errDelegateTargetBusy) {
			return failed(steerErr)
		}
	}
	reservation, err := s.reserveStartAfterFinalization(ctx, actor, delegateID)
	if err != nil {
		return failed(err)
	}
	abortStart := func(cause error) delegateSendOutcome {
		abortErr := s.delegateController.AbortStart(reservation)
		return failed(errors.Join(cause, abortErr))
	}
	// Claim the send-start window by CHILD SESSION ID, here, BEFORE the durable
	// commit rather than after it (#940). Claiming after CommitStart returned
	// left a window in which a wake-edge drive read the child as idle and could
	// launch a second, unleased turn on the session the commit was about to run;
	// the reservation already carries the child session id, so the claim can
	// precede the commit and that window does not exist. The claim is handed to
	// the run at the point `running` is set and released by the deferred rollback
	// on every exit that does not hand ownership over, including a failed
	// CommitStart below.
	committedChildID := strings.TrimSpace(reservation.descriptor.ChildSessionID)
	committedClaimHeld := false
	if committedChildID != "" {
		if !s.claimChildCommittedSendStart(committedChildID) {
			return abortStart(busyBecause(delegateBusyConcurrentSend))
		}
		committedClaimHeld = true
	}
	defer func() {
		if committedClaimHeld {
			if observer := s.cfg.testOnly.delegateSendRollbackBeforeRedrive; observer != nil {
				observer(committedChildID)
			}
			s.releaseChildCommittedSendStart(committedChildID)
			// The claim refused every drive for the claimed child that landed
			// while it was held -- a child notification arriving mid-window runs
			// the child's notify, driveChildIfNotStopGated, which returns early on
			// the claim, and driveDelegateAttention refuses the stable
			// attention the same way -- so that wake is DROPPED. The run about to
			// launch would have drained the child's queue, but this exit did not
			// hand a run over (the claim is still held here), so re-drive the
			// claimed child's queued notifications, watch sends and armed stable
			// attention or the dropped wake can sit undriven forever. The re-drive
			// is scoped to committedChildID because the claim only gated that
			// child, so only that child can hold a wake it swallowed. The hand-off
			// path clears committedClaimHeld before this defer runs, so it never
			// re-drives: the handed-over run drains the queue itself, and
			// re-driving there would launch the second turn this claim prevents.
			// This runs from the deferred rollback after every failure exit
			// (aborted reservation, failed commit, failed restore, blocked
			// hand-off, start-input failure), and send holds no lock here.
			s.redriveLiveChild(committedChildID)
		}
	}()
	if observer := s.cfg.testOnly.delegateSendStartClaimed; observer != nil {
		observer(committedChildID)
	}
	// A resident child takes this generation only if it is free, so its
	// drive guard is taken before the commit: a busy child refuses the send
	// with nothing written. A cold child is restored from the committed start,
	// which owns the restore, so its guard is taken after the commit below.
	// guarded holds the guard until the run takes it over; every other exit
	// releases it here, before the claim's rollback re-drives the child.
	var guarded *subagent
	defer func() {
		if guarded != nil {
			releaseDriveGuard(guarded)
		}
	}()
	if committedChildID != "" {
		if resident := s.subagents.get(committedChildID); resident != nil && resident.sess != nil {
			if !s.takeSendDriveGuard(resident) {
				return abortStart(busyBecause(delegateBusyConcurrentSend))
			}
			guarded = resident
		}
	}
	var (
		releaseCodeSlot func()
		slotTransferred bool
	)
	defer func() {
		if releaseCodeSlot != nil && !slotTransferred {
			releaseCodeSlot()
		}
	}()
	if sendSpec != nil {
		if slices.Contains(reservation.descriptor.ToolNameCeiling, "run_code") && s.codeWorkerPool != nil && s.codeWorkerPool.HasSpawnFn() {
			rel, ok := s.codeWorkerPool.ReserveDescendantSlotFor(reservation.descriptor.ChildSessionID)
			if !ok {
				return abortStart(errCodeWorkerHeadroomExhausted)
			}
			releaseCodeSlot = rel
		}
		if err := s.delegateController.markReservationInlineOnly(reservation, sendSpec.cellID, sendSpec.outerCallID); err != nil {
			return abortStart(err)
		}
	}
	var waiter *delegateInlineWaiter
	if inline {
		waiter, err = s.delegateController.RegisterInlineWaiter(reservation)
		if err != nil {
			return abortStart(err)
		}
	}
	started, err := s.delegateController.CommitStart(reservation)
	if err != nil {
		return failed(err)
	}
	sub, restored, finishRestore, err := runtime.restoreIdleForSend(started)
	adopted := false
	fail := func(cause error) delegateSendOutcome {
		if adopted {
			return runtime.failStableSendStartAfterDispatch(ctx, started, delegateID, waiter, maxWaitMS, cause, func() {
				finishRestore(sub, nil)
			})
		}
		return runtime.failStableSendStartAfterDispatch(ctx, started, delegateID, waiter, maxWaitMS, cause, func() {
			finishRestore(nil, cause)
		})
	}
	if err != nil {
		return fail(err)
	}
	if restored {
		candidate := sub
		tracked, inserted, trackErr := s.subagents.admitReconstructed(candidate, func(selected *subagent) error {
			return s.delegateController.AttachRuntime(started.lease, selected.sess)
		})
		if trackErr != nil {
			candidate.sess.discardRestoredCandidate()
			return fail(trackErr)
		}
		if !inserted {
			candidate.sess.discardRestoredCandidate()
			sub = tracked
			restored = false
		}
		if s.delegateRestoreBeforeSideEffects != nil {
			s.delegateRestoreBeforeSideEffects(sub.sess)
		}
	}
	if sub == nil || sub.sess == nil {
		return fail(errors.New("delegate runtime is unavailable"))
	}
	if !restored {
		if err := s.delegateController.AttachRuntime(started.lease, sub.sess); err != nil {
			return fail(err)
		}
	}
	adopted = true
	var cause error
	guarded, cause = runtime.beginDelegateExecution(started, sub, restored, guarded, finishRestore)
	if cause != nil {
		return fail(cause)
	}
	// A committed send releases the stop holds in the same store Apply that
	// starts its generation, so every row a stop held is presentable again. A
	// compaction that ran while the hold stood kept only unheld rows, so the
	// row's turn may be missing from the resident history; restore it, in
	// transcript arrival order, before the run builds its first request.
	if err := sub.sess.restorePendingDelegateAttentionTurns(); err != nil {
		s.emit(delivery.WarningDataFromError("restore pending delegate attention for send", err))
	}
	if observer := s.cfg.testOnly.delegateSendStartCommitted; observer != nil {
		observer(sub)
	}
	claim, err := s.delegateController.BeginStartInput(started.lease)
	if err != nil {
		s.sendersWG.Done()
		return runtime.failStableSendStartAfterDispatch(ctx, started, delegateID, waiter, maxWaitMS, err, nil)
	}
	if err := runtime.preseedInput(sub.sess, message, started.transcriptPath, s.transcriptAuthor()); err != nil {
		plans, completeErr := s.delegateController.CompleteStartInput(claim, false, delegatePermanentStartFailure(err, delegatestore.ReasonInputPersistFailed))
		s.sendersWG.Done()
		return runtime.stableSendFailureOutcomeAfterDispatch(ctx, started, waiter, maxWaitMS, plans, errors.Join(err, completeErr), nil)
	}
	plans, err := s.delegateController.CompleteStartInput(claim, true, delegateFinish{})
	if err != nil {
		s.sendersWG.Done()
		return runtime.stableSendFailureOutcomeAfterDispatch(ctx, started, waiter, maxWaitMS, plans, err, nil)
	}
	// The start is committed and its input durable. Publish the snapshots
	// and replay the owed deliveries as best effort: an acknowledgment failure
	// there is not the start's failure and must not latch finalization recovery
	// or leave an unlaunched runner. The failure path requeues the parcels; a
	// covering stop repairs any non-inline receipt left behind. An inline
	// receipt is answered by its tool commit, and the stop abandons it only
	// after proving that commit is gone, recording the lost result.
	if execErr := s.executeDelegateMutationPlans(plans); execErr != nil {
		s.emit(delivery.WarningDataFromErrorCode(events.WarningCodeDelegateStartDeliveryReplay, "delegate start delivery replay failed", execErr))
	}
	runCtx, runCancel := context.WithCancel(started.ctx)
	runCtx = context.WithValue(runCtx, delegateRunLeaseContextKey{}, started.lease)
	runCtx = context.WithValue(runCtx, delegatePreseededInputContextKey{}, delegatePreseededInput{sessionID: sub.sess.id, input: message})
	sub.mu.Lock()
	sub.fatalRunGated = false
	resetSubagentForRunLocked(sub, runCancel, started.startedAt)
	// Hand the start claim over to the run under one hold, so the child never
	// reads idle between the committed start and the run that owns it.
	sub.driving = false
	sub.mu.Unlock()
	guarded = nil
	// running is now true under the same hold, so every drivability read refuses
	// on the run itself; the id-keyed claim has done its job and is released. The
	// deferred release sees committedClaimHeld false and does nothing.
	if committedClaimHeld {
		s.releaseChildCommittedSendStart(committedChildID)
		committedClaimHeld = false
	}
	s.launchSubagentRun(runCtx, sub, runCancel, message, descriptorProvenance(started.descriptor))
	if sendSpec != nil && sendSpec.onCommitted != nil {
		slotTransferred = true
		sendSpec.onCommitted(started.descriptor, started.lease.generation, waiter, sub.sess, releaseCodeSlot)
	}
	if sendSpec == nil {
		s.startDelegateQuietWatchdog(started.ctx, started.lease)
	}
	result := sendMessageResult{
		Target:              delegateID,
		DelegateID:          delegateID,
		Type:                jobstore.DelegateResourceType,
		Status:              jobstore.StatusRunning,
		AgentType:           started.descriptor.AgentType,
		Name:                started.descriptor.Name,
		Tools:               append([]string(nil), started.descriptor.ToolNameCeiling...),
		RunningInBackground: true,
		Action:              "started",
		TranscriptRef:       started.descriptor.TranscriptRef,
	}
	if waiter == nil {
		return delegateSendOutcome{result: result}
	}
	resolution := runtime.waitInline(ctx, waiter, maxWaitMS)
	if resolution.fallback || resolution.packet == nil || resolution.commit == nil {
		result.TimedOut = true
		return delegateSendOutcome{result: result}
	}
	completeDelegateSendResult(&result, *resolution.packet, s.toolNameMap())
	return inlineOutcome(result, resolution)
}

// beginDelegateExecution publishes a committed send start's adopted runtime to
// its run. It takes the drive guard the run will own, binds the runtime's
// activity, runs deferred restore side effects for a reconstructed runtime, and
// joins the send to its owner's close before finishRestore publishes the
// runtime. A failure returns the cause for the caller's post-dispatch cleanup
// outcome and the guard it must release.
func (runtime delegateRuntime) beginDelegateExecution(
	started delegateStartCommit,
	sub *subagent,
	restored bool,
	guarded *subagent,
	finishRestore func(*subagent, error),
) (*subagent, error) {
	s := runtime.owner
	// Hold the drive guard for the committed-start window, exactly as
	// driveDelegateAttention does (#932/#940). CommitStart has already
	// consumed the reservation, but sub.running stays false through the restored
	// side effects and the start-input mutation plans (BeginStartInput,
	// preseedInput, CompleteStartInput); the run goroutine only sets running at
	// the far end of it. A wake-edge drive landing in that gap reads an idle
	// child, and driveChildIfNotStopGated falls through to
	// driveSubagentNotificationTurn, which launches a second, UNLEASED
	// EntryNotification turn on the session this generation is about to run. The
	// two turns then share one drain ladder and the queue pop (a destructive pop
	// with no owner check) lets the unleased turn steal the run's queued input.
	// sub.driving is the flag every other guard already reads as "a turn is in
	// flight on this idle child"; it is handed to the run under the same sub.mu
	// hold that sets running.
	//
	// A child the send didn't guard before the commit (restored cold, or a
	// resident replaced since) takes its guard here; the id-keyed
	// childCommittedSendStart claim covers it until then. Such a child is only
	// found busy if another path installed it first, and that start is
	// recorded as failed.
	if sub != guarded {
		if guarded != nil {
			releaseDriveGuard(guarded)
			guarded = nil
		}
		if !s.takeSendDriveGuard(sub) {
			return nil, busyBecause(delegateBusyConcurrentSend)
		}
		guarded = sub
	}
	bindDelegateActivity(sub.sess, s.delegateController, started.lease)
	if restored {
		if err := sub.sess.runDeferredRestoreSideEffects(); err != nil {
			s.emit(delivery.WarningDataFromError("restored delegate side effects incomplete", err))
		}
	}
	s.mu.Lock()
	if s.closingOrClosedLocked() {
		s.mu.Unlock()
		return guarded, errors.New("session is closed")
	}
	s.sendersWG.Add(1)
	s.mu.Unlock()
	finishRestore(sub, nil)
	return guarded, nil
}

// completeDelegateSendResult fills result as a send whose wait reached
// packet, a terminal result of its delegate.
func completeDelegateSendResult(result *sendMessageResult, packet delegatestore.TerminalPacket, nameMap ...map[string]string) {
	result.RunningInBackground = false
	result.Action = "completed"
	populateDelegateSendResult(result, packet, nameMap...)
}

func populateDelegateSendResult(result *sendMessageResult, packet delegatestore.TerminalPacket, nameMap ...map[string]string) {
	if result == nil {
		return
	}
	finish := delegatePreparedFinish(packet)
	result.Status = delegateOutcomeJobStatus(finish.outcome)
	result.Reason = finish.reason
	result.ExhaustionBudget = string(finish.exhaustionBudget)
	result.ExhaustionLimit = finish.exhaustionLimit
	if finish.exhaustionResumable != nil {
		resumable := *finish.exhaustionResumable
		result.Resumable = &resumable
	}
	if len(packet.Message) != 0 {
		_ = json.Unmarshal(packet.Message, &result.Output)
	}
	if len(packet.StructuredResult) != 0 {
		result.StructuredResult = append(json.RawMessage(nil), packet.StructuredResult...)
	}
	if len(packet.StructuredResult) != 0 || packet.StructuredResultValid != nil {
		result.StructuredResultValidSet = true
		result.StructuredResultSource = packet.StructuredResultSource
		if packet.StructuredResultValid != nil {
			result.StructuredResultValid = *packet.StructuredResultValid
		}
		result.StructuredResultReason = packet.StructuredResultReason
	}
	result.Warnings = append([]string(nil), packet.Warnings...)
	var metadata delegateTerminalPacketMetadata
	if err := json.Unmarshal(packet.Metadata, &metadata); err == nil {
		if metadata.Name != "" {
			result.Name = metadata.Name
		}
		result.Task = metadata.Task
		result.Description = metadata.Description
		result.AgentType = metadata.AgentType
		tools := append([]string(nil), metadata.Tools...)
		if len(nameMap) > 0 && nameMap[0] != nil {
			tools = toolcatalog.ProviderVisibleNames(tools, nameMap[0])
		}
		result.Tools = tools
		result.RequestedModel = metadata.RequestedModel
		result.ResolvedProfileID = metadata.ResolvedProfileID
		result.ResolvedModel = metadata.ResolvedModel
		result.ReasoningEffort = metadata.ReasoningEffort
		result.RunStartedAt = metadata.RunStartedAt
		result.RunEndedAt = metadata.RunEndedAt
		result.LatestActivityAt = metadata.LatestActivityAt
		if metadata.CumulativeUsage != nil {
			usage := *metadata.CumulativeUsage
			result.CumulativeUsage = &usage
		}
		if metadata.Worktree != nil {
			result.Worktree = &delegateWorktreeReport{
				Path:         metadata.Worktree.Path,
				Branch:       metadata.Worktree.Branch,
				HeadSHA:      metadata.Worktree.HeadSHA,
				Ahead:        metadata.Worktree.Ahead,
				Dirty:        metadata.Worktree.Dirty,
				Unchanged:    metadata.Worktree.Unchanged,
				DisposalHint: metadata.Worktree.DisposalHint,
			}
		}
	}
}

func delegateOutcomeJobStatus(outcome delegatestore.OutcomeStatus) jobstore.Status {
	switch outcome {
	case delegatestore.OutcomeCompleted:
		return jobstore.StatusCompleted
	case delegatestore.OutcomeCancelled:
		return jobstore.StatusCancelled
	case delegatestore.OutcomeStopped:
		return jobstore.StatusStopped
	case delegatestore.OutcomeExhausted:
		return jobstore.StatusExhausted
	default:
		return jobstore.StatusFailed
	}
}

func descriptorProvenance(descriptor delegatestore.Descriptor) *provenance.Causal {
	return provenance.Clone(descriptor.Provenance)
}

// waitInline waits for the inline waiter to resolve, bounded by maxWaitMS when
// positive; with maxWaitMS zero only ctx bounds the wait.
func (runtime delegateRuntime) waitInline(ctx context.Context, waiter *delegateInlineWaiter, maxWaitMS int) delegateInlineResolution {
	s := runtime.owner
	waitDuration := time.Duration(maxWaitMS) * time.Millisecond
	waitCtx := ctx
	if maxWaitMS > 0 {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, waitDuration)
		defer cancel()
	}
	if observe := s.cfg.testOnly.delegateInlineWaitReady; observe != nil {
		observe(waitCtx, waitDuration)
	}
	return s.delegateController.waitForDelegateInline(waitCtx, waiter)
}

// populateFailedSendResultFromPacket fills a failed start's result from a
// terminal packet that answered it. The durable outcome already seeded Status
// and Reason, and wins over what the packet's own report derives.
func populateFailedSendResultFromPacket(result *sendMessageResult, packet delegatestore.TerminalPacket, nameMap ...map[string]string) {
	durableStatus := result.Status
	durableReason := result.Reason
	populateDelegateSendResult(result, packet, nameMap...)
	if durableReason != "" {
		result.Reason = durableReason
	}
	if durableStatus != jobstore.StatusRunning {
		result.Status = durableStatus
	}
	result.Action = "completed"
	result.RunningInBackground = false
}

func (runtime delegateRuntime) failStableSendStartAfterDispatch(ctx context.Context, started delegateStartCommit, delegateID string, waiter *delegateInlineWaiter, maxWaitMS int, cause error, afterDispatch func()) delegateSendOutcome {
	plans, finishErr := runtime.owner.delegateController.FailCommittedRestart(started.lease, delegatePermanentStartFailure(cause, "construction_failed"))
	return runtime.stableSendFailureOutcomeAfterDispatch(ctx, started, waiter, maxWaitMS, plans, errors.Join(cause, finishErr), afterDispatch)
}

func (runtime delegateRuntime) stableSendFailureOutcomeAfterDispatch(ctx context.Context, started delegateStartCommit, waiter *delegateInlineWaiter, maxWaitMS int, plans delegateMutationPlans, cause error, afterDispatch func()) delegateSendOutcome {
	executeErr := runtime.owner.executeDelegateMutationPlans(plans)
	if afterDispatch != nil {
		afterDispatch()
	}
	result := delegateFailedSendResult(started, plans, errors.Join(cause, executeErr), runtime.owner.toolNameMap())
	if runtime.owner.delegateController.failedStartOwed(started.lease) {
		// Nobody waits for a report the journal has yet to take: it reaches the
		// owner as a notification once a retry settles the start.
		runtime.owner.delegateController.withdrawInlineWaiter(started.lease.delegateID, started.lease.generation, waiter)
		runtime.owner.scheduleFailedStartRetry(started.lease, backoff.InitialDelay)
		return delegateSendOutcome{result: result}
	}
	if waiter == nil || result.Action == "recovery_required" {
		return delegateSendOutcome{result: result}
	}
	if runtime.owner.delegateController.dropStoppedDelegateWaiter(started.lease) {
		// The failed start already settled this generation durably, and a
		// covering stop owns its delivery, so no inline delivery will answer
		// the wait: answer with the stopped outcome instead of sitting out
		// max_wait (#3502).
		return delegateSendOutcome{result: result}
	}
	resolution := runtime.waitInline(ctx, waiter, maxWaitMS)
	if resolution.fallback || resolution.packet == nil || resolution.commit == nil {
		result.TimedOut = true
		return delegateSendOutcome{result: result}
	}
	populateFailedSendResultFromPacket(&result, *resolution.packet, runtime.owner.toolNameMap())
	return inlineOutcome(result, resolution)
}

func delegateFailedSendResult(started delegateStartCommit, plans delegateMutationPlans, cause error, nameMap ...map[string]string) sendMessageResult {
	snapshot := latestDelegateMutationSnapshot(started.lease.delegateID, started.plan, plans)
	resumable := snapshot.resumable
	tools := append([]string(nil), started.descriptor.ToolNameCeiling...)
	if len(nameMap) > 0 && nameMap[0] != nil {
		tools = toolcatalog.ProviderVisibleNames(tools, nameMap[0])
	}
	result := sendMessageResult{
		Target:              started.lease.delegateID,
		DelegateID:          started.lease.delegateID,
		Type:                jobstore.DelegateResourceType,
		Status:              jobstore.StatusRunning,
		AgentType:           started.descriptor.AgentType,
		Name:                started.descriptor.Name,
		Tools:               tools,
		Resumable:           &resumable,
		RunningInBackground: false,
		Action:              "recovery_required",
		TranscriptRef:       started.descriptor.TranscriptRef,
		Err:                 cause,
	}
	if snapshot.lastOutcome != nil {
		result.Status = delegateOutcomeJobStatus(snapshot.lastOutcome.Status)
		result.Reason = snapshot.lastOutcome.Reason
		result.Action = "completed"
	}
	deliveryID := delegateDeliveryID(started.lease.delegateID, started.lease.generation)
	for _, delivery := range plans.deliveries {
		if delivery.delegateID == started.lease.delegateID && delivery.deliveryID == deliveryID {
			populateFailedSendResultFromPacket(&result, delivery.packet, nameMap...)
			break
		}
	}
	return result
}
