package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/model"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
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
		var obs model.AttemptObservation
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
// response, a model.AttemptObservation classifying the attempt's phase/stats
// (on every return path, including errors), and the terminal error if any.
func (s *Session) consumeModelStream(ctx context.Context, req llm.Request, st llm.Stream) (sessionModelResponse, model.AttemptObservation, error) {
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

	// Content events move the attempt's content-clock window — text, tool-arg
	// (delta or end), and reasoning only; the observation owner measures the
	// window and classifies the failure phase without reading wall-clock
	// attempt duration as content time.
	var attempt model.AttemptObserver
	contentClock := s.cfg.testOnly.contentWindowClock
	if contentClock == nil {
		contentClock = time.Now
	}
	noteContent := func() {
		attempt.NoteContent(contentClock())
	}

	// observe snapshots the accumulator's partial before building the attempt's
	// observation. Phase is only classified when err is non-nil — RetryStream
	// never inspects it on success.
	observe := func(err error) model.AttemptObservation {
		return attempt.Observe(acc.PartialResponse(), err, attemptStart)
	}

	abortOverToolCallLimit := func() (sessionModelResponse, model.AttemptObservation, error) {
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

// A served session fails closed when its transcript can no longer record what
// it announces: the transcript could not be created, its writer is poisoned,
// or a COMMUNICATE entry (a message already on its way to the user), a
// completion entry (a turn's terminal status) or an entry a client message's
// turn cannot go on without was not recorded. Failing closed interrupts the
// running execution, refuses every later input, and shows one diagnostic, so
// history is never missing a message a client was shown and nothing
// accumulates in memory that restart would lose. Any other append that is not
// recorded leaves the session running, with the write's warning. That
// includes a presentational notice: its live event is shown as an ephemeral
// notice, as it always was, and only COMMUNICATE is announced as history
// before it is recorded.
//
// The session itself ends the stop (retryDisk): it retries its files with
// backoff for as long as it is open, and admits input again once the
// client-mutation store is saved and the transcript takes entries and holds
// what the stopped turn owes it, so every later entry still follows that. A
// stopped session runs nothing, so it never reports itself busy. Accepted input
// waits in the client-mutation store meanwhile and is woken then.
//
// A client message's turn that the stop cut short (endTurnCutByDisk) is among
// that input: its message stays owed, and the claim that runs a turn a crash cut
// short runs it again, after reconcileCutTurn has read back what the transcript
// holds of it. A turn that had ended keeps the end it had.
//
// It applies to served sessions only (those a daemon consumes events from),
// decided at the moment of failure: an unserved session keeps
// warn-and-continue.

// ErrTranscriptFailedClosed marks the refusal of a session that failed closed:
// every input after the failure is refused with it.
var ErrTranscriptFailedClosed = errors.New("session stopped: its transcript cannot record what it shows")

// failClosedCause is the Cause.Kind of the one diagnostic a session that
// failed closed emits, so a consumer can tell it from other errors.
const failClosedCause = "transcript_failed_closed"

// failClosedState's stop is lock-free so any path can read or set it,
// including claim decisions made under the client-mutation store's lock.
type failClosedState struct {
	// stop is the stop in force; nil while the session admits input.
	stop atomic.Pointer[failClosedStop]
	// cancelExecution cancels the running execution's context; nil while none
	// runs.
	cancelExecution atomic.Pointer[context.CancelFunc]
	// owedCompletion is the completion entry the stopped turn could not
	// record. attentionMu guards it.
	owedCompletion *schema.Turn
	// cutTurn is the turn the latest stop cut short; nil before the first.
	cutTurn atomic.Pointer[cutTurn]
}

// cutTurn is a client message's turn that a stop cut short.
type cutTurn struct {
	// name is what the client-mutation store calls the turn.
	name string
	// reopened is whether the transcript holds the marker that the turn's next
	// run begins with.
	reopened atomic.Bool
	// reply is the model's reply the transcript refused, which the turn goes on
	// from; nil when it refused none, once the turn goes on, and once a Stop ends
	// it.
	reply atomic.Pointer[refusedReply]
}

// refusedReply is a reply of the model that the transcript refused, with what
// its round goes on with.
type refusedReply struct {
	entry                schema.Turn
	response             sessionModelResponse
	request              llm.Request
	attempt              ModelAttemptMetadata
	profile, usedProfile *provider.Profile
	systemPrompt         string
	hook                 hooks.StopResult
}

// refusedEntryError is the error of an append that recorded nothing because the
// transcript refused entry, or one that entry follows.
type refusedEntryError struct {
	error
	entry schema.Turn
	// reply is the model's reply that entry holds, once its round has added what
	// it goes on with.
	reply *refusedReply
}

func (e refusedEntryError) Unwrap() error { return e.error }

// failClosedStop is one stop of the session, from the failure that caused it
// until its transcript records again.
type failClosedStop struct {
	// refusal is what every input gets while the stop is in force.
	refusal error
	// announced is set once the stop's diagnostic is emitted.
	announced atomic.Bool
	// goalDue is whether the goal goes on when the stop ends: the turn it met had
	// completed, or the stop cut short a turn that no message pays for.
	goalDue atomic.Bool
	// cut is whether the stop cut short failClosedState.cutTurn.
	cut atomic.Bool
}

// failClosed stops a served session for cause: the running execution is
// cancelled and every later input is refused until retryDisk ends the stop. The
// diagnostic is emitted by announceFailClosed at the next point that holds no
// session lock. The first cause of a stop wins; an unserved session is left
// running. It returns the refusal in force, nil for an unserved session.
func (s *Session) failClosed(cause error) error {
	if refusal := s.failedClosedRefusal(); refusal != nil {
		return refusal
	}
	if !s.servedByDaemon() {
		return nil
	}
	stop := &failClosedStop{refusal: fmt.Errorf("%w: %w", ErrTranscriptFailedClosed, cause)}
	if s.failedClosed.stop.CompareAndSwap(nil, stop) {
		if cancel := s.failedClosed.cancelExecution.Load(); cancel != nil {
			(*cancel)()
		}
		s.waitForDisk()
	}
	return stop.refusal
}

// repairStoppedTranscript makes the transcript take entries again, records what
// the stopped turn owes it, settles what became of that turn, and only then ends
// the stop. It reports whether the goal goes on now.
func (s *Session) repairStoppedTranscript() (goalDue bool, err error) {
	stop := s.failedClosed.stop.Load()
	if err := s.createMissingTranscript(); err != nil {
		return false, err
	}
	if err := s.recordStopDebts(stop); err != nil {
		return false, err
	}
	goalDue = stop.goalDue.Load()
	if stop.cut.Load() {
		if goalDue, err = s.reconcileCutTurn(s.failedClosed.cutTurn.Load()); err != nil {
			return false, err
		}
	}
	s.closeAbandonedExecutions(func(closeErr error) { err = errors.Join(err, closeErr) })
	if err == nil {
		err = s.attachedTranscript().EstablishDurability()
	}
	if err != nil {
		return false, err
	}
	s.failedClosed.stop.Store(nil)
	return goalDue, nil
}

// recordStopDebts makes the transcript take entries again and records what stop
// kept from it.
func (s *Session) recordStopDebts(stop *failClosedStop) (err error) {
	s.attentionMu.Lock()
	defer s.attentionMu.Unlock()
	writer := s.attachedTranscript()
	if writer.Poisoned() {
		if _, _, err = s.reopenAttentionTranscriptDurably(writer, s.TranscriptPath(), s.id); err != nil {
			return err
		}
	}
	if owed := s.failedClosed.owedCompletion; owed != nil && owed.Completion.Status == schema.TurnCompleted {
		stop.goalDue.Store(true)
	}
	if err := s.recordOwedResultsLocked(); err != nil {
		return err
	}
	return s.recordOwedCompletionLocked()
}

// endTurnCutByDisk ends a turn that only the disk cut short, err being what it
// ended with, and reports whether it did. message is the client message the turn
// ran for, zero when none did. That message stays owed and its turn gets no
// completion, as if the process had died: the stop in force refuses every claim
// until reconcileCutTurn has read back what the turn recorded, and then the
// message's claim runs it again. A turn no message pays for ends interrupted,
// and the goal goes on after it. A turn that a Stop, a used-up budget or the
// provider ended is over, whatever the disk refuses besides, and a message the
// transcript never took was not run: neither is this function's to end.
func (s *Session) endTurnCutByDisk(ctx context.Context, message queuedClientMutationIdentity, err error) bool {
	if err == nil || ctx.Err() != nil || isProviderTerminalError(err) {
		return false
	}
	if _, exhausted := budgetExhaustionFromError(err); exhausted {
		return false
	}
	owed := message.ClientMutationID != "" && !message.SteeringCarrier
	if owed && (!s.clientMutationUserTranscriptIncorporated(message.ClientMutationID, message.StableTurnID) ||
		stopEndsTurn(s.clientMutations.Committed(), message.StableTurnID)) {
		return false
	}
	goalStatus, _, _ := s.GoalStatus()
	refused, ok := errors.AsType[refusedEntryError](err)
	if ok && (owed || goalStatus == string(goal.StatusActive)) {
		_ = s.failClosed(fmt.Errorf("a turn's entry was not recorded: %w", refused))
	}
	stop := s.failedClosed.stop.Load()
	if stop == nil {
		return false
	}
	s.mu.Lock()
	s.turnInterrupted = true
	s.mu.Unlock()
	s.finishProcessingAtFailureBoundary(ctx)
	s.announceFailClosed()
	if owed {
		cut := &cutTurn{name: message.StableTurnID}
		cut.reply.Store(refused.reply)
		s.failedClosed.cutTurn.Store(cut)
		stop.cut.Store(true)
		s.announceExecutionEnd(s.takeExecution(), schema.TurnInterrupted)
	} else {
		stop.goalDue.Store(true)
		s.completeExecution(schema.TurnInterrupted)
	}
	s.endInputAtInterruption()
	return true
}

// reconcileCutTurn settles the turn a stop cut short from what the transcript
// holds of it, the way restore settles one a crash cut short: a turn whose final
// answer is recorded is finished, one a Stop ended meanwhile is closed, and any
// other stays open for the claim of its message, which runs it again. For that
// run the transcript takes the reopen marker and the reply it had refused now,
// so the stop does not end before the disk has room for them. It reports whether
// the turn is finished.
func (s *Session) reconcileCutTurn(cut *cutTurn) (finished bool, err error) {
	if !cut.reopened.Load() {
		_, entries, _, err := transcriptview.ReadTranscript(context.Background(), s.TranscriptPath(), s.stateDir)
		if err != nil {
			return false, err
		}
		s.repairOrphanedToolResults(context.Background(), "before accepting new input")
		s.closeCrashedExecutions(transcript.EntriesOf(entries).All(), func(closeErr error) { err = errors.Join(err, closeErr) })
		if err != nil {
			return false, err
		}
		s.mu.Lock()
		reopens := s.recordedExecutions[cut.name]
		s.mu.Unlock()
		if pending := s.turnsPendingWork()[cut.name]; !pending || !reopens {
			cut.reply.Store(nil)
			return !pending && !stopEndsTurn(s.clientMutations.Committed(), cut.name), nil
		}
		rec, err := s.recordInTurn(cut.name, schema.Turn{Kind: schema.TurnReopen})
		cut.reopened.Store(rec.Recorded)
		if err != nil {
			return false, err
		}
	}
	return false, s.recordRefusedReply(cut)
}

// recordRefusedReply records the reply the transcript refused, once.
func (s *Session) recordRefusedReply(cut *cutTurn) error {
	reply := cut.reply.Load()
	if reply == nil || reply.response.recorded {
		return nil
	}
	s.attentionMu.Lock()
	defer s.attentionMu.Unlock()
	err := s.appendTurnAfterTranscriptWriteLocked(
		reply.entry,
		func() error {
			_, err := s.recordTranscriptLocked(reply.entry, transcript.DoorSynced, transcript.PlaceInTurn(cut.name))
			return err
		},
		func() { s.adoptReplyLocked(reply.entry) },
	)
	reply.response.recorded = err == nil
	return err
}

// goOnFromReply lets the turn a stop cut short, running again, go on from the
// reply the transcript has taken since. Once the person has said more, or other
// work has followed the reply, it is a round the stop cut off: its calls never
// run, and the model is asked again.
func (s *Session) goOnFromReply(cut *cutTurn) {
	reply := cut.reply.Swap(nil)
	if reply == nil || !reply.response.recorded {
		return
	}
	superseded := s.hasRunnableUserSteering()
	s.mu.Lock()
	last := s.history[len(s.history)-1]
	if !superseded && last.Kind == schema.TurnAssistant && last.RoundID == reply.entry.RoundID {
		s.execution.reply = reply
		s.mu.Unlock()
		return
	}
	round := &recordedRound{assistant: reply.entry, unresolved: conversation.AssistantToolCalls(reply.entry.Message)}
	if before := s.cutOffRounds[cut.name]; before != nil {
		round.spent = before.spent
	}
	if len(round.unresolved) > 0 {
		round.spent++
	}
	if s.cutOffRounds == nil {
		s.cutOffRounds = map[string]*recordedRound{}
	}
	s.cutOffRounds[cut.name] = round
	s.mu.Unlock()
	s.repairOrphanedToolResults(context.Background(), "before accepting new input")
}

// goesOnFromReply reports whether the running turn has yet to go on from a reply.
func (s *Session) goesOnFromReply() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.execution.reply != nil
}

// takeReply is the reply the running turn goes on from instead of asking the
// model, once; nil when there is none.
func (s *Session) takeReply() *refusedReply {
	s.mu.Lock()
	defer s.mu.Unlock()
	reply := s.execution.reply
	s.execution.reply = nil
	return reply
}

// recordOwedCompletionLocked records the completion the stopped turn owes, if
// any, with the status and time that turn ended with. An error leaves it owed
// unless the entry is in the file and only its fsync is outstanding. The caller
// holds attentionMu.
func (s *Session) recordOwedCompletionLocked() error {
	owed := s.failedClosed.owedCompletion
	if owed == nil {
		return nil
	}
	rec, err := s.recordTranscriptLocked(*owed, transcript.DoorSynced, transcript.PlaceCompletion)
	if rec.Recorded || err == nil {
		s.failedClosed.owedCompletion = nil
	}
	return err
}

// settleGoalAfterStop starts the goal continuation the stop kept from starting.
// An input admitted since backs the goal itself.
func (s *Session) settleGoalAfterStop() {
	s.mu.Lock()
	inTurn := s.goal.InTurnLocked()
	s.mu.Unlock()
	if !inTurn {
		s.settleGoalOnIdle()
	}
}

// failClosedUnlessRecorded fails a served session closed when the write of an
// entry whose loss a client would see (a COMMUNICATE message, a turn's
// completion) failed, err being the write's error, and returns the refusal;
// nil when it was recorded, or when the session is not served. A write the
// placement declines without an error recorded nothing because there was
// nothing to record (a completion of an execution that recorded nothing). A
// closed writer is a session shutting down, not a writer failure, so it is
// exempted here too; a caller that must tell that case apart from a genuine
// failure (deliverCommunicate, which must never announce a message a closed
// writer silently dropped) checks Closed() itself before this runs. A missing
// writer is a genuine failure the caller reached without checking first: the
// ordinary path guards its call on attachedTranscript() != nil (a completion,
// which records nothing when there is no writer to record it), so this only
// fires for a caller that skipped that guard, such as deliverCommunicate,
// which has no such guard because its synced write must never be held.
func (s *Session) failClosedUnlessRecorded(rec transcript.Record, err error, what string) error {
	if rec.Recorded || err == nil {
		return nil
	}
	if writer := s.attachedTranscript(); writer != nil && writer.Closed() {
		return nil
	}
	return s.failClosed(fmt.Errorf("%s was not recorded: %w", what, err))
}

// failClosedOnMissingTranscript creates the transcript a served session could
// not create at launch, and fails the session closed when it still cannot. It is
// the writer-independent half of failClosedOnUnhealthyTranscript; the turn gate
// calls it before it samples the writer, then latches the poison half only when
// the poisoned writer it decided on is still attached.
func (s *Session) failClosedOnMissingTranscript() {
	if !s.servedByDaemon() || s.failedClosedRefusal() != nil {
		return
	}
	if err := s.createMissingTranscript(); err != nil {
		_ = s.failClosed(err)
	}
}

// failClosedOnUnhealthyTranscript fails a served session closed when its
// transcript could not be created or its writer is poisoned. Callers hold no
// session lock and no client-mutation store lock. The turn gate does not call
// this: it must revalidate a poison refusal against the attached writer before
// latching (see refuseOnCurrentUnhealthyTranscript).
func (s *Session) failClosedOnUnhealthyTranscript() {
	s.failClosedOnMissingTranscript()
	if s.attachedTranscript().Poisoned() {
		_ = s.failClosed(errTranscriptRefusesRecords())
	}
}

// durabilityRetryAttempts bounds the background retry of the durability
// barrier for a recorded-but-unsynced (*transcript.RetainedUnsyncedError)
// COMMUNICATE or completion entry, after the one attempt recordSynced already
// made inline. durabilityRetryDelay/durabilityRetryMaxDelay are the same
// shape of exponential backoff as shellFinalizeBackoff (agent/job_shell.go),
// scaled down: a durability barrier is a local fsync, not a store round trip.
const (
	durabilityRetryAttempts = 5
	durabilityRetryDelay    = 20 * time.Millisecond
	durabilityRetryMaxDelay = 200 * time.Millisecond
)

// durabilityRetryBackoff is attempt's backoff delay: durabilityRetryDelay,
// doubling each attempt, capped at durabilityRetryMaxDelay.
func durabilityRetryBackoff(attempt int) time.Duration {
	return backoff.Delay(attempt, durabilityRetryDelay, durabilityRetryMaxDelay)
}

// retainedUnsyncedError extracts a *transcript.RetainedUnsyncedError from a
// synced write's error, or nil when err is anything else (including nil).
func retainedUnsyncedError(err error) *transcript.RetainedUnsyncedError {
	retained, _ := errors.AsType[*transcript.RetainedUnsyncedError](err)
	return retained
}

// settleRetainedUnsynced chases durability for a COMMUNICATE or completion
// entry that recordSynced adopted with a *RetainedUnsyncedError: the entry is
// already in the file, already adopted into history, and (for COMMUNICATE)
// already announced. It retries the durability barrier with backoff in its
// own goroutine, so the caller returns immediately and the session keeps
// running while the retry is in flight -- no session lock is held across a
// sleep. If a retry establishes durability, the debt is settled silently. If
// the retry budget is exhausted, a served session fails closed (its terminal
// status or delivered message could not be made durable); an unserved session
// keeps running -- warn-and-continue, matching the ordinary write path -- since
// only a served session's fail-closed rule applies here.
//
// The retry does not start at all if the session is already closing: closing
// tears down the writer itself, and a session shutting down is not a
// durability failure (see failClosedUnlessRecorded's closed-writer exemption).
func (s *Session) settleRetainedUnsynced(retained *transcript.RetainedUnsyncedError, what string) {
	s.mu.Lock()
	if s.closingOrClosedLocked() {
		s.mu.Unlock()
		return
	}
	s.sendersWG.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.sendersWG.Done()
		s.retryDurabilityUntilSettledOrExhausted(retained, what)
	}()
}

// retryDurabilityUntilSettledOrExhausted is settleRetainedUnsynced's retry
// loop; split out so tests can call it synchronously.
func (s *Session) retryDurabilityUntilSettledOrExhausted(retained *transcript.RetainedUnsyncedError, what string) {
	lastErr := error(retained)
	for attempt := range durabilityRetryAttempts {
		s.sclock().Sleep(durabilityRetryBackoff(attempt))
		// Re-fetched every attempt, not captured once: attention recovery can
		// reopen the transcript on a new *Writer for the same file mid-retry,
		// closing the old handle. A stale handle would read Closed() true on
		// a session that never shut down and abandon the retry silently. An
		// EstablishDurability barrier on the reopened handle still settles
		// the earlier bytes -- fsync flushes the whole file, not only what
		// this handle itself wrote.
		writer := s.attachedTranscript()
		if writer == nil || writer.Closed() {
			return // the session is shutting down, not a genuine durability failure
		}
		err := writer.EstablishDurability()
		if err == nil {
			return // settled
		}
		lastErr = err
	}
	if writer := s.attachedTranscript(); writer == nil || writer.Closed() {
		return // the session shut down while the last attempt was in flight
	}
	if !s.servedByDaemon() {
		s.emit(events.WarningData{Message: fmt.Sprintf("%s could not be made durable after retrying: %v", what, lastErr)})
		return
	}
	if refusal := s.failClosed(fmt.Errorf("%s could not be made durable after retrying: %w", what, lastErr)); refusal != nil {
		s.announceFailClosed()
	}
}

// failedClosedRefusal is the refusal of a session that failed closed, or nil.
func (s *Session) failedClosedRefusal() error {
	if stop := s.failedClosed.stop.Load(); stop != nil {
		return stop.refusal
	}
	return nil
}

// announceFailClosed emits the one diagnostic of the stop in force.
// Callers hold no session lock: the event's notification hook takes them.
func (s *Session) announceFailClosed() {
	s.announceFailClosedOn(delivery.NoBound{})
}

// announceFailClosedOn is announceFailClosed for a caller that carries a close
// publication bound; delivery.NoBound is the ordinary path, unchanged.
//
// The bound is what a close-dispatched hook completion records under, and the
// diagnostic it may have just latched must not be the thing that spends the
// cascade: on the ordinary path a full authoritative buffer holds this send until
// the whole close budget is gone, leaving no time for worktree disposal. So a
// bounded send that cannot be delivered leaves the diagnostic PENDING -- the
// latch is not taken -- and a later announcement on a live bound still reports
// it. Taking the latch first and sending second is what loses the diagnostic;
// sending first and latching on delivery is what makes "announced" mean it.
func (s *Session) announceFailClosedOn(bound context.Context) {
	stop := s.failedClosed.stop.Load()
	if stop == nil || !stop.announced.CompareAndSwap(false, true) {
		return
	}
	data := events.ErrorData{
		Error: stop.refusal.Error(),
		Title: "Session stopped",
		Hint:  "Its transcript cannot record new history right now. The session continues by itself, with the messages sent meanwhile, once it can. A turn that was cut short goes on where it stopped: no need to send its message again.",
		Cause: &events.ErrorCause{Kind: failClosedCause},
	}
	if !delivery.SuppliedCallerBound(bound) {
		// The ordinary path, unchanged: emit owns the fan-out and any hook.
		s.emit(data)
		return
	}
	_, ev, delivered := s.sendEventContext(bound, data, s.activeCausalProvenance())
	if !delivered {
		// Pending, not announced: the latch goes back so a later call on a live
		// bound still reports it. Losing the diagnostic is the one outcome the
		// latch must not cause.
		stop.announced.Store(false)
		return
	}
	if s.jobManager != nil {
		s.jobManager.onSessionEventContext(bound, ev)
	}
}

// trackExecutionCancel lets failClosed interrupt the execution whose context
// cancel is; the returned func stops tracking it. The cleanup only clears
// the pointer it stored, by compare-and-swap: two executions can overlap
// (one finishing while a newer one starts), and an unconditional clear would
// let the finishing one erase the newer one's cancel, leaving failClosed
// with nothing to interrupt the run still in flight.
func (s *Session) trackExecutionCancel(cancel context.CancelFunc) func() {
	tracked := &cancel
	s.failedClosed.cancelExecution.Store(tracked)
	if s.failedClosedRefusal() != nil {
		cancel() // failed closed before this execution was tracked
	}
	return func() { s.failedClosed.cancelExecution.CompareAndSwap(tracked, nil) }
}

// A disk that refuses a write may take it later. The session keeps what the
// disk refused and tries again with backoff, for as long as it is open. One
// chain of retries (waitForDisk) serves every refusal: the stop of a session
// whose transcript cannot record what it shows (session_stream.go), a
// client-mutation generation only memory holds (mutateSettled), and accepted
// input whose claim or entry was refused.

// diskWait is a session's chain of retries of a disk that refused a write.
type diskWait struct {
	// mu guards the fields below and is a leaf: a refusal is found with any of
	// the session's other locks held.
	mu sync.Mutex
	// retry stays active from the arming of a retry until that retry has
	// returned, so no two run at once.
	retry backoff.Timer
	// refused is whether the disk refused something since the last retry began.
	// The next one is owed for it, whatever the last one found.
	refused bool
	// inputRefusals counts the claimed messages the transcript refused since it
	// last synced an entry.
	inputRefusals int
}

// waitForDisk notes a refusal, which the next retry answers. While a retry runs
// that is the one after it.
func (s *Session) waitForDisk() {
	s.disk.mu.Lock()
	defer s.disk.mu.Unlock()
	s.disk.refused = true
	s.armDiskRetryLocked()
}

// armDiskRetryLocked arms the next retry if one is owed and none is armed or
// runs. The delay doubles from retry to retry until the transcript syncs an
// entry. The caller holds disk.mu.
func (s *Session) armDiskRetryLocked() {
	if !s.disk.refused || s.disk.retry.Active() {
		return
	}
	delay, generation := s.disk.retry.Arm()
	s.disk.retry.Settle(true, delay, backoff.MaxDelay)
	s.sclock().AfterFunc(delay, func() {
		s.disk.mu.Lock()
		s.disk.refused = false
		s.disk.mu.Unlock()
		again := s.retryDisk()
		s.disk.mu.Lock()
		defer s.disk.mu.Unlock()
		s.disk.retry.Fire(generation)
		s.disk.refused = s.disk.refused || again
		s.armDiskRetryLocked()
	})
}

// retryDisk gives the disk what it refused and, once it takes that, wakes the
// input that waited for it. It reports whether another retry is owed: not while
// the session closes, since Close makes the last attempt.
func (s *Session) retryDisk() (again bool) {
	s.mu.Lock()
	_, missing := s.recorder.MissingHeader()
	if s.closingOrClosedLocked() || s.transcript == nil && !missing {
		s.mu.Unlock()
		return false
	}
	s.sendersWG.Add(1)
	s.mu.Unlock()
	defer s.sendersWG.Done()
	stopped := s.failedClosedRefusal() != nil
	// A stopped turn that is still unwinding does not know yet what it will owe.
	if stopped && s.inputsInFlight.Load() > 0 {
		return true
	}
	if s.clientMutations != nil && s.clientMutations.SaveUnsaved() != nil {
		return true
	}
	goalDue := false
	if stopped {
		var err error
		if goalDue, err = s.repairStoppedTranscript(); err != nil {
			return true
		}
	}
	// Every wake sent before was spent on a refusal.
	s.wakeRunnableClientMutationStartAfterFence()
	s.wakeForPendingQueuedInput()
	s.wakeForPendingSteering()
	if s.nonMutationWorkPending() {
		s.notify()
	}
	if goalDue {
		s.settleGoalAfterStop()
	}
	return false
}

// transcriptRefusedInput notes that the transcript did not take the entry of a
// claimed message, which goes back where it was claimed from. The first refusal
// may be over by the time the message is claimed again; from the second on it
// waits for the disk.
func (s *Session) transcriptRefusedInput() {
	s.disk.mu.Lock()
	s.disk.inputRefusals++
	wait := s.disk.inputRefusals > 1
	s.disk.mu.Unlock()
	if wait {
		s.waitForDisk()
	}
}

// inputWaitsForDisk reports whether accepted input stays unclaimed until the
// next retry of the disk. The serve loop looks for such input after every
// message, wake or not, so without this it would claim a refused one at once
// and for ever. The wakes of a running retry find that input claimable, unless
// the disk refused it again since.
func (s *Session) inputWaitsForDisk() bool {
	s.disk.mu.Lock()
	defer s.disk.mu.Unlock()
	return s.disk.inputRefusals > 1 && s.disk.refused
}

// diskTookEntry ends the backoff of a disk that synced a transcript entry.
func (s *Session) diskTookEntry() {
	s.disk.mu.Lock()
	defer s.disk.mu.Unlock()
	s.disk.inputRefusals = 0
	s.disk.retry.Settle(false, 0, 0)
}

// quotaWait is a model call waiting out its provider's usage limit. When a
// call meets a usage limit that names its reset time, every request before
// the reset would fail the same way, so the call waits inside itself instead
// of failing the turn (waitOutUsageLimit). Every kind of turn — a user's, a
// notification's, a goal continuation, a delegate's generation, nudge,
// stop-hook, finalization or notification-drive turn — makes its model calls
// through the same round loop, so every one of them waits the same way and
// none of them sees the error. The session stays busy in its turn while it
// waits: it does not retire, a drain running the turn does not end, and
// notifications queue behind the turn as they queue behind any running turn.
//
// The wait ends at the reset, when a model switch is picked (the call
// retries on the new model at once), when the user steers or queues a
// message (the call tries the provider once more, carrying the steer: the
// user may know the quota came back), or when the turn's context ends (a
// Stop or Close, which ends the turn as an ordinary cancellation).
type quotaWait struct {
	// failure is what the session's row says while the call waits: the
	// usage limit, and when the call resumes by itself.
	failure appwire.ThreadFailure
	// stamp is the wait's identity (the value nextQuotaWaitStampLocked
	// mints):
	// the same value on its start announcement, its zero-delay wake, and
	// the failure summary a read serves. Strictly increasing per session,
	// never a wall-clock instant, so a later wait of the same turn always
	// compares greater.
	stamp uint64
	// wake asks the wait to retry now.
	wake chan struct{}
}

// quotaWakeCount is how many times something has asked a waiting call to
// retry now. A model call reads it before it starts; a wake asked for while
// the request was in flight then reaches the wait the request's failure
// begins.
func (s *Session) quotaWakeCount() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.quotaWakes
}

// wakeQuotaWaitLocked asks a waiting model call to retry now: the user sent
// a message, or picked another model. The caller holds s.mu.
func (s *Session) wakeQuotaWaitLocked() {
	s.quotaWakes++
	if wait := s.quotaWait; wait != nil {
		select {
		case wait.wake <- struct{}{}:
		default:
		}
	}
}

// wakeQuotaWait is wakeQuotaWaitLocked for a caller that does not hold s.mu.
func (s *Session) wakeQuotaWait() {
	s.mu.Lock()
	s.wakeQuotaWaitLocked()
	s.mu.Unlock()
}

// wakeQuotaWaitForSteer is wakeQuotaWait for user steering just accepted:
// it also counts the steer, so a wait that begins before the steer reaches
// a request still retries for it.
func (s *Session) wakeQuotaWaitForSteer() {
	s.mu.Lock()
	s.inbox.NoteSteerArrival()
	s.wakeQuotaWaitLocked()
	s.mu.Unlock()
}

// waitingForQuota reports whether a model call is waiting out a usage limit.
func (s *Session) waitingForQuota() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.quotaWait != nil
}

// waitOutUsageLimit waits out callErr when it is a usage limit with a future
// reset time and the session is long-lived, and reports whether the call
// should be made again. wakesBefore is quotaWakeCount as the call began, and
// callElapsed is the time that call already spent before the limit hit — the
// sample the wait's start announcement carries, so the chip renders how long
// the call ran instead of restarting at zero. A wait that ends because ctx
// ended returns ctx's error, which the round handles as it handles a
// cancellation during any model call.
//
// A one-shot run (TurnEndsProcess: `evener run` and every delegate under it)
// never waits: it has no human to switch models and would hold its process
// until the reset, so its turn fails fast as on any provider failure. Nor
// does a usage limit that names no reset time, or one already past: the
// turn fails as before, and the permanent-failure handling stands.
//
// Before the retry it applies a model switch picked meanwhile and delivers
// steering that arrived, as a round boundary does, so the retry runs on the
// model the user picked and carries what they said.
func (s *Session) waitOutUsageLimit(ctx context.Context, callErr error, model string, wakesBefore uint64, callElapsed time.Duration) (retry bool, err error) {
	resetAt, ok := llm.UsageLimitResetAt(callErr)
	if !ok || llm.Kind(callErr) != llm.KindQuotaExceeded || s.cfg.TurnEndsProcess {
		return false, nil
	}
	now := s.sclock().Now()
	if !resetAt.After(now) {
		return false, nil
	}
	// The timer is armed before the wait is published, so anything that sees
	// the session waiting sees a wait whose reset will end it.
	timer := s.sclock().NewTimer(resetAt.Sub(now))
	defer timer.Stop()
	facts := delivery.QuotaWaitFacts{Err: callErr, Model: model, ResetAt: resetAt, Elapsed: callElapsed}
	wait := &quotaWait{failure: facts.Failure(), wake: make(chan struct{}, 1)}
	drive := driveTurnFor(ctx, s)
	s.mu.Lock()
	if s.closingOrClosedLocked() {
		s.mu.Unlock()
		return false, closingWaitError(ctx)
	}
	// A drive's slot is given back and its hung-turn bound paused before the
	// wait is published, so whoever sees the session waiting sees a drive
	// whose bound no longer runs.
	drive.waitBegins()
	// The stamp is minted in this hold from the durable boot generation and
	// this runtime's sequence, so it is safe to expose without a metadata
	// write: a restore can only mint from a later generation's range, and no
	// write can sit between the limit and a cancellation. Every wait this
	// runtime issues still compares greater than the one before it.
	wait.stamp = s.nextQuotaWaitStampLocked()
	wait.failure.WaitStartedAt = wait.stamp
	s.quotaWait = wait
	// A wake that came while the request was in flight, a switch already
	// picked, or a steer that arrived after the last steering drain began
	// (and so may not be in this request) retries at once.
	if s.quotaWakes != wakesBefore || s.modelSelection.HasAnyQueued() || s.inbox.SteerArrivedSinceDrain() {
		wait.wake <- struct{}{}
	}
	s.mu.Unlock()
	defer drive.waitEnded()
	end := sync.OnceFunc(func() {
		s.mu.Lock()
		if s.quotaWait == wait {
			s.quotaWait = nil
		}
		s.mu.Unlock()
	})
	defer end()

	s.noteParentJobActivity(jobPhaseModelRetrying)
	s.emit(facts.RetryStart(now, &wait.failure))
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-timer.C():
	case <-wait.wake:
	}
	// Still inside the wait, so a drive's hung-turn bound does not count the
	// time the turn queues for a slot behind other drives.
	if err := drive.retakeSlot(ctx); err != nil {
		return false, err
	}
	end()
	s.applyModelSwitchPickedDuringWait()
	// A Stop can land while the switch applies. The retry will not run, so
	// nothing it would carry may be consumed: steering stays queued (or
	// parked) for whatever runs after the Stop, and the turn ends as an
	// ordinary cancellation.
	if err := ctx.Err(); err != nil {
		return false, err
	}
	// The wait is over: announce the retry it starts, with no delay. That
	// event re-samples the session's failure summary (now clear), so a list
	// row stops saying the session waits as soon as the retry goes out,
	// not when its response ends.
	s.emit(facts.RetryWake(&wait.failure))
	if s.envContextDue() {
		if err := s.maybeAppendEnvironmentContextBeforeTrailingSteering(); err != nil {
			return false, err
		}
	}
	s.injectDrainedSteering()
	return true, nil
}

// closingWaitError is the error a wait returns when the session closes under
// it: the turn's own cancellation when it has one, so the round ends as an
// ordinary stop rather than retaining the provider's quota error. A goal whose
// turn ends on a cancellation can resume; one that ends on the quota error
// cannot.
func closingWaitError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return context.Canceled
}

// A wait's stamp comes from a numeric range reserved to one runtime, keyed by
// the session's durable boot generation: generation*quotaWaitRangeWidth plus a
// sequence that rises with each wait the runtime issues. Restores mint a later
// generation before serving input, so a restored session's first wait compares
// greater than every wait the previous runtime issued, without any stamp being
// written to session metadata.
const (
	// quotaWaitRangeWidth is the stamps one generation's range can issue. A
	// runtime waits out at most one usage limit per model call, so the width
	// is far beyond what one runtime can spend.
	quotaWaitRangeWidth = 1_000_000_000
	// maxExactStamp is the largest consecutive integer a JavaScript client
	// represents exactly. A stamp stays within it so every client compares
	// two stamps as numbers.
	maxExactStamp = 1<<53 - 1
)

// nextQuotaWaitStampLocked mints the current wait's stamp and counts it. The
// caller holds s.mu.
//
// Because the stamp is exposed to clients as soon as it is minted, no
// metadata write may stand between the limit and the stamp: the boot
// generation was minted durably once, before the runtime served input, and a
// restore can only mint from a later generation's range. A session with no
// installed generation (a test, or one that never mints) serves generation 1,
// as does a token that does not parse. A generation above the exact range's
// capacity saturates at the last generation that fits, so the stamp never
// leaves the range a client compares; a session that many boots deep
// (millions) would reuse that range and stop increasing across restores.
func (s *Session) nextQuotaWaitStampLocked() uint64 {
	generation := uint64(1)
	if s.bootGeneration != "" {
		if parsed, err := strconv.ParseUint(s.bootGeneration, 10, 64); err == nil && parsed > 0 {
			generation = parsed
		}
	}
	if limit := uint64((maxExactStamp - quotaWaitRangeWidth + 1) / quotaWaitRangeWidth); generation > limit {
		generation = limit
	}
	s.quotaWaitStamps++
	return generation*uint64(quotaWaitRangeWidth) + s.quotaWaitStamps
}

// applyModelSwitchPickedDuringWait applies a switch picked while the call
// waited, so the retry runs on the model the user chose. The rounds this turn
// already made on the old model then become prior history: the turn's
// in-flight boundary moves to the present, so the new target's replay
// provenance rules filter them (no signed thinking or encrypted reasoning
// another model produced is sent to it), as they would at a turn boundary.
// The image-ownership baseline stays at the opening user turn: those rounds'
// user attachments still belong to this turn and must reach the new target
// for its actionable refusal (#7719).
func (s *Session) applyModelSwitchPickedDuringWait() {
	s.mu.Lock()
	before := s.profile
	s.mu.Unlock()
	s.applyQueuedModelSwitches(true)
	s.mu.Lock()
	if s.profile != before {
		// Explicit in-flight-only divergence from the paired boundaries:
		// replay provenance moves to the present, while image ownership stays
		// at the opening user turn (#7719).
		s.turnBoundaries.InFlight = len(s.history)
	}
	s.mu.Unlock()
}

// driveTurn is a parent's notification drive of one child's turn
// (driveSubagentNotificationTurn): the drive-budget slot it holds and the
// bound that cuts a hung turn loose. A model call of that turn waiting out a
// usage limit gives the slot back for the wait, so children on healthy
// models are not queued behind waits that can last days, and pauses the
// bound, since waiting is not hanging. Before it retries it takes a slot
// again, and when the wait ends, however it ends, the bound starts over with
// its whole timeout.
type driveTurn struct {
	// owner is the session whose drive budget the slot belongs to.
	owner *Session
	// turn is the session whose turn the drive runs: only that session's
	// model calls act on the drive, never a descendant's that inherits the
	// turn's context.
	turn *Session

	mu      sync.Mutex
	slot    *supervision.TreeReservation
	timer   clock.Timer
	timeout time.Duration
	ended   bool
}

type driveTurnKey struct{}

// startDriveTurn takes over slot for turn's drive and arms its hung-turn
// bound, which calls cancel once the turn has worked past timeout.
func startDriveTurn(owner, turn *Session, slot *supervision.TreeReservation, timeout time.Duration, cancel context.CancelFunc) *driveTurn {
	d := &driveTurn{owner: owner, turn: turn, slot: slot, timeout: timeout}
	d.timer = turn.sclock().AfterFunc(timeout, cancel)
	return d
}

func withDriveTurn(ctx context.Context, d *driveTurn) context.Context {
	return context.WithValue(ctx, driveTurnKey{}, d)
}

// driveTurnFor is the drive s's current turn runs under, nil when the turn
// is not a drive's.
func driveTurnFor(ctx context.Context, s *Session) *driveTurn {
	d, _ := ctx.Value(driveTurnKey{}).(*driveTurn)
	if d == nil || d.turn != s {
		return nil
	}
	return d
}

// waitBegins gives the slot back and pauses the bound.
func (d *driveTurn) waitBegins() {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.slot.Release()
	d.slot = nil
	d.timer.Stop()
}

// waitEnded starts the bound over, unless the drive has ended.
func (d *driveTurn) waitEnded() {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.ended {
		d.timer.Reset(d.timeout)
	}
}

// retakeSlot takes a drive slot again for a waiting drive, waiting for a
// release while the budget is full. It fails only when ctx ends.
func (d *driveTurn) retakeSlot(ctx context.Context) error {
	if d == nil {
		return nil
	}
	for {
		var released <-chan struct{}
		if d.owner.driveCounter != nil {
			released = d.owner.driveCounter.NextRelease()
		}
		if slot, ok := d.owner.reserveDriveSlot(); ok {
			d.mu.Lock()
			d.slot = slot
			d.mu.Unlock()
			return nil
		}
		select {
		case <-released:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// end releases the slot and disarms the bound once the drive is over.
func (d *driveTurn) end() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.ended = true
	d.slot.Release()
	d.slot = nil
	d.timer.Stop()
}

// DescendantQuotaWaits answers, for the descendant sessions among
// sessionIDs, the usage-limit summary of each one whose model call is
// waiting out a usage limit (RestingFailure while it waits). A descendant's
// thread projection is built from its events and samples no envelope, so
// the thread list attaches this to the descendant rows, the way the root's
// envelope carries its own. Sessions not waiting are absent.
func (s *Session) DescendantQuotaWaits(sessionIDs []string) map[string]*appwire.ThreadFailure {
	if s == nil || len(sessionIDs) == 0 {
		return nil
	}
	wanted := make(map[string]bool, len(sessionIDs))
	for _, id := range sessionIDs {
		wanted[id] = true
	}
	var out map[string]*appwire.ThreadFailure
	for _, descendant := range s.liveDescendantSessions() {
		if descendant == nil || !wanted[descendant.ID()] {
			continue
		}
		descendant.mu.Lock()
		var failure *appwire.ThreadFailure
		if descendant.quotaWait != nil {
			failure = appwire.CloneThreadFailure(&descendant.quotaWait.failure)
		}
		descendant.mu.Unlock()
		if failure == nil {
			continue
		}
		if out == nil {
			out = make(map[string]*appwire.ThreadFailure)
		}
		out[descendant.ID()] = failure
	}
	return out
}

// admitIdleRuntimeInput counts an input about to run on this session as in
// flight, unless a runtime reclamation already holds it. For a delegate
// runtime the decision is the controller's, under the lock its reclamation
// claims take, so no reclamation and no input can both proceed on one
// runtime. It reports whether the input may run; one that may is counted and
// its runner uncounts it when done.
func (s *Session) admitIdleRuntimeInput() bool {
	if s.delegateController == nil || s.owningDelegateID == "" {
		s.inputsInFlight.Add(1)
		return true
	}
	return s.delegateController.admitRuntimeInput(s)
}
