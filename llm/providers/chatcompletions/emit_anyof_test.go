package chatcompletions

import (
	"bytes"
	"encoding/json"
	"testing"

	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// chatRouteAnyOfAsOneOf is a non-strict Chat row that states the Gemini
// anyOf rewrite, the route the defect was reproduced on.
func chatRouteAnyOfAsOneOf() registry.Resolved {
	row := chatRouteOn(false)
	row.Caps.ToolSchemaAnyOfAsOneOf = new(true)
	return row
}

// managerShapedSchema carries both rewrite decisions: a root anyOf the endpoint
// rejects, and an anyOf under not the endpoint accepts and a oneOf depends on.
func managerShapedSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"target": map[string]any{"type": "string"},
			"hub":    map[string]any{"type": "object", "properties": map[string]any{"ref": map[string]any{"type": "string"}}},
		},
		"required": []string{"intent"},
		"anyOf": []any{
			map[string]any{"type": "object", "required": []string{"target"}, "not": map[string]any{"type": "object", "required": []string{"hub"}}},
			map[string]any{"type": "object", "required": []string{"hub"}, "not": map[string]any{"anyOf": []any{
				map[string]any{"type": "object", "required": []string{"target"}},
			}}},
		},
	}
}

// The deriver and the builder must agree byte for byte, not merely in length:
// this rewrite is the one capability whose emitted schema the caller's catalog
// count did not price at all.
func TestTheAnyOfRewriteMatchesTheBuiltWireSchemas(t *testing.T) {
	t.Parallel()
	defs := []llm.ToolDefinition{{Name: "manager_tool", Parameters: managerShapedSchema()}}
	res := chatRouteAnyOfAsOneOf()
	body, err := buildBody(llm.Request{Messages: []llm.Message{llm.User("hi")}, Tools: defs}, res, false)
	if err != nil {
		t.Fatalf("buildBody: %v", err)
	}
	wire := wireParams(t, body)
	if len(wire) != 1 || wire[0] == nil {
		t.Fatalf("wire tools = %#v, want one parameters object", body["tools"])
	}

	emitted, changed := (&Protocol{}).EmitToolSchemas(defs, res)
	if !changed || len(emitted) != 1 || emitted[0].Parameters == nil {
		t.Fatalf("deriver changed=%v emitted=%#v", changed, emitted)
	}
	wireJSON, err := json.Marshal(wire[0])
	if err != nil {
		t.Fatal(err)
	}
	emittedJSON, err := json.Marshal(emitted[0].Parameters)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(wireJSON, emittedJSON) {
		t.Fatalf("builder emits %s, deriver reports %s", wireJSON, emittedJSON)
	}
}

func TestTheAnyOfRewriteShipsOneOfAndKeepsNotCombinators(t *testing.T) {
	t.Parallel()
	defs := []llm.ToolDefinition{{Name: "manager_tool", Parameters: managerShapedSchema()}}
	body, err := buildBody(llm.Request{Messages: []llm.Message{llm.User("hi")}, Tools: defs}, chatRouteAnyOfAsOneOf(), false)
	if err != nil {
		t.Fatalf("buildBody: %v", err)
	}
	params := wireParams(t, body)[0]
	if _, has := params["anyOf"]; has {
		t.Fatalf("wire schema still carries anyOf: %#v", params)
	}
	if _, has := params["oneOf"]; !has {
		t.Fatalf("wire schema has no oneOf: %#v", params)
	}
	// The endpoint accepts anyOf under not, and that anyOf is not a union of
	// alternatives: rewriting it would change which argument combinations pass.
	branches, _ := params["oneOf"].([]any)
	second, _ := branches[1].(map[string]any)
	not, _ := second["not"].(map[string]any)
	if _, has := not["anyOf"]; !has {
		t.Fatalf("anyOf under not was rewritten: %#v", not)
	}
}

func TestTheAnyOfRewriteLeavesTheCallerSchemaUntouched(t *testing.T) {
	t.Parallel()
	defs := []llm.ToolDefinition{{Name: "manager_tool", Parameters: managerShapedSchema()}}
	before, err := json.Marshal(defs)
	if err != nil {
		t.Fatal(err)
	}
	if _, changed := (&Protocol{}).EmitToolSchemas(defs, chatRouteAnyOfAsOneOf()); !changed {
		t.Fatal("fixture did not make the deriver change anything")
	}
	after, err := json.Marshal(defs)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("deriver rewrote its input: before %s, after %s", before, after)
	}
}

// A route without the capability keeps the caller's schema, anyOf included.
func TestARouteWithoutTheAnyOfRewriteReportsNoChange(t *testing.T) {
	t.Parallel()
	if _, changed := (&Protocol{}).EmitToolSchemas(
		[]llm.ToolDefinition{{Name: "manager_tool", Parameters: managerShapedSchema()}},
		chatRouteOn(false),
	); changed {
		t.Fatal("a route without the rewrite reported a change")
	}
}

// A schema that contains itself has no wire form: the builder refuses the
// request before emitting anything, so the rewrite must not price a copy no
// request carries.
func TestACyclicSchemaIsNotRewritten(t *testing.T) {
	t.Parallel()
	schema := map[string]any{"type": "object"}
	schema["anyOf"] = []any{schema}
	defs := []llm.ToolDefinition{{Name: "cyclic", Parameters: schema}}
	if _, changed := (&Protocol{}).EmitToolSchemas(defs, chatRouteAnyOfAsOneOf()); changed {
		t.Fatal("a cyclic schema was reported as rewritten")
	}
}
