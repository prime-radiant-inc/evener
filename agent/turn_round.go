package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/model"
	"primeradiant.com/evener/agent/internal/runetrim"
	"primeradiant.com/evener/agent/internal/skillstate"
	"primeradiant.com/evener/agent/internal/supervision/children"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/internal/turn"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// finishRounds turns the owner's end-of-rounds decision into the turn's error:
// a goal-controlled cut succeeds, and only a spent input cap reports exhaustion.
func (r *turnRun) finishRounds(goalLive bool) (finished turn.Outcome, err error) {
	finished = r.rounds.Finish(goalLive)
	if !finished.Exhausted {
		return finished, nil
	}
	return finished, &budgetExhaustionError{
		Budget:    exhaustedBudgetToolRounds,
		Limit:     finished.Limit,
		Resumable: true,
	}
}

// stripLiveRollover cuts the response at a forged boundary and clears its
// continuation anchor, returning what the session announces.
func (r *turnRun) stripLiveRollover() (strip model.LiveRolloverStrip, anchor string, stripped bool) {
	strip, stripped = model.StripLiveRollover(&r.accepted.reply)
	if !stripped {
		return model.LiveRolloverStrip{}, "", false
	}
	if r.accepted.reply.ID != "" {
		anchor = r.accepted.reply.ID
		r.accepted.reply.ID = ""
	}
	return strip, anchor, true
}

func (s *Session) processRoundResponse(ctx context.Context, run *turnRun) turn.RoundResult {
	// The round settled, so its staged attention is now covered. A round
	// that failed — or was retried after compaction folded the steering
	// turn away — never reaches here, so coverage always means
	// "presented in a settled call of this turn".
	s.promoteStagedAttentionCoverage(run.accepted.request)

	if abortErr := s.abortResponseProcessing(ctx); abortErr != nil {
		return turn.End("", abortErr)
	}

	if run.accepted.kept == nil {
		// Accumulate usage and record exact input token count for pressure calculation.
		s.recordResponseUsage(run.accepted.reply, run.accepted.request, run.accepted.usedProfile)

		// Best-effort nudge: when pressure crosses WarnThreshold, steer the agent to
		// self-compact at its next clean seam. recordResponseUsage above just refreshed
		// lastInputTokens, so pressure reflects the round that completed. The latch keeps
		// this one-shot until the next compaction; the nudge is queued as steering and
		// reaches the model before the next round's model call.
		s.maybeNudgeSelfCompact(len(run.accepted.system))
	}

	if abortErr := s.abortResponseProcessing(ctx); abortErr != nil {
		return turn.End("", abortErr)
	}

	if strip, anchor, stripped := run.stripLiveRollover(); stripped {
		// A stored response ID is the continuation anchor a later request
		// chains to (Google's interaction, the Responses API's
		// previous_response_id), and the provider's copy of it still holds
		// the forged suffix this strip removed. Drop the anchor so the next
		// request replays full history instead of continuing from that copy.
		anchorDesc := ""
		if anchor != "" {
			anchorDesc = fmt.Sprintf(", and cleared continuation anchor %q", anchor)
		}
		s.emitDiagnosticWarning(events.WarningData{
			Code:   "live_rollover_stripped",
			Source: string(diagnostic.SourceEvener),
			Message: fmt.Sprintf(
				"Intercepted a forged turn boundary (%s) in a live model response: stripped %d bytes from %d content parts and dropped %d tool calls%s",
				strip.Marker, strip.Bytes, strip.Parts, strip.ToolCalls, anchorDesc),
		})
	}

	reply := &run.accepted.reply
	protocol := run.accepted.usedProfile.Protocol()
	replyClass := run.rounds.ReadReply(reply, protocol)
	if replyClass.NonAuthorizingStatus {
		s.resetCommunicatePreviews(run.rounds.CommunicatePreviews)
	}
	content, calls := replyClass.Content, replyClass.Calls
	text := run.rounds.LastText
	if diagnostics := children.RunDiagnosticsFromContext(ctx); diagnostics != nil {
		diagnostics.RecordAttempt(reply.Finish.Reason, content.NoContent, cumulativeUsageSnapshot(reply.Usage))
	}
	pauseTurn := replyClass.PauseTurn

	roundCtx := context.WithValue(ctx, communicateEntryKindKey{}, run.kind)
	var bareReply, bareQuiet bool
	if replyClass.ToolFreeStop && !s.communicated() {
		if s.reportsToParent() {
			drainable, workErr := s.subagentHasDrainableWork()
			bareReply = run.kind == EntryUserInput && workErr == nil && !drainable && s.usesDefaultCommunicateOutputEnvelope()
			bareQuiet = !bareReply && ((workErr == nil && drainable) ||
				(run.kind == EntryDelegateAttention && s.canQuietlyYield(roundCtx) == nil))
		} else if run.kind == EntryUserInput && s.usesDefaultCommunicateOutputEnvelope() {
			bareQuiet = run.queuedIdentity.SteeringCarrier && !run.carrierAnswersAsk && s.AwaitingAnswer()
			bareReply = !bareQuiet
		} else {
			bareQuiet = run.kind == EntryNotification && s.hasAcceptedTerminalCommunicate()
		}
	}
	var bareStop hooks.StopResult
	quietCompanion := !bareQuiet && strings.TrimSpace(text) != "" && s.hasQuietCommunicateCall(calls)
	if quietCompanion {
		roundCtx = context.WithValue(roundCtx, communicateCompanionKey{}, &communicateCompanion{text: toolexec.QuietCompanionText(reply.Message.Content)})
	}
	if bareReply && run.accepted.kept != nil {
		bareStop = run.accepted.kept.hook
	} else if bareReply {
		bareStop = s.runReplyStopHook(ctx, text)
		if bareStop.Stopped {
			// The provider's stored response holds only the vetoed draft; clear
			// its continuation anchor so the next request replays full history.
			reply.ID = ""
		}
	}
	acceptedBareReply := bareReply && !bareStop.Blocked && !bareStop.Stopped
	var stopErr error
	if acceptedBareReply {
		// Finish fallible hook delivery before publishing terminal evidence.
		// Model context is queued here and joins history on the next request,
		// after the assistant response. Blocked drafts are recorded first.
		stopErr = s.deliverReplyStopHookContext(bareStop.ModelContext)
		bareStop.ModelContext = nil
	}
	if abortErr := errors.Join(s.emitAssistantResponse(ctx, *reply, run.accepted.modelResponse, text, content.SkipHistory, run.accepted.metadata, acceptedBareReply && stopErr == nil, bareQuiet, quietCompanion), stopErr); abortErr != nil {
		if refused, ok := errors.AsType[refusedEntryError](abortErr); ok && refused.entry.Kind == schema.TurnAssistant {
			// Its text left every screen with the turn, so it is sent again.
			run.accepted.modelResponse.StreamedAssistant, run.accepted.modelResponse.CommunicatePreviewCallIDs = false, nil
			abortErr = refusedEntryError{error: abortErr, reply: &refusedReply{
				entry: refused.entry, response: run.accepted.modelResponse, request: run.accepted.request, attempt: run.accepted.metadata,
				profile: run.accepted.profile, usedProfile: run.accepted.usedProfile, systemPrompt: run.accepted.system, hook: bareStop,
			}}
		}
		return turn.End("", abortErr)
	}
	if replyClass.TerminalSettlement {
		settlementErr := &googleInteractionSettlementError{
			InteractionID: reply.ID,
			Status:        reply.Finish.Raw,
		}
		errData := delivery.ErrorDataFromError(settlementErr)
		errData.Cause = &events.ErrorCause{
			Kind:     "provider",
			Provider: run.accepted.usedProfile.ID(),
			Model:    run.accepted.usedProfile.Model(),
		}
		s.emitTurnFailure(errData)
		s.finishProcessingAtFailureBoundary(ctx)
		return turn.End("", settlementErr)
	}
	// pause_turn: model needs another turn (e.g. server-side web search still running).
	if pauseTurn {
		var exhausted *budgetExhaustionError
		if !run.rounds.NotePause() {
			exhausted = &budgetExhaustionError{
				Budget:    exhaustedBudgetServerContinuations,
				Limit:     turn.MaxServerContinuations,
				Resumable: true,
			}
		}
		s.emit(run.rounds.FinishTimings(s.sclock().Now(), false))
		if exhausted != nil {
			s.emitBudgetExhaustionFailure(exhausted)
			return turn.End(text, exhausted)
		}
		return turn.RetrySameRound()
	}
	run.rounds.ResetPauses()

	// Reverse-map provider-specific tool names to canonical names for registry lookup.
	for i := range calls {
		calls[i].Name = s.canonicalToolName(calls[i].Name)
	}

	if len(calls) == 0 && !content.SkipHistory {
		s.maybeSteerCompact(len(run.accepted.system), compactSteerOptions{allowEarly: true})
	}

	if bareReply {
		done, reply, err := s.deliverBareReply(ctx, text, bareStop)
		if done || err != nil {
			if err == nil {
				// The worker chose to stop and say something.
				s.noteGoalBoundary(goal.WouldStop)
			}
			return turn.End(reply, err)
		}
		yieldToObserverCallback, steerErr := s.injectPostToolSteering(ctx, nil, nil, &run.rounds.Loops)
		if steerErr != nil {
			return turn.End("", steerErr)
		}
		s.emit(run.rounds.FinishTimings(s.sclock().Now(), false))
		if yieldToObserverCallback || sessionLifecycleFault(ctx, "yield_observer") != nil {
			// A scheduling cut: the worker was still doing tools.
			s.noteGoalBoundary(goal.MoreWork)
			s.finishProcessingAtFailureBoundary(ctx)
			return turn.End("", nil)
		}
		if run.kind != EntryNotification && s.peekNotifications() > 0 {
			s.noteGoalBoundary(goal.MoreWork)
			s.finishProcessingAtFailureBoundary(ctx)
			return turn.End("", nil)
		}
		return turn.NextRound()
	}
	if bareQuiet {
		s.beginCommunicateRound()
		s.recordQuietYield()
		done, reply, err := s.deliverIfCommunicated(roundCtx, false)
		if err != nil {
			return turn.End("", err)
		}
		if done {
			s.noteGoalBoundary(goal.WouldStop)
			return turn.End(reply, nil)
		}
	}
	if len(calls) == 0 {
		if turn.RouteNoToolCalls(run.kind == EntryNotification, s.hasAcceptedTerminalCommunicate()) == turn.FinishIdle {
			s.noteGoalBoundary(goal.WouldStop)
			s.finishProcessingAtBoundary(ctx, SessionIdle)
			return turn.End("", nil)
		}
		decision := run.rounds.DecideNoToolCalls(content.NoContent, s.resultToolName())
		retry, ferr := s.applyNoToolCallsDecision(decision, reply.Finish.Reason)
		if !retry {
			return turn.End("", ferr)
		}
		// Don't count empty/bare-text retries as tool rounds.
		s.emit(run.rounds.FinishTimings(s.sclock().Now(), false))
		return turn.RetrySameRound()
	}
	return s.executeRoundTools(ctx, roundCtx, run, calls)
}

func (s *Session) finalizeInputRounds(ctx context.Context, run *turnRun) (out string, progressed bool, err error) {
	_, goalLive := s.getOrCreateGoalStore().EvaluationSnapshot()
	finished, err := run.finishRounds(goalLive)
	if finished.GoalBoundary {
		s.noteGoalBoundary(goal.MoreWork)
	} else {
		s.recordNotice(schema.NoticeInfo{Kind: schema.NoticeTurnLimit, TurnLimit: &schema.TurnLimitNotice{MaxToolRoundsPerInput: finished.Limit}})
		s.emit(events.TurnLimitData{MaxToolRoundsPerInput: finished.Limit})
	}
	s.finishProcessingAtFailureBoundary(ctx)
	return run.rounds.LastText, run.rounds.Progressed, err
}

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

// beginRoundRecorder installs a fresh recorder for the round about to run. Per
// round, not per turn: a round that fails before its own model call must never
// settle on the previous round's salvage.
func (s *Session) beginRoundRecorder() {
	rec := &model.Round{}
	s.mu.Lock()
	s.currentRoundRecorder = rec
	s.mu.Unlock()
}

// roundSalvageRecorder returns the round's recorder — what the model call
// records into and what settlement reads. Never nil: the round loop installs
// one per round, and a caller outside the loop (a direct model call) gets an
// empty one installed on first use, which reads as "nothing salvaged".
func (s *Session) roundSalvageRecorder() *model.Round {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.currentRoundRecorder == nil {
		s.currentRoundRecorder = &model.Round{}
	}
	return s.currentRoundRecorder
}

func (s *Session) beginInputRound(ctx context.Context, run *turnRun) error {
	run.accepted = attemptResult{}
	// The same admission rule the drain loop applies before a turn, applied
	// before every round after the first: an input does not stop being
	// admitted once it has started. A record this input already made can
	// stop the writer mid-input -- a tool-result line that landed partially
	// is the ordinary way -- and every round behind it would make another
	// model request and another batch of tool executions whose results the
	// transcript already refuses, leaving work that exists in memory and
	// nowhere else. Round 0 is not re-checked: the drain loop's gate and
	// this input's own user-input record already stand in front of it.
	if run.rounds.Index() > 0 {
		if err := s.refuseTurnOnUnhealthyTranscript(ctx); err != nil {
			return err
		}
	}
	// A server whose first connect failed has no registered tool, so nothing
	// else in the turn would ever redial it. Retrying before the round is
	// prepared keeps a recovered server's tools out of the round that already
	// started without them and in effect from this one; the manager's own
	// backoff window makes a still-failed attempt free.
	s.retryFailedMCP(ctx)
	now := s.sclock().Now()
	askBefore := s.askPendingCount()
	// Install this round's salvage recorder before anything can fail, so a
	// round that never reaches its model call cannot settle on the previous
	// round's partial output.
	s.beginRoundRecorder()
	run.rounds.Start(now, askBefore)

	s.mu.Lock()
	s.totalRounds++
	s.mu.Unlock()

	select {
	case <-ctx.Done():
		s.emit(delivery.ErrorDataFromError(ctx.Err()))
		// Leave the processing boundary for the outer cancellation handler.
		// A cancellation between rounds has the same marker-admission and
		// pending-ask boundary as cancellation before the first round.
		return ctx.Err()
	default:
	}
	return nil
}

func (s *Session) callRoundModelWithRecovery(ctx context.Context, run *turnRun) (retryRound bool, retErr error) {
	var (
		profile, usedProfile *provider.Profile
		sys                  string
		req                  llm.Request
		prepared             preparedModelCall
		modelResp            sessionModelResponse
		attempt              ModelAttemptMetadata
		imageRetries         model.ImageCapRetries
		tPhaseStart          time.Time
		err, prepareErr      error
	)
	// A turn the disk cut short goes on from the reply it could not record.
	kept := s.takeReply()
	if kept != nil {
		profile, usedProfile, sys, req = kept.profile, kept.usedProfile, kept.systemPrompt, kept.request
		modelResp, attempt, tPhaseStart = kept.response, kept.attempt, s.sclock().Now()
	}
	// A call that waited out a usage limit (waitOutUsageLimit) makes the
	// round's request again: prepared afresh, so it runs on a model
	// switched to meanwhile and carries steering and notifications that
	// arrived meanwhile, and within the same round, so waiting spends no
	// round.
	for kept == nil {
		// Notifications that arrived since the opener's drain or the
		// previous request join this request, including a pause_turn
		// continuation, which does not advance the round. They count as
		// delivered only once a request is dispatched (below), so any exit
		// before that leaves them owed.
		if run.kind == EntryNotification {
			s.injectLaterJobNotifications(ctx)
		}
		prepared, prepareErr = s.prepareModelRequestWithError(ctx, run.rounds.Index(), &run.rounds.Timings)
		profile, sys, req = prepared.profile, prepared.systemPrompt, prepared.request
		if prepareErr != nil {
			break
		}
		// --- Phase: LLMCall ---
		tPhaseStart = s.sclock().Now()
		quotaWakes := s.quotaWakeCount()
		s.noteParentJobActivity(jobPhaseAwaitingModel)
		// Completions awaiting a request settle only once one built from
		// the transcript holding their reminders has actually been handed
		// to the provider; the client reports that moment. A provider
		// error after it still settles them (the turn fails visibly, or
		// waits and retries from the same transcript), while a Stop, an
		// admission refusal or any other failure before it leaves them
		// owed.
		var requestSent atomic.Bool
		sentCtx := llm.WithRequestSentObserver(ctx, func() { requestSent.Store(true) })
		modelResp, req, attempt, usedProfile, err = s.callModelWithFallback(sentCtx, prepared)
		if requestSent.Load() {
			s.settleJobNotificationsCarriedByRequest(ctx)
		}
		run.rounds.TrackPreviews(modelResp.CommunicatePreviewCallIDs)
		// Recover from an unsupported-image 4xx within the same tool round
		// so stripping the image and retrying does not spend MaxToolRoundsPerInput.
		if err != nil {
			// The exact request already exhausted image-only recovery. A
			// preview, document strip or compaction cannot fix that budget.
			if _, _, rejected := model.ImageByteRejection(err); rejected {
				run.rounds.Timings.LLMCall = s.since(tPhaseStart)
				return s.handleModelError(ctx, err, req, &run.recovery, true)
			}
			if imgRetry, imgCancelErr := s.recoverUnsupportedNativeImages(ctx, err, req); imgCancelErr != nil {
				s.settleInterruptedRound()
				return false, imgCancelErr
			} else if imgRetry {
				s.resetCommunicatePreviews(run.rounds.CommunicatePreviews)
				continue
			}
			// Evict the oldest tool-result image bytes (the transcript
			// keeps them) and retry within the same tool round, so the
			// provider's per-request image cap neither ends the session nor
			// spends MaxToolRoundsPerInput (#8569).
			if ids := imageRetries.Claim(err, req); len(ids) > 0 {
				s.evictToolResultImages(err, ids)
				s.resetCommunicatePreviews(run.rounds.CommunicatePreviews)
				continue
			}
			// When a request carrying an overlaid one-turn tool preview hits
			// a provider context-length or payload-size error, retry the
			// compact digest already in history within the same tool round
			// before stripping documents or spending compaction recovery.
			// Clearing pending previews guarantees req.UncachedTailMessages == 0
			// on the retry.
			if model.NeedsPreviewContextRetry(err, req) {
				s.mu.Lock()
				s.clearPendingToolPreviewsLocked()
				s.mu.Unlock()
				s.emit(delivery.BareWarningDataFromError(
					"Context length exceeded with one-turn tool preview — retrying with compact digest", err))
				s.resetCommunicatePreviews(run.rounds.CommunicatePreviews)
				continue
			}
		}
		// The wait reports the retry group that met the limit — the last
		// group the round ran, the one whose error this is — not the
		// phase's: a fallback that hits quota after the primary failed is
		// neither billed the primary's runtime nor reported under the
		// primary's name, and the post-call settlement below is not the
		// call. The wait's start announcement samples both, so a client's
		// chip renders the call's real runtime, not a wait that starts at
		// zero, under the model that actually met the limit.
		sample := s.roundSalvageRecorder().QuotaSample()
		retry, waitErr := s.waitOutUsageLimit(ctx, err, sample.Model, quotaWakes, sample.Elapsed)
		if waitErr != nil {
			err = waitErr
		}
		if !retry {
			break
		}
		s.resetCommunicatePreviews(run.rounds.CommunicatePreviews)
	}
	if prepareErr != nil {
		// A speculative document strip this attempt never dispatched cannot
		// have resolved anything; restore the payload before another
		// recovery branch runs (#4465).
		s.mu.Lock()
		s.mediaReplay.RollbackSpeculatedDocuments()
		s.mu.Unlock()
		if run.recovery.ClaimLocalAdmissionCompaction(prepareErr, s.contextMgr != nil) {
			s.emit(delivery.WarningDataFromError(
				"Local context admission failed; compacting context and retrying", prepareErr))
			s.forceCompactForModelRecovery(ctx)
			return true, nil
		}
		return false, prepareErr
	}
	run.rounds.Timings.LLMCall = s.since(tPhaseStart)

	if err == nil {
		// A speculative document strip whose retry succeeded was the fix:
		// keep those payloads out of later requests (#4465).
		s.mu.Lock()
		s.mediaReplay.CommitSpeculatedDocuments()
		s.mu.Unlock()
		if abortErr := errors.Join(s.abortResponseProcessing(ctx), sessionLifecycleFault(ctx, "abort_after_model")); abortErr != nil {
			return false, abortErr
		}
	}

	if err != nil {
		// The attempt carrying a speculative strip failed, so the strip did
		// not resolve the error: restore the payload before any recovery
		// branch below, including compaction (#4465).
		s.mu.Lock()
		s.mediaReplay.RollbackSpeculatedDocuments()
		s.mu.Unlock()
		if run.recovery.ClaimLocalAdmissionCompaction(err, s.contextMgr != nil) {
			s.emit(delivery.WarningDataFromError(
				"Local context admission failed; compacting context and retrying", err))
			s.forceCompactForModelRecovery(ctx)
			return true, nil
		}
		if model.IsLocalContextBudgetError(err) {
			return false, err
		}
		// A request-size rejection (413) on a request carrying tool-result
		// documents is bounded document recovery, not context pressure:
		// compaction preserves the newest tool results, so the oversized
		// payload would survive it and fail again (#4465).
		if ids, retry := run.recovery.ClaimDocumentRetry(model.IsDocumentPayloadSizeRejection(err), req); retry {
			s.mu.Lock()
			s.clearPendingToolPreviewsLocked()
			s.mu.Unlock()
			s.mu.Lock()
			s.mediaReplay.SpeculateDocuments(ids)
			s.mu.Unlock()
			s.emit(delivery.BareWarningDataFromError(
				"Provider rejected the request size for a tool-result document — retrying without the document payload", err))
			s.resetCommunicatePreviews(run.rounds.CommunicatePreviews)
			return true, nil
		}
		if run.recovery.ClaimProviderContextRecovery(err, s.contextMgr != nil) {
			failedProvider, failedModel := strings.TrimSpace(req.Provider), strings.TrimSpace(req.Model)
			if failedProvider == "" {
				failedProvider = profile.ID()
			}
			if failedModel == "" {
				failedModel = profile.Model()
			}
			s.emit(delivery.BareWarningDataFromError(
				"Context length exceeded: Provider context disagreement for "+failedProvider+"/"+failedModel+"; compacting context and retrying", err))
			// Drop any pending previews, including previews locally declined
			// against a measured baseline, before compaction clears
			// LastInputTokens so the compacted retry cannot re-overlay them.
			s.mu.Lock()
			s.clearPendingToolPreviewsLocked()
			s.mu.Unlock()
			s.forceCompactForModelRecovery(ctx)
			return true, nil
		}
		// Compaction preserves the newest tool results, so a context-length
		// rejection caused by a document batch survives it. After the one
		// bounded compaction, retry once with the documents stripped and
		// annotated (#4465).
		if ids, retry := run.recovery.ClaimDocumentRetry(model.IsProviderContextLengthError(err), req); retry {
			s.mu.Lock()
			s.clearPendingToolPreviewsLocked()
			s.mu.Unlock()
			s.mu.Lock()
			s.mediaReplay.SpeculateDocuments(ids)
			s.mu.Unlock()
			s.emit(delivery.BareWarningDataFromError(
				"Context length exceeded with tool-result documents — retrying without the document payload", err))
			s.resetCommunicatePreviews(run.rounds.CommunicatePreviews)
			return true, nil
		}
		retry, ferr := s.handleModelError(ctx, err, req, &run.recovery, false)
		if retry {
			s.resetCommunicatePreviews(run.rounds.CommunicatePreviews)
			return true, nil
		}
		return false, ferr
	}
	run.accepted = attemptResult{
		profile:       profile,
		usedProfile:   usedProfile,
		system:        sys,
		request:       req,
		modelResponse: modelResp,
		metadata:      attempt,
		reply:         modelResp.Response,
		kept:          kept,
	}
	return false, nil
}

// turnRun carries the state and decisions of one native input turn. Session
// admits the input, orders the drain and applies effects under its existing
// locks; turnRun methods receive explicit values and return decisions instead
// of reaching back into the session.
type turnRun struct {
	kind            EntryKind
	input           string
	images          []ImageAttachment
	inputProvenance *provenance.Causal

	skillSelection *schema.SkillInputRecord
	skillBatch     *skillstate.Batch
	skillRouteErr  error

	queuedIdentity    queuedClientMutationIdentity
	carrierAnswersAsk bool

	rootAttentionIDs      []string
	rootAttentionAccepted bool
	admittedToRounds      bool
	runningTurnID         string

	rounds turn.Rounds

	recovery model.Recovery

	accepted attemptResult
}

// attemptResult is the accepted model attempt a round owns: the profile and
// request that answered, the response and its metadata, the reply copy the
// round acts on, and any disk-refused reply it resumes from.
type attemptResult struct {
	profile, usedProfile *provider.Profile
	system               string
	request              llm.Request
	modelResponse        sessionModelResponse
	metadata             ModelAttemptMetadata
	reply                llm.Response
	kept                 *refusedReply
}

func newTurnRun(input string, images []ImageAttachment, kind EntryKind, inputProvenance *provenance.Causal) *turnRun {
	return &turnRun{
		kind:            kind,
		input:           input,
		images:          images,
		inputProvenance: inputProvenance,
	}
}
