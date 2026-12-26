package agent

import (
	"bytes"
	"encoding/json"
	"testing"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/providers/anthropic"
	"primeradiant.com/evener/llm/providers/chatcompletions"
	"primeradiant.com/evener/llm/providers/responses"
	"primeradiant.com/evener/llm/registry"
)

// Core tool schemas must never carry a oneOf combinator: schemagen generates
// arguments directly from each core tool's schema without branch splitting,
// OpenAI strict tool projection refuses to certify schemas containing oneOf
// (downgrading strict enforcement to false), and Anthropic strips root-level
// oneOf constraints from input_schema.
func TestCoreToolSchemasOmitOneOfAndProjectAcrossProviders(t *testing.T) {
	t.Parallel()
	defs := coreToolSchemaDefs(t)
	if len(defs) == 0 {
		t.Fatal("coreToolSchemaDefs returned no tools")
	}

	for _, td := range defs {
		if path, found := findSchemaKeyword(td.params, "oneOf", td.name); found {
			t.Errorf("core tool %q carries disallowed oneOf combinator at %s", td.name, path)
		}
	}
	strictSample := cloneJSONMap(t, tool.DefWriteFile().Parameters)

	r := loadOfflineRegistry(t)
	responsesRes, err := r.Resolve("openai/gpt-5.2")
	if err != nil {
		t.Fatalf("Resolve(openai/gpt-5.2): %v", err)
	}
	chatRes, err := r.Resolve("openai/gpt-4.1")
	if err != nil {
		t.Fatalf("Resolve(openai/gpt-4.1): %v", err)
	}
	anthropicRes, err := r.Resolve("anthropic/claude-opus-4-5")
	if err != nil {
		t.Fatalf("Resolve(anthropic/claude-opus-4-5): %v", err)
	}

	baseTool := llm.ToolDefinition{
		Name:        "probe_tool",
		Description: "probe",
		Parameters:  strictSample,
	}

	// Baseline: without oneOf, both OpenAI strict routes certify the tool as
	// strict:true, and Anthropic leaves its root schema untouched.
	if strict := responsesToolStrictFlag(t, baseTool, responsesRes); !strict {
		t.Fatal("baseline strict tool was not certified strict:true on OpenAI Responses")
	}
	if strict := chatCompletionsToolStrictFlag(t, baseTool, chatRes); !strict {
		t.Fatal("baseline strict tool was not certified strict:true on OpenAI Chat Completions")
	}
	if _, changed := (&anthropic.Protocol{}).EmitToolSchemas([]llm.ToolDefinition{baseTool}, anthropicRes); changed {
		t.Fatal("baseline strict tool was unexpectedly rewritten by Anthropic EmitToolSchemas")
	}

	rootOneOf := cloneJSONMap(t, strictSample)
	rootOneOf["oneOf"] = []any{
		map[string]any{"type": "object", "required": []any{"file_path"}},
		map[string]any{"type": "object", "required": []any{"content"}},
	}
	if _, found := findSchemaKeyword(rootOneOf, "oneOf", "probe_tool"); !found {
		t.Fatal("findSchemaKeyword missed root oneOf")
	}

	// Positive control: adding a required combined-enum property stays strict:true
	// across both OpenAI projections, isolating oneOf as the sole rejection cause.
	enumControl := cloneJSONMap(t, strictSample)
	enumControl["properties"].(map[string]any)["mode"] = map[string]any{
		"type": "string",
		"enum": []any{"fast", "full"},
	}
	enumControl["required"] = []any{"file_path", "content", "mode"}
	controlTool := llm.ToolDefinition{Name: "probe_tool", Description: "probe", Parameters: enumControl}
	if !responsesToolStrictFlag(t, controlTool, responsesRes) || !chatCompletionsToolStrictFlag(t, controlTool, chatRes) {
		t.Fatal("combined-enum control tool was not certified strict:true")
	}

	nestedOneOf := cloneJSONMap(t, enumControl)
	nestedOneOf["properties"].(map[string]any)["mode"] = map[string]any{
		"oneOf": []any{
			map[string]any{"type": "string", "enum": []any{"fast"}},
			map[string]any{"type": "string", "enum": []any{"full"}},
		},
	}
	if _, found := findSchemaKeyword(nestedOneOf, "oneOf", "probe_tool"); !found {
		t.Fatal("findSchemaKeyword missed nested property oneOf")
	}

	for name, mutated := range map[string]map[string]any{
		"root_oneOf":   rootOneOf,
		"nested_oneOf": nestedOneOf,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			candidate := llm.ToolDefinition{
				Name:        "probe_tool",
				Description: "probe",
				Parameters:  mutated,
			}
			if strict := responsesToolStrictFlag(t, candidate, responsesRes); strict {
				t.Fatalf("%s was certified strict:true on OpenAI Responses; strict projection must reject oneOf", name)
			}
			if strict := chatCompletionsToolStrictFlag(t, candidate, chatRes); strict {
				t.Fatalf("%s was certified strict:true on OpenAI Chat Completions; strict projection must reject oneOf", name)
			}
		})
	}

	// Anthropic specifically rejects root-level oneOf on input_schema, so its
	// projection strips the root combinator instead of passing the schema untouched.
	emitted, changed := (&anthropic.Protocol{}).EmitToolSchemas([]llm.ToolDefinition{{
		Name:        "probe_tool",
		Description: "probe",
		Parameters:  rootOneOf,
	}}, anthropicRes)
	if !changed || len(emitted) != 1 {
		t.Fatalf("Anthropic EmitToolSchemas(root_oneOf) = (len=%d, changed=%v), want (1, true)", len(emitted), changed)
	}
	if _, stillHasOneOf := emitted[0].Parameters["oneOf"]; stillHasOneOf {
		t.Fatal("Anthropic EmitToolSchemas retained root oneOf")
	}
}

func findSchemaKeyword(node any, want, path string) (string, bool) {
	switch x := node.(type) {
	case map[string]any:
		if _, ok := x[want]; ok {
			return path + "." + want, true
		}
		for _, mapKey := range []string{"properties", "$defs", "patternProperties"} {
			if children, ok := x[mapKey].(map[string]any); ok {
				for k, child := range children {
					if hit, found := findSchemaKeyword(child, want, path+"."+mapKey+"."+k); found {
						return hit, true
					}
				}
			}
		}
		for _, singleKey := range []string{"items", "additionalProperties", "not"} {
			if child, ok := x[singleKey]; ok {
				if hit, found := findSchemaKeyword(child, want, path+"."+singleKey); found {
					return hit, true
				}
			}
		}
		for _, listKey := range []string{"anyOf", "oneOf", "allOf", "prefixItems"} {
			if list, ok := x[listKey]; ok {
				if hit, found := findSchemaKeyword(list, want, path+"."+listKey); found {
					return hit, true
				}
			}
		}
	case []any:
		for i, item := range x {
			if hit, found := findSchemaKeyword(item, want, path); found {
				_ = i
				return hit, true
			}
		}
	case []map[string]any:
		for _, item := range x {
			if hit, found := findSchemaKeyword(item, want, path); found {
				return hit, true
			}
		}
	}
	return "", false
}

func cloneJSONMap(t *testing.T, in map[string]any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal schema: %v", err)
	}
	var out map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		t.Fatalf("unmarshal schema: %v", err)
	}
	return out
}

func responsesToolStrictFlag(t *testing.T, td llm.ToolDefinition, res registry.Resolved) bool {
	t.Helper()
	req := llm.ShapeRequest(llm.Request{
		Model:    res.ModelID,
		Tools:    []llm.ToolDefinition{td},
		Messages: []llm.Message{llm.User("probe")},
	}, res)
	body, err := (&responses.Protocol{}).BuildBody(req, res)
	if err != nil {
		t.Fatalf("responses BuildBody: %v", err)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal responses body: %v", err)
	}
	var wire struct {
		Tools []struct {
			Name   string `json:"name"`
			Strict *bool  `json:"strict"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatalf("decode responses body: %v", err)
	}
	for _, tool := range wire.Tools {
		if tool.Name == td.Name {
			return tool.Strict != nil && *tool.Strict
		}
	}
	t.Fatalf("tool %q missing from responses wire tools", td.Name)
	return false
}

func chatCompletionsToolStrictFlag(t *testing.T, td llm.ToolDefinition, res registry.Resolved) bool {
	t.Helper()
	req := llm.ShapeRequest(llm.Request{
		Model:    res.WireID,
		Tools:    []llm.ToolDefinition{td},
		Messages: []llm.Message{llm.User("probe")},
	}, res)
	body, err := (&chatcompletions.Protocol{}).BuildBody(req, res)
	if err != nil {
		t.Fatalf("chatcompletions BuildBody: %v", err)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal chatcompletions body: %v", err)
	}
	var wire struct {
		Tools []struct {
			Function struct {
				Name   string `json:"name"`
				Strict *bool  `json:"strict"`
			} `json:"function"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatalf("decode chatcompletions body: %v", err)
	}
	for _, tool := range wire.Tools {
		if tool.Function.Name == td.Name {
			return tool.Function.Strict != nil && *tool.Function.Strict
		}
	}
	t.Fatalf("tool %q missing from chatcompletions wire tools", td.Name)
	return false
}
