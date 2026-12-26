package chatcompletions

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// rawArgsBody builds a Chat Completions response body whose tool-call
// arguments field carries the given raw content as a JSON string value.
// The body is returned as raw bytes so the decode can capture them before
// the lossy map[string]any coercion.
func rawArgsBody(t *testing.T, argsContent string) []byte {
	t.Helper()
	return []byte(`{"id":"chatcmpl-1","model":"m-wire","choices":[{"index":0,"message":{"role":"assistant","tool_calls":[` +
		`{"id":"call_1","type":"function","function":{"name":"write_file","arguments":` + string(jsonStringToken(argsContent)) + `}}` +
		`]},"finish_reason":"tool_calls"}]}`)
}

// jsonStringToken builds a JSON string token (with surrounding quotes) from
// raw content, escaping only the characters JSON requires for a valid
// string token while preserving raw bytes >= 0x80. This is the inverse of
// rawStringContent: it produces a token that rawStringContent can decode
// back to the original content byte-identically.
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

// decodeRawArgsComplete runs the chatcompletions Complete decode path with a
// scripted response body and returns the tool-call Arguments from the
// decoded response.
func decodeRawArgsComplete(t *testing.T, body []byte) []byte {
	t.Helper()
	calls := decodeRawArgsCompleteMany(t, body)
	if len(calls) != 1 {
		t.Fatalf("got %d tool calls, want 1", len(calls))
	}
	return calls[0]
}

// When raw capture succeeds, the adapter must rescue the chosen argument
// string once per tool call, not rescue the fallback and then rescue the raw
// string again.
func TestRawArgs_NonStream_RescuesOncePerToolCall(t *testing.T) {
	// Not parallel: swaps the package's rescueClaudeXMLArgsHook seam.
	calls := 0
	rescueClaudeXMLArgsHook = func() { calls++ }
	t.Cleanup(func() { rescueClaudeXMLArgsHook = nil })

	body := rawArgsBody(t, `{"path":"x"}`)
	decodeRawArgsComplete(t, body)
	if calls != 1 {
		t.Fatalf("rescueClaudeXMLArgs calls = %d, want 1 per tool call", calls)
	}
}

// --- Streaming ---

// rawArgsStreamSSE builds a Chat Completions SSE stream where the tool-call
// arguments are delivered in fragments. The arguments content may contain
// invalid UTF-8 bytes.
func rawArgsStreamSSE(argsContent string) string {
	return "data: {\"id\":\"c1\",\"model\":\"m-wire\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"write_file\",\"arguments\":" + string(jsonStringToken(argsContent)) + "}}]}}]}\n\n" +
		"data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n" +
		"data: [DONE]\n\n"
}

func TestRawArgs_Stream_ToolCallDeltaPreservesRawBytes(t *testing.T) {
	t.Parallel()
	args := `{"path":"` + "\xff" + `file.txt"}`
	srv, _ := server(t, http.StatusOK, rawArgsStreamSSE(args))
	res := liveRes(srv, func(c *registry.Caps) { c.FinishReasonMap = map[string]string{"tool_calls": "tool_calls"} })
	s, err := (&Protocol{Client: srv.Client()}).Stream(context.Background(), llm.ShapeRequest(userReq("hi"), res), res)
	if err != nil {
		t.Fatal(err)
	}
	var got []byte
	for ev := range s.Events() {
		if ev.Type == llm.StreamEventError {
			t.Fatalf("stream error: %v", ev.Err)
		}
		if ev.Type == llm.StreamEventToolCallDelta && ev.ToolCall != nil {
			got = append(got, ev.ToolCall.Arguments...)
		}
	}
	if !bytes.Equal(got, []byte(args)) {
		t.Fatalf("ToolCallDelta Arguments = %q (% x), want %q (% x)", got, got, args, []byte(args))
	}
}

func decodeRawArgsCompleteMany(t *testing.T, body []byte) [][]byte {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	res := resolved(func(c *registry.Caps) { c.FinishReasonMap = map[string]string{"tool_calls": "tool_calls"} })
	res.Transport = registry.Transport{Auth: registry.AuthBearer, BaseURL: srv.URL + "/v1", Endpoint: "/chat/completions", StreamEndpoint: "/chat/completions", ModelsEndpoint: "/models", CountTokensEndpoint: registry.EndpointUnsupported}
	res.Credential = registry.Credential{Value: "k-1", Source: "api_key"}
	resp, err := (&Protocol{Client: srv.Client()}).Complete(context.Background(), llm.ShapeRequest(userReq("hi"), res), res)
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	return toolCallArguments(resp)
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

// chatManyBody builds a Chat Completions body whose message carries a content
// part before the given tool-call fragments.
func chatManyBody(calls ...string) []byte {
	return []byte(`{"id":"chatcmpl-1","model":"m-wire","choices":[{"index":0,"message":{"role":"assistant","content":"hello","tool_calls":[` +
		strings.Join(calls, ",") +
		`]},"finish_reason":"tool_calls"}]}`)
}

// rawArgsChunkedSSE builds a single-tool-call stream that delivers frags as
// one chunk each. Every fragment is escaped on its own, so each chunk is a
// complete JSON chunk and a fragment boundary may land anywhere in the
// assembled arguments, including beside a JSON escape.
func rawArgsChunkedSSE(frags []string) string {
	var b strings.Builder
	for _, frag := range frags {
		b.WriteString(`data: {"id":"c1","model":"m-wire","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"write_file","arguments":`)
		b.Write(jsonStringToken(frag))
		b.WriteString("}}]}}]}\n\n")
	}
	b.WriteString("data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
	b.WriteString("data: [DONE]\n\n")
	return b.String()
}

// argContent is the assembled tool arguments for the split tests. It holds a
// JSON \u escape, an escaped backslash pair and a multi-byte rune, so the
// split cases below put a chunk boundary beside each of them.
const argContent = `{"path":"a\\b","u":"\u00e9","q":"say \"hi\"","note":"é"}`

// argContentUnits returns the smallest fragments a provider can delimit: one
// rune each, so every boundary between two units escapes to a valid chunk.
func argContentUnits(content string) []string {
	units := make([]string, 0, len(content))
	for _, r := range content {
		units = append(units, string(r))
	}
	return units
}

// TestRawArgs_Stream_ChunkWithoutArgumentsCarriesNoFragment pins that a
// chunk whose tool-call entry omits arguments, or sends null or "", still
// assembles the fragments the rest of the stream carries, and emits no
// tool-call delta for the empty one. A delta with no argument bytes is not a
// tool-call delta: the adapter only reports argument content.
func TestRawArgs_Stream_ChunkWithoutArgumentsCarriesNoFragment(t *testing.T) {
	t.Parallel()
	for name, emptyToken := range map[string]string{
		"absent": ``,
		"null":   `,"arguments":null`,
		"empty":  `,"arguments":""`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rest := []string{`{"a`, `":`, `1}`}
			sseBody := "data: {\"id\":\"c1\",\"model\":\"m-wire\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"write_file\"" + emptyToken + "}}]}}]}\n\n" +
				rawArgsChunkedSSE(rest)

			srv, _ := server(t, http.StatusOK, sseBody)
			res := liveRes(srv, func(c *registry.Caps) { c.FinishReasonMap = map[string]string{"tool_calls": "tool_calls"} })
			s, err := (&Protocol{Client: srv.Client()}).Stream(context.Background(), llm.ShapeRequest(userReq("hi"), res), res)
			if err != nil {
				t.Fatal(err)
			}
			var deltaBytes []byte
			var deltas int
			var final *llm.Response
			for ev := range s.Events() {
				if ev.Type == llm.StreamEventError {
					t.Fatalf("stream error: %v", ev.Err)
				}
				if ev.Type == llm.StreamEventToolCallDelta && ev.ToolCall != nil {
					deltas++
					if len(ev.ToolCall.Arguments) == 0 {
						t.Fatalf("tool-call delta %d carries no argument bytes", deltas)
					}
					deltaBytes = append(deltaBytes, ev.ToolCall.Arguments...)
				}
				if ev.Type == llm.StreamEventFinish {
					final = ev.Response
				}
			}
			if final == nil {
				t.Fatal("stream ended without a finish event")
			}
			want := []byte(strings.Join(rest, ""))
			if deltas != len(rest) {
				t.Fatalf("tool-call deltas = %d, want %d", deltas, len(rest))
			}
			if !bytes.Equal(deltaBytes, want) {
				t.Fatalf("delta Arguments = %q, want %q", deltaBytes, want)
			}
			assertRawArgsByIndex(t, toolCallArguments(*final), [][]byte{want})
		})
	}
}

// TestRawArgs_Stream_NonStringArgumentsSkipTheChunk pins that an arguments
// token that is not a JSON string still fails its chunk's decode, so the
// chunk rides out as a raw passthrough provider event and starts no tool
// call. Degrade, never drop: a rejected token is reported, not silently
// coerced into argument bytes.
func TestRawArgs_Stream_NonStringArgumentsSkipTheChunk(t *testing.T) {
	t.Parallel()
	for name, token := range map[string]string{
		"number": `123`,
		"object": `{"a":1}`,
		"bool":   `true`,
		"array":  `[1]`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			sseBody := "data: {\"id\":\"c1\",\"model\":\"m-wire\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"f\",\"arguments\":" + token + "}}]}}]}\n\n" +
				"data: [DONE]\n\n"
			srv, _ := server(t, http.StatusOK, sseBody)
			res := liveRes(srv, func(c *registry.Caps) { c.FinishReasonMap = map[string]string{"tool_calls": "tool_calls"} })
			s, err := (&Protocol{Client: srv.Client()}).Stream(context.Background(), llm.ShapeRequest(userReq("hi"), res), res)
			if err != nil {
				t.Fatal(err)
			}
			var passThrough int
			var final *llm.Response
			for ev := range s.Events() {
				switch ev.Type {
				case llm.StreamEventError:
					t.Fatalf("stream error: %v", ev.Err)
				case llm.StreamEventProviderEvent:
					passThrough++
				case llm.StreamEventToolCallStart, llm.StreamEventToolCallDelta, llm.StreamEventToolCallEnd:
					t.Fatalf("chunk with a non-string %s arguments token produced a %s event", name, ev.Type)
				case llm.StreamEventFinish:
					final = ev.Response
				}
			}
			if passThrough != 1 {
				t.Fatalf("raw passthrough events = %d, want 1", passThrough)
			}
			if final == nil {
				t.Fatal("stream ended without a finish event")
			}
			if calls := final.ToolCalls(); len(calls) != 0 {
				t.Fatalf("tool calls = %d, want 0", len(calls))
			}
		})
	}
}

func decodeRawArgsStreamMany(t *testing.T, sseBody string) [][]byte {
	t.Helper()
	srv, _ := server(t, http.StatusOK, sseBody)
	res := liveRes(srv, func(c *registry.Caps) { c.FinishReasonMap = map[string]string{"tool_calls": "tool_calls"} })
	s, err := (&Protocol{Client: srv.Client()}).Stream(context.Background(), llm.ShapeRequest(userReq("hi"), res), res)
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
	return toolCallArguments(*final)
}

func toolCallArguments(resp llm.Response) [][]byte {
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

// TestRawArgs_NonStream covers raw tool-call argument capture and fallbacks
// on the non-streaming chatcompletions decode path.
func TestRawArgs_NonStream(t *testing.T) {
	t.Parallel()
	utf8 := `{"path":"` + "\xff" + `file.txt"}`
	nonCanonical := `{ "b" : 2 , "a" : 1 }`
	first := `{ "first" : "` + "\xff" + `" }`
	second := `{ "second" : "` + "\xfe" + `" }`
	tests := []struct {
		name              string
		body              func(*testing.T) []byte
		want              [][]byte
		rejectReplacement bool
	}{
		{
			name:              "invalid UTF-8 survives",
			body:              func(t *testing.T) []byte { return rawArgsBody(t, utf8) },
			want:              [][]byte{[]byte(utf8)},
			rejectReplacement: true,
		},
		{
			name: "non-canonical JSON survives",
			body: func(t *testing.T) []byte { return rawArgsBody(t, nonCanonical) },
			want: [][]byte{[]byte(nonCanonical)},
		},
		{
			name: "null arguments fall back to empty",
			body: func(*testing.T) []byte {
				return []byte(`{"id":"r1","model":"m","choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":null}}]},"finish_reason":"tool_calls"}]}`)
			},
			want: [][]byte{[]byte("")},
		},
		{
			name: "multiple tool calls keep their index",
			body: func(*testing.T) []byte {
				return []byte(`{"id":"chatcmpl-1","model":"m-wire","choices":[{"index":0,"message":{"role":"assistant","tool_calls":[` +
					`{"id":"call_1","type":"function","function":{"name":"first","arguments":` + string(jsonStringToken(first)) + `}},` +
					`{"id":"call_2","type":"function","function":{"name":"second","arguments":` + string(jsonStringToken(second)) + `}}` +
					`]},"finish_reason":"tool_calls"}]}`)
			},
			want: [][]byte{[]byte(first), []byte(second)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := decodeRawArgsCompleteMany(t, tt.body(t))
			assertRawArgsByIndex(t, got, tt.want)
			if tt.rejectReplacement {
				for _, args := range got {
					if bytes.Contains(args, []byte{0xEF, 0xBF, 0xBD}) {
						t.Fatalf("non-stream Arguments contains U+FFFD, want raw 0xff preserved: % x", args)
					}
				}
			}
		})
	}
}

// TestRawArgs_Stream covers raw tool-call argument capture and fallbacks on
// the streaming chatcompletions decode path.
func TestRawArgs_Stream(t *testing.T) {
	t.Parallel()
	utf8 := `{"path":"` + "\xff" + `file.txt"}`
	nonCanonical := `{ "b" : 2 , "a" : 1 }`
	first := `{ "first" : "` + "\xff" + `" }`
	second := `{ "second" : "` + "\xfe" + `" }`
	duplicate := `{"path":"a"}`
	tests := []struct {
		name              string
		body              func(*testing.T) string
		want              [][]byte
		rejectReplacement bool
	}{
		{
			name:              "invalid UTF-8 survives",
			body:              func(*testing.T) string { return rawArgsStreamSSE(utf8) },
			want:              [][]byte{[]byte(utf8)},
			rejectReplacement: true,
		},
		{
			name: "non-canonical JSON survives",
			body: func(*testing.T) string { return rawArgsStreamSSE(nonCanonical) },
			want: [][]byte{[]byte(nonCanonical)},
		},
		{
			name: "null arguments fall back to empty",
			body: func(*testing.T) string {
				return "data: {\"id\":\"c1\",\"model\":\"m-wire\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"f\",\"arguments\":null}}]}}]}\n\n" +
					"data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n" +
					"data: [DONE]\n\n"
			},
			want: [][]byte{[]byte("")},
		},
		{
			name: "multiple tool calls keep their index",
			body: func(*testing.T) string {
				return "data: {\"id\":\"c1\",\"model\":\"m-wire\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[" +
					`{"index":0,"id":"call_1","type":"function","function":{"name":"first","arguments":` + string(jsonStringToken(first)) + `}},` +
					`{"index":1,"id":"call_2","type":"function","function":{"name":"second","arguments":` + string(jsonStringToken(second)) + `}}` +
					"]}}]}\n\n" +
					"data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n" +
					"data: [DONE]\n\n"
			},
			want: [][]byte{[]byte(first), []byte(second)},
		},
		{
			name: "duplicate arguments key keeps the string",
			body: func(*testing.T) string {
				return "data: {\"id\":\"c1\",\"model\":\"m-wire\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"write_file\",\"arguments\":" + string(jsonStringToken(duplicate)) + ",\"arguments\":null}}]}}]}\n\n" +
					"data: [DONE]\n\n"
			},
			want: [][]byte{[]byte(duplicate)},
		},
		{
			name: "interleaved tool calls keep their index",
			body: func(*testing.T) string {
				first := []string{`{"first":`, `"a`, `\u00e9"}`}
				second := []string{`{"second":`, `"b`, `\\c"}`}
				chunk := func(calls string) string {
					return "data: {\"id\":\"c1\",\"model\":\"m-wire\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[" + calls + "]}}]}\n\n"
				}
				call := func(index int, id, name, frag string) string {
					return `{"index":` + strconv.Itoa(index) + `,"id":"` + id + `","type":"function","function":{"name":"` + name + `","arguments":` + string(jsonStringToken(frag)) + `}}`
				}
				return chunk(call(0, "call_1", "first", first[0])+","+call(1, "call_2", "second", second[0])) +
					chunk(call(1, "call_2", "second", second[1])+","+call(0, "call_1", "first", first[1])) +
					chunk(call(0, "call_1", "first", first[2])+","+call(1, "call_2", "second", second[2])) +
					"data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n" +
					"data: [DONE]\n\n"
			},
			want: [][]byte{
				[]byte(`{"first":"a\u00e9"}`),
				[]byte(`{"second":"b\\c"}`),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := decodeRawArgsStreamMany(t, tt.body(t))
			assertRawArgsByIndex(t, got, tt.want)
			if tt.rejectReplacement {
				for _, args := range got {
					if bytes.Contains(args, []byte{0xEF, 0xBF, 0xBD}) {
						t.Fatalf("stream Arguments contains U+FFFD, want raw 0xff preserved: % x", args)
					}
				}
			}
		})
	}
}

// TestRawArgs_Stream_SplitArguments covers byte-exact reassembly of
// chunked tool-call fragments, including splits beside JSON escapes and
// multi-byte runes.
func TestRawArgs_Stream_SplitArguments(t *testing.T) {
	t.Parallel()
	units := argContentUnits(argContent)
	if len(units) < 8 {
		t.Fatalf("fixture has %d units, want at least 8 to cut between", len(units))
	}
	type testCase struct {
		name  string
		frags []string
		want  []byte
	}
	tests := make([]testCase, 0, len(units)+1)
	for cut := 1; cut < len(units); cut++ {
		tests = append(tests, testCase{
			name:  "cut at unit " + strconv.Itoa(cut) + " of " + strconv.Itoa(len(units)),
			frags: []string{strings.Join(units[:cut], ""), strings.Join(units[cut:], "")},
			want:  []byte(argContent),
		})
	}
	tests = append(tests,
		testCase{name: "one rune per chunk", frags: units, want: []byte(argContent)},
		testCase{
			name:  "multi-byte rune split across chunks",
			frags: []string{`{"note":"` + "\xc3", "\xa9" + `"}`},
			want:  []byte(`{"note":"` + "\xc3\xa9" + `"}`),
		},
	)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := decodeRawArgsStreamMany(t, rawArgsChunkedSSE(tt.frags))
			assertRawArgsByIndex(t, got, [][]byte{tt.want})
		})
	}
}

// TestRawArgs_FocusedBodyDecodes pins the focused raw-args body decode count
// on each decode path.
// Not parallel: it swaps the package-level rawArgsBodyDecode seam.
func TestRawArgs_FocusedBodyDecodes(t *testing.T) {
	first := `{ "first" : "` + "\xff" + `" }`
	second := `{ "second" : "` + "\xfe" + `" }`
	third := `{ "third" : "` + "\xfd" + `" }`
	threeCalls := chatManyBody(
		`{"id":"call_1","type":"function","function":{"name":"first","arguments":`+string(jsonStringToken(first))+`}}`,
		`{"id":"call_2","type":"function","function":{"name":"second","arguments":`+string(jsonStringToken(second))+`}}`,
		`{"id":"call_3","type":"function","function":{"name":"third","arguments":`+string(jsonStringToken(third))+`}}`,
	)
	tests := []struct {
		name        string
		decode      func(*testing.T) [][]byte
		want        [][]byte
		wantDecodes int
	}{
		{
			name:        "non-stream response decodes body once",
			decode:      func(t *testing.T) [][]byte { return decodeRawArgsCompleteMany(t, threeCalls) },
			want:        [][]byte{[]byte(first), []byte(second), []byte(third)},
			wantDecodes: 1,
		},
		{
			name: "non-stream tool-free response decodes nothing",
			decode: func(t *testing.T) [][]byte {
				return decodeRawArgsCompleteMany(t, []byte(`{"id":"chatcmpl-1","model":"m-wire","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`))
			},
			want:        nil,
			wantDecodes: 0,
		},
		{
			name: "recorded JSON decodes body once",
			decode: func(t *testing.T) [][]byte {
				resp, err := ExtractRecordedResponse(threeCalls, "m-wire")
				if err != nil {
					t.Fatalf("ExtractRecordedResponse: %v", err)
				}
				return toolCallArguments(resp)
			},
			want:        [][]byte{[]byte(first), []byte(second), []byte(third)},
			wantDecodes: 1,
		},
		{
			name: "stream chunk carries arguments without focused decode",
			decode: func(t *testing.T) [][]byte {
				sseBody := "data: {\"id\":\"c1\",\"model\":\"m-wire\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello\",\"tool_calls\":[" +
					`{"index":0,"id":"call_1","type":"function","function":{"name":"first","arguments":` + string(jsonStringToken(first)) + `}},` +
					`{"index":1,"id":"call_2","type":"function","function":{"name":"second","arguments":` + string(jsonStringToken(second)) + `}},` +
					`{"index":2,"id":"call_3","type":"function","function":{"name":"third","arguments":` + string(jsonStringToken(third)) + `}}` +
					"]}}]}\n\n" +
					"data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n" +
					"data: [DONE]\n\n"
				return decodeRawArgsStreamMany(t, sseBody)
			},
			want:        [][]byte{[]byte(first), []byte(second), []byte(third)},
			wantDecodes: 0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			decodes := countRawArgsBodyDecodes(t)
			got := tt.decode(t)
			assertRawArgsByIndex(t, got, tt.want)
			if *decodes != tt.wantDecodes {
				t.Fatalf("focused raw-args body decodes = %d, want %d", *decodes, tt.wantDecodes)
			}
		})
	}
}
