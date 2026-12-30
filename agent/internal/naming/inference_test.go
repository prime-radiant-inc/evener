package naming

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/llm"
)

// noNamerSleep is a no-op backoff for Infer's retry path: the retries
// still execute, but without burning the real 1+2+4+8s DefaultSleep as wall
// time under the test suite.
func noNamerSleep(context.Context, time.Duration) error { return nil }

func inferenceClient(respond func(llm.Request) llm.Response) *llm.Client {
	client := llm.NewClient()
	client.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: respond})
	return client
}

func TestNameSession_UsesCheapModelAndStructuredOutput(t *testing.T) {
	t.Parallel()
	profile := provider.WithCheapModel(provider.NewOpenAIProfile("gpt-5.2"), "gpt-4.1-nano")
	client := inferenceClient(func(req llm.Request) llm.Response {
		if req.Model != "gpt-4.1-nano" {
			t.Fatalf("model = %q, want cheap model", req.Model)
		}
		if req.Provider != "openai" {
			t.Fatalf("provider = %q, want openai", req.Provider)
		}
		if req.ResponseFormat == nil || req.ResponseFormat.Type != "json_schema" {
			t.Fatalf("ResponseFormat = %#v, want json_schema", req.ResponseFormat)
		}
		if len(req.Tools) != 0 {
			t.Fatalf("Tools len = %d, want 0", len(req.Tools))
		}
		joined := req.Messages[len(req.Messages)-1].Text()
		if !strings.HasSuffix(joined, "fix the flaky test in agent/session_test.go") {
			t.Fatalf("prompt did not include expected source text: %q", joined)
		}
		return llm.Response{
			Message: llm.Assistant(`{"name":"Fix Flaky Test"}`),
			Usage:   llm.Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
		}
	})

	got, err := Infer(context.Background(), client, profile, SourcePrompt, "fix the flaky test in agent/session_test.go", "", noNamerSleep)
	if err != nil {
		t.Fatalf("Infer: %v", err)
	}
	if got.Name != "Fix Flaky Test" {
		t.Fatalf("Name = %q, want Fix Flaky Test", got.Name)
	}
	if got.Source != SourcePrompt {
		t.Fatalf("Source = %q, want prompt", got.Source)
	}
	if got.Usage.TotalTokens != 15 {
		t.Fatalf("Usage.TotalTokens = %d, want 15", got.Usage.TotalTokens)
	}
}

// TestNameSession_RequestsReasoningOffAndLeavesOutputUncapped pins the naming
// call's reasoning and output-token policy. A reasoning model that spends a
// small output budget on chain-of-thought emits no JSON content at all, so the
// namer asks the model not to reason. It also leaves MaxTokens unset: a model
// whose row cannot spell an explicit off still needs room to finish thinking
// and emit the schema-validated title. Evener caps the title locally.
//
// The model ref is deliberately unknown to the catalog: a known non-reasoning
// row has its reasoning control stripped by request shaping before the adapter
// sees it, which is correct but hides what the namer asked for. An unknown row
// carries no reasoning verdict, so the explicit off survives to the adapter.
func TestNameSession_RequestsReasoningOffAndLeavesOutputUncapped(t *testing.T) {
	t.Parallel()
	profile := provider.WithCheapModel(provider.NewOpenAIProfile("gpt-5.2"), "gpt-4.1-nano-namer")
	client := inferenceClient(func(req llm.Request) llm.Response {
		if req.ReasoningEffort == nil || *req.ReasoningEffort != llm.ReasoningEffortNone {
			t.Fatalf("ReasoningEffort = %#v, want %q", req.ReasoningEffort, llm.ReasoningEffortNone)
		}
		if req.MaxTokens != nil {
			t.Fatalf("MaxTokens = %#v, want nil so a reasoning model cannot starve the title", req.MaxTokens)
		}
		return llm.Response{Message: llm.Assistant(`{"name":"Fix Flaky Test"}`)}
	})

	got, err := Infer(context.Background(), client, profile, SourcePrompt, "fix the flaky test", "", noNamerSleep)
	if err != nil {
		t.Fatalf("Infer: %v", err)
	}
	if got.Name != "Fix Flaky Test" {
		t.Fatalf("Name = %q, want Fix Flaky Test", got.Name)
	}
}

func TestNameSession_RoutesToCheapProvider(t *testing.T) {
	t.Parallel()
	// A cross-provider cheap model ("anthropic/...") must route the namer's call
	// to the cheap provider, not the active provider.
	profile := provider.WithCheapModel(provider.NewOpenAIProfile("gpt-5.2"), "anthropic/claude-haiku-4-5-20251001")
	client := inferenceClient(func(req llm.Request) llm.Response {
		t.Errorf("namer routed to active provider %q, want cheap provider anthropic", req.Provider)
		return llm.Response{Message: llm.Assistant(`{"name":"Wrong"}`)}
	})
	client.Register(&agenttest.ScriptedAdapter{Provider: "anthropic", Responder: func(req llm.Request) llm.Response {
		if req.Provider != "anthropic" {
			t.Fatalf("provider = %q, want anthropic", req.Provider)
		}
		if req.Model != "claude-haiku-4-5-20251001" {
			t.Fatalf("model = %q, want claude-haiku-4-5-20251001", req.Model)
		}
		return llm.Response{Message: llm.Assistant(`{"name":"Cheap Routed"}`)}
	}})

	got, err := Infer(context.Background(), client, profile, SourcePrompt, "name this session", "", noNamerSleep)
	if err != nil {
		t.Fatalf("Infer: %v", err)
	}
	if got.Name != "Cheap Routed" {
		t.Fatalf("Name = %q, want Cheap Routed", got.Name)
	}
}

func TestNameSession_FallsBackToActiveModel(t *testing.T) {
	t.Parallel()
	client := inferenceClient(func(req llm.Request) llm.Response {
		if req.Model != "gpt-5.2" {
			t.Fatalf("model = %q, want active model", req.Model)
		}
		return llm.Response{Message: llm.Assistant(`{"name":"Review System Prompt"}`)}
	})

	got, err := Infer(context.Background(), client, provider.NewOpenAIProfile("gpt-5.2"), SourcePrompt, "review the system prompt", "", noNamerSleep)
	if err != nil {
		t.Fatalf("Infer: %v", err)
	}
	if got.Name != "Review System Prompt" {
		t.Fatalf("Name = %q, want Review System Prompt", got.Name)
	}
}

func TestSessionNamerEnabledUsesActiveModelFallback(t *testing.T) {
	t.Parallel()
	if !Enabled(provider.NewOpenAIProfile("gpt-5.2")) {
		t.Fatal("session namer should enable from active model")
	}
	// A registry profile always resolves a model (default_model fills a blank
	// ref), so "no model" means no profile at all.
	if Enabled(nil) {
		t.Fatal("session namer should remain disabled without a profile")
	}
	if !Enabled(provider.WithCheapModel(provider.NewOpenAIProfile("gpt-5.2"), "gpt-4.1-nano")) {
		t.Fatal("session namer should enable when cheap model is configured")
	}
}

func TestNameSession_SanitizesGeneratedName(t *testing.T) {
	t.Parallel()
	client := inferenceClient(func(req llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant(`{"name":"  \"Fix Parser Bug!!!\"  "}`)}
	})

	got, err := Infer(context.Background(), client, provider.NewOpenAIProfile("gpt-5.2"), SourceCompaction, "[CONTEXT SUMMARY] parser failures", "", noNamerSleep)
	if err != nil {
		t.Fatalf("Infer: %v", err)
	}
	if got.Name != "Fix Parser Bug" {
		t.Fatalf("Name = %q, want Fix Parser Bug", got.Name)
	}
	if got.Source != SourceCompaction {
		t.Fatalf("Source = %q, want compaction", got.Source)
	}
}

func TestNameSession_RejectsEmptySourceText(t *testing.T) {
	t.Parallel()
	client := inferenceClient(func(llm.Request) llm.Response {
		t.Fatal("sent an empty source to the provider")
		return llm.Response{}
	})
	_, err := Infer(context.Background(), client, provider.NewOpenAIProfile("gpt-5.2"), SourcePrompt, "   ", "", noNamerSleep)
	if err == nil {
		t.Fatalf("err = %v, want source text error", err)
	}
}

func checkNameProperty(t *testing.T, props map[string]any) {
	t.Helper()
	name, _ := props["name"].(map[string]any)
	if name["type"] != "string" {
		t.Fatalf("name property = %#v, want a string", name)
	}
	for _, key := range []string{"minLength", "maxLength"} {
		if _, ok := name[key]; ok {
			t.Errorf("naming request includes unsupported keyword %s", key)
		}
	}
}

// TestNameSession_CompactionRefreshUsesChangeSchema pins the compaction
// refresh request shape: a title already exists, so the model answers whether
// the goal changed rather than being forced to emit a replacement title. The
// schema must accept an empty replacement name.
func TestNameSession_CompactionRefreshUsesChangeSchema(t *testing.T) {
	t.Parallel()
	client := inferenceClient(func(req llm.Request) llm.Response {
		if req.ResponseFormat == nil || req.ResponseFormat.Type != "json_schema" {
			t.Fatalf("ResponseFormat = %#v, want json_schema", req.ResponseFormat)
		}
		props, _ := req.ResponseFormat.JSONSchema["properties"].(map[string]any)
		changed, _ := props["changed"].(map[string]any)
		if changed == nil || changed["type"] != "boolean" {
			t.Fatalf("changed property = %#v, want a boolean", changed)
		}
		checkNameProperty(t, props)
		if !requiredFieldsAre(req.ResponseFormat.JSONSchema, "changed", "name") {
			t.Fatalf("required = %#v, want changed and name", req.ResponseFormat.JSONSchema["required"])
		}
		return llm.Response{Message: llm.Assistant(`{"changed":true,"name":"New Overarching Goal"}`)}
	})

	got, err := Infer(context.Background(), client, provider.NewOpenAIProfile("gpt-5.2"), SourceCompaction, "[CONTEXT SUMMARY] new direction", "Old Title", noNamerSleep)
	if err != nil {
		t.Fatalf("Infer: %v", err)
	}
	if got.Unchanged {
		t.Fatal("Unchanged = true, want the replacement title applied")
	}
	if got.Name != "New Overarching Goal" {
		t.Fatalf("Name = %q, want New Overarching Goal", got.Name)
	}
}

// TestNameSession_CompactionRefreshPreservesTitleWhenUnchanged pins the
// preserve-by-default contract: only a genuinely changed goal replaces an
// existing title. A missing/false changed flag, an empty replacement, and a
// case-insensitive repetition of the current title all report Unchanged
// without an error or a replacement name.
func TestNameSession_CompactionRefreshPreservesTitleWhenUnchanged(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		response string
	}{
		{name: "changed false empty name", response: `{"changed":false,"name":""}`},
		{name: "changed false drifted name", response: `{"changed":false,"name":"Some Drift"}`},
		{name: "changed true empty name", response: `{"changed":true,"name":""}`},
		{name: "changed true same title", response: `{"changed":true,"name":"  fix parser crashes  "}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := inferenceClient(func(llm.Request) llm.Response {
				return llm.Response{Message: llm.Assistant(tc.response)}
			})

			got, err := Infer(context.Background(), client, provider.NewOpenAIProfile("gpt-5.2"), SourceCompaction, "[CONTEXT SUMMARY] continued work", "Fix Parser Crashes", noNamerSleep)
			if err != nil {
				t.Fatalf("Infer: %v", err)
			}
			if !got.Unchanged {
				t.Fatalf("Unchanged = false, want the existing title preserved")
			}
			if got.Name != "" {
				t.Fatalf("Name = %q, want empty on an unchanged result", got.Name)
			}
			if got.Source != SourceCompaction {
				t.Fatalf("Source = %q, want compaction", got.Source)
			}
		})
	}
}

// TestNameSession_CompactionWithoutTitleUsesInitialSchema pins the fallback:
// when compaction naming runs before any title exists (initial naming never
// succeeded), it uses the first-time schema and sets the title normally.
func TestNameSession_CompactionWithoutTitleUsesInitialSchema(t *testing.T) {
	t.Parallel()
	client := inferenceClient(func(req llm.Request) llm.Response {
		if req.ResponseFormat == nil || req.ResponseFormat.JSONSchema == nil {
			t.Fatalf("ResponseFormat = %#v, want a json schema", req.ResponseFormat)
		}
		props, _ := req.ResponseFormat.JSONSchema["properties"].(map[string]any)
		if _, ok := props["changed"]; ok {
			t.Fatalf("first-time naming schema = %#v, want no changed flag", props)
		}
		checkNameProperty(t, props)
		if !requiredFieldsAre(req.ResponseFormat.JSONSchema, "name") {
			t.Fatalf("required = %#v, want name", req.ResponseFormat.JSONSchema["required"])
		}
		return llm.Response{Message: llm.Assistant(`{"name":"Fresh Title"}`)}
	})

	got, err := Infer(context.Background(), client, provider.NewOpenAIProfile("gpt-5.2"), SourceCompaction, "[CONTEXT SUMMARY] fresh work", "", noNamerSleep)
	if err != nil {
		t.Fatalf("Infer: %v", err)
	}
	if got.Unchanged {
		t.Fatal("Unchanged = true, want the first title applied")
	}
	if got.Name != "Fresh Title" {
		t.Fatalf("Name = %q, want Fresh Title", got.Name)
	}
}

func requiredFieldsAre(schema map[string]any, want ...string) bool {
	fields, _ := schema["required"].([]string)
	return slices.Equal(fields, want)
}

func TestW2Tail_nameSession_Guards(t *testing.T) {
	t.Parallel()
	profile := provider.NewOpenAIProfile("gpt-5.2")

	if _, err := Infer(context.Background(), nil, profile, SourcePrompt, "text", "", noNamerSleep); err == nil {
		t.Errorf("nil client should error")
	}
	if _, err := Infer(context.Background(), llm.NewClient(), nil, SourcePrompt, "text", "", noNamerSleep); err == nil {
		t.Errorf("nil profile should error")
	}
}

func TestW2Tail_nameSession_LLMErrorWrapped(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	failure := llm.ErrorFromHTTPStatus("openai", 400, "provider boom", nil, nil)
	client.Register(&agenttest.ScriptedAdapter{Provider: "openai", FaultResponder: func(llm.Request) error { return failure }})
	_, err := Infer(context.Background(), client, provider.NewOpenAIProfile("gpt-5.2"), SourcePrompt, "do a thing", "", noNamerSleep)
	if !errors.Is(errors.Unwrap(err), failure) {
		t.Fatalf("Infer error = %v, want wrapped provider error", err)
	}
}

func TestW2Tail_nameSession_EmptyNameAfterSanitize(t *testing.T) {
	t.Parallel()
	client := inferenceClient(func(req llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant(`{"name":"   "}`)}
	})
	_, err := Infer(context.Background(), client, provider.NewOpenAIProfile("gpt-5.2"), SourceCompaction, "summary text", "", noNamerSleep)
	if err == nil {
		t.Fatalf("expected empty-name error after sanitize")
	}
}

func TestSessionNamerModel_NilProfile(t *testing.T) {
	t.Parallel()
	if got := sessionNamerModel(nil); got != "" {
		t.Fatalf("expected empty for nil profile, got %q", got)
	}
}

func TestConfiguredSessionNamerModel_NilProfile(t *testing.T) {
	t.Parallel()
	if got := configuredSessionNamerModel(nil); got != "" {
		t.Fatalf("expected empty for nil profile, got %q", got)
	}
}

func TestSessionNamerEnabled_NilProfile(t *testing.T) {
	t.Parallel()
	if Enabled(nil) {
		t.Fatal("expected false for nil profile")
	}
}

func TestS2Cov_SessionNamerModelGuards(t *testing.T) {
	t.Parallel()
	// Nil profile: every accessor returns the empty / disabled value.
	if Enabled(nil) {
		t.Fatal("nil profile should not enable the namer")
	}
	if got := sessionNamerModel(nil); got != "" {
		t.Fatalf("sessionNamerModel(nil) = %q, want empty", got)
	}
	if got := configuredSessionNamerModel(nil); got != "" {
		t.Fatalf("configuredSessionNamerModel(nil) = %q, want empty", got)
	}
	// A profile with no configured cheap model falls back to the active model.
	p := provider.NewOpenAIProfile("gpt-5.2")
	if got := sessionNamerModel(p); got != "gpt-5.2" {
		t.Fatalf("sessionNamerModel = %q, want gpt-5.2 fallback", got)
	}
}
