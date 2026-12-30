package chatcompletions

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/providers/internal/openaichat"
	"primeradiant.com/evener/llm/registry"
)

// resolved builds a Resolved record for the openai-chat protocol with the
// baseline Fields table and the given cap overrides.
func resolved(mutate func(c *registry.Caps)) registry.Resolved {
	caps := registry.Caps{Fields: registry.Baseline(registry.ProtocolOpenAIChat)}
	if mutate != nil {
		mutate(&caps)
	}
	return registry.Resolved{Instance: "work", Protocol: registry.ProtocolOpenAIChat, ModelID: "m", WireID: "m-wire", Transport: registry.Transport{Endpoint: "/chat/completions"}, Caps: caps}
}

func userReq(text string) llm.Request {
	return llm.Request{Model: "m", Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: text}}}}}
}

func build(t *testing.T, req llm.Request, res registry.Resolved) map[string]any {
	t.Helper()
	body, err := (&Protocol{}).BuildBody(llm.ShapeRequest(req, res), res)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func jsonOf(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestBuildBody_ThinkingFormats(t *testing.T) {
	t.Parallel()
	high := "high"
	type tc struct {
		format   string
		explicit bool // effort "high" set on the request
		alwaysOn bool
		want     map[string]any // reasoning-related keys only
	}
	cases := []tc{
		{"", true, false, map[string]any{"reasoning_effort": "high"}},
		{"openai", false, true, map[string]any{"reasoning_effort": "medium"}},
		{"openai", false, false, map[string]any{}},
		{"openrouter", true, false, map[string]any{"reasoning": map[string]any{"effort": "high"}}},
		{"openrouter", false, true, map[string]any{"reasoning": map[string]any{"enabled": true}}},
		{"zai", true, false, map[string]any{"thinking": map[string]any{"type": "enabled", "clear_thinking": false}, "reasoning_effort": "high"}},
		{"zai", false, true, map[string]any{"thinking": map[string]any{"type": "enabled", "clear_thinking": false}}},
		{"deepseek", true, false, map[string]any{"thinking": map[string]any{"type": "enabled"}, "reasoning_effort": "high"}},
		{"together", false, true, map[string]any{"reasoning": map[string]any{"enabled": true}}},
		{"qwen", true, false, map[string]any{"enable_thinking": true}},
		{"qwen-chat-template", false, true, map[string]any{"chat_template_kwargs": map[string]any{"enable_thinking": true, "preserve_thinking": true}}},
		{"chat-template", true, false, map[string]any{"chat_template_kwargs": map[string]any{"thinking": true}}},
		{"string-thinking", true, false, map[string]any{"thinking": "high"}},
		{"string-thinking", false, true, map[string]any{"thinking": "medium"}},
	}
	keys := []string{"reasoning_effort", "reasoning", "thinking", "enable_thinking", "chat_template_kwargs"}
	for _, c := range cases {
		t.Run(c.format+"/explicit="+jsonOf(t, c.explicit)+"/alwaysOn="+jsonOf(t, c.alwaysOn), func(t *testing.T) {
			res := resolved(func(caps *registry.Caps) {
				caps.Reasoning = new(true)
				caps.ReasoningControls = []string{"effort"}
				caps.EffortValues = []string{"low", "medium", "high"}
				if c.format != "" {
					caps.ThinkingFormat = new(c.format)
				}
				if c.alwaysOn {
					caps.ThinkingAlwaysOn = new(true)
				}
				if c.format == "chat-template" {
					caps.ChatTemplateKwargs = map[string]any{"thinking": true}
				}
			})
			req := userReq("hi")
			if c.explicit {
				req.ReasoningEffort = &high
			}
			body := build(t, req, res)
			got := map[string]any{}
			for _, k := range keys {
				if v, ok := body[k]; ok {
					got[k] = v
				}
			}
			if jsonOf(t, got) != jsonOf(t, c.want) {
				t.Fatalf("got %s want %s", jsonOf(t, got), jsonOf(t, c.want))
			}
		})
	}
}

func TestBuildBody_ReasoningGates(t *testing.T) {
	t.Parallel()
	high, none := "high", "none"
	off := resolved(func(c *registry.Caps) { c.Reasoning = new(false); c.ThinkingFormat = new("zai") })
	req := userReq("hi")
	req.ReasoningEffort = &high
	// ProviderOptions is scoped to this one build via offReq: req itself must
	// stay free of a "reasoning" provider option below, or its mere presence
	// would flip useReasoningDetails on for every later reasoning-on subtest
	// (buildBody: `if _, ok := options["reasoning"]; ok && !reasoningOff`),
	// skipping applyThinkingFormat for reasons unrelated to what they test.
	offReq := req
	offReq.ProviderOptions = map[string]any{registry.ProtocolOpenAIChat: map[string]any{"reasoning": map[string]any{"effort": "high"}, "top_k": 3}}
	body := build(t, offReq, off)
	for _, k := range []string{"reasoning_effort", "reasoning", "thinking"} {
		if _, has := body[k]; has {
			t.Fatalf("Reasoning=false must strip %s: %v", k, body)
		}
	}
	if body["top_k"] != 3 {
		t.Fatal("non-reasoning provider options survive")
	}

	toggleOnly := resolved(func(c *registry.Caps) {
		c.Reasoning = new(true)
		c.ReasoningControls = []string{"toggle"}
		c.ThinkingFormat = new("deepseek")
	})
	body = build(t, req, toggleOnly)
	if _, has := body["reasoning_effort"]; has || body["thinking"] == nil {
		t.Fatalf("toggle-only rows enable without an effort: %v", body)
	}

	req.ReasoningEffort = &none
	body = build(t, req, resolved(func(c *registry.Caps) {
		c.Reasoning = new(true)
		c.ReasoningControls = []string{"effort"}
		c.ThinkingAlwaysOn = new(true)
	}))
	if _, has := body["reasoning_effort"]; has {
		t.Fatalf("none sends nothing: %v", body)
	}

	// A row with no verdict and no controls has no ladder either, so it
	// vouches for no level: the effort is dropped rather than forced.
	unknown := resolved(nil)
	req.ReasoningEffort = &high
	if body := build(t, req, unknown); body["reasoning_effort"] != nil {
		t.Fatalf("a row with no ladder must not get an effort name: %v", body)
	}
}

func TestBuildBody_CapsShapeStructure(t *testing.T) {
	t.Parallel()
	// Every property is required: a tool that leaves one optional has no legal
	// strict projection and is sent non-strict instead.
	schema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           map[string]any{"a": map[string]any{"type": "string"}},
		"required":             []string{"a"},
	}
	req := userReq("hi")
	req.Tools = []llm.ToolDefinition{{Name: "f", Description: "d", Parameters: schema}}
	req.ToolChoice = &llm.ToolChoice{Mode: "required"}
	req.ResponseFormat = &llm.ResponseFormat{Type: "json_schema", JSONSchema: schema}
	req.MaxTokens = new(50)
	req.Metadata = map[string]string{"k": "v"}
	req.SessionID = "sess"
	req.PromptCacheRetention = "24h"

	base := build(t, req, resolved(nil))
	fn := base["tools"].([]map[string]any)[0]["function"].(map[string]any)
	if _, has := fn["strict"]; has || base["tool_choice"] != "required" || base["max_tokens"] != 50 {
		t.Fatalf("baseline: %s", jsonOf(t, base))
	}
	if base["response_format"].(map[string]any)["type"] != "json_schema" || base["store"] != nil || base["prompt_cache_key"] != nil {
		t.Fatalf("baseline: %s", jsonOf(t, base))
	}
	if base["metadata"] == nil {
		t.Fatalf("prunable paths are emitted for the prune to decide: %s", jsonOf(t, base))
	}
	if base["prompt_cache_retention"] != nil {
		t.Fatalf("baseline caps gate prompt_cache_retention in ShapeRequest, before the builder ever sees it: %s", jsonOf(t, base))
	}
	if base["model"] != "m-wire" {
		t.Fatalf("model must be the wire id: %v", base["model"])
	}

	shaped := build(t, req, resolved(func(c *registry.Caps) {
		c.StrictTools = new(true)
		c.StructuredOutput = new(false)
		c.ToolChoiceForcing = new(false)
		c.MaxTokensField = new("max_completion_tokens")
		c.ToolStream = new(true)
		c.Fields["store"] = true
		c.Fields["prompt_cache_key"] = true
		c.Fields["prompt_cache_retention"] = true
	}))
	fn = shaped["tools"].([]map[string]any)[0]["function"].(map[string]any)
	if fn["strict"] != true || fn["parameters"].(map[string]any)["additionalProperties"] != false {
		t.Fatalf("strict tools: %s", jsonOf(t, shaped))
	}
	if shaped["tool_choice"] != "auto" || shaped["response_format"].(map[string]any)["type"] != "json_object" || shaped["max_completion_tokens"] != 50 || shaped["max_tokens"] != nil || shaped["tool_stream"] != true {
		t.Fatalf("shaped: %s", jsonOf(t, shaped))
	}
	if shaped["store"] != false || shaped["prompt_cache_key"] != "evener-session-sess" || shaped["prompt_cache_retention"] != "24h" {
		t.Fatalf("store/prompt cache: %s", jsonOf(t, shaped))
	}
	named := req
	named.ToolChoice = &llm.ToolChoice{Mode: "named", Name: "f"}
	if b := build(t, named, resolved(func(c *registry.Caps) { c.ToolChoiceForcing = new(false) })); b["tool_choice"] != "auto" {
		t.Fatalf("named choice must downgrade: %v", b["tool_choice"])
	}

	streaming, err := buildBody(llm.ShapeRequest(req, resolved(nil)), resolved(nil), true)
	if err != nil || streaming["stream"] != true || !reflect.DeepEqual(streaming["stream_options"], map[string]any{"include_usage": true}) {
		t.Fatalf("stream: %v %s", err, jsonOf(t, streaming))
	}

	inPath := resolved(nil)
	inPath.Transport.Endpoint = "/models/{model}/chat"
	if b := build(t, req, inPath); b["model"] != nil {
		t.Fatal("a {model} endpoint sends no model in the body")
	}
}

func TestBuildBody_ProviderOptionMaxTokensRespectsCapsAndFieldSelection(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		wire   int
		want   int
		mutate func(*registry.Caps)
		field  string
	}{
		{name: "default field capped by MaxOutputTokens", wire: 1000, want: 50, field: "max_tokens"},
		{name: "default field keeps lower positive wire value", wire: 25, want: 25, field: "max_tokens"},
		{name: "alternate field capped by MaxOutputTokens", wire: 1000, want: 50, field: "max_completion_tokens", mutate: func(c *registry.Caps) { c.MaxTokensField = new("max_completion_tokens") }},
		{name: "alternate field keeps lower positive wire value", wire: 25, want: 25, field: "max_completion_tokens", mutate: func(c *registry.Caps) { c.MaxTokensField = new("max_completion_tokens") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := userReq("hi")
			req.MaxTokens = new(100)
			req.ProviderOptions = map[string]any{registry.ProtocolOpenAIChat: map[string]any{tc.field: tc.wire}}
			body := build(t, req, resolved(func(c *registry.Caps) {
				c.MaxOutputTokens = new(50)
				if tc.mutate != nil {
					tc.mutate(c)
				}
			}))
			if got := body[tc.field]; got != tc.want {
				t.Fatalf("%s = %v, want %d", tc.field, got, tc.want)
			}
		})
	}
}

func TestBuildBody_ProviderOptionMaxTokensCanonicalizesCrossFieldOverlay(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		selected      string
		alternate     string
		providerValue any
		want          int
	}{
		{name: "max_tokens row removes max_completion_tokens overlay", selected: "max_tokens", alternate: "max_completion_tokens", providerValue: 100, want: 30},
		{name: "max_completion_tokens row removes max_tokens overlay", selected: "max_completion_tokens", alternate: "max_tokens", providerValue: 100, want: 30},
		{name: "max_tokens row keeps lower alternate value", selected: "max_tokens", alternate: "max_completion_tokens", providerValue: 10, want: 10},
		{name: "max_completion_tokens row keeps lower alternate value", selected: "max_completion_tokens", alternate: "max_tokens", providerValue: 10, want: 10},
		{name: "non-positive alternate value adds no constraint", selected: "max_tokens", alternate: "max_completion_tokens", providerValue: 0, want: 30},
		{name: "unknown alternate value adds no constraint", selected: "max_completion_tokens", alternate: "max_tokens", providerValue: "unknown", want: 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := resolved(func(c *registry.Caps) {
				c.MaxTokensField = new(tc.selected)
				c.MaxOutputTokens = new(30)
			})
			req := userReq("hi")
			req.MaxTokens = new(40)
			req.ProviderOptions = map[string]any{registry.ProtocolOpenAIChat: map[string]any{tc.alternate: tc.providerValue}}

			body := build(t, req, res)
			if got := body[tc.selected]; got != tc.want {
				t.Fatalf("%s = %v, want %d: %s", tc.selected, got, tc.want, jsonOf(t, body))
			}
			if _, ok := body[tc.alternate]; ok {
				t.Fatalf("alternate %s must be absent: %s", tc.alternate, jsonOf(t, body))
			}
		})
	}
}

func TestBuildBody_AnthropicCacheControl(t *testing.T) {
	t.Parallel()
	req := llm.Request{Model: "m", Messages: []llm.Message{
		{Role: llm.RoleSystem, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "sys"}}},
		{Role: llm.RoleUser, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "hi"}}},
	}, Tools: []llm.ToolDefinition{{Name: "f"}}}
	body := build(t, req, resolved(func(c *registry.Caps) { c.CacheControl = new("anthropic"); c.CacheTTL = new("1h") }))
	msgs := body["messages"].([]map[string]any)
	sys := msgs[0]["content"].([]map[string]any)[0]["cache_control"].(map[string]any)
	if sys["type"] != "ephemeral" || sys["ttl"] != "1h" {
		t.Fatalf("system marker: %s", jsonOf(t, body))
	}
	if tool := body["tools"].([]map[string]any)[0]; tool["cache_control"] == nil {
		t.Fatalf("last tool marker missing: %s", jsonOf(t, body))
	}
	plain := build(t, req, resolved(func(c *registry.Caps) { c.CacheControl = new("anthropic") }))
	if m := plain["messages"].([]map[string]any)[0]["content"].([]map[string]any)[0]["cache_control"].(map[string]any); m["ttl"] != nil {
		t.Fatal("no ttl without CacheTTL")
	}
}

// TestBuildBody_ReasoningDetailsRowKeepsTheDialectControl covers the review
// finding on ReasoningField's double duty: a row that declares
// ReasoningField = "reasoning_details" for the assistant-replay shape must
// still get its dialect's enable control written by applyThinkingFormat —
// useReasoningDetails alone must not silently suppress it. Only an actual
// ProviderOptions "reasoning" object (optionCarriesReasoning) means
// applyThinkingFormat is redundant, because that object itself reaches the
// wire through the passthrough loop.
func TestBuildBody_ReasoningDetailsRowKeepsTheDialectControl(t *testing.T) {
	t.Parallel()
	res := resolved(func(c *registry.Caps) {
		c.Reasoning = new(true)
		c.ReasoningControls = []string{"toggle"}
		c.ThinkingFormat = new("openrouter")
		c.ThinkingAlwaysOn = new(true)
		c.ReasoningField = new("reasoning_details")
	})
	req := llm.Request{Model: "m", Messages: []llm.Message{
		llm.User("q"),
		assistantTurn("prior thought", "", "prior answer"),
		llm.User("q2"),
	}}

	body := build(t, req, res)
	if reasoning, ok := body["reasoning"].(map[string]any); !ok || reasoning["enabled"] != true {
		t.Fatalf("row declaring reasoning_details must still get its dialect control: %v", body["reasoning"])
	}
	msgs := body["messages"].([]map[string]any)
	if _, ok := msgs[1]["reasoning_details"]; !ok {
		t.Fatalf("assistant turn must replay through reasoning_details: %v", msgs[1])
	}

	// A request-level "reasoning" provider option is the other trigger for
	// useReasoningDetails, but it means the OPTION's object is what reaches
	// the wire — applyThinkingFormat must be skipped rather than writing a
	// second, conflicting control (the behavior the old
	// TestBuildBody_ReasoningGates guarded before it was rewritten).
	req.ProviderOptions = map[string]any{registry.ProtocolOpenAIChat: map[string]any{"reasoning": map[string]any{"effort": "high"}}}
	body = build(t, req, res)
	if got := body["reasoning"]; !reflect.DeepEqual(got, map[string]any{"effort": "high"}) {
		t.Fatalf("provider option's reasoning object must reach the wire unchanged: %v", got)
	}
}

// TestUnsupportedToolChoiceCarriesTheInstance pins the spec §7.5 rule that
// every error stamp is res.Instance, not the protocol id.
func TestUnsupportedToolChoiceCarriesTheInstance(t *testing.T) {
	t.Parallel()
	res := resolved(nil)
	req := userReq("hi")
	req.Tools = []llm.ToolDefinition{{Name: "f"}}
	req.ToolChoice = &llm.ToolChoice{Mode: "sometimes"}
	_, err := (&Protocol{}).BuildBody(llm.ShapeRequest(req, res), res)
	le, ok := errors.AsType[llm.Error](err)
	if !ok || le.Provider() != res.Instance {
		t.Fatalf("err = %v provider = %v, want %q", err, ok, res.Instance)
	}
}

func TestBuildBody_ResponseFormatNegotiateStrictAndFallback(t *testing.T) {
	t.Parallel()

	t.Run("strict expressible schema emits strict true with StrictifyJSONSchema copy", func(t *testing.T) {
		t.Parallel()
		schema := map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"zeta":  map[string]any{"const": "fixed"},
				"alpha": map[string]any{"type": "string"},
			},
			"required": []any{"zeta", "alpha"},
		}
		req := userReq("hi")
		req.ResponseFormat = &llm.ResponseFormat{
			Type:            "json_schema",
			JSONSchema:      schema,
			NegotiateStrict: true,
		}
		body := build(t, req, resolved(nil))
		rf := body["response_format"].(map[string]any)
		if rf["type"] != "json_schema" {
			t.Fatalf("response_format.type = %#v, want json_schema", rf["type"])
		}
		inner := rf["json_schema"].(map[string]any)
		if inner["strict"] != true {
			t.Fatalf("json_schema.strict = %#v, want true", inner["strict"])
		}
		wireSchema := inner["schema"].(map[string]any)
		if wireSchema["additionalProperties"] != false {
			t.Fatalf("additionalProperties = %#v, want false", wireSchema["additionalProperties"])
		}
		if !reflect.DeepEqual(wireSchema["required"], []string{"alpha", "zeta"}) {
			t.Fatalf("required = %#v, want sorted [alpha zeta]", wireSchema["required"])
		}
		wireProps := wireSchema["properties"].(map[string]any)
		if wireProps["zeta"].(map[string]any)["type"] != "string" {
			t.Fatalf("StrictifyJSONSchema must supply derived type on copy: %#v", wireProps["zeta"])
		}
		origProps := schema["properties"].(map[string]any)
		if _, mutated := origProps["zeta"].(map[string]any)["type"]; mutated {
			t.Fatalf("NegotiateStrict mutated caller schema in place: %#v", schema)
		}
	})

	t.Run("optional property not in required emits strict false with original schema", func(t *testing.T) {
		t.Parallel()
		schema := map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"required_field": map[string]any{"type": "string"},
				"optional_field": map[string]any{"type": "integer"},
			},
			"required": []string{"required_field"},
		}
		req := userReq("hi")
		req.ResponseFormat = &llm.ResponseFormat{
			Type:            "json_schema",
			JSONSchema:      schema,
			Strict:          true,
			NegotiateStrict: true,
		}
		body := build(t, req, resolved(nil))
		inner := body["response_format"].(map[string]any)["json_schema"].(map[string]any)
		if inner["strict"] != false {
			t.Fatalf("json_schema.strict = %#v, want false", inner["strict"])
		}
		if !reflect.DeepEqual(inner["schema"], schema) {
			t.Fatalf("non-strict fallback must preserve original schema: got %#v, want %#v", inner["schema"], schema)
		}
	})

	t.Run("structured false object root downgrades to json_object and injects system schema instruction", func(t *testing.T) {
		t.Parallel()
		schema := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"sentinel_field_c2": map[string]any{"type": "string"},
			},
			"required": []string{"sentinel_field_c2"},
		}

		// Existing system message is preserved and augmented.
		withSys := llm.Request{
			Model: "m",
			Messages: []llm.Message{
				llm.System("keep prefix"),
				llm.User("hi"),
			},
			ResponseFormat: &llm.ResponseFormat{
				Type:            "json_schema",
				JSONSchema:      schema,
				NegotiateStrict: true,
			},
		}
		body := build(t, withSys, resolved(func(c *registry.Caps) { c.StructuredOutput = new(false) }))
		if rf := body["response_format"].(map[string]any); rf["type"] != "json_object" {
			t.Fatalf("response_format = %#v, want json_object", rf)
		}
		msgs := body["messages"].([]map[string]any)
		if len(msgs) != 2 || msgs[0]["role"] != "system" {
			t.Fatalf("messages = %#v, want existing system message updated in place", msgs)
		}
		sysContent, _ := msgs[0]["content"].(string)
		if !strings.HasPrefix(sysContent, "keep prefix\n\n") || !strings.Contains(sysContent, "sentinel_field_c2") {
			t.Fatalf("system content = %q, want prefix plus schema instruction", sysContent)
		}

		// Missing system message prepends one using developer role when enabled.
		noSys := userReq("hi")
		noSys.ResponseFormat = withSys.ResponseFormat
		bodyNoSys := build(t, noSys, resolved(func(c *registry.Caps) {
			c.StructuredOutput = new(false)
			c.Fields[registry.FieldDeveloperRole] = true
		}))
		msgsNoSys := bodyNoSys["messages"].([]map[string]any)
		if len(msgsNoSys) != 2 || msgsNoSys[0]["role"] != "developer" {
			t.Fatalf("messages = %#v, want prepended developer message", msgsNoSys)
		}
		devContent, _ := msgsNoSys[0]["content"].(string)
		if !strings.Contains(devContent, "sentinel_field_c2") {
			t.Fatalf("developer content = %q, want schema instruction", devContent)
		}

		// Oversized schema instruction is capped at 16 KiB and valid UTF-8.
		bigReq := userReq("hi")
		bigReq.ResponseFormat = &llm.ResponseFormat{
			Type: "json_schema",
			JSONSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"big": map[string]any{"type": "string", "description": strings.Repeat("é", 12000)},
				},
			},
			NegotiateStrict: true,
		}
		bigBody := build(t, bigReq, resolved(func(c *registry.Caps) { c.StructuredOutput = new(false) }))
		bigSys := bigBody["messages"].([]map[string]any)[0]["content"].(string)
		if len(bigSys) > 16*1024 || !utf8.ValidString(bigSys) {
			t.Fatalf("oversized schema instruction len=%d validUTF8=%v, want <= 16384 valid UTF-8", len(bigSys), utf8.ValidString(bigSys))
		}
	})

	t.Run("structured false array root returns ConfigurationError before dispatch", func(t *testing.T) {
		t.Parallel()
		req := userReq("hi")
		req.ResponseFormat = &llm.ResponseFormat{
			Type: "json_schema",
			JSONSchema: map[string]any{
				"type":  "array",
				"items": map[string]any{"type": "string"},
			},
			NegotiateStrict: true,
		}
		res := resolved(func(c *registry.Caps) { c.StructuredOutput = new(false) })
		_, err := (&Protocol{}).BuildBody(llm.ShapeRequest(req, res), res)
		cfgErr, ok := errors.AsType[*llm.ConfigurationError](err)
		if !ok {
			t.Fatalf("BuildBody err = %T (%v), want *llm.ConfigurationError", err, err)
		}
		if cfgErr.Provider() != res.Instance {
			t.Fatalf("Provider() = %q, want %q", cfgErr.Provider(), res.Instance)
		}
	})

	t.Run("structured false preserves legacy json_object fallback without NegotiateStrict and allows local ref object root with NegotiateStrict", func(t *testing.T) {
		t.Parallel()
		refObjSchema := map[string]any{
			"$ref": "#/$defs/Answer",
			"$defs": map[string]any{
				"Answer": map[string]any{
					"type":       "object",
					"properties": map[string]any{"sentinel_ref_obj": map[string]any{"type": "string"}},
				},
			},
		}
		res := resolved(func(c *registry.Caps) { c.StructuredOutput = new(false) })

		// Without NegotiateStrict (e.g. GenerateObject on Z.ai), legacy json_object fallback succeeds without altering messages.
		legacyReq := userReq("hi")
		legacyReq.ResponseFormat = &llm.ResponseFormat{
			Type:       "json_schema",
			JSONSchema: refObjSchema,
		}
		legacyBody := build(t, legacyReq, res)
		if rf := legacyBody["response_format"].(map[string]any); rf["type"] != "json_object" {
			t.Fatalf("legacy response_format = %#v, want json_object", rf)
		}

		// With NegotiateStrict, local $ref pointing to an object definition succeeds with bounded schema instruction.
		negReq := userReq("hi")
		negReq.ResponseFormat = &llm.ResponseFormat{
			Type:            "json_schema",
			JSONSchema:      refObjSchema,
			NegotiateStrict: true,
		}
		negBody := build(t, negReq, res)
		if rf := negBody["response_format"].(map[string]any); rf["type"] != "json_object" {
			t.Fatalf("negotiated ref response_format = %#v, want json_object", rf)
		}
		sysMsg := negBody["messages"].([]map[string]any)[0]["content"].(string)
		if !strings.Contains(sysMsg, "sentinel_ref_obj") {
			t.Fatalf("negotiated ref system prompt = %q, want schema instruction", sysMsg)
		}

		// With NegotiateStrict, local $ref pointing to a non-object definition is still rejected before dispatch.
		refStrReq := userReq("hi")
		refStrReq.ResponseFormat = &llm.ResponseFormat{
			Type: "json_schema",
			JSONSchema: map[string]any{
				"$ref": "#/$defs/Label",
				"$defs": map[string]any{
					"Label": map[string]any{"type": "string"},
				},
			},
			NegotiateStrict: true,
		}
		_, err := (&Protocol{}).BuildBody(llm.ShapeRequest(refStrReq, res), res)
		if _, ok := errors.AsType[*llm.ConfigurationError](err); !ok {
			t.Fatalf("local $ref resolving to string root err = %T %v, want *llm.ConfigurationError", err, err)
		}
	})

	t.Run("BuildBody rejects cyclic Go response schema with provider-attributed ErrCyclicSchema", func(t *testing.T) {
		t.Parallel()
		cyclic := map[string]any{"type": "object"}
		cyclic["properties"] = map[string]any{"self": cyclic}
		req := userReq("hi")
		req.ResponseFormat = &llm.ResponseFormat{
			Type:            "json_schema",
			JSONSchema:      cyclic,
			NegotiateStrict: true,
		}
		res := resolved(func(c *registry.Caps) { c.StructuredOutput = new(true) })
		body, err := (&Protocol{}).BuildBody(llm.ShapeRequest(req, res), res)
		if body != nil {
			t.Fatalf("expected nil body on cyclic schema, got %#v", body)
		}
		cfgErr, ok := errors.AsType[*llm.ConfigurationError](err)
		if !ok || !errors.Is(err, openaichat.ErrCyclicSchema) || cfgErr.Provider() != res.Instance {
			t.Fatalf("BuildBody cyclic err = %T (%v) provider=%q, want *llm.ConfigurationError wrapping ErrCyclicSchema for %q", err, err, cfgErr.Provider(), res.Instance)
		}
	})

	t.Run("AuthoritativeTools with WebSearch disabled drops web_search_options from ProviderOptions", func(t *testing.T) {
		t.Parallel()
		req := userReq("hi")
		req.AuthoritativeTools = true
		req.WebSearch = false
		req.Tools = []llm.ToolDefinition{{
			Name:       "run_code",
			Parameters: map[string]any{"type": "object"},
		}}
		req.ProviderOptions = map[string]any{
			registry.ProtocolOpenAIChat: map[string]any{
				"tools":              []any{map[string]any{"type": "web_search"}},
				"web_search_options": map[string]any{"search_context_size": "medium"},
				"seed":               42,
			},
		}
		res := resolved(nil)
		body := build(t, req, res)
		if _, exists := body["web_search_options"]; exists {
			t.Fatalf("BuildBody unexpectedly forwarded web_search_options when AuthoritativeTools=true and WebSearch=false: %#v", body)
		}
		if body["seed"] != 42 {
			t.Fatalf("unrelated ProviderOptions seed = %#v, want 42", body["seed"])
		}
		toolsVal, _ := body["tools"].([]map[string]any)
		if len(toolsVal) != 1 {
			t.Fatalf("prepared tools catalog altered: %#v", body["tools"])
		}
	})
}
