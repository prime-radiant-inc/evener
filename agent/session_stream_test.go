package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/model"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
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
