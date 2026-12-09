package google

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"primeradiant.com/evener/llm"
)

// functionCallDeltaSSE builds a stream whose function call settles from the
// given argument fragments. Each delta frame carries one fragment as a JSON
// string; junk is appended after the frame's object to exercise trailing bytes.
func functionCallDeltaSSE(fragments [][]byte, junk string, partial bool) string {
	field := "arguments"
	if partial {
		field = "partial_arguments"
	}
	frames := [][2]string{
		{"step.start", `{"event_type":"step.start","index":0,"step":{"type":"function_call","id":"call_1","name":"write_file","arguments":{}}}`},
	}
	for _, frag := range fragments {
		var data strings.Builder
		data.WriteString(`{"event_type":"step.delta","index":0,"delta":{"type":"arguments_delta","` + field + `":`)
		data.Write(quoteFragmentRaw(frag))
		data.WriteString(`}}` + junk)
		frames = append(frames, [2]string{"step.delta", data.String()})
	}
	frames = append(frames,
		[2]string{"step.stop", `{"event_type":"step.stop","index":0}`},
		[2]string{"interaction.completed", `{"event_type":"interaction.completed","interaction":{"id":"int_delta","model":"delta-model","status":"requires_action"}}`},
	)
	return buildSSE(frames...)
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
	final, events, err := runInteractionsSSETest(t, functionCallDeltaSSE(fragments, "", false), "google-delta", "delta-model", false)
	if err != nil {
		t.Fatalf("stream error: %v", err)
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
	final, events, err := runInteractionsSSETest(t, functionCallDeltaSSE(fragments, " trailing", false), "google-delta", "delta-model", false)
	if err != nil {
		t.Fatalf("stream error: %v", err)
	}
	got := scatteredArguments(events)
	if !bytes.Equal(got, want) {
		t.Fatalf("streamed argument fragments = %q (% x), want %q (% x)", got, got, want, want)
	}
	if bytes.Contains(got, []byte{0xff}) {
		t.Fatalf("streamed argument fragments kept raw 0xff despite trailing bytes: % x", got)
	}
	if len(final.ToolCalls()) != 1 {
		t.Fatalf("got %d tool calls, want 1", len(final.ToolCalls()))
	}
}

func TestInteractionsStreamArgumentFragmentsKeepRawObjectToken(t *testing.T) {
	t.Parallel()
	// A non-string token reaches the stream as its own bytes, so distinctive
	// spacing in the wire token survives.
	want := []byte("{ \"a\" : 1 }")
	final, events, err := runInteractionsSSETest(t, functionCallDeltaSSE([][]byte{want}, "", false), "google-delta", "delta-model", false)
	if err != nil {
		t.Fatalf("stream error: %v", err)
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
	final, events, err := runInteractionsSSETest(t, functionCallDeltaSSE([][]byte{want}, "", true), "google-delta", "delta-model", false)
	if err != nil {
		t.Fatalf("stream error: %v", err)
	}
	if got := scatteredArguments(events); !bytes.Equal(got, want) {
		t.Fatalf("streamed argument fragments = %q, want %q", got, want)
	}
	calls := final.ToolCalls()
	if len(calls) != 1 || !bytes.Equal([]byte(calls[0].WireArguments()), want) {
		t.Fatalf("settled arguments = %+v, want %q", calls, want)
	}
}
