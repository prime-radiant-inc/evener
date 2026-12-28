package agent

import (
	"context"
	"errors"
	"strings"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
)

func (r *turnRun) noteToolCallRound() {
	// Model produced tool calls — reset retry counters.
	r.tracker.consecutiveEmpty = 0
	r.tracker.consecutiveBareText = 0
}

func (r *turnRun) dispatchProfile() *provider.Profile {
	if r.usedProfile != nil {
		return r.usedProfile
	}
	return r.profile
}

func (r *turnRun) noteToolProgress(madeProgress bool) {
	if madeProgress {
		r.progressed = true
	}
}

func (r *turnRun) noteToolExec(elapsed time.Duration) {
	r.timings.ToolExec = elapsed
}

func (r *turnRun) notePersistence(elapsed time.Duration) {
	r.timings.Persistence = elapsed
}

func (r *turnRun) noteAfterAction(elapsed time.Duration) {
	r.timings.AfterAction = elapsed
}

func (r *turnRun) askedThisRound(askCount int) bool {
	return askCount > r.askBefore
}

func (r *turnRun) batchStopYieldsToQuietBoundary(batchBlocked, askedThisRound bool) bool {
	return batchBlocked && !askedThisRound
}

func (r *turnRun) observerYields(yielded, faulted bool) bool {
	return yielded || faulted
}

func (r *turnRun) notificationsInterpose(pending int) bool {
	return r.kind != EntryNotification && pending > 0
}

func (s *Session) executeRoundTools(ctx context.Context, run *turnRun) (out string, returnNow bool, retErr error) {
	run.noteToolCallRound()

	if abortErr := s.abortResponseProcessing(ctx); abortErr != nil {
		if ctx.Err() != nil && !s.isClosingOrClosed() {
			s.appendCanceledToolResults(run.calls, nil, abortErr)
		}
		return "", true, abortErr
	}
	s.beginCommunicateRound()

	// --- Phase: ToolExec ---
	tPhaseStart := s.sclock().Now()

	// Execute tool calls (possibly in parallel) and send results back.
	s.noteParentJobActivity(jobPhaseToolRunning)
	s.beginToolRound()
	dispatchProfile := run.dispatchProfile()
	var dispatchNameMap map[string]string
	if dispatchProfile != nil {
		dispatchNameMap = dispatchProfile.ToolNameMap()
	}
	var admitted *admittedDirectTools
	if s.isCodeModeOnlySurface() || (s.cfg.CodeMode && s.effectiveToolMode() == ToolModeDirect) {
		admitted = snapshotAdmittedDirectTools(run.req.Tools, dispatchNameMap)
	}
	results, execErr := s.execToolBatchWithAdmitted(run.roundCtx, run.calls, dispatchProfile, run.resp.Finish.Reason, admitted)
	execErr = errors.Join(execErr, sessionLifecycleFault(ctx, "exec_tools"))
	if execErr != nil {
		return "", true, execErr
	}

	// Progress signal for the goal engine: a turn "progressed" iff it
	// executed a real mutating tool call — !ReadOnly, not the
	// result/communicate tool, not task_list (plan-spam and "I'm done"
	// messages must not count), and not a failed or prevalidation-only
	// result. Credited from the executed results, not the proposed calls,
	// so an unknown name or a rejected write never resets the no-progress
	// streak. Accumulated as a turn-level OR across the turn's rounds.
	madeProgress := s.toolResultsMadeProgress(results)
	run.noteToolProgress(madeProgress)
	if madeProgress {
		s.hasMutated.Store(true)
	}

	run.noteToolExec(s.since(tPhaseStart))

	// --- Phase: Persistence ---
	tPhaseStart = s.sclock().Now()

	if persistErr := s.persistToolResults(ctx, run.calls, results); persistErr != nil {
		return "", true, persistErr
	}

	run.notePersistence(s.since(tPhaseStart))

	// PostToolBatch hooks, fired before injectPostToolSteering so their
	// additionalContext is queued when that function's injectDrainedSteering
	// -- the last drain before the next request -- runs, and so reaches the
	// SAME next request. Firing after it would deliver one request late.
	//
	// The block is recorded here and applied only after
	// deliverIfCommunicated reports done == false: a round that also called
	// communicate keeps its reply, and one that posted ask_user stays
	// awaiting. A batch of nothing never fires (no tool_calls to describe).
	// A PostToolUse/PostToolUseFailure continue:false is recorded by the
	// round's own tool executions and read here, where the results are
	// already durable. It joins PostToolBatch's block in the same turn-ending
	// tail below, so a round that also communicated keeps its reply.
	s.mu.Lock()
	toolHookStopped := s.toolHookStop
	toolHookStopReason := s.toolHookStopReason
	s.toolHookStop = false
	s.toolHookStopReason = ""
	s.mu.Unlock()
	batchBlocked := toolHookStopped
	batchStop := toolHookStopReason
	// A session whose plugins register no PostToolBatch hook skips building
	// and parsing every call this round; the gate is the same one the
	// dispatch would apply, in front of the work it needs.
	if s.hookRunner != nil && s.hookRunner.Has(plugin.HookPostToolBatch) && len(run.calls) > 0 {
		hi := s.hookInput(plugin.HookPostToolBatch)
		hi.ToolCalls = s.batchToolCalls(run.calls, results)
		batchRes := s.hookRunner.RunPostToolBatch(s.apiLogContext(ctx), hi)
		for _, m := range batchRes.ModelContext {
			if err := s.deliverHookContext(m); err != nil {
				return "", true, err
			}
		}
		for _, m := range batchRes.UserMessages {
			s.deliverHookUserMessage(m)
		}
		if batchRes.Stopped {
			batchBlocked = true
			if stop := strings.TrimSpace(batchRes.StopReason); batchStop == "" {
				batchStop = stop
			}
		}
	}

	// --- Phase: AfterAction ---
	tPhaseStart = s.sclock().Now()

	// Notify the context strategy that a tool round completed.
	if afterErr := s.notifyStrategyAfterAction(ctx); afterErr != nil {
		return "", true, afterErr
	}

	run.noteAfterAction(s.since(tPhaseStart))

	// Evaluate post-tool context usage (including persisted tool outputs and
	// any completed task_list seam in this batch) before injectPostToolSteering
	// drains steering into the next request. WarnThreshold stays governed by
	// maybeNudgeSelfCompact and automatic compaction so near-limit tool results
	// never inject extra steering right before checkpointing.
	s.maybeSteerCompact(len(run.sys), compactSteerOptions{
		allowEarly: true,
		taskSeam:   taskResultsCompletedWithRemaining(results),
	})

	yieldToObserverCallback, steerErr := s.injectPostToolSteering(ctx, run.calls, results, &run.toolSigs, &run.toolSigFailed)
	if steerErr != nil {
		return "", true, steerErr
	}

	// Agent-requested self-compaction runs here: after AfterAction/steering (so a
	// strategy's AfterAction sees pre-compaction history) and before delivery (so a
	// compact+communicate round compacts in-activation, not at the next user turn).
	s.applyPendingForceCompact(ctx)

	// Emit round timings before checking result delivery.
	s.emit(run.finishRoundTimings(s.since(run.roundStart), true))

	// communicate sets the flag, or this round posted question(s) (spec
	// §5.1) — either ends the turn; deliverIfCommunicated decides the
	// boundary state and composes them.
	askedThisRound := run.askedThisRound(s.askPendingCount())
	if batchBlocked {
		// A post-tool hook stopped this round: stop automatic goal
		// re-arming for this input so no further model call runs behind
		// the hook stop.
		s.mu.Lock()
		s.batchHookStoppedTurn = true
		s.mu.Unlock()
		if run.batchStopYieldsToQuietBoundary(batchBlocked, askedThisRound) {
			// A tool post-hook stop yields to a visible reply or a pending ask,
			// never to a silent quiet yield: let batchBlocked publish and record
			// its reason instead of settling silently.
			s.clearQuietBoundaryForBatchStop()
		}
	}
	done, text, deliverErr := s.deliverIfCommunicated(run.roundCtx, askedThisRound)
	if deliverErr != nil {
		return "", true, deliverErr
	}
	if done {
		// The worker delivered a reply or asked — it stopped on purpose.
		s.noteGoalBoundary(wouldStop)
		return text, true, nil
	}
	// The round did not produce a reply or a question, so the recorded stop
	// owns the turn: a PostToolUse/PostToolUseFailure continue:false, or
	// PostToolBatch's block. Deliver its reason, record it as steering, and
	// end through the same failure boundary the other pre-request stops use.
	// The tool results are already persisted.
	//
	// A Stop hook that vetoed one of this round's communicate calls lands
	// here too (deliverIfCommunicated returned not-done), so the batch block
	// yields to nothing and ends the turn. Reaching another model request
	// would be the alternative, and the loop the previous behavior could run.
	// firstLineClamp bounds the reason: it becomes a warning AND a steering
	// turn, and multi-line shell stderr must not fill the transcript.
	if batchBlocked {
		// A block with no stated reason still ends the turn with a legible
		// line, rather than a silent stop. Settle through the plain failure
		// boundary without running the goal progress classifier: PostToolBatch
		// exit 2 stops the round before any further model call, leaving a due
		// check for the next eligible continuation.
		batchStop = s.hookStopText(firstLineClamp(batchStop, maxHookStopReasonRunes), "a tool hook stopped this round")
		s.deliverHookUserMessage(batchStop)
		s.appendSteeringTurn(batchStop, events.SteeringKindHookContext)
		s.finishProcessingAtFailureBoundary(ctx)
		return "", true, nil
	}
	if s.communicated() {
		// A captured reply held steering queued until Stop decided. Stop
		// blocked completion and no tool hook stopped the round, so fold
		// any pending steer before the next model request (or before
		// checking whether an observer callback may yield).
		if abortErr := s.withResponseSideEffects(ctx, func() {
			if s.hasPendingSteering() {
				yieldToObserverCallback = false
			}
			s.injectDrainedSteering()
		}); abortErr != nil {
			return "", true, abortErr
		}
	}
	if run.observerYields(yieldToObserverCallback, sessionLifecycleFault(ctx, "yield_observer") != nil) {
		// A scheduling cut: the worker was still doing tools.
		s.noteGoalBoundary(moreWork)
		s.finishProcessingAtFailureBoundary(ctx)
		return "", true, nil //nolint:nilerr // an observer yield is a scheduling cut, not an error
	}
	// A managed job can finish while this tool batch is running. An ordinary
	// turn yields before another model round so the outer drain delivers that
	// completion as an EntryNotification turn. A notification turn is that
	// delivery already: it folds the arrival in at the start of its next
	// round, once that round is certain to make a model request.
	if run.notificationsInterpose(s.peekNotifications()) {
		s.noteGoalBoundary(moreWork)
		s.finishProcessingAtFailureBoundary(ctx)
		return "", true, nil
	}
	return "", false, nil
}
