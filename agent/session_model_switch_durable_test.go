package agent

import (
	"context"
	"slices"
	"testing"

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
