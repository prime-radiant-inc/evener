package model_test

import (
	"errors"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/execsupport/valueexpr"
	"primeradiant.com/evener/llm/registry"
)

func TestSetModel_UnknownInstance_ReturnsErrorAndLeavesProfileUnchanged(t *testing.T) {
	t.Parallel()
	client := modelClient(t, nil)
	var refusal error
	s := newSession(t, client, provider.NewOpenAIProfile("gpt-5.4"), agent.SessionConfig{
		ResolveProfile: func(ref string) (*provider.Profile, error) {
			p, err := provider.Resolve(client.Registry(), ref)
			refusal = err
			return p, err
		},
	})
	before := s.Profile()
	// Return the registry's own refusal, including its configured choices.
	if err := s.SetModel("", "bogus/some-model"); !errors.Is(err, registry.ErrUnknownInstance) || !errors.Is(err, refusal) {
		t.Fatalf("SetModel = %v, want registry refusal %v", err, refusal)
	}
	if after := s.Profile(); after.ID() != before.ID() || after.Model() != before.Model() {
		t.Fatalf("profile changed after failed SetModel: before=%s/%s after=%s/%s",
			before.ID(), before.Model(), after.ID(), after.Model())
	}
}

func TestSetModel_SameProvider_ReturnsNilAndChangesModel(t *testing.T) {
	t.Parallel()
	client, _ := agenttest.OpenAIClient()
	s := newSession(t, client, provider.NewOpenAIProfile("gpt-5.4"), agent.SessionConfig{})
	switchModel(t, s, "", "gpt-4.1-mini", "openai", "gpt-4.1-mini")
}

func TestSetModel_CrossProvider_ReturnsNilAndSwapsProfileID(t *testing.T) {
	t.Parallel()
	s := selectionSession(t, modelClient(t, nil), "openai/gpt-5.4")
	switchModel(t, s, "", "anthropic/claude-opus-4-6", "anthropic", "claude-opus-4-6")
}

func TestSetModel_CrossProvider_SwapsProfileAndPreservesOverride(t *testing.T) {
	t.Parallel()
	client := modelClient(t, nil)
	profile, err := provider.WithCommunicateOutputSchema(provider.NewOpenAIProfile("gpt-5.4"), map[string]any{
		"type":       "object",
		"properties": map[string]any{"my_field": map[string]any{"type": "string"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	s := newSession(t, client, profile, agent.SessionConfig{ResolveProfile: resolveProfile(client)})
	if got := s.Profile().ID(); got != "openai" {
		t.Fatalf("initial profile ID = %q, want openai", got)
	}
	switchModel(t, s, "", "anthropic/claude-opus-4-6", "anthropic", "claude-opus-4-6")
	if got := s.Profile().Surface(); got != registry.SurfaceAnthropic {
		t.Fatalf("Surface = %q, want anthropic", got)
	}
	for _, tool := range s.Profile().ToolDefinitions() {
		if tool.Name != "communicate" {
			continue
		}
		props, _ := tool.Parameters["properties"].(map[string]any)
		output, _ := props["output"].(map[string]any)
		outProps, _ := output["properties"].(map[string]any)
		if _, ok := outProps["my_field"]; !ok {
			t.Error("custom output schema missing after switch")
		}
		return
	}
	t.Fatal("communicate tool not found in switched profile")
}

func TestSetModel_CrossProvider_PreservesConfiguredCheapRoute(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, cheapRef, wantProvider string
	}{
		{"relative route", "gpt-5-mini", "anthropic"},
		{"qualified route", "openai/gpt-5-mini", "openai"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			client := modelClient(t, nil)
			resolve := resolveProfile(client)
			profile := provider.WithCheapModel(provider.NewOpenAIProfile("gpt-5.4"), tc.cheapRef)
			s := newSession(t, client, profile, agent.SessionConfig{ResolveProfile: resolve, StateDir: stateDir})
			switchModel(t, s, "", "anthropic/claude-opus-4-6", "anthropic", "claude-opus-4-6")
			if got := s.Profile().CheapModelRefString(); got != tc.cheapRef {
				t.Fatalf("CheapModelRefString() = %q, want %q", got, tc.cheapRef)
			}
			if id, model := s.Profile().CheapModelRef(); id != tc.wantProvider || model != "gpt-5-mini" {
				t.Fatalf("CheapModelRef() = %s/%s, want %s/gpt-5-mini", id, model, tc.wantProvider)
			}
			meta := savedMeta(t, s, stateDir)
			if meta.CheapModel != tc.cheapRef {
				t.Fatalf("persisted CheapModel = %q, want %q", meta.CheapModel, tc.cheapRef)
			}
			s.Close()
			restored := restoreSession(t, client, meta, agent.RestoreSessionConfig{StateDir: stateDir, ResolveProfile: resolve})
			if id, model := restored.Profile().CheapModelRef(); id != tc.wantProvider || model != "gpt-5-mini" {
				t.Fatalf("restored CheapModelRef() = %s/%s, want %s/gpt-5-mini", id, model, tc.wantProvider)
			}
		})
	}
}

func TestSetModel_CrossProvider_WithoutResolver_NoSwap(t *testing.T) {
	t.Parallel()
	client, _ := agenttest.OpenAIClient()
	s := newSession(t, client, provider.NewOpenAIProfile("gpt-5.4"), agent.SessionConfig{})
	switchModel(t, s, "", "openai/gpt-4.1-mini", "openai", "gpt-4.1-mini")
}

func TestSetModel_SameProvider_WithResolver_UsesWithModel(t *testing.T) {
	t.Parallel()
	client := modelClient(t, nil)
	s := newSession(t, client, provider.NewOpenAIProfile("gpt-5.4"), agent.SessionConfig{
		ResolveProfile: func(ref string) (*provider.Profile, error) {
			t.Errorf("unexpected resolver call for %q", ref)
			return provider.Resolve(client.Registry(), ref)
		},
	})
	switchModel(t, s, "", "openai/gpt-4.1-mini", "openai", "gpt-4.1-mini")
}

func TestSetModel_CrossProvider(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, base, ref, wantID, wantModel string
	}{
		{"ToOllama", "openai/gpt-5.4", "ollama/llama3.1:8b", "ollama", "llama3.1:8b"},
		{"FromAnthropicToOllama", "anthropic/claude-opus-4-6", "ollama/qwen2.5-coder:7b", "ollama", "qwen2.5-coder:7b"},
		{"ToMiniMax", "openai/gpt-5.2", "minimax/MiniMax-M2.7", "minimax", "MiniMax-M2.7"},
		{"FromMiniMax", "minimax/MiniMax-M2.7", "anthropic/claude-opus-4-6", "anthropic", "claude-opus-4-6"},
		{"FromOpenRouterToOllama", "openrouter/anthropic/claude-3-haiku-20240307", "ollama/llama3.1", "ollama", "llama3.1"},
		{"ToAnthropicFromOpenAI", "openai/gpt-5.4", "anthropic/claude-opus-4-6", "anthropic", "claude-opus-4-6"},
		{"FromAnthropicToOpenAI", "anthropic/claude-opus-4-6", "openai/gpt-5.4-mini", "openai", "gpt-5.4-mini"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := selectionSession(t, modelClient(t, nil), tc.base)
			switchModel(t, s, "", tc.ref, tc.wantID, tc.wantModel)
		})
	}
}

func TestSetModel_CrossProvider_ToOllama_WithCatalog(t *testing.T) {
	t.Parallel()
	client := modelClient(t, nil)
	s := selectionSession(t, client, "openai/gpt-5.4")
	switchModel(t, s, "", "ollama/llama3.1", "ollama", "llama3.1")
	row, err := provider.Resolve(client.Registry(), "ollama/llama3.1")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := s.Profile().ContextWindowSize(), row.ContextWindowSize(); got != want {
		t.Fatalf("ContextWindowSize() = %d, want the registry's %d", got, want)
	}
}

func TestSetModel_CrossProvider_ToOpenRouter_PreservesSlashModel(t *testing.T) {
	t.Parallel()
	s := selectionSession(t, modelClient(t, nil), "openai/gpt-5.4")
	switchModel(t, s, "", "openrouter/anthropic/claude-3-haiku-20240307", "openrouter", "anthropic/claude-3-haiku-20240307")
	if got := s.Profile().ContextWindowSize(); got != 200000 {
		t.Fatalf("ContextWindowSize() = %d, want 200000", got)
	}
}

// The joined ref cannot distinguish the direct Anthropic row from an
// OpenRouter id. Passing a provider explicitly must settle that ambiguity.
func TestSetModel_ExplicitProviderDecidesTheInstance(t *testing.T) {
	t.Parallel()
	const (
		anthropicModel  = "claude-opus-5"
		openRouterModel = "anthropic/claude-opus-5"
	)
	for _, tc := range []struct {
		name, base, instance, model, wantID string
	}{
		{"explicit Anthropic leaves OpenRouter for the direct row", "openrouter/" + openRouterModel, "anthropic", anthropicModel, "anthropic"},
		{"explicit OpenRouter leaves Anthropic for the namespaced row", "anthropic/" + anthropicModel, "openrouter", openRouterModel, "openrouter"},
		{"omitted provider keeps the namespaced id on the current instance", "openrouter/openai/gpt-5.2", "", openRouterModel, "openrouter"},
		{"omitted provider keeps an unnamespaced id on the current instance", "anthropic/claude-sonnet-5", "", anthropicModel, "anthropic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := selectionSession(t, modelClient(t, nil), tc.base)
			switchModel(t, s, tc.instance, tc.model, tc.wantID, tc.model)
		})
	}
}

// Priming a namespaced OpenRouter id must not resolve a cold credential
// command for the instance whose name happens to match its first segment.
func TestSetModel_NamespacedModelDoesNotMintAnotherInstance(t *testing.T) {
	oldRunCommand := valueexpr.RunCommand
	runs := 0
	valueexpr.RunCommand = func(string, []string) (string, error) {
		runs++
		return "minted", nil
	}
	t.Cleanup(func() { valueexpr.RunCommand = oldRunCommand })

	client := modelClient(t, map[string]registry.Provider{
		"openrouter": {
			Base: "openai-compatible", Protocol: registry.ProtocolOpenAIChat,
			Models: map[string]registry.Model{"anthropic/claude-opus-5": {}},
		},
		"anthropic": {Base: "anthropic", APIKey: "$(anthropic-mint)"},
	})
	registerListing(client, "openrouter", "anthropic/claude-opus-5")
	s := selectionSession(t, client, "openrouter/anthropic/claude-opus-5")
	switchModel(t, s, "", "anthropic/claude-opus-5", "openrouter", "anthropic/claude-opus-5")
	if runs != 0 {
		t.Fatalf("the switch minted %d credential command(s) from another instance", runs)
	}
}
