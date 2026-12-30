package model_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func TestSetModel_CrashRestore_SwitchedModelSurvives(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	client := modelClient(t, nil)
	s := newSession(t, client, provider.NewOpenAIProfile("gpt-5.4"), agent.SessionConfig{StateDir: dir})
	switchModel(t, s, "", "gpt-4.1-mini", "openai", "gpt-4.1-mini")
	s.Close()
	meta := savedMeta(t, s, dir)
	if meta.Model != "gpt-4.1-mini" {
		t.Fatalf("flushed meta.Model = %q, want gpt-4.1-mini", meta.Model)
	}
	restored := restoreSession(t, client, meta, agent.RestoreSessionConfig{StateDir: dir})
	if got := restored.Profile().Model(); got != "gpt-4.1-mini" {
		t.Fatalf("restored profile Model() = %q, want gpt-4.1-mini", got)
	}
}

// A daemon can crash between SetModel and the next autosave.
func TestSession_SetModel_FlushesMeta(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	client, _ := agenttest.OpenAIClient()
	s := newSession(t, client, provider.NewOpenAIProfile("gpt-5.2"), agent.SessionConfig{StateDir: dir})
	switchModel(t, s, "", "gpt-5.3", "openai", "gpt-5.3")
	if got := savedMeta(t, s, dir).Model; got != "gpt-5.3" {
		t.Fatalf("meta.Model: got %q want gpt-5.3", got)
	}
}

func TestSession_SetModel_NoOpAfterClose(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	client, _ := agenttest.OpenAIClient()
	s := newSession(t, client, provider.NewOpenAIProfile("gpt-5.2"), agent.SessionConfig{StateDir: dir})
	s.Close()
	before := savedMeta(t, s, dir)
	s.SetModel("", "gpt-5.3")
	if after := savedMeta(t, s, dir); after.Model != before.Model {
		t.Fatalf("closed SetModel changed meta model: got %q want %q", after.Model, before.Model)
	}
	if got := s.Meta().Model; got != before.Model {
		t.Fatalf("closed SetModel changed in-memory model: got %q want %q", got, before.Model)
	}
}

func TestSession_SetModel_TakesEffectOnNextCall(t *testing.T) {
	t.Parallel()
	step := func(llm.Request) llm.Response { return agenttest.FinalResponse("ok") }
	client, adapter := agenttest.OpenAIClient(agenttest.RepeatSteps(step, 2)...)
	s := turnSession(t, client, "test-model", agent.SessionConfig{})
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if _, err := s.ProcessInput(ctx, "first", nil); err != nil {
		t.Fatal(err)
	}
	if first := adapter.Requests(); len(first) != 1 || first[0].Provider != "openai" || first[0].Model != "test-model" {
		t.Fatal("expected one request on openai/test-model before the switch")
	}
	switchModel(t, s, "", "new-model", "openai", "new-model")
	if _, err := s.ProcessInput(ctx, "second", nil); err != nil {
		t.Fatal(err)
	}
	if requests := adapter.Requests(); len(requests) != 2 || requests[1].Provider != "openai" || requests[1].Model != "new-model" {
		t.Fatal("expected the second request on openai/new-model")
	}
}

func pickSession(t *testing.T, dir string, step func(llm.Request) llm.Response) *agent.Session {
	t.Helper()
	client := modelClient(t, nil)
	adapter := &agenttest.FakeAdapter{Provider: "openai"}
	adapter.SetSteps([]func(llm.Request) llm.Response{step})
	client.Register(adapter)
	return turnSession(t, client, "gpt-5.4", agent.SessionConfig{
		StateDir: dir, MaxSubagentDepth: 1, ResolveProfile: resolveProfile(client),
		ModelFallbacks: []string{"openai/gpt-4.1-mini"},
	})
}

// Saving an accepted pick must not change what the in-flight turn reports.
func TestAcceptedMidTurnPickIsSavedBeforeItsBoundary(t *testing.T) {
	dir := t.TempDir()
	var s *agent.Session
	var atCrash schema.SessionMeta
	s = pickSession(t, dir, func(llm.Request) llm.Response {
		if err := s.SetModel("anthropic", "claude-opus-4-6"); err != nil {
			t.Errorf("mid-turn SetModel: %v", err)
		}
		atCrash = savedMeta(t, s, dir)
		if atCrash.ProfileID != "anthropic" || atCrash.Model != "claude-opus-4-6" {
			t.Errorf("saved model after the accepted pick = %s/%s", atCrash.ProfileID, atCrash.Model)
		}
		if got := s.Profile().Model(); got != "gpt-5.4" {
			t.Errorf("the running turn's model became %q", got)
		}
		if got := s.Meta().Model; got != "gpt-5.4" {
			t.Errorf("live metadata names %q while gpt-5.4 runs", got)
		}
		return agenttest.FinalResponse("done")
	})
	if _, err := s.ProcessInput(t.Context(), "go", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	picked, err := provider.Resolve(s.Client().Registry(), "anthropic/claude-opus-4-6")
	if err != nil {
		t.Fatal(err)
	}
	if window := picked.ContextWindowSize(); atCrash.ContextWindow != window {
		t.Errorf("saved context window = %d, want the picked model's %d", atCrash.ContextWindow, window)
	}
	// A fallback from the previous surface would prevent this restore.
	restored := restoreSession(t, s.Client(), atCrash, agent.RestoreSessionConfig{
		StateDir: t.TempDir(), ResolveProfile: resolveProfile(s.Client()),
	})
	if got := restored.Profile().Model(); got != "claude-opus-4-6" {
		t.Fatalf("restored model = %q", got)
	}
}

// The newest pick owns the saved model, the running one included.
func TestReturnToTheRunningModelBeforeTheBoundaryIsSaved(t *testing.T) {
	dir := t.TempDir()
	var s *agent.Session
	s = pickSession(t, dir, func(llm.Request) llm.Response {
		if err := s.SetModel("anthropic", "claude-opus-4-6"); err != nil {
			t.Errorf("mid-turn SetModel: %v", err)
		}
		if err := s.SetModel("openai", "gpt-5.4"); err != nil {
			t.Errorf("return to the running model: %v", err)
		}
		meta := savedMeta(t, s, dir)
		if meta.ProfileID != "openai" || meta.Model != "gpt-5.4" || !slices.Equal(meta.Config.ModelFallbacks, []string{"openai/gpt-4.1-mini"}) {
			t.Errorf("saved %s/%s with fallbacks %v after returning to the running model", meta.ProfileID, meta.Model, meta.Config.ModelFallbacks)
		}
		return agenttest.FinalResponse("done")
	})
	if _, err := s.ProcessInput(t.Context(), "go", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if meta := savedMeta(t, s, dir); meta.ProfileID != "openai" || meta.Model != "gpt-5.4" {
		t.Fatalf("saved model after the boundary = %s/%s", meta.ProfileID, meta.Model)
	}
}
