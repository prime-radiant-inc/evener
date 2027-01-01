package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/model"
	"primeradiant.com/evener/agent/internal/supervision/children"
	"primeradiant.com/evener/agent/internal/turn"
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
	googleTerminalSettlement := isGoogleNonAuthorizingTerminalSettlement(protocol, reply.Finish)
	if isGoogleNonAuthorizingStatus(protocol, reply.Finish) {
		reply.Message = stripToolCallsFromMessage(reply.Message)
		s.resetCommunicatePreviews(run.rounds.CommunicatePreviews)
	}
	content, calls := run.rounds.ReadReply(reply)
	text := run.rounds.LastText
	if diagnostics := children.RunDiagnosticsFromContext(ctx); diagnostics != nil {
		diagnostics.RecordAttempt(reply.Finish.Reason, content.NoContent, cumulativeUsageSnapshot(reply.Usage))
	}
	pauseTurn := reply.Finish.Reason == llm.FinishReasonPauseTurn
	// Keep partial provider state (such as a server-side web search) and
	// terminal settlements even when they have no text or client tool calls.
	if (pauseTurn || googleTerminalSettlement) && len(reply.Message.Content) > 0 {
		content.SkipHistory = false
	}

	roundCtx := context.WithValue(ctx, communicateEntryKindKey{}, run.kind)
	var bareReply, bareQuiet bool
	if len(calls) == 0 && reply.Finish.Reason == llm.FinishReasonStop && !content.NoContent && !s.communicated() {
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
		roundCtx = context.WithValue(roundCtx, communicateCompanionKey{}, &communicateCompanion{text: quietCompanionText(reply.Message.Content)})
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
	if googleTerminalSettlement {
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
