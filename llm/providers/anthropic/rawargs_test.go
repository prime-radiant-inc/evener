package anthropic

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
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

// --- Streaming ---

// rawArgsAnthropicSSE builds an Anthropic Messages SSE stream where the
// tool_use arguments arrive via input_json_delta events. The partial_json
// content may contain invalid UTF-8 bytes.
func rawArgsAnthropicSSE(argsContent string) string {
	return "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-x-wire\",\"content\":[],\"usage\":{\"input_tokens\":7,\"output_tokens\":0}}}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\"write_file\",\"input\":{}}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":" + string(jsonStringToken(argsContent)) + "}}\n\n" +
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":3}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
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
