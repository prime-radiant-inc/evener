package model_test

import (
	"context"
	"maps"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/sessiontest"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

func TestMain(m *testing.M) { sessiontest.Main(m) }

// The session also enumerates instances other than the selected one. Keep
// every listing at the provider boundary, including implicit local instances.
func modelClient(t *testing.T, extra map[string]registry.Provider) *llm.Client {
	t.Helper()
	instances := map[string]registry.Provider{
		"openai":     {APIKey: "test"},
		"anthropic":  {APIKey: "test"},
		"openrouter": {APIKey: "test"},
		"minimax":    {APIKey: "test"},
		"ollama":     {},
	}
	maps.Copy(instances, extra)
	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()), registry.WithInstances(instances),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
	)
	if err != nil {
		t.Fatal(err)
	}
	client := llm.NewClient(llm.WithRegistry(r))
	for _, inst := range r.Instances() {
		client.Register(&agenttest.FakeAdapter{Provider: inst.Name})
	}
	return client
}

func resolveProfile(client *llm.Client) func(string) (*provider.Profile, error) {
	return func(ref string) (*provider.Profile, error) {
		return provider.Resolve(client.Registry(), ref)
	}
}

func newSession(t *testing.T, client *llm.Client, profile *provider.Profile, cfg agent.SessionConfig) *agent.Session {
	t.Helper()
	s, err := agent.NewSession(client, profile, execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(s.Close)
	return s
}

func selectionSession(t *testing.T, client *llm.Client, ref string) *agent.Session {
	t.Helper()
	resolve := resolveProfile(client)
	profile, err := resolve(ref)
	if err != nil {
		t.Fatalf("resolve %q: %v", ref, err)
	}
	return newSession(t, client, profile, agent.SessionConfig{ResolveProfile: resolve, MaxSubagentDepth: 1})
}

func switchModel(t *testing.T, s *agent.Session, instance, model, wantID, wantModel string) {
	t.Helper()
	if err := s.SetModel(instance, model); err != nil {
		t.Fatalf("SetModel(%q, %q): %v", instance, model, err)
	}
	if got := s.Profile(); got.ID() != wantID || got.Model() != wantModel {
		t.Fatalf("profile = %s/%s, want %s/%s", got.ID(), got.Model(), wantID, wantModel)
	}
}

func registerListing(client *llm.Client, instance string, ids ...string) (*agenttest.FakeAdapter, *atomic.Int64) {
	var calls atomic.Int64
	adapter := &agenttest.FakeAdapter{Provider: instance, LiveModelsFunc: func(context.Context) ([]registry.Model, error) {
		calls.Add(1)
		models := make([]registry.Model, len(ids))
		for i, id := range ids {
			models[i] = registry.Model{ID: id}
		}
		return models, nil
	}}
	client.Register(adapter)
	return adapter, &calls
}

// Background naming must not consume a turn's scripted provider response.
func turnSession(t *testing.T, client *llm.Client, model string, cfg agent.SessionConfig) *agent.Session {
	t.Helper()
	profile := provider.WithCheapModel(provider.NewOpenAIProfile(model), agenttest.RegisterSessionNamer(client))
	return newSession(t, client, profile, cfg)
}

// Resolve the saved selection the way the caller does before restoring.
func restoreSession(t *testing.T, client *llm.Client, meta schema.SessionMeta, cfg agent.RestoreSessionConfig) *agent.Session {
	t.Helper()
	profile, err := provider.Resolve(client.Registry(), meta.ProfileID+"/"+meta.Model)
	if err != nil {
		t.Fatalf("resolve saved model: %v", err)
	}
	s, err := agent.RestoreSessionFromMetaWithConfig(client, profile, execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, cfg)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	t.Cleanup(s.Close)
	return s
}

func savedMeta(t *testing.T, s *agent.Session, dir string) schema.SessionMeta {
	t.Helper()
	meta, err := schema.LoadSessionMeta(dir, s.ID())
	if err != nil {
		t.Errorf("LoadSessionMeta: %v", err)
	}
	return meta
}
