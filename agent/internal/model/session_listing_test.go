package model_test

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

func modelRefusal(t *testing.T, err error, instance, model string) *llm.ModelNotAvailableError {
	t.Helper()
	var refusal *llm.ModelNotAvailableError
	if !errors.As(err, &refusal) || refusal.Instance != instance || refusal.Model != model {
		t.Fatalf("error = %T %v, want a refusal for %s/%s", err, err, instance, model)
	}
	return refusal
}

func TestSetModel_UnknownModelOnEnumerableInstance_Rejected(t *testing.T) {
	t.Parallel()
	client := modelClient(t, nil)
	registerListing(client, "anthropic", "claude-opus-4-6")
	s := selectionSession(t, client, "openai/gpt-5.4")
	refusal := modelRefusal(t, s.SetModel("", "anthropic/not-a-real-model"), "anthropic", "not-a-real-model")
	if !slices.Contains(refusal.Available, "claude-opus-4-6") {
		t.Fatalf("available models = %v, want the live alternative claude-opus-4-6", refusal.Available)
	}
}

func TestSetModel_NonEnumerableInstance_AcceptsUnlistedModel(t *testing.T) {
	t.Parallel()
	s := selectionSession(t, modelClient(t, nil), "openai/gpt-5.4")
	switchModel(t, s, "", "anthropic/whatever-unlisted-model", "anthropic", "whatever-unlisted-model")
}

func TestSetModel_UnusableListing_AcceptsUnlistedModel(t *testing.T) {
	t.Parallel()
	client := modelClient(t, nil)
	registerListing(client, "anthropic", "text-embedding-3-small")
	s := selectionSession(t, client, "openai/gpt-5.4")
	switchModel(t, s, "", "anthropic/whatever-unlisted-model", "anthropic", "whatever-unlisted-model")
}

func TestSetModel_EnumerationFailure_FailsOpenUnconditionally(t *testing.T) {
	t.Parallel()
	client := modelClient(t, nil)
	client.Register(&agenttest.FakeAdapter{Provider: "anthropic", LiveModelsFunc: func(context.Context) ([]registry.Model, error) {
		return nil, errors.New("401 unauthorized: invalid api key")
	}})
	s := selectionSession(t, client, "openai/gpt-5.4")
	switchModel(t, s, "", "anthropic/claude-opus-4-6", "anthropic", "claude-opus-4-6")
}

// A roster miss must suggest the configured alternative without going back
// to that provider for a listing, even for a refusal during early resolution.
func checkCodexSwitch(t *testing.T, instance, model string) {
	t.Helper()
	client := modelClient(t, map[string]registry.Provider{
		"altsrc": {Base: "openai", APIKey: "k", Models: map[string]registry.Model{"altsrc-only-model": {}}},
	})
	var calls atomic.Int64
	client.Register(&agenttest.FakeAdapter{Provider: "altsrc", LiveModelsFunc: func(context.Context) ([]registry.Model, error) {
		calls.Add(1)
		return nil, errors.New("no listing")
	}})
	s := selectionSession(t, client, "anthropic/claude-opus-4-6")
	baseline := calls.Load()
	err := s.SetModel(instance, model)
	if !errors.Is(err, registry.ErrCodexModelNotListed) {
		t.Fatalf("error = %v, want the Codex roster sentinel", err)
	}
	refusal := modelRefusal(t, err, "openai-codex", "altsrc-only-model")
	if want := []string{"altsrc"}; !slices.Equal(refusal.Alternatives, want) {
		t.Fatalf("alternatives = %v, want %v", refusal.Alternatives, want)
	}
	if got := calls.Load() - baseline; got != 0 {
		t.Fatalf("switch listing attempts = %d, want 0", got)
	}
}

func TestSetModelCodexRosterMissNamesAlternatives(t *testing.T) {
	t.Parallel()
	checkCodexSwitch(t, "openai-codex", "altsrc-only-model")
}

func TestSetModelQualifiedRefCodexRosterMissNamesAlternatives(t *testing.T) {
	t.Parallel()
	checkCodexSwitch(t, "", "openai-codex/altsrc-only-model")
}

// Both metadata and membership must use the same listing, even if the
// provider's catalog changes during the switch.
func TestSessionSetModelListsExactlyOnce(t *testing.T) {
	t.Parallel()
	client := modelClient(t, nil)
	_, calls := registerListing(client, "openai", "gpt-5.4", "gpt-5.5")
	s := newSession(t, client, provider.NewOpenAIProfile("gpt-5.4"), agent.SessionConfig{})
	baseline := calls.Load()
	switchModel(t, s, "", "gpt-5.5", "openai", "gpt-5.5")
	if got := calls.Load() - baseline; got != 1 {
		t.Fatalf("live listings during SetModel = %d, want 1", got)
	}
}

func TestNewSession_RejectsModelAbsentFromEnumerableInstance(t *testing.T) {
	t.Parallel()
	client := modelClient(t, nil)
	registerListing(client, "openai", "gpt-5.5")
	s, err := agent.NewSession(client, provider.NewOpenAIProfile("gpt-5.9-does-not-exist"), execenv.NewLocalExecutionEnvironment(t.TempDir()), agent.SessionConfig{})
	if s != nil {
		s.Close()
		t.Fatal("NewSession accepted a model absent from the live list")
	}
	refusal := modelRefusal(t, err, "openai", "gpt-5.9-does-not-exist")
	if !slices.Contains(refusal.Available, "gpt-5.5") {
		t.Fatalf("available models = %v, want the live alternative gpt-5.5", refusal.Available)
	}
}

func TestNewSession_EnumerationFailure_FailsOpen(t *testing.T) {
	t.Parallel()
	client, _ := agenttest.OpenAIClient()
	s := newSession(t, client, provider.NewOpenAIProfile("gpt-5.9-does-not-exist"), agent.SessionConfig{})
	if got := s.Profile().Model(); got != "gpt-5.9-does-not-exist" {
		t.Fatalf("model = %q, want the unlisted launch model", got)
	}
}

// Applying the queued pick must reuse the listing from the pick-time preflight.
func TestQueuedMidTurnSwitchEnumeratesTheLiveListingOnce(t *testing.T) {
	client := modelClient(t, nil)
	adapter, calls := registerListing(client, "openai", "gpt-5.2", "gpt-5.4")
	s := turnSession(t, client, "gpt-5.2", agent.SessionConfig{StateDir: t.TempDir(), MaxSubagentDepth: 1})
	adapter.SetSteps([]func(llm.Request) llm.Response{func(llm.Request) llm.Response {
		if err := s.SetModel("", "gpt-5.4"); err != nil {
			t.Errorf("mid-turn SetModel: %v", err)
		}
		return agenttest.FinalResponse("first turn done")
	}})
	baseline := calls.Load()
	if _, err := s.ProcessInput(t.Context(), "run one turn and pick mid-turn", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := calls.Load() - baseline; got != 1 {
		t.Fatalf("live listings for the queued switch = %d, want 1", got)
	}
	if got := s.Profile().Model(); got != "gpt-5.4" {
		t.Fatalf("model after the boundary = %q, want gpt-5.4", got)
	}
}
