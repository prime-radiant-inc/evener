package anthropic

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// TestMessagesStreamToleratesWrongTypedOptionalFields pins that a field the
// decoder does not consume can carry any JSON type. The hot path reads only the
// fields its event names, so an unrelated field with an unexpected type must
// not turn the frame into a decode failure.
func TestMessagesStreamToleratesWrongTypedOptionalFields(t *testing.T) {
	t.Parallel()
	sse := "event: content_block_start\ndata: {\"index\":\"0\",\"content_block\":{\"type\":\"text\"}}\n\n" +
		"event: content_block_delta\ndata: {\"index\":\"0\",\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\",\"partial_json\":9}}\n\n" +
		"event: content_block_stop\ndata: {\"index\":\"0\"}\n\n" +
		"event: message_stop\ndata: {}\n\n"
	resp, sawError := accumulateAnthropicSSE([]byte(sse), false)
	if sawError || resp == nil {
		t.Fatalf("stream ended in an error (sawError=%v, resp=%v)", sawError, resp)
	}
	if got := resp.Text(); got != "hi" {
		t.Fatalf("text = %q, want the delta the frame carried", got)
	}
}

// BenchmarkMessagesStreamChunks measures the streaming hot path: many text
// deltas interleaved with a tool call whose arguments arrive in fragments.
func BenchmarkMessagesStreamChunks(b *testing.B) {
	body := benchMessagesSSE(64, 64)
	b.ReportAllocs()
	for b.Loop() {
		resp, sawError := accumulateAnthropicSSE(body, false)
		if sawError || resp == nil {
			b.Fatal("stream ended in an error without a final response")
		}
		if resp.Text() == "" || len(resp.ToolCalls()) != 1 || len(resp.ToolCalls()[0].Arguments) == 0 {
			b.Fatalf("decoded text %q and %d tool calls, want non-empty text and one finished call", resp.Text(), len(resp.ToolCalls()))
		}
	}
}

// benchMessagesSSE builds a recorded messages stream with textChunks text
// deltas, then a tool_use block whose arguments arrive in argChunks fragments.
func benchMessagesSSE(textChunks, argChunks int) []byte {
	args := `{"path":"` + strings.Repeat("abcdefgh", 64) + `","limit":10}`
	step := max(1, len(args)/argChunks)
	var b bytes.Buffer
	b.WriteString("event: message_start\ndata: {\"message\":{\"id\":\"msg_bench\",\"model\":\"m\",\"usage\":{\"input_tokens\":10,\"output_tokens\":0}}}\n\n")
	b.WriteString("event: content_block_start\ndata: {\"index\":0,\"content_block\":{\"type\":\"text\"}}\n\n")
	for i := range textChunks {
		fmt.Fprintf(&b, "event: content_block_delta\ndata: {\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"chunk-%d\"}}\n\n", i)
	}
	b.WriteString("event: content_block_stop\ndata: {\"index\":0}\n\n")
	b.WriteString("event: content_block_start\ndata: {\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tool_1\",\"name\":\"write_file\"}}\n\n")
	for i := 0; i < len(args); i += step {
		quoted, _ := json.Marshal(args[i:min(i+step, len(args))])
		b.WriteString("event: content_block_delta\ndata: {\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":")
		b.Write(quoted)
		b.WriteString("}}\n\n")
	}
	b.WriteString("event: content_block_stop\ndata: {\"index\":1}\n\n")
	b.WriteString("event: message_stop\ndata: {}\n\n")
	return b.Bytes()
}
