package agent

import (
	"context"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// newPickSession builds a persisted session on openai/gpt-5.4 that can also
// reach anthropic, whose surface differs, and glm, whose Chat protocol cannot
// carry a document the model said.
func newPickSession(t *testing.T, steps ...func(llm.Request) llm.Response) (*Session, string) {
	t.Helper()
	dir := t.TempDir()
	s := newSession(t,
		withProfile(NewOpenAIProfile("gpt-5.4")),
		withAdapter(newFakeAdapter("openai", steps...)),
		withAdapter(&fakeAdapter{name: "anthropic"}),
		withAdapter(&fakeAdapter{name: "glm"}),
		withDir(dir),
		withConfig(SessionConfig{
			StateDir:         dir,
			MaxSubagentDepth: 1,
			ResolveProfile:   testResolver,
			ModelFallbacks:   []string{"openai/gpt-4.1-mini"},
			testOnly:         testConfig{minimalSystemPrompt: true, noSyncJobStore: true},
		}))
	return s, dir
}

func savedModel(t *testing.T, s *Session, dir string) (string, schema.SessionMeta) {
	t.Helper()
	meta, err := schema.LoadSessionMeta(dir, s.ID())
	if err != nil {
		t.Errorf("LoadSessionMeta: %v", err)
	}
	return meta.ProfileID + "/" + meta.Model, meta
}

func pickModel(t *testing.T, s *Session, provider, model string) {
	t.Helper()
	if err := s.SetModel(provider, model); err != nil {
		t.Errorf("SetModel(%s/%s): %v", provider, model, err)
	}
}

// An accepted pick outlives a daemon that dies before the turn boundary: the
// metadata names it from acceptance on, in a shape a restore accepts, while the
// running turn keeps its own model.
func TestAcceptedMidTurnPickIsSavedBeforeItsBoundary(t *testing.T) {
	var s *Session
	var dir string
	var atCrash schema.SessionMeta
	s, dir = newPickSession(t, func(llm.Request) llm.Response {
		pickModel(t, s, "anthropic", "claude-opus-4-6")
		var saved string
		if saved, atCrash = savedModel(t, s, dir); saved != "anthropic/claude-opus-4-6" {
			t.Errorf("saved model after the accepted pick = %q", saved)
		}
		if window, _ := budgetingWindow(newAnthropicProfile("claude-opus-4-6")); atCrash.ContextWindow != window {
			t.Errorf("saved context window = %d, want the picked model's %d", atCrash.ContextWindow, window)
		}
		if got := s.Profile().Model(); got != "gpt-5.4" {
			t.Errorf("the running turn's model became %q", got)
		}
		if got := s.Meta().Model; got != "gpt-5.4" {
			t.Errorf("live metadata names %q while gpt-5.4 runs", got)
		}
		return agenttest.CommunicateResponse(true, "done")
	})
	if _, err := s.ProcessInput(context.Background(), "go", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	// The fallback belongs to the replaced model's surface, which a restore
	// refuses under the picked one.
	restored, err := RestoreSessionFromMetaWithConfig(s.client, newAnthropicProfile(atCrash.Model),
		execenv.NewLocalExecutionEnvironment(t.TempDir()), atCrash,
		RestoreSessionConfig{StateDir: t.TempDir(), ResolveProfile: testResolver})
	if err != nil {
		t.Fatalf("restore from the metadata saved mid-turn: %v", err)
	}
	defer restored.Close()
	if got := restored.Profile().Model(); got != "claude-opus-4-6" {
		t.Fatalf("restored model = %q", got)
	}
}

// The newest pick owns the saved model, the running one included.
func TestReturnToTheRunningModelBeforeTheBoundaryIsSaved(t *testing.T) {
	var s *Session
	var dir string
	s, dir = newPickSession(t, func(llm.Request) llm.Response {
		pickModel(t, s, "anthropic", "claude-opus-4-6")
		pickModel(t, s, "openai", "gpt-5.4")
		saved, meta := savedModel(t, s, dir)
		if saved != "openai/gpt-5.4" || !slices.Equal(meta.Config.ModelFallbacks, []string{"openai/gpt-4.1-mini"}) {
			t.Errorf("saved %q with fallbacks %v after returning to the running model", saved, meta.Config.ModelFallbacks)
		}
		return agenttest.CommunicateResponse(true, "done")
	})
	if _, err := s.ProcessInput(context.Background(), "go", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if saved, _ := savedModel(t, s, dir); saved != "openai/gpt-5.4" {
		t.Fatalf("saved model after the boundary = %q", saved)
	}
}

// A pick the boundary rejects leaves the saved metadata on the model the
// session runs, with that model's fallbacks. A pick the history already rules
// out is never saved.
func TestPickRejectedByHistoryDoesNotStaySaved(t *testing.T) {
	doc := documentTurn()
	doc.Message.Role = llm.RoleAssistant
	for name, before := range map[string]bool{"content before the pick": true, "content after the pick": false} {
		t.Run(name, func(t *testing.T) {
			var s *Session
			var dir string
			s, dir = newPickSession(t, func(llm.Request) llm.Response {
				want := "glm/glm-test"
				if before {
					s.appendTurn(schema.TurnAssistant, doc.Message)
					want = "openai/gpt-5.4"
				}
				pickModel(t, s, "glm", "glm-test")
				if saved, _ := savedModel(t, s, dir); saved != want {
					t.Errorf("saved model during the turn = %q, want %q", saved, want)
				}
				if !before {
					s.appendTurn(schema.TurnAssistant, doc.Message)
				}
				return agenttest.CommunicateResponse(true, "done")
			})
			if _, err := s.ProcessInput(context.Background(), "go", nil); err != nil {
				t.Fatalf("ProcessInput: %v", err)
			}
			saved, meta := savedModel(t, s, dir)
			if saved != "openai/gpt-5.4" || !slices.Equal(meta.Config.ModelFallbacks, []string{"openai/gpt-4.1-mini"}) {
				t.Fatalf("saved %q with fallbacks %v after the rejected pick", saved, meta.Config.ModelFallbacks)
			}
		})
	}
}

// A session that closes during the turn never reaches the boundary, so no save
// of the close may put the replaced model back.
func TestCloseDuringTheTurnKeepsTheAcceptedPick(t *testing.T) {
	var s *Session
	var dir string
	s, dir = newPickSession(t, func(llm.Request) llm.Response {
		pickModel(t, s, "anthropic", "claude-opus-4-6")
		s.Close()
		return agenttest.CommunicateResponse(true, "done")
	})
	_, _ = s.ProcessInput(context.Background(), "go", nil)
	s.maybeAutoSave()
	if saved, _ := savedModel(t, s, dir); saved != "anthropic/claude-opus-4-6" {
		t.Fatalf("saved model after the close = %q", saved)
	}
}
