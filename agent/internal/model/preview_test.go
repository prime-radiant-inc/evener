package model

import (
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest"
)

func previewText(chunks []string) string {
	var call StreamToolCall
	var out strings.Builder
	for _, chunk := range chunks {
		call.AddArguments([]byte(chunk), false)
		out.WriteString(call.Preview(false).Delta)
	}
	return out.String()
}

// TestCommunicatePreviewDecoderHandlesEscapedSlash pins the one escape the
// splitter cannot hand to strconv.UnquoteChar. JSON allows `\/`, and the
// scanner accepts it, but UnquoteChar is a Go rune unquoter and rejects it —
// so a splitter without an explicit case reads `\/` as an incomplete escape and
// stalls the preview at the text before it.
//
// It asserts the decoded TEXT against the whole-message scanner result, not the
// incremental decoder against itself: a test comparing two uses of the same
// broken decoder passes while every user sees a frozen preview.
func TestCommunicatePreviewDecoderHandlesEscapedSlash(t *testing.T) {
	t.Parallel()
	const args = `{"message":"a\/b then more"}`
	want, _, terminated := scanPartialJSONStringBody(`a\/b then more"`)
	if !terminated || want != "a/b then more" {
		t.Fatalf("test setup: scanner decoded %q terminated=%v", want, terminated)
	}
	var d communicatePreviewDecoder
	d.field = "message"
	// One byte per delta: every split lands somewhere, including between the
	// backslash and the slash.
	for i := range len(args) {
		d.message(args[:i+1])
	}
	got, ok := d.message(args)
	if !ok {
		t.Fatal("decoder never found the message field")
	}
	if got != want {
		t.Fatalf("preview message = %q, want %q", got, want)
	}
}

// Every chunking must yield the same text, even inside an escape or a surrogate pair.
func TestCommunicatePreviewDecoderMatchesWholeMessageFeed(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"plain":              `{"content":"hello world"}`,
		"raw UTF-8":          `{"content":"café 😀"}`,
		"escaped quote":      `{"content":"she said \"hi\" loudly"}`,
		"backslash":          `{"content":"a C:\\path\\to\\file"}`,
		"newline escape":     `{"content":"line one\nline two\ttabbed"}`,
		"unicode escape":     `{"content":"caf\u00e9 na\u00efve"}`,
		"surrogate pair":     `{"content":"emoji \ud83d\ude00 end"}`,
		"slash escape":       `{"content":"a\/b"}`,
		"other field first":  `{"intent":"x","content":"after intent"}`,
		"other field after":  `{"content":"before intent","intent":"x"}`,
		"empty":              `{"content":""}`,
		"unterminated":       `{"content":"never closes`,
		"unterminated escap": `{"content":"ends mid escape \`,
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			want := previewText([]string{args})
			var bytewise []string
			for i := range len(args) {
				bytewise = append(bytewise, args[i:i+1])
			}
			if got := previewText(bytewise); got != want {
				t.Fatalf("byte-by-byte decoding = %q, whole-message decoding = %q", got, want)
			}
		})
	}
}

// TestCommunicatePreviewDecoderChunkInvariance splits the same arguments at every
// possible boundary — one split point, mid-escape included — and requires the
// decoded message to match the unsplit result. Two-way splits cover the boundary
// cases a byte-per-delta test can miss only if the decoder is order-sensitive.
func TestCommunicatePreviewDecoderChunkInvariance(t *testing.T) {
	t.Parallel()
	args := `{"intent":"report","message":"quote \" backslash \\ unicode \u00e9 pair \ud83d\ude00 done"}`
	const want = "quote \" backslash \\ unicode \u00e9 pair \U0001f600 done"
	for split := 0; split <= len(args); split++ {
		var d communicatePreviewDecoder
		d.field = "message"
		// A prefix that has not reached the value yet is not an error; the
		// decoder is expected to keep waiting.
		_, _ = d.message(args[:split])
		if got, _ := d.message(args); got != want {
			t.Fatalf("split at %d (%q | %q): message = %q, want %q", split, args[:split], args[split:], got, want)
		}
	}
}

// BenchmarkCommunicatePreviewDelta measures the per-delta cost of deriving the
// preview message while a communicate call streams. The one-shot path re-derived
// the whole message for each delta, so cost grew with the square of the message
// length; this measures the incremental path over the same argument stream.
func BenchmarkCommunicatePreviewDelta(b *testing.B) {
	// A realistically sized message, streamed one byte per delta: this is the
	// shape a token-by-token tool-call argument stream takes.
	call := agenttest.CommunicateCall("c1", strings.Repeat("streaming preview text ", 200))
	args := string(call.Arguments)
	for b.Loop() {
		var d communicatePreviewDecoder
		d.field = "content"
		for i := range len(args) {
			d.message(args[:i+1])
		}
	}
}
