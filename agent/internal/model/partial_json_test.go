package model

import (
	"testing"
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
