package model

import (
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/llm"
)

func TestPartialJSONStringFields_NonStringKey(t *testing.T) {
	t.Parallel()
	got := partialJSONStringFields(`{123:"foo"}`)
	if len(got) != 0 {
		t.Fatalf("expected empty for non-string key, got %+v", got)
	}
}

func TestPartialJSONStringFields_MissingColon(t *testing.T) {
	t.Parallel()
	got := partialJSONStringFields(`{"key" "value"}`)
	if len(got) != 0 {
		t.Fatalf("expected empty for missing colon, got %+v", got)
	}
}

func TestPartialJSONStringFields_EmptyAfterColon(t *testing.T) {
	t.Parallel()
	got := partialJSONStringFields(`{"key":`)
	if len(got) != 0 {
		t.Fatalf("expected empty for truncated after colon, got %+v", got)
	}
}

func TestPartialJSONStringFields_TruncatedNonStringValue(t *testing.T) {
	t.Parallel()
	got := partialJSONStringFields(`{"count":5`)
	if len(got) != 0 {
		t.Fatalf("expected empty for truncated non-string value, got %+v", got)
	}
}

func TestPartialJSONStringFields_EmptyAfterValue(t *testing.T) {
	t.Parallel()
	got := partialJSONStringFields(`{"key":"value"`)
	if len(got) != 1 || got[0].Key != "key" || got[0].Value != "value" {
		t.Fatalf("expected one field, got %+v", got)
	}
}

func TestPartialJSONStringFields_NoCommaAfterValue(t *testing.T) {
	t.Parallel()
	got := partialJSONStringFields(`{"key":"value" "other":"x"}`)
	if len(got) != 1 || got[0].Key != "key" {
		t.Fatalf("expected one field, got %+v", got)
	}
}

func TestSkipPartialJSONValue_TruncatedStringInObject(t *testing.T) {
	t.Parallel()
	rest, ok := skipPartialJSONValue(`{"x":"unterminated`)
	if ok {
		t.Fatal("expected ok=false for truncated string in object")
	}
	if rest != "" {
		t.Fatalf("expected empty rest, got %q", rest)
	}
}

func TestSkipPartialJSONValue_NestedDepth(t *testing.T) {
	t.Parallel()
	rest, ok := skipPartialJSONValue(`{"a":{"b":"c"}}`)
	if !ok {
		t.Fatal("expected ok=true for complete nested object")
	}
	if rest != "" {
		t.Fatalf("expected empty rest, got %q", rest)
	}
}

func TestSkipPartialJSONValue_UnterminatedObject(t *testing.T) {
	t.Parallel()
	rest, ok := skipPartialJSONValue(`{"a":1`)
	if ok {
		t.Fatal("expected ok=false for unterminated object")
	}
	if rest != "" {
		t.Fatalf("expected empty rest, got %q", rest)
	}
}

func TestSkipPartialJSONValue_UnterminatedArray(t *testing.T) {
	t.Parallel()
	rest, ok := skipPartialJSONValue(`[1,2,3`)
	if ok {
		t.Fatal("expected ok=false for unterminated array")
	}
	if rest != "" {
		t.Fatalf("expected empty rest, got %q", rest)
	}
}

func TestSkipPartialJSONValue_TruncatedScalar(t *testing.T) {
	t.Parallel()
	rest, ok := skipPartialJSONValue(`true`)
	if ok {
		t.Fatal("expected ok=false for truncated scalar")
	}
	if rest != "" {
		t.Fatalf("expected empty rest, got %q", rest)
	}
}

func TestSkipPartialJSONValue_ScalarFollowedByComma(t *testing.T) {
	t.Parallel()
	rest, ok := skipPartialJSONValue(`123,`)
	if !ok {
		t.Fatal("expected ok=true for scalar before comma")
	}
	if rest != "," {
		t.Fatalf("expected rest=',', got %q", rest)
	}
}

func TestSkipPartialJSONValue_CompleteArray(t *testing.T) {
	t.Parallel()
	rest, ok := skipPartialJSONValue(`[1,2,3]`)
	if !ok {
		t.Fatal("expected ok=true for complete array")
	}
	if rest != "" {
		t.Fatalf("expected empty rest, got %q", rest)
	}
}

func TestSkipPartialJSONValue_NestedArrayInObject(t *testing.T) {
	t.Parallel()
	rest, ok := skipPartialJSONValue(`{"a":[1,[2,3]]}`)
	if !ok {
		t.Fatal("expected ok=true for nested array in object")
	}
	if rest != "" {
		t.Fatalf("expected empty rest, got %q", rest)
	}
}

func TestPartialJSONStringFields_TruncatedContentTail(t *testing.T) {
	t.Parallel()
	raw := `{"path":"a.md","content":"# Plan\nlots of tex`

	got := partialJSONStringFields(raw)

	want := []struct{ Key, Value string }{
		{"path", "a.md"},
		{"content", "# Plan\nlots of tex"},
	}
	assertFields(t, got, want)
}

func TestPartialJSONStringFields_SkipsNonStringTopLevelFields(t *testing.T) {
	t.Parallel()
	raw := `{"count":5,"name":"foo","nested":{"a":"b"},"ok":true,"list":[1,2,3],"tag":"bar"}`

	got := partialJSONStringFields(raw)

	want := []struct{ Key, Value string }{
		{"name", "foo"},
		{"tag", "bar"},
	}
	assertFields(t, got, want)
}

func TestPartialJSONStringFields_EmptyOnNonObject(t *testing.T) {
	t.Parallel()
	if got := partialJSONStringFields("not json"); len(got) != 0 {
		t.Fatalf("partialJSONStringFields() = %+v, want empty", got)
	}
}

func TestPartialJSONStringFields_EmptyObject(t *testing.T) {
	t.Parallel()
	if got := partialJSONStringFields("{}"); len(got) != 0 {
		t.Fatalf("partialJSONStringFields() = %+v, want empty", got)
	}
}

func TestPartialJSONStringFields_TruncatedMidKey(t *testing.T) {
	t.Parallel()
	raw := `{"path":"a.md","cont`

	got := partialJSONStringFields(raw)

	want := []struct{ Key, Value string }{
		{"path", "a.md"},
	}
	assertFields(t, got, want)
}

// TestPartialJSONStringFields_BracesInsideStringsAreNotStructure: a model
// writing about JSON puts braces inside string values, and the scanner walks
// raw bytes rather than parsing. Braces inside a string must never be read as
// object structure — in a string VALUE, where a stray '}' would look like the
// end of the object, and inside a skipped nested object, where a stray '{'
// would unbalance the brace-depth walk and swallow every field after it.
func TestPartialJSONStringFields_BracesInsideStringsAreNotStructure(t *testing.T) {
	t.Parallel()
	t.Run("StringValue", func(t *testing.T) {
		got := partialJSONStringFields(`{"a":"}{"}`)

		assertFields(t, got, []struct{ Key, Value string }{{"a", "}{"}})
	})
	t.Run("SkippedNestedObject", func(t *testing.T) {
		got := partialJSONStringFields(`{"nested":{"x":"}{"},"tag":"bar"}`)

		assertFields(t, got, []struct{ Key, Value string }{{"tag", "bar"}})
	})
}

// TestPartialJSONStringFields_DuplicateTopLevelKey: the scanner extracts ALL
// top-level string fields in encounter order and does not deduplicate, so a
// repeated key yields both occurrences. That is the honest rendering for
// salvage: this is a truncated byte stream, not a decoded object, and silently
// dropping one occurrence would hide bytes the model actually produced.
func TestPartialJSONStringFields_DuplicateTopLevelKey(t *testing.T) {
	t.Parallel()
	got := partialJSONStringFields(`{"path":"a.md","path":"b.md"}`)

	want := []struct{ Key, Value string }{
		{"path", "a.md"},
		{"path", "b.md"},
	}
	assertFields(t, got, want)
}

func assertFields(t *testing.T, got, want []struct{ Key, Value string }) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("partialJSONStringFields() = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("field %d: got %+v, want %+v", i, got[i], want[i])
		}
	}
}

// bsEsc is a single backslash, built without a literal so test-source escaping
// stays unambiguous when composing raw JSON escape sequences below.
var bsEsc = string(rune(92))

func TestS2Cov_PartialJSONStringField(t *testing.T) {
	t.Parallel()
	nl := "\n"
	cases := []struct {
		name  string
		raw   string
		field string
		want  string
		ok    bool
	}{
		{"field missing", `{"other":"x"}`, "output", "", false},
		{"no colon after key", `{"output" x`, "output", "", false},
		{"value not a string", `{"output": 123}`, "output", "", false},
		{"plain closed string", `{"output":"hello"}`, "output", "hello", true},
		{"solidus escape", `{"output":"a` + bsEsc + `/b"}`, "output", "a/b", true},
		{"unicode escape", `{"output":"a` + bsEsc + `u0041b"}`, "output", "aAb", true},
		{"surrogate pair emoji", `{"output":"x` + bsEsc + `uD83D` + bsEsc + `uDE00y"}`, "output", "x\U0001F600y", true},
		{"truncated high surrogate", `{"output":"` + bsEsc + `uD800`, "output", "", true},
		{"go escape newline", `{"output":"a` + bsEsc + `nb"}`, "output", "a" + nl + "b", true},
		{"invalid escape stops", `{"output":"ab` + bsEsc + `x`, "output", "ab", true},
		{"unterminated string", `{"output":"abc`, "output", "abc", true},
		{"whitespace before value", "{\"output\":\t\n \"hi\"}", "output", "hi", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := partialJSONStringField(tc.raw, tc.field)
			if got != tc.want || ok != tc.ok {
				t.Fatalf("partialJSONStringField(%q,%q) = (%q,%v), want (%q,%v)", tc.raw, tc.field, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestS2Cov_UnquoteJSONUnicodeEscape(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		rest     string
		wantRune rune
		wantTail string
		ok       bool
	}{
		{"too short", bsEsc + "u12", 0, "", false},
		{"bad hex", bsEsc + "uZZZZrest", 0, "", false},
		{"basic bmp", bsEsc + "u0041tail", 'A', "tail", true},
		{"valid surrogate pair", bsEsc + "uD83D" + bsEsc + "uDE00tail", '\U0001F600', "tail", true},
		{"high surrogate no low", bsEsc + "uD800short", 0, "", false},
		{"high surrogate bad low hex", bsEsc + "uD800" + bsEsc + "uZZZZ", 0, "", false},
		{"high surrogate low out of range", bsEsc + "uD800" + bsEsc + "u0041", 0, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, tail, ok := unquoteJSONUnicodeEscape(tc.rest)
			if r != tc.wantRune || tail != tc.wantTail || ok != tc.ok {
				t.Fatalf("unquoteJSONUnicodeEscape(%q) = (%q,%q,%v), want (%q,%q,%v)", tc.rest, r, tail, ok, tc.wantRune, tc.wantTail, tc.ok)
			}
		})
	}
}

func TestPartialJSONStringFieldDecodesUnicodeEscapes(t *testing.T) {
	t.Parallel()
	got, ok := partialJSONStringField(`{"message":"Hello \u263A"}`, "message")
	if !ok {
		t.Fatal("message field not found")
	}
	if got != "Hello \u263A" {
		t.Fatalf("message=%q, want decoded unicode escape", got)
	}

	got, ok = partialJSONStringField(`{"message":"Hello \ud83d\ude00"}`, "message")
	if !ok {
		t.Fatal("message field with surrogate pair not found")
	}
	if got != "Hello 😀" {
		t.Fatalf("message=%q, want decoded surrogate pair", got)
	}

	got, ok = partialJSONStringField(`{"message":"Hello \u26`, "message")
	if !ok {
		t.Fatal("partial message field not found")
	}
	if got != "Hello " {
		t.Fatalf("partial message=%q, want prefix before incomplete unicode escape", got)
	}
}

func TestPartialJSONStringFieldDecodesCharacterEscapes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{`{"message":"hello\nworld"}`, "hello\nworld"},
		{`{"message":"line\nslash\/tab\t"}`, "line\nslash/tab\t"},
		{`{"message":"say \"hi\""}`, `say "hi"`},
	} {
		got, ok := partialJSONStringField(tc.raw, "message")
		if !ok || got != tc.want {
			t.Errorf("partialJSONStringField(%s) = %q, %v, want %q", tc.raw, got, ok, tc.want)
		}
	}
	for _, raw := range []string{`{"message":false}`, `{"message"}`, `{}`} {
		if got, ok := partialJSONStringField(raw, "message"); ok {
			t.Errorf("partialJSONStringField(%s) = %q, want no string field", raw, got)
		}
	}
}

func toolCallPart(name, args string) llm.ContentPart {
	return llm.ContentPart{
		Kind: llm.ContentToolCall,
		ToolCall: &llm.ToolCallData{
			ID:        "call_1",
			Name:      name,
			Arguments: []byte(args),
		},
	}
}

func assertSalvagedCall(t *testing.T, block, name, fields string) {
	t.Helper()
	marker, body, ok := strings.Cut(block, "\n")
	if !ok || !strings.HasPrefix(marker, "[") || !strings.HasSuffix(marker, "]") || !strings.Contains(marker, name) || body != fields {
		t.Fatalf("salvaged block = %q, want marker for %q followed by %q", block, name, fields)
	}
}

func TestSalvageText_TruncatedToolCallArgs(t *testing.T) {
	t.Parallel()
	for _, tail := range []string{"", "\xf0\x9f"} {
		args := `{"path":"a.md","content":"# Plan\nlots of tex` + tail
		partial := responseWith(toolCallPart("write_file", args))
		assertSalvagedCall(t, SalvageText(partial), "write_file", "path: a.md\ncontent: # Plan\nlots of tex"+tail)
		if got := SalvagedContentBytes(partial); got != len(args) {
			t.Fatalf("salvaged bytes = %d, want %d", got, len(args))
		}
	}
}

func TestSalvageText_TextThenToolMarkerOrdering(t *testing.T) {
	t.Parallel()
	partial := responseWith(
		textPart("here's my plan: "),
		toolCallPart("write_file", `{"path":"a.md"}`),
	)

	text, block, ok := strings.Cut(SalvageText(partial), "\n\n")
	if !ok || text != "here's my plan: " {
		t.Fatalf("unexpected text before tool marker: %q", text)
	}
	assertSalvagedCall(t, block, "write_file", "path: a.md")
}

func TestSalvageText_ReasoningOnly_ReturnsEmpty(t *testing.T) {
	t.Parallel()
	partial := responseWith(thinkingPart("thinking hard about the plan"))

	if got := SalvageText(partial); got != "" {
		t.Fatalf("SalvageText() = %q, want empty (reasoning is never salvaged)", got)
	}
}

func TestSalvageText_ReasoningIgnoredAlongsideText(t *testing.T) {
	t.Parallel()
	partial := responseWith(
		thinkingPart("thinking hard about the plan"),
		textPart("here's my plan"),
	)

	if got := SalvageText(partial); got != "here's my plan" {
		t.Fatalf("SalvageText() = %q, want %q", got, "here's my plan")
	}
}

func TestSalvageText_Nil_ReturnsEmpty(t *testing.T) {
	t.Parallel()
	if got := SalvageText(nil); got != "" {
		t.Fatalf("SalvageText(nil) = %q, want empty", got)
	}
}

func TestSalvageText_MultipleToolCalls_EachGetsAMarker(t *testing.T) {
	t.Parallel()
	partial := responseWith(
		toolCallPart("write_file", `{"path":"a.md"}`),
		toolCallPart("write_file", `{"path":"b.md"}`),
	)

	blocks := strings.Split(SalvageText(partial), "\n\n")
	if len(blocks) != 2 {
		t.Fatalf("salvaged calls = %q, want two blocks", blocks)
	}
	assertSalvagedCall(t, blocks[0], "write_file", "path: a.md")
	assertSalvagedCall(t, blocks[1], "write_file", "path: b.md")
}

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

func partialJSONStringField(raw, field string) (string, bool) {
	d := communicatePreviewDecoder{field: field}
	return d.message(raw)
}

func textPart(text string) llm.ContentPart {
	return llm.ContentPart{Kind: llm.ContentText, Text: text}
}

func thinkingPart(text string) llm.ContentPart {
	return llm.ContentPart{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: text}}
}

func responseWith(parts ...llm.ContentPart) *llm.Response {
	return &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: parts}}
}
