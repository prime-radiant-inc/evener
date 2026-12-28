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

func (r *turnRun) roundIndex() int {
	return r.round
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
	r.profile, r.usedProfile = nil, nil
	r.sys = ""
	r.req = llm.Request{}
	r.modelResp = sessionModelResponse{}
	r.attempt = ModelAttemptMetadata{}
	r.kept = nil
	r.resp = llm.Response{}
	r.calls = nil
	r.roundCtx = nil
	r.imageCapRetries = 0
}

func (r *turnRun) startRound(round int, now time.Time, askBefore int) {
	r.roundStart = now
	r.askBefore = askBefore
	r.timings = events.RoundTimings{Round: round}
}

type roundLimitOutcome struct {
	GoalBoundary    bool
	NoticeTurnLimit bool
	MaxToolRounds   int
	Text            string
	Progressed      bool
	Err             error
}

// finishRounds decides whether reaching the round limit resumes a live goal or
// records a visible turn-limit notice, and whether the exhaustion is an error.
func (r *turnRun) finishRounds(goalLive bool) roundLimitOutcome {
	outcome := roundLimitOutcome{
		MaxToolRounds: r.maxToolRounds,
		Text:          r.lastText,
		Progressed:    r.progressed,
	}
	if r.goalControlsCap && goalLive {
		outcome.GoalBoundary = true
		return outcome
	}
	outcome.NoticeTurnLimit = true
	if !r.goalControlsCap {
		outcome.Err = &budgetExhaustionError{
			Budget:    exhaustedBudgetToolRounds,
			Limit:     r.maxToolRounds,
			Resumable: true,
		}
	}
	return outcome
}

// responseClassification is the settled result of classifying one model
// response before the session records, delivers or acts on it.
type responseClassification struct {
	Text                     string
	Calls                    []llm.ToolCallData
	NoContent                bool
	SkipHistory              bool
	GoogleTerminalSettlement bool
	PauseTurn                bool
	ResetCommunicatePreviews bool
}

func (r *turnRun) classifyResponse() responseClassification {
	txt := r.resp.Text()
	r.lastText = txt
	calls := r.resp.ToolCalls()
	googleTerminalSettlement := isGoogleNonAuthorizingTerminalSettlement(r.usedProfile.Protocol(), r.resp.Finish)
	googleNonAuthorizing := isGoogleNonAuthorizingStatus(r.usedProfile.Protocol(), r.resp.Finish)
	resetPreviews := false
	if googleNonAuthorizing {
		r.resp.Message = stripToolCallsFromMessage(r.resp.Message)
		calls = nil
		resetPreviews = true
	}
	rc := classifyRoundContent(txt, len(calls), r.resp.Message.Content)
	skipHistory := rc.SkipHistory
	// A pause_turn response is the provider's partial state. Even when it
	// carries only server-side tool blocks (a web search still running) and
	// no text or client tool calls, the continuation must see it again, so
	// keep it in history instead of dropping it as a no-content round.
	if r.resp.Finish.Reason == llm.FinishReasonPauseTurn && len(r.resp.Message.Content) > 0 {
		skipHistory = false
	}
	if googleTerminalSettlement && len(r.resp.Message.Content) > 0 {
		skipHistory = false
	}
	return responseClassification{
		Text:                     txt,
		Calls:                    calls,
		NoContent:                rc.NoContent,
		SkipHistory:              skipHistory,
		GoogleTerminalSettlement: googleTerminalSettlement,
		PauseTurn:                r.resp.Finish.Reason == llm.FinishReasonPauseTurn,
		ResetCommunicatePreviews: resetPreviews,
	}
}

// stripLiveRollover cuts the response at a forged boundary and clears its
// continuation anchor, returning what the session announces.
func (r *turnRun) stripLiveRollover() (strip liveRolloverStrip, anchor string, stripped bool) {
	strip, stripped = stripLiveRollover(&r.resp)
	if !stripped {
		return liveRolloverStrip{}, "", false
	}
	if r.resp.ID != "" {
		anchor = r.resp.ID
		r.resp.ID = ""
	}
	return strip, anchor, true
}

type bareReplyInputs struct {
	ReportsToParent     bool
	DrainableWork       bool
	WorkErr             error
	UsesDefaultEnvelope bool
	AwaitingAnswer      bool
	QuietYieldAllowed   bool
	TerminalCommunicate bool
}

type bareReplyDecision struct {
	Reply bool
	Quiet bool
}

func (r *turnRun) isBareTextStop(cls responseClassification, communicated bool) bool {
	return len(cls.Calls) == 0 && r.resp.Finish.Reason == llm.FinishReasonStop &&
		!cls.NoContent && strings.TrimSpace(r.lastText) != "" && !communicated
}

func (r *turnRun) decideBareReply(bareTextStop bool, in bareReplyInputs) bareReplyDecision {
	if !bareTextStop {
		return bareReplyDecision{}
	}
	if in.ReportsToParent {
		bareReply := in.UsesDefaultEnvelope && r.kind == EntryUserInput && in.WorkErr == nil && !in.DrainableWork
		bareQuiet := !bareReply && ((in.WorkErr == nil && in.DrainableWork) ||
			(r.kind == EntryDelegateAttention && in.QuietYieldAllowed))
		return bareReplyDecision{Reply: bareReply, Quiet: bareQuiet}
	}
	if r.kind == EntryUserInput && in.UsesDefaultEnvelope {
		noteAckWhileAwaiting := r.queuedIdentity.SteeringCarrier && !r.carrierAnswersAsk && in.AwaitingAnswer
		return bareReplyDecision{Reply: !noteAckWhileAwaiting, Quiet: noteAckWhileAwaiting}
	}
	return bareReplyDecision{Quiet: r.kind == EntryNotification && in.TerminalCommunicate}
}

func (r *turnRun) hasQuietCompanion(bareQuiet, hasQuietCall bool) bool {
	return !bareQuiet && strings.TrimSpace(r.lastText) != "" && hasQuietCall
}

type pauseTurnOutcome struct {
	Exhausted *budgetExhaustionError
	Timings   events.RoundTimings
	Text      string
}

func (r *turnRun) notePauseTurn(elapsed time.Duration) pauseTurnOutcome {
	// Don't count pause_turn as a tool round.
	r.serverContinuations++
	timings := r.finishRoundTimings(elapsed, false)
	if r.serverContinuations >= maxServerContinuations {
		// Stop the chain on its own budget; the pause responses
		// already emitted stay in history, so the turn is resumable.
		return pauseTurnOutcome{
			Exhausted: &budgetExhaustionError{
				Budget:    exhaustedBudgetServerContinuations,
				Limit:     maxServerContinuations,
				Resumable: true,
			},
			Timings: timings,
			Text:    r.lastText,
		}
	}
	return pauseTurnOutcome{Timings: timings}
}

func (r *turnRun) noteNonPauseResponse() {
	r.serverContinuations = 0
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

func (r *turnRun) routeNoCalls(terminalCommunicate bool) noCallsRoute {
	return routeNoToolCalls(r.kind, terminalCommunicate)
}

func (r *turnRun) decideNoToolCalls(noContent bool, resultToolName string) noToolCallsDecision {
	dec := decideNoToolCalls(noContent, r.tracker, resultToolName)
	r.tracker = dec.Tracker
	return dec
}

func (r *turnRun) acceptToolCalls(calls []llm.ToolCallData) {
	r.calls = calls
}

func (s *Session) processRoundResponse(ctx context.Context, run *turnRun) (out string, returnNow, continueRound, retrySameRound bool, retErr error) {
	// The round settled, so its staged attention is now covered. A round
	// that failed — or was retried after compaction folded the steering
	// turn away — never reaches here, so coverage always means
	// "presented in a settled call of this turn".
	s.promoteStagedAttentionCoverage(run.req)

	if abortErr := s.abortResponseProcessing(ctx); abortErr != nil {
		return "", true, false, false, abortErr
	}

	if run.kept == nil {
		// Accumulate usage and record exact input token count for pressure calculation.
		s.recordResponseUsage(run.resp, run.req, run.usedProfile)

		// Best-effort nudge: when pressure crosses WarnThreshold, steer the agent to
		// self-compact at its next clean seam. recordResponseUsage above just refreshed
		// lastInputTokens, so pressure reflects the round that completed. The latch keeps
		// this one-shot until the next compaction; the nudge is queued as steering and
		// reaches the model before the next round's model call.
		s.maybeNudgeSelfCompact(len(run.sys))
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

	cls := run.classifyResponse()
	if cls.ResetCommunicatePreviews {
		s.resetCommunicatePreviews(run.communicatePreviewCalls)
	}
	txt := cls.Text
	calls := cls.Calls
	noContent := cls.NoContent
	skipHistory := cls.SkipHistory

	roundCtx := run.enterRoundContext(ctx)
	var bareReply, bareQuiet bool
	bareTextStop := run.isBareTextStop(cls, s.communicated())
	if bareTextStop {
		inputs := bareReplyInputs{ReportsToParent: s.reportsToParent()}
		if inputs.ReportsToParent {
			inputs.DrainableWork, inputs.WorkErr = s.subagentHasDrainableWork()
			inputs.UsesDefaultEnvelope = s.usesDefaultCommunicateOutputEnvelope()
			if run.kind == EntryDelegateAttention {
				inputs.QuietYieldAllowed = s.canQuietlyYield(roundCtx) == nil
			}
		} else if run.kind == EntryUserInput {
			inputs.UsesDefaultEnvelope = s.usesDefaultCommunicateOutputEnvelope()
			inputs.AwaitingAnswer = s.AwaitingAnswer()
		} else {
			inputs.TerminalCommunicate = s.hasAcceptedTerminalCommunicate()
		}
		decision := run.decideBareReply(bareTextStop, inputs)
		bareReply, bareQuiet = decision.Reply, decision.Quiet
	}
	var bareStop hooks.StopResult
	hasQuietCall := false
	if !bareQuiet && strings.TrimSpace(txt) != "" {
		hasQuietCall = s.hasQuietCommunicateCall(calls)
	}
	quietCompanion := run.hasQuietCompanion(bareQuiet, hasQuietCall)
	if quietCompanion {
		roundCtx = context.WithValue(roundCtx, communicateCompanionKey{}, &communicateCompanion{text: quietCompanionText(run.resp.Message.Content)})
	}
	run.setRoundContext(roundCtx)
	if bareReply && run.kept != nil {
		bareStop = run.kept.hook
	} else if bareReply {
		bareStop = s.runReplyStopHook(ctx, run.lastText)
		if bareStop.Stopped {
			// The provider's stored response holds only the vetoed draft; clear
			// its continuation anchor so the next request replays full history.
			run.resp.ID = ""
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
	if abortErr := errors.Join(s.emitAssistantResponse(ctx, run.resp, run.modelResp, txt, skipHistory, run.attempt, acceptedBareReply && stopErr == nil, bareQuiet, quietCompanion), stopErr); abortErr != nil {
		if refused, ok := errors.AsType[refusedEntryError](abortErr); ok && refused.entry.Kind == schema.TurnAssistant {
			// Its text left every screen with the turn, so it is sent again.
			run.modelResp.StreamedAssistant, run.modelResp.CommunicatePreviewCallIDs = false, nil
			abortErr = refusedEntryError{error: abortErr, reply: &refusedReply{
				entry: refused.entry, response: run.modelResp, request: run.req, attempt: run.attempt,
				profile: run.profile, usedProfile: run.usedProfile, systemPrompt: run.sys, hook: bareStop,
			}}
		}
		return "", true, false, false, abortErr
	}
	if cls.GoogleTerminalSettlement {
		settlementErr := &googleInteractionSettlementError{
			InteractionID: run.resp.ID,
			Status:        run.resp.Finish.Raw,
		}
		errData := errorDataFromError(settlementErr)
		errData.Cause = &events.ErrorCause{
			Kind:     "provider",
			Provider: run.usedProfile.ID(),
			Model:    run.usedProfile.Model(),
		}
		s.emitTurnFailure(errData)
		s.finishProcessingAtFailureBoundary(ctx)
		return "", true, false, false, settlementErr
	}
	// pause_turn: model needs another turn (e.g. server-side web search still running).
	if cls.PauseTurn {
		outcome := run.notePauseTurn(s.since(run.roundStart))
		s.emit(outcome.Timings)
		if outcome.Exhausted != nil {
			s.emitBudgetExhaustionFailure(outcome.Exhausted)
			return outcome.Text, true, false, false, outcome.Exhausted
		}
		return "", false, true, true, nil
	}
	run.noteNonPauseResponse()

	// Reverse-map provider-specific tool names to canonical names for registry lookup.
	for i := range calls {
		calls[i].Name = s.canonicalToolName(calls[i].Name)
	}

	if len(calls) == 0 && !skipHistory {
		s.maybeSteerCompact(len(run.sys), compactSteerOptions{allowEarly: true})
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
		if run.observerYields(yieldToObserverCallback, sessionLifecycleFault(ctx, "yield_observer") != nil) {
			// A scheduling cut: the worker was still doing tools.
			s.noteGoalBoundary(moreWork)
			s.finishProcessingAtFailureBoundary(ctx)
			return "", true, false, false, nil //nolint:nilerr // an observer yield is a scheduling cut, not an error
		}
		if run.notificationsInterpose(s.peekNotifications()) {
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
		route := run.routeNoCalls(s.hasAcceptedTerminalCommunicate())
		if route == finishIdle {
			s.noteGoalBoundary(wouldStop)
			s.finishProcessingAtBoundary(ctx, SessionIdle)
			return "", true, false, false, nil
		}
		retry, ferr := s.handleNoToolCalls(noContent, run)
		if !retry {
			return "", true, false, false, ferr
		}
		// Don't count empty/bare-text retries as tool rounds.
		s.emit(run.finishRoundTimings(s.since(run.roundStart), false))
		return "", false, true, true, nil
	}
	run.acceptToolCalls(calls)
	return "", false, false, false, nil
}

func (s *Session) finalizeInputRounds(ctx context.Context, run *turnRun) (out string, progressed bool, err error) {
	_, goalLive := s.getOrCreateGoalStore().EvaluationSnapshot()
	outcome := run.finishRounds(goalLive)
	if outcome.GoalBoundary {
		s.noteGoalBoundary(moreWork)
	}
	if outcome.NoticeTurnLimit {
		s.recordNotice(schema.NoticeInfo{Kind: schema.NoticeTurnLimit, TurnLimit: &schema.TurnLimitNotice{MaxToolRoundsPerInput: outcome.MaxToolRounds}})
		s.emit(events.TurnLimitData{MaxToolRoundsPerInput: outcome.MaxToolRounds})
	}
	s.finishProcessingAtFailureBoundary(ctx)
	return outcome.Text, outcome.Progressed, outcome.Err
}
