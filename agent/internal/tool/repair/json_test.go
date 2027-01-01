package repair

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"
)

func TestRepairJSON_NoOpOnValid(t *testing.T) {
	in := []byte(`{"a":"b"}`)
	out, changes := RepairJSON(in)
	if !bytes.Equal(out, in) || changes != nil {
		t.Fatalf("out=%s changes=%+v", out, changes)
	}
}

func TestRepairJSON_LoneHighSurrogate(t *testing.T) {
	in := []byte(`{"s":"\uD800x"}`) // lone high surrogate, invalid JSON string content
	out, changes := RepairJSON(in)
	if len(changes) == 0 {
		t.Fatal("expected a change")
	}
	var m map[string]string
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("repaired JSON still invalid: %v (%s)", err, out)
	}
	if m["s"] != "�x" {
		t.Fatalf("s = %q", m["s"])
	}
}

func TestRepairJSON_ValidSurrogatePairUntouched(t *testing.T) {
	in := []byte(`{"s":"😀"}`) // 😀, a valid pair
	out, changes := RepairJSON(in)
	if changes != nil {
		t.Fatalf("valid pair altered: %+v", changes)
	}
	if !bytes.Equal(out, in) {
		t.Fatalf("out=%s", out)
	}
}

func TestRepairJSON_BrokenEscape(t *testing.T) {
	in := []byte(`{"s":"\uZZ"}`) // \u not followed by 4 hex digits
	out, changes := RepairJSON(in)
	if len(changes) == 0 {
		t.Fatal("expected a change")
	}
	if _, err := json.Marshal(json.RawMessage(out)); err != nil {
		t.Fatalf("output not marshalable: %v", err)
	}
	var m map[string]string
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("repaired JSON still invalid: %v (%s)", err, out)
	}
}

// TestRepairJSON_AdjacentBrokenEscapes_NoFalseSuccess covers a case the
// single-pass broken-escape repair cannot fix: two adjacent broken \u
// escapes. The naive repair still leaves invalid JSON, so RepairJSON must
// not claim success (non-nil changes) for a result that is still broken.
func TestRepairJSON_AdjacentBrokenEscapes_NoFalseSuccess(t *testing.T) {
	in := []byte(`{"s":"\u\u12"}`)
	out, changes := RepairJSON(in)
	if changes != nil {
		t.Fatalf("expected no changes (false success), got %+v (out=%s)", changes, out)
	}
	if !bytes.Equal(out, in) {
		t.Fatalf("expected raw input returned unchanged, got %s", out)
	}
}

// TestRepairJSON_EscapedBackslashU_NotCorrupted covers a valid JSON string
// containing an escaped backslash followed by a literal "u" (\\u), which the
// broken-escape regex can misidentify as an incomplete \u escape since RE2
// has no lookbehind to check escape parity. RepairJSON must never turn valid
// JSON into invalid JSON.
func TestRepairJSON_EscapedBackslashU_NotCorrupted(t *testing.T) {
	in := []byte(`{"s":"a\\ub"}`) // valid JSON; decodes to literal `a\ub`
	out, changes := RepairJSON(in)
	if !json.Valid(out) {
		t.Fatalf("repair corrupted valid JSON into invalid JSON: %s", out)
	}
	if changes != nil {
		t.Fatalf("expected no changes for already-valid input, got %+v (out=%s)", changes, out)
	}
	if !bytes.Equal(out, in) {
		t.Fatalf("expected input returned unchanged, got %s", out)
	}
}

func TestRepairJSON_MissingOuterBrace(t *testing.T) {
	for _, in := range []string{
		`{"next":"send_and_end_turn","content":"OK","output":{"artifacts":[],"data":{},"content":""}`,
		`{"s":"done"`, `{"n":12`, `{"b":false`, `{"v":null`, `{"a":[]`, `{"o":{}`,
		" \n{\"a\":1\t\n", `{"s":"} [ \\"`, `{"s":"\uD800"`,
	} {
		t.Run(in, func(t *testing.T) {
			raw := []byte(in)
			out, changes := RepairJSON(raw)
			if string(out) != in+"}" || !json.Valid(out) {
				t.Fatalf("got %q; want sole appended brace", out)
			}
			if len(changes) != 1 || changes[0].Kind != ChangeKind("missing_outer_brace") {
				t.Fatalf("changes = %+v", changes)
			}
			if string(raw) != in {
				t.Fatalf("input mutated: %q", raw)
			}
		})
	}
}

func TestRepairJSON_MissingOuterBraceRefused(t *testing.T) {
	for _, in := range []string{
		``, `{`, " { \n", `{}`, `{"a":1}`, `[]`, `[1`, `[{"a":1`, `null`,
		`{"a"`, `{"a":`, `{"a":tru`, `{"a":1e`, `{"a":1,`,
		`{"a":"unfinished`, `{"a":"escape\`, `{"a":{`, `{"a":{"b":1`, `{"a":[1`,
		`{"a":"\u12"`, `{"a":"\q"`, `{"a":1} garbage`, `{"a":1} {`,
	} {
		t.Run(in, func(t *testing.T) {
			out, changes := RepairJSON([]byte(in))
			if !bytes.Equal(out, []byte(in)) || len(changes) != 0 {
				t.Fatalf("got %q, %+v; want unchanged", out, changes)
			}
		})
	}
}

// TestRepairJSON_UnquotedObjectKey pins the recovery for the observed
// session-034TMrIEL8VtHauQnvpW0I failure: a tool call whose arguments held a
// bare identifier object key ({"update":[..., {id: 2, ...}]}) failed strict
// parsing with "invalid character 'i' looking for beginning of object key
// string". RepairJSON must quote a key position holding
// [A-Za-z_][A-Za-z0-9_]* followed by ':', re-parse cleanly, and report the
// change — nothing more.
func TestRepairJSON_UnquotedObjectKey(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{"observed fragment", `{id: 2}`, `{"id": 2}`},
		{"observed task_list shape", `{"update": [{"id": 1}, {id: 2, status: "in_progress"}]}`,
			`{"update": [{"id": 1}, {"id": 2, "status": "in_progress"}]}`},
		{"top-level key", `{value: "recovered"}`, `{"value": "recovered"}`},
		{"whitespace around colon", `{ id : 2 }`, `{ "id" : 2 }`},
		{"underscore and digits", `{_id1: 2}`, `{"_id1": 2}`},
		{"nested objects and arrays", `{"a":1,"b":{c:[{d:2}]}}`, `{"a":1,"b":{"c":[{"d":2}]}}`},
		{"identifier inside string value untouched", `{"msg": "note id: 5", id: 2}`,
			`{"msg": "note id: 5", "id": 2}`},
		{"multiple keys in one object", `{add: [{type: "implement", description: "d", prompt: "p"}]}`,
			`{"add": [{"type": "implement", "description": "d", "prompt": "p"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, changes := RepairJSON([]byte(tc.in))
			if string(out) != tc.want {
				t.Fatalf("RepairJSON(%q) = %q, want %q", tc.in, out, tc.want)
			}
			if !json.Valid(out) {
				t.Fatalf("repaired %q is not valid JSON", out)
			}
			if len(changes) != 1 || changes[0].Kind != ChangeQuoteObjectKey {
				t.Fatalf("changes = %+v, want exactly one %s change", changes, ChangeQuoteObjectKey)
			}
			var got map[string]any
			if err := json.Unmarshal(out, &got); err != nil {
				t.Fatalf("repaired %q does not parse: %v", out, err)
			}
		})
	}
}

// TestRepairJSON_UnquotedKeyCombinedWithUnicodeRepair proves the key-quoting
// pass composes with both broken-escape and lone-surrogate repairs under the
// shared json.Valid gate: both fixes apply and the result parses.
func TestRepairJSON_UnquotedKeyCombinedWithUnicodeRepair(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
	}{
		{"broken escape", `{"a":"\u12", id: 2}`},
		{"lone surrogate", `{"a":"\ud800", id: 2}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, changes := RepairJSON([]byte(tc.in))
			if !json.Valid(out) {
				t.Fatalf("repaired %q is not valid JSON", out)
			}
			var got map[string]any
			if err := json.Unmarshal(out, &got); err != nil {
				t.Fatalf("repaired %q does not parse: %v", out, err)
			}
			want := map[string]any{"a": "�", "id": 2.0}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("repaired = %#v, want %#v", got, want)
			}
			kinds := map[ChangeKind]bool{}
			for _, c := range changes {
				kinds[c.Kind] = true
			}
			if !kinds[ChangeUnicodeRepair] || !kinds[ChangeQuoteObjectKey] {
				t.Fatalf("changes = %+v, want both %s and %s", changes, ChangeUnicodeRepair, ChangeQuoteObjectKey)
			}
		})
	}
}

// TestRepairJSON_UnquotedKeyBesideKeyLikeTextInString is the shepherd-round-1
// regression (PR #2162): a legitimate bare key alongside syntax-like text
// inside a string value must still repair. Rewriting every regex match
// together used to break the string, and the json.Valid gate then discarded
// the legitimate repair along with the bogus one — the tool call failed
// where a structure-aware repair succeeds.
func TestRepairJSON_UnquotedKeyBesideKeyLikeTextInString(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{`{msg: "example {id: 2}"}`, `{"msg": "example {id: 2}"}`},
		{`{"a": "x {id: 1", id: 2}`, `{"a": "x {id: 1", "id": 2}`},
		{`{"msg": "note, id: 5", id: 2}`, `{"msg": "note, id: 5", "id": 2}`},
		{`{"a": "b\" c, d: 1", e: 2}`, `{"a": "b\" c, d: 1", "e": 2}`},
		{`{ msg: "a, id: 1" }`, `{ "msg": "a, id: 1" }`},
		{`{"a": "x {id: 1", id: 2, "b": "y {k: 1}", c: 3}`,
			`{"a": "x {id: 1", "id": 2, "b": "y {k: 1}", "c": 3}`},
	} {
		t.Run(tc.in, func(t *testing.T) {
			out, changes := RepairJSON([]byte(tc.in))
			if string(out) != tc.want {
				t.Fatalf("RepairJSON(%q) = %q, want %q", tc.in, out, tc.want)
			}
			if !json.Valid(out) {
				t.Fatalf("repaired %q is not valid JSON", out)
			}
			if len(changes) != 1 || changes[0].Kind != ChangeQuoteObjectKey {
				t.Fatalf("changes = %+v, want exactly one %s change", changes, ChangeQuoteObjectKey)
			}
		})
	}
}

// TestRepairJSON_UnquotedKeyScopeGuard pins what the repair must NOT do:
// bare values, single-quoted keys, trailing commas, comments, digit-leading
// keys, keys without colons, and inputs needing a second kind of fix (missing
// outer brace) all stay untouched. No general JSON slop repair.
func TestRepairJSON_UnquotedKeyScopeGuard(t *testing.T) {
	for _, in := range []string{
		`{"update": id}`,       // bare identifier VALUE, not a key
		`{"value": broken`,     // existing malformed-test fragment: bare value
		`{'a': 1}`,             // single-quoted key
		`{"a":1,}`,             // trailing comma
		`{"a":1} // c`,         // comment
		`{id 2}`,               // key not followed by a colon
		`{2id: 1}`,             // digit-leading key
		`{"a":1, b: 2`,         // unquoted key AND missing outer brace: never combined
		`{id: 2} trailing`,     // repaired form still invalid: gate must refuse
		`{"id": 2}`,            // valid JSON passes through unchanged
		`{"a": "x {id: 2} y"}`, // identifier inside a string value only
		`{"a":"\q", id: 2}`,    // unrepairable escape corrupts the result: gate must refuse
	} {
		t.Run(in, func(t *testing.T) {
			out, changes := RepairJSON([]byte(in))
			if !bytes.Equal(out, []byte(in)) || len(changes) != 0 {
				t.Fatalf("RepairJSON(%q) = (%q, %+v), want unchanged", in, out, changes)
			}
		})
	}
}
