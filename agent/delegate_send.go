package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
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
		if slices.Contains(reservation.descriptor.ToolNameCeiling, "run_code") {
			rel, ok := s.codeMode.ReserveDescendantSlot(reservation.descriptor.ChildSessionID)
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
		return runtime.failStableSendStartAfterDispatch(ctx, started, delegateID, waiter, maxWaitMS, cause, func() {
			if adopted {
				finishRestore(sub, nil)
				return
			}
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
	finish := delegateFinishFromCore(delegatetree.PreparedFinish(packet))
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
	deliveryID := delegatetree.DeliveryID(started.lease.delegateID, started.lease.generation)
	for _, delivery := range plans.deliveries {
		if delivery.delegateID == started.lease.delegateID && delivery.deliveryID == deliveryID {
			populateFailedSendResultFromPacket(&result, delivery.packet, nameMap...)
			break
		}
	}
	return result
}

// ErrUnknownDelegate is StopDelegateRun's answer for an id this session's
// delegate tree does not hold.
var ErrUnknownDelegate = errors.New("unknown delegate")

// delegateUserStopMessage is what a coordinator reads in place of a stopped
// run's report, so it knows the user ended the run rather than the run
// failing.
const delegateUserStopMessage = "Stopped by the user."

var (
	errSubagentNotRunning = errors.New("not running")
	errSubagentSettling   = errors.New("completing its current run")
)

// StopDelegateRun ends delegateID's current run at the user's request (S6).
// Only that delegate's run ends, with the timers it armed for itself, which
// end even when it is not running: subagents it started keep running and report
// to it, and it takes their results the next time it runs. The run's own settlement records it as cancelled, and its
// coordinator reads delegateUserStopMessage. It is safe to repeat: a second
// call finds nothing running and answers DelegateStopNotRunning.
func (s *Session) StopDelegateRun(delegateID string) (appwire.DelegateStopOutcome, error) {
	controller := s.delegateController
	if controller == nil || s.isSubagentSession() {
		return "", errors.New("this session has no delegate tree to stop")
	}
	childSessionID, ok := controller.childSessionIDFor(delegateID)
	if !ok {
		return "", fmt.Errorf("%w %q", ErrUnknownDelegate, delegateID)
	}
	sub := s.subagentForChild(childSessionID)
	if sub == nil {
		return appwire.DelegateStopNotRunning, nil
	}
	_, err := sub.requestRunCancel(true)
	noRun := errors.Is(err, errSubagentNotRunning) || errors.Is(err, errSubagentSettling)
	// A finished delegate can still be running a notification turn its parent
	// drives, which a quota wait can hold for hours.
	driveStopped := noRun && sub.stopDrive()
	// After both cancels: a run or turn they reached ends the timers it still
	// arms when it returns, and one they missed has armed its last.
	sub.sess.endOwnTimers()
	switch {
	case driveStopped:
		return appwire.DelegateStopStopping, nil
	case noRun:
		return appwire.DelegateStopNotRunning, nil
	case err != nil:
		return "", err
	}
	return appwire.DelegateStopStopping, nil
}

// childSessionIDFor names the session delegateID runs as.
func (c *delegateTreeController) childSessionIDFor(delegateID string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	aggregate := c.durable[delegateID]
	if aggregate == nil {
		return "", false
	}
	return aggregate.Descriptor.ChildSessionID, true
}

// subagentForChild finds the subagent whose session is childSessionID
// anywhere below s. Each session tracks only the subagents it started, so a
// nested delegate is found through its parent's session.
func (s *Session) subagentForChild(childSessionID string) *subagent {
	if sub := s.subagents.get(childSessionID); sub != nil {
		return sub
	}
	for _, child := range s.subagents.sessions() {
		if sub := child.subagentForChild(childSessionID); sub != nil {
			return sub
		}
	}
	return nil
}

// requestRunCancel cancels the subagent's current run and marks the
// cancellation as requested, so settlement maps it to a cancelled outcome.
// asUserStop marks it as S6's direct user stop (StopDelegateRun), so a
// cancelled run with nothing to report tells its coordinator "Stopped by the
// user."; any other cancel passes false, so it is never misattributed as a
// direct user stop.
// It refuses a subagent that is not running, one whose run has passed its
// last pre-settlement check, and one already stopping, so a repeated stop
// answers notRunning. On success it returns the admitted run's done channel,
// captured under the same lock as the check: a caller must wait on this
// channel rather than reading sub.done separately, which could hand back a
// different run's channel if the run settles and resumes in between.
func (a *subagent) requestRunCancel(asUserStop bool) (chan struct{}, error) {
	a.mu.Lock()
	if !a.running {
		a.mu.Unlock()
		return nil, errSubagentNotRunning
	}
	if a.settlementClaimed || a.cancelRequested {
		a.mu.Unlock()
		return nil, errSubagentSettling
	}
	a.cancelRequested = true
	a.userStopRequested = asUserStop
	cancel := a.cancel
	done := a.done
	a.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return done, nil
}

// stopDrive cancels the parent-driven notification turn in flight on this
// delegate, as a Stop, reporting whether one was.
func (a *subagent) stopDrive() bool {
	a.mu.Lock()
	cancel := a.driveCancel
	if cancel != nil {
		a.driveStopped = true
	}
	a.mu.Unlock()
	if cancel == nil {
		return false
	}
	cancel()
	return true
}

// stopSubtreeDrives stops every parent-driven notification turn in flight
// in delegateID's subtree: a subtree Stop cancels running generations
// through the controller, and drive turns run outside any generation.
func (s *Session) stopSubtreeDrives(delegateID string) {
	if s.subagents == nil {
		return // no runtime children, so no drives
	}
	for _, childSessionID := range s.delegateController.subtreeChildSessionIDs(delegateID) {
		if sub := s.subagentForChild(childSessionID); sub != nil {
			sub.stopDrive()
		}
	}
}

// endSubtreeOwnTimers ends the timers every resident delegate in delegateID's
// subtree armed for itself. A member still running can arm another until its
// run or notification turn ends, and the end of either ends that one.
func (s *Session) endSubtreeOwnTimers(delegateID string) {
	if s.subagents == nil {
		return
	}
	for _, childSessionID := range s.delegateController.subtreeChildSessionIDs(delegateID) {
		if sub := s.subagentForChild(childSessionID); sub != nil {
			sub.sess.endOwnTimers()
		}
	}
}

// stopPending reports whether an admitted Stop still covers delegateID. A
// closing tree answers false: its teardown ends every watch itself.
func (c *delegateTreeController) stopPending(delegateID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.closing && c.stopCoversLocked(delegateID)
}

// subtreeChildSessionIDs names the session of every delegate in
// delegateID's subtree, itself included.
func (c *delegateTreeController) subtreeChildSessionIDs(delegateID string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var ids []string
	for id := range c.subtreeMembersLocked(delegateID) {
		if aggregate := c.durable[id]; aggregate != nil && aggregate.Descriptor.ChildSessionID != "" {
			ids = append(ids, aggregate.Descriptor.ChildSessionID)
		}
	}
	return ids
}

const inlineTeardownTimeout = 30 * time.Second

// inlineStopOutcome reports how an inline handle's generation-fenced stop
// settled.
type inlineStopOutcome uint8

const (
	// inlineStopCompleted means this call's generation stop was admitted and
	// drained, so the handle's lane is this call's to dispose.
	inlineStopCompleted inlineStopOutcome = iota
	// inlineStopStale means the delegate advanced to a later generation, so
	// this teardown has nothing left to stop.
	inlineStopStale
	// inlineStopCoveredByAncestor means an ancestor subtree stop already owns
	// the target's cancellation; nothing here may wait on that stop or
	// dispose its lane.
	inlineStopCoveredByAncestor
)

// errCodeWorkerHeadroomExhausted is returned when a recursive child carrying
// run_code cannot reserve a descendant worker slot in the root code worker pool.
var errCodeWorkerHeadroomExhausted = errors.New("code worker pool headroom exhausted for recursive child delegate")

type ctxInlineDelegateSpecKey struct{}

type ctxInlineDelegateSendSpecKey struct{}

// inlineDelegateSendSpec carries one agents.send follow-up through the inner
// delegate_send dispatch: its wait ceiling, owning cell, the handle published
// on launch, and the raw result used to build the BridgeAgentResult cleanly.
type inlineDelegateSendSpec struct {
	waitMS      int
	cellID      string
	outerCallID string
	onCommitted func(desc delegatestore.Descriptor, generation uint64, waiter *delegateInlineWaiter, child *Session, releaseCodeSlot func())
	result      *sendMessageResult
}

type inlineDelegateCreateSpec struct {
	outerCallID string
	cellID      string
	tools       []string
	handle      *InlineDelegateHandle
}

// inlineDelegateArgs configures one cell-owned inline delegate launch via
// runInlineDelegate / agents.run / agents.spawn.
type inlineDelegateArgs struct {
	Prompt              string
	AgentType           string
	Model               string
	ReasoningEffort     string
	DelegationAllowance *int
	Schema              map[string]any
	Isolation           string
	Tools               []string
	Sandbox             string
	TimeoutMS           int
	Intent              string
	Phase               string
	OnHookStop          func(reason string)
}

// InlineDelegateHandle identifies one launched InlineOnly child delegate owned
// by a run_code cell. Value copies share the underlying synchronization state.
type InlineDelegateHandle struct {
	DelegateID     string
	ChildSessionID string
	Generation     uint64
	AgentType      string
	Model          string
	TranscriptRef  string
	ArtifactsDir   string
	Isolation      string
	WorktreePath   string
	OuterCallID    string
	CellID         string
	Intent         string
	Phase          string
	StartedAt      time.Time
	Deadline       time.Time
	HasSchema      bool

	state *inlineDelegateState
}

type inlineDelegateState struct {
	mu              sync.Mutex
	waiter          *delegateInlineWaiter
	releaseCodeSlot func()
	childSession    *Session
	settled         bool
	stopped         bool
	aborted         bool
	wait            codemode.AgentWait
	commits         []*delegateToolResultCommit
	hookStopped     bool
	hookStopReason  string
}

func (st *inlineDelegateState) releaseSlotOnce() {
	if st == nil {
		return
	}
	st.mu.Lock()
	rel := st.releaseCodeSlot
	st.releaseCodeSlot = nil
	st.mu.Unlock()
	if rel != nil {
		rel()
	}
}

// forwardInlineDelegateProgress checks whether s's active delegate generation
// is InlineOnly; when so, it emits a concise progress activity event to the
// owning cell and returns true so communicate(next="send_and_continue") skips
// deps.postDelegateUpdate without touching PendingDeliveries or waking parent L1.
func (s *Session) forwardInlineDelegateProgress(ctx context.Context, message string) bool {
	if s == nil || !s.reportsToParent() || s.delegateController == nil || s.owningDelegateID == "" {
		return false
	}
	actor, err := s.delegateActor(ctx)
	if err != nil || actor.lease == nil {
		return false
	}
	owner, cellID, outerCallID, inlineOnly := s.delegateController.inlineGenerationOwner(*actor.lease)
	if !inlineOnly {
		return false
	}
	if owner != nil {
		owner.codeMode.EmitActivity(events.CodeCallActivityData{
			OuterCallID:    outerCallID,
			InnerCallID:    actor.lease.delegateID,
			CellID:         cellID,
			Kind:           "agent",
			Name:           actor.lease.delegateID,
			Intent:         appwire.Excerpt(strings.TrimSpace(message), appwire.MaxIntentRunes),
			Status:         "progress",
			LaunchedHandle: actor.lease.delegateID,
		})
	}
	return true
}

func (s *Session) inlineToolPreflight(cellCtx, outerTurnCtx context.Context, toolName, fenceMsg string) (context.Context, context.Context, error) {
	if s == nil {
		return nil, nil, codemode.ErrAgentsUnavailable
	}
	if outerTurnCtx == nil {
		outerTurnCtx = context.Background()
	}
	if cellCtx == nil {
		cellCtx = outerTurnCtx
	}
	if s.isToolHookStopped() {
		return nil, nil, errors.New(fenceMsg)
	}
	if err := s.abortIfClosing(outerTurnCtx); err != nil {
		return nil, nil, err
	}
	if err := cellCtx.Err(); err != nil {
		return nil, nil, err
	}
	if s.reg == nil || s.reg.Get(toolName) == nil {
		return nil, nil, codemode.ErrAgentsUnavailable
	}
	return cellCtx, outerTurnCtx, nil
}

func (s *Session) dispatchInlineToolCall(dispatchCtx context.Context, call llm.ToolCallData) (res tool.ExecResult, hookStopped bool, hookStopReason string, err error) {
	prep := toolexec.PrepareResult{Call: call}
	if early, _ := s.runPreToolHooks(dispatchCtx, &call, prep); early != nil {
		if early.Err != nil {
			return tool.ExecResult{}, false, "", early.Err
		}
		return tool.ExecResult{}, false, "", errors.New(early.Output)
	}
	res = s.dispatchToolCall(dispatchCtx, call, false)
	earlyPost, hookStopped, hookStopReason := s.runPostToolHooksWithStatus(dispatchCtx, call, res)
	if earlyPost != nil {
		res = *earlyPost
	}
	if res.IsError {
		if res.Err != nil {
			return res, hookStopped, hookStopReason, res.Err
		}
		return res, hookStopped, hookStopReason, errors.New(res.Output)
	}
	return res, hookStopped, hookStopReason, nil
}

// runInlineDelegateWithOuterCtx authorizes and starts one InlineOnly
// cell-owned child delegate strictly through the authorized local ordinary
// branch of canonical delegate dispatch (PreToolUse/PostToolUse hooks,
// PreValidate, hub-only Manager refusal), validating opts.schema with
// CompileUntrustedJSONSchema, holding the shared codeEnvBarrier across
// environment selection, reserving descendant code worker headroom, and
// attaching RegisterInlineWaiter before CommitStart.
func (s *Session) runInlineDelegateWithOuterCtx(cellCtx, outerTurnCtx context.Context, outerCallID, cellID string, args inlineDelegateArgs) (InlineDelegateHandle, error) {
	cellCtx, outerTurnCtx, err := s.inlineToolPreflight(cellCtx, outerTurnCtx, "delegate", "inline delegate fenced after post-tool hook requested stop")
	if err != nil {
		return InlineDelegateHandle{}, err
	}
	if strings.TrimSpace(args.Prompt) == "" {
		return InlineDelegateHandle{}, errors.New("invalid_request: prompt is required")
	}
	if len(args.Schema) > 0 {
		rawSchema, err := json.Marshal(args.Schema)
		if err != nil {
			return InlineDelegateHandle{}, fmt.Errorf("invalid_request: marshal schema: %w", err)
		}
		if _, err := llm.CompileUntrustedJSONSchema("inline://agent-schema", rawSchema); err != nil {
			return InlineDelegateHandle{}, fmt.Errorf("invalid_request: schema: %w", err)
		}
	}
	if err := s.admitToolExecution(outerTurnCtx); err != nil {
		return InlineDelegateHandle{}, err
	}

	delegateMap := map[string]any{
		"prompt": args.Prompt,
	}
	// Default omitted (or explicit "default") agent_type by omitting the field
	// so canonical schema validation accepts it and describe() resolves "default"
	// with the parent's full tool/MCP/sandbox ceiling including run_code.
	agentType := strings.TrimSpace(args.AgentType)
	if agentType != "" && agentType != "default" {
		delegateMap["agent_type"] = agentType
	}
	if v := strings.TrimSpace(args.Model); v != "" {
		delegateMap["model"] = v
	}
	if v := strings.TrimSpace(args.ReasoningEffort); v != "" {
		delegateMap["reasoning_effort"] = v
	}
	if args.DelegationAllowance != nil {
		delegateMap["delegation_allowance"] = *args.DelegationAllowance
	}
	if len(args.Schema) > 0 {
		delegateMap["result_schema"] = args.Schema
	}
	if v := strings.TrimSpace(args.Isolation); v != "" {
		delegateMap["isolation"] = v
	}
	if v := strings.TrimSpace(args.Sandbox); v != "" {
		delegateMap["sandbox"] = v
	}
	if v := strings.TrimSpace(args.Intent); v != "" {
		delegateMap["intent"] = v
	}

	rawArgs, err := json.Marshal(delegateMap)
	if err != nil {
		return InlineDelegateHandle{}, fmt.Errorf("invalid_request: marshal delegate args: %w", err)
	}
	innerCallID := "code-agent-" + ulid.Make().String()
	call := llm.ToolCallData{
		ID:        innerCallID,
		Name:      "delegate",
		Type:      "function",
		Arguments: rawArgs,
	}
	spec := &inlineDelegateCreateSpec{
		outerCallID: outerCallID,
		cellID:      cellID,
		tools:       slices.Clone(args.Tools),
	}
	dispatchCtx := nestedDispatchContext(cellCtx, outerTurnCtx, outerCallID, innerCallID)
	dispatchCtx = context.WithValue(dispatchCtx, ctxInlineDelegateSpecKey{}, spec)

	_, hookStopped, hookStopReason, dispatchErr := s.dispatchInlineToolCall(dispatchCtx, call)
	if dispatchErr != nil {
		if hookStopped && args.OnHookStop != nil {
			args.OnHookStop(hookStopReason)
		}
		return InlineDelegateHandle{}, dispatchErr
	}
	if spec.handle == nil {
		if hookStopped && args.OnHookStop != nil {
			args.OnHookStop(hookStopReason)
		}
		return InlineDelegateHandle{}, errors.New("inline delegate launch did not produce a handle")
	}

	handle := *spec.handle
	handle.Intent = strings.TrimSpace(args.Intent)
	if handle.Intent == "" {
		handle.Intent = appwire.Excerpt(strings.TrimSpace(args.Prompt), appwire.MaxIntentRunes)
	}
	handle.Phase = args.Phase
	handle.StartedAt = s.sclock().Now()
	handle.state.mu.Lock()
	handle.state.hookStopped = hookStopped
	handle.state.hookStopReason = hookStopReason
	handle.state.mu.Unlock()
	return handle, nil
}

// sessionCodeAgentHost is the Session's canonical codemode.AgentHost wired
// into Session.codeMode for run_code cells.
type sessionCodeAgentHost struct {
	session *Session
	mu      sync.Mutex
	cells   map[string][]*InlineDelegateHandle
	byID    map[string]*InlineDelegateHandle
}

func newSessionCodeAgentHost(s *Session) *sessionCodeAgentHost {
	return &sessionCodeAgentHost{
		session: s,
		cells:   make(map[string][]*InlineDelegateHandle),
		byID:    make(map[string]*InlineDelegateHandle),
	}
}

// unknownInlineHandleError reports a handle id this host does not know. Inline
// handles live only for their spawning cell, so a lookup from another cell can
// never resolve one.
func unknownInlineHandleError(id string) error {
	return fmt.Errorf("unknown inline agent handle %q: inline handles live only for their spawning cell; await handle.wait() inside the same cell, use agents.run(), or resume a settled delegate with agents.send(id, msg)", id)
}

func inlineArgsFromBridge(req codemode.BridgeAgentRunRequest) inlineDelegateArgs {
	return inlineDelegateArgs{
		Prompt:              req.Prompt,
		AgentType:           req.AgentType,
		Model:               req.Model,
		ReasoningEffort:     req.ReasoningEffort,
		DelegationAllowance: req.DelegationAllowance,
		Schema:              req.Schema,
		Isolation:           req.Isolation,
		Tools:               req.Tools,
		Sandbox:             req.Sandbox,
		TimeoutMS:           req.TimeoutMS,
		Intent:              req.Intent,
		Phase:               req.Phase,
		OnHookStop:          req.OnHookStop,
	}
}

// Send resumes a settled inline delegate with a follow-up message. The resumed
// generation stays InlineOnly under the same cell, bounded by opts.timeout_ms
// (or the cell's own timeout), and answerable by a later wait()/stop().
func (h *sessionCodeAgentHost) Send(cellCtx, outerTurnCtx context.Context, outerCallID, cellID string, req codemode.BridgeAgentSendRequest) (codemode.BridgeAgentResult, error) {
	s := h.session
	cellCtx, outerTurnCtx, err := s.inlineToolPreflight(cellCtx, outerTurnCtx, "delegate_send", "inline delegate send fenced after post-tool hook requested stop")
	if err != nil {
		return codemode.BridgeAgentResult{}, err
	}
	target := strings.TrimSpace(req.DelegateID)
	message := strings.TrimSpace(req.Message)
	if target == "" || message == "" {
		return codemode.BridgeAgentResult{}, errors.New("invalid_request: delegate_id and message are required")
	}
	if err := s.admitToolExecution(outerTurnCtx); err != nil {
		return codemode.BridgeAgentResult{}, err
	}

	var prevAgentType string
	h.mu.Lock()
	if prev := h.byID[target]; prev != nil {
		prevAgentType = prev.AgentType
		if prev.state != nil {
			prev.state.mu.Lock()
			unawaited := !prev.state.settled && !prev.state.stopped && !prev.state.aborted
			prev.state.mu.Unlock()
			if unawaited {
				// Resuming over an unawaited spawn handle would leave this send
				// parked on its wait ceiling: the first generation's inline
				// delivery receipt is still undrained in that handle's waiter.
				h.mu.Unlock()
				return codemode.BridgeAgentResult{}, fmt.Errorf("invalid_request: inline agent handle %q has not been awaited yet; call await handle.wait() or handle.stop() before agents.send()", target)
			}
		}
	}
	h.mu.Unlock()
	if err := s.flushQueuedDelegateDeliveryCommitsFor(outerCallID, target); err != nil {
		return codemode.BridgeAgentResult{}, err
	}
	h.mu.Lock()
	if prev := h.byID[target]; prev != nil && prev.state != nil {
		prev.state.mu.Lock()
		prev.state.commits = nil
		prev.state.mu.Unlock()
	}
	h.mu.Unlock()

	waitMS := 0
	if req.TimeoutMS > 0 {
		waitMS = min(req.TimeoutMS, codemode.MaxTimeoutMS)
	}
	intent := strings.TrimSpace(req.Intent)
	if intent == "" {
		intent = appwire.Excerpt(message, appwire.MaxIntentRunes)
	}
	rawArgs, err := json.Marshal(map[string]any{
		"to":      target,
		"content": message,
		"intent":  intent,
	})
	if err != nil {
		return codemode.BridgeAgentResult{}, fmt.Errorf("invalid_request: marshal delegate_send args: %w", err)
	}
	innerCallID := "code-agent-send-" + ulid.Make().String()
	call := llm.ToolCallData{
		ID:        innerCallID,
		Name:      "delegate_send",
		Type:      "function",
		Arguments: rawArgs,
	}

	dispatchCtx := nestedDispatchContext(cellCtx, outerTurnCtx, outerCallID, innerCallID)
	var sendHandle *InlineDelegateHandle
	sendSpec := &inlineDelegateSendSpec{
		waitMS:      waitMS,
		cellID:      cellID,
		outerCallID: outerCallID,
		onCommitted: func(desc delegatestore.Descriptor, generation uint64, waiter *delegateInlineWaiter, child *Session, releaseCodeSlot func()) {
			childSessionID := desc.ChildSessionID
			if childSessionID == "" && child != nil {
				childSessionID = child.ID()
			}
			var artifactsDir string
			if dir, dirErr := delegatestore.ArtifactsDir(s.stateDir, childSessionID); dirErr == nil {
				artifactsDir = advertiseArtifactsDir(dir)
			}
			handle := &InlineDelegateHandle{
				DelegateID:     target,
				ChildSessionID: childSessionID,
				Generation:     generation,
				AgentType:      desc.AgentType,
				Model:          desc.ResolvedModel,
				TranscriptRef:  desc.TranscriptRef,
				ArtifactsDir:   artifactsDir,
				Isolation:      desc.Isolation,
				WorktreePath:   desc.WorkingDir,
				OuterCallID:    outerCallID,
				CellID:         cellID,
				Intent:         intent,
				Phase:          req.Phase,
				StartedAt:      s.sclock().Now(),
				HasSchema:      len(desc.ResultSchema) > 0,
				state: &inlineDelegateState{
					waiter:          waiter,
					releaseCodeSlot: releaseCodeSlot,
					childSession:    child,
				},
			}
			h.mu.Lock()
			h.byID[target] = handle
			replaced := false
			for i, existing := range h.cells[cellID] {
				if existing != nil && existing.DelegateID == target {
					h.cells[cellID][i] = handle
					replaced = true
					break
				}
			}
			if !replaced {
				h.cells[cellID] = append(h.cells[cellID], handle)
			}
			sendHandle = handle
			h.mu.Unlock()
		},
	}
	dispatchCtx = context.WithValue(dispatchCtx, ctxInlineDelegateSendSpecKey{}, sendSpec)

	act := &InlineDelegateHandle{
		DelegateID:  target,
		OuterCallID: outerCallID,
		CellID:      cellID,
		AgentType:   prevAgentType,
		Intent:      intent,
		Phase:       req.Phase,
	}
	startedAt := s.sclock().Now()
	h.emitAgentActivity(act, "started", 0, "")

	_, hookStopped, hookStopReason, dispatchErr := s.dispatchInlineToolCall(dispatchCtx, call)
	durMS := max(s.sclock().Now().Sub(startedAt).Milliseconds(), 0)
	if dispatchErr != nil {
		if sendHandle != nil && sendHandle.state != nil {
			// The resumed generation already settled and queued its delivery
			// commit under outerCallID even though the send result is an error
			// (failed status, or a PostToolUse hook rejected the result). Mark
			// the handle settled so TeardownCell leaves that commit for
			// appendToolResults instead of stalling on a stop.
			if sendSpec.result != nil && !sendSpec.result.TimedOut && !sendSpec.result.RunningInBackground {
				sendHandle.state.mu.Lock()
				sendHandle.state.settled = true
				sendHandle.state.mu.Unlock()
			}
			sendHandle.state.releaseSlotOnce()
		}
		if hookStopped && req.OnHookStop != nil {
			req.OnHookStop(hookStopReason)
		}
		h.emitAgentActivity(act, "error", durMS, appwire.Excerpt(dispatchErr.Error(), appwire.MaxIntentRunes))
		return codemode.BridgeAgentResult{}, dispatchErr
	}
	if sendSpec.result == nil {
		return codemode.BridgeAgentResult{}, errors.New("inline delegate send did not return structured state")
	}
	parsed := *sendSpec.result

	// A wait that expired while the cell is still alive must stop the resumed
	// generation here so a JS try/catch cannot leave the child running in the
	// background. A canceled cell leaves sendHandle for TeardownCell to stop.
	if parsed.TimedOut {
		err := context.DeadlineExceeded
		if cellErr := cellCtx.Err(); cellErr != nil {
			err = cellErr
		} else {
			if _, stopErr := h.Stop(context.WithoutCancel(cellCtx), target); stopErr != nil {
				h.reportTeardownStopError(sendHandle, stopErr)
			}
		}
		h.emitAgentActivity(act, "error", durMS, err.Error())
		return codemode.BridgeAgentResult{}, err
	}

	var childSess *Session
	resultHandle := sendHandle
	if sendHandle != nil && sendHandle.state != nil {
		sendHandle.state.mu.Lock()
		sendHandle.state.settled = true
		childSess = sendHandle.state.childSession
		sendHandle.state.mu.Unlock()
		sendHandle.state.releaseSlotOnce()
	}
	if resultHandle == nil {
		resultHandle = act
	}

	out := h.buildBridgeAgentResultFromParsed(resultHandle, parsed, childSess, durMS)

	endStatus := "completed"
	endErr := ""
	if out.Status != string(jobstore.StatusCompleted) {
		endStatus = "error"
		endErr = appwire.Excerpt(out.Text, appwire.MaxIntentRunes)
	}
	act.DelegateID = out.DelegateID
	act.AgentType = out.Record.AgentType
	h.emitAgentActivity(act, endStatus, durMS, endErr)
	if hookStopped && req.OnHookStop != nil {
		req.OnHookStop(hookStopReason)
	}
	return out, nil
}

func (h *sessionCodeAgentHost) emitAgentActivity(handle *InlineDelegateHandle, status string, durMS int64, errMsg string) {
	if h == nil || h.session == nil || handle == nil {
		return
	}
	h.session.codeMode.EmitActivity(events.CodeCallActivityData{
		OuterCallID:    handle.OuterCallID,
		InnerCallID:    handle.DelegateID,
		CellID:         handle.CellID,
		Kind:           "agent",
		Name:           handle.AgentType,
		Intent:         handle.Intent,
		Phase:          handle.Phase,
		Status:         status,
		DurationMS:     durMS,
		Error:          errMsg,
		LaunchedHandle: handle.DelegateID,
	})
}

func (h *sessionCodeAgentHost) Spawn(ctx context.Context, outerTurnCtx context.Context, outerCallID, cellID string, req codemode.BridgeAgentRunRequest) (codemode.BridgeAgentSpawnResult, error) {
	handle, err := h.session.runInlineDelegateWithOuterCtx(ctx, outerTurnCtx, outerCallID, cellID, inlineArgsFromBridge(req))
	if err != nil {
		return codemode.BridgeAgentSpawnResult{}, err
	}
	stored := handle
	if req.TimeoutMS > 0 {
		stored.Deadline = h.session.sclock().Now().Add(time.Duration(req.TimeoutMS) * time.Millisecond)
	}
	h.mu.Lock()
	h.cells[cellID] = append(h.cells[cellID], &stored)
	h.byID[stored.DelegateID] = &stored
	h.mu.Unlock()

	h.emitAgentActivity(&stored, "started", 0, "")
	var hookStopped bool
	var hookStopReason string
	if stored.state != nil {
		stored.state.mu.Lock()
		hookStopped = stored.state.hookStopped
		hookStopReason = stored.state.hookStopReason
		stored.state.mu.Unlock()
	}
	if hookStopped && req.OnHookStop != nil {
		req.OnHookStop(hookStopReason)
	}
	return codemode.BridgeAgentSpawnResult{
		ID:            stored.DelegateID,
		TranscriptRef: stored.TranscriptRef,
	}, nil
}

func (h *sessionCodeAgentHost) Run(ctx context.Context, outerTurnCtx context.Context, outerCallID, cellID string, req codemode.BridgeAgentRunRequest) (codemode.BridgeAgentResult, error) {
	spawned, err := h.Spawn(ctx, outerTurnCtx, outerCallID, cellID, req)
	if err != nil {
		return codemode.BridgeAgentResult{}, err
	}
	return h.Wait(ctx, spawned.ID)
}

func (h *sessionCodeAgentHost) Wait(ctx context.Context, id string) (codemode.BridgeAgentResult, error) {
	id = strings.TrimSpace(id)
	h.mu.Lock()
	handle := h.byID[id]
	var missingErr error
	if handle == nil || handle.state == nil {
		missingErr = unknownInlineHandleError(id)
	}
	h.mu.Unlock()
	if missingErr != nil {
		return codemode.BridgeAgentResult{}, missingErr
	}
	st := handle.state
	st.mu.Lock()
	if res, hasResult, _ := st.wait.Outcome(); hasResult {
		st.mu.Unlock()
		return res, nil
	}
	if st.stopped || st.aborted {
		st.mu.Unlock()
		return codemode.BridgeAgentResult{}, context.Canceled
	}
	if existingDone := st.wait.Active(); existingDone != nil {
		// Another Wait call is already awaiting this handle's single delivery
		// channel; share its outcome instead of double-reading waiter.resolution.
		st.mu.Unlock()
		if ctx == nil {
			ctx = context.Background()
		}
		select {
		case <-existingDone:
			st.mu.Lock()
			res, hasResult, wErr := st.wait.Outcome()
			st.mu.Unlock()
			if hasResult {
				return res, nil
			}
			if wErr != nil {
				return codemode.BridgeAgentResult{}, wErr
			}
			return codemode.BridgeAgentResult{}, context.Canceled
		case <-ctx.Done():
			return codemode.BridgeAgentResult{}, ctx.Err()
		}
	}
	waiter := st.waiter
	st.wait.Begin()
	st.mu.Unlock()

	var retRes codemode.BridgeAgentResult
	var retErr error
	defer func() {
		st.mu.Lock()
		wake := st.wait.Finish(retErr)
		st.mu.Unlock()
		close(wake)
	}()

	waitCtx := ctx
	if waitCtx == nil {
		waitCtx = context.Background()
	}
	var cancel context.CancelFunc
	if !handle.Deadline.IsZero() {
		waitCtx, cancel = context.WithDeadline(waitCtx, handle.Deadline)
		defer cancel()
	}

	resolution := h.session.delegateController.waitForDelegateInline(waitCtx, waiter)
	if resolution.fallback || resolution.packet == nil {
		// Abort any racing commit that arrived on a fallback resolution so it
		// never lingers in c.deliveries.
		abortResolutionCommits(resolution)
		if !handle.Deadline.IsZero() && errors.Is(waitCtx.Err(), context.DeadlineExceeded) && (ctx == nil || ctx.Err() == nil) {
			if _, stopErr := h.Stop(context.WithoutCancel(waitCtx), handle.DelegateID); stopErr != nil {
				h.reportTeardownStopError(handle, stopErr)
			}
			retErr = context.DeadlineExceeded
			return codemode.BridgeAgentResult{}, retErr
		}
		if ctx != nil && ctx.Err() != nil {
			retErr = ctx.Err()
			return codemode.BridgeAgentResult{}, retErr
		}
		retErr = context.Canceled
		return codemode.BridgeAgentResult{}, retErr
	}

	// Queue all settled inline commits (earlier oldest-first, then current)
	// under outerCallID so appendToolResults acknowledges them atomically with
	// the persisted outer run_code turn.
	var queued []*delegateToolResultCommit
	for _, earlier := range resolution.earlier {
		if earlier.commit != nil {
			queued = append(queued, earlier.commit)
		}
	}
	if resolution.commit != nil {
		queued = append(queued, resolution.commit)
	}

	st.mu.Lock()
	if st.stopped || st.aborted {
		// Teardown or Stop won the race while we were awaiting the resolution.
		st.mu.Unlock()
		for _, commit := range queued {
			if commit != nil {
				_, _ = commit.Complete(false)
			}
		}
		h.session.delegateController.dismissInlineOnlyPendingDeliveries(handle.DelegateID, handle.Generation)
		retErr = context.Canceled
		return codemode.BridgeAgentResult{}, retErr
	}
	for _, commit := range queued {
		h.session.queueDelegateDeliveryCommit(handle.OuterCallID, commit)
	}
	st.commits = append(st.commits, queued...)
	st.settled = true
	childSess := st.childSession
	st.mu.Unlock()
	st.releaseSlotOnce()

	res := h.buildBridgeAgentResult(handle, *resolution.packet, childSess)
	st.mu.Lock()
	st.wait.Complete(res)
	st.mu.Unlock()
	retRes = res

	endStatus := "completed"
	endErr := ""
	if res.Status != string(jobstore.StatusCompleted) {
		endStatus = "error"
		endErr = appwire.Excerpt(res.Text, appwire.MaxIntentRunes)
	}
	h.emitAgentActivity(handle, endStatus, res.DurationMS, endErr)
	return retRes, nil
}

func (h *sessionCodeAgentHost) Stop(ctx context.Context, id string) (any, error) {
	id = strings.TrimSpace(id)
	h.mu.Lock()
	handle := h.byID[id]
	var missingErr error
	if handle == nil || handle.state == nil {
		missingErr = unknownInlineHandleError(id)
	}
	h.mu.Unlock()
	if missingErr != nil {
		return nil, missingErr
	}
	if ctx == nil {
		ctx = context.Background()
	}
	teardownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), inlineTeardownTimeout)
	defer cancel()

	handle.state.mu.Lock()
	handle.state.stopped = true
	handle.state.aborted = true
	handle.state.mu.Unlock()

	h.withdrawAndAbortHandle(handle)
	outcome, stopErr := h.stopHandleGeneration(teardownCtx, handle)
	if stopErr != nil {
		return nil, stopErr
	}
	worktreeInfo := ""
	if outcome == inlineStopCompleted && handle.Isolation == "worktree" {
		// The lane's disposal takes the cleanup budget, not the stop's deadline.
		disposeCtx, cancelDispose := ensureCloseBudget(context.WithoutCancel(ctx))
		worktreeInfo = h.session.disposeAbortedInlineWorktree(disposeCtx, handle.DelegateID, handle.WorktreePath)
		cancelDispose()
	}
	out := map[string]any{
		"delegate_id": handle.DelegateID,
		"status":      "stopped",
	}
	if outcome == inlineStopStale {
		out["status"] = "generation_superseded"
	}
	if worktreeInfo != "" {
		out["worktree"] = worktreeInfo
	}
	return out, nil
}

// TeardownCell partitions cell-owned children into already-settled vs
// in-flight/aborted:
//   - Settled children keep their queued outerCallID commits intact for
//     appendToolResults and retain completed worktrees.
//   - Aborted/in-flight children first withdraw pending inline waiters and abort
//     their own queued commits BEFORE invoking generation-fenced stops
//     (preventing stop.deliveries self-deadlock), then serialize stops across
//     the single c.stop slot via StopSubtreeGeneration, then safely release
//     idle resident sessions and dispose unchanged worktrees while preserving
//     dirty/ahead lanes.
func (h *sessionCodeAgentHost) TeardownCell(ctx context.Context, cellID string) []string {
	h.mu.Lock()
	handles := h.cells[cellID]
	delete(h.cells, cellID)
	for _, handle := range handles {
		if handle != nil {
			delete(h.byID, handle.DelegateID)
		}
	}
	h.mu.Unlock()
	if len(handles) == 0 {
		return nil
	}

	var (
		aborted     []*InlineDelegateHandle
		unawaitedID []string
	)
	for _, handle := range handles {
		if handle == nil || handle.state == nil {
			continue
		}
		handle.state.mu.Lock()
		isSettled := handle.state.settled && !handle.state.stopped && !handle.state.aborted
		wasExplicitlyStopped := handle.state.stopped
		if !isSettled {
			handle.state.aborted = true
		}
		handle.state.mu.Unlock()
		if isSettled {
			handle.state.releaseSlotOnce()
			continue
		}
		aborted = append(aborted, handle)
		if !wasExplicitlyStopped {
			unawaitedID = append(unawaitedID, handle.DelegateID)
		}
	}
	if len(aborted) == 0 {
		return nil
	}

	// Phase 1: withdraw all pending inline waiters AND abort any queued
	// uncompleted commits belonging to aborted children BEFORE invoking stop.
	for _, handle := range aborted {
		h.withdrawAndAbortHandle(handle)
	}

	baseCtx := context.Background()
	if ctx != nil {
		baseCtx = context.WithoutCancel(ctx)
	}
	teardownCtx, cancel := context.WithTimeout(baseCtx, inlineTeardownTimeout)
	defer cancel()

	// Phase 2: serialized generation-fenced compare-and-stop across the root
	// controller's single c.stop / c.stopDriver slot.
	skipDispose := make(map[string]bool, len(aborted))
	for _, handle := range aborted {
		outcome, err := h.stopHandleGeneration(teardownCtx, handle)
		if err != nil {
			skipDispose[handle.DelegateID] = true
			h.reportTeardownStopError(handle, err)
			continue
		}
		if outcome != inlineStopCompleted {
			skipDispose[handle.DelegateID] = true
		}
	}

	// Phase 3: safe mid-session worktree disposal for aborted non-stale
	// worktree children (unhook & close resident *Session first, then safely
	// remove unchanged lanes while preserving dirty/ahead edits). The lanes
	// share one cleanup budget. The teardown deadline bounds the stops, not
	// these disposals.
	disposeCtx, cancelDispose := ensureCloseBudget(baseCtx)
	defer cancelDispose()
	for _, handle := range aborted {
		if skipDispose[handle.DelegateID] || handle.Isolation != "worktree" {
			continue
		}
		_ = h.session.disposeAbortedInlineWorktree(disposeCtx, handle.DelegateID, handle.WorktreePath)
	}
	slices.Sort(unawaitedID)
	return unawaitedID
}

func (h *sessionCodeAgentHost) reportTeardownStopError(handle *InlineDelegateHandle, err error) {
	if h == nil || h.session == nil || handle == nil || err == nil {
		return
	}
	h.session.emit(events.WarningData{
		Message: fmt.Sprintf("inline delegate %s teardown stop failed: %v", handle.DelegateID, err),
	})
	h.emitAgentActivity(handle, "error", 0, err.Error())
}

func (h *sessionCodeAgentHost) withdrawAndAbortHandle(handle *InlineDelegateHandle) {
	if handle == nil || handle.state == nil {
		return
	}
	st := handle.state
	st.releaseSlotOnce()

	st.mu.Lock()
	waiter := st.waiter
	waiting := st.wait.Active() != nil
	commits := slices.Clone(st.commits)
	st.commits = nil
	st.mu.Unlock()

	if waiter != nil && h.session.delegateController != nil {
		if h.session.delegateController.withdrawInlineWaiter(handle.DelegateID, handle.Generation, waiter) {
			// Resolve the withdrawn waiter through the fallback path without
			// draining it so any concurrent waitForDelegateInline unblocks
			// instead of hanging forever on <-waiter.resolution.
			resolveDelegateInlineClaim(waiter, delegateInlineResolution{fallback: true})
		} else if !waiting {
			// Delivery already claimed the waiter and no concurrent Wait is
			// draining it. Seal the single resolution slot with a fallback
			// before draining it: a publication already in flight completes
			// and is aborted here, while a later publication loses the
			// resolveOnce and aborts its own receipt.
			fallback := delegateInlineResolution{fallback: true}
			resolveDelegateInlineClaim(waiter, fallback)
			select {
			case res := <-waiter.resolution:
				abortResolutionCommits(res)
				// An agents.send wait does not register on the handle, so
				// leave the fallback signal for one that starts after teardown.
				// The drain freed the single slot and resolveOnce is spent, so
				// no other producer can refill it before this send.
				waiter.resolution <- fallback
			default:
			}
		}
	}
	if len(commits) > 0 {
		targetSet := make(map[*delegateToolResultCommit]bool, len(commits))
		for _, c := range commits {
			if c != nil {
				targetSet[c] = true
			}
		}
		h.session.abortQueuedDelegateDeliveryCommitsFor(handle.OuterCallID, targetSet)
	}
	if h.session.delegateController != nil {
		h.session.delegateController.dismissInlineOnlyPendingDeliveries(handle.DelegateID, handle.Generation)
	}
}

func (h *sessionCodeAgentHost) stopHandleGeneration(ctx context.Context, handle *InlineDelegateHandle) (inlineStopOutcome, error) {
	if handle == nil || h.session == nil || h.session.delegateController == nil {
		return inlineStopCompleted, nil
	}
	actor, err := h.session.delegateActor(ctx)
	if err != nil {
		return inlineStopCompleted, err
	}
	res, cancelPlan, plans, err := h.session.delegateController.StopSubtreeGeneration(ctx, actor, handle.DelegateID, handle.Generation)
	if errors.Is(err, errDelegateGenerationMismatch) {
		return inlineStopStale, nil
	}
	if errors.Is(err, errDelegateStopCoveredByAncestor) {
		// The ancestor's stop already owns this target's cancellation. Waiting
		// on its done channel from inside the subtree the ancestor is stopped
		// with would wait for this very teardown to finish, so return at once.
		return inlineStopCoveredByAncestor, nil
	}
	if err != nil {
		return inlineStopCompleted, err
	}
	h.session.delegateController.emitDelegateUpdates(plans)
	executeDelegateCancelPlan(cancelPlan)
	h.session.stopSubtreeDrives(handle.DelegateID)
	h.session.endSubtreeOwnTimers(handle.DelegateID)
	if res.done != nil {
		select {
		case <-res.done:
		case <-ctx.Done():
			return inlineStopCompleted, ctx.Err()
		}
	}
	if err := h.session.delegateController.waitFinalizationQuiesced(ctx, handle.DelegateID); err != nil {
		return inlineStopCompleted, err
	}
	if err := h.session.delegateController.waitStopDriverSettled(ctx); err != nil {
		return inlineStopCompleted, err
	}
	h.session.delegateController.dismissInlineOnlyPendingDeliveries(handle.DelegateID, handle.Generation)
	return inlineStopCompleted, nil
}

func abortResolutionCommits(res delegateInlineResolution) {
	for _, earlier := range res.earlier {
		if earlier.commit != nil {
			_, _ = earlier.commit.Complete(false)
		}
	}
	if res.commit != nil {
		_, _ = res.commit.Complete(false)
	}
}

func (h *sessionCodeAgentHost) buildBridgeAgentResult(handle *InlineDelegateHandle, packet delegatestore.TerminalPacket, childSess *Session) codemode.BridgeAgentResult {
	var parsed sendMessageResult
	populateDelegateSendResult(&parsed, packet)
	durMS := max(h.session.sclock().Now().Sub(handle.StartedAt).Milliseconds(), 0)
	return h.buildBridgeAgentResultFromParsed(handle, parsed, childSess, durMS)
}

func (h *sessionCodeAgentHost) buildBridgeAgentResultFromParsed(handle *InlineDelegateHandle, parsed sendMessageResult, childSess *Session, durMS int64) codemode.BridgeAgentResult {
	var dataVal any
	switch raw := parsed.StructuredResult.(type) {
	case json.RawMessage:
		if len(raw) > 0 {
			var decoded any
			if json.Unmarshal(raw, &decoded) == nil {
				dataVal = unwrapInlineStructuredData(decoded, parsed.StructuredResultSource)
			}
		}
	case nil:
	default:
		dataVal = unwrapInlineStructuredData(raw, parsed.StructuredResultSource)
	}
	structuredValid := parsed.StructuredResultValid
	if !handle.HasSchema && dataVal != nil && !parsed.StructuredResultValidSet {
		structuredValid = true
	}

	var usage llm.Usage
	if parsed.CumulativeUsage != nil {
		usage = usageFromCumulative(parsed.CumulativeUsage)
	} else if childSess != nil {
		usage = childSess.CumulativeUsageSnapshot()
	}

	worktreePath := ""
	mutated := childSess != nil && childSess.hasMutated.Load()
	if parsed.Worktree != nil && parsed.Worktree.Path != "" {
		worktreePath = parsed.Worktree.Path
		if parsed.Worktree.Dirty || parsed.Worktree.Ahead > 0 {
			mutated = true
		}
	} else if handle.Isolation == "worktree" && handle.WorktreePath != "" {
		if wt := h.session.inspectDelegateWorktree(handle.DelegateID); wt != nil {
			worktreePath = wt.Path
			if wt.Dirty || wt.Ahead > 0 {
				mutated = true
			}
		}
	}

	delegateID := handle.DelegateID
	if delegateID == "" {
		delegateID = parsed.DelegateID
	}
	transcriptRef := handle.TranscriptRef
	if parsed.TranscriptRef != "" {
		transcriptRef = parsed.TranscriptRef
	}
	modelName := handle.Model
	if parsed.ResolvedModel != "" {
		modelName = parsed.ResolvedModel
	}
	agentType := handle.AgentType
	if parsed.AgentType != "" {
		agentType = parsed.AgentType
	}
	statusStr := string(parsed.Status)
	if statusStr == "" {
		statusStr = string(jobstore.StatusCompleted)
	}

	rec := &schema.CodeAgentCallRecord{
		DelegateID:     delegateID,
		ChildSessionID: handle.ChildSessionID,
		AgentType:      agentType,
		Model:          modelName,
		Intent:         handle.Intent,
		Phase:          handle.Phase,
		Status:         statusStr,
		TranscriptRef:  transcriptRef,
		Worktree:       worktreePath,
		DurationMS:     durMS,
		Mutated:        mutated,
	}

	return codemode.BridgeAgentResult{
		DelegateID:      delegateID,
		Status:          statusStr,
		Text:            parsed.Output,
		Data:            dataVal,
		StructuredValid: structuredValid,
		ArtifactsDir:    handle.ArtifactsDir,
		TranscriptRef:   transcriptRef,
		Worktree:        worktreePath,
		Usage:           usage,
		Warnings:        slices.Clone(parsed.Warnings),
		DurationMS:      durMS,
		Record:          rec,
	}
}

func usageFromCumulative(cu *schema.CumulativeUsage) llm.Usage {
	if cu == nil {
		return llm.Usage{}
	}
	return llm.Usage{
		InputTokens:     int(cu.InputTokens),
		OutputTokens:    int(cu.OutputTokens),
		TotalTokens:     int(cu.TotalTokens),
		CacheReadTokens: cacheReadPtr(cu.CacheReadTokens),
	}
}

func unwrapInlineStructuredData(decoded any, source delegatestore.StructuredResultSource) any {
	if source != delegatestore.StructuredResultSourceDefaultEnvelope {
		return decoded
	}
	m, ok := decoded.(map[string]any)
	if !ok {
		return decoded
	}
	if inner, hasData := m["data"]; hasData {
		return inner
	}
	return decoded
}

func (s *Session) inspectDelegateWorktree(delegateID string) *delegateWorktreeReport {
	if s == nil || s.delegateController == nil {
		return nil
	}
	snap, err := s.delegateController.stableWorktreeSnapshotForOwner(s, delegateID)
	if err != nil {
		return nil
	}
	return s.descriptorWorktreeReport(snap.descriptor, false)
}

// disposeAbortedInlineWorktree retires an aborted/stopped InlineOnly child's
// worktree lane mid-session through the canonical dispose ladder. It returns
// the lane path when the lane survives (dirty, ahead, or a late write
// downgraded the removal to kept) so the caller can surface it.
func (s *Session) disposeAbortedInlineWorktree(ctx context.Context, delegateID, fallbackPath string) string {
	if s == nil || delegateID == "" {
		return ""
	}
	res, err := s.worktreeDispose(ctx, delegateID, worktree.DisposeOptions{})
	if res.Warning != "" {
		s.emit(events.WarningData{Message: res.Warning})
	}
	if err == nil && !worktree.CheckoutPresent(res.LanePath) {
		return ""
	}
	path := res.LanePath
	if path == "" {
		path = fallbackPath
	}
	if path != "" && worktree.CheckoutPresent(path) {
		return path
	}
	return ""
}
