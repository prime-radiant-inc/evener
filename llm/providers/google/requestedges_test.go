package google

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

func geminiBuild(t *testing.T, req llm.Request, res registry.Resolved) map[string]any {
	t.Helper()
	body, err := (&Protocol{}).BuildBody(req, res)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestBuildBodyToolChoiceNoneAndUnnamed(t *testing.T) {
	t.Parallel()
	req := protoReq("")
	req.Tools = []llm.ToolDefinition{{Name: "f"}}
	req.ToolChoice = &llm.ToolChoice{Mode: "none"}
	body := geminiBuild(t, req, protoRes(nil))
	gen := body["generation_config"].(map[string]any)
	if gen["tool_choice"] != "none" {
		t.Fatalf("tool_choice none must spell generation_config.tool_choice = none, got %v", gen)
	}

	req.ToolChoice = &llm.ToolChoice{Mode: "named"}
	_, err := (&Protocol{}).BuildBody(req, protoRes(nil))
	if _, ok := errors.AsType[*llm.ConfigurationError](err); !ok {
		t.Fatalf("named tool_choice without a name must be a configuration error, got %T %v", err, err)
	}
}

func TestBuildBodyThinkingEffortWithoutVouchedLevel(t *testing.T) {
	t.Parallel()
	weird := "bizarre"
	req := protoReq("")
	req.ReasoningEffort = &weird

	ladder := protoRes(func(c *registry.Caps) {
		c.ThinkingShape = new("level")
		c.EffortValues = []string{"low"}
	})
	if _, has := geminiBuild(t, req, ladder)["generation_config"].(map[string]any)["thinking_level"]; has {
		t.Fatal("a level-shaped row whose ladder cannot vouch the effort must send no thinking_level")
	}
}

func TestSanitizeGeminiSchemaAdversarialTypeShapes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		in   map[string]any
		want map[string]any
	}{
		{"nullable pair is collapsed", map[string]any{"type": []any{"string", "null"}}, map[string]any{"type": "string", "nullable": true}},
		{"properties value that is not an object passes through", map[string]any{"properties": "not-a-map"}, map[string]any{"properties": "not-a-map"}},
		{"enum that is not a list passes through", map[string]any{"type": []any{"string", "null"}, "enum": "nope"}, map[string]any{"type": "string", "nullable": true, "enum": "nope"}},
		{"type list with a non-string member passes through", map[string]any{"type": []any{"string", 5}}, map[string]any{"type": []any{"string", 5}}},
		{"one-element type list passes through", map[string]any{"type": []any{"string"}}, map[string]any{"type": []any{"string"}}},
		{"three-element type list passes through", map[string]any{"type": []any{"string", "null", "x"}}, map[string]any{"type": []any{"string", "null", "x"}}},
		{"empty-string type member passes through", map[string]any{"type": []any{"", "null"}}, map[string]any{"type": []any{"", "null"}}},
		{"two non-null type members passes through", map[string]any{"type": []any{"string", "integer"}}, map[string]any{"type": []any{"string", "integer"}}},
		{"all-null type list passes through", map[string]any{"type": []any{"null", "null"}}, map[string]any{"type": []any{"null", "null"}}},
		{"explicit nullable wins over a collapsed union", map[string]any{"type": []any{"string", "null"}, "nullable": false}, map[string]any{"type": "string", "nullable": false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizeGeminiSchema(tc.in)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("sanitizeGeminiSchema(%#v) = %#v, want %#v", tc.in, got, tc.want)
			}
		})
	}
}

// Go randomizes map iteration order, so every call must agree on the result.
func TestSanitizeGeminiSchemaExplicitNullableWinsOverUnion(t *testing.T) {
	t.Parallel()
	in := map[string]any{"type": []any{"string", "null"}, "nullable": false}
	want := map[string]any{"type": "string", "nullable": false}
	for i := range 200 {
		got := sanitizeGeminiSchema(in)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("iteration %d: sanitizeGeminiSchema(%#v) = %#v, want %#v", i, in, got, want)
		}
	}
}

// TestBuildBodyAssistantAndToolResultContents drives toInteractionInput through
// BuildBody with one conversation whose assistant and tool messages select
// every translation arm: assistant text, a nil image part (dropped), an image
// URL part, a nil tool call (dropped), a tool call whose arguments are literal
// JSON null (must become {}), a thought signature replay, tool results carrying
// a map / a non-string non-map payload / no call id, a tool message with a
// non-result part (dropped), and an unknown role (ignored).
func TestBuildBodyAssistantAndToolResultContents(t *testing.T) {
	t.Parallel()
	req := llm.Request{Model: "gemini-x", Messages: []llm.Message{
		{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "hi"}}},
		{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentImage, Image: nil}}},
		{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentImage, Image: &llm.ImageData{URL: "https://h/p.png"}}}},
		{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: nil}}},
		{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
			GoogleInteraction: true, GoogleInstance: "gemini-prod", GoogleModel: "gemini-x",
			ID: "c9", Name: "shot", Arguments: json.RawMessage(`null`), Type: "function", ThoughtSignature: "sig-1",
		}}}},
		{Role: llm.RoleTool, Content: []llm.ContentPart{
			{Kind: llm.ContentText, Text: "not a tool result"},
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "c9", Content: map[string]any{"ok": true}}},
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "  ", Content: 42}},
		}},
		{Role: llm.Role("bogus"), Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "ignored"}}},
	}}
	steps := geminiBuild(t, req, protoRes(nil))["input"].([]any)
	// First model_output merges adjacent GoogleStep=0 text and image; then function_call, then 2 function_result steps.
	if len(steps) != 4 {
		t.Fatalf("steps = %#v, want 4 entries (model_output, function_call, 2 function_results)", steps)
	}
	mo := steps[0].(map[string]any)
	moContent := mo["content"].([]any)
	if mo["type"] != "model_output" || len(moContent) != 2 {
		t.Fatalf("model_output = %#v", mo)
	}
	if moContent[0].(map[string]any)["text"] != "hi" {
		t.Fatalf("assistant text = %#v", moContent[0])
	}
	img := moContent[1].(map[string]any)
	if img["type"] != "image" || img["uri"] != "https://h/p.png" || img["mime_type"] != "image/png" {
		t.Fatalf("assistant image = %#v", img)
	}
	fc := steps[1].(map[string]any)
	if fc["type"] != "function_call" || fc["name"] != "shot" || string(fc["arguments"].(json.RawMessage)) != "{}" || fc["signature"] != "sig-1" {
		t.Fatalf("function_call = %#v", fc)
	}
	fr0 := steps[2].(map[string]any)
	if fr0["type"] != "function_result" || fr0["name"] != "shot" || fr0["result"] != `{"ok":true}` {
		t.Fatalf("map tool-result content must serialize to JSON string: %#v", fr0)
	}
	fr1 := steps[3].(map[string]any)
	if fr1["type"] != "function_result" || fr1["result"] != "42" {
		t.Fatalf("non-string tool-result content = %#v", fr1)
	}
}

func TestBuildBodyAssistantDocumentAndAudioRejected(t *testing.T) {
	t.Parallel()
	for name, part := range map[string]llm.ContentPart{
		"document": {Kind: llm.ContentDocument, Document: &llm.DocumentData{Data: []byte("%PDF-1.4")}},
		"audio":    {Kind: llm.ContentAudio, Audio: &llm.AudioData{Data: []byte{1}}},
	} {
		t.Run(name, func(t *testing.T) {
			req := llm.Request{Model: "gemini-x", Messages: []llm.Message{
				{Role: llm.RoleAssistant, Content: []llm.ContentPart{part}},
			}}
			_, err := (&Protocol{}).BuildBody(req, protoRes(nil))
			if _, ok := errors.AsType[*llm.ConfigurationError](err); !ok {
				t.Fatalf("assistant %s content must be a configuration error, got %T %v", name, err, err)
			}
		})
	}
}

func TestBuildBodyImageParts(t *testing.T) {
	t.Parallel()
	png := testPNG(t)
	dir := t.TempDir()
	// Opaque bytes: the mime_type on the wire can only come from the path
	// or the part's claim, never from the bytes.
	opaque := []byte("opaque image bytes")
	localPNG := filepath.Join(dir, "shot.png")
	if err := os.WriteFile(localPNG, opaque, 0o600); err != nil {
		t.Fatal(err)
	}
	localNoExt := filepath.Join(dir, "shot")
	if err := os.WriteFile(localNoExt, png, 0o600); err != nil {
		t.Fatal(err)
	}

	buildItem := func(t *testing.T, img *llm.ImageData) map[string]any {
		t.Helper()
		req := llm.Request{Model: "gemini-x", Messages: []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentPart{{Kind: llm.ContentImage, Image: img}}},
		}}
		steps := geminiBuild(t, req, protoRes(nil))["input"].([]any)
		return steps[0].(map[string]any)["content"].([]any)[0].(map[string]any)
	}

	inline := buildItem(t, &llm.ImageData{Data: png})
	if inline["mime_type"] != "image/png" || inline["data"] != base64.StdEncoding.EncodeToString(png) {
		t.Fatalf("inline data with no media type: %#v", inline)
	}

	remote := buildItem(t, &llm.ImageData{URL: "https://h/p.png"})
	if remote["uri"] != "https://h/p.png" {
		t.Fatalf("remote image must become uri item: %#v", remote)
	}

	// Empty image part yields no input steps -> ConfigurationError.
	emptyReq := llm.Request{Model: "gemini-x", Messages: []llm.Message{
		{Role: llm.RoleUser, Content: []llm.ContentPart{{Kind: llm.ContentImage, Image: &llm.ImageData{}}}},
	}}
	if _, err := (&Protocol{}).BuildBody(emptyReq, protoRes(nil)); !isConfigurationError(err) {
		t.Fatalf("empty-steps request err = %T %v, want *llm.ConfigurationError", err, err)
	}

	local := buildItem(t, &llm.ImageData{URL: localPNG})
	if local["mime_type"] != "image/png" || local["data"] != base64.StdEncoding.EncodeToString(opaque) {
		t.Fatalf("local read infers the media type from the path: %#v", local)
	}

	claimed := buildItem(t, &llm.ImageData{URL: localPNG, MediaType: "image/jpeg"})
	if claimed["mime_type"] != "image/jpeg" || claimed["data"] != base64.StdEncoding.EncodeToString(opaque) {
		t.Fatalf("a claimed media type must win over the path: %#v", claimed)
	}

	noExt := buildItem(t, &llm.ImageData{URL: localNoExt})
	if noExt["mime_type"] != "image/png" || noExt["data"] != base64.StdEncoding.EncodeToString(png) {
		t.Fatalf("no-ext default mime_type: %#v", noExt)
	}

	req := llm.Request{Model: "gemini-x", Messages: []llm.Message{
		{Role: llm.RoleUser, Content: []llm.ContentPart{{Kind: llm.ContentImage, Image: &llm.ImageData{URL: filepath.Join(dir, "gone.png")}}}},
	}}
	_, err := (&Protocol{}).BuildBody(req, protoRes(nil))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing local image must fail with ErrNotExist, got %T %v", err, err)
	}

	assistantReq := llm.Request{Model: "gemini-x", Messages: []llm.Message{
		{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentImage, Image: &llm.ImageData{URL: filepath.Join(dir, "gone.png")}}}},
	}}
	_, err = (&Protocol{}).BuildBody(assistantReq, protoRes(nil))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing assistant local image must fail with ErrNotExist, got %T %v", err, err)
	}
}

func TestSanitizeGeminiSchemaReconcilesRequiredProperties(t *testing.T) {
	t.Parallel()

	t.Run("combinators inherit enclosing properties and preserve not", func(t *testing.T) {
		t.Parallel()
		in := map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"target": map[string]any{"type": []any{"string", "null"}, "description": "id"},
				"hub": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"properties":           map[string]any{"ref": map[string]any{"type": "string"}},
					"required":             []string{"ref"},
				},
			},
			"anyOf": []any{
				map[string]any{
					"type":                 "object",
					"required":             []string{"hub"},
					"properties":           map[string]any{"hub": map[string]any{"type": "object", "description": "narrowed"}},
					"additionalProperties": false,
				},
				map[string]any{
					"type":     "object",
					"required": []any{"target"},
					"not":      map[string]any{"type": "object", "required": []string{"hub"}},
				},
			},
			"oneOf": []any{
				map[string]any{"type": "object", "required": []string{"target"}},
			},
			"allOf": []any{
				map[string]any{"type": "object", "required": []any{"hub"}},
			},
		}

		got := sanitizeGeminiSchema(in).(map[string]any)
		// Branch 0 keeps its own narrowed hub property.
		anyOf := got["anyOf"].([]any)
		b0 := anyOf[0].(map[string]any)
		if b0["properties"].(map[string]any)["hub"].(map[string]any)["description"] != "narrowed" {
			t.Fatalf("branch 0 overwrote own hub property: %#v", b0)
		}
		// Branch 1 inherits sanitized target property and leaves not untouched.
		b1 := anyOf[1].(map[string]any)
		b1Props, ok := b1["properties"].(map[string]any)
		if !ok {
			t.Fatalf("anyOf[1] missing inherited properties: %#v", b1)
		}
		wantTarget := map[string]any{"type": "string", "nullable": true, "description": "id"}
		if !reflect.DeepEqual(b1Props["target"], wantTarget) {
			t.Fatalf("anyOf[1].properties.target = %#v, want %#v", b1Props["target"], wantTarget)
		}
		// Cloned property map must not alias parent's property map.
		b1Props["target"].(map[string]any)["description"] = "mutated"
		if got["properties"].(map[string]any)["target"].(map[string]any)["description"] != "id" {
			t.Fatal("inherited branch property aliases parent property map")
		}
		wantNot := map[string]any{"type": "object", "required": []string{"hub"}}
		if !reflect.DeepEqual(b1["not"], wantNot) {
			t.Fatalf("anyOf[1].not = %#v, want %#v", b1["not"], wantNot)
		}
		// oneOf and allOf inherit enclosing properties too.
		oneOf0 := got["oneOf"].([]any)[0].(map[string]any)
		if !reflect.DeepEqual(oneOf0["properties"].(map[string]any)["target"], wantTarget) {
			t.Fatalf("oneOf[0] missing inherited target: %#v", oneOf0)
		}
		allOf0 := got["allOf"].([]any)[0].(map[string]any)
		wantHub := map[string]any{
			"type":       "object",
			"properties": map[string]any{"ref": map[string]any{"type": "string"}},
			"required":   []string{"ref"},
		}
		if !reflect.DeepEqual(allOf0["properties"].(map[string]any)["hub"], wantHub) {
			t.Fatalf("allOf[0] missing inherited hub: %#v", allOf0)
		}
	})

	t.Run("nested combinators shadow parent properties and never leak into child values", func(t *testing.T) {
		t.Parallel()
		in := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"a": map[string]any{"type": "string", "description": "parent-a"},
				"b": map[string]any{"type": "string", "description": "parent-b"},
				"child": map[string]any{
					"type":       "object",
					"properties": map[string]any{"x": map[string]any{"type": "integer"}},
					"required":   []string{"x", "a"}, // "a" belongs to parent, not child
				},
				"list": map[string]any{
					"type": "array",
					"items": map[string]any{
						"type":       "object",
						"properties": map[string]any{"y": map[string]any{"type": "boolean"}},
						"required":   []any{"y", "b"}, // "b" belongs to parent, not item
					},
				},
			},
			"anyOf": []any{
				map[string]any{
					"type": "object",
					"properties": map[string]any{
						"a": map[string]any{"type": "string", "description": "branch-a"},
					},
					"required": []string{"a"},
					"oneOf": []any{
						map[string]any{"type": "object", "required": []string{"a", "b"}},
					},
				},
			},
		}

		got := sanitizeGeminiSchema(in).(map[string]any)
		inner := got["anyOf"].([]any)[0].(map[string]any)["oneOf"].([]any)[0].(map[string]any)
		innerProps, ok := inner["properties"].(map[string]any)
		if !ok {
			t.Fatalf("nested oneOf[0] missing inherited properties: %#v", inner)
		}
		if innerProps["a"].(map[string]any)["description"] != "branch-a" {
			t.Fatalf("nested combinator did not prefer branch shadow for a: %#v", innerProps["a"])
		}
		if innerProps["b"].(map[string]any)["description"] != "parent-b" {
			t.Fatalf("nested combinator did not inherit root b: %#v", innerProps["b"])
		}
		child := got["properties"].(map[string]any)["child"].(map[string]any)
		if !reflect.DeepEqual(child["required"], []string{"x"}) {
			t.Fatalf("child object leaked parent property into required: %#v", child)
		}
		if _, leaked := child["properties"].(map[string]any)["a"]; leaked {
			t.Fatalf("child object leaked parent property into properties: %#v", child)
		}
		item := got["properties"].(map[string]any)["list"].(map[string]any)["items"].(map[string]any)
		if !reflect.DeepEqual(item["required"], []any{"y"}) {
			t.Fatalf("array item leaked parent property into required: %#v", item)
		}
	})

	t.Run("undefined required fields are dropped and empty required stays empty", func(t *testing.T) {
		t.Parallel()
		allUndefined := map[string]any{
			"type":       "object",
			"properties": map[string]any{"a": map[string]any{"type": "string"}},
			"required":   []string{"ghost"},
		}
		gotAll := sanitizeGeminiSchema(allUndefined).(map[string]any)
		if _, hasReq := gotAll["required"]; hasReq {
			t.Fatalf("all-undefined required must be omitted: %#v", gotAll)
		}

		partial := map[string]any{
			"type":       "object",
			"properties": map[string]any{"a": map[string]any{"type": "string"}, "null_prop": nil},
			"required":   []any{"ghost", "null_prop", "a", 42, "a"},
		}
		gotPartial := sanitizeGeminiSchema(partial).(map[string]any)
		if !reflect.DeepEqual(gotPartial["required"], []any{"a"}) {
			t.Fatalf("partial required = %#v, want [a]", gotPartial["required"])
		}

		empty := map[string]any{
			"type":       "object",
			"properties": map[string]any{"a": map[string]any{"type": "string"}},
			"required":   []any{},
		}
		gotEmpty := sanitizeGeminiSchema(empty).(map[string]any)
		if req, ok := gotEmpty["required"].([]any); !ok || len(req) != 0 {
			t.Fatalf("originally empty required = %#v, want empty []any", gotEmpty["required"])
		}
	})

	t.Run("reconciliation is deterministic across map iteration orders", func(t *testing.T) {
		t.Parallel()
		in := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"a": map[string]any{"type": "string"},
				"b": map[string]any{"type": "integer"},
				"c": map[string]any{"type": "boolean"},
			},
			"anyOf": []any{
				map[string]any{"type": "object", "required": []string{"c", "a", "missing"}},
			},
		}
		want, err := json.Marshal(sanitizeGeminiSchema(in))
		if err != nil {
			t.Fatal(err)
		}
		for i := range 200 {
			got, err := json.Marshal(sanitizeGeminiSchema(in))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("iteration %d diverged:\ngot:  %s\nwant: %s", i, got, want)
			}
		}
	})
}
