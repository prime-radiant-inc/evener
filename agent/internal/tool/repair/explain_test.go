package repair

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v5"
)

func editParamsForExplain() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"file_path":  map[string]any{"type": "string"},
			"old_string": map[string]any{"type": "string"},
			"new_string": map[string]any{"type": "string"},
		},
		"required": []any{"file_path", "old_string", "new_string"},
	}
}

func TestExplainSchemaError_NamesOffendingField(t *testing.T) {
	msg := ExplainSchemaError("edit_file", editParamsForExplain(), map[string]any{"file_path": "/x"}, "old_string", "")
	if !strings.Contains(msg, `edit_file`) || !strings.Contains(msg, `"old_string"`) {
		t.Fatalf("msg = %q", msg)
	}
	if !strings.Contains(msg, "Required arguments:") || !strings.Contains(msg, "Example:") {
		t.Fatalf("msg missing required/example: %q", msg)
	}
}

func TestExampleForField_NullableScalarType(t *testing.T) {
	for _, tc := range []struct {
		name string
		typ  any
		want string
	}{
		{name: "nullable integer", typ: []any{"integer", "null"}, want: `{"expand_turn": 0}`},
		{name: "nullable string", typ: []any{"string", "null"}, want: `{"output_match": "..."}`},
		{name: "ambiguous union falls back", typ: []any{"integer", "number"}, want: `{"value": "..."}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			schema := map[string]any{"type": "object", "properties": map[string]any{"expand_turn": map[string]any{"type": tc.typ}, "output_match": map[string]any{"type": tc.typ}, "value": map[string]any{"type": tc.typ}}}
			field := "expand_turn"
			if tc.name == "nullable string" {
				field = "output_match"
			}
			if tc.name == "ambiguous union falls back" {
				field = "value"
			}
			if got := exampleForField(schema, field); got != tc.want {
				t.Fatalf("exampleForField = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestExplainSchemaError_FallbackWhenUnknownField(t *testing.T) {
	msg := ExplainSchemaError("edit_file", editParamsForExplain(), map[string]any{}, "", "")
	// Must still list required args + example even without a pinpointed field.
	if !strings.Contains(msg, "file_path") || !strings.Contains(msg, "Example:") {
		t.Fatalf("msg = %q", msg)
	}
	noLocation := ExplainSchemaError("my_tool", editParamsForExplain(), map[string]any{}, "", "")
	if !strings.Contains(noLocation, "arguments did not match the schema") {
		t.Fatalf("got:\n%s\nwant 'arguments did not match the schema'", noLocation)
	}
}

func TestExplainJSONError_MentionsToolAndObject(t *testing.T) {
	msg := ExplainJSONError("read_file", editParamsForExplain(), realJSONError(t, []byte(`{"file_path":`)), nil)
	if !strings.Contains(msg, "read_file") || !strings.Contains(msg, "JSON object") {
		t.Fatalf("msg = %q", msg)
	}
}

func TestExplainJSONError_ShowsTailWhenTruncated(t *testing.T) {
	raw := []byte(`{"file_path": "/tmp/x", "content": "hello wor`)
	msg := ExplainJSONError("write_file", editParamsForExplain(), io.ErrUnexpectedEOF, raw)
	// The excerpt is %q-quoted, so the raw text appears escaped.
	wantMsg(t, msg, `{\"file_path\": \"/tmp/x\", \"content\": \"hello wor`, "msg omitted the failing input")
	wantMsg(t, msg, "ended with", "msg did not mark the truncation point")
}

func TestExplainJSONError_UsesOffsetAtRealTruncatedEOF(t *testing.T) {
	raw := []byte(`{"file_path": "/tmp/x", "content": "hello wor`)
	err := realJSONError(t, raw)
	var syntaxErr *json.SyntaxError
	if !errors.As(err, &syntaxErr) {
		t.Fatalf("json.Unmarshal error = %T %v, want *json.SyntaxError", err, err)
	}
	want := fmt.Sprintf("Failing input near byte %d: %q.", syntaxErr.Offset, string(raw)+">>>")
	if got := parseExcerpt(err, raw); got != want {
		t.Fatalf("parseExcerpt = %q, want %q", got, want)
	}
}

func TestExplainJSONError_UsesOneBasedSyntaxOffset(t *testing.T) {
	raw := []byte(`{"file_path": "/tmp/x", }`)
	err := realJSONError(t, raw)
	var syntaxErr *json.SyntaxError
	if !errors.As(err, &syntaxErr) {
		t.Fatalf("json.Unmarshal error = %T %v, want *json.SyntaxError", err, err)
	}
	position := int(syntaxErr.Offset) - 1
	want := fmt.Sprintf("Failing input near byte %d: %q.", syntaxErr.Offset, string(raw[:position])+">>>"+string(raw[position:]))
	if got := parseExcerpt(err, raw); got != want {
		t.Fatalf("parseExcerpt = %q, want %q", got, want)
	}
}

func TestExplainJSONError_ShowsWindowAroundOffset(t *testing.T) {
	raw := []byte(`{"file_path": "/tmp/x", }`)
	var v any
	err := json.Unmarshal(raw, &v)
	if err == nil {
		t.Fatal("expected a parse error")
	}
	msg := ExplainJSONError("write_file", editParamsForExplain(), err, raw)
	if !strings.Contains(msg, "near byte") || !strings.Contains(msg, ">>>") {
		t.Fatalf("msg did not mark the failing offset: %q", msg)
	}
	wantMsg(t, msg, "JSON object", "msg dropped the coaching")
}

func TestExplainJSONError_CapsExcerptLength(t *testing.T) {
	raw := []byte(`{"content": "` + strings.Repeat("x", 5000))
	msg := ExplainJSONError("write_file", editParamsForExplain(), realJSONError(t, raw), raw)
	if len(msg) > 1000 {
		t.Fatalf("msg not capped (%d bytes): %.200q...", len(msg), msg)
	}
	wantMsg(t, msg, "...", "truncated excerpt missing ellipsis")
}

func realJSONError(t *testing.T, raw []byte) error {
	t.Helper()
	var value any
	err := json.Unmarshal(raw, &value)
	if err == nil {
		t.Fatalf("json.Unmarshal(%q) succeeded, want a parse error", raw)
	}
	return err
}

func TestExplainTruncatedCall(t *testing.T) {
	msg := ExplainTruncatedCall("write_file")
	for _, want := range []string{"write_file", "truncated", "output-token limit", "NOT executed"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message missing %q: %s", want, msg)
		}
	}
}

// taskListParamsForExplain mirrors DefTaskList's updates-item schema (this
// package must stay dependency-free of agent/internal/tool, so the fixture is
// hand-built rather than calling the real Def* function).
// taskListParamsForExplain is a SYNTHETIC action-enum schema shaped like the
// pre-rework DefTaskList. It exercises the generic branch machinery
// (actionTag/namedBranch) in isolation; it deliberately does not mirror the
// current DefTaskList (presence-based add/update arrays, no action), which
// has no selector for the branch machinery to key on.
func taskListParamsForExplain() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"action": map[string]any{
				"type": "string",
				"enum": []string{"view", "append", "update"},
			},
			"updates": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"id":     map[string]any{"type": "integer"},
						"status": map[string]any{"type": "string", "enum": []string{"open", "in_progress", "done", "cancelled"}},
						"notes":  map[string]any{"type": "string"},
					},
					"required": []string{"id"},
				},
			},
		},
		"required": []string{"action"},
	}
}

// askUserParamsForExplain mirrors DefAskUser's questions-item schema. It stays
// free of presentation-only limits so the fixture catches drift in the real
// tool definition rather than preserving an obsolete header constraint.
func askUserParamsForExplain() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"questions": map[string]any{
				"type":     "array",
				"minItems": 1,
				"maxItems": 4,
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"header":   map[string]any{"type": "string"},
						"question": map[string]any{"type": "string"},
						"options": map[string]any{
							"type":     "array",
							"minItems": 2,
							"maxItems": 5,
							"items":    map[string]any{"type": "object"},
						},
					},
					"required": []string{"question", "options"},
				},
			},
		},
		"required": []string{"questions"},
	}
}

// askUserParamsWithHeaderMaxLengthForExplain is a deliberately constrained
// variant used only to exercise ExplainSchemaError's generic maxLength
// formatter. The real ask_user schema intentionally does not impose this cap.
func askUserParamsWithHeaderMaxLengthForExplain() map[string]any {
	params := askUserParamsForExplain()
	item := params["properties"].(map[string]any)["questions"].(map[string]any)["items"].(map[string]any)
	item["properties"].(map[string]any)["header"] = map[string]any{"type": "string", "maxLength": 12}
	return params
}

func TestExplainSchemaError_ArrayItemMissingRequiredField(t *testing.T) {
	params := taskListParamsForExplain()
	args := map[string]any{
		"action":  "update",
		"updates": []any{map[string]any{"status": "done", "notes": "x"}},
	}
	got := ExplainSchemaError("task_list", params, args, "updates/0", "")
	want := "task_list: missing required argument \"id\" in updates[0].\n" +
		"Required arguments in updates[0]: id (integer).\n" +
		"Example: {\"updates\": [{\"id\": 0}]}"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestExplainSchemaError_NestedPropertyWrongTypeOrValue(t *testing.T) {
	params := askUserParamsWithHeaderMaxLengthForExplain()
	args := map[string]any{
		"questions": []any{map[string]any{
			"header":   strings.Repeat("x", 20),
			"question": "q",
			"options":  []any{},
		}},
	}
	got := ExplainSchemaError("ask_user", params, args, "questions/0/header", "maxLength")
	want := "ask_user: argument \"questions[0].header\" exceeds maxLength (12). Value \"xxxxxxxxxxxxxxxxxxxx\" is 20 characters."
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	// The misleading "Required arguments" scaffolding must be gone — the
	// actual constraint (maxLength) and value/length are surfaced instead.
	if strings.Contains(got, "Required arguments") {
		t.Fatalf("message must not include the generic required-arguments line: %q", got)
	}
}

// TestExplainSchemaError_ConstraintClasses covers every constraint keyword
// issue #193's RCA confirmed hits the same generic-message bug: maxLength,
// minItems, maxItems, and enum. Each case pins the exact constraint-detail
// sentence and asserts the misleading "Required arguments" tail is gone.
func TestExplainSchemaError_ConstraintClasses(t *testing.T) {
	tests := []struct {
		name             string
		toolName         string
		params           map[string]any
		args             map[string]any
		instanceLocation string
		keyword          string
		want             string
	}{
		{
			name:     "maxLength",
			toolName: "ask_user",
			params:   askUserParamsWithHeaderMaxLengthForExplain(),
			args: map[string]any{"questions": []any{map[string]any{
				"header": strings.Repeat("x", 20), "question": "q", "options": []any{},
			}}},
			instanceLocation: "questions/0/header",
			keyword:          "maxLength",
			want:             `ask_user: argument "questions[0].header" exceeds maxLength (12). Value "xxxxxxxxxxxxxxxxxxxx" is 20 characters.`,
		},
		{
			name:     "minLength",
			toolName: "my_tool",
			params: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{"type": "string", "minLength": 5},
				},
				"required": []string{"name"},
			},
			args:             map[string]any{"name": "hi"},
			instanceLocation: "name",
			keyword:          "minLength",
			want:             `my_tool: argument "name" is below minLength (5). Value "hi" is 2 characters.`,
		},
		{
			name:             "minItems",
			toolName:         "ask_user",
			params:           askUserParamsForExplain(),
			args:             map[string]any{"questions": []any{}},
			instanceLocation: "questions",
			keyword:          "minItems",
			want:             `ask_user: argument "questions" is below minItems (1). Value has 0 items.`,
		},
		{
			name:     "maxItems",
			toolName: "ask_user",
			params:   askUserParamsForExplain(),
			args: map[string]any{"questions": []any{
				map[string]any{}, map[string]any{}, map[string]any{}, map[string]any{}, map[string]any{},
			}},
			instanceLocation: "questions",
			keyword:          "maxItems",
			want:             `ask_user: argument "questions" exceeds maxItems (4). Value has 5 items.`,
		},
		{
			name:             "enum",
			toolName:         "task_list",
			params:           taskListParamsForExplain(),
			args:             map[string]any{"action": "bogus"},
			instanceLocation: "action",
			keyword:          "enum",
			want:             `task_list: argument "action" is not one of the allowed values: "view", "append", "update". Value is "bogus".`,
		},
		{
			name:     "nested enum",
			toolName: "task_list",
			params:   taskListParamsForExplain(),
			args: map[string]any{
				"action":  "update",
				"updates": []any{map[string]any{"id": float64(1), "status": "bogus"}},
			},
			instanceLocation: "updates/0/status",
			keyword:          "enum",
			want:             `task_list: argument "updates[0].status" is not one of the allowed values: "open", "in_progress", "done", "cancelled". Value is "bogus".`,
		},
		{
			// Issue #625: a non-string enum's allowed values used to be dropped,
			// leaving an empty list that fell back to the generic "wrong type or
			// value" message. Enum values arrive as float64 here, as they do
			// when a tool schema is JSON-decoded into map[string]any, and render
			// bare so the model can copy one straight back into the argument.
			name:     "integer enum",
			toolName: "my_tool",
			params: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"n": map[string]any{"type": "integer", "enum": []any{float64(1), float64(2), float64(3)}},
				},
				"required": []string{"n"},
			},
			args:             map[string]any{"n": float64(5)},
			instanceLocation: "n",
			keyword:          "enum",
			want:             `my_tool: argument "n" is not one of the allowed values: 1, 2, 3. Value is "5".`,
		},
		{
			// A boolean enum's allowed values render bare too. Quoting them
			// ("true", "false") would assert a JSON string, coaching a retry
			// with {"flag": "true"} that fails validation the same way.
			name:     "boolean enum",
			toolName: "my_tool",
			params: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"flag": map[string]any{"type": "boolean", "enum": []any{true, false}},
				},
				"required": []string{"flag"},
			},
			args:             map[string]any{"flag": "yes"},
			instanceLocation: "flag",
			keyword:          "enum",
			want:             `my_tool: argument "flag" is not one of the allowed values: true, false. Value is "yes".`,
		},
		{
			// A genuinely typed Go slice (not []any) renders the same as its
			// []any equivalent: schema compilation accepts this shape and
			// preserves it through cloning, so formatEnumValues must too.
			name:     "typed []int slice enum",
			toolName: "my_tool",
			params: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"n": map[string]any{"type": "integer", "enum": []int{1, 2, 3}},
				},
				"required": []string{"n"},
			},
			args:             map[string]any{"n": 5},
			instanceLocation: "n",
			keyword:          "enum",
			want:             `my_tool: argument "n" is not one of the allowed values: 1, 2, 3. Value is "5".`,
		},
		{
			name:     "typed []bool slice enum",
			toolName: "my_tool",
			params: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"flag": map[string]any{"type": "boolean", "enum": []bool{true, false}},
				},
				"required": []string{"flag"},
			},
			args:             map[string]any{"flag": "yes"},
			instanceLocation: "flag",
			keyword:          "enum",
			want:             `my_tool: argument "flag" is not one of the allowed values: true, false. Value is "yes".`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ExplainSchemaError(tc.toolName, tc.params, tc.args, tc.instanceLocation, tc.keyword)
			if got != tc.want {
				t.Fatalf("got:\n%s\nwant:\n%s", got, tc.want)
			}
			if strings.Contains(got, "Required arguments") {
				t.Fatalf("message must not include the generic required-arguments line: %q", got)
			}
		})
	}
}

// TestExplainSchemaError_UnhandledKeywordFallsBackWithoutTail asserts the
// "fall back gracefully" contract for constraint keywords with no dedicated
// formatter (minimum, maximum, pattern, ...): the message degrades to the
// generic "wrong type or value" sentence, but issue #193's misleading
// "Required arguments" tail must NOT reappear just because the keyword is
// unrecognized — the field is present either way.
func TestExplainSchemaError_UnhandledKeywordFallsBackWithoutTail(t *testing.T) {
	params := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"limit": map[string]any{"type": "integer", "maximum": 100},
		},
		"required": []string{"limit"},
	}
	args := map[string]any{"limit": float64(500)}
	got := ExplainSchemaError("list", params, args, "limit", "maximum")
	want := "list: argument \"limit\" has the wrong type or value.\nExample: {\"limit\": 0}"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	if strings.Contains(got, "Required arguments") {
		t.Fatalf("message must not include the generic required-arguments line: %q", got)
	}
}

func TestExplainSchemaError_FlatTopLevelUnchanged(t *testing.T) {
	// Regression: a single-segment instance location (today's only case)
	// must still produce the unqualified "Required arguments:" line, with
	// no "in <container>" text anywhere.
	msg := ExplainSchemaError("edit_file", editParamsForExplain(), map[string]any{"file_path": "/x"}, "old_string", "")
	want := "edit_file: missing required argument \"old_string\".\n" +
		"Required arguments: file_path (string), old_string (string), new_string (string).\n" +
		"Example: {\"file_path\": \"...\", \"new_string\": \"...\", \"old_string\": \"...\"}"
	if msg != want {
		t.Fatalf("got:\n%s\nwant:\n%s", msg, want)
	}
	notMsg(t, msg, " in ", "flat top-level message must not gain an 'in <container>' qualifier")
}

func TestExplainSchemaError_DoesNotMutateStringRequired(t *testing.T) {
	required := []string{"new_string", "file_path", "old_string"}
	params := editParamsForExplain()
	params["required"] = required

	first := ExplainSchemaError("edit_file", params, map[string]any{}, "", "")
	second := ExplainSchemaError("edit_file", params, map[string]any{}, "", "")
	if first != second {
		t.Fatalf("explanation changed across calls:\nfirst:  %q\nsecond: %q", first, second)
	}
	if want := []string{"new_string", "file_path", "old_string"}; !reflect.DeepEqual(required, want) {
		t.Fatalf("required slice mutated: got %#v, want %#v", required, want)
	}
}

// TestConstraintMessage_UnparsableConstraintDeclinesToConstrain covers the
// schemaInt failure path of every limit keyword (the limit is not a number)
// and the empty-enum path: constraintMessage returns "" for each, which is
// what makes ExplainSchemaError fall back to its generic message - a limit
// it cannot parse names no constraint at all.
func TestConstraintMessage_UnparsableConstraintDeclinesToConstrain(t *testing.T) {
	cases := []struct {
		name    string
		field   string
		keyword string
		prop    map[string]any
		args    map[string]any
	}{
		{"minLength limit not an int", "name", "minLength", map[string]any{"type": "string", "minLength": "bad"}, map[string]any{"name": "hi"}},
		{"maxLength limit not an int", "name", "maxLength", map[string]any{"type": "string", "maxLength": true}, map[string]any{"name": "hi"}},
		{"maxItems limit not an int", "items", "maxItems", map[string]any{"type": "array", "maxItems": "bad"}, map[string]any{"items": []any{1, 2}}},
		{"minItems limit not an int", "items", "minItems", map[string]any{"type": "array", "minItems": "bad"}, map[string]any{"items": []any{1, 2}}},
		{"enum with no values", "color", "enum", map[string]any{"type": "string", "enum": []any{}}, map[string]any{"color": "red"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			params := map[string]any{
				"type":       "object",
				"properties": map[string]any{tc.field: tc.prop},
				"required":   []string{tc.field},
			}
			got := constraintMessage("my_tool", params, tc.field, tc.field, tc.keyword, tc.args, tc.field, nil)
			if got != "" {
				t.Fatalf("constraintMessage(%q) = %q, want it to decline to constrain", tc.keyword, got)
			}
		})
	}
}

// TestSchemaInt covers all three numeric type branches (float64, int, int64)
// and the failure case.
func TestSchemaInt(t *testing.T) {
	tests := []struct {
		name string
		v    any
		want int
		ok   bool
	}{
		{"float64", float64(42), 42, true},
		{"int", int(42), 42, true},
		{"int64", int64(42), 42, true},
		{"string", "42", 0, false},
		{"nil", nil, 0, false},
		{"bool", true, 0, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := schemaInt(tc.v)
			if got != tc.want || ok != tc.ok {
				t.Fatalf("schemaInt(%v) = (%d, %v), want (%d, %v)", tc.v, got, ok, tc.want, tc.ok)
			}
		})
	}
}

// TestFormatEnumValues covers formatEnumValues, the shared renderer for
// constraintMessage's and branchRequirement's enum clauses. Each case's
// want is json.Marshal's own output for that value: a string quoted,
// everything else its own JSON literal, never Go's %v syntax.
func TestFormatEnumValues(t *testing.T) {
	tests := []struct {
		name string
		v    any
		want []string
	}{
		{"[]string", []string{"open", "closed"}, []string{`"open"`, `"closed"`}},
		{"[]any strings", []any{"open", "closed"}, []string{`"open"`, `"closed"`}},
		{"[]any integers (float64, MCP-decoded shape)", []any{float64(1), float64(2), float64(3)}, []string{"1", "2", "3"}},
		{"[]any booleans", []any{true, false}, []string{"true", "false"}},
		{"[]any null", []any{nil}, []string{"null"}},
		{"[]any mixed types", []any{"open", float64(1), true, nil}, []string{`"open"`, "1", "true", "null"}},
		// A composite enum member renders as its own JSON value, not Go's %v
		// syntax (which would print "[1 2]"/"map[a:1]").
		{"[]any nested array", []any{[]any{float64(1), float64(2)}}, []string{"[1,2]"}},
		{"[]any nested object", []any{map[string]any{"a": float64(1)}}, []string{`{"a":1}`}},
		// JSON number encoding only turns to scientific notation above
		// ~1e21 or below ~1e-6 magnitude, so a whole-number enum value like
		// 1e20 renders as a plain decimal. Past that range it renders as
		// "1e+21" — still valid JSON, and matching json.Marshal is the
		// contract, not decimal notation at every magnitude.
		{"[]any large float stays decimal", []any{1e20}, []string{"100000000000000000000"}},
		{"[]any float past json.Marshal's decimal range", []any{1e21}, []string{"1e+21"}},
		// A genuinely typed slice or array (not []any) renders the same as
		// its []any equivalent — reflection walks any slice/array kind
		// uniformly, so these need no dedicated case in formatEnumValues.
		{"[]int", []int{1, 2, 3}, []string{"1", "2", "3"}},
		{"[]bool", []bool{true, false}, []string{"true", "false"}},
		{"[]float64", []float64{1.5, 2.5}, []string{"1.5", "2.5"}},
		{"[3]int array (not slice)", [3]int{1, 2, 3}, []string{"1", "2", "3"}},
		{"nil", nil, nil},
		{"string", "hello", nil},
		{"int", 42, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := formatEnumValues(tc.v)
			if len(got) != len(tc.want) {
				t.Fatalf("formatEnumValues(%v) = %v, want %v", tc.v, got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("formatEnumValues(%v)[%d] = %q, want %q", tc.v, i, got[i], tc.want[i])
				}
			}
		})
	}
}

// TestConstraintMessage_FieldSchemaNil covers the nil-fieldSchema path where
// the field has no schema properties.
func TestConstraintMessage_FieldSchemaNil(t *testing.T) {
	params := map[string]any{
		"type":       "object",
		"properties": map[string]any{},
		"required":   []string{"missing"},
	}
	args := map[string]any{"missing": "value"}
	got := constraintMessage("my_tool", params, "missing", "missing", "maxLength", args, "missing", nil)
	if got != "" {
		t.Fatalf("constraintMessage = %q, want empty", got)
	}
}

// TestResolveInstanceValue_NilPath covers the empty-path return.
func TestResolveInstanceValue_NilPath(t *testing.T) {
	args := map[string]any{"key": "val"}
	if got := resolveInstanceValue(args, ""); got != nil {
		t.Fatalf("resolveInstanceValue(\"\") = %v, want nil", got)
	}
}

// TestResolveInstanceValue_ArrayOutOfBounds covers the array-index path
// where the index is out of bounds.
func TestResolveInstanceValue_ArrayOutOfBounds(t *testing.T) {
	args := map[string]any{"items": []any{1, 2}}
	if got := resolveInstanceValue(args, "items/5"); got != nil {
		t.Fatalf("resolveInstanceValue out-of-bounds = %v, want nil", got)
	}
}

// TestResolveInstanceValue_NegativeIndex covers the array-index path with
// a negative index — arrayIndex won't match, so it tries map lookup.
func TestResolveInstanceValue_ArrayNotMap(t *testing.T) {
	args := map[string]any{"items": "not-an-array"}
	// "items/0" — arrayIndex("0") is true, but cur is not an array, so returns nil.
	if got := resolveInstanceValue(args, "items/0"); got != nil {
		t.Fatalf("resolveInstanceValue on non-array = %v, want nil", got)
	}
}

// TestResolveInstanceValue_MapNotMap covers the map-step path where cur
// is not a map.
func TestResolveInstanceValue_NestedNotMap(t *testing.T) {
	args := map[string]any{"key": 42}
	// "key/sub" — after resolving "key" to 42 (int), trying to resolve "sub"
	// as a map key fails because 42 is not a map.
	if got := resolveInstanceValue(args, "key/sub"); got != nil {
		t.Fatalf("resolveInstanceValue on non-map = %v, want nil", got)
	}
}

// TestResolveSchemaErrorContainer_NilSchema covers the nil-schema path where
// a segment's current schema node is nil.
func TestResolveSchemaErrorContainer_NilSchema(t *testing.T) {
	params := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"nested": map[string]any{}, // no properties, so resolving nested/x gets nil
		},
	}
	args := map[string]any{"nested": map[string]any{}}
	_, _, _, _, ok := resolveSchemaErrorContainer(params, args, "nested/x")
	if ok {
		t.Fatal("expected ok=false for nil schema resolution")
	}
}

// TestResolveSchemaErrorContainer_ArrayNoItems covers the array-without-items
// path: the schema is type:array but has no items.
func TestResolveSchemaErrorContainer_ArrayNoItems(t *testing.T) {
	params := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"arr": map[string]any{"type": "array"},
		},
	}
	args := map[string]any{"arr": []any{1}}
	_, _, _, _, ok := resolveSchemaErrorContainer(params, args, "arr/0")
	if ok {
		t.Fatal("expected ok=false for array without items")
	}
}

// TestResolveSchemaErrorContainer_TerminalArrayIndexAllPresent covers the
// terminal array-index path where all required fields are present, so ok=false.
func TestResolveSchemaErrorContainer_TerminalArrayIndexAllPresent(t *testing.T) {
	params := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"arr": map[string]any{
				"type":  "array",
				"items": map[string]any{"type": "object", "required": []string{"x"}},
			},
		},
	}
	args := map[string]any{"arr": []any{map[string]any{"x": 1}}}
	_, _, _, _, ok := resolveSchemaErrorContainer(params, args, "arr/0")
	if ok {
		t.Fatal("expected ok=false when all required present at terminal array index")
	}
}

// TestArrayIndex covers all branches of arrayIndex: empty, non-numeric,
// valid, and non-digit characters.
func TestArrayIndex(t *testing.T) {
	tests := []struct {
		seg string
		idx int
		ok  bool
	}{
		{"", 0, false},
		{"abc", 0, false},
		{"0", 0, true},
		{"42", 42, true},
		{"-1", 0, false},
		{"1a", 0, false},
		{"99999999999999999999999999", 0, false}, // overflow
	}
	for _, tc := range tests {
		t.Run(tc.seg, func(t *testing.T) {
			got, ok := arrayIndex(tc.seg)
			if got != tc.idx || ok != tc.ok {
				t.Fatalf("arrayIndex(%q) = (%d, %v), want (%d, %v)", tc.seg, got, ok, tc.idx, tc.ok)
			}
		})
	}
}

// TestFormatPath covers the formatPath function's array-index and property
// branches (lines 313-323).
func TestFormatPath(t *testing.T) {
	tests := []struct {
		segs []string
		want string
	}{
		{[]string{"updates", "0"}, "updates[0]"},
		{[]string{"questions", "0", "header"}, "questions[0].header"},
		{[]string{"name"}, "name"},
		{[]string{"a", "b"}, "a.b"},
		{[]string{"arr", "5", "nested", "2"}, "arr[5].nested[2]"},
	}
	for _, tc := range tests {
		t.Run(strings.Join(tc.segs, "/"), func(t *testing.T) {
			got := formatPath(tc.segs)
			if got != tc.want {
				t.Fatalf("formatPath(%v) = %q, want %q", tc.segs, got, tc.want)
			}
		})
	}
}

// TestParseExcerpt_EmptyRaw covers the empty-raw return.
func TestParseExcerpt_EmptyRaw(t *testing.T) {
	got := parseExcerpt(io.EOF, nil)
	if got != "" {
		t.Fatalf("parseExcerpt(nil) = %q, want empty", got)
	}
}

// TestParseExcerpt_UnexpectedEOFCapped covers the tail-capping path when the
// raw exceeds the window size.
func TestParseExcerpt_UnexpectedEOFCapped(t *testing.T) {
	raw := []byte(`{"key": "` + strings.Repeat("x", 500))
	got := parseExcerpt(io.ErrUnexpectedEOF, raw)
	if !strings.Contains(got, "...") {
		t.Fatalf("parseExcerpt capped = %q, want ellipsis", got)
	}
}

// TestParseExcerpt_SyntaxErrorCapped covers the prefix/suffix ellipsis path
// (lines 384-388).
func TestParseExcerpt_SyntaxErrorCapped(t *testing.T) {
	// Create a large input that triggers the window ellipsis.
	raw := []byte(`{"key": "` + strings.Repeat("x", 500) + `"}`)
	// Make it invalid by adding a bad char far in.
	raw = append(raw[:len(raw)-1], []byte("!!!}")...)
	var v any
	err := json.Unmarshal(raw, &v)
	if err == nil {
		t.Fatal("expected a parse error")
	}
	got := parseExcerpt(err, raw)
	// Should contain the marker and possibly ellipsis.
	if !strings.Contains(got, "near byte") {
		t.Fatalf("parseExcerpt = %q, want 'near byte'", got)
	}
}

// TestParseExcerpt_NonSyntaxError covers the fallback tail path
// for an error that is neither io.EOF nor *json.SyntaxError.
func TestParseExcerpt_NonSyntaxError(t *testing.T) {
	raw := []byte(`some raw input that is not JSON`)
	got := parseExcerpt(errors.New("some other error"), raw)
	if !strings.Contains(got, "ended with") {
		t.Fatalf("parseExcerpt(non-syntax) = %q, want 'ended with'", got)
	}
}

// TestParseExcerpt_NonSyntaxErrorCapped covers the tail-capping for the
// fallback path.
func TestParseExcerpt_NonSyntaxErrorCapped(t *testing.T) {
	raw := []byte(strings.Repeat("x", 500))
	got := parseExcerpt(errors.New("other error"), raw)
	if !strings.Contains(got, "...") {
		t.Fatalf("parseExcerpt capped = %q, want ellipsis", got)
	}
}

// TestIsUnexpectedJSONEOF covers both branches of isUnexpectedJSONEOF.
func TestIsUnexpectedJSONEOF(t *testing.T) {
	if !isUnexpectedJSONEOF(io.EOF) {
		t.Error("io.EOF should be unexpected EOF")
	}
	if !isUnexpectedJSONEOF(io.ErrUnexpectedEOF) {
		t.Error("io.ErrUnexpectedEOF should be unexpected EOF")
	}
	if isUnexpectedJSONEOF(errors.New("other")) {
		t.Error("other error should not be unexpected EOF")
	}
}

// TestSchemaIsArray covers schemaIsArray.
func TestSchemaIsArray(t *testing.T) {
	if !schemaIsArray(map[string]any{"type": "array"}) {
		t.Error("type:array should be true")
	}
	if schemaIsArray(map[string]any{"type": "object"}) {
		t.Error("type:object should be false")
	}
	if schemaIsArray(map[string]any{}) {
		t.Error("missing type should be false")
	}
}

// TestExamplePlaceholder covers all type branches (lines 439-452).
func TestExamplePlaceholder(t *testing.T) {
	tests := []struct {
		typ  string
		want string
	}{
		{"integer", "0"},
		{"number", "0"},
		{"boolean", "false"},
		{"array", "[]"},
		{"object", "{}"},
		{"string", `"..."`},
		{"", `"..."`},
	}
	for _, tc := range tests {
		t.Run(tc.typ, func(t *testing.T) {
			got := examplePlaceholder(tc.typ)
			if got != tc.want {
				t.Fatalf("examplePlaceholder(%q) = %q, want %q", tc.typ, got, tc.want)
			}
		})
	}
}

// TestAsStringSlice covers asStringSlice with various input types.
func TestAsStringSlice(t *testing.T) {
	tests := []struct {
		name string
		v    any
		want []string
	}{
		{"[]string", []string{"a", "b"}, []string{"a", "b"}},
		{"[]any", []any{"a", "b"}, []string{"a", "b"}},
		{"[]any with non-strings", []any{"a", 1, "b"}, []string{"a", "b"}},
		{"nil", nil, nil},
		{"string", "hello", nil},
		{"int", 42, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := asStringSlice(tc.v)
			if len(got) != len(tc.want) {
				t.Fatalf("asStringSlice(%v) = %v, want %v", tc.v, got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("asStringSlice(%v)[%d] = %q, want %q", tc.v, i, got[i], tc.want[i])
				}
			}
		})
	}
}

// Issue #4099: objectCandidateSatisfies judges a nested property through
// candidateMatchesSchema, whose scalar path read only a schema's own keywords.
// A property defined through a combining applicator (anyOf/oneOf/allOf/not/...)
// was therefore reported as satisfied whatever the scalar value, so an object
// candidate could be reported as satisfying a schema it does not. The walk
// cannot evaluate an applicator for a scalar, so it refuses rather than
// asserts, and the candidate declines.
func TestObjectCandidateSatisfies_NestedScalarApplicator(t *testing.T) {
	t.Parallel()
	str := map[string]any{"type": "string"}
	num := map[string]any{"type": "integer"}
	// A nested object property the recursive check CAN evaluate: the fix must
	// not turn this into a blanket refusal of anything with a nested shape.
	nested := map[string]any{
		"type":       "object",
		"properties": map[string]any{"x": num},
	}
	for _, tc := range []struct {
		name  string
		value any
		prop  map[string]any
		want  bool
	}{
		// Refused: an applicator the scalar path does not evaluate. The branch
		// case is refused too: evaluating the branches would assert, and the
		// package's direction is to refuse when unsure.
		{"anyOf no branch matches", "x", map[string]any{"anyOf": []any{num}}, false},
		{"anyOf a branch matches", 1, map[string]any{"anyOf": []any{num}}, false},
		{"oneOf", "x", map[string]any{"oneOf": []any{num}}, false},
		{"allOf", 5, map[string]any{"allOf": []any{str}}, false},
		{"not", "x", map[string]any{"not": str}, false},
		{"$ref", "x", map[string]any{"$ref": "#/defs/x"}, false},
		{"pattern", "zzz", map[string]any{"pattern": "^a"}, false},
		// Unchanged: a schema speaking only its own keywords is still judged.
		{"own keyword matches", 1, num, true},
		{"own keyword rejects", "x", num, false},
		{"own numeric bound accepts", 7, map[string]any{"minimum": 5}, true},
		{"own numeric bound rejects", 1, map[string]any{"minimum": 5}, false},
		{"own const rejects a scalar", 1, map[string]any{"const": 2}, false},
		{"own type rejects a scalar", "x", map[string]any{"type": "object"}, false},
		// The own-keyword check must run before the container dispatch: the
		// object walk does not read the candidate's own const.
		{"own const rejects an object candidate", map[string]any{"x": 2}, map[string]any{"const": map[string]any{"x": 1}}, false},
		// Unchanged: a container value keeps its recursive check.
		{"nested object satisfies", map[string]any{"x": 1}, nested, true},
		{"nested object rejects", map[string]any{"x": "no"}, nested, false},
		{"object value with anyOf declines", map[string]any{}, map[string]any{"anyOf": []any{num}}, false},
		{"array value with anyOf declines", []any{}, map[string]any{"anyOf": []any{num}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			schema := map[string]any{"properties": map[string]any{"a": tc.prop}}
			got := objectCandidateSatisfies(map[string]any{"a": tc.value}, schema)
			if got != tc.want {
				t.Fatalf("objectCandidateSatisfies(a=%v) against %v = %v, want %v", tc.value, tc.prop, got, tc.want)
			}
		})
	}
}

// taskListParams mirrors DefTaskList's parameters (this package must stay
// dependency-free of agent/internal/tool, so the fixture is hand-built rather
// than calling the real Def* function). tasks is the append-branch array,
// updates the update-branch array; the real schema selects between them by
// the action value in prose, not by a combinator — the handler enforces it.
// The "For <action>:" description tags are what the branch detection keys on.
// taskListParams is a SYNTHETIC action-enum schema shaped like the pre-rework
// DefTaskList, kept because the branch machinery it exercises (actionTag
// parsing, namedBranch enum membership, action-scoped arrays) still serves
// manage_worktree and any MCP tool carrying a selector; task_list itself is
// presence-based now and cannot produce these failures.
func taskListParams() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"action": map[string]any{
				"type": "string",
				"enum": []string{"view", "append", "update"},
			},
			"tasks": map[string]any{
				"type":        "array",
				"description": "For append: tasks to add. Each has a type, brief description (<10 words), a detailed prompt, and optional reasoning_effort.",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"type":             map[string]any{"type": "string", "enum": []string{"research", "implement", "verify", "fix"}},
						"description":      map[string]any{"type": "string"},
						"prompt":           map[string]any{"type": "string"},
						"reasoning_effort": map[string]any{"type": "string"},
					},
					"required": []string{"type", "description", "prompt"},
				},
			},
			"updates": map[string]any{
				"type":        "array",
				"description": "For update: list of {id, status} pairs with optional notes.",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"id":     map[string]any{"type": "integer"},
						"status": map[string]any{"type": "string", "enum": []string{"open", "in_progress", "done", "cancelled"}},
						"notes":  map[string]any{"type": "string"},
					},
					"required": []string{"id", "status"},
				},
			},
		},
		"required": []string{"action"},
	}
}

// taskListUpdateArgs mirrors the exact failing call shape from live session
// 034FsgXdyimiBvbubPlB4w (issue #626): action "update" with the update
// entries placed in the append-branch "tasks" array. Schema validation fails
// inside tasks[0] ("missing required type/description/prompt"), and the
// explanation must name the branch that produced the requirement and show the
// shape the caller's action actually uses — not the bare append-branch
// required-list, which reads to an update caller as describing its own call.
func taskListUpdateArgs() map[string]any {
	return map[string]any{
		"action": "update",
		"tasks": []any{map[string]any{
			"id":               float64(1),
			"status":           "in_progress",
			"notes":            "",
			"reasoning_effort": "inherit",
		}},
	}
}

// Issue #626: a conditional sub-schema failure (tasks[0] applies to
// action:"append") must not be presented as a plain missing-argument error.
// The old message — missing required argument "type" in tasks[0] + the
// append-branch required list + a top-level-only Example — sends an update
// caller into an unrecoverable loop: following it (adding type/description/
// prompt to tasks[0]) still fails, this time with the handler's "update
// requires a non-empty 'updates' array", and the two errors alternate without
// either ever stating the actual fix. The golden pins the full machine
// contract: the branch attribution, the update-branch Example, and the
// pointer to the array the caller's action actually takes.
func TestExplainSchemaError_TaskListUpdateCallerGolden(t *testing.T) {
	got := ExplainSchemaError("task_list", taskListParams(), taskListUpdateArgs(), "tasks/0", "")
	want := "task_list: missing required argument \"type\" in tasks[0].\n" +
		"Required arguments in tasks[0] for action \"append\": type (string), description (string), prompt (string).\n" +
		"Example: {\"action\": \"update\", \"updates\": [{\"id\": 0, \"status\": \"...\"}]} " +
		"Your action \"update\" takes \"updates\" (sent: tasks)."
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

// The reverse misplacement (append caller sending the update array) gets the
// mirror-image guidance: the update-branch requirement is attributed to
// action "update", and the caller is pointed at "tasks".
func TestExplainSchemaError_TaskListAppendCallerGolden(t *testing.T) {
	args := map[string]any{
		"action":  "append",
		"updates": []any{map[string]any{"id": float64(1)}},
	}
	got := ExplainSchemaError("task_list", taskListParams(), args, "updates/0", "")
	want := "task_list: missing required argument \"status\" in updates[0].\n" +
		"Required arguments in updates[0] for action \"update\": id (integer), status (string).\n" +
		"Example: {\"action\": \"append\", \"tasks\": [{\"description\": \"...\", \"prompt\": \"...\", \"type\": \"...\"}]} " +
		"Your action \"append\" takes \"tasks\" (sent: updates)."
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

// Issue #626 complaint 3 (round 2): a same-branch caller — correct usage,
// append with a task missing prompt — must get the append-shaped Example,
// not the action-only template that gives no usable branch context.
func TestExplainSchemaError_SameBranchCallerGetsBranchExample(t *testing.T) {
	args := map[string]any{
		"action": "append",
		"tasks": []any{map[string]any{
			"type":        "implement",
			"description": "d",
		}},
	}
	got := ExplainSchemaError("task_list", taskListParams(), args, "tasks/0", "")
	want := "task_list: missing required argument \"prompt\" in tasks[0].\n" +
		"Required arguments in tasks[0]: type (string), description (string), prompt (string).\n" +
		"Example: {\"action\": \"append\", \"tasks\": [{\"description\": \"...\", \"prompt\": \"...\", \"type\": \"...\"}]}"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

// Issue #626 round 2, finding 1: a present field inside the wrong branch's
// array (a type error, not a missing field) must also carry the branch
// attribution — the early return on the present-field path otherwise enters
// the same unrecoverable loop one step later.
func TestExplainSchemaError_PresentFieldInWrongBranchNamesBranch(t *testing.T) {
	args := map[string]any{
		"action": "update",
		"tasks": []any{map[string]any{
			"type":        123,
			"description": "d",
			"prompt":      "p",
		}},
	}
	got := ExplainSchemaError("task_list", taskListParams(), args, "tasks/0/type", "type")
	want := "task_list: argument \"tasks[0].type\" has the wrong type or value.\n" +
		"Example: {\"action\": \"update\", \"updates\": [{\"id\": 0, \"status\": \"...\"}]} " +
		"(this failure is in the array for action \"append\"; your action \"update\" takes \"updates\", not tasks)"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

// A constraint-keyword message on the present-field path (enum violation)
// inside the wrong branch's array carries the branch tail too.
func TestExplainSchemaError_ConstraintKeywordInWrongBranchGolden(t *testing.T) {
	args := map[string]any{
		"action": "update",
		"tasks": []any{map[string]any{
			"type":        "bogus",
			"description": "d",
			"prompt":      "p",
		}},
	}
	got := ExplainSchemaError("task_list", taskListParams(), args, "tasks/0/type", "enum")
	want := "task_list: argument \"tasks[0].type\" is not one of the allowed values: \"research\", \"implement\", \"verify\", \"fix\". Value is \"bogus\". " +
		"(this failure is in the array for action \"append\"; your action \"update\" takes \"updates\", not tasks)"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

// A top-level tagged array supplied with the wrong type (a string instead of
// an array) still gets the caller's own branch shape in the Example.
func TestExplainSchemaError_TopLevelTaggedArrayWrongTypeGolden(t *testing.T) {
	args := map[string]any{"action": "update", "tasks": "oops"}
	got := ExplainSchemaError("task_list", taskListParams(), args, "tasks", "type")
	want := "task_list: argument \"tasks\" has the wrong type or value.\n" +
		"Example: {\"action\": \"update\", \"updates\": [{\"id\": 0, \"status\": \"...\"}]}"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

// Both action-scoped arrays sent: the failure still names the branch it
// came from on both the missing-field and present-field paths (round 3
// alignment — the two paths previously disagreed, with the present-field
// path dropping the attribution entirely when the correct array was also
// sent).
func TestExplainSchemaError_BothArraysSentStillNamesBranch(t *testing.T) {
	both := map[string]any{
		"action":  "update",
		"tasks":   []any{map[string]any{"id": 1, "status": "in_progress"}},
		"updates": []any{map[string]any{"id": 2, "status": "done"}},
	}
	missingPath := ExplainSchemaError("task_list", taskListParams(), both, "tasks/0", "")
	if !strings.Contains(missingPath, `for action "append"`) {
		t.Fatalf("missing-field path dropped branch attribution when both arrays were sent: %q", missingPath)
	}
	// Present-field variant: type error in the wrong branch's array.
	present := map[string]any{
		"action":  "update",
		"tasks":   []any{map[string]any{"type": 123, "description": "d", "prompt": "p"}},
		"updates": []any{map[string]any{"id": 2, "status": "done"}},
	}
	presentPath := ExplainSchemaError("task_list", taskListParams(), present, "tasks/0/type", "type")
	if !strings.Contains(presentPath, `array for action "append"`) {
		t.Fatalf("present-field path dropped branch attribution when both arrays were sent: %q", presentPath)
	}
}

// A prose "For X: ..." description whose X is not a member of the selector's
// enum must not be treated as a branch tag (read_file's "For large files read
// in slices: ..." style on an array-tagged property). The message falls back
// to the generic form with no branch attribution.
func TestExplainSchemaError_ProseTagOutsideEnumIsNotBranch(t *testing.T) {
	params := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"action": map[string]any{"type": "string", "enum": []string{"view", "append", "update"}},
			"slices": map[string]any{
				"type":        "array",
				"description": "For large files read in slices: line ranges.",
				"items": map[string]any{
					"type":       "object",
					"properties": map[string]any{"start": map[string]any{"type": "integer"}},
					"required":   []string{"start"},
				},
			},
		},
		"required": []string{"action"},
	}
	args := map[string]any{"action": "view", "slices": []any{map[string]any{}}}
	got := ExplainSchemaError("read_file", params, args, "slices/0", "")
	// The guard this pins: the parsed tag "large files read in slices" is not
	// in the selector's enum, so it must NOT be named as a branch. This
	// assertion fails if the enum-membership check in namedBranch is removed
	// (verified by experiment: disabling the guard produces branch
	// attribution here).
	if strings.Contains(got, "large files read in slices") {
		t.Fatalf("prose tag outside the selector enum was treated as a branch: %q", got)
	}
	if strings.Contains(got, "for action") {
		t.Fatalf("message must not attribute a branch when the tag is not an enum member: %q", got)
	}
	want := "read_file: missing required argument \"start\" in slices[0].\n" +
		"Required arguments in slices[0]: start (integer).\n" +
		"Example: {\"slices\": [{\"start\": 0}]}"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

// The branch detection runs on every explained schema error, including MCP
// tool schemas where no action selector exists and it never fires. On such a
// schema it must not allocate: the selector walk checks the required list
// and enum for presence without materializing []string copies (finding #3
// from the #626 review; round 3 extended this to the enum-membership check,
// which now uses listContains instead of asStringSlice).
func TestActionSelector_NoAllocationsOnSelectorlessSchema(t *testing.T) {
	params := map[string]any{
		"type":       "object",
		"properties": map[string]any{"file_path": map[string]any{"type": "string"}},
		"required":   []string{"file_path"},
	}
	args := map[string]any{}
	allocs := testing.AllocsPerRun(100, func() {
		_, _ = actionSelector(params, args)
	})
	if allocs > 0 {
		t.Fatalf("actionSelector allocated %v per run on a selector-less schema; want 0", allocs)
	}
}

// The enum-membership check inside namedBranch must also be
// allocation-free: a schema with a selector and a tagged property whose tag
// is not in the enum (the guard's not-firing branch) walks the enum without
// materializing a []string copy (round 3, finding E2).
func TestNamedBranch_NoAllocationsWhenTagOutsideEnum(t *testing.T) {
	params := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action": map[string]any{"type": "string", "enum": []any{"view", "append", "update"}},
			"slices": map[string]any{
				"type":        "array",
				"description": "For large files read in slices: line ranges.",
			},
		},
		"required": []string{"action"},
	}
	args := map[string]any{}
	// The container path must use the display form ("slices[0]", as
	// resolveSchemaErrorContainer's formatPath renders it) — a JSON-Pointer
	// form like "slices/0" parses as a single property name in
	// pathRootProperty, finds no such property, and exits at the empty-tag
	// check before the enum walk the test exists to measure.
	allocs := testing.AllocsPerRun(100, func() {
		_, _, _ = namedBranch(params, args, "slices[0]")
	})
	if allocs > 0 {
		t.Fatalf("namedBranch allocated %v per run when the tag is outside the enum; want 0", allocs)
	}
}

// Issue #622: constraintMessage reads the failing property's enum off the
// container's TOP-LEVEL property. When the enum is narrowed inside an
// anyOf/allOf branch (/anyOf/0/properties/sandbox/enum) that announces the
// top-level list, which here literally contains the rejected value "off" —
// the same misdirection as #621, but reached because a root anyOf/allOf keeps
// its leaf keyword. The branch's own narrowed enum is the list that rejected
// the value, so the message must render that.
const branchEnumSchemaTemplate = `{
	"type": "object",
	"properties": {
		"task": {"type": "string"},
		"sandbox": {"type": "string", "enum": ["off", "read-only", "workspace-write", "restricted"]},
		"sandbox_net": {"type": "boolean"}
	},
	"required": ["task"],
	"COMBINATOR": [
		{"required": ["sandbox", "sandbox_net"],
		 "properties": {"sandbox": {"enum": ["read-only", "workspace-write", "restricted"]}}}
	]
}`

// branchEnumValidate compiles the schema, validates with the real
// santhosh-tekuri/jsonschema library (the registry's own path), and returns the
// decoded schema, the deepest cause's instance location and keyword location —
// the exact values offendingField and offendingKeywordLocation hand
// ExplainSchemaError.
func branchEnumValidate(t *testing.T, schemaJSON string, args map[string]any) (map[string]any, string, string) {
	t.Helper()
	c := jsonschema.NewCompiler()
	if err := c.AddResource("mem://branch_enum.json", strings.NewReader(schemaJSON)); err != nil {
		t.Fatalf("add resource: %v", err)
	}
	schema, err := c.Compile("mem://branch_enum.json")
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	var params map[string]any
	if err := json.Unmarshal([]byte(schemaJSON), &params); err != nil {
		t.Fatalf("decode schema: %v", err)
	}
	verr := schema.Validate(args)
	if verr == nil {
		t.Fatalf("schema unexpectedly accepted args %v", args)
	}
	var ve *jsonschema.ValidationError
	if !errors.As(verr, &ve) {
		t.Fatalf("not a validation error: %v", verr)
	}
	for len(ve.Causes) > 0 {
		ve = ve.Causes[0]
	}
	return params, strings.Trim(ve.InstanceLocation, "/"), ve.KeywordLocation
}

// A branch-narrowed enum under a root anyOf/allOf must render the branch's own
// allowed-values list, never the top-level list that contains the rejected
// value (issue #622).
func TestExplainSchemaError_BranchEnumReadsBranchSchema(t *testing.T) {
	t.Parallel()
	args := map[string]any{"task": "ping", "sandbox": "off", "sandbox_net": true}
	for _, comb := range []string{"anyOf", "allOf"} {
		t.Run(comb, func(t *testing.T) {
			schemaJSON := strings.Replace(branchEnumSchemaTemplate, "COMBINATOR", comb, 1)
			params, field, loc := branchEnumValidate(t, schemaJSON, args)
			if field != "sandbox" {
				t.Fatalf("offendingField = %q, want %q", field, "sandbox")
			}
			if loc != "/"+comb+"/0/properties/sandbox/enum" {
				t.Fatalf("offendingKeywordLocation = %q, want the branch-level sandbox enum", loc)
			}
			msg := ExplainSchemaError("delegate", params, args, field, loc)
			notMsg(t, msg, `"off", "read-only"`, "branch-level enum rendered the top-level sandbox enum that lists the rejected value")
			wantMsg(t, msg, `is not one of the allowed values: "read-only", "workspace-write", "restricted"`, "message must render the branch's narrowed sandbox enum")
		})
	}
}

// A branch-narrowed `required` list is resolved from the branch's own schema,
// so the missing-property message names the branch's property. The example
// must not then be built from the container's top-level property — that shape
// need not satisfy the branch, so copying it and re-sending still fails the
// same arm (issue #622 review).
const branchRequiredSchema = `{
	"type": "object",
	"properties": {"opts": {"type": "object", "properties": {"a": {"type": "string"}}}},
	"required": ["opts"],
	"allOf": [
		{"properties": {"opts": {"required": ["b"], "properties": {"b": {"type": "string"}}}}}
	]
}`

func TestExplainSchemaError_BranchRequiredOmitsUncheckedExample(t *testing.T) {
	t.Parallel()
	args := map[string]any{"opts": map[string]any{}}
	params, field, loc := branchEnumValidate(t, branchRequiredSchema, args)
	if field != "opts" {
		t.Fatalf("offendingField = %q, want %q", field, "opts")
	}
	if loc != "/allOf/0/properties/opts/required" {
		t.Fatalf("offendingKeywordLocation = %q, want the branch's required list", loc)
	}
	msg := ExplainSchemaError("probe_tool", params, args, field, loc)
	wantMsg(t, msg, "missing required properties: opts.b", "message must name the branch's missing property")
	notMsg(t, msg, "Example:", "message showed a top-level example that omits the property it just named missing")
}
