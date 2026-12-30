package google

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"primeradiant.com/evener/llm"
)

// argFragment is one argument value for a delta frame: text is sent as a JSON
// string token, while raw is sent as its own pre-encoded JSON token so a test
// can exercise non-string wire shapes.
type argFragment struct {
	text string
	raw  []byte
}

func (f argFragment) token() []byte {
	if f.raw != nil {
		return f.raw
	}
	return quoteFragmentRaw([]byte(f.text))
}

// functionCallDeltaSSE builds a stream whose function call settles from the
// given argument fragments. junk is appended after each frame's object to
// exercise trailing bytes.
func functionCallDeltaSSE(fragments []argFragment, junk string, partial bool) string {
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
		data.Write(frag.token())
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
	fragments := []argFragment{{text: `{"path":"` + "\xff"}, {text: `file.txt"}`}}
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
	fragments := []argFragment{{text: `{"path":"` + "\xff" + `file.txt"}`}}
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
	final, events, err := runInteractionsSSETest(t, functionCallDeltaSSE([]argFragment{{raw: want}}, "", false), "google-delta", "delta-model", false)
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
	final, events, err := runInteractionsSSETest(t, functionCallDeltaSSE([]argFragment{{text: string(want)}}, "", true), "google-delta", "delta-model", false)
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

// TestExtractDeltaArgFragmentFromTypedDelta pins the byte-faithful fragment
// rules on the typed delta view: a string token without replacement characters
// returns its decoded value, a string carrying raw invalid UTF-8 returns its
// raw bytes whenever the frame held only that JSON value, and a frame with
// trailing bytes keeps the primary decode's replacement-character spelling.
func TestExtractDeltaArgFragmentFromTypedDelta(t *testing.T) {
	t.Parallel()
	rawInvalid := json.RawMessage(`"{\"path\":\"` + "\xff" + `"`)
	decodedInvalid := []byte(`{"path":"` + "\uFFFD")
	rawInvalidBytes := []byte(`{"path":"` + "\xff")
	cases := []struct {
		name     string
		delta    interactionDelta
		rawClean bool
		want     []byte
	}{
		{
			name:     "string token",
			delta:    interactionDelta{Arguments: json.RawMessage(`"{\"a\":1}"`)},
			rawClean: true,
			want:     []byte(`{"a":1}`),
		},
		{
			name:     "string token with trailing bytes",
			delta:    interactionDelta{Arguments: json.RawMessage(`"{\"a\":1}"`)},
			rawClean: false,
			want:     []byte(`{"a":1}`),
		},
		{
			name:     "invalid utf8 preserved on a clean frame",
			delta:    interactionDelta{Arguments: rawInvalid},
			rawClean: true,
			want:     rawInvalidBytes,
		},
		{
			name:     "invalid utf8 decoded on a frame with trailing bytes",
			delta:    interactionDelta{Arguments: rawInvalid},
			rawClean: false,
			want:     decodedInvalid,
		},
		{
			name:     "partial arguments fallback",
			delta:    interactionDelta{PartialArguments: json.RawMessage(`"{\"b\":2}"`)},
			rawClean: true,
			want:     []byte(`{"b":2}`),
		},
		{
			name:     "null arguments fall back to partial arguments",
			delta:    interactionDelta{Arguments: json.RawMessage(`null`), PartialArguments: json.RawMessage(`"{\"b\":2}"`)},
			rawClean: true,
			want:     []byte(`{"b":2}`),
		},
		{
			name:     "raw object token",
			delta:    interactionDelta{Arguments: json.RawMessage(`{"a":1}`)},
			rawClean: true,
			want:     []byte(`{"a":1}`),
		},
		{
			name:     "raw object token with trailing bytes",
			delta:    interactionDelta{Arguments: json.RawMessage(`{"a":1}`)},
			rawClean: false,
			want:     []byte(`{"a":1}`),
		},
		{
			name:     "absent arguments",
			delta:    interactionDelta{},
			rawClean: true,
			want:     nil,
		},
		{
			name:     "null arguments",
			delta:    interactionDelta{Arguments: json.RawMessage(`null`)},
			rawClean: true,
			want:     nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := extractDeltaArgFragment(tc.delta, tc.rawClean)
			if !bytes.Equal(got, tc.want) {
				t.Fatalf("extractDeltaArgFragment = %q (% x), want %q (% x)", got, got, tc.want, tc.want)
			}
		})
	}
}
