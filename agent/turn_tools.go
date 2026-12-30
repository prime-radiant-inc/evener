package agent

import (
	"context"
	"errors"
	"strings"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/runetrim"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/internal/turn"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/llm"
)

func (r *turnRun) dispatchProfile() *provider.Profile {
	if r.accepted.usedProfile != nil {
		return r.accepted.usedProfile
	}
	return r.accepted.profile
}

func (s *Session) executeRoundTools(ctx, roundCtx context.Context, run *turnRun, calls []llm.ToolCallData) turn.RoundResult {
	run.rounds.NoteToolCalls()

	if abortErr := s.abortResponseProcessing(ctx); abortErr != nil {
		if ctx.Err() != nil && !s.isClosingOrClosed() {
			s.appendCanceledToolResults(calls, nil, abortErr)
		}
		return turn.End("", abortErr)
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
	var admitted *toolcatalog.Admitted
	if s.isCodeModeOnlySurface() || (s.cfg.CodeMode && s.effectiveToolMode() == ToolModeDirect) {
		admitted = toolcatalog.SnapshotAdmitted(run.accepted.request.Tools, dispatchNameMap)
	}
	results, execErr := s.execToolBatchWithAdmitted(roundCtx, calls, dispatchProfile, run.accepted.reply.Finish.Reason, admitted)
	execErr = errors.Join(execErr, sessionLifecycleFault(ctx, "exec_tools"))
	if execErr != nil {
		return turn.End("", execErr)
	}

	// Progress signal for the goal engine: a turn "progressed" iff it
	// executed a real mutating tool call — !ReadOnly, not the
	// result/communicate tool, not task_list (plan-spam and "I'm done"
	// messages must not count), and not a failed or prevalidation-only
	// result. Credited from the executed results, not the proposed calls,
	// so an unknown name or a rejected write never resets the no-progress
	// streak. Accumulated as a turn-level OR across the turn's rounds.
	progressed := s.toolResultsMadeProgress(results)
	if progressed {
		s.hasMutated.Store(true)
	}

	run.rounds.RecordToolExecution(s.since(tPhaseStart), progressed)

	// --- Phase: Persistence ---
	tPhaseStart = s.sclock().Now()

	if persistErr := s.persistToolResults(ctx, calls, results); persistErr != nil {
		return turn.End("", persistErr)
	}

	run.rounds.Timings.Persistence = s.since(tPhaseStart)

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
	if s.hookRunner != nil && s.hookRunner.Has(plugin.HookPostToolBatch) && len(calls) > 0 {
		hi := s.hookInput(plugin.HookPostToolBatch)
		hi.ToolCalls = s.batchToolCalls(calls, results)
		batchRes := s.hookRunner.RunPostToolBatch(s.apiLogContext(ctx), hi)
		for _, m := range batchRes.ModelContext {
			if err := s.deliverHookContext(m); err != nil {
				return turn.End("", err)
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
		return turn.End("", afterErr)
	}

	run.rounds.Timings.AfterAction = s.since(tPhaseStart)

	// Evaluate post-tool context usage (including persisted tool outputs and
	// any completed task_list seam in this batch) before injectPostToolSteering
	// drains steering into the next request. WarnThreshold stays governed by
	// maybeNudgeSelfCompact and automatic compaction so near-limit tool results
	// never inject extra steering right before checkpointing.
	s.maybeSteerCompact(len(run.accepted.system), compactSteerOptions{
		allowEarly: true,
		taskSeam:   taskResultsCompletedWithRemaining(results),
	})

	yieldToObserverCallback, steerErr := s.injectPostToolSteering(ctx, calls, results, &run.rounds.Loops)
	if steerErr != nil {
		return turn.End("", steerErr)
	}

	// Agent-requested self-compaction runs here: after AfterAction/steering (so a
	// strategy's AfterAction sees pre-compaction history) and before delivery (so a
	// compact+communicate round compacts in-activation, not at the next user turn).
	s.applyPendingForceCompact(ctx)

	// Emit round timings before checking result delivery.
	s.emit(run.rounds.FinishTimings(s.sclock().Now(), true))

	// communicate sets the flag, or this round posted question(s) (spec
	// §5.1) — either ends the turn; deliverIfCommunicated decides the
	// boundary state and composes them.
	askedThisRound := run.rounds.Asked(s.askPendingCount())
	if batchBlocked {
		// A post-tool hook stopped this round: stop automatic goal
		// re-arming for this input so no further model call runs behind
		// the hook stop.
		s.mu.Lock()
		s.batchHookStoppedTurn = true
		s.mu.Unlock()
		if !askedThisRound {
			// A tool post-hook stop yields to a visible reply or a pending ask,
			// never to a silent quiet yield: let batchBlocked publish and record
			// its reason instead of settling silently.
			s.clearQuietBoundaryForBatchStop()
		}
	}
	done, text, deliverErr := s.deliverIfCommunicated(roundCtx, askedThisRound)
	if deliverErr != nil {
		return turn.End("", deliverErr)
	}
	if done {
		// The worker delivered a reply or asked — it stopped on purpose.
		s.noteGoalBoundary(goal.WouldStop)
		return turn.End(text, nil)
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
	// runetrim.FirstLineClamp bounds the reason: it becomes a warning AND a steering
	// turn, and multi-line shell stderr must not fill the transcript.
	if batchBlocked {
		// A block with no stated reason still ends the turn with a legible
		// line, rather than a silent stop. Settle through the plain failure
		// boundary without running the goal progress classifier: PostToolBatch
		// exit 2 stops the round before any further model call, leaving a due
		// check for the next eligible continuation.
		batchStop = s.hookStopText(runetrim.FirstLineClamp(batchStop, maxHookStopReasonRunes), "a tool hook stopped this round")
		s.deliverHookUserMessage(batchStop)
		s.appendSteeringTurn(batchStop, events.SteeringKindHookContext)
		s.finishProcessingAtFailureBoundary(ctx)
		return turn.End("", nil)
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
			return turn.End("", abortErr)
		}
	}
	if yieldToObserverCallback || sessionLifecycleFault(ctx, "yield_observer") != nil {
		// A scheduling cut: the worker was still doing tools.
		s.noteGoalBoundary(goal.MoreWork)
		s.finishProcessingAtFailureBoundary(ctx)
		return turn.End("", nil)
	}
	// A managed job can finish while this tool batch is running. An ordinary
	// turn yields before another model round so the outer drain delivers that
	// completion as an EntryNotification turn. A notification turn is that
	// delivery already: it folds the arrival in at the start of its next
	// round, once that round is certain to make a model request.
	if run.kind != EntryNotification && s.peekNotifications() > 0 {
		s.noteGoalBoundary(goal.MoreWork)
		s.finishProcessingAtFailureBoundary(ctx)
		return turn.End("", nil)
	}
	return turn.NextRound()
}
