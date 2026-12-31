package agent

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/model"
	"primeradiant.com/evener/llm"
)

type sessionStreamAccumulator interface {
	Process(llm.StreamEvent)
	Response() *llm.Response
	PartialResponse() *llm.Response
}

var newSessionStreamAccumulator = func() sessionStreamAccumulator {
	return llm.NewStreamAccumulator()
}

// sessionCallModelAfterConsumeHook is a test-only seam for the ownership
// boundary between stream consumption and retry bookkeeping.
var sessionCallModelAfterConsumeHook func()

type sessionModelResponse struct {
	conversation              *conversation.Request
	Response                  llm.Response
	StreamedAssistant         bool
	CommunicatePreviewCallIDs []string
	// recorded is whether the transcript and the history hold the response.
	recorded bool
}

func sortedPreviewCallIDs(calls map[string]struct{}) []string {
	ids := make([]string, 0, len(calls))
	for id := range calls {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func (s *Session) resetCommunicatePreviews(calls map[string]struct{}) {
	for callID := range calls {
		s.emit(events.CommunicatePreviewResetData{CallID: callID})
		delete(calls, callID)
	}
}

// attemptObservation carries one consumeModelStream attempt's phase/stats back
// to callModel's retry closure, feeding llm.RetryStream's early-stop rules.
// Populated on every return path, including errors, so a mid-stream failure
// is classified from what the stream actually did.
type attemptObservation struct {
	// Partial is the accumulator's best-effort snapshot at the point of
	// return — nil only when nothing was accumulated.
	Partial *llm.Response
	// Phase classifies the failure per llm.AttemptPhase; meaningful only when
	// the attempt returned a non-nil error.
	Phase llm.AttemptPhase
	// ContentWindow is first-content-event to last-content-event, zero if no
	// content event was ever seen. Content events are text deltas, reasoning
	// deltas, and tool-call argument bytes (delta OR end — some adapters,
	// e.g. google, emit a tool call's complete arguments on end alone, with
	// no preceding delta) — not wall-clock attempt duration, since SSE
	// keep-alive comments reset the read timer and let a stalled attempt run
	// minutes with zero output.
	ContentWindow time.Duration
	// SalvagedBytes counts text + tool-arg bytes only; reasoning is never
	// salvaged even though it moves ContentWindow.
	SalvagedBytes int
}

// modelRetryFailFastAfter is the fail-fast budget callModel gives
// llm.RetryStream: the number of consecutive consume-phase failures that ends
// a retry group early (llm/stream_retry.go's streak rule). Named here because
// the retry chip's denominator drops to it as soon as such a failure lands, so
// the two readers must not drift.
const modelRetryFailFastAfter = 4

// emitModelRetry builds the RetryPolicy.OnRetry hook that reports each retry of
// req on the session event bus. Attempt counts retries (the first retry is 1);
// MaxAttempts is the full budget including the initial try, so a consumer can
// render "attempt 9 of 11" without knowing the policy. A wall-budgeted rate
// limit has no attempt denominator, so both denominator fields are zero.
//
// group is the retry group the in-flight callModel invocation is building —
// not yet appended to the round recorder's Groups slice, so reading it here
// needs no lock: emitModelRetry runs synchronously on the turn goroutine
// (RetryStream's own loop, no goroutines spawned), the same goroutine that
// owns group until callModel returns it to its caller. It drives two honesty
// fields: AttemptCap, the policy's full budget until a consume-phase failure
// (PhaseConsume or PhaseSilentStall — both count toward the streak rule) has
// landed in the group, then the early-stop bound, so the chip never promises
// retries the streak rule won't spend; and GroupElapsedMS, wall-clock time
// since this call to emitModelRetry (made once per retry group), so a client
// can render how long the current model call has been running.
//
// It also surfaces jobPhaseModelRetrying into the parent's job activity
// (Component 3's delegate scope): without this, a delegate child grinding
// through a retry storm reads to the parent as the same opaque
// jobPhaseAwaitingModel it showed before the first attempt ever ran.
func (s *Session) emitModelRetry(policy llm.RetryPolicy, req llm.Request, group *model.Group) func(error, int, time.Duration) {
	groupStart := time.Now()
	return func(err error, attempt int, delay time.Duration) {
		s.noteParentJobActivity(jobPhaseModelRetrying)
		maxAttempts := max(policy.MaxRetries, 0) + 1
		attemptCap := maxAttempts
		if group != nil && group.HasConsumePhaseFailure() {
			attemptCap = modelRetryFailFastAfter
		}
		if policy.WallBudgetedRateLimit(err) {
			maxAttempts, attemptCap = 0, 0
		}
		data := events.ModelRetryData{
			Attempt:        attempt,
			MaxAttempts:    maxAttempts,
			DelayMS:        delay.Milliseconds(),
			ErrorClass:     llm.Kind(err).String(),
			Model:          req.Model,
			GroupElapsedMS: time.Since(groupStart).Milliseconds(),
			AttemptCap:     attemptCap,
		}
		if err != nil {
			data.Message = err.Error()
		}
		if le, ok := errors.AsType[llm.Error](err); ok {
			data.StatusCode = le.StatusCode()
		}
		s.emit(data)
	}
}

// callModel runs one retry group against req's model and records what every
// attempt did into group, which the caller owns (one group per invocation).
// route is the one the round priced when it was prepared, so each attempt's
// final admission bills that measurement instead of re-marshalling the tool
// list the route emits.
func (s *Session) callModel(ctx context.Context, policy llm.RetryPolicy, route model.Route, req llm.Request, group *model.Group) (sessionModelResponse, error) {
	groupStart := s.sclock().Now()
	defer func() { group.Elapsed = s.sclock().Now().Sub(groupStart) }()
	previewCalls := map[string]struct{}{}
	rememberPreviewCalls := func(ids []string) {
		for _, id := range ids {
			if id != "" {
				previewCalls[id] = struct{}{}
			}
		}
	}
	withPreviewCalls := func(resp sessionModelResponse) sessionModelResponse {
		resp.CommunicatePreviewCallIDs = sortedPreviewCallIDs(previewCalls)
		return resp
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			s.resetCommunicatePreviews(previewCalls)
			panic(recovered)
		}
	}()
	group.Model = req.Model
	group.Provider = req.Provider
	// Announce every retry before its backoff sleep. Both paths below share this
	// policy, so a rejection at stream open and a mid-stream truncation report
	// alike. Without it the whole retry chain is silent on the event bus: a
	// rejection streams nothing, so the assistant-text reset (which needs partial
	// output) never fires and a long rate limit is indistinguishable from a hang.
	policy.OnRetry = s.emitModelRetry(policy, req, group)
	// Admission runs here so typed local errors reach the session's warning and
	// bounded-recovery paths before provider attempt handling. llm.Client repeats
	// the check immediately before dispatch by design, protecting both paths from
	// middleware that mutates an already admitted request.
	// Retry the whole open+consume cycle: a retryable failure can surface
	// at stream open (connect/4xx-5xx) OR mid-stream (truncation, after the
	// HTTP response already returned 200). Wrapping only the open — as the
	// old llm.Retry did here — left mid-stream truncations unretried, so a
	// single transient cutoff failed the entire turn.
	var result sessionModelResponse
	streamUnavailableForProfile := false
	err := llm.RetryStream(ctx, llm.RetryStreamOptions{
		Policy:            policy,
		Sleep:             s.cfg.LLMSleep,
		RetryAfterPartial: true,
		// Before retrying an attempt that already streamed partial output,
		// discard it so the retry's output replaces rather than appends.
		OnReset: func() {
			s.emit(events.AssistantTextResetData{})
			s.resetCommunicatePreviews(previewCalls)
		},
		// FailFastAfter enables both llm.RetryStream early-stop rules: the
		// streak rule (modelRetryFailFastAfter consecutive consume-phase
		// failures) and the cap rule (2 consecutive long streams cut
		// mid-flight). Disabled (0) in RetryStream's non-agent callers,
		// which see no behavior change.
		FailFastAfter: modelRetryFailFastAfter,
	}, func(ctx context.Context) (llm.AttemptReport, error) {
		attemptStart := time.Now()
		dispatchReq, _, budgetErr := route.Admit(req)
		if budgetErr != nil {
			group.Observe(model.Attempt{Phase: llm.PhaseOpen, Err: budgetErr, Duration: time.Since(attemptStart)}, nil)
			return llm.AttemptReport{Phase: llm.PhaseOpen}, budgetErr
		}
		// Final skill-delivery admission: revalidate the exact outgoing
		// shape against pending obligations and commit before dispatch. A
		// missing protected body fails visibly here — never a truncated
		// delivery and never another compact/reload cycle.
		if deliveryErr := s.finalizeSkillDelivery(ctx, dispatchReq); deliveryErr != nil {
			group.Observe(model.Attempt{Phase: llm.PhaseOpen, Err: deliveryErr, Duration: time.Since(attemptStart)}, nil)
			return llm.AttemptReport{Phase: llm.PhaseOpen}, deliveryErr
		}
		frozen := s.freezeConversationRequest()
		st, err := s.client.Stream(ctx, dispatchReq)
		if streamUnavailable(err) || (err == nil && st == nil) {
			// Nothing was attempted against the provider: the call falls
			// through to the non-streaming path below, so no attempt is
			// recorded for it.
			streamUnavailableForProfile = true
			return llm.AttemptReport{}, nil
		}
		if err != nil {
			// Rejected before or at stream open — open-phase by definition;
			// consumeModelStream never runs, so it cannot classify this one.
			group.Observe(model.Attempt{Phase: llm.PhaseOpen, Err: err, Duration: time.Since(attemptStart)}, nil)
			return llm.AttemptReport{Phase: llm.PhaseOpen}, err
		}
		var obs attemptObservation
		var consumeErr error
		result, obs, consumeErr = s.consumeModelStream(ctx, req, st)
		result.conversation = frozen
		rememberPreviewCalls(result.CommunicatePreviewCallIDs)
		if sessionCallModelAfterConsumeHook != nil {
			sessionCallModelAfterConsumeHook()
		}
		// Recorded inside the closure, so the group keeps this attempt's
		// partial before OnReset discards it ahead of the next one.
		group.Observe(model.Attempt{
			Phase:         obs.Phase,
			Err:           consumeErr,
			Duration:      time.Since(attemptStart),
			ContentWindow: obs.ContentWindow,
			SalvagedBytes: obs.SalvagedBytes,
		}, obs.Partial)
		return llm.AttemptReport{
			// obs.Partial != nil is the accumulator's "something was
			// delivered to the caller" signal — text, communicate
			// preview, tool-call args, or reasoning — and unlike
			// sessionModelResponse.StreamedAssistant it survives the
			// error path (StreamedAssistant stays zeroed on every error
			// return, kata-pinned in the msfz fuzz test).
			PartialOutput: obs.Partial != nil,
			Phase:         obs.Phase,
			ContentWindow: obs.ContentWindow,
			SalvagedBytes: obs.SalvagedBytes,
		}, consumeErr
	})
	if !streamUnavailableForProfile {
		return withPreviewCalls(result), err
	}
	// Streaming unsupported by this provider/runtime — fall through to the
	// non-streaming Complete path.

	var frozen *conversation.Request
	resp, err := llm.Retry(ctx, policy, s.cfg.LLMSleep, nil, func() (llm.Response, error) {
		dispatchReq, _, budgetErr := route.Admit(req)
		if budgetErr != nil {
			return llm.Response{}, budgetErr
		}
		// Same final-admission seam as the streaming path.
		if deliveryErr := s.finalizeSkillDelivery(ctx, dispatchReq); deliveryErr != nil {
			return llm.Response{}, deliveryErr
		}
		frozen = s.freezeConversationRequest()
		resp, compErr := s.client.Complete(ctx, dispatchReq)
		return resp, compErr
	})
	if err != nil {
		return sessionModelResponse{}, err
	}
	return sessionModelResponse{Response: resp, conversation: frozen}, nil
}

func isTurnCancellation(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return true
	}
	if model.IsAbortError(err) {
		return true
	}
	// A typed llm error that merely wraps a context sentinel (e.g. a
	// RequestTimeoutError from an adapter-level timeout while this turn's ctx is
	// still alive) is a retryable failure, not the turn being interrupted —
	// only a bare context sentinel counts as a cancellation here.
	if _, ok := errors.AsType[llm.Error](err); ok {
		return false
	}
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func streamUnavailable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errStreamUnavailable) {
		return true
	}
	return errors.Is(err, llm.ErrStreamUnsupported)
}

// consumeModelStream drains one model stream. It returns the assembled
// response, an attemptObservation classifying the attempt's phase/stats (on
// every return path, including errors), and the terminal error if any.
func (s *Session) consumeModelStream(ctx context.Context, req llm.Request, st llm.Stream) (sessionModelResponse, attemptObservation, error) {
	defer st.Close() //nolint:errcheck

	attemptStart := time.Now()
	acc := newSessionStreamAccumulator()
	calls := map[string]*model.StreamToolCall{}
	var communicatePreviewOrder []string
	streamedAssistant := false
	assistantStarted := false
	finished := false
	previewCallIDs := func() []string {
		return append([]string(nil), communicatePreviewOrder...)
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			for _, callID := range previewCallIDs() {
				s.emit(events.CommunicatePreviewResetData{CallID: callID})
			}
			panic(recovered)
		}
	}()

	// firstContent/lastContent bound the content-event window — text, tool-arg
	// (delta or end), and reasoning content only, never wall-clock attempt
	// duration (spec: SSE keep-alives reset the read timer, so a stalled
	// attempt can run minutes with zero output; content-event span is what
	// actually discriminates a cap-shaped cutoff from a stall).
	var firstContent, lastContent time.Time
	contentSeen := false
	contentClock := s.cfg.testOnly.contentWindowClock
	if contentClock == nil {
		contentClock = time.Now
	}
	noteContent := func() {
		now := contentClock()
		if !contentSeen {
			firstContent = now
			contentSeen = true
		}
		lastContent = now
	}

	// observe builds this attempt's observation as of the current accumulator
	// state. Phase is only classified when err is non-nil — RetryStream never
	// inspects it on success.
	observe := func(err error) attemptObservation {
		partial := acc.PartialResponse()
		obs := attemptObservation{
			Partial:       partial,
			SalvagedBytes: model.SalvagedContentBytes(partial),
		}
		if contentSeen {
			obs.ContentWindow = lastContent.Sub(firstContent)
		}
		if err == nil {
			return obs
		}
		switch {
		case contentSeen:
			obs.Phase = llm.PhaseConsume
		case errors.Is(err, llm.ErrSSEReadTimeout) || errors.Is(err, llm.ErrResponseIdleTimeout) || time.Since(attemptStart) >= 30*time.Second:
			obs.Phase = llm.PhaseSilentStall
		default:
			obs.Phase = llm.PhaseFastReject
		}
		return obs
	}

	abortOverToolCallLimit := func() (sessionModelResponse, attemptObservation, error) {
		err := &model.ResponseToolCallLimitError{
			Cause: llm.NewPermanentStreamError(req.Provider, "assistant response exceeded "+strconv.Itoa(model.MaxToolCallsPerResponse)+" tool calls", nil),
		}
		return sessionModelResponse{CommunicatePreviewCallIDs: previewCallIDs()}, observe(err), err
	}

	emitAssistantStart := func() {
		if assistantStarted {
			return
		}
		s.emit(events.AssistantTextStartData{Model: req.Model})
		assistantStarted = true
		streamedAssistant = true
	}
	emitAssistantDelta := func(delta string) {
		if delta == "" {
			return
		}
		emitAssistantStart()
		s.emit(events.AssistantTextDeltaData{Delta: delta})
	}
	emitReasoningDelta := func(delta string) {
		if delta == "" {
			return
		}
		s.emit(events.ReasoningSummaryDeltaData{Delta: delta})
	}
	emitCommunicatePreview := func(callID string, update model.PreviewUpdate) {
		if update.QuietReset {
			s.emit(events.CommunicatePreviewResetData{CallID: callID, Quiet: true})
			communicatePreviewOrder = slices.DeleteFunc(communicatePreviewOrder, func(id string) bool {
				return id == callID
			})
			return
		}
		if update.Start {
			s.emit(events.CommunicatePreviewStartData{CallID: callID, Authorship: s.roundTranscriptAuthorship()})
			communicatePreviewOrder = append(communicatePreviewOrder, callID)
		}
		if update.Delta != "" {
			s.emit(events.CommunicatePreviewDeltaData{CallID: callID, Delta: update.Delta})
		}
	}

	for ev := range st.Events() {
		acc.Process(ev)
		switch ev.Type {
		case llm.StreamEventTextStart:
			s.noteParentJobActivity(jobPhaseModelStreaming)
			emitAssistantStart()
		case llm.StreamEventTextDelta:
			s.noteParentJobActivity(jobPhaseModelStreaming)
			if ev.Delta != "" {
				noteContent()
			}
			emitAssistantDelta(ev.Delta)
		case llm.StreamEventReasoningDelta:
			s.noteParentJobActivity(jobPhaseModelStreaming)
			if ev.ReasoningDelta != "" {
				noteContent()
			}
			emitReasoningDelta(ev.ReasoningDelta)
		case llm.StreamEventToolCallStart, llm.StreamEventToolCallDelta, llm.StreamEventToolCallEnd:
			s.noteParentJobActivity(jobPhaseModelStreaming)
			if ev.ToolCall == nil || ev.ToolCall.ID == "" {
				break
			}
			// Count each ID at its first event, even if the provider skips start.
			id := ev.ToolCall.ID
			call := calls[id]
			if call == nil {
				if len(calls) >= model.MaxToolCallsPerResponse {
					return abortOverToolCallLimit()
				}
				call = &model.StreamToolCall{}
				calls[id] = call
			}
			if ev.Type == llm.StreamEventToolCallStart || ev.ToolCall.Name != "" {
				call.Name = s.canonicalToolName(ev.ToolCall.Name)
			}
			if ev.Type == llm.StreamEventToolCallStart {
				break
			}
			final := ev.Type == llm.StreamEventToolCallEnd
			if len(ev.ToolCall.Arguments) > 0 {
				call.AddArguments(ev.ToolCall.Arguments, final)
				noteContent()
			}
			if call.Name == s.resultToolName() {
				emitCommunicatePreview(id, call.Preview(final))
			}
		case llm.StreamEventFinish:
			finished = true
		case llm.StreamEventError:
			if ev.Err != nil {
				return sessionModelResponse{CommunicatePreviewCallIDs: previewCallIDs()}, observe(ev.Err), ev.Err
			}
			err := llm.NewStreamError(req.Provider, "stream error", nil)
			return sessionModelResponse{CommunicatePreviewCallIDs: previewCallIDs()}, observe(err), err
		}
	}

	if !finished {
		if err := ctx.Err(); err != nil {
			return sessionModelResponse{CommunicatePreviewCallIDs: previewCallIDs()}, observe(err), err
		}
		err := llm.NewStreamError(req.Provider, "stream ended without finish event", nil)
		return sessionModelResponse{CommunicatePreviewCallIDs: previewCallIDs()}, observe(err), err
	}
	resp := acc.Response()
	if resp == nil {
		err := llm.NewStreamError(req.Provider, "stream ended without response", nil)
		return sessionModelResponse{CommunicatePreviewCallIDs: previewCallIDs()}, observe(err), err
	}
	if resp.Provider == "" {
		resp.Provider = req.Provider
	}
	if resp.Model == "" {
		resp.Model = req.Model
	}
	return sessionModelResponse{Response: *resp, StreamedAssistant: streamedAssistant, CommunicatePreviewCallIDs: previewCallIDs()}, observe(nil), nil
}
