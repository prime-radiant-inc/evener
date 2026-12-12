package responses

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/providers/internal/protocolhttp"
	"primeradiant.com/evener/llm/registry"
)

// TestResponsesStreamToleratesWrongTypedOptionalFields pins that a field the
// decoder does not consume can carry any JSON type. The hot path reads only the
// fields its event type names, so an unrelated field with an unexpected type
// must not turn the frame into a decode failure.
func TestResponsesStreamToleratesWrongTypedOptionalFields(t *testing.T) {
	t.Parallel()
	_, final := responsesEvents(t,
		`{"type":"response.output_text.delta","delta":"hi","output_index":"2","item_id":7}`,
		`{"type":"response.reasoning_summary_text.delta","delta":"why","summary_index":true}`,
		`{"type":"response.completed","response":{"id":"resp_typed","status":"completed","model":"m","output":[]}}`,
	)
	if final == nil {
		t.Fatal("stream ended without a final response")
	}
	if got := final.Text(); got != "hi" {
		t.Fatalf("text = %q, want the delta the frame carried", got)
	}
	if got := final.ReasoningText(); got != "why" {
		t.Fatalf("reasoning = %q, want the delta the frame carried", got)
	}
}

// BenchmarkResponsesStreamChunks measures the streaming hot path: many text
// deltas interleaved with a tool call whose arguments arrive in fragments.
func BenchmarkResponsesStreamChunks(b *testing.B) {
	body := benchResponsesSSE(64, 64)
	b.ReportAllocs()
	for b.Loop() {
		resp, sawError := accumulateResponsesSSE(body)
		if sawError || resp == nil {
			b.Fatal("stream ended in an error without a final response")
		}
		if resp.Text() == "" || len(resp.ToolCalls()) != 1 || len(resp.ToolCalls()[0].Arguments) == 0 {
			b.Fatalf("decoded text %q and %d tool calls, want non-empty text and one finished call", resp.Text(), len(resp.ToolCalls()))
		}
	}
}

// accumulateResponsesSSE drives the real streaming decoder over sse and folds
// the emitted stream events into a final response, as the live path does.
func accumulateResponsesSSE(sse []byte) (*llm.Response, bool) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resp := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(sse))}
	s := llm.NewChanStream(cancel)
	go (&Protocol{}).decodeStream(ctx, cancel, resp, s, llm.Request{Model: "bench-model"}, registry.Resolved{Instance: "bench"}, &protocolhttp.Result{}, nil)

	acc := llm.NewStreamAccumulator()
	sawError := false
	for ev := range s.Events() {
		if ev.Type == llm.StreamEventError {
			sawError = true
			continue
		}
		acc.Process(ev)
	}
	return acc.Response(), sawError
}

// benchResponsesSSE builds a recorded Responses stream with textChunks text
// deltas, then a tool call whose arguments arrive in argChunks fragments.
func benchResponsesSSE(textChunks, argChunks int) []byte {
	args := `{"path":"` + strings.Repeat("abcdefgh", 64) + `","limit":10}`
	step := max(1, len(args)/argChunks)
	var b bytes.Buffer
	b.WriteString(`data: {"type":"response.output_item.added","item":{"type":"function_call","call_id":"call_1","id":"fc_1","name":"write_file"}}` + "\n\n")
	for i := range textChunks {
		fmt.Fprintf(&b, "data: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"delta\":\"chunk-%d\"}\n\n", i)
	}
	for i := 0; i < len(args); i += step {
		b.WriteString(`data: {"type":"response.function_call_arguments.delta","call_id":"call_1","item_id":"fc_1","delta":`)
		b.Write(jsonStringToken(args[i:min(i+step, len(args))]))
		b.WriteString("}\n\n")
	}
	b.WriteString(`data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"call_1","id":"fc_1","name":"write_file"}}` + "\n\n")
	b.WriteString(`data: {"type":"response.completed","response":{"id":"resp_bench","status":"completed","model":"m","output":[]}}` + "\n\n")
	return b.Bytes()
}
