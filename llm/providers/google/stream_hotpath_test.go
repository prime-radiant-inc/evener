package google

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// TestInteractionsStreamToleratesWrongTypedOptionalFields pins that a field the
// decoder does not consume can carry any JSON type. The hot path reads only the
// fields its event names, so an unrelated field with an unexpected type must
// not turn the frame into a decode failure.
func TestInteractionsStreamToleratesWrongTypedOptionalFields(t *testing.T) {
	t.Parallel()
	sse := "event: interaction.created\ndata: {\"event_type\":\"interaction.created\",\"interaction\":{\"id\":\"int_typed\",\"model\":\"m\",\"status\":\"in_progress\"}}\n\n" +
		"event: step.start\ndata: {\"event_type\":\"step.start\",\"index\":\"0\",\"step\":{\"type\":\"model_output\",\"content\":\"not-an-array\"}}\n\n" +
		"event: step.delta\ndata: {\"event_type\":\"step.delta\",\"index\":\"0\",\"delta\":{\"type\":\"text\",\"text\":\"hi\",\"arguments\":9}}\n\n" +
		"event: step.stop\ndata: {\"event_type\":\"step.stop\",\"index\":\"0\",\"usage\":{\"total_input_tokens\":1,\"total_output_tokens\":2,\"total_tokens\":3}}\n\n" +
		"event: interaction.completed\ndata: {\"event_type\":\"interaction.completed\",\"interaction\":{\"id\":\"int_typed\",\"status\":\"completed\"}}\n\n"
	resp, sawError := accumulateInteractionsSSE([]byte(sse), false)
	if sawError || resp == nil {
		t.Fatalf("stream ended in an error (sawError=%v, resp=%v)", sawError, resp)
	}
	if got := resp.Text(); got != "hi" {
		t.Fatalf("text = %q, want the delta the frame carried", got)
	}
}

// BenchmarkInteractionsStreamChunks measures the streaming hot path: many text
// deltas interleaved with a tool call whose arguments arrive in fragments.
func BenchmarkInteractionsStreamChunks(b *testing.B) {
	body := benchInteractionsSSE(64, 64)
	b.ReportAllocs()
	for b.Loop() {
		resp, sawError := accumulateInteractionsSSE(body, false)
		if sawError || resp == nil {
			b.Fatal("stream ended in an error without a final response")
		}
		if resp.Text() == "" || len(resp.ToolCalls()) != 1 || len(resp.ToolCalls()[0].Arguments) == 0 {
			b.Fatalf("decoded text %q and %d tool calls, want non-empty text and one finished call", resp.Text(), len(resp.ToolCalls()))
		}
	}
}

// benchInteractionsSSE builds a recorded Interactions stream with textChunks
// text deltas, then a function call whose arguments arrive in argChunks
// fragments.
func benchInteractionsSSE(textChunks, argChunks int) []byte {
	args := `{"path":"` + strings.Repeat("abcdefgh", 64) + `","limit":10}`
	step := max(1, len(args)/argChunks)
	var b bytes.Buffer
	b.WriteString("event: interaction.created\ndata: {\"event_type\":\"interaction.created\",\"interaction\":{\"id\":\"int_bench\",\"model\":\"m\",\"status\":\"in_progress\"}}\n\n")
	b.WriteString("event: step.start\ndata: {\"event_type\":\"step.start\",\"index\":0,\"step\":{\"type\":\"model_output\"}}\n\n")
	for i := range textChunks {
		fmt.Fprintf(&b, "event: step.delta\ndata: {\"event_type\":\"step.delta\",\"index\":0,\"delta\":{\"type\":\"text\",\"text\":\"chunk-%d\"}}\n\n", i)
	}
	b.WriteString("event: step.stop\ndata: {\"event_type\":\"step.stop\",\"index\":0}\n\n")
	b.WriteString("event: step.start\ndata: {\"event_type\":\"step.start\",\"index\":1,\"step\":{\"type\":\"function_call\",\"id\":\"call_1\",\"name\":\"write_file\",\"arguments\":{}}}\n\n")
	for i := 0; i < len(args); i += step {
		quoted, _ := json.Marshal(args[i:min(i+step, len(args))])
		b.WriteString("event: step.delta\ndata: {\"event_type\":\"step.delta\",\"index\":1,\"delta\":{\"type\":\"arguments_delta\",\"arguments\":")
		b.Write(quoted)
		b.WriteString("}}\n\n")
	}
	b.WriteString("event: step.stop\ndata: {\"event_type\":\"step.stop\",\"index\":1}\n\n")
	b.WriteString("event: interaction.completed\ndata: {\"event_type\":\"interaction.completed\",\"interaction\":{\"id\":\"int_bench\",\"status\":\"completed\"}}\n\n")
	return b.Bytes()
}
