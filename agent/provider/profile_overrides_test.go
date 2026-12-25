package provider

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v5"

	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// communicateOutput is the output property of the profile's communicate tool.
func communicateOutput(t *testing.T, p *Profile) map[string]any {
	t.Helper()
	def := findToolDef(p, "communicate")
	if def == nil {
		t.Fatal("communicate tool missing")
	}
	props, _ := def.Parameters["properties"].(map[string]any)
	output, _ := props["output"].(map[string]any)
	return output
}

// communicateOutputProperties is the properties map of communicate's output.
func communicateOutputProperties(t *testing.T, p *Profile) map[string]any {
	t.Helper()
	outProps, _ := communicateOutput(t, p)["properties"].(map[string]any)
	return outProps
}

func TestWithCommunicateOutputSchema(t *testing.T) {
	t.Run("nil profile", func(t *testing.T) {
		if got, err := WithCommunicateOutputSchema(nil, map[string]any{"type": "string"}); got != nil || err != nil {
			t.Errorf("got %v, %v for nil profile; want nil, nil", got, err)
		}
	})

	t.Run("empty schema", func(t *testing.T) {
		p := NewOpenAIProfile("gpt-5.5")
		before, _ := json.Marshal(p.ToolDefinitions())
		q, err := WithCommunicateOutputSchema(p, map[string]any{})
		if err != nil {
			t.Fatalf("empty schema should bind without error: %v", err)
		}
		after, _ := json.Marshal(q.ToolDefinitions())
		if !reflect.DeepEqual(before, after) {
			t.Error("profile changed with empty schema")
		}
	})

	t.Run("valid schema", func(t *testing.T) {
		p := NewOpenAIProfile("gpt-5.5")
		schema := map[string]any{"type": "string", "description": "custom"}
		q, err := WithCommunicateOutputSchema(p, schema)
		if err != nil {
			t.Fatalf("valid schema should bind without error: %v", err)
		}
		def := findToolDef(q, "communicate")
		if def == nil {
			t.Fatal("communicate tool missing")
		}
		if !q.HasCommunicateOutputOverride() || p.HasCommunicateOutputOverride() {
			t.Error("only the bound profile is marked as overridden")
		}
		params := def.Parameters
		props := params["properties"].(map[string]any)
		out := props["output"].(map[string]any)
		if out["type"] != "string" {
			t.Errorf("output.type = %v, want string", out["type"])
		}
		if out["description"] != "custom" {
			t.Errorf("output.description = %v", out["description"])
		}
		if !slices.Contains(toStringSlice(params["required"]), "content") {
			t.Error("content must remain required at top level")
		}
		if slices.Contains(toStringSlice(params["required"]), "output") {
			t.Error("output must stay absent from top-level required so progress updates and quiet yields validate")
		}
		compiled := compileToolParameters(t, params)
		for _, args := range []map[string]any{
			{"content": "waiting on job", "next": "log_quietly_and_end_turn"},
			{"content": "progress", "next": "send_and_continue"},
			{"content": "done", "next": "send_and_end_turn", "output": "ok"},
			{"content": "done", "output": "ok"},
		} {
			if err := compiled.Validate(args); err != nil {
				t.Errorf("valid call %v rejected: %v", args, err)
			}
		}
		if err := compiled.Validate(map[string]any{}); err == nil {
			t.Error("empty {} must be rejected when content is required")
		}
		if err := compiled.Validate(map[string]any{"content": "done", "output": 1}); err == nil {
			t.Error("an output that violates the supplied schema must be rejected")
		}
	})

	t.Run("replaces the output schema rather than merging", func(t *testing.T) {
		schema := map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties":           map[string]any{"plan": map[string]any{"type": "string"}},
			"required":             []any{"plan"},
		}
		q, err := WithCommunicateOutputSchema(NewOpenAIProfile("gpt-5.2"), schema)
		if err != nil {
			t.Fatal(err)
		}
		output := communicateOutput(t, q)
		if output["type"] != "object" || output["additionalProperties"] != false {
			t.Fatalf("output = %#v, want a closed object", output)
		}
		outProps := communicateOutputProperties(t, q)
		if _, ok := outProps["plan"]; !ok {
			t.Fatalf("output.properties missing plan: %#v", outProps)
		}
		for _, gone := range []string{"message", "data", "artifacts"} {
			if _, ok := outProps[gone]; ok {
				t.Errorf("output.properties still has the default %q after replacement", gone)
			}
		}
		if !reflect.DeepEqual(output, schema) {
			t.Errorf("output = %#v, want exactly the supplied schema %#v", output, schema)
		}
		schema["type"] = "changed by the caller"
		if got := communicateOutput(t, q)["type"]; got != "object" {
			t.Errorf("editing the supplied schema changed the bound profile: type = %v", got)
		}
	})

	t.Run("nil or empty schema returns the profile itself", func(t *testing.T) {
		base := NewOpenAIProfile("gpt-5.2")
		for _, schema := range []map[string]any{nil, {}} {
			if got, err := WithCommunicateOutputSchema(base, schema); err != nil || got != base {
				t.Errorf("schema %v: got %p, %v; want the profile unchanged", schema, got, err)
			}
		}
	})

	// Every binder of a caller-supplied output schema goes through this
	// validation: an invalid schema spliced into communicate would ship on a
	// child's first model call, and providers that validate tool parameters
	// reject the request before the delegate works.
	t.Run("invalid schema rejected, base untouched", func(t *testing.T) {
		base := NewOpenAIProfile("gpt-5.2")
		// A properties value that is a bare type string, which draft-2020-12
		// tool validation rejects.
		bound, err := WithCommunicateOutputSchema(base, map[string]any{
			"type":       "object",
			"properties": map[string]any{"rows": "array"},
		})
		if err == nil {
			t.Fatal("invalid output schema should fail to bind")
		}
		if bound != nil {
			t.Fatal("invalid output schema should bind nothing, got a profile")
		}
		if _, isEnvelope := communicateOutputProperties(t, base)["message"]; !isEnvelope {
			t.Fatal("the base profile's communicate output schema was mutated by the rejected bind")
		}
	})

	t.Run("anthropic profile", func(t *testing.T) {
		base := mustResolve(t, fixtureRegistry(t), "anthropic/claude-opus-4-6")
		q, err := WithCommunicateOutputSchema(base, map[string]any{
			"type":       "object",
			"properties": map[string]any{"summary": map[string]any{"type": "string"}},
			"required":   []any{"summary"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if q.Surface() != registry.SurfaceAnthropic || q.ID() != "anthropic" || q.Model() != "claude-opus-4-6" {
			t.Fatalf("bound profile = %s %s/%s, want anthropic anthropic/claude-opus-4-6", q.Surface(), q.ID(), q.Model())
		}
		if _, ok := communicateOutputProperties(t, q)["summary"]; !ok {
			t.Fatalf("output.properties missing summary: %#v", communicateOutputProperties(t, q))
		}
	})

	t.Run("no communicate tool", func(t *testing.T) {
		p := &Profile{toolDefs: []llm.ToolDefinition{{Name: "shell"}}}
		q, err := WithCommunicateOutputSchema(p, map[string]any{"type": "string"})
		if err != nil {
			t.Fatalf("valid schema should bind without error: %v", err)
		}
		if len(q.toolDefs) != 1 || q.toolDefs[0].Name != "shell" {
			t.Error("profile mutated unexpectedly")
		}
		if q.HasCommunicateOutputOverride() {
			t.Error("a profile with no communicate tool must not be marked as overridden")
		}
	})

	t.Run("communicate no parameters", func(t *testing.T) {
		p := &Profile{toolDefs: []llm.ToolDefinition{{Name: "communicate"}}}
		q, err := WithCommunicateOutputSchema(p, map[string]any{"type": "string"})
		if err != nil {
			t.Fatalf("valid schema should bind without error: %v", err)
		}
		if q.toolDefs[0].Parameters != nil {
			t.Error("parameters mutated unexpectedly")
		}
		if q.HasCommunicateOutputOverride() {
			t.Error("nothing was bound, so the profile must not be marked as overridden")
		}
	})

	t.Run("communicate no properties", func(t *testing.T) {
		p := &Profile{toolDefs: []llm.ToolDefinition{{Name: "communicate", Parameters: map[string]any{"type": "object"}}}}
		q, err := WithCommunicateOutputSchema(p, map[string]any{"type": "string"})
		if err != nil {
			t.Fatalf("valid schema should bind without error: %v", err)
		}
		if q.toolDefs[0].Parameters["properties"] != nil {
			t.Error("properties mutated unexpectedly")
		}
		if q.HasCommunicateOutputOverride() {
			t.Error("nothing was bound, so the profile must not be marked as overridden")
		}
	})

	t.Run("marshal error in parameters", func(t *testing.T) {
		p := &Profile{toolDefs: []llm.ToolDefinition{{Name: "communicate", Parameters: map[string]any{
			"type":       "object",
			"properties": map[string]any{"output": map[string]any{}},
			"bad":        make(chan int),
		}}}}
		q, err := WithCommunicateOutputSchema(p, map[string]any{"type": "string"})
		if err == nil {
			t.Fatal("unmarshalable tool parameters should fail the bind")
		}
		if _, ok := errors.AsType[*json.UnsupportedTypeError](err); !ok {
			t.Errorf("bind error does not carry the marshal failure: %v", err)
		}
		if q != nil {
			t.Error("a failed bind should return no profile")
		}
		if p.toolDefs[0].Parameters["bad"] == nil {
			t.Error("parameters were mutated despite marshal error")
		}
	})

	t.Run("unmarshalable schema rejected", func(t *testing.T) {
		p := &Profile{toolDefs: []llm.ToolDefinition{{Name: "communicate", Parameters: map[string]any{
			"type":       "object",
			"properties": map[string]any{"output": map[string]any{}},
		}}}}
		q, err := WithCommunicateOutputSchema(p, map[string]any{"bad": make(chan int)})
		if err == nil {
			t.Error("an unmarshalable schema should fail to bind")
		}
		if q != nil {
			t.Error("a rejected bind should return no profile")
		}
		if p.toolDefs[0].Parameters["properties"] == nil {
			t.Error("base profile mutated despite rejected bind")
		}
	})
}

func TestWithAllowedDecisions(t *testing.T) {
	t.Run("nil profile", func(t *testing.T) {
		if got := WithAllowedDecisions(nil, []string{"a"}); got != nil {
			t.Errorf("got non-nil for nil profile")
		}
	})

	t.Run("empty decisions", func(t *testing.T) {
		p := NewOpenAIProfile("gpt-5.5")
		before, _ := json.Marshal(p.ToolDefinitions())
		q := WithAllowedDecisions(p, []string{})
		after, _ := json.Marshal(q.ToolDefinitions())
		if !reflect.DeepEqual(before, after) {
			t.Error("profile changed with empty decisions")
		}
	})

	t.Run("valid decisions", func(t *testing.T) {
		p := NewOpenAIProfile("gpt-5.5")
		q := WithAllowedDecisions(p, []string{"continue", "stop"})
		def := findToolDef(q, "communicate")
		if def == nil {
			t.Fatal("communicate tool missing")
		}
		if !q.HasCommunicateOutputOverride() || p.HasCommunicateOutputOverride() {
			t.Error("only the profile bound to decisions is marked as overridden")
		}
		params := def.Parameters
		props := params["properties"].(map[string]any)
		out := props["output"].(map[string]any)
		outProps := out["properties"].(map[string]any)
		decision := outProps["decision"].(map[string]any)
		if decision["type"] != "string" {
			t.Errorf("decision.type = %v", decision["type"])
		}
		enum := toStringSlice(decision["enum"])
		if len(enum) != 2 || enum[0] != "continue" || enum[1] != "stop" {
			t.Errorf("decision.enum = %v", enum)
		}
		outReq := toStringSlice(out["required"])
		foundDecision := false
		for _, r := range outReq {
			if r == "decision" {
				foundDecision = true
			}
		}
		if !foundDecision {
			t.Error("decision not in output.required")
		}
		if out["description"] != "Structured output." {
			t.Errorf("output.description = %q", out["description"])
		}
		if !slices.Contains(toStringSlice(params["required"]), "content") {
			t.Error("content must remain required at top level")
		}
		if slices.Contains(toStringSlice(params["required"]), "output") {
			t.Error("output must stay absent from top-level required so progress updates and quiet yields validate")
		}
		compiled := compileToolParameters(t, params)
		for _, args := range []map[string]any{
			{"content": "waiting on job", "next": "log_quietly_and_end_turn"},
			{"content": "progress", "next": "send_and_continue"},
			{"content": "done", "output": map[string]any{"decision": "continue"}},
		} {
			if err := compiled.Validate(args); err != nil {
				t.Errorf("valid call %v rejected: %v", args, err)
			}
		}
		if err := compiled.Validate(map[string]any{}); err == nil {
			t.Error("empty {} must be rejected when content is required")
		}
		if err := compiled.Validate(map[string]any{"content": "done", "output": map[string]any{"message": "x"}}); err == nil {
			t.Error("an output without the required decision must be rejected when output is supplied")
		}
	})

	t.Run("nil decisions return the profile itself", func(t *testing.T) {
		base := NewOpenAIProfile("gpt-5.2")
		if got := WithAllowedDecisions(base, nil); got != base {
			t.Fatal("nil decisions should return the profile unchanged")
		}
	})

	// Stacking order: the output schema first, then the decisions.
	// addDecisionToSchema injects "decision" into output.properties, so the
	// user-supplied schema's properties must survive the injection.
	t.Run("stacked with an output schema both apply", func(t *testing.T) {
		bound, err := WithCommunicateOutputSchema(NewOpenAIProfile("gpt-5.2"), map[string]any{
			"type":       "object",
			"properties": map[string]any{"plan_doc": map[string]any{"type": "string"}},
			"required":   []any{"plan_doc"},
		})
		if err != nil {
			t.Fatal(err)
		}
		q := WithAllowedDecisions(bound, []string{"ready_for_review"})
		outProps := communicateOutputProperties(t, q)
		decision, ok := outProps["decision"].(map[string]any)
		if !ok {
			t.Fatalf("expected decision field in output.properties: %#v", outProps)
		}
		if enum := toStringSlice(decision["enum"]); !slices.Equal(enum, []string{"ready_for_review"}) {
			t.Fatalf("decision.enum = %v, want [ready_for_review]", enum)
		}
		if _, ok := outProps["plan_doc"]; !ok {
			t.Fatal("user-supplied plan_doc must survive WithAllowedDecisions")
		}
		if required := toStringSlice(findToolDef(q, "communicate").Parameters["required"]); slices.Contains(required, "output") {
			t.Fatalf("parameters.required = %v, want output optional", required)
		}
	})

	t.Run("no communicate tool", func(t *testing.T) {
		p := &Profile{toolDefs: []llm.ToolDefinition{{Name: "shell"}}}
		q := WithAllowedDecisions(p, []string{"a"})
		if len(q.toolDefs) != 1 || q.toolDefs[0].Name != "shell" {
			t.Error("profile mutated unexpectedly")
		}
	})

	t.Run("communicate no output property", func(t *testing.T) {
		p := &Profile{toolDefs: []llm.ToolDefinition{{Name: "communicate", Parameters: map[string]any{
			"type":       "object",
			"properties": map[string]any{"message": map[string]any{"type": "string"}},
		}}}}
		q := WithAllowedDecisions(p, []string{"a"})
		props := q.toolDefs[0].Parameters["properties"].(map[string]any)
		if _, ok := props["decision"]; ok {
			t.Error("decision should not be added when output property is missing")
		}
	})

	t.Run("communicate output has no properties", func(t *testing.T) {
		p := &Profile{toolDefs: []llm.ToolDefinition{{Name: "communicate", Parameters: map[string]any{
			"type":       "object",
			"properties": map[string]any{"output": map[string]any{"type": "object"}},
		}}}}
		q := WithAllowedDecisions(p, []string{"a"})
		out := q.toolDefs[0].Parameters["properties"].(map[string]any)["output"].(map[string]any)
		if _, ok := out["decision"]; ok {
			t.Error("decision should not be added when output has no properties")
		}
	})

	// Decisions need an output.properties map to land in. Without one the
	// communicate definition is left exactly as it was and the profile is not
	// marked as having bound a decision enum.
	t.Run("a communicate tool with nowhere for a decision is left unbound", func(t *testing.T) {
		for name, params := range map[string]map[string]any{
			"no parameters":         nil,
			"no properties":         {"type": "object"},
			"no output":             {"properties": map[string]any{}},
			"output not a map":      {"properties": map[string]any{"output": "scalar"}},
			"output has no schema":  {"properties": map[string]any{"output": map[string]any{}}},
			"output not an object":  {"properties": map[string]any{"output": []any{"x"}}},
			"output properties nil": {"properties": map[string]any{"output": map[string]any{"properties": "bad"}}},
		} {
			t.Run(name, func(t *testing.T) {
				p := &Profile{toolDefs: []llm.ToolDefinition{{Name: "communicate", Parameters: params}}}
				q := WithAllowedDecisions(p, []string{"approve", "reject"})
				if q.HasCommunicateOutputOverride() {
					t.Error("nothing was bound, so the profile must not be marked as overridden")
				}
				if !reflect.DeepEqual(q.toolDefs, p.toolDefs) {
					t.Errorf("communicate changed: %#v, want %#v", q.toolDefs, p.toolDefs)
				}
			})
		}
	})

	t.Run("marshal error in parameters", func(t *testing.T) {
		p := &Profile{toolDefs: []llm.ToolDefinition{{Name: "communicate", Parameters: map[string]any{
			"type":       "object",
			"properties": map[string]any{"output": map[string]any{"type": "object", "properties": map[string]any{}}},
			"bad":        make(chan int),
		}}}}
		q := WithAllowedDecisions(p, []string{"a"})
		if q.toolDefs[0].Parameters["bad"] == nil {
			t.Error("parameters were mutated despite marshal error")
		}
	})
}

// CrossProviderRef is false for a bare model, for a redundant self-prefix,
// and for a namespaced id the instance itself serves.
func TestCrossProviderRef(t *testing.T) {
	r := fixtureRegistry(t)
	p := mustResolve(t, r, "openai/gpt-5.5")
	if p.CrossProviderRef("gpt-5.5") {
		t.Error("bare model should not be cross-provider")
	}
	if !p.CrossProviderRef("anthropic/claude-opus-5") {
		t.Error("different instance prefix should be cross-provider")
	}
	if p.CrossProviderRef("openai/gpt-5.5") {
		t.Error("self-prefix should not be cross-provider")
	}
	or := mustResolve(t, r, "openrouter/openai/gpt-5.5")
	if or.CrossProviderRef("anthropic/claude-opus-5") {
		t.Error("a namespaced id the instance serves is not cross-provider")
	}
}

func TestProfileGetters(t *testing.T) {
	p := mustResolve(t, fixtureRegistry(t), "openai/gpt-5.5")
	if p.ToolNameMap() == nil {
		t.Error("ToolNameMap should not be nil for the openai surface")
	}
	if len(p.ProjectDocFiles()) == 0 {
		t.Error("ProjectDocFiles should not be empty")
	}
	if !p.SupportsReasoning() {
		t.Error("SupportsReasoning should be true")
	}
	if !p.SupportsWebSearch() {
		t.Error("SupportsWebSearch should be true")
	}
	if p.KnowledgeCutoff() == "" {
		t.Error("KnowledgeCutoff should come from the row")
	}
	if p.ProviderID() != "openai" {
		t.Errorf("ProviderID = %q", p.ProviderID())
	}

	// The instance's curated cheap_model backs an unconfigured profile.
	if got := p.CheapModel(); got != "gpt-4.1-nano" {
		t.Errorf("CheapModel fallback = %q, want gpt-4.1-nano", got)
	}
	if got := p.ConfiguredCheapModel(); got != "" {
		t.Errorf("ConfiguredCheapModel unconfigured = %q", got)
	}

	var nilProfile *Profile
	if got := nilProfile.ConfiguredCheapModel(); got != "" {
		t.Errorf("ConfiguredCheapModel nil = %q", got)
	}

	// CheapProvider with nil profile
	if got := nilProfile.CheapProvider(); got != "" {
		t.Errorf("CheapProvider nil = %q", got)
	}

	// CheapModelRefString with nil profile
	if got := nilProfile.CheapModelRefString(); got != "" {
		t.Errorf("CheapModelRefString nil = %q", got)
	}
}

func TestWithCheapModel(t *testing.T) {
	t.Run("nil profile", func(t *testing.T) {
		if got := WithCheapModel(nil, "x"); got != nil {
			t.Errorf("got non-nil for nil profile")
		}
	})

	t.Run("empty ref", func(t *testing.T) {
		p := NewOpenAIProfile("gpt-5.5")
		for _, ref := range []string{"", " "} {
			if q := WithCheapModel(p, ref); q != p {
				t.Errorf("WithCheapModel(%q) returned a new profile, want the same one", ref)
			}
		}
	})

	t.Run("whitespace trimmed", func(t *testing.T) {
		p := NewOpenAIProfile("gpt-5.5")
		q := WithCheapModel(p, "  model  ")
		if q.ConfiguredCheapModel() != "model" {
			t.Errorf("ConfiguredCheapModel = %q, want model", q.ConfiguredCheapModel())
		}
		if q.CheapModel() != "model" {
			t.Errorf("a configured cheap model wins over the curated one: %q", q.CheapModel())
		}
	})

	t.Run("bare model stays on the main instance", func(t *testing.T) {
		p := NewOpenAIProfile("gpt-5.5")
		q := WithCheapModel(p, "cheap-model")
		if q.CheapProvider() != p.ID() || q.ConfiguredCheapModel() != "cheap-model" || q.CheapModelRefString() != "cheap-model" {
			t.Errorf("bare ref = %q/%q/%q", q.CheapProvider(), q.ConfiguredCheapModel(), q.CheapModelRefString())
		}
		if p.ConfiguredCheapModel() != "" {
			t.Error("the original profile gained a cheap model")
		}
	})

	t.Run("qualified ref splits on the first slash", func(t *testing.T) {
		q := WithCheapModel(NewOpenAIProfile("gpt-5.5"), "other/deep/model")
		if provider, model := q.CheapModelRef(); provider != "other" || model != "deep/model" {
			t.Errorf("CheapModelRef = %q, %q; want other, deep/model", provider, model)
		}
		if q.CheapModelRefString() != "other/deep/model" {
			t.Errorf("CheapModelRefString = %q, want other/deep/model", q.CheapModelRefString())
		}
	})
}

// withContextWindow returns a copy of p whose record names an n-token window,
// by replacing the window in its record (provenance is left as it was).
// n <= 0 returns p unchanged.
func withContextWindow(p *Profile, n int) *Profile {
	if n <= 0 {
		return p
	}
	res := p.Resolved()
	res.Caps.ContextWindow = &n
	return p.WithResolved(res)
}

func TestDeepCopyJSONMap(t *testing.T) {
	t.Run("valid map", func(t *testing.T) {
		orig := map[string]any{
			"a":      "b",
			"nested": map[string]any{"c": 1},
		}
		cp, err := deepCopyJSONMap(orig)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		// Assert the copy carries the specific values, including the
		// nested map entry (JSON round-trip converts the int to float64).
		if cp["a"] != "b" {
			t.Errorf(`cp["a"] = %v, want "b"`, cp["a"])
		}
		cpNested, ok := cp["nested"].(map[string]any)
		if !ok {
			t.Fatalf(`cp["nested"] = %T, want map[string]any`, cp["nested"])
		}
		if cpNested["c"] != float64(1) {
			t.Errorf(`cp["nested"]["c"] = %v, want 1`, cpNested["c"])
		}
		// Mutate copy and verify original is unaffected
		cp["a"] = "changed"
		if orig["a"] != "b" {
			t.Error("original was mutated")
		}
		nested := cp["nested"].(map[string]any)
		nested["c"] = 2
		origNested := orig["nested"].(map[string]any)
		if origNested["c"] != 1 {
			t.Error("original nested was mutated")
		}
	})

	t.Run("unmarshalable value", func(t *testing.T) {
		bad := map[string]any{"key": make(chan int)}
		_, err := deepCopyJSONMap(bad)
		if err == nil {
			t.Fatal("expected error for unmarshalable value")
		}
	})

	t.Run("encoder failure reaches the caller", func(t *testing.T) {
		withProfileJSON(t, failingMarshal(func(any) bool { return true }), nil)
		if cp, err := deepCopyJSONMap(map[string]any{"a": "b"}); !errors.Is(err, errInjectedJSON) || cp != nil {
			t.Fatalf("deepCopyJSONMap = %v, %v; want the encoder's error and no copy", cp, err)
		}
	})

	t.Run("decoder failure reaches the caller", func(t *testing.T) {
		withProfileJSON(t, nil, failingUnmarshal(func([]byte) bool { return true }))
		if cp, err := deepCopyJSONMap(map[string]any{"a": "b"}); !errors.Is(err, errInjectedJSON) || cp != nil {
			t.Fatalf("deepCopyJSONMap = %v, %v; want the decoder's error and no copy", cp, err)
		}
	})
}

func TestToStringSlice(t *testing.T) {
	tests := []struct {
		name string
		in   any
		want []string
	}{
		{"nil", nil, nil},
		{"int", 42, nil},
		{"[]string", []string{"a", "b"}, []string{"a", "b"}},
		{"[]any strings", []any{"a", "b", "c"}, []string{"a", "b", "c"}},
		{"[]any mixed", []any{"a", 42, "b", nil}, []string{"a", "b"}},
		{"[]any empty", []any{}, []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := toStringSlice(tt.in)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("toStringSlice(%v) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}

var errInjectedJSON = errors.New("injected json fault")

// withProfileJSON replaces the JSON encoder and decoder the schema decorators
// copy tool definitions with, for the test's duration. A nil argument keeps
// the real one. Tests that use it must not run in parallel.
func withProfileJSON(t *testing.T, marshal func(any) ([]byte, error), unmarshal func([]byte, any) error) {
	t.Helper()
	oldMarshal, oldUnmarshal := profileJSONMarshal, profileJSONUnmarshal
	t.Cleanup(func() { profileJSONMarshal, profileJSONUnmarshal = oldMarshal, oldUnmarshal })
	if marshal != nil {
		profileJSONMarshal = marshal
	}
	if unmarshal != nil {
		profileJSONUnmarshal = unmarshal
	}
}

// failingMarshal encodes for real and then reports errInjectedJSON for the
// values fail accepts. The encoding is returned alongside the error, so a
// caller that ignores the error carries on with good bytes and the fault shows
// up as a changed result.
func failingMarshal(fail func(any) bool) func(any) ([]byte, error) {
	return func(v any) ([]byte, error) {
		b, err := json.Marshal(v)
		if err == nil && fail(v) {
			err = errInjectedJSON
		}
		return b, err
	}
}

// failingUnmarshal decodes for real and then reports errInjectedJSON for the
// inputs fail accepts, leaving the decoded value in place for the same reason.
func failingUnmarshal(fail func([]byte) bool) func([]byte, any) error {
	return func(b []byte, v any) error {
		if err := json.Unmarshal(b, v); err != nil {
			return err
		}
		if fail(b) {
			return errInjectedJSON
		}
		return nil
	}
}

// communicateWithOutput is a communicate definition that has an output schema
// to replace or decorate.
func communicateWithOutput() llm.ToolDefinition {
	return llm.ToolDefinition{Name: "communicate", Parameters: map[string]any{
		"properties": map[string]any{"output": map[string]any{"properties": map[string]any{}}},
	}}
}

// A failure in any of the four JSON copies replaceCommunicateOutputSchema makes
// (the parameters out and back, the output schema out and back) reaches the
// caller as an error instead of a definition with an unspliced or half-spliced
// output schema. Each fault is injected at one copy only.
func TestReplaceCommunicateOutputSchemaReportsEachCopyFailure(t *testing.T) {
	outputSchema := map[string]any{"faultMarker": true}
	isOutputSchema := func(v any) bool { m, _ := v.(map[string]any); return m["faultMarker"] != nil }
	isOutputSchemaJSON := func(b []byte) bool { return strings.Contains(string(b), "faultMarker") }
	for _, tc := range []struct {
		name      string
		marshal   func(any) ([]byte, error)
		unmarshal func([]byte, any) error
	}{
		{"parameters encode", failingMarshal(func(v any) bool { return !isOutputSchema(v) }), nil},
		{"parameters decode", nil, failingUnmarshal(func(b []byte) bool { return !isOutputSchemaJSON(b) })},
		{"output schema encode", failingMarshal(isOutputSchema), nil},
		{"output schema decode", nil, failingUnmarshal(isOutputSchemaJSON)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withProfileJSON(t, tc.marshal, tc.unmarshal)
			td := communicateWithOutput()
			got, applied, err := replaceCommunicateOutputSchema(td, outputSchema)
			if !errors.Is(err, errInjectedJSON) || applied {
				t.Fatalf("applied=%v err=%v; want the copy's error and no binding", applied, err)
			}
			if out := got.Parameters["properties"].(map[string]any)["output"].(map[string]any); out["faultMarker"] != nil {
				t.Fatalf("the output schema was spliced despite the failure: %v", out)
			}
		})
	}
}

// A decision enum is only bound when the parameters copied cleanly; a failed
// copy leaves the communicate definition as it was and the profile unmarked.
func TestWithAllowedDecisionsLeavesCommunicateAloneOnCopyFailure(t *testing.T) {
	for _, tc := range []struct {
		name      string
		marshal   func(any) ([]byte, error)
		unmarshal func([]byte, any) error
	}{
		{"encode", failingMarshal(func(any) bool { return true }), nil},
		{"decode", nil, failingUnmarshal(func([]byte) bool { return true })},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := NewOpenAIProfile("gpt-5.5")
			before, _ := json.Marshal(findToolDef(p, "communicate"))
			withProfileJSON(t, tc.marshal, tc.unmarshal)
			q := WithAllowedDecisions(p, []string{"ship", "hold"})
			if q.HasCommunicateOutputOverride() {
				t.Error("a failed copy must not mark the profile as overridden")
			}
			if _, bound := communicateOutputProperties(t, q)["decision"]; bound {
				t.Error("a decision enum was bound despite the failed copy")
			}
			if after, _ := json.Marshal(findToolDef(q, "communicate")); !bytes.Equal(before, after) {
				t.Errorf("communicate changed\n got=%s\nwant=%s", after, before)
			}
		})
	}
}

// compileToolParameters compiles a tool parameter schema so a test can
// validate argument maps against it, the same check a registry applies.
func compileToolParameters(t *testing.T, params map[string]any) *jsonschema.Schema {
	t.Helper()
	b, err := json.Marshal(params)
	if err != nil {
		t.Fatalf("marshal parameters: %v", err)
	}
	const uri = "urn:evener:test-tool-schema"
	c := jsonschema.NewCompiler()
	if err := c.AddResource(uri, bytes.NewReader(b)); err != nil {
		t.Fatalf("add schema resource: %v", err)
	}
	schema, err := c.Compile(uri)
	if err != nil {
		t.Fatalf("compile parameters: %v", err)
	}
	return schema
}

// The configured cheap model's window and input cap come from its own registry
// row; with no cheap model configured, or one the registry has no row for,
// there is none.
func TestCheapContextWindowSize(t *testing.T) {
	r := fixtureRegistryWith(t, map[string]registry.Provider{"gw": gatewayProvider(map[string]registry.Model{
		"tiny": {Caps: registry.Caps{ContextWindow: new(32_000), MaxInputTokens: new(30_000)}},
	})})
	main := mustResolve(t, r, "gw/glm-5")
	if got := main.CheapContextWindowSize(); got != 0 {
		t.Fatalf("no cheap model configured: window = %d, want 0", got)
	}
	if got := main.CheapMaxInputTokens(); got != 0 {
		t.Fatalf("no cheap model configured: input cap = %d, want 0", got)
	}
	cheap := WithCheapModel(main, "tiny")
	if got := cheap.CheapContextWindowSize(); got != 32_000 {
		t.Fatalf("cheap model window = %d, want the tiny row's 32000", got)
	}
	if got := cheap.CheapMaxInputTokens(); got != 30_000 {
		t.Fatalf("cheap model input cap = %d, want the tiny row's 30000", got)
	}
	unknown := WithCheapModel(main, "no-such-model-anywhere")
	if got := unknown.CheapContextWindowSize(); got != 0 {
		t.Fatalf("unknown cheap model: window = %d, want 0", got)
	}
}
