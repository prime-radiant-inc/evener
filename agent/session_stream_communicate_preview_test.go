package agent

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/llm"
)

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

	client := llm.NewClient()
	client.Register(&streamingAdapter{name: "openai", streamScript: func(st *llm.ChanStream) {
		st.Send(llm.StreamEvent{Type: llm.StreamEventStreamStart})
		st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallStart, ToolCall: &llm.ToolCallData{ID: finalCall.ID, Name: finalCall.Name, Type: "function"}})
		st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallDelta, ToolCall: &llm.ToolCallData{ID: finalCall.ID, Arguments: []byte(streamed)}})
		st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallEnd, ToolCall: &finalCall})
		finish := llm.FinishReason{Reason: llm.FinishReasonToolCalls}
		st.Send(llm.StreamEvent{Type: llm.StreamEventFinish, FinishReason: &finish})
	}})
	policy := llm.RetryPolicy{MaxRetries: 0}
	sess, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-test")), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		LLMRetryPolicy: &policy,
	})
	if err != nil {
		t.Fatal(err)
	}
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
