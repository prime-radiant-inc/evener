package google

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"testing"

	"primeradiant.com/evener/llm"
)

// streamInteractionEvents drives a recorded Interactions stream end to end and
// returns every event the decoder emitted alongside the final response.
func streamInteractionEvents(sse []byte) ([]llm.StreamEvent, *llm.Response, bool) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resp := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(sse))}
	s := llm.NewChanStream(cancel)
	go decodeInteractionStream(ctx, cancel, resp, s, llm.Request{Model: "delta-model"}, "google-delta", "delta-model", "http://delta.local/endpoint", llm.APILogCredentialMaterial{}, nil, false, false, nil)

	var events []llm.StreamEvent
	var final *llm.Response
	sawError := false
	for ev := range s.Events() {
		switch ev.Type {
		case llm.StreamEventError:
			sawError = true
		case llm.StreamEventFinish:
			final = ev.Response
		default:
			events = append(events, ev)
		}
	}
	return events, final, sawError
}

// functionCallDeltaSSE builds a stream whose function call settles from the
// given argument fragments. Each delta frame carries one fragment as a JSON
// string; junk is appended after the frame's object to exercise trailing bytes.
func functionCallDeltaSSE(fragments [][]byte, junk string, partial bool) []byte {
	field := "arguments"
	if partial {
		field = "partial_arguments"
	}
	var b bytes.Buffer
	b.WriteString("event: step.start\n")
	b.WriteString(`data: {"event_type":"step.start","index":0,"step":{"type":"function_call","id":"call_1","name":"write_file","arguments":{}}}` + "\n\n")
	for _, frag := range fragments {
		b.WriteString("event: step.delta\n")
		b.WriteString(`data: {"event_type":"step.delta","index":0,"delta":{"type":"arguments_delta","` + field + `":`)
		b.Write(quoteFragmentRaw(frag))
		b.WriteString(`}}` + junk + "\n\n")
	}
	b.WriteString("event: step.stop\n")
	b.WriteString(`data: {"event_type":"step.stop","index":0}` + "\n\n")
	b.WriteString("event: interaction.completed\n")
	b.WriteString(`data: {"event_type":"interaction.completed","interaction":{"id":"int_delta","model":"delta-model","status":"requires_action"}}` + "\n\n")
	return b.Bytes()
}

// quoteFragmentRaw wraps fragment in JSON string quotes while passing bytes
// that are not valid UTF-8 through untouched. json.Marshal would replace them
// with U+FFFD, destroying the bytes under test.
func quoteFragmentRaw(frag []byte) []byte {
	var b bytes.Buffer
	b.WriteByte('"')
	for _, c := range frag {
		switch c {
		case '"', '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if c < 0x20 {
				fmt.Fprintf(&b, `\u%04x`, c)
				continue
			}
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
	return b.Bytes()
}

// scatteredArguments concatenates the argument bytes the decoder streamed for
// the single function call.
func scatteredArguments(events []llm.StreamEvent) []byte {
	var out []byte
	for _, ev := range events {
		if ev.Type == llm.StreamEventToolCallDelta && ev.ToolCall != nil {
			out = append(out, ev.ToolCall.Arguments...)
		}
	}
	return out
}

func TestInteractionsStreamArgumentFragmentsPreserveInvalidUTF8(t *testing.T) {
	t.Parallel()
	want := []byte(`{"path":"` + "\xff" + `file.txt"}`)
	fragments := [][]byte{[]byte(`{"path":"` + "\xff"), []byte(`file.txt"}`)}
	events, final, sawError := streamInteractionEvents(functionCallDeltaSSE(fragments, "", false))
	if sawError || final == nil {
		t.Fatalf("stream ended in an error (sawError=%v, final=%v)", sawError, final)
	}
	got := scatteredArguments(events)
	if !bytes.Equal(got, want) {
		t.Fatalf("streamed argument fragments = %q (% x), want %q (% x)", got, got, want, want)
	}
	if bytes.Contains(got, []byte{0xEF, 0xBF, 0xBD}) {
		t.Fatalf("streamed argument fragments contain U+FFFD, want raw 0xff preserved: % x", got)
	}
	calls := final.ToolCalls()
	if len(calls) != 1 {
		t.Fatalf("got %d tool calls, want 1", len(calls))
	}
	if wire := []byte(calls[0].WireArguments()); !bytes.Equal(wire, want) {
		t.Fatalf("settled arguments = %q (% x), want %q (% x)", wire, wire, want, want)
	}
}

func TestInteractionsStreamArgumentFragmentsTrailingJunkUseDecodedSpelling(t *testing.T) {
	t.Parallel()
	// Trailing bytes make a whole-buffer re-decode impossible, so the fragment
	// keeps the primary decode's replacement-character view.
	want := []byte(`{"path":"` + "\uFFFD" + `file.txt"}`)
	fragments := [][]byte{[]byte(`{"path":"` + "\xff" + `file.txt"}`)}
	events, final, sawError := streamInteractionEvents(functionCallDeltaSSE(fragments, " trailing", false))
	if sawError || final == nil {
		t.Fatalf("stream ended in an error (sawError=%v, final=%v)", sawError, final)
	}
	got := scatteredArguments(events)
	if !bytes.Equal(got, want) {
		t.Fatalf("streamed argument fragments = %q (% x), want %q (% x)", got, got, want, want)
	}
	if bytes.Contains(got, []byte{0xff}) {
		t.Fatalf("streamed argument fragments kept raw 0xff despite trailing bytes: % x", got)
	}
}

func TestInteractionsStreamArgumentFragmentsKeepRawObjectToken(t *testing.T) {
	t.Parallel()
	want := []byte(`{"a":1}`)
	events, final, sawError := streamInteractionEvents(functionCallDeltaSSE([][]byte{want}, "", false))
	if sawError || final == nil {
		t.Fatalf("stream ended in an error (sawError=%v, final=%v)", sawError, final)
	}
	if got := scatteredArguments(events); !bytes.Equal(got, want) {
		t.Fatalf("streamed argument fragments = %q, want %q", got, want)
	}
	calls := final.ToolCalls()
	if len(calls) != 1 || !bytes.Equal([]byte(calls[0].WireArguments()), want) {
		t.Fatalf("settled arguments = %+v, want %q", calls, want)
	}
}

func TestInteractionsStreamArgumentFragmentsFallBackToPartialArguments(t *testing.T) {
	t.Parallel()
	want := []byte(`{"path":"a.txt"}`)
	events, final, sawError := streamInteractionEvents(functionCallDeltaSSE([][]byte{want}, "", true))
	if sawError || final == nil {
		t.Fatalf("stream ended in an error (sawError=%v, final=%v)", sawError, final)
	}
	if got := scatteredArguments(events); !bytes.Equal(got, want) {
		t.Fatalf("streamed argument fragments = %q, want %q", got, want)
	}
	calls := final.ToolCalls()
	if len(calls) != 1 || !bytes.Equal([]byte(calls[0].WireArguments()), want) {
		t.Fatalf("settled arguments = %+v, want %q", calls, want)
	}
}
