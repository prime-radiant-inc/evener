package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/model"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/turn"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// newProviderStreamSession builds a session around a scripted streaming
// provider so turn-level stream tests exercise the real provider dispatch path.
// The caller drains or records the session's events and owns ProcessInput's
// timeout context.
func newProviderStreamSession(t *testing.T, adapter llm.ProviderAdapter, modelName string, policy llm.RetryPolicy, fallbacks []string) *Session {
	t.Helper()
	return newSession(t,
		withAdapter(adapter),
		withProfile(NewOpenAIProfile(modelName)),
		withConfig(SessionConfig{
			LLMRetryPolicy: &policy,
			LLMSleep:       func(context.Context, time.Duration) error { return nil },
			ModelFallbacks: fallbacks,
		}),
	)
}

// TestCommunicatePreviewSurvivesArgumentReplacementAtToolCallEnd covers the one
// place the accumulated argument text does not simply grow. A provider's end
// event carries its final arguments and REPLACES the accumulated text, and those
// final arguments need not extend what streamed before them: chatcompletions
// rewrites them through rescueClaudeXMLArgs. An incremental decoder whose
// offsets survived that replacement would resume mid-message against different
// bytes and emit a corrupted preview, so the final text must decode correctly.
func TestCommunicatePreviewSurvivesArgumentReplacementAtToolCallEnd(t *testing.T) {
	t.Parallel()

	finalCall := llm.ToolCallData{
		ID:        "c1",
		Name:      "communicate",
		Arguments: json.RawMessage(`{"next":"send_and_end_turn","content":"hello world"}`),
		Type:      "function",
	}
	// The streamed prefix stops mid-message, and the final arguments do not
	// extend it at all: they lead with another field, so the message body starts
	// at a different offset in the final text than it did while streaming.
	const streamed = `{"content":"hel`
	if strings.HasPrefix(string(finalCall.Arguments), streamed) {
		t.Fatalf("test setup: final %q must not extend streamed %q", finalCall.Arguments, streamed)
	}

	const modelName = "gpt-test"
	adapter := &scriptedStreamAdapter{
		provider: "openai",
		script: map[string]func(*llm.ChanStream){
			modelName: func(st *llm.ChanStream) {
				st.Send(llm.StreamEvent{Type: llm.StreamEventStreamStart})
				st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallStart, ToolCall: &llm.ToolCallData{ID: finalCall.ID, Name: finalCall.Name, Type: "function"}})
				st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallDelta, ToolCall: &llm.ToolCallData{ID: finalCall.ID, Arguments: []byte(streamed)}})
				st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallEnd, ToolCall: &finalCall})
				finish := llm.FinishReason{Reason: llm.FinishReasonToolCalls}
				st.Send(llm.StreamEvent{Type: llm.StreamEventFinish, FinishReason: &finish})
			},
		},
	}
	policy := llm.RetryPolicy{MaxRetries: 0}
	sess := newProviderStreamSession(t, adapter, modelName, policy, nil)
	recorder := startPreviewEventRecorder(sess)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "run", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	evs := recorder.stop(sess)

	var deltas []string
	for _, ev := range evs {
		if ev.Kind == events.EventCommunicatePreviewDelta {
			deltas = append(deltas, ev.Data.(events.CommunicatePreviewDeltaData).Delta)
		}
	}
	// The message the user sees must reach the final text in two deltas: "hel"
	// from the streamed prefix, then the remaining suffix once the end event's
	// own arguments replace the accumulated text.
	if len(deltas) != 2 || deltas[0] != "hel" || deltas[1] != "lo world" {
		t.Fatalf("preview deltas = %q, want [\"hel\" \"lo world\"]", deltas)
	}
}

func TestConsumeModelStream_InterleavedPreviewCallsBeforeError(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	recorder := startPreviewEventRecorder(sess)
	st := llm.NewChanStream(nil)
	for _, call := range []llm.ToolCallData{
		{ID: "z", Name: "communicate", Arguments: []byte(`{"content":"one \ud83d`)},
		{ID: "a", Name: "communicate", Arguments: []byte(`{"content":"two`)},
		{ID: "z", Arguments: []byte(`\ude00"}`)},
	} {
		st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallDelta, ToolCall: &call})
	}
	wantErr := errors.New("stream interrupted")
	st.Send(llm.StreamEvent{Type: llm.StreamEventError, Err: wantErr})
	st.CloseSend()

	resp, _, err := sess.consumeModelStream(t.Context(), llm.Request{Provider: "openai"}, st)
	var deltas []events.CommunicatePreviewDeltaData
	for _, ev := range recorder.stop(sess) {
		if ev.Kind == events.EventCommunicatePreviewDelta {
			deltas = append(deltas, ev.Data.(events.CommunicatePreviewDeltaData))
		}
	}
	if !errors.Is(err, wantErr) || !slices.Equal(resp.CommunicatePreviewCallIDs, []string{"z", "a"}) {
		t.Fatalf("outstanding previews = %v, err = %v", resp.CommunicatePreviewCallIDs, err)
	}
	want := []events.CommunicatePreviewDeltaData{
		{CallID: "z", Delta: "one "}, {CallID: "a", Delta: "two"}, {CallID: "z", Delta: "😀"},
	}
	if !slices.Equal(deltas, want) {
		t.Fatalf("preview deltas = %q, want %q", deltas, want)
	}
}

// sendToolCalls streams n complete tool calls, each with a distinct id and
// minimal arguments. Two events per call exercises both the start and end
// accumulation paths.
func sendToolCalls(st *llm.ChanStream, n int, name string) {
	for i := range n {
		id := fmt.Sprintf("call_%d", i)
		st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallStart, ToolCall: &llm.ToolCallData{ID: id, Name: name}})
		st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallEnd, ToolCall: &llm.ToolCallData{ID: id, Name: name, Arguments: []byte(`{}`)}})
	}
}

// finishToolCallStream closes a successful response with a tool-calls finish.
func finishToolCallStream(st *llm.ChanStream) {
	finish := llm.FinishReason{Reason: llm.FinishReasonToolCalls}
	st.Send(llm.StreamEvent{Type: llm.StreamEventFinish, FinishReason: &finish})
}

// TestConsumeModelStream_ToolCallCap_AbortsRunawayResponse: the 101st tool call
// in one streamed response ends the attempt before the provider finishes, with
// an error that is neither retryable nor model-fallback-eligible. The scripted
// stream would otherwise finish cleanly, so the sentinel can only come from the
// cap.
func TestConsumeModelStream_ToolCallCap_AbortsRunawayResponse(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	req := llm.Request{Provider: "openai", Model: "gpt-5.2"}

	st := llm.NewChanStream(nil)
	producerDone := make(chan struct{})
	go func() {
		defer close(producerDone)
		defer st.CloseSend()
		sendToolCalls(st, model.MaxToolCallsPerResponse+1, "capped_probe")
		// Never reached by the consumer: if the cap did not fire, this text and
		// the finish would make the runaway a successful response.
		st.Send(llm.StreamEvent{Type: llm.StreamEventTextDelta, TextID: "t0", Delta: "after-the-cap"})
		finishToolCallStream(st)
	}()

	_, _, err := sess.consumeModelStream(context.Background(), req, st)
	<-producerDone

	if _, ok := errors.AsType[*model.ResponseToolCallLimitError](err); !ok {
		t.Fatalf("err = %v (%T), want *model.ResponseToolCallLimitError", err, err)
	}
	if got := llm.Classify(err); got != llm.ErrorClassPermanent {
		t.Fatalf("llm.Classify(err) = %v, want %v (the retry chain must not replay the runaway)", got, llm.ErrorClassPermanent)
	}
	if model.FallbackEligible(err, llm.DefaultRetryPolicy()) {
		t.Fatal("modelFallbackEligible = true, want false: a fallback would replay the runaway request")
	}
}

// TestConsumeModelStream_ToolCallCap_AtLimitSucceeds keeps the boundary honest:
// exactly model.MaxToolCallsPerResponse tool calls is a legitimate response.
func TestConsumeModelStream_ToolCallCap_AtLimitSucceeds(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	req := llm.Request{Provider: "openai", Model: "gpt-5.2"}

	st := llm.NewChanStream(nil)
	producerDone := make(chan struct{})
	go func() {
		defer close(producerDone)
		defer st.CloseSend()
		sendToolCalls(st, model.MaxToolCallsPerResponse, "ok_tool")
		finishToolCallStream(st)
	}()

	resp, _, err := sess.consumeModelStream(context.Background(), req, st)
	<-producerDone

	if err != nil {
		t.Fatalf("err = %v, want nil for a response at the tool-call limit", err)
	}
	if got := len(resp.Response.ToolCalls()); got != model.MaxToolCallsPerResponse {
		t.Fatalf("response tool calls = %d, want %d", got, model.MaxToolCallsPerResponse)
	}
}

// TestProcessInput_ToolCallCap_DispatchesNothingAndDoesNotFallBack drives the
// cap through a real turn: a runaway primary response must execute none of its
// tool calls, must not be retried, and must not be replayed against the
// configured fallback model.
func TestProcessInput_ToolCallCap_DispatchesNothingAndDoesNotFallBack(t *testing.T) {
	t.Parallel()
	a := &scriptedStreamAdapter{
		provider: "openai",
		script: map[string]func(*llm.ChanStream){
			"primary": func(st *llm.ChanStream) {
				sendToolCalls(st, model.MaxToolCallsPerResponse+1, "capped_probe")
				finishToolCallStream(st)
			},
			"fallback-b": func(st *llm.ChanStream) {
				st.Send(llm.StreamEvent{Type: llm.StreamEventTextDelta, TextID: "t0", Delta: "fallback answered"})
				finish := llm.FinishReason{Reason: llm.FinishReasonStop}
				st.Send(llm.StreamEvent{Type: llm.StreamEventFinish, FinishReason: &finish})
			},
		},
	}
	policy := llm.RetryPolicy{MaxRetries: 10, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond}
	sess := newProviderStreamSession(t, a, "primary", policy, []string{"fallback-b"})
	dispatched := 0
	sess.registerTool("capped_probe", "test-only: counts dispatches", map[string]any{"type": "object"},
		func(context.Context, any) (any, error) {
			dispatched++
			return "ok", nil
		})
	drainSessionEvents(sess)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := sess.ProcessInput(ctx, "go", nil)

	if _, ok := errors.AsType[*model.ResponseToolCallLimitError](err); !ok {
		t.Fatalf("ProcessInput err = %v (%T), want *model.ResponseToolCallLimitError", err, err)
	}
	if dispatched != 0 {
		t.Errorf("dispatched %d tool calls, want 0: a capped response's calls must never execute", dispatched)
	}
	if got := a.Models(); len(got) != 1 || got[0] != "primary" {
		t.Errorf("streamed models = %v, want exactly [primary]: the cap error must not retry or fall back", got)
	}
	// The capped round must persist nothing about the runaway: no salvaged
	// assistant draft, and no provider-failure steering that would tell the next
	// round to reuse that draft.
	for _, turn := range sessionHistory(sess) {
		switch turn.Kind {
		case schema.TurnAssistant:
			t.Errorf("capped turn persisted a salvaged assistant turn: %q", turn.Message.Text())
		case schema.TurnSteering:
			t.Errorf("capped turn persisted a failure-steering turn: %q", turn.Message.Text())
		}
	}
}

// This file drives the attempt boundary directly: consumeModelStream's
// phase/stats classification via the newSessionStreamAccumulator seam and a
// llm.NewChanStream-fed fake stream — the same seam jobs_test.go
// uses — and emitModelRetry's retry-chip attempt accounting. Every
// classification scenario here pre-loads its events and closes the stream
// before calling consumeModelStream, so no goroutine/synchronization is
// needed.

func TestConsumeModelStream_Observation_ReasoningThenError(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	req := llm.Request{Provider: "openai", Model: "gpt-5.2"}
	st := llm.NewChanStream(nil)
	st.Send(llm.StreamEvent{Type: llm.StreamEventReasoningDelta, ReasoningDelta: "thinking hard"})
	wantErr := errors.New("boom")
	st.Send(llm.StreamEvent{Type: llm.StreamEventError, Err: wantErr})
	st.CloseSend()

	_, obs, err := sess.consumeModelStream(context.Background(), req, st)

	if !errors.Is(err, wantErr) {
		t.Fatalf("err = %v, want %v", err, wantErr)
	}
	if obs.Phase != llm.PhaseConsume {
		t.Fatalf("Phase = %v, want PhaseConsume", obs.Phase)
	}
	if obs.SalvagedBytes != 0 {
		t.Fatalf("SalvagedBytes = %d, want 0 (reasoning is never salvaged)", obs.SalvagedBytes)
	}
	if obs.Partial == nil {
		t.Fatalf("Partial = nil, want a snapshot (reasoning is a content event)")
	}
	if got := obs.Partial.Text(); got != "" {
		t.Fatalf("Partial.Text() = %q, want empty", got)
	}
}

func TestConsumeModelStream_Observation_TextThenError(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	req := llm.Request{Provider: "openai", Model: "gpt-5.2"}
	st := llm.NewChanStream(nil)
	const text = "hello world"
	st.Send(llm.StreamEvent{Type: llm.StreamEventTextStart, TextID: "t0"})
	st.Send(llm.StreamEvent{Type: llm.StreamEventTextDelta, TextID: "t0", Delta: text})
	wantErr := errors.New("boom")
	st.Send(llm.StreamEvent{Type: llm.StreamEventError, Err: wantErr})
	st.CloseSend()

	_, obs, err := sess.consumeModelStream(context.Background(), req, st)

	if !errors.Is(err, wantErr) {
		t.Fatalf("err = %v, want %v", err, wantErr)
	}
	if obs.Phase != llm.PhaseConsume {
		t.Fatalf("Phase = %v, want PhaseConsume", obs.Phase)
	}
	if obs.SalvagedBytes != len(text) {
		t.Fatalf("SalvagedBytes = %d, want %d", obs.SalvagedBytes, len(text))
	}
	if obs.Partial == nil || obs.Partial.Text() != text {
		t.Fatalf("Partial = %+v, want text %q", obs.Partial, text)
	}
}

// TestConsumeModelStream_Observation_ToolArgsThenError pins the other half of
// "text + tool-arg bytes" salvage (spec: reasoning is never salvaged, but
// tool-call argument deltas are, exactly like text).
func TestConsumeModelStream_Observation_ToolArgsThenError(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	req := llm.Request{Provider: "openai", Model: "gpt-5.2"}
	st := llm.NewChanStream(nil)
	const args = `{"path":"/tmp/x"}`
	st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallStart, ToolCall: &llm.ToolCallData{ID: "call_1", Name: "read_file"}})
	st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallDelta, ToolCall: &llm.ToolCallData{ID: "call_1", Arguments: []byte(args)}})
	wantErr := errors.New("boom")
	st.Send(llm.StreamEvent{Type: llm.StreamEventError, Err: wantErr})
	st.CloseSend()

	_, obs, err := sess.consumeModelStream(context.Background(), req, st)

	if !errors.Is(err, wantErr) {
		t.Fatalf("err = %v, want %v", err, wantErr)
	}
	if obs.Phase != llm.PhaseConsume {
		t.Fatalf("Phase = %v, want PhaseConsume", obs.Phase)
	}
	if obs.SalvagedBytes != len(args) {
		t.Fatalf("SalvagedBytes = %d, want %d", obs.SalvagedBytes, len(args))
	}
	if obs.Partial == nil {
		t.Fatalf("Partial = nil, want a snapshot")
	}
	calls := obs.Partial.ToolCalls()
	if len(calls) != 1 || string(calls[0].Arguments) != args {
		t.Fatalf("ToolCalls = %+v, want args %q", calls, args)
	}
}

// TestConsumeModelStream_Observation_ToolCallEndOnlyThenError pins the
// google adapter's emission shape:
// a complete functionCall arrives on ToolCallEnd with no preceding
// ToolCallDelta at all. Those bytes must count as a content event, not just
// as salvage — otherwise a dropped connection right after a full tool call
// classifies as PhaseFastReject/PhaseSilentStall (zero content seen) while
// still reporting nonzero SalvagedBytes, which is self-contradictory and
// makes the early-stop streak transparent to exactly the failure shape this
// component exists to catch.
func TestConsumeModelStream_Observation_ToolCallEndOnlyThenError(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	req := llm.Request{Provider: "google", Model: "gemini-3-pro"}
	st := llm.NewChanStream(nil)
	const args = `{"path":"/tmp/x"}`
	st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallStart, ToolCall: &llm.ToolCallData{ID: "call_1", Name: "read_file"}})
	st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallEnd, ToolCall: &llm.ToolCallData{ID: "call_1", Arguments: []byte(args)}})
	wantErr := errors.New("boom")
	st.Send(llm.StreamEvent{Type: llm.StreamEventError, Err: wantErr})
	st.CloseSend()

	_, obs, err := sess.consumeModelStream(context.Background(), req, st)

	if !errors.Is(err, wantErr) {
		t.Fatalf("err = %v, want %v", err, wantErr)
	}
	if obs.SalvagedBytes != len(args) {
		t.Fatalf("SalvagedBytes = %d, want %d", obs.SalvagedBytes, len(args))
	}
	if obs.Phase != llm.PhaseConsume {
		t.Fatalf("Phase = %v, want PhaseConsume (SalvagedBytes=%d implies a content event was seen)", obs.Phase, obs.SalvagedBytes)
	}
}

// TestConsumeModelStream_Observation_ZeroContentPhases covers the two
// zero-content arms of the three-way error classification: a stall signal
// (ErrSSEReadTimeout) resolves as PhaseSilentStall, and any other zero-content
// failure resolves fast as PhaseFastReject. Table-driven so every case gets
// the full Phase/SalvagedBytes/Partial assertion set — a scenario can't be
// added here without also covering all three.
func TestConsumeModelStream_Observation_ZeroContentPhases(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name           string
		err            error
		wantPhase      llm.AttemptPhase
		wantBytes      int
		wantPartialNil bool
	}{
		{
			name:           "SilentStall",
			err:            fmt.Errorf("read: %w", llm.ErrSSEReadTimeout),
			wantPhase:      llm.PhaseSilentStall,
			wantBytes:      0,
			wantPartialNil: true,
		},
		{
			name:           "ResponseIdleSilentStall",
			err:            fmt.Errorf("read: %w", llm.ErrResponseIdleTimeout),
			wantPhase:      llm.PhaseSilentStall,
			wantBytes:      0,
			wantPartialNil: true,
		},
		{
			name:           "FastReject",
			err:            errors.New("400 bad request"),
			wantPhase:      llm.PhaseFastReject,
			wantBytes:      0,
			wantPartialNil: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess := newSession(t)
			req := llm.Request{Provider: "openai", Model: "gpt-5.2"}
			st := llm.NewChanStream(nil)
			st.Send(llm.StreamEvent{Type: llm.StreamEventError, Err: tc.err})
			st.CloseSend()

			_, obs, err := sess.consumeModelStream(context.Background(), req, st)

			if !errors.Is(err, tc.err) {
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
			if obs.Phase != tc.wantPhase {
				t.Fatalf("Phase = %v, want %v", obs.Phase, tc.wantPhase)
			}
			if obs.SalvagedBytes != tc.wantBytes {
				t.Fatalf("SalvagedBytes = %d, want %d", obs.SalvagedBytes, tc.wantBytes)
			}
			if (obs.Partial == nil) != tc.wantPartialNil {
				t.Fatalf("Partial = %+v, want nil=%v", obs.Partial, tc.wantPartialNil)
			}
		})
	}
}

// TestConsumeModelStream_Observation_ContentWindowExcludesPrefixGap pins
// ContentWindow to the span between content events, not wall-clock attempt
// duration — an implementation that instead reports time.Since(attemptStart)
// would pass every other test in this file (each has zero or one content
// event, where the two spans coincide) but fails here: the deltas are
// separated by a real gap, preceded by a real, larger padding gap during
// which nothing is sent. A wall-clock implementation reports pad+gap
// (>= padDelay); the correct one reports only gap (< padDelay).
//
// The content-event window itself is measured with the injected
// contentWindowClock, so the correct implementation's value is the scripted
// gap rather than real elapsed time. Measuring that window with the wall
// clock is what made this test flaky: on a loaded -race runner the consumer
// could be scheduled late enough that two real sends 40ms apart read as a
// 500ms+ window (issue #2924). The real pad sleep stays because it is what
// catches a wall-clock implementation, whose reported span still includes it.
// The sends still run concurrently with consumeModelStream so that window is
// observed in-band, not queued ahead of it in the buffered channel.
func TestConsumeModelStream_Observation_ContentWindowExcludesPrefixGap(t *testing.T) {
	t.Parallel()

	const padDelay = 200 * time.Millisecond // before the first content event
	const gapDelay = 40 * time.Millisecond  // between the two content events

	// noteContent reads the clock once per content event (text/reasoning delta
	// or tool-arg bytes) on the consumer goroutine, so a call-order script hands
	// the first delta `base` and the second `base+gapDelay` deterministically.
	base := time.Unix(0, 0)
	steps := []time.Time{base, base.Add(gapDelay)}
	calls := 0
	contentClock := func() time.Time {
		now := steps[calls]
		if calls < len(steps)-1 {
			calls++
		}
		return now
	}

	sess := newSession(t)
	sess.cfg.testOnly.contentWindowClock = contentClock
	req := llm.Request{Provider: "openai", Model: "gpt-5.2"}
	st := llm.NewChanStream(nil)

	type outcome struct {
		obs model.AttemptObservation
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		_, obs, err := sess.consumeModelStream(context.Background(), req, st)
		done <- outcome{obs, err}
	}()

	time.Sleep(padDelay)
	st.Send(llm.StreamEvent{Type: llm.StreamEventTextStart, TextID: "t0"})
	st.Send(llm.StreamEvent{Type: llm.StreamEventTextDelta, TextID: "t0", Delta: "a"})
	time.Sleep(gapDelay)
	st.Send(llm.StreamEvent{Type: llm.StreamEventTextDelta, TextID: "t0", Delta: "b"})
	wantErr := errors.New("boom")
	st.Send(llm.StreamEvent{Type: llm.StreamEventError, Err: wantErr})
	st.CloseSend()

	var got outcome
	select {
	case got = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("consumeModelStream did not finish")
	}

	if !errors.Is(got.err, wantErr) {
		t.Fatalf("err = %v, want %v", got.err, wantErr)
	}
	if got.obs.ContentWindow <= 0 {
		t.Fatalf("ContentWindow = %v, want > 0", got.obs.ContentWindow)
	}
	if got.obs.ContentWindow >= padDelay {
		t.Fatalf("ContentWindow = %v, want < padDelay (%v): a wall-clock-since-attempt-start "+
			"implementation would include the pre-first-content padding and fail this bound",
			got.obs.ContentWindow, padDelay)
	}
}

// nilResponseAccumulator is a stream accumulator that never assembles a
// response, so a stream that finishes leaves nothing to return.
type nilResponseAccumulator struct{}

func (*nilResponseAccumulator) Process(llm.StreamEvent)        {}
func (*nilResponseAccumulator) Response() *llm.Response        { return nil }
func (*nilResponseAccumulator) PartialResponse() *llm.Response { return nil }

// Not parallel: this test swaps the package-level newSessionStreamAccumulator,
// which every concurrent consumeModelStream reads.
//
// A closed session refuses steering. A stream that ends empty under a cancelled
// context reports the cancellation, and a stream that finishes without an
// assembled response is an error rather than an empty success.
func TestConsumeModelStream_ClosedSessionCancelledStreamAndMissingResponse(t *testing.T) {
	closed := &Session{state: SessionClosed}
	if closed.trySteerWithProvenanceAndNotify("steer", nil, "") {
		t.Fatal("closed session accepted steering")
	}

	open := &Session{}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	truncated := llm.NewChanStream(nil)
	truncated.CloseSend()
	if _, _, err := open.consumeModelStream(cancelled, llm.Request{}, truncated); !errors.Is(err, context.Canceled) {
		t.Fatalf("truncated cancelled stream error = %v, want context.Canceled", err)
	}

	previous := newSessionStreamAccumulator
	newSessionStreamAccumulator = func() sessionStreamAccumulator { return &nilResponseAccumulator{} }
	t.Cleanup(func() { newSessionStreamAccumulator = previous })
	finished := llm.NewChanStream(nil)
	finished.Send(llm.StreamEvent{Type: llm.StreamEventFinish})
	finished.CloseSend()
	if _, _, err := open.consumeModelStream(context.Background(), llm.Request{}, finished); err == nil {
		t.Fatal("a stream that finished without a response succeeded")
	}
}

// newRetryEmitTestSession builds a session with no registered adapter — these
// tests call emitModelRetry directly and never reach the network, so nothing
// here needs a working client.
func newRetryEmitTestSession(t *testing.T) *Session {
	t.Helper()
	dir := t.TempDir()
	sess, err := NewSession(llm.NewClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	return sess
}

// nextModelRetryEvent reads until the next EventModelRetry, skipping the
// SessionStart envelope NewSession emits on every fresh session.
func nextModelRetryEvent(t *testing.T, sess *Session) events.ModelRetryData {
	t.Helper()
	for {
		select {
		case ev := <-sess.Events():
			if ev.Kind != events.EventModelRetry {
				continue
			}
			data, ok := ev.Data.(events.ModelRetryData)
			if !ok {
				t.Fatalf("event data = %T, want events.ModelRetryData", ev.Data)
			}
			return data
		case <-time.After(30 * time.Second):
			t.Fatal("timed out waiting for EventModelRetry")
			return events.ModelRetryData{}
		}
	}
}

// kata (task 10): the chip's denominator must reflect the early-stop rule that
// will actually govern this group. A group that has only failed at stream
// open (no consume-phase failure yet) can still ride the whole policy budget.
func TestEmitModelRetry_AttemptCapIsPolicyBudgetBeforeConsumePhaseFailure(t *testing.T) {
	t.Parallel()
	sess := newRetryEmitTestSession(t)
	policy := llm.RetryPolicy{MaxRetries: 10}
	req := llm.Request{Model: "gpt-5.2"}
	group := &model.Group{}
	group.Observe(model.Attempt{Phase: llm.PhaseOpen, Err: errors.New("429")}, nil)
	group.Observe(model.Attempt{Phase: llm.PhaseOpen, Err: errors.New("429")}, nil)

	onRetry := sess.emitModelRetry(policy, req, group)
	onRetry(errors.New("429"), 2, time.Second)

	got := nextModelRetryEvent(t, sess)
	if want := policy.MaxRetries + 1; got.AttemptCap != want {
		t.Errorf("AttemptCap = %d, want %d (policy.MaxRetries+1, no consume-phase failure yet)", got.AttemptCap, want)
	}
}

// A single consume-phase failure (the stream opened, then died mid-flight)
// puts the group under the streak rule's early-stop bound: the chip must stop
// promising a budget the streak rule will cut short.
func TestEmitModelRetry_AttemptCapDropsToFailFastAfterOnConsumePhaseFailure(t *testing.T) {
	t.Parallel()
	sess := newRetryEmitTestSession(t)
	policy := llm.RetryPolicy{MaxRetries: 10}
	req := llm.Request{Model: "gpt-5.2"}
	group := &model.Group{}
	group.Observe(model.Attempt{Phase: llm.PhaseConsume, Err: errors.New("truncated")}, nil)

	onRetry := sess.emitModelRetry(policy, req, group)
	onRetry(errors.New("truncated"), 1, time.Second)

	got := nextModelRetryEvent(t, sess)
	if got.AttemptCap != modelRetryFailFastAfter {
		t.Errorf("AttemptCap = %d, want %d (FailFastAfter) once a consume-phase failure is recorded", got.AttemptCap, modelRetryFailFastAfter)
	}
}

// PhaseSilentStall counts toward the streak rule exactly like PhaseConsume —
// the spec's streak rule counts both phases toward the 4-streak, so a group
// that has only stalled silently is capped at 4 in reality and the chip must
// not promise more just because no byte was ever delivered.
func TestEmitModelRetry_AttemptCapDropsToFailFastAfterOnSilentStall(t *testing.T) {
	t.Parallel()
	sess := newRetryEmitTestSession(t)
	policy := llm.RetryPolicy{MaxRetries: 10}
	req := llm.Request{Model: "gpt-5.2"}
	group := &model.Group{}
	group.Observe(model.Attempt{Phase: llm.PhaseSilentStall, Err: errors.New("stalled")}, nil)

	onRetry := sess.emitModelRetry(policy, req, group)
	onRetry(errors.New("stalled"), 1, time.Second)

	got := nextModelRetryEvent(t, sess)
	if got.AttemptCap != modelRetryFailFastAfter {
		t.Errorf("AttemptCap = %d, want %d (FailFastAfter) once a silent-stall consume-phase failure is recorded", got.AttemptCap, modelRetryFailFastAfter)
	}
}

func TestEmitModelRetry_WallBudgetedRateLimitReportsNoAttemptDenominator(t *testing.T) {
	t.Parallel()
	sess := newRetryEmitTestSession(t)
	policy := llm.RetryPolicy{MaxRetries: 10, RateLimitWallBudget: 30 * time.Minute}
	req := llm.Request{Model: "gpt-5.2"}
	err429 := llm.ErrorFromHTTPStatus("bedrock", 429, "Too many tokens", nil, nil)
	group := &model.Group{}
	group.Observe(model.Attempt{Phase: llm.PhaseOpen, Err: err429}, nil)

	onRetry := sess.emitModelRetry(policy, req, group)
	onRetry(err429, 14, time.Minute)

	got := nextModelRetryEvent(t, sess)
	if got.AttemptCap != 0 || got.MaxAttempts != 0 {
		t.Fatalf("wall-budgeted retry denominators = (%d, %d), want (0, 0)", got.AttemptCap, got.MaxAttempts)
	}
	if got.Attempt != 14 {
		t.Fatalf("Attempt = %d, want 14", got.Attempt)
	}
}

func TestEmitModelRetry_NonRateLimitKeepsAttemptDenominatorUnderWallBudget(t *testing.T) {
	t.Parallel()
	sess := newRetryEmitTestSession(t)
	policy := llm.RetryPolicy{MaxRetries: 10, RateLimitWallBudget: 30 * time.Minute}
	req := llm.Request{Model: "gpt-5.2"}
	err503 := llm.ErrorFromHTTPStatus("bedrock", 503, "unavailable", nil, nil)
	group := &model.Group{}
	group.Observe(model.Attempt{Phase: llm.PhaseOpen, Err: err503}, nil)

	onRetry := sess.emitModelRetry(policy, req, group)
	onRetry(err503, 2, time.Second)

	got := nextModelRetryEvent(t, sess)
	if want := policy.MaxRetries + 1; got.AttemptCap != want || got.MaxAttempts != want {
		t.Fatalf("non-rate-limit retry denominators = (%d, %d), want (%d, %d)", got.AttemptCap, got.MaxAttempts, want, want)
	}
}

// GroupElapsedMS is wall-clock time since the group's first attempt, not a
// fixed value — a chip stuck at "0s" across successive retries would be as
// dishonest as the wrong denominator.
func TestEmitModelRetry_GroupElapsedMSIsMonotonic(t *testing.T) {
	t.Parallel()
	sess := newRetryEmitTestSession(t)
	policy := llm.RetryPolicy{MaxRetries: 10}
	req := llm.Request{Model: "gpt-5.2"}
	group := &model.Group{}

	onRetry := sess.emitModelRetry(policy, req, group)
	onRetry(errors.New("429"), 1, time.Second)
	first := nextModelRetryEvent(t, sess)

	time.Sleep(5 * time.Millisecond)
	onRetry(errors.New("429"), 2, time.Second)
	second := nextModelRetryEvent(t, sess)

	if second.GroupElapsedMS <= first.GroupElapsedMS {
		t.Errorf("GroupElapsedMS not monotonic: first=%d second=%d", first.GroupElapsedMS, second.GroupElapsedMS)
	}
}

func TestSession_StreamOpenFailureHonorsRetryBudget(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := &streamingAdapter{
		name:      "openai",
		streamErr: llm.ErrorFromHTTPStatus("openai", 500, "temporary upstream failure", nil, nil),
	}
	c.Register(f)

	policy := llm.RetryPolicy{MaxRetries: 0}
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		LLMRetryPolicy: &policy,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	ctx := tripwireCtx(t)
	_, err = sess.ProcessInput(ctx, "hi", nil)
	if err == nil {
		t.Fatal("expected stream error")
	}
	sess.Close()

	completeCalls, streamCalls := f.Counts()
	if got, want := streamCalls, 1; got != want {
		t.Fatalf("stream calls: got %d want %d", got, want)
	}
	if got, want := completeCalls, 0; got != want {
		t.Fatalf("complete calls: got %d want %d", got, want)
	}
}

// kata r6y9: after the LLM call returns a retryable stream error and the retry
// policy is exhausted, the session must NOT be left in PROCESSING. Otherwise
// the daemon's /status keeps reporting PROCESSING forever, the hub disables
// steer/send, and the user has no recovery path.
func TestSession_StreamErrorReturnsSessionToIdle(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := &streamingAdapter{
		name: "openai",
		streamScript: func(st *llm.ChanStream) {
			// Send nothing and close: callModel sees the channel close
			// before any finish event and surfaces a retryable StreamError
			// ("stream ended without finish event").
		},
	}
	c.Register(f)

	policy := llm.RetryPolicy{MaxRetries: 0}
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		LLMRetryPolicy: &policy,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hi", nil); err == nil {
		t.Fatal("expected stream-ended error")
	}
	if got := sess.State(); got != SessionIdle {
		t.Fatalf("state after stream error: got %q want %q", got, SessionIdle)
	}
}

// TestSession_RetriesMidStreamFailure verifies that a retryable error surfaced
// DURING stream consumption (after the HTTP response already returned 200) is
// retried with the configured budget — not only open-time failures. A reasoning
// -model cutoff arrives as a retryable StreamError mid-stream; without
// consume-path retry, a single transient truncation fails the whole turn (the
// gpt-5.4-mini "stream closed without [DONE]" incident).
func TestSession_RetriesMidStreamFailure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := &streamingAdapter{
		name: "openai",
		streamScript: func(st *llm.ChanStream) {
			// Open succeeds (200), then the stream closes with no finish event:
			// a retryable "stream ended without finish event" mid-stream failure
			// on every attempt, with no partial output delivered.
			st.Send(llm.StreamEvent{Type: llm.StreamEventStreamStart})
		},
	}
	c.Register(f)

	noSleep := func(context.Context, time.Duration) error { return nil }
	policy := llm.RetryPolicy{MaxRetries: 5, BaseDelay: time.Millisecond}
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		LLMRetryPolicy: &policy,
		LLMSleep:       noSleep,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hi", nil); err == nil {
		t.Fatal("expected failure after exhausting the retry budget")
	}

	if _, streamCalls := f.Counts(); streamCalls != 6 {
		t.Fatalf("stream calls = %d, want 6 (1 initial + 5 retries of the open+consume cycle)", streamCalls)
	}
}

// TestSession_RetriesAfterPartialOutputAndResets verifies that a retryable
// mid-stream failure is retried even after partial output was streamed to the
// user, and that each retry first emits an assistant-text reset so the retry's
// output replaces the discarded partial rather than appending to it.
func TestSession_RetriesAfterPartialOutputAndResets(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := &streamingAdapter{
		name: "openai",
		streamScript: func(st *llm.ChanStream) {
			// Stream a partial assistant delta, then close without a finish
			// event: a retryable failure with partial output already shown.
			st.Send(llm.StreamEvent{Type: llm.StreamEventStreamStart})
			st.Send(llm.StreamEvent{Type: llm.StreamEventTextStart, TextID: "t0"})
			st.Send(llm.StreamEvent{Type: llm.StreamEventTextDelta, TextID: "t0", Delta: "partial"})
		},
	}
	c.Register(f)

	var mu sync.Mutex
	var kinds []events.EventKind
	done := make(chan struct{})

	noSleep := func(context.Context, time.Duration) error { return nil }
	policy := llm.RetryPolicy{MaxRetries: 3, BaseDelay: time.Millisecond}
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		LLMRetryPolicy: &policy,
		LLMSleep:       noSleep,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	go func() {
		defer close(done)
		for ev := range sess.Events() {
			mu.Lock()
			kinds = append(kinds, ev.Kind)
			mu.Unlock()
		}
	}()

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hi", nil); err == nil {
		t.Fatal("expected failure after exhausting the retry budget")
	}
	sess.Close()
	<-done

	if _, streamCalls := f.Counts(); streamCalls != 4 {
		t.Fatalf("stream calls = %d, want 4 (partial output must not block retry)", streamCalls)
	}
	mu.Lock()
	gotKinds := append([]events.EventKind(nil), kinds...)
	mu.Unlock()

	// One reset before each of the 3 retries — the partial shown by each failed
	// attempt is discarded before the next attempt streams — and one more when
	// the round finally gives up and settlement re-emits the salvaged partial
	// as a completed assistant item.
	var got []events.EventKind
	for _, kind := range gotKinds {
		switch kind {
		case events.EventAssistantTextReset, events.EventAssistantTextStart,
			events.EventAssistantTextDelta, events.EventAssistantTextEnd:
			got = append(got, kind)
		}
	}
	want := []events.EventKind{events.EventAssistantTextStart, events.EventAssistantTextDelta}
	for range 3 {
		want = append(want, events.EventAssistantTextReset, events.EventAssistantTextStart, events.EventAssistantTextDelta)
	}
	want = append(want, events.EventAssistantTextReset, events.EventAssistantTextStart,
		events.EventAssistantTextDelta, events.EventAssistantTextEnd)
	if !slices.Equal(got, want) {
		t.Fatalf("assistant-text events =\n%v\nwant\n%v", got, want)
	}
}

// kata 3tgv: when the agent loop bails out of session.Input via a recoverable
// LLM error (retry policy exhausted, stream-ended, etc.), the in-memory
// turn_count was not being flushed to meta.json. The fix adds a maybeAutoSave
// call alongside the SessionIdle flip in the error exit path.
//
// This test exercises the gap directly: a pause_turn response bumps
// modelResponses without triggering the happy-path autosave (which fires
// only after a completed tool round), then the next LLM call streams empty
// and surfaces a retryable StreamError. Without the fix, meta.json still
// shows the initial-save turn_count of 0 even though modelResponses is 1.
func TestSession_StreamErrorFlushesMetaJSON_AfterPauseTurnGap(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	var streamCallCount int
	var streamMu sync.Mutex
	f := &streamingAdapter{
		name: "openai",
		streamScript: func(st *llm.ChanStream) {
			streamMu.Lock()
			n := streamCallCount
			streamCallCount++
			streamMu.Unlock()
			if n == 0 {
				// Call 1: pause_turn. Bumps modelResponses to 1 in-memory
				// but does NOT trigger happy-path autosave (autosave fires
				// only after the tool round at line ~2074).
				st.Send(llm.StreamEvent{Type: llm.StreamEventStreamStart})
				st.Send(llm.StreamEvent{
					Type:   llm.StreamEventTextStart,
					TextID: "t1",
				})
				st.Send(llm.StreamEvent{
					Type:   llm.StreamEventTextDelta,
					TextID: "t1",
					Delta:  "thinking...",
				})
				st.Send(llm.StreamEvent{
					Type:   llm.StreamEventTextEnd,
					TextID: "t1",
				})
				finish := llm.FinishReason{Reason: llm.FinishReasonPauseTurn, Raw: "pause_turn"}
				st.Send(llm.StreamEvent{Type: llm.StreamEventFinish, FinishReason: &finish})
				return
			}
			// Call 2: send nothing → stream-ended error.
		},
	}
	c.Register(f)

	policy := llm.RetryPolicy{MaxRetries: 0}
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:       dir,
		LLMRetryPolicy: &policy,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	drainEvents(sess)

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hi", nil); err == nil {
		t.Fatal("expected stream-ended error after pause_turn")
	}
	sessID := sess.ID()
	sess.Close()

	meta, err := schema.LoadSessionMeta(dir, sessID)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	// Pre-fix: meta.json on disk still shows turn_count=0 (initial save
	// value), even though in-memory modelResponses is 1 (the pause_turn
	// bump).  Post-fix: error path flushes, so meta.json reflects 1.
	if meta.TurnCount != 1 {
		t.Fatalf("turn_count after pause_turn + stream error: got %d want 1 (the pause_turn round must be persisted)", meta.TurnCount)
	}
}

// TestSession_EmitsReasoningSummaryDelta verifies the evener harness no longer
// discards the model's reasoning: a REASONING_DELTA stream event is surfaced as
// an EventReasoningSummaryDelta so the web UI can render thinking live.
func TestSession_EmitsReasoningSummaryDelta(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	commCall := communicateCall("c1", "the answer")
	f := &streamingAdapter{
		name: "openai",
		streamScript: func(st *llm.ChanStream) {
			st.Send(llm.StreamEvent{Type: llm.StreamEventStreamStart})
			st.Send(llm.StreamEvent{Type: llm.StreamEventReasoningDelta, ReasoningDelta: "let me think"})
			st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallStart, ToolCall: &llm.ToolCallData{ID: commCall.ID, Name: commCall.Name, Type: "function"}})
			st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallDelta, ToolCall: &llm.ToolCallData{ID: commCall.ID, Arguments: commCall.Arguments}})
			st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallEnd, ToolCall: &commCall})
			finish := llm.FinishReason{Reason: llm.FinishReasonToolCalls}
			st.Send(llm.StreamEvent{Type: llm.StreamEventFinish, FinishReason: &finish})
		},
	}
	c.Register(f)

	policy := llm.RetryPolicy{MaxRetries: 0}
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir, LLMRetryPolicy: &policy})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	var mu sync.Mutex
	var reasoning []string
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ev := range sess.Events() {
			if ev.Kind != events.EventReasoningSummaryDelta {
				continue
			}
			if data, ok := ev.Data.(events.ReasoningSummaryDeltaData); ok {
				mu.Lock()
				reasoning = append(reasoning, data.Delta)
				mu.Unlock()
			}
		}
	}()

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hi", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()
	<-done

	mu.Lock()
	defer mu.Unlock()
	if len(reasoning) == 0 {
		t.Fatal("no EventReasoningSummaryDelta emitted; reasoning was discarded")
	}
	if reasoning[0] != "let me think" {
		t.Fatalf("reasoning delta = %q, want %q", reasoning[0], "let me think")
	}
}

// kata 3tgv: a session that errors out on the very first LLM call (before
// any assistant turn lands) must still leave a meta.json on disk with the
// correct (zero) turn_count — file must be current, not missing or stale.
// This is the simpler shape from the kata report: USER_INPUT in transcript,
// no completed assistant exchanges, turn_count=0 on disk.
func TestSession_StreamErrorFlushesMetaJSON_FirstTurn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := &streamingAdapter{
		name: "openai",
		streamScript: func(st *llm.ChanStream) {
			// Send nothing and close: surfaces a retryable StreamError.
		},
	}
	c.Register(f)

	policy := llm.RetryPolicy{MaxRetries: 0}
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:       dir,
		LLMRetryPolicy: &policy,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	drainEvents(sess)

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hi", nil); err == nil {
		t.Fatal("expected stream-ended error")
	}
	sessID := sess.ID()
	sess.Close()

	meta, err := schema.LoadSessionMeta(dir, sessID)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	if meta.TurnCount != 0 {
		t.Fatalf("turn_count after first-turn stream error: got %d want 0", meta.TurnCount)
	}
}

// kata 3tgv: after one successful turn (turn_count=1) followed by a turn that
// errors out, meta.json must reflect turn_count=1, not 0 and not a stale
// missing-file. This covers the case where modelResponses has already been
// bumped by happy-path autosaves and the error path must preserve that.
func TestSession_StreamErrorFlushesMetaJSON_AfterHappyTurn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	var streamCallCount int
	var streamMu sync.Mutex
	commCall := communicateCall("c1", "first reply")
	f := &streamingAdapter{
		name: "openai",
		streamScript: func(st *llm.ChanStream) {
			streamMu.Lock()
			n := streamCallCount
			streamCallCount++
			streamMu.Unlock()
			if n == 0 {
				// Turn 1: model calls communicate (end_turn=true) and finishes.
				st.Send(llm.StreamEvent{Type: llm.StreamEventStreamStart})
				st.Send(llm.StreamEvent{
					Type: llm.StreamEventToolCallStart,
					ToolCall: &llm.ToolCallData{
						ID:   commCall.ID,
						Name: commCall.Name,
						Type: "function",
					},
				})
				st.Send(llm.StreamEvent{
					Type: llm.StreamEventToolCallDelta,
					ToolCall: &llm.ToolCallData{
						ID:        commCall.ID,
						Arguments: commCall.Arguments,
					},
				})
				st.Send(llm.StreamEvent{
					Type:     llm.StreamEventToolCallEnd,
					ToolCall: &commCall,
				})
				finish := llm.FinishReason{Reason: llm.FinishReasonToolCalls}
				st.Send(llm.StreamEvent{Type: llm.StreamEventFinish, FinishReason: &finish})
				return
			}
			// Turn 2: send nothing → stream-ended error.
		},
	}
	c.Register(f)

	policy := llm.RetryPolicy{MaxRetries: 0}
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:       dir,
		LLMRetryPolicy: &policy,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	drainEvents(sess)

	ctx := tripwireCtx(t)

	// Turn 1: happy path → completed assistant turn, turn_count → 1.
	if _, err := sess.ProcessInput(ctx, "hi", nil); err != nil {
		t.Fatalf("turn 1 ProcessInput: %v", err)
	}
	sessID := sess.ID()
	meta, err := schema.LoadSessionMeta(dir, sessID)
	if err != nil {
		t.Fatalf("LoadSessionMeta after turn 1: %v", err)
	}
	if meta.TurnCount != 1 {
		t.Fatalf("turn_count after happy turn 1: got %d want 1", meta.TurnCount)
	}

	// Turn 2: stream-ended error. meta.json must remain at 1 (the prior
	// completed exchange), not stale-zero, not missing.
	if _, err := sess.ProcessInput(ctx, "and again", nil); err == nil {
		t.Fatal("turn 2: expected stream-ended error")
	}
	sess.Close()

	meta, err = schema.LoadSessionMeta(dir, sessID)
	if err != nil {
		t.Fatalf("LoadSessionMeta after error turn: %v", err)
	}
	if meta.TurnCount != 1 {
		t.Fatalf("turn_count after error turn: got %d want 1 (prior happy turn must be preserved)", meta.TurnCount)
	}
}

// kata ztne: when the model returns empty responses repeatedly until the
// retry budget exhausts, processOneInput returns an emptyResponseExhaustedError.
// The deferred flush at the top of processOneInput must flush meta.json so
// turn_count reflects the in-memory modelResponses bumps from each empty
// retry.
func TestSession_EmptyResponseExhaustedFlushesMeta(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	// Each empty response increments modelResponses (the loop bumps it before
	// retrying). After turn.MaxEmptyRetries=3 consecutive empties, the loop returns
	// emptyResponseExhaustedError. modelResponses ends at 4 (1 initial + 3 retries).
	emptyStep := func(req llm.Request) llm.Response {
		return llm.Response{
			Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{}},
		}
	}
	f := newFakeAdapter("openai", agenttest.RepeatSteps(emptyStep, 6)...)
	c.Register(f)

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}), withStateDir(dir))
	drainEvents(sess)

	ctx := tripwireCtx(t)
	_, err := sess.ProcessInput(ctx, "hi", nil)
	if err == nil || !errors.Is(err, errEmptyResponseExhausted) {
		t.Fatalf("expected emptyResponseExhaustedError, got %v", err)
	}
	sessID := sess.ID()
	sess.Close()

	meta, err := schema.LoadSessionMeta(dir, sessID)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	// Each empty response (initial + 3 retries) bumps modelResponses, then
	// the loop hits the exhausted exit. meta.json must reflect exactly
	// turn.MaxEmptyRetries+1 rounds.
	if want := turn.MaxEmptyRetries + 1; meta.TurnCount != want {
		t.Fatalf("turn_count after empty-response exhaustion: got %d, want %d (1 initial + turn.MaxEmptyRetries retries)", meta.TurnCount, want)
	}
}

// kata ztne: when the model returns bare text (no tool call) repeatedly until
// the retry budget exhausts, processOneInput returns a
// bareTextWithoutResultToolError. The deferred flush must persist meta.json.
func TestSession_BareTextWithoutResultToolFlushesMeta(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	bareStep := func(req llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("bare text without tool")}
	}
	f := newFakeAdapter("openai", agenttest.RepeatSteps(bareStep, 5)...)
	c.Register(f)

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}), withStateDir(dir))
	drainEvents(sess)

	ctx := tripwireCtx(t)
	_, err := sess.ProcessInput(ctx, "hi", nil)
	if err == nil || !errors.Is(err, errBareTextWithoutResultTool) {
		t.Fatalf("expected bareTextWithoutResultToolError, got %v", err)
	}
	sessID := sess.ID()
	sess.Close()

	meta, err := schema.LoadSessionMeta(dir, sessID)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	if want := turn.MaxBareTextRetries + 1; meta.TurnCount != want {
		t.Fatalf("turn_count after bare-text exhaustion: got %d, want %d (1 initial + turn.MaxBareTextRetries retries)", meta.TurnCount, want)
	}
}

// kata ztne: when MaxToolRoundsPerInput is reached, processOneInput returns
// typed exhaustion. The deferred flush must run.
// With MaxToolRoundsPerInput=1, after one round the loop exits without ever
// hitting the happy-path autosave at the end of the round (no communicate
// delivery). meta.json must still reflect the bumped modelResponses.
func TestSession_MaxToolRoundsExitFlushesMeta(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	// Always return a non-communicate tool call — the model never delivers,
	// so the loop runs until MaxToolRoundsPerInput is hit.
	toolStep := func(req llm.Request) llm.Response {
		return llm.Response{
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
						ID:        "t1",
						Name:      "my_loop_tool",
						Arguments: json.RawMessage(`{}`),
						Type:      "function",
					}},
				},
			},
		}
	}
	f := newFakeAdapter("openai", agenttest.RepeatSteps(toolStep, 3)...)
	c.Register(f)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:              dir,
		MaxToolRoundsPerInput: 1,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	sess.registerTool("my_loop_tool", "loops forever", map[string]any{"type": "object"}, func(ctx context.Context, args any) (any, error) {
		return "ok", nil
	})
	drainEvents(sess)

	ctx := tripwireCtx(t)
	_, err = sess.ProcessInput(ctx, "hi", nil)
	requireBudgetExhaustion(t, err, exhaustedBudgetToolRounds, 1, true)
	sessID := sess.ID()
	sess.Close()

	meta, err := schema.LoadSessionMeta(dir, sessID)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	if meta.TurnCount != 1 {
		t.Fatalf("turn_count after MaxToolRoundsPerInput=1 exit: got %d, want 1 (exactly one LLM round ran)", meta.TurnCount)
	}
}

// kata ztne: when ctx is cancelled mid-turn, processOneInput returns
// ctx.Err(). The deferred flush must persist meta.json. We trigger
// cancellation by passing a ctx that's already cancelled before the LLM
// call — the per-round ctx.Done() check on line ~1607 returns first.
// modelResponses stays at 0, but meta.json must still be written so a
// resumed-session reader sees a current snapshot, not a stale one.
func TestSession_CtxCancellationFlushesMeta(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	// First turn: completes happily, bumping modelResponses to 1 and writing
	// meta.json. Second turn: ctx is cancelled before the LLM call, exit via
	// ctx.Done(). Without the deferred flush this exit path skips
	// maybeAutoSave entirely.
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("hi back") })
	c.Register(f)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir: dir,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	drainEvents(sess)

	// Happy turn 1.
	ctx1 := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx1, "hi", nil); err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	sessID := sess.ID()

	// Delete meta.json so we can detect whether the cancellation path
	// re-writes it. (If it doesn't, LoadSessionMeta will fail.)
	metaPath := filepath.Join(dir, "sessions", sessID+".meta.json")
	if err := os.Remove(metaPath); err != nil {
		t.Fatalf("remove meta.json: %v", err)
	}

	// Turn 2: pre-cancelled ctx.
	ctx2, cancel2 := context.WithCancel(context.Background())
	cancel2()
	if _, err := sess.ProcessInput(ctx2, "again", nil); err == nil {
		t.Fatal("expected ctx.Canceled error")
	}
	sess.Close()

	// Deferred flush must have re-created meta.json.
	if _, err := os.Stat(metaPath); err != nil {
		t.Fatalf("meta.json missing after ctx cancellation: %v", err)
	}
	meta, err := schema.LoadSessionMeta(dir, sessID)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	// Must reflect turn 1's completed exchange (modelResponses=1), not be
	// missing.
	if meta.TurnCount != 1 {
		t.Fatalf("turn_count after ctx cancel: got %d want 1", meta.TurnCount)
	}
}

// kata ztne: when a tool handler panics, processOneInput must (a) flush
// meta.json via the deferred recover, and (b) let the panic propagate.
func TestSession_PanicFlushesMeta(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	// Model issues one tool call to a panicking tool. The panic propagates
	// up through execTool → processOneInput, where our recover catches it,
	// flushes meta.json, and re-panics.
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return llm.Response{
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
						ID:        "p1",
						Name:      "boom_tool",
						Arguments: json.RawMessage(`{}`),
						Type:      "function",
					}},
				},
			},
		}
	})
	c.Register(f)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir: dir,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	sess.registerTool("boom_tool", "panics on call", map[string]any{"type": "object"}, func(ctx context.Context, args any) (any, error) {
		panic("ztne kata test panic")
	})
	drainEvents(sess)

	sessID := sess.ID()
	// Delete the initial meta.json so we can detect the panic-path flush.
	metaPath := filepath.Join(dir, "sessions", sessID+".meta.json")
	if err := os.Remove(metaPath); err != nil {
		t.Fatalf("remove meta.json: %v", err)
	}

	// Call ProcessInput inside a recover to catch the re-panic.
	var panicked any
	func() {
		defer func() {
			panicked = recover()
		}()
		ctx := tripwireCtx(t)
		_, _ = sess.ProcessInput(ctx, "hi", nil)
	}()
	if panicked == nil {
		t.Fatal("expected panic to propagate through ProcessInput")
	}
	if !strings.Contains(fmt.Sprint(panicked), "ztne kata test panic") {
		t.Fatalf("unexpected panic value: %v", panicked)
	}
	sess.Close()

	// Deferred recover must have flushed meta.json before re-panicking.
	if _, err := os.Stat(metaPath); err != nil {
		t.Fatalf("meta.json missing after panic: %v", err)
	}
	meta, err := schema.LoadSessionMeta(dir, sessID)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	// modelResponses bumps after the LLM response is processed (before
	// tool exec, which is where the panic happens). turn_count >= 1.
	if meta.TurnCount < 1 {
		t.Fatalf("turn_count after panic: got %d want >=1", meta.TurnCount)
	}
}

func TestStreamUnavailableIgnoresPlainTextUnsupportedMessages(t *testing.T) {
	t.Parallel()
	if !streamUnavailable(errStreamUnavailable) {
		t.Fatal("expected internal sentinel to mark stream unavailable")
	}
	if !streamUnavailable(llm.ErrStreamUnsupported) {
		t.Fatal("expected LLM sentinel to mark stream unavailable")
	}
	if streamUnavailable(errors.New("provider returned: streaming not supported for this request")) {
		t.Fatal("plain error text should not mark stream unavailable")
	}
}

func TestSession_ProviderAbortKeepsSessionIdle(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(newFakeErrAdapter("openai", []func(req llm.Request) (llm.Response, error){
		func(req llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.NewAbortError("user canceled", nil)
		},
	}))

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))

	_, err := sess.ProcessInput(context.Background(), "cancel", nil)
	if err == nil {
		t.Fatal("expected abort error")
	}
	if _, ok := errors.AsType[*llm.AbortError](err); !ok {
		t.Fatalf("err=%T %v, want AbortError", err, err)
	}
	if got := sess.State(); got != SessionIdle {
		t.Fatalf("state=%s, want %s", got, SessionIdle)
	}
}

func TestSession_PauseTurn_ContinuesLoop(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		// First call: return pause_turn (model needs more time for search)
		return llm.Response{
			Message: llm.Message{
				Role:    llm.RoleAssistant,
				Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "Searching..."}},
			},
			Finish: llm.FinishReason{Reason: llm.FinishReasonPauseTurn, Raw: "pause_turn"},
			Usage:  llm.Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
		}
	}, func(req llm.Request) llm.Response {
		// Second call: return final answer
		return wrapCommunicateResponse(llm.Response{
			Message: llm.Message{
				Role:    llm.RoleAssistant,
				Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "Here is the answer."}},
			},
			Finish: llm.FinishReason{Reason: "stop"},
			Usage:  llm.Usage{InputTokens: 20, OutputTokens: 10, TotalTokens: 30},
		})
	})
	c.Register(f)

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))

	ctx := tripwireCtx(t)
	result, err := sess.ProcessInput(ctx, "search for something", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	reqs := f.Requests()
	if len(reqs) != 2 {
		t.Fatalf("expected 2 LLM calls, got %d", len(reqs))
	}
	if !strings.Contains(result, "Here is the answer.") {
		t.Fatalf("result: %q", result)
	}
}

func TestSession_PauseTurn_DoesNotCountAsToolRound(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	// Return 3 pause_turns, then a final stop. With MaxToolRoundsPerInput=2,
	// this should succeed because pause_turns are not counted.
	callNum := 0
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		callNum++
		return llm.Response{
			Model:   "gpt-5.2",
			Message: llm.Assistant("searching..."),
			Finish:  llm.FinishReason{Reason: llm.FinishReasonPauseTurn, Raw: "pause_turn"},
		}
	}, func(req llm.Request) llm.Response {
		callNum++
		return llm.Response{
			Model:   "gpt-5.2",
			Message: llm.Assistant("still searching..."),
			Finish:  llm.FinishReason{Reason: llm.FinishReasonPauseTurn, Raw: "pause_turn"},
		}
	}, func(req llm.Request) llm.Response {
		callNum++
		return llm.Response{
			Model:   "gpt-5.2",
			Message: llm.Assistant("more searching..."),
			Finish:  llm.FinishReason{Reason: llm.FinishReasonPauseTurn, Raw: "pause_turn"},
		}
	}, func(req llm.Request) llm.Response {
		callNum++
		return wrapCommunicateResponse(llm.Response{
			Model:   "gpt-5.2",
			Message: llm.Assistant("here is the answer"),
			Finish:  llm.FinishReason{Reason: "stop"},
		})
	})
	c.Register(f)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		MaxToolRoundsPerInput: 2, // Only 2 real rounds allowed.
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	ctx := tripwireCtx(t)
	result, err := sess.ProcessInput(ctx, "search for something", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	if !strings.Contains(result, "here is the answer") {
		t.Fatalf("expected final answer in result, got: %q", result)
	}
	// All 4 LLM calls should have been made (3 pause_turns + 1 stop).
	reqs := f.Requests()
	if len(reqs) != 4 {
		t.Fatalf("expected 4 LLM calls (3 pause_turns + 1 stop), got %d", len(reqs))
	}
}

// A provider that answers pause_turn every time must not keep one input turn
// alive forever. Pauses still refund their tool round, but a consecutive chain
// is bounded by its own budget and surfaces as resumable exhaustion. The script
// outlasts the budget, so the budget is what ends the turn.
func TestSession_PauseTurn_ConsecutiveBudget(t *testing.T) {
	t.Parallel()
	var calls int
	responder := func(llm.Request) llm.Response {
		calls++
		if calls > 2*turn.MaxServerContinuations {
			return agenttest.CommunicateResponse(true, "done")
		}
		return llm.Response{
			Model:   "gpt-5.2",
			Message: llm.Assistant("still searching..."),
			Finish:  llm.FinishReason{Reason: llm.FinishReasonPauseTurn, Raw: "pause_turn"},
		}
	}
	sess, adapter, _ := newBudgetSession(t, SessionConfig{MaxToolRoundsPerInput: 2}, responder)

	_, err := sess.processInputKindWithProvenance(context.Background(), "search for something", nil, EntryUserInput, nil)
	requireBudgetExhaustion(t, err, exhaustedBudgetServerContinuations, turn.MaxServerContinuations, true)
	if got := len(adapter.Requests()); got != turn.MaxServerContinuations {
		t.Fatalf("model requests = %d, want the %d-call consecutive-pause budget", got, turn.MaxServerContinuations)
	}
}

// Pause-budget exhaustion is a terminal turn failure a returning client can see,
// so it must be persisted as a TURN_FAILURE whose structured cause carries the
// typed exhaustion reason, not only returned to the in-process caller.
func TestSession_PauseTurn_ExhaustionPersistsTurnFailure(t *testing.T) {
	t.Parallel()
	var calls int
	responder := func(llm.Request) llm.Response {
		calls++
		if calls > 2*turn.MaxServerContinuations {
			return agenttest.CommunicateResponse(true, "done")
		}
		return llm.Response{
			Model:   "gpt-5.2",
			Message: llm.Assistant("searching..."),
			Finish:  llm.FinishReason{Reason: llm.FinishReasonPauseTurn, Raw: "pause_turn"},
		}
	}
	sess, _, _ := newBudgetSession(t, SessionConfig{MaxToolRoundsPerInput: 2}, responder)

	_, err := sess.processInputKindWithProvenance(context.Background(), "search for something", nil, EntryUserInput, nil)
	exhausted := requireBudgetExhaustion(t, err, exhaustedBudgetServerContinuations, turn.MaxServerContinuations, true)

	for _, turn := range budgetHistory(sess) {
		if turn.Kind == schema.TurnFailure && turn.Error != nil &&
			turn.Error.Cause != nil && turn.Error.Cause.Kind == exhausted.reason() {
			return
		}
	}
	t.Fatalf("pause-budget exhaustion persisted no %s carrying cause kind %q", schema.TurnFailure, exhausted.reason())
}

// A pause_turn response can carry only server-side tool blocks (a web search in
// progress) and no text or client tool calls. That response is the provider's
// partial state, so it must stay in history for the continuation to see; the
// generic no-content classification would otherwise drop it.
func TestSession_PauseTurn_KeepsServerToolStateInHistory(t *testing.T) {
	t.Parallel()
	var calls int
	responder := func(llm.Request) llm.Response {
		calls++
		if calls == 1 {
			return llm.Response{
				Model: "gpt-5.2",
				Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{
					Kind:      llm.ContentWebSearch,
					WebSearch: &llm.WebSearchData{Query: "searching"},
				}}},
				Finish: llm.FinishReason{Reason: llm.FinishReasonPauseTurn, Raw: "pause_turn"},
			}
		}
		return agenttest.CommunicateResponse(true, "done")
	}
	sess, _, _ := newBudgetSession(t, SessionConfig{MaxToolRoundsPerInput: 2}, responder)

	if _, err := sess.processInputKindWithProvenance(context.Background(), "search for something", nil, EntryUserInput, nil); err != nil {
		t.Fatalf("process input: %v", err)
	}
	for _, turn := range budgetHistory(sess) {
		for _, part := range turn.Message.Content {
			if part.Kind == llm.ContentWebSearch {
				return
			}
		}
	}
	t.Fatal("the pause_turn response's server-tool state was dropped from history")
}

// The issue requires cancellation during a pause chain to end the turn as a
// cancellation, not as the server-continuation budget.
func TestSession_PauseTurn_CancellationDuringChain(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls int
	responder := func(llm.Request) llm.Response {
		calls++
		if calls == 3 {
			cancel()
		}
		return llm.Response{
			Model:   "gpt-5.2",
			Message: llm.Assistant("searching..."),
			Finish:  llm.FinishReason{Reason: llm.FinishReasonPauseTurn, Raw: "pause_turn"},
		}
	}
	sess, adapter, _ := newBudgetSession(t, SessionConfig{MaxToolRoundsPerInput: 2}, responder)

	_, err := sess.processInputKindWithProvenance(ctx, "search for something", nil, EntryUserInput, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("pause-chain cancellation error = %v, want context.Canceled", err)
	}
	if _, exhausted := budgetExhaustionFromError(err); exhausted {
		t.Fatal("cancellation during a pause chain was reported as budget exhaustion")
	}
	if got := len(adapter.Requests()); got >= turn.MaxServerContinuations {
		t.Fatalf("cancellation made %d requests, want it to stop the chain before the budget", got)
	}
}

// A non-pause round breaks the consecutive chain: two short pause chains whose
// total exceeds the budget must not exhaust it.
func TestSession_PauseTurn_NonPauseRoundResetsBudget(t *testing.T) {
	t.Parallel()
	pause := func() llm.Response {
		return llm.Response{
			Model:   "gpt-5.2",
			Message: llm.Assistant("searching..."),
			Finish:  llm.FinishReason{Reason: llm.FinishReasonPauseTurn, Raw: "pause_turn"},
		}
	}
	var calls int
	responder := func(llm.Request) llm.Response {
		calls++
		switch {
		case calls <= 6, calls >= 8 && calls <= 13:
			return pause()
		case calls == 7:
			return agenttest.CommunicateResponse(false, "still working")
		default:
			return agenttest.CommunicateResponse(true, "done")
		}
	}
	sess, adapter, _ := newBudgetSession(t, SessionConfig{MaxToolRoundsPerInput: 2}, responder)

	if _, err := sess.processInputKindWithProvenance(context.Background(), "search for something", nil, EntryUserInput, nil); err != nil {
		t.Fatalf("two short pause chains: %v", err)
	}
	if got := len(adapter.Requests()); got != 14 {
		t.Fatalf("model requests = %d, want 14 (12 pauses in two chains plus two rounds)", got)
	}
}

func TestSession_AssistantTextStart_IncludesModel(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return wrapCommunicateResponse(llm.Response{
			Model:   "test-model-42",
			Message: llm.Assistant("hello"),
		})
	}))

	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test-model-42")), withDir(dir), withConfig(SessionConfig{}))

	collect := drainEvents(sess)

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hi", nil); err != nil {
		t.Fatal(err)
	}
	sess.Close()
	evs := collect()

	var found *events.SessionEvent
	for i, ev := range evs {
		if ev.Kind == events.EventAssistantTextStart {
			found = &evs[i]
			break
		}
	}
	if found == nil {
		t.Fatal("no ASSISTANT_TEXT_START event found")
	}
	d, ok := found.Data.(events.AssistantTextStartData)
	if !ok || d.Model != "test-model-42" {
		t.Fatalf("expected model 'test-model-42' in ASSISTANT_TEXT_START, got: %v", found.Data)
	}
}

func TestSession_StreamsCommunicateToolArgumentsAsAssistantDeltas(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	comm := communicateCall("c1", "Hello")
	f := &streamingAdapter{
		name:           "openai",
		completeResult: agenttest.ToolCallResponse(comm),
		streamScript: func(st *llm.ChanStream) {
			st.Send(llm.StreamEvent{Type: llm.StreamEventStreamStart})
			st.Send(llm.StreamEvent{
				Type: llm.StreamEventToolCallStart,
				ToolCall: &llm.ToolCallData{
					ID:   "c1",
					Name: "communicate",
					Type: "function",
				},
			})
			st.Send(llm.StreamEvent{
				Type: llm.StreamEventToolCallDelta,
				ToolCall: &llm.ToolCallData{
					ID:        "c1",
					Arguments: json.RawMessage(`{"content":"Hel`),
				},
			})
			st.Send(llm.StreamEvent{
				Type: llm.StreamEventToolCallDelta,
				ToolCall: &llm.ToolCallData{
					ID:        "c1",
					Arguments: json.RawMessage(`lo","next":"send_and_end_turn","output":{"message":"","data":{},"artifacts":[]}}`),
				},
			})
			st.Send(llm.StreamEvent{
				Type:     llm.StreamEventToolCallEnd,
				ToolCall: &comm,
			})
			finish := llm.FinishReason{Reason: llm.FinishReasonToolCalls}
			st.Send(llm.StreamEvent{Type: llm.StreamEventFinish, FinishReason: &finish})
		},
	}
	c.Register(f)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	collect := drainEvents(sess)

	ctx := tripwireCtx(t)
	out, err := sess.ProcessInput(ctx, "hi", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()
	evs := collect()

	if out != "Hello" {
		t.Fatalf("ProcessInput output = %q, want Hello", out)
	}
	completeCalls, streamCalls := f.Counts()
	if completeCalls != 0 || streamCalls != 1 {
		t.Fatalf("model calls: complete=%d stream=%d, want complete=0 stream=1", completeCalls, streamCalls)
	}

	var deltas []string
	for _, ev := range evs {
		if ev.Kind != events.EventCommunicatePreviewDelta {
			continue
		}
		data, ok := ev.Data.(events.CommunicatePreviewDeltaData)
		if !ok {
			t.Fatalf("COMMUNICATE_PREVIEW_DELTA data type = %T", ev.Data)
		}
		if data.CallID != "c1" {
			t.Fatalf("preview call id = %q, want c1", data.CallID)
		}
		deltas = append(deltas, data.Delta)
	}
	if strings.Join(deltas, "") != "Hello" {
		t.Fatalf("assistant deltas = %q, want chunks composing Hello; events=%v", deltas, evs)
	}
	if len(deltas) < 2 {
		t.Fatalf("assistant deltas = %q, want multiple streamed chunks", deltas)
	}
}

func TestAssistantTextEnd_EnrichedData(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	reasoningTokens := 42
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return wrapCommunicateResponse(llm.Response{
			Model:  "gpt-5.2",
			Finish: llm.FinishReason{Reason: "stop"},
			Usage: llm.Usage{
				InputTokens:     100,
				OutputTokens:    50,
				TotalTokens:     150,
				ReasoningTokens: &reasoningTokens,
			},
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "let me think about this"}},
					{Kind: llm.ContentText, Text: "here is my answer"},
				},
			},
		})
	}))

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))

	// Collect events.
	collect := drainEvents(sess)

	ctx := tripwireCtx(t)

	_, err := sess.ProcessInput(ctx, "test", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()
	evs := collect()

	// Find the ASSISTANT_TEXT_END event.
	var found *events.SessionEvent
	for i, ev := range evs {
		if ev.Kind == events.EventAssistantTextEnd {
			found = &evs[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("no ASSISTANT_TEXT_END event found; events: %v", evs)
	}

	// Type-assert to the typed payload struct.
	endData, ok := found.Data.(events.AssistantTextEndData)
	if !ok {
		t.Fatalf("expected AssistantTextEndData, got %T", found.Data)
	}

	// Verify text.
	if endData.Text != "here is my answer" {
		t.Fatalf("text: got %q want %q", endData.Text, "here is my answer")
	}

	// Verify reasoning.
	if endData.Reasoning != "let me think about this" {
		t.Fatalf("reasoning: got %q want %q", endData.Reasoning, "let me think about this")
	}

	// Verify finish_reason.
	if endData.FinishReason != "stop" {
		t.Fatalf("finish_reason: got %q want %q", endData.FinishReason, "stop")
	}

	// Verify model.
	if endData.Model != "gpt-5.2" {
		t.Fatalf("model: got %q want %q", endData.Model, "gpt-5.2")
	}

	// Verify provider: with Model it names the instance/model reference the
	// round's cost resolves from (spec §7.5).
	if endData.Provider != "openai" {
		t.Fatalf("provider: got %q want %q", endData.Provider, "openai")
	}

	// Verify usage is present and has expected values.
	usage := endData.Usage
	if usage.InputTokens != 100 {
		t.Fatalf("usage.input_tokens: got %d want 100", usage.InputTokens)
	}
	if usage.OutputTokens != 50 {
		t.Fatalf("usage.output_tokens: got %d want 50", usage.OutputTokens)
	}
	if usage.ReasoningTokens == nil || *usage.ReasoningTokens != 42 {
		t.Fatalf("usage.reasoning_tokens: got %v want 42", usage.ReasoningTokens)
	}
}

// kata 4zn8: a rate limit rejected at stream open produces no partial output,
// so the only retry-triggered event evener had (EventAssistantTextReset, gated on
// partial) never fires. The session went silent for the whole retry chain and a
// 429 storm was indistinguishable from a hang. Each retry must announce itself
// on the event bus with the attempt number, the wait, and why.
func TestSession_EmitsRetryEventWhenRateLimitedAtStreamOpen(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := &streamingAdapter{
		name:      "openai",
		streamErr: llm.ErrorFromHTTPStatus("openai", 429, "rate limit exceeded", nil, nil),
	}
	c.Register(f)

	var mu sync.Mutex
	var retries []events.ModelRetryData
	done := make(chan struct{})

	noSleep := func(context.Context, time.Duration) error { return nil }
	policy := llm.RetryPolicy{MaxRetries: 2, BaseDelay: time.Millisecond, MaxDelay: time.Second}
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		LLMRetryPolicy: &policy,
		LLMSleep:       noSleep,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	go func() {
		defer close(done)
		for ev := range sess.Events() {
			if ev.Kind == events.EventModelRetry {
				mu.Lock()
				retries = append(retries, ev.Data.(events.ModelRetryData))
				mu.Unlock()
			}
		}
	}()

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hi", nil); err == nil {
		t.Fatal("expected failure after exhausting the retry budget")
	}
	sess.Close()
	<-done

	mu.Lock()
	got := append([]events.ModelRetryData(nil), retries...)
	mu.Unlock()

	// One event before each of the 2 retries; the initial attempt is not a retry.
	if len(got) != 2 {
		t.Fatalf("model-retry events = %d, want 2 (one before each retry)", len(got))
	}
	for i, ev := range got {
		wantAttempt := i + 1
		if ev.Attempt != wantAttempt {
			t.Errorf("event %d: Attempt = %d, want %d", i, ev.Attempt, wantAttempt)
		}
		if ev.MaxAttempts != 3 {
			t.Errorf("event %d: MaxAttempts = %d, want 3 (1 initial + 2 retries)", i, ev.MaxAttempts)
		}
		if ev.ErrorClass != "rate_limit" {
			t.Errorf("event %d: ErrorClass = %q, want %q", i, ev.ErrorClass, "rate_limit")
		}
		if ev.StatusCode != http.StatusTooManyRequests {
			t.Errorf("event %d: StatusCode = %d, want 429", i, ev.StatusCode)
		}
		// The wait is the whole point of the event: a reader has to be able to
		// tell "back in 32s" from "wedged".
		if ev.DelayMS <= 0 {
			t.Errorf("event %d: DelayMS = %d, want a positive wait", i, ev.DelayMS)
		}
	}
}

// TestProjectThinkingForTarget_OpenAIChat_StripsPriorAndInFlight covers both
// halves of the replay: a completed prior turn and the in-flight turn's own
// earlier round. The in-flight exemption belongs to the N4 provenance rules;
// the chat drop is a target policy and applies to every replayed message.
func TestProjectThinkingForTarget_OpenAIChat_StripsPriorAndInFlight(t *testing.T) {
	t.Parallel()
	turns := []schema.Turn{
		assistantThinkingTurn("work", "kimi-k2", "kimi-k2"),
		assistantThinkingTurn("work", "kimi-k2", "kimi-k2"),
	}
	expanded := replay.Expand(turns, replay.Scope{
		Instance: "work", Model: "kimi-k2", Protocol: registry.ProtocolOpenAIChat,
		Boundaries: replay.Boundaries{InFlight: 1}, ProtocolOf: replayProtocolOf,
	})
	if !hasContentKind(expanded, llm.ContentThinking) {
		t.Fatal("test premise: replay.Expand must preserve thinking before target projection")
	}
	out := replay.ProjectThinkingForTarget(nonReasoningProfile(t, "tiny-chat"), expanded)
	if hasContentKind(out, llm.ContentThinking) {
		t.Fatal("chat target replayed assistant thinking; the wire carries no continuation state in it")
	}
	if !hasContentKind(out, llm.ContentText) {
		t.Fatal("answer text must survive the thinking drop")
	}
	if got := len(out); got != len(turns) {
		t.Fatalf("projected messages = %d, want %d: the drop must not remove whole turns", got, len(turns))
	}
}

// TestDropsReplayedThinking pins which targets take replayed thinking.
func TestDropsReplayedThinking(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		profile *provider.Profile
		want    bool
	}{
		{"openai-chat", newOpenAICompatProfile("kimi", "kimi-k3", 0), false},
		{"openai-chat reasoning false", nonReasoningProfile(t, "tiny-chat"), true},
		{"openai-chat thinking_as_text", reasoningProfile("glm-5.3", registry.Caps{ThinkingAsText: new(true)}), false},
		{"anthropic", newAnthropicProfile("claude-opus-4-6"), false},
		{"openai-responses", NewOpenAIProfile("gpt-5.2"), false},
		{"google", newGeminiProfile("gemini-3-pro"), false},
		{"nil", nil, false},
	}
	for _, tc := range cases {
		if got := replay.DropsReplayedThinking(tc.profile); got != tc.want {
			t.Errorf("replay.DropsReplayedThinking(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestSession_ChatTargetRequestCarriesNoReplayedThinking drives one real turn
// and asserts the recorded request drops thinking but keeps the answer text.
func TestSession_ChatTargetRequestCarriesNoReplayedThinking(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("lunaroute", func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c1", "ok")) })
	sess := newSession(t, withProfile(nonReasoningProfile(t, "tiny-chat")), withAdapter(adapter))
	sess.appendTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
		{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "old chain of thought"}},
		{Kind: llm.ContentText, Text: "old answer"},
	}})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "continue", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) == 0 {
		t.Fatal("no provider request recorded")
	}
	req := reqs[len(reqs)-1]
	if hasContentKind(req.Messages, llm.ContentThinking) {
		t.Fatal("chat provider request carried replayed thinking")
	}
	if !hasContentKind(req.Messages, llm.ContentText) {
		t.Fatal("chat provider request lost the answer text")
	}
}

// TestProjectThinkingForTarget_OpenAIChat_KeepsEncryptedDetails pins the
// continuation-state exception: an OpenRouter-style reasoning_details array is
// not display text. The chat adapter must round-trip it, so the part survives
// replay.ProjectThinkingForTarget with only its text cleared. (A signature-bearing
// item that needs the text is the next test's case.)
func TestProjectThinkingForTarget_OpenAIChat_KeepsEncryptedDetails(t *testing.T) {
	t.Parallel()
	const compat = `[{"type":"reasoning.encrypted","data":"abc"}]`
	turns := []schema.Turn{{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
		{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "display reasoning", EncryptedContent: compat}},
		{Kind: llm.ContentText, Text: "answer"},
	}}}}
	expanded := replay.Expand(turns, replay.Scope{
		Instance: "work", Model: "kimi-k2", Protocol: registry.ProtocolOpenAIChat,
		Boundaries: replay.Boundaries{InFlight: len(turns)}, ProtocolOf: replayProtocolOf,
	})
	out := replay.ProjectThinkingForTarget(nonReasoningProfile(t, "tiny-chat"), expanded)
	for _, m := range out {
		for _, p := range m.Content {
			if p.Kind != llm.ContentThinking {
				continue
			}
			if p.Thinking == nil || p.Thinking.EncryptedContent != compat {
				t.Fatalf("encrypted reasoning_details did not round-trip: %+v", p.Thinking)
			}
			if p.Thinking.Text != "" {
				t.Fatalf("display reasoning rode with the encrypted detail: %q", p.Thinking.Text)
			}
			return
		}
	}
	t.Fatal("the encrypted reasoning_details part was dropped; the chat adapter needs it for continuation")
}

// TestProjectThinkingForTarget_OpenAIChat_SignatureItemKeepsItsText covers the signed
// variant: when the reasoning_details array carries a reasoning.text item with
// an empty text field, ThinkingData.Text is the text the builder merges into
// that signed item, so replay.ProjectThinkingForTarget must keep it.
func TestProjectThinkingForTarget_OpenAIChat_SignatureItemKeepsItsText(t *testing.T) {
	t.Parallel()
	const compat = `[{"type":"reasoning.text","text":"","signature":"sig"}]`
	turns := []schema.Turn{{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
		{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "signed reasoning", EncryptedContent: compat}},
		{Kind: llm.ContentText, Text: "answer"},
	}}}}
	expanded := replay.Expand(turns, replay.Scope{
		Instance: "work", Model: "kimi-k2", Protocol: registry.ProtocolOpenAIChat,
		Boundaries: replay.Boundaries{InFlight: len(turns)}, ProtocolOf: replayProtocolOf,
	})
	out := replay.ProjectThinkingForTarget(nonReasoningProfile(t, "tiny-chat"), expanded)
	for _, m := range out {
		for _, p := range m.Content {
			if p.Kind != llm.ContentThinking {
				continue
			}
			if p.Thinking == nil || p.Thinking.Text != "signed reasoning" || p.Thinking.EncryptedContent != compat {
				t.Fatalf("signature item lost the text it needs: %+v", p.Thinking)
			}
			return
		}
	}
	t.Fatal("the signature-bearing part was dropped")
}

// TestFallbackContinuationKeepsThinkingForTheFallbackPolicy pins the projection:
// a reasoning = false chat primary still feeds the Anthropic fallback.
func TestFallbackContinuationKeepsThinkingForTheFallbackPolicy(t *testing.T) {
	t.Parallel()
	primary := provider.FromResolved(registry.Resolved{
		Instance: "gw", ModelID: "chat-primary", WireID: "chat-primary",
		Protocol: registry.ProtocolOpenAIChat, Surface: registry.SurfaceOpenAI,
		Caps: registry.Caps{Reasoning: new(false)},
	}, nil)
	fallback := provider.FromResolved(registry.Resolved{
		Instance: "gwb", ModelID: "claude-fallback", WireID: "claude-fallback",
		Protocol: registry.ProtocolAnthropic, Surface: registry.SurfaceOpenAI,
		Caps: registry.Caps{InputModalities: []string{"text", "image"}},
	}, nil)
	permErr := llm.ErrorFromHTTPStatus("gw", 404, "model not found", nil, nil)
	primaryAdapter := &agenttest.ScriptedAdapter{
		Provider:       "gw",
		FaultResponder: func(llm.Request) error { return permErr },
		Responder:      func(llm.Request) llm.Response { return agenttest.FinalResponse("unused") },
	}
	const text, signature = "signed fallback thought", "sig-abc"
	tool := llm.ToolCallData{ID: "call_unknown", Name: "no_such_tool", Arguments: []byte(`{}`)}
	var fallbackCalls int
	fallbackAdapter := &agenttest.ScriptedAdapter{
		Provider: "gwb",
		Responder: func(llm.Request) llm.Response {
			fallbackCalls++
			if fallbackCalls == 1 {
				resp := agenttest.ToolCallResponse(tool)
				resp.Message.Content = append([]llm.ContentPart{{
					Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: text, Signature: signature},
				}}, resp.Message.Content...)
				return resp
			}
			return agenttest.FinalResponse("done")
		},
	}
	sess := newSession(t,
		withProfile(primary),
		withAdapter(primaryAdapter),
		withAdapter(fallbackAdapter),
		withConfig(SessionConfig{
			ModelFallbacks: []string{"gwb/claude-fallback"},
			ResolveProfile: func(ref string) (*provider.Profile, error) {
				if ref == "gwb/claude-fallback" {
					return fallback, nil
				}
				return nil, nil
			},
			testOnly: testConfig{skipGitSnapshot: true},
		}),
	)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "go", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	fallbackReqs := fallbackAdapter.Requests()
	if len(fallbackReqs) < 2 {
		t.Fatalf("fallback requests = %d, want a tool round and its continuation", len(fallbackReqs))
	}
	if !hasSignedThinking(fallbackReqs[len(fallbackReqs)-1].Messages, text, signature) {
		t.Fatal("the fallback continuation lost the signed thinking the reasoning = false chat primary does not carry")
	}
	primaryReqs := primaryAdapter.Requests()
	if len(primaryReqs) >= 2 && hasSignedThinking(primaryReqs[len(primaryReqs)-1].Messages, text, signature) {
		t.Fatal("the chat primary received thinking its policy drops")
	}
}

func hasSignedThinking(messages []llm.Message, text, signature string) bool {
	for _, m := range messages {
		for _, p := range m.Content {
			if p.Kind == llm.ContentThinking && p.Thinking != nil &&
				p.Thinking.Text == text && p.Thinking.Signature == signature {
				return true
			}
		}
	}
	return false
}

// TestFallbackReceivesTurnsAppendedDuringSkillReload pins the fallback snapshot
// refresh: a compacted-skill reload appends instructions while the request is
// prepared, and a permanent primary failure must hand the fallback the rebuilt
// history rather than the snapshot taken before the reload (#4563 review).
func TestFallbackReceivesTurnsAppendedDuringSkillReload(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	markGitRoot(t, root)
	const reloadedMarker = "RELOAD_BODY_a71c"
	newBody := strings.Repeat(reloadedMarker+" reloaded instruction\n", 64)
	oldBody := strings.Repeat("RELOAD_OLD_5e10 stale instruction\n", 64)
	writeSkillMD(t, root, "opaque", "---\nname: opaque\ndescription: fixture\n---\n"+oldBody)
	source := filepath.Join(root, "skills", "opaque", "SKILL.md")
	var mainCalls atomic.Int32
	fallback := provider.FromResolved(registry.Resolved{
		Instance: "gwb", ModelID: "claude-fallback", WireID: "claude-fallback",
		Protocol: registry.ProtocolAnthropic, Surface: registry.SurfaceAnthropic,
		Caps: registry.Caps{InputModalities: []string{"text", "image"}},
	}, nil)
	fallbackAdapter := &agenttest.ScriptedAdapter{
		Provider:  "gwb",
		Responder: func(llm.Request) llm.Response { return agenttest.FinalResponse("fallback ok") },
	}
	s, main, _ := newReloadSession(t, root, 0,
		func(llm.Request) llm.Response {
			if mainCalls.Add(1) == 1 {
				return agenttest.ToolCallResponse(useSkillCall("skill-1", "opaque"))
			}
			return agenttest.ToolCallResponse(communicateCall("done-1", "ok"))
		},
		reloadSummaryResponder("SUMMARY_reload_fb", nil),
		withAdapter(fallbackAdapter),
		withConfig(SessionConfig{
			MaxSubagentDepth: 1, StateDir: t.TempDir(),
			ModelFallbacks: []string{"gwb/claude-fallback"},
			ResolveProfile: func(ref string) (*provider.Profile, error) {
				if ref == "gwb/claude-fallback" {
					return fallback, nil
				}
				return nil, nil
			},
		}),
	)
	var mainAttempts atomic.Int32
	main.FaultResponder = func(llm.Request) error {
		if mainAttempts.Add(1) == 3 {
			return llm.ErrorFromHTTPStatus("anthropic", 404, "model not found", nil, nil)
		}
		return nil
	}
	seedNumberedSessionHistory(t, s, 12)
	s.contextMgr.PreserveRecentTurns = 2
	if _, err := s.ProcessInput(context.Background(), "REQUEST_93d2", nil); err != nil {
		t.Fatalf("activation: %v", err)
	}
	if lifecycleInventory(s)["opaque"].Ordinary == nil {
		t.Fatal("test premise: the activation recorded no ordinary skill inventory")
	}
	foldWithReloadSelection(t, s, schema.SkillReloadSelection{State: "valid", Names: []string{"opaque"}})
	if handoffs := pendingHandoffsSnapshot(s); len(handoffs) == 0 {
		t.Fatal("test premise: the fold published no reload handoff")
	}
	if err := os.WriteFile(source, []byte("---\nname: opaque\ndescription: fixture\n---\n"+newBody), 0o644); err != nil {
		t.Fatalf("rewrite source: %v", err)
	}
	if _, err := s.ProcessInput(context.Background(), "REQUEST_again", nil); err != nil {
		t.Fatalf("reload round: %v", err)
	}
	if mainReqs := main.Requests(); len(mainReqs) < 3 || !requestCarriesText(mainReqs[2], reloadedMarker) {
		t.Fatalf("test premise: the reload round did not carry the reloaded instructions (%d requests)", len(mainReqs))
	}
	fallbackReqs := fallbackAdapter.Requests()
	if len(fallbackReqs) == 0 {
		t.Fatal("the fallback never ran")
	}
	if !requestCarriesText(fallbackReqs[len(fallbackReqs)-1], reloadedMarker) {
		t.Fatal("the fallback request lost the instructions appended during the skill reload")
	}
}

func requestCarriesText(req llm.Request, want string) bool {
	for _, m := range req.Messages {
		for _, p := range m.Content {
			if p.Kind == llm.ContentText && strings.Contains(p.Text, want) {
				return true
			}
		}
	}
	return false
}

// TestFallbackThinkingProjectionRepricesTheBudget pins the estimate refresh:
// the continuation builder prices the untrimmed messages, but a chat fallback
// drops their thinking before dispatch. Keeping the stale estimate makes the
// budget reject a request that fits, so the fallback never runs (#4563 review).
func TestFallbackThinkingProjectionRepricesTheBudget(t *testing.T) {
	t.Parallel()
	primary := provider.FromResolved(registry.Resolved{
		Instance: "gw", ModelID: "chat-primary", WireID: "chat-primary",
		Protocol: registry.ProtocolOpenAIChat, Surface: registry.SurfaceOpenAI,
		Caps: registry.Caps{Reasoning: new(false)},
	}, nil)
	fallback := provider.FromResolved(registry.Resolved{
		Instance: "gwb", ModelID: "chat-fallback", WireID: "chat-fallback",
		Protocol: registry.ProtocolOpenAIChat, Surface: registry.SurfaceOpenAI,
		Caps: registry.Caps{Reasoning: new(false)},
	}, nil)
	fallback = withContextWindow(fallback, 50000)
	permErr := llm.ErrorFromHTTPStatus("gw", 404, "model not found", nil, nil)
	primaryAdapter := &agenttest.ScriptedAdapter{
		Provider:       "gw",
		FaultResponder: func(llm.Request) error { return permErr },
		Responder:      func(llm.Request) llm.Response { return agenttest.FinalResponse("unused") },
	}
	fallbackAdapter := &agenttest.ScriptedAdapter{
		Provider:  "gwb",
		Responder: func(llm.Request) llm.Response { return agenttest.FinalResponse("ok") },
	}
	sess := newSession(t,
		withProfile(primary),
		withAdapter(primaryAdapter),
		withAdapter(fallbackAdapter),
		withConfig(SessionConfig{
			ModelFallbacks: []string{"gwb/chat-fallback"},
			ResolveProfile: func(ref string) (*provider.Profile, error) {
				if ref == "gwb/chat-fallback" {
					return fallback, nil
				}
				return nil, nil
			},
			testOnly: testConfig{skipGitSnapshot: true},
		}),
	)
	sess.appendTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
		{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: strings.Repeat("THINK_b7d1 padded reasoning\n", 80000)}},
		{Kind: llm.ContentText, Text: "prior answer"},
	}})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "continue", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	fallbackReqs := fallbackAdapter.Requests()
	if len(fallbackReqs) == 0 {
		t.Fatal("the fallback never ran")
	}
	if requestCarriesText(fallbackReqs[len(fallbackReqs)-1], "THINK_b7d1") {
		t.Fatal("the chat fallback carried thinking its policy drops")
	}
}

// TestFallbackKeepsItsOwnEarlierReasoning pins a fallback sending its own reasoning.
func TestFallbackKeepsItsOwnEarlierReasoning(t *testing.T) {
	t.Parallel()
	const text, sig = "fallback own thought", "sig-fb"
	check := func(t *testing.T, on bool) {
		primary := provider.FromResolved(registry.Resolved{Instance: "gw", ModelID: "r-primary", WireID: "r-primary", Protocol: registry.ProtocolOpenAIResponses, Surface: registry.SurfaceOpenAI}, nil)
		fallback := provider.FromResolved(registry.Resolved{Instance: "gwb", ModelID: "chat-fb", WireID: "chat-fb", Protocol: registry.ProtocolOpenAIChat, Surface: registry.SurfaceOpenAI, Caps: registry.Caps{Reasoning: new(on)}}, nil)
		primaryAdapter := &agenttest.ScriptedAdapter{Provider: "gw", FaultResponder: func(llm.Request) error { return llm.ErrorFromHTTPStatus("gw", 404, "model not found", nil, nil) }}
		round := agenttest.ToolCallResponse(llm.ToolCallData{ID: "call_1", Name: "no_such_tool", Arguments: []byte(`{}`)})
		round.Message.Content = append([]llm.ContentPart{{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: text, Signature: sig}}}, round.Message.Content...)
		var calls int
		fallbackAdapter := &agenttest.ScriptedAdapter{Provider: "gwb", Responder: func(llm.Request) llm.Response {
			if calls++; calls > 1 {
				return agenttest.FinalResponse("done")
			}
			return round
		}}
		sess := newSession(t, withProfile(primary), withAdapter(primaryAdapter), withAdapter(fallbackAdapter), withConfig(SessionConfig{
			ModelFallbacks: []string{"gwb/chat-fb"},
			ResolveProfile: func(string) (*provider.Profile, error) { return fallback, nil },
			testOnly:       testConfig{skipGitSnapshot: true},
		}))
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		var driveErr error
		for range 2 {
			_, driveErr = sess.ProcessInput(ctx, "go", nil)
		}
		if reqs := fallbackAdapter.Requests(); driveErr != nil || len(reqs) < 3 {
			t.Fatalf("fallback requests = %d, want two rounds and a continuation", len(reqs))
		} else if got := hasSignedThinking(reqs[len(reqs)-1].Messages, text, sig); got != on {
			t.Fatalf("fallback replayed its own reasoning = %v, want %v", got, on)
		}
	}
	t.Run("on", func(t *testing.T) { t.Parallel(); check(t, true) })
	t.Run("off", func(t *testing.T) { t.Parallel(); check(t, false) })
}
