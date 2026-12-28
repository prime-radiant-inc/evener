package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// roundContentClass classifies a model round's assistant content. NoContent marks
// a round with no text and no tool calls (a model glitch that triggers the
// empty-retry path). HasPhase marks any content part carrying OpenAI Responses
// phase metadata (e.g. "final_answer"), which must be preserved in history even
// when otherwise empty so the model sees its own phase annotation and can
// course-correct. SkipHistory is a no-content round with no phase metadata — truly
// nothing to append.
type roundContentClass struct {
	NoContent   bool
	HasPhase    bool
	SkipHistory bool
}

// classifyRoundContent derives the round-content classification from the assistant
// text, the tool-call count, and the response content parts. It is pure: no
// locking, I/O, or mutation.
func classifyRoundContent(txt string, callCount int, content []llm.ContentPart) roundContentClass {
	noContent := strings.TrimSpace(txt) == "" && callCount == 0
	hasPhase := false
	for _, p := range content {
		if p.Phase != "" {
			hasPhase = true
			break
		}
	}
	return roundContentClass{
		NoContent:   noContent,
		HasPhase:    hasPhase,
		SkipHistory: noContent && !hasPhase,
	}
}

// noCallsRoute selects how the round handles a response that produced no tool
// calls.
type noCallsRoute int

const (
	// finishIdle ends a notification turn without resurrecting a completed run.
	finishIdle noCallsRoute = iota
	// runNoToolCalls routes through the empty/bare-text retry budget.
	runNoToolCalls
)

// After a terminal communicate, notification silence must not resurrect the run (#329).
func routeNoToolCalls(kind EntryKind, afterTerminalCommunicate bool) noCallsRoute {
	if kind == EntryNotification && afterTerminalCommunicate {
		return finishIdle
	}
	return runNoToolCalls
}

func (r *turnRun) configureRounds(maxToolRounds, spent int) {
	r.maxToolRounds = maxToolRounds
	r.goalControlsCap = goalControlsRoundCap(maxToolRounds, r.kind)
	r.roundCap = goalRoundCap(maxToolRounds, r.kind)
	if r.roundCap >= 0 {
		r.roundCap = max(r.roundCap-spent, 0)
	}
	r.round = 0
}

func (r *turnRun) moreRounds() bool {
	return r.roundCap < 0 || r.round < r.roundCap
}

// afterRound advances to the next round index. A provider-attempt retry and a
// completed round both advance; a same-round response retry leaves the index.
func (r *turnRun) afterRound() {
	r.round++
}

func (r *turnRun) clearRoundAttemptState() {
	r.accepted = attemptResult{}
	r.calls = nil
	r.roundCtx = nil
	r.imageCapRetries = 0
}

func (r *turnRun) startRound(now time.Time, askBefore int) {
	r.roundStart = now
	r.askBefore = askBefore
	r.timings = events.RoundTimings{Round: r.round}
}

// A clamped continuation exits successfully. Only a live goal resumes silently.
func (r *turnRun) finishRounds(goalLive bool) (goalBoundary bool, err error) {
	if r.goalControlsCap {
		return goalLive, nil
	}
	return false, &budgetExhaustionError{
		Budget:    exhaustedBudgetToolRounds,
		Limit:     r.maxToolRounds,
		Resumable: true,
	}
}

// A provider pause spends the continuation budget, not a tool round.
func (r *turnRun) notePauseTurn() *budgetExhaustionError {
	r.serverContinuations++
	if r.serverContinuations < maxServerContinuations {
		return nil
	}
	return &budgetExhaustionError{
		Budget:    exhaustedBudgetServerContinuations,
		Limit:     maxServerContinuations,
		Resumable: true,
	}
}

// stripLiveRollover cuts the response at a forged boundary and clears its
// continuation anchor, returning what the session announces.
func (r *turnRun) stripLiveRollover() (strip liveRolloverStrip, anchor string, stripped bool) {
	strip, stripped = stripLiveRollover(&r.accepted.reply)
	if !stripped {
		return liveRolloverStrip{}, "", false
	}
	if r.accepted.reply.ID != "" {
		anchor = r.accepted.reply.ID
		r.accepted.reply.ID = ""
	}
	return strip, anchor, true
}

func (r *turnRun) finishRoundTimings(elapsed time.Duration, includeToolPhases bool) events.RoundTimings {
	r.timings.TotalRound = elapsed
	overhead := r.timings.TotalRound - r.timings.SystemPrompt - r.timings.ContextMgmt - r.timings.HistoryExpand - r.timings.ToolDefs - r.timings.RequestBuild - r.timings.LLMCall
	if includeToolPhases {
		overhead -= r.timings.ToolExec + r.timings.Persistence + r.timings.AfterAction
	}
	r.timings.LoopOverhead = overhead
	return r.timings
}

func (r *turnRun) decideNoToolCalls(noContent bool, resultToolName string) noToolCallsDecision {
	dec := decideNoToolCalls(noContent, r.tracker, resultToolName)
	r.tracker = dec.Tracker
	return dec
}

func (s *Session) processRoundResponse(ctx context.Context, run *turnRun) (out string, returnNow, continueRound, retrySameRound bool, retErr error) {
	// The round settled, so its staged attention is now covered. A round
	// that failed — or was retried after compaction folded the steering
	// turn away — never reaches here, so coverage always means
	// "presented in a settled call of this turn".
	s.promoteStagedAttentionCoverage(run.accepted.request)

	if abortErr := s.abortResponseProcessing(ctx); abortErr != nil {
		return "", true, false, false, abortErr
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
		return "", true, false, false, abortErr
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
	run.lastText = reply.Text()
	calls := reply.ToolCalls()
	protocol := run.accepted.usedProfile.Protocol()
	googleTerminalSettlement := isGoogleNonAuthorizingTerminalSettlement(protocol, reply.Finish)
	if isGoogleNonAuthorizingStatus(protocol, reply.Finish) {
		reply.Message = stripToolCallsFromMessage(reply.Message)
		calls = nil
		s.resetCommunicatePreviews(run.communicatePreviewCalls)
	}
	content := classifyRoundContent(run.lastText, len(calls), reply.Message.Content)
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
	quietCompanion := !bareQuiet && strings.TrimSpace(run.lastText) != "" && s.hasQuietCommunicateCall(calls)
	if quietCompanion {
		roundCtx = context.WithValue(roundCtx, communicateCompanionKey{}, &communicateCompanion{text: quietCompanionText(reply.Message.Content)})
	}
	run.roundCtx = roundCtx
	if bareReply && run.accepted.kept != nil {
		bareStop = run.accepted.kept.hook
	} else if bareReply {
		bareStop = s.runReplyStopHook(ctx, run.lastText)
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
	if abortErr := errors.Join(s.emitAssistantResponse(ctx, *reply, run.accepted.modelResponse, run.lastText, content.SkipHistory, run.accepted.metadata, acceptedBareReply && stopErr == nil, bareQuiet, quietCompanion), stopErr); abortErr != nil {
		if refused, ok := errors.AsType[refusedEntryError](abortErr); ok && refused.entry.Kind == schema.TurnAssistant {
			// Its text left every screen with the turn, so it is sent again.
			run.accepted.modelResponse.StreamedAssistant, run.accepted.modelResponse.CommunicatePreviewCallIDs = false, nil
			abortErr = refusedEntryError{error: abortErr, reply: &refusedReply{
				entry: refused.entry, response: run.accepted.modelResponse, request: run.accepted.request, attempt: run.accepted.metadata,
				profile: run.accepted.profile, usedProfile: run.accepted.usedProfile, systemPrompt: run.accepted.system, hook: bareStop,
			}}
		}
		return "", true, false, false, abortErr
	}
	if googleTerminalSettlement {
		settlementErr := &googleInteractionSettlementError{
			InteractionID: reply.ID,
			Status:        reply.Finish.Raw,
		}
		errData := errorDataFromError(settlementErr)
		errData.Cause = &events.ErrorCause{
			Kind:     "provider",
			Provider: run.accepted.usedProfile.ID(),
			Model:    run.accepted.usedProfile.Model(),
		}
		s.emitTurnFailure(errData)
		s.finishProcessingAtFailureBoundary(ctx)
		return "", true, false, false, settlementErr
	}
	// pause_turn: model needs another turn (e.g. server-side web search still running).
	if pauseTurn {
		exhausted := run.notePauseTurn()
		s.emit(run.finishRoundTimings(s.since(run.roundStart), false))
		if exhausted != nil {
			s.emitBudgetExhaustionFailure(exhausted)
			return run.lastText, true, false, false, exhausted
		}
		return "", false, true, true, nil
	}
	run.serverContinuations = 0

	// Reverse-map provider-specific tool names to canonical names for registry lookup.
	for i := range calls {
		calls[i].Name = s.canonicalToolName(calls[i].Name)
	}

	if len(calls) == 0 && !content.SkipHistory {
		s.maybeSteerCompact(len(run.accepted.system), compactSteerOptions{allowEarly: true})
	}

	if bareReply {
		done, reply, err := s.deliverBareReply(ctx, run.lastText, bareStop)
		if done || err != nil {
			if err == nil {
				// The worker chose to stop and say something.
				s.noteGoalBoundary(wouldStop)
			}
			return reply, true, false, false, err
		}
		yieldToObserverCallback, steerErr := s.injectPostToolSteering(ctx, nil, nil, &run.toolSigs, &run.toolSigFailed)
		if steerErr != nil {
			return "", true, false, false, steerErr
		}
		s.emit(run.finishRoundTimings(s.since(run.roundStart), false))
		if yieldToObserverCallback || sessionLifecycleFault(ctx, "yield_observer") != nil {
			// A scheduling cut: the worker was still doing tools.
			s.noteGoalBoundary(moreWork)
			s.finishProcessingAtFailureBoundary(ctx)
			return "", true, false, false, nil //nolint:nilerr // an observer yield is a scheduling cut, not an error
		}
		if run.kind != EntryNotification && s.peekNotifications() > 0 {
			s.noteGoalBoundary(moreWork)
			s.finishProcessingAtFailureBoundary(ctx)
			return "", true, false, false, nil
		}
		return "", false, true, false, nil
	}
	if bareQuiet {
		s.beginCommunicateRound()
		s.recordQuietYield()
		done, reply, err := s.deliverIfCommunicated(roundCtx, false)
		if err != nil {
			return "", true, false, false, err
		}
		if done {
			s.noteGoalBoundary(wouldStop)
			return reply, true, false, false, nil
		}
	}
	if len(calls) == 0 {
		route := routeNoToolCalls(run.kind, s.hasAcceptedTerminalCommunicate())
		if route == finishIdle {
			s.noteGoalBoundary(wouldStop)
			s.finishProcessingAtBoundary(ctx, SessionIdle)
			return "", true, false, false, nil
		}
		retry, ferr := s.handleNoToolCalls(content.NoContent, run)
		if !retry {
			return "", true, false, false, ferr
		}
		// Don't count empty/bare-text retries as tool rounds.
		s.emit(run.finishRoundTimings(s.since(run.roundStart), false))
		return "", false, true, true, nil
	}
	run.calls = calls
	return "", false, false, false, nil
}

func (s *Session) finalizeInputRounds(ctx context.Context, run *turnRun) (out string, progressed bool, err error) {
	_, goalLive := s.getOrCreateGoalStore().EvaluationSnapshot()
	goalBoundary, err := run.finishRounds(goalLive)
	if goalBoundary {
		s.noteGoalBoundary(moreWork)
	} else {
		s.recordNotice(schema.NoticeInfo{Kind: schema.NoticeTurnLimit, TurnLimit: &schema.TurnLimitNotice{MaxToolRoundsPerInput: run.maxToolRounds}})
		s.emit(events.TurnLimitData{MaxToolRoundsPerInput: run.maxToolRounds})
	}
	s.finishProcessingAtFailureBoundary(ctx)
	return run.lastText, run.progressed, err
}
