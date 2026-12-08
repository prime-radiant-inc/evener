package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/liveeval"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/internal/credentials"
	"primeradiant.com/evener/llm"
	_ "primeradiant.com/evener/llm/providers/all"
	"primeradiant.com/evener/llm/registry"
)

func TestLiveGeminiManagerToolSchemas(t *testing.T) {
	if !liveeval.Enabled(os.Getenv(liveeval.OptInEnv)) {
		t.Skipf("set %s=1 to run live Gemini Manager tool schema validation", liveeval.OptInEnv)
	}
	targetRef := strings.TrimSpace(os.Getenv("EVENER_LIVE_GEMINI_REF"))
	if targetRef == "" {
		targetRef = "vertex-arc/gemini-4-neon"
	}
	providersConfig, authPath, err := memoryEvalDiscover()
	if err != nil {
		t.Skipf("live provider sources unavailable: %v", err)
	}
	home, _ := os.UserHomeDir()
	credStore, err := credentials.LoadStore(skillsLiveCredentialsPath(home, providersConfig))
	if err != nil {
		t.Fatalf("credentials.LoadStore: %v", err)
	}
	stateRoot := filepath.Dir(filepath.Dir(authPath))
	r, err := registry.Load(
		registry.WithConfigPath(providersConfig),
		registry.WithCredentials(skillsLiveCredentialSource{store: credStore}),
		registry.WithStateRoot(stateRoot),
	)
	if err != nil {
		t.Fatalf("registry.Load: %v", err)
	}
	res, err := r.Resolve(targetRef)
	if err != nil {
		t.Skipf("cannot resolve %s: %v", targetRef, err)
	}
	prof, err := provider.Resolve(r, targetRef)
	if err != nil {
		t.Fatalf("provider.Resolve(%s): %v", targetRef, err)
	}
	liveClient := llm.NewClient(llm.WithRegistry(r), llm.WithClientStateDir(stateRoot))
	cfg := SessionConfig{StateDir: t.TempDir(), Manager: true}
	cfg.testOnly = sharingHostProbe(cfg.testOnly)
	sess, err := NewSession(liveClient, withTestSessionNamer(liveClient, prof), execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	tools := sess.ToolDefinitions()
	seen := make(map[string]bool, len(tools))
	for _, td := range tools {
		seen[td.Name] = true
	}
	for _, name := range managerComposedSchemaNames {
		if !seen[name] {
			t.Fatalf("Manager session ToolDefinitions missing %q", name)
		}
	}

	send := func(t *testing.T, catalog []llm.ToolDefinition) error {
		t.Helper()
		// TRIPWIRE: live network requests settle in ~3-10s; 90s bounds hung streams only.
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		maxTok := 32
		liveReq := llm.Request{
			Provider:  res.Instance,
			Model:     res.ModelID,
			MaxTokens: &maxTok,
			Tools:     catalog,
			Messages:  []llm.Message{llm.User("Reply with the single word ok. Do not call any tool.")},
		}
		stream, err := liveClient.Stream(ctx, liveReq)
		if err != nil {
			return err
		}
		var streamErr error
		for ev := range stream.Events() {
			if ev.Type == llm.StreamEventError {
				streamErr = ev.Err
			}
		}
		if closeErr := stream.Close(); closeErr != nil && streamErr == nil {
			streamErr = closeErr
		}
		return streamErr
	}

	t.Run("all_tools", func(t *testing.T) {
		t.Parallel()
		if err := send(t, tools); err != nil {
			t.Errorf("all tools (%d) rejected by %s: %v", len(tools), targetRef, err)
		}
	})

	t.Run("hub_only/delegate_send", func(t *testing.T) {
		t.Parallel()
		td, tdErr := managerSendDefinition(tool.DefDelegateSendNamed(tool.DefaultResultToolName), false)
		if tdErr != nil {
			t.Fatalf("compose hub-only delegate_send: %v", tdErr)
		}
		if err := send(t, []llm.ToolDefinition{td}); err != nil {
			t.Errorf("hub-only delegate_send rejected by %s: %v", targetRef, err)
		}
	})

	t.Run("third_party_inherited_combinators", func(t *testing.T) {
		t.Parallel()
		strictFalse := false
		td := llm.ToolDefinition{
			Name:        "mcp_inherited_probe",
			Description: "Third-party schema with combinator-inherited and undefined required fields.",
			Strict:      &strictFalse,
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"a": map[string]any{"type": "string"},
					"b": map[string]any{"type": "string"},
				},
				"required": []any{"ghost"},
				"anyOf": []any{
					map[string]any{"type": "object", "required": []string{"a"}},
					map[string]any{"type": "object", "required": []any{"b"}},
				},
			},
		}
		if err := send(t, []llm.ToolDefinition{td}); err != nil {
			t.Errorf("third-party inherited combinator schema rejected by %s: %v", targetRef, err)
		}
	})
}
