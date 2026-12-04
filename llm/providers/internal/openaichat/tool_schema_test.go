package openaichat

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"
)

// rewriteCase is one schema shape the rewrite treats differently.
type rewriteCase struct {
	name    string
	schema  map[string]any
	changed bool
	want    map[string]any
}

func branch(props map[string]any, required ...string) map[string]any {
	b := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		b["required"] = required
	}
	return b
}

func scalar() map[string]any { return map[string]any{"type": "string"} }

func rewriteCases() []rewriteCase {
	return []rewriteCase{
		{
			name:    "root anyOf becomes oneOf",
			changed: true,
			schema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"a": scalar(), "b": scalar()},
				"anyOf":      []any{branch(map[string]any{"a": scalar()}, "a"), branch(map[string]any{"b": scalar()}, "b")},
			},
			want: map[string]any{
				"type":       "object",
				"properties": map[string]any{"a": scalar(), "b": scalar()},
				"oneOf":      []any{branch(map[string]any{"a": scalar()}, "a"), branch(map[string]any{"b": scalar()}, "b")},
			},
		},
		{
			name:    "nested property anyOf becomes oneOf",
			changed: true,
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{"hub": map[string]any{
					"type":  "object",
					"anyOf": []any{branch(map[string]any{"a": scalar()}, "a")},
				}},
			},
			want: map[string]any{
				"type": "object",
				"properties": map[string]any{"hub": map[string]any{
					"type":  "object",
					"oneOf": []any{branch(map[string]any{"a": scalar()}, "a")},
				}},
			},
		},
		{
			name:    "anyOf inside not is left alone",
			changed: false,
			schema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"a": scalar()},
				"not": map[string]any{"anyOf": []any{
					map[string]any{"type": "object", "required": []string{"a"}},
				}},
			},
		},
		{
			name:    "existing oneOf is preserved beside the rewrite",
			changed: true,
			schema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"a": scalar(), "b": scalar()},
				"anyOf":      []any{branch(map[string]any{"a": scalar()}, "a")},
				"oneOf":      []any{branch(map[string]any{"b": scalar()}, "b")},
			},
			want: map[string]any{
				"type":       "object",
				"properties": map[string]any{"a": scalar(), "b": scalar()},
				"oneOf":      []any{branch(map[string]any{"a": scalar()}, "a")},
				"allOf": []any{
					map[string]any{"oneOf": []any{branch(map[string]any{"b": scalar()}, "b")}},
				},
			},
		},
		{
			name:    "schema without anyOf is untouched",
			changed: false,
			schema:  map[string]any{"type": "object", "properties": map[string]any{"a": scalar()}},
		},
	}
}

func TestAnyOfAsOneOf(t *testing.T) {
	t.Parallel()
	for _, tc := range rewriteCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			original, err := json.Marshal(tc.schema)
			if err != nil {
				t.Fatal(err)
			}
			got, changed := AnyOfAsOneOf(tc.schema)
			if changed != tc.changed {
				t.Fatalf("changed = %v, want %v", changed, tc.changed)
			}
			if tc.want != nil {
				gotJSON, err := json.Marshal(got)
				if err != nil {
					t.Fatal(err)
				}
				wantJSON, err := json.Marshal(tc.want)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(gotJSON, wantJSON) {
					t.Fatalf("rewritten schema = %s, want %s", gotJSON, wantJSON)
				}
			}
			// The caller's map is the schema the catalog priced and the tool
			// registry validated, so a rewrite must never change it.
			after, err := json.Marshal(tc.schema)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(original, after) {
				t.Fatalf("input mutated: before %s, after %s", original, after)
			}
		})
	}
}

// A Go builder writes properties as map[string]map[string]any and combinators
// as []map[string]any. The rewrite must copy those shapes too, rather than
// share the caller's children.
func TestAnyOfAsOneOfCopiesTypedContainers(t *testing.T) {
	t.Parallel()
	child := map[string]any{"type": "object", "properties": map[string]any{"a": scalar()}, "required": []string{"a"}}
	schema := map[string]any{
		"type":       "object",
		"properties": map[string]map[string]any{"hub": child},
		"anyOf":      []map[string]any{child},
	}
	got, changed := AnyOfAsOneOf(schema)
	if !changed {
		t.Fatal("typed anyOf was not rewritten")
	}
	if _, still := got["anyOf"]; still {
		t.Fatal("rewritten schema still carries anyOf")
	}
	if _, ok := got["oneOf"].([]any); !ok {
		t.Fatalf("oneOf = %T, want the copied []any the schema walk reads", got["oneOf"])
	}
	// The caller's typed combinator is not the rewritten one.
	if _, still := schema["anyOf"]; !still {
		t.Fatal("typed caller combinator was removed")
	}
}

// A schema that contains itself is cut by the copy rather than walked forever.
func TestAnyOfAsOneOfCutsCycles(t *testing.T) {
	t.Parallel()
	schema := map[string]any{"type": "object"}
	schema["properties"] = map[string]any{"self": schema}
	_, _ = AnyOfAsOneOf(schema)
	if !reflect.DeepEqual(schema["properties"].(map[string]any)["self"], schema) {
		t.Fatal("cycle cut mutated the caller's schema")
	}
}
