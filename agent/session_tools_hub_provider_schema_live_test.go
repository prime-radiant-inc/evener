package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/liveeval"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/providers/tokenauth"
	"primeradiant.com/evener/llm/registry"
)

// liveCopilotGeminiRequestTimeout bounds one live model stream so a hung
// request cannot hold the opt-in gate. The route admits most requests in
// seconds, but the heaviest reasoning model queues under a burst, so the bound
// sits far above the observed admission time and is a hang guard, not a
// latency budget.
const liveCopilotGeminiRequestTimeout = 180 * time.Second

// liveCopilotGeminiModels are the Copilot models the schema defect was
// reproduced on. Both are served over Chat Completions and received the same
// tool schemas the Manager session advertises.
var liveCopilotGeminiModels = []string{"gemini-3.8-flash", "gemini-4-carbon"}

// TestManagerProviderSchemasAgainstCopilotGeminiLive proves every tool a
// Manager session advertises is accepted by Copilot's Gemini Chat Completions
// route, individually and in one request. The route rejected anyOf in a tool
// schema with HTTP 400 before the builder converted it.
//
// It needs EVENER_LIVE_TESTS=1 and the developer's own provider configuration
// and Copilot record; without the opt-in it skips. It never writes a provider
// state root: the registry and the scoped authenticator both read the paths the
// launch would use.
func TestManagerProviderSchemasAgainstCopilotGeminiLive(t *testing.T) {
	if !liveeval.Enabled(os.Getenv(liveeval.OptInEnv)) {
		t.Skipf("set %s=1 to run the live Copilot Gemini schema gate", liveeval.OptInEnv)
	}
	providersConfig, authPath, err := memoryEvalDiscover()
	if err != nil {
		t.Skipf("live user provider sources unavailable: %v", err)
	}
	stateRoot := filepath.Dir(filepath.Dir(authPath))
	reg, err := registry.Load(
		registry.WithConfigPath(providersConfig),
		registry.WithStateRoot(stateRoot),
		registry.WithCredentials(skillsLiveCredentialSource{}),
	)
	if err != nil {
		t.Fatalf("load the live registry: %v", err)
	}
	client := llm.NewClient(llm.WithRegistry(reg), llm.WithClientStateDir(stateRoot))
	ctx := llm.WithScopedAuthenticator(t.Context(), registry.AuthOAuthGitHubCopilot, tokenauth.ScopedCopilot(stateRoot))

	for _, model := range liveCopilotGeminiModels {
		ref := "github-copilot/" + model
		resolved, err := client.Resolve(ref)
		if err != nil {
			t.Fatalf("%s: resolve the live route: %v", model, err)
		}
		if resolved.Protocol != registry.ProtocolOpenAIChat {
			t.Fatalf("%s: protocol = %s, want the Chat Completions route", model, resolved.Protocol)
		}
		if !registry.BoolValue(resolved.Caps.ToolSchemaAnyOfAsOneOf) {
			t.Fatalf("%s: the resolved route does not state the anyOf rewrite", model)
		}
		prof, err := provider.Resolve(reg, ref)
		if err != nil {
			t.Fatalf("%s: provider.Resolve: %v", model, err)
		}
		cfg := SessionConfig{StateDir: t.TempDir(), Manager: true}
		cfg.testOnly = sharingHostProbe(cfg.testOnly)
		sess, err := NewSession(client, withTestSessionNamer(client, prof), execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
		if err != nil {
			t.Fatalf("%s: NewSession: %v", model, err)
		}
		t.Cleanup(sess.Close)
		tools := sess.ToolDefinitions()
		seen := make(map[string]bool, len(tools))
		for _, td := range tools {
			seen[td.Name] = true
		}
		for _, name := range managerComposedSchemaNames {
			if !seen[name] {
				t.Fatalf("%s: Manager session ToolDefinitions missing %q", model, name)
			}
		}
		t.Run(model, func(t *testing.T) {
			for _, td := range tools {
				t.Run(td.Name, func(t *testing.T) {
					liveCopilotGeminiSchemaAccepted(ctx, t, client, model, []llm.ToolDefinition{td})
				})
			}
			t.Run("all_manager_tools", func(t *testing.T) {
				liveCopilotGeminiSchemaAccepted(ctx, t, client, model, tools)
			})
		})
	}
}

// liveCopilotGeminiSchemaAccepted drives one real stream and fails on an open
// error or an in-band error event. The response content is irrelevant: the
// contract under test is that the endpoint accepts the emitted tool schemas.
func liveCopilotGeminiSchemaAccepted(parent context.Context, t *testing.T, client *llm.Client, model string, tools []llm.ToolDefinition) {
	t.Helper()
	// TRIPWIRE: a live model turn answers in seconds; this only stops a hung
	// stream from holding the opt-in gate.
	ctx, cancel := context.WithTimeout(parent, liveCopilotGeminiRequestTimeout)
	defer cancel()
	stream, err := client.Stream(ctx, llm.Request{
		Provider:  "github-copilot",
		Model:     model,
		Messages:  []llm.Message{llm.User("Call no tools. Reply with ok.")},
		Tools:     tools,
		MaxTokens: new(64),
	})
	if err != nil {
		t.Fatalf("stream open: %v", err)
	}
	defer stream.Close()
	for event := range stream.Events() {
		if event.Type == llm.StreamEventError && event.Err != nil {
			t.Fatalf("stream error: %v", event.Err)
		}
	}
}
