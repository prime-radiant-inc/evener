package anthropic

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"

	"primeradiant.com/evener/llm"
)

// rawInputJSON builds an Anthropic Messages response body whose tool_use
// content block's input field carries the given raw JSON object, preserving
// raw bytes (including invalid UTF-8) and non-canonical formatting.
func rawInputJSON(t *testing.T, inputJSON string) []byte {
	t.Helper()
	// Build the body manually via string concatenation so the input field
	// preserves its exact bytes (json.Marshal compacts json.RawMessage,
	// losing non-canonical formatting). The inputJSON is embedded directly
	// as the value of the "input" field — it must be a valid JSON value
	// (object, array, etc.) since it's not string-wrapped.
	return []byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-x-wire","content":[{"type":"tool_use","id":"toolu_1","name":"write_file","input":` + inputJSON + `}],"stop_reason":"tool_use"}`)
}

// decodeRawArgsComplete runs the anthropic Complete decode path with a
// scripted response body and returns the tool-call Arguments.
func decodeRawArgsComplete(t *testing.T, body []byte) *llm.ToolCallData {
	t.Helper()
	srv, _ := protoServer(t, func(*http.Request) (int, string) { return 200, string(body) })
	res := protoLive(srv)
	resp, err := (&Protocol{Client: srv.Client()}).Complete(context.Background(), protoReq(""), res)
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	calls := resp.ToolCalls()
	if len(calls) != 1 {
		t.Fatalf("got %d tool calls, want 1", len(calls))
	}
	return &calls[0]
}

// TestRawArgs_NonStream_InvalidUTF8 asserts invalid-UTF-8 bytes in the
// tool_use input object survive the non-streaming anthropic decode.
func TestRawArgs_NonStream_InvalidUTF8(t *testing.T) {
	t.Parallel()
	// input is a JSON object containing a raw 0xff byte in a string value.
	inputJSON := `{"path":"` + "\xff" + `file.txt"}`
	body := rawInputJSON(t, inputJSON)
	got := []byte(decodeRawArgsComplete(t, body).WireArguments())
	want := []byte(inputJSON)
	if !bytes.Equal(got, want) {
		t.Fatalf("non-stream Arguments = %q (% x), want %q (% x)", got, got, want, want)
	}
	if bytes.Contains(got, []byte{0xEF, 0xBF, 0xBD}) {
		t.Fatalf("non-stream Arguments contains U+FFFD, want raw 0xff preserved: % x", got)
	}
}

// TestRawArgs_NonStream_NonCanonicalJSON asserts canonical Arguments and the spelling.
func TestRawArgs_NonStream_NonCanonicalJSON(t *testing.T) {
	t.Parallel()
	if c := decodeRawArgsComplete(t, rawInputJSON(t, `{ "b" : 2 , "a" : 1 }`)); string(c.Arguments) != `{"b":2,"a":1}` || c.WireArguments() != `{ "b" : 2 , "a" : 1 }` {
		t.Fatalf("Arguments = %q, WireArguments = %q", c.Arguments, c.WireArguments())
	}
}

// TestRawArgs_NonStream_FallbackOnNull asserts null input falls back
// gracefully (degrade, never drop).
func TestRawArgs_NonStream_FallbackOnNull(t *testing.T) {
	t.Parallel()
	body := []byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-x","content":[{"type":"tool_use","id":"toolu_1","name":"f","input":null}],"stop_reason":"tool_use"}`)
	srv, _ := protoServer(t, func(*http.Request) (int, string) { return 200, string(body) })
	res := protoLive(srv)
	resp, err := (&Protocol{Client: srv.Client()}).Complete(context.Background(), protoReq(""), res)
	if err != nil {
		t.Fatalf("Complete (fallback): %v", err)
	}
	calls := resp.ToolCalls()
	if len(calls) != 1 {
		t.Fatalf("got %d tool calls, want 1", len(calls))
	}
}

// --- Streaming ---

// rawArgsAnthropicSSE builds an Anthropic Messages SSE stream where the
// tool_use arguments arrive via input_json_delta events. The partial_json
// content may contain invalid UTF-8 bytes.
func rawArgsAnthropicSSE(argsContent string) string {
	// Escape the argsContent for JSON string transport.
	var esc strings.Builder
	for _, b := range []byte(argsContent) {
		switch b {
		case '"':
			esc.WriteString(`\"`)
		case '\\':
			esc.WriteString(`\\`)
		case '\n':
			esc.WriteString(`\n`)
		case '\r':
			esc.WriteString(`\r`)
		case '\t':
			esc.WriteString(`\t`)
		case '\b':
			esc.WriteString(`\b`)
		case '\f':
			esc.WriteString(`\f`)
		default:
			if b < 0x20 {
				esc.WriteString(`\u00`)
				const hex = "0123456789abcdef"
				esc.WriteByte(hex[b>>4])
				esc.WriteByte(hex[b&0xf])
			} else {
				esc.WriteByte(b)
			}
		}
	}
	argEsc := esc.String()
	return "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-x-wire\",\"content\":[],\"usage\":{\"input_tokens\":7,\"output_tokens\":0}}}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\"write_file\",\"input\":{}}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"" + argEsc + "\"}}\n\n" +
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":3}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
}

// decodeRawArgsStream runs the anthropic streaming decode with a scripted
// SSE body and returns the tool-call Arguments from the final response.
func decodeRawArgsStream(t *testing.T, sseBody string) []byte {
	t.Helper()
	srv, _ := protoServer(t, func(*http.Request) (int, string) { return 200, sseBody })
	res := protoLive(srv)
	p := &Protocol{Client: srv.Client()}
	req := protoReq("")
	s, err := p.Stream(context.Background(), llm.ShapeRequest(req, res), res)
	if err != nil {
		t.Fatal(err)
	}
	var final *llm.Response
	for ev := range s.Events() {
		if ev.Type == llm.StreamEventError {
			t.Fatalf("stream error: %v", ev.Err)
		}
		if ev.Type == llm.StreamEventFinish {
			final = ev.Response
		}
	}
	if final == nil {
		t.Fatal("stream ended without a finish event")
	}
	calls := final.ToolCalls()
	if len(calls) != 1 {
		t.Fatalf("got %d tool calls, want 1: %+v", len(calls), final.Message.Content)
	}
	return []byte(calls[0].WireArguments())
}

// TestRawArgs_Stream_InvalidUTF8 asserts invalid-UTF-8 bytes in streamed
// tool-call arguments survive the decode byte-identical.
func TestRawArgs_Stream_InvalidUTF8(t *testing.T) {
	t.Parallel()
	argsContent := `{"path":"` + "\xff" + `file.txt"}`
	sseBody := rawArgsAnthropicSSE(argsContent)
	got := decodeRawArgsStream(t, sseBody)
	want := []byte(argsContent)
	if !bytes.Equal(got, want) {
		t.Fatalf("stream Arguments = %q (% x), want %q (% x)", got, got, want, want)
	}
	if bytes.Contains(got, []byte{0xEF, 0xBF, 0xBD}) {
		t.Fatalf("stream Arguments contains U+FFFD, want raw 0xff preserved: % x", got)
	}
}

// TestRawArgs_Stream_NonCanonicalJSON asserts non-canonical valid JSON in
// streamed tool-call arguments survives the decode byte-identical.
func TestRawArgs_Stream_NonCanonicalJSON(t *testing.T) {
	t.Parallel()
	argsContent := `{ "b" : 2 , "a" : 1 }`
	sseBody := rawArgsAnthropicSSE(argsContent)
	got := decodeRawArgsStream(t, sseBody)
	want := []byte(argsContent)
	if !bytes.Equal(got, want) {
		t.Fatalf("stream Arguments = %q, want %q (non-canonical JSON should not be re-marshaled)", got, want)
	}
}

// TestRawArgs_Stream_FallbackOnEmpty asserts a tool_use with no
// input_json_delta (empty args) still completes (degrade, never drop).
func TestRawArgs_Stream_FallbackOnEmpty(t *testing.T) {
	t.Parallel()
	sseBody := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-x-wire\",\"content\":[],\"usage\":{\"input_tokens\":7,\"output_tokens\":0}}}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\"f\",\"input\":{}}}\n\n" +
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":3}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	srv, _ := protoServer(t, func(*http.Request) (int, string) { return 200, sseBody })
	res := protoLive(srv)
	p := &Protocol{Client: srv.Client()}
	req := protoReq("")
	s, err := p.Stream(context.Background(), llm.ShapeRequest(req, res), res)
	if err != nil {
		t.Fatal(err)
	}
	var final *llm.Response
	for ev := range s.Events() {
		if ev.Type == llm.StreamEventError {
			t.Fatalf("stream error: %v", ev.Err)
		}
		if ev.Type == llm.StreamEventFinish {
			final = ev.Response
		}
	}
	if final == nil {
		t.Fatal("stream ended without a finish event")
	}
	calls := final.ToolCalls()
	if len(calls) != 1 {
		t.Fatalf("got %d tool calls, want 1", len(calls))
	}
}

func TestRawArgs_Stream_ToolCallEndArgumentsOwnBytes(t *testing.T) {
	t.Parallel()
	first := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-x-wire\",\"content\":[],\"usage\":{\"input_tokens\":7,\"output_tokens\":0}}}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\"write_file\",\"input\":{}}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"path\\\":\\\"x\\\"}\"}}\n\n" +
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n"
	rest := "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\" \"}}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":3}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"

	releaseCh := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseCh) }) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(first))
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		<-releaseCh
		_, _ = w.Write([]byte(rest))
	}))
	// Release the handler before closing the server: if the test fails before
	// the explicit release below, closing first would wait forever on the
	// handler blocked in <-releaseCh.
	t.Cleanup(func() {
		release()
		srv.Close()
	})

	res := protoLive(srv)
	s, err := (&Protocol{Client: srv.Client()}).Stream(context.Background(), llm.ShapeRequest(protoReq(""), res), res)
	if err != nil {
		t.Fatal(err)
	}
	var final *llm.Response
	mutatedEnd := false
	for ev := range s.Events() {
		if ev.Type == llm.StreamEventError {
			t.Fatalf("stream error: %v", ev.Err)
		}
		if ev.Type == llm.StreamEventToolCallEnd && ev.ToolCall != nil {
			if len(ev.ToolCall.Arguments) == 0 {
				t.Fatal("ToolCallEnd arguments are empty")
			}
			ev.ToolCall.Arguments[0] = 'X'
			mutatedEnd = true
			release()
		}
		if ev.Type == llm.StreamEventFinish {
			final = ev.Response
		}
	}
	if !mutatedEnd {
		t.Fatal("stream ended without ToolCallEnd")
	}
	if final == nil {
		t.Fatal("stream ended without finish event")
	}
	calls := final.ToolCalls()
	if len(calls) != 1 {
		t.Fatalf("got %d final tool calls, want 1", len(calls))
	}
	if string(calls[0].Arguments) != `{"path":"x"}` { // The trailing space is not Arguments.
		t.Fatalf("final Arguments = %q, want %q", calls[0].Arguments, `{"path":"x"}`)
	}
}

func TestRawArgs_NonStream_MultipleToolCallsPreserveIndex(t *testing.T) {
	t.Parallel()
	first := `{ "first" : "` + "\xff" + `" }`
	second := `{ "second" : "` + "\xfe" + `" }`
	body := []byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-x-wire","content":[` +
		`{"type":"tool_use","id":"toolu_1","name":"first","input":` + first + `},` +
		`{"type":"tool_use","id":"toolu_2","name":"second","input":` + second + `}` +
		`],"stop_reason":"tool_use"}`)

	got := decodeRawArgsCompleteMany(t, body)
	assertRawArgsByIndex(t, got, [][]byte{[]byte(first), []byte(second)})
}

func TestRawArgs_Stream_MultipleToolCallsPreserveIndex(t *testing.T) {
	t.Parallel()
	first := `{ "first" : "` + "\xff" + `" }`
	second := `{ "second" : "` + "\xfe" + `" }`
	firstToken := string(chatJSONToken(first))
	secondToken := string(chatJSONToken(second))
	sseBody := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-x-wire\",\"content\":[],\"usage\":{\"input_tokens\":7,\"output_tokens\":0}}}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\"first\",\"input\":{}}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":" + firstToken + "}}\n\n" +
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_2\",\"name\":\"second\",\"input\":{}}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":" + secondToken + "}}\n\n" +
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":3}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"

	got := decodeRawArgsStreamMany(t, sseBody)
	assertRawArgsByIndex(t, got, [][]byte{[]byte(first), []byte(second)})
}

func decodeRawArgsCompleteMany(t *testing.T, body []byte) [][]byte {
	t.Helper()
	srv, _ := protoServer(t, func(*http.Request) (int, string) { return http.StatusOK, string(body) })
	res := protoLive(srv)
	resp, err := (&Protocol{Client: srv.Client()}).Complete(context.Background(), protoReq(""), res)
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	return anthropicToolCallArguments(resp)
}

// countRawArgsBodyDecodes swaps the package-level focused raw-args body
// decode seam for a counter. Tests that use it must stay serial (not
// t.Parallel); t.Cleanup restores the seam.
func countRawArgsBodyDecodes(t *testing.T) *int {
	t.Helper()
	decodes := 0
	previous := rawArgsBodyDecode
	rawArgsBodyDecode = func(body []byte, v any) error {
		decodes++
		return json.Unmarshal(body, v)
	}
	t.Cleanup(func() { rawArgsBodyDecode = previous })
	return &decodes
}

// TestRawArgs_NonStream_DecodesBodyOnce pins that one response with several
// tool_use blocks runs the focused raw-args body decode once, with the
// content index aligned past a text block.
// Not parallel: it swaps the package-level rawArgsBodyDecode seam.
func TestRawArgs_NonStream_DecodesBodyOnce(t *testing.T) {
	decodes := countRawArgsBodyDecodes(t)
	first := `{ "first" : "` + "\xff" + `" }`
	second := `{ "second" : "` + "\xfe" + `" }`
	third := `{ "third" : "` + "\xfd" + `" }`
	body := []byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-x-wire","content":[` +
		`{"type":"text","text":"hello"},` +
		`{"type":"tool_use","id":"toolu_1","name":"first","input":` + first + `},` +
		`{"type":"tool_use","id":"toolu_2","name":"second","input":` + second + `},` +
		`{"type":"tool_use","id":"toolu_3","name":"third","input":` + third + `}` +
		`],"stop_reason":"tool_use"}`)

	got := decodeRawArgsCompleteMany(t, body)
	assertRawArgsByIndex(t, got, [][]byte{[]byte(first), []byte(second), []byte(third)})
	if *decodes != 1 {
		t.Fatalf("focused raw-args body decodes = %d, want 1", *decodes)
	}
}

// TestRawArgs_NonStream_NoToolUseDecodesNothing pins that a tool-free
// response performs no focused raw-args decode.
// Not parallel: it swaps the package-level rawArgsBodyDecode seam.
func TestRawArgs_NonStream_NoToolUseDecodesNothing(t *testing.T) {
	decodes := countRawArgsBodyDecodes(t)
	body := []byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-x-wire","content":[{"type":"text","text":"hello"}],"stop_reason":"end_turn"}`)

	got := decodeRawArgsCompleteMany(t, body)
	if len(got) != 0 {
		t.Fatalf("got %d tool calls, want 0", len(got))
	}
	if *decodes != 0 {
		t.Fatalf("focused raw-args body decodes = %d, want 0", *decodes)
	}
}

func decodeRawArgsStreamMany(t *testing.T, sseBody string) [][]byte {
	t.Helper()
	srv, _ := protoServer(t, func(*http.Request) (int, string) { return http.StatusOK, sseBody })
	res := protoLive(srv)
	s, err := (&Protocol{Client: srv.Client()}).Stream(context.Background(), llm.ShapeRequest(protoReq(""), res), res)
	if err != nil {
		t.Fatal(err)
	}
	var final *llm.Response
	for ev := range s.Events() {
		if ev.Type == llm.StreamEventError {
			t.Fatalf("stream error: %v", ev.Err)
		}
		if ev.Type == llm.StreamEventFinish {
			final = ev.Response
		}
	}
	if final == nil {
		t.Fatal("stream ended without a finish event")
	}
	return anthropicToolCallArguments(*final)
}

func anthropicToolCallArguments(resp llm.Response) [][]byte {
	calls := resp.ToolCalls()
	args := make([][]byte, len(calls))
	for i := range calls {
		args[i] = []byte(calls[i].WireArguments())
	}
	return args
}

func assertRawArgsByIndex(t *testing.T, got, want [][]byte) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d tool calls, want %d", len(got), len(want))
	}
	for i := range want {
		if !bytes.Equal(got[i], want[i]) {
			t.Fatalf("tool call %d Arguments = %q (% x), want %q (% x)", i, got[i], got[i], want[i], want[i])
		}
	}
}

func chatJSONToken(content string) []byte {
	var b strings.Builder
	b.WriteByte('"')
	for _, c := range []byte(content) {
		switch c {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
	return []byte(b.String())
}

// Assembling the final tool-call part must not copy the accumulated
// arguments: the previous path called String() on the arguments buffer and
// converted back with []byte, paying two arguments-sized allocations per
// tool call on top of NormalizeToolArguments' own detached copy. Pin the
// assembly allocation to the normalization alone.
func TestRawArgs_Stream_MessageStopAssemblyAllocationBudget(t *testing.T) {
	// Not parallel: reads process-wide allocator statistics.
	const argsSize = 512 << 10
	args := bytes.Repeat([]byte{'a'}, argsSize-len(`{"blob":""}`))
	var blob bytes.Buffer
	blob.WriteString(`{"blob":"`)
	blob.Write(args)
	blob.WriteString(`"}`)
	if blob.Len() != argsSize {
		t.Fatalf("built %d argument bytes, want %d", blob.Len(), argsSize)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range 32 {
		part := messageStopToolCallPart("toolu_1", "write_file", &blob)
		if len(part.ToolCall.Arguments) != argsSize {
			t.Fatalf("assembled %d argument bytes, want %d", len(part.ToolCall.Arguments), argsSize)
		}
	}
	runtime.ReadMemStats(&after)
	// The copying implementation allocates roughly 4.6x argsSize per assembly
	// (String, []byte, and NormalizeToolArguments' compaction and detached
	// copy); the fixed path allocates only the normalization's ~2.2x. The
	// budget's slack is margin against goroutines earlier tests leave running
	// and against allocator-behavior drift across toolchain versions; this
	// binary's parallel tests are paused while this serial test runs.
	if grew := after.TotalAlloc - before.TotalAlloc; grew > 100*argsSize {
		t.Fatalf("32 message-stop assemblies of a %d-byte call allocated %d bytes, want under %d; assembly must not copy the accumulated arguments", argsSize, grew, 100*argsSize)
	}
}

// decodeAnthropicCalls returns the tool calls decoded by the non-streaming
// Complete path for a scripted response body.
func decodeAnthropicCalls(t *testing.T, body []byte) []llm.ToolCallData {
	t.Helper()
	srv, _ := protoServer(t, func(*http.Request) (int, string) { return http.StatusOK, string(body) })
	res := protoLive(srv)
	resp, err := (&Protocol{Client: srv.Client()}).Complete(context.Background(), protoReq(""), res)
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	return resp.ToolCalls()
}

// decodeAnthropicStreamCalls returns the tool calls decoded from a scripted
// SSE stream.
func decodeAnthropicStreamCalls(t *testing.T, sseBody string) []llm.ToolCallData {
	t.Helper()
	srv, _ := protoServer(t, func(*http.Request) (int, string) { return http.StatusOK, sseBody })
	res := protoLive(srv)
	s, err := (&Protocol{Client: srv.Client()}).Stream(context.Background(), llm.ShapeRequest(protoReq(""), res), res)
	if err != nil {
		t.Fatal(err)
	}
	var final *llm.Response
	for ev := range s.Events() {
		if ev.Type == llm.StreamEventError {
			t.Fatalf("stream error: %v", ev.Err)
		}
		if ev.Type == llm.StreamEventFinish {
			final = ev.Response
		}
	}
	if final == nil {
		t.Fatal("stream ended without a finish event")
	}
	return final.ToolCalls()
}

func toolCallArguments(calls []llm.ToolCallData) [][]byte {
	args := make([][]byte, len(calls))
	for i := range calls {
		args[i] = []byte(calls[i].WireArguments())
	}
	return args
}

func jsonStringToken(content string) []byte {
	var b bytes.Buffer
	b.WriteByte('"')
	for _, c := range []byte(content) {
		switch c {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			if c < 0x20 {
				b.WriteString(`\u00`)
				const hex = "0123456789abcdef"
				b.WriteByte(hex[c>>4])
				b.WriteByte(hex[c&0xf])
			} else {
				b.WriteByte(c)
			}
		}
	}
	b.WriteByte('"')
	return b.Bytes()
}

// TestRawArgs_NonStream covers raw tool_use input capture and fallbacks on
// the non-streaming Messages decode path.
func TestRawArgs_NonStream(t *testing.T) {
	t.Parallel()
	utf8 := `{"path":"` + "\xff" + `file.txt"}`
	nonCanonical := `{ "b" : 2 , "a" : 1 }`
	first := `{ "first" : "` + "\xff" + `" }`
	second := `{ "second" : "` + "\xfe" + `" }`
	tests := []struct {
		name      string
		body      func(*testing.T) []byte
		wantCalls int
		check     func(*testing.T, []llm.ToolCallData)
	}{
		{
			name:      "invalid UTF-8 survives",
			body:      func(t *testing.T) []byte { return rawInputJSON(t, utf8) },
			wantCalls: 1,
			check: func(t *testing.T, calls []llm.ToolCallData) {
				got := []byte(calls[0].WireArguments())
				want := []byte(utf8)
				if !bytes.Equal(got, want) {
					t.Fatalf("non-stream Arguments = %q (% x), want %q (% x)", got, got, want, want)
				}
				if bytes.Contains(got, []byte{0xEF, 0xBF, 0xBD}) {
					t.Fatalf("non-stream Arguments contains U+FFFD, want raw 0xff preserved: % x", got)
				}
			},
		},
		{
			name:      "non-canonical JSON keeps canonical arguments and original spelling",
			body:      func(t *testing.T) []byte { return rawInputJSON(t, nonCanonical) },
			wantCalls: 1,
			check: func(t *testing.T, calls []llm.ToolCallData) {
				c := calls[0]
				if string(c.Arguments) != `{"b":2,"a":1}` || c.WireArguments() != nonCanonical {
					t.Fatalf("Arguments = %q, WireArguments = %q", c.Arguments, c.WireArguments())
				}
			},
		},
		{
			name: "null input falls back to one tool call",
			body: func(*testing.T) []byte {
				return []byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-x","content":[{"type":"tool_use","id":"toolu_1","name":"f","input":null}],"stop_reason":"tool_use"}`)
			},
			wantCalls: 1,
		},
		{
			name: "multiple tool calls keep their index",
			body: func(*testing.T) []byte {
				return []byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-x-wire","content":[` +
					`{"type":"tool_use","id":"toolu_1","name":"first","input":` + first + `},` +
					`{"type":"tool_use","id":"toolu_2","name":"second","input":` + second + `}` +
					`],"stop_reason":"tool_use"}`)
			},
			wantCalls: 2,
			check: func(t *testing.T, calls []llm.ToolCallData) {
				assertRawArgsByIndex(t, toolCallArguments(calls), [][]byte{[]byte(first), []byte(second)})
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			calls := decodeAnthropicCalls(t, tt.body(t))
			if len(calls) != tt.wantCalls {
				t.Fatalf("got %d tool calls, want %d", len(calls), tt.wantCalls)
			}
			if tt.check != nil {
				tt.check(t, calls)
			}
		})
	}
}

// TestRawArgs_Stream covers raw tool_use input capture and fallbacks on the
// streaming Messages decode path.
func TestRawArgs_Stream(t *testing.T) {
	t.Parallel()
	utf8 := `{"path":"` + "\xff" + `file.txt"}`
	nonCanonical := `{ "b" : 2 , "a" : 1 }`
	first := `{ "first" : "` + "\xff" + `" }`
	second := `{ "second" : "` + "\xfe" + `" }`
	firstToken := string(jsonStringToken(first))
	secondToken := string(jsonStringToken(second))
	emptyInputSSE := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-x-wire\",\"content\":[],\"usage\":{\"input_tokens\":7,\"output_tokens\":0}}}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\"f\",\"input\":{}}}\n\n" +
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":3}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	tests := []struct {
		name      string
		body      func(*testing.T) string
		wantCalls int
		check     func(*testing.T, []llm.ToolCallData)
	}{
		{
			name:      "invalid UTF-8 survives",
			body:      func(*testing.T) string { return rawArgsAnthropicSSE(utf8) },
			wantCalls: 1,
			check: func(t *testing.T, calls []llm.ToolCallData) {
				got := []byte(calls[0].WireArguments())
				want := []byte(utf8)
				if !bytes.Equal(got, want) {
					t.Fatalf("stream Arguments = %q (% x), want %q (% x)", got, got, want, want)
				}
				if bytes.Contains(got, []byte{0xEF, 0xBF, 0xBD}) {
					t.Fatalf("stream Arguments contains U+FFFD, want raw 0xff preserved: % x", got)
				}
			},
		},
		{
			name:      "non-canonical JSON survives",
			body:      func(*testing.T) string { return rawArgsAnthropicSSE(nonCanonical) },
			wantCalls: 1,
			check: func(t *testing.T, calls []llm.ToolCallData) {
				got := []byte(calls[0].WireArguments())
				want := []byte(nonCanonical)
				if !bytes.Equal(got, want) {
					t.Fatalf("stream Arguments = %q, want %q (non-canonical JSON should not be re-marshaled)", got, want)
				}
			},
		},
		{
			name:      "empty tool input still completes",
			body:      func(*testing.T) string { return emptyInputSSE },
			wantCalls: 1,
		},
		{
			name: "multiple tool calls keep their index",
			body: func(*testing.T) string {
				return "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-x-wire\",\"content\":[],\"usage\":{\"input_tokens\":7,\"output_tokens\":0}}}\n\n" +
					"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\"first\",\"input\":{}}}\n\n" +
					"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":" + firstToken + "}}\n\n" +
					"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
					"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_2\",\"name\":\"second\",\"input\":{}}}\n\n" +
					"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":" + secondToken + "}}\n\n" +
					"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n" +
					"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":3}}\n\n" +
					"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
			},
			wantCalls: 2,
			check: func(t *testing.T, calls []llm.ToolCallData) {
				assertRawArgsByIndex(t, toolCallArguments(calls), [][]byte{[]byte(first), []byte(second)})
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			calls := decodeAnthropicStreamCalls(t, tt.body(t))
			if len(calls) != tt.wantCalls {
				t.Fatalf("got %d tool calls, want %d", len(calls), tt.wantCalls)
			}
			if tt.check != nil {
				tt.check(t, calls)
			}
		})
	}
}

// TestRawArgs_NonStream_FocusedBodyDecodes pins how many focused raw-args
// body decodes the non-streaming path performs for a response with tool_use
// blocks versus a tool-free response.
// Not parallel: it swaps the package-level rawArgsBodyDecode seam.
func TestRawArgs_NonStream_FocusedBodyDecodes(t *testing.T) {
	first := `{ "first" : "` + "\xff" + `" }`
	second := `{ "second" : "` + "\xfe" + `" }`
	third := `{ "third" : "` + "\xfd" + `" }`
	tests := []struct {
		name        string
		body        []byte
		want        [][]byte
		wantDecodes int
	}{
		{
			name: "several tool_use blocks decode once",
			body: []byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-x-wire","content":[` +
				`{"type":"text","text":"hello"},` +
				`{"type":"tool_use","id":"toolu_1","name":"first","input":` + first + `},` +
				`{"type":"tool_use","id":"toolu_2","name":"second","input":` + second + `},` +
				`{"type":"tool_use","id":"toolu_3","name":"third","input":` + third + `}` +
				`],"stop_reason":"tool_use"}`),
			want:        [][]byte{[]byte(first), []byte(second), []byte(third)},
			wantDecodes: 1,
		},
		{
			name:        "tool-free response decodes nothing",
			body:        []byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-x-wire","content":[{"type":"text","text":"hello"}],"stop_reason":"end_turn"}`),
			want:        nil,
			wantDecodes: 0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			decodes := countRawArgsBodyDecodes(t)
			calls := decodeAnthropicCalls(t, tt.body)
			assertRawArgsByIndex(t, toolCallArguments(calls), tt.want)
			if *decodes != tt.wantDecodes {
				t.Fatalf("focused raw-args body decodes = %d, want %d", *decodes, tt.wantDecodes)
			}
		})
	}
}
