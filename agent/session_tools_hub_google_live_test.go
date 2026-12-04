package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/liveeval"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/internal/credentials"
	"primeradiant.com/evener/llm"
	_ "primeradiant.com/evener/llm/providers/all"
	"primeradiant.com/evener/llm/registry"
)

type liveCaptureAdapter struct {
	name string
	req  llm.Request
}

func (a *liveCaptureAdapter) Name() string { return a.name }
func (a *liveCaptureAdapter) Complete(_ context.Context, req llm.Request) (llm.Response, error) {
	a.req = req
	return agenttest.FinalResponse("captured"), nil
}
func (a *liveCaptureAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func captureManagerRequestForProfile(t *testing.T, prof *provider.Profile) llm.Request {
	t.Helper()
	adapter := &liveCaptureAdapter{name: prof.ID()}
	client := llm.NewClient()
	client.Register(adapter)
	cfg := SessionConfig{StateDir: t.TempDir(), Manager: true}
	cfg.testOnly = sharingHostProbe(cfg.testOnly)
	sess, err := NewSession(client, withTestSessionNamer(client, prof), execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	sess.SetHubClient(&managerStateForUnit{})
	if _, err := sess.ProcessInput(t.Context(), "capture Manager tool definitions", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	return adapter.req
}

type liveStoreCreds struct{ store *credentials.Store }

func (s liveStoreCreds) Lookup(name string) (string, bool) {
	if s.store == nil {
		return "", false
	}
	return s.store.Get(name)
}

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
	credPath := filepath.Join(filepath.Dir(providersConfig), "credentials.toml")
	if v, ok := envvars.EVENERCredentialsConfig.LookupEnv(); ok && strings.TrimSpace(v) != "" {
		credPath = v
	}
	credStore, err := credentials.LoadStore(credPath)
	if err != nil {
		t.Fatalf("credentials.LoadStore: %v", err)
	}
	stateRoot := filepath.Dir(filepath.Dir(authPath))
	r, err := registry.Load(
		registry.WithConfigPath(providersConfig),
		registry.WithCredentials(liveStoreCreds{store: credStore}),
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
	req := captureManagerRequestForProfile(t, prof)
	liveClient := llm.NewClient(llm.WithRegistry(r), llm.WithClientStateDir(stateRoot))

	send := func(t *testing.T, tools []llm.ToolDefinition) error {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		maxTok := 32
		liveReq := llm.Request{
			Provider:  res.Instance,
			Model:     res.ModelID,
			MaxTokens: &maxTok,
			Tools:     tools,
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
		if err := send(t, req.Tools); err != nil {
			t.Errorf("all tools (%d) rejected by %s: %v", len(req.Tools), targetRef, err)
		}
	})

	t.Run("hub_only/delegate_send", func(t *testing.T) {
		t.Parallel()
		td := managerSendDefinition(tool.DefDelegateSendNamed(tool.DefaultResultToolName), false)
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
