package repair

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
)

// TestConstraintMessage_MinLength covers the minLength constraint keyword
// (lines 120-127): field is a string below the minimum length.
func TestConstraintMessage_MinLength(t *testing.T) {
	params := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name": map[string]any{"type": "string", "minLength": 5},
		},
		"required": []string{"name"},
	}
	args := map[string]any{"name": "hi"}
	got := ExplainSchemaError("my_tool", params, args, "name", "minLength")
	want := `my_tool: argument "name" is below minLength (5). Value "hi" is 2 characters.`
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

// TestConstraintMessage_UnrecognizedKeyword covers the default case where
// a keyword is not one of the recognized constraints.
func TestConstraintMessage_UnrecognizedKeyword(t *testing.T) {
	params := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"val": map[string]any{"type": "integer", "minimum": 10},
		},
		"required": []string{"val"},
	}
	args := map[string]any{"val": float64(5)}
	got := constraintMessage("my_tool", params, "val", "val", "minimum", args, "val", nil)
	if got != "" {
		t.Fatalf("constraintMessage = %q, want empty for unrecognized keyword", got)
	}
}

// TestResolveInstanceValue_DeepNested covers a successful deep nested
// resolution with alternating array and map steps.
func TestResolveInstanceValue_DeepNested(t *testing.T) {
	args := map[string]any{
		"items": []any{
			map[string]any{"name": "first"},
		},
	}
	got := resolveInstanceValue(args, "items/0/name")
	if got != "first" {
		t.Fatalf("resolveInstanceValue = %v, want \"first\"", got)
	}
}

// TestParseExcerpt_UnexpectedEOF covers the io.EOF/io.ErrUnexpectedEOF path.
func TestParseExcerpt_UnexpectedEOF(t *testing.T) {
	raw := []byte(`{"key": "val`)
	got := parseExcerpt(io.ErrUnexpectedEOF, raw)
	if !strings.Contains(got, "ended with") {
		t.Fatalf("parseExcerpt(io.ErrUnexpectedEOF) = %q, want 'ended with'", got)
	}
}

// TestParseExcerpt_SyntaxError covers the *json.SyntaxError path with a
// valid offset.
func TestParseExcerpt_SyntaxError(t *testing.T) {
	raw := []byte(`{"key": }`)
	var v any
	err := json.Unmarshal(raw, &v)
	if err == nil {
		t.Fatal("expected a parse error")
	}
	if _, ok := errors.AsType[*json.SyntaxError](err); !ok {
		t.Fatalf("error = %T, want *json.SyntaxError", err)
	}
	got := parseExcerpt(err, raw)
	if !strings.Contains(got, "near byte") || !strings.Contains(got, ">>>") {
		t.Fatalf("parseExcerpt = %q, want 'near byte' and '>>>'", got)
	}
}

// TestParseExcerpt_SyntaxErrorUnexpectedEOF covers the special case where
// the syntax error is "unexpected end of JSON input", which
// positions the marker at the end of the input.
func TestParseExcerpt_SyntaxErrorUnexpectedEOF(t *testing.T) {
	raw := []byte(`{"key": "val`)
	err := realJSONError(t, raw)
	if _, ok := errors.AsType[*json.SyntaxError](err); !ok {
		t.Fatalf("error = %T, want *json.SyntaxError", err)
	}
	got := parseExcerpt(err, raw)
	if !strings.Contains(got, "near byte") {
		t.Fatalf("parseExcerpt = %q, want 'near byte'", got)
	}
}

// TestRequiredNames covers requiredNames.
func TestRequiredNames(t *testing.T) {
	schema := map[string]any{"required": []string{"a", "b", "c"}}
	got := requiredNames(schema)
	if len(got) != 3 || got[0] != "a" || got[1] != "b" || got[2] != "c" {
		t.Fatalf("requiredNames = %v, want [a b c]", got)
	}
}

// TestMinimalExample covers the minimalExample function with various types
// (lines 424-437).
func TestMinimalExample(t *testing.T) {
	params := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name":   map[string]any{"type": "string"},
			"count":  map[string]any{"type": "integer"},
			"flag":   map[string]any{"type": "boolean"},
			"items":  map[string]any{"type": "array"},
			"config": map[string]any{"type": "object"},
		},
		"required": []string{"name", "count", "flag", "items", "config"},
	}
	got := minimalExample(params)
	// Should contain all required fields sorted alphabetically.
	for _, key := range []string{"config", "count", "flag", "items", "name"} {
		if !strings.Contains(got, fmt.Sprintf("%q:", key)) {
			t.Fatalf("minimalExample missing %q: %s", key, got)
		}
	}
}

// TestExplainSchemaError_ContainerPathMissingField covers the "missing
// required argument in <container>" path where containerPath
// is non-empty.
func TestExplainSchemaError_ContainerPathMissingField(t *testing.T) {
	params := taskListParamsForExplain()
	args := map[string]any{
		"action":  "update",
		"updates": []any{map[string]any{"status": "done"}},
	}
	got := ExplainSchemaError("task_list", params, args, "updates/0", "")
	if !strings.Contains(got, "missing required argument") || !strings.Contains(got, "updates[0]") {
		t.Fatalf("got:\n%s\nwant missing required in updates[0]", got)
	}
}

// TestExplainSchemaError_ContainerPathRequiredList covers the "Required
// arguments in <container>" tail.
func TestExplainSchemaError_ContainerPathRequiredList(t *testing.T) {
	params := taskListParamsForExplain()
	args := map[string]any{
		"action":  "update",
		"updates": []any{map[string]any{}},
	}
	got := ExplainSchemaError("task_list", params, args, "updates/0", "")
	if !strings.Contains(got, "Required arguments in updates[0]:") {
		t.Fatalf("got:\n%s\nwant 'Required arguments in updates[0]:'", got)
	}
}

// TestExplainSchemaError_NoInstanceLocation covers the !haveField case
// where instanceLocation is empty.
func TestExplainSchemaError_NoInstanceLocation(t *testing.T) {
	got := ExplainSchemaError("my_tool", editParamsForExplain(), map[string]any{}, "", "")
	if !strings.Contains(got, "arguments did not match the schema") {
		t.Fatalf("got:\n%s\nwant 'arguments did not match the schema'", got)
	}
}

// TestExplainSchemaError_PresentFieldWithContainerPath covers the
// present-field path with containerPath != "".
func TestExplainSchemaError_PresentFieldWithContainerPath(t *testing.T) {
	params := askUserParamsWithHeaderMaxLengthForExplain()
	args := map[string]any{
		"questions": []any{map[string]any{
			"header":   strings.Repeat("x", 20),
			"question": "q",
			"options":  []any{},
		}},
	}
	got := ExplainSchemaError("ask_user", params, args, "questions/0/header", "maxLength")
	if !strings.Contains(got, "questions[0].header") {
		t.Fatalf("got:\n%s\nwant 'questions[0].header'", got)
	}
}

// TestExplainJSONError_EmptyRaw covers ExplainJSONError with nil raw, which
// produces no excerpt.
func TestExplainJSONError_EmptyRaw(t *testing.T) {
	got := ExplainJSONError("my_tool", editParamsForExplain(), errors.New("parse error"), nil)
	if !strings.Contains(got, "my_tool") || !strings.Contains(got, "JSON object") {
		t.Fatalf("got:\n%s\nwant tool name and JSON object", got)
	}
}
