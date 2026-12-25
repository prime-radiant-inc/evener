package agent

import (
	"context"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// TestW3Init_DelegateCreate_ChildSessionError covers the arm where building
// the child Session fails: the injected child-client factory yields a nil client,
// so NewSession rejects it.
func TestW3Init_DelegateCreate_ChildSessionError(t *testing.T) {
	t.Parallel()
	cfg := SessionConfig{
		MaxSubagentDepth: 1,
		StateDir:         t.TempDir(),
		testOnly:         testConfig{childClientFactory: func() *llm.Client { return nil }},
	}
	s := newSession(t, withConfig(cfg))

	result := s.createDelegate(context.Background(), delegateArgs{Task: "task", DelegationAllowance: new(0)})
	if result.Err == nil {
		t.Fatalf("createDelegate succeeded with a nil child client: %+v", result)
	}
}

// TestW3Init_DelegateCreate_SkillResolveSkipped covers the arm where a named
// agent references a skill that cannot be resolved: the unresolved skill is
// skipped and the spawn still prepares.
func TestW3Init_DelegateCreate_SkillResolveSkipped(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	s.pluginAgents["w3agent"] = plugin.Agent{
		Name:         "w3agent",
		PluginName:   "test",
		SystemPrompt: "you are a w3 test agent",
		Skills:       []string{"w3-nonexistent-skill"},
	}

	prepared := prepareStableChild(t, s, delegateArgs{Task: "task", AgentType: "w3agent"})
	if prepared == nil || prepared.sub == nil || prepared.sub.sess == nil {
		t.Fatal("expected a prepared subagent run")
	}
	if len(prepared.frozenSkillNames) != 0 {
		t.Fatalf("frozenSkillNames = %v, want none (unresolved skill skipped)", prepared.frozenSkillNames)
	}
	prepared.sub.sess.Close()
}

// w3init_stopHookSession builds a subagent whose session carries a SubagentStop
// command hook emitting the given JSON, so runSubagentStopHook can be exercised.
func w3init_stopHookSession(t *testing.T, hookJSON string) (*subagent, *fakeAdapter) {
	t.Helper()
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("continued") })
	subSess := newSession(t, withAdapter(adapter))
	runner := hooks.NewRunner(nil, "")
	runner.Add(plugin.HookSubagentStop, plugin.RegisteredHook{
		Matcher: "*",
		Type:    "command",
		Command: "printf '%s' '" + hookJSON + "'",
		Timeout: 5,
	})
	subSess.hookRunner = runner
	return &subagent{id: subSess.id, sess: subSess, status: SubagentRunning}, adapter
}

// A block starts one follow-up turn whose input is the hook's reason, or a
// default when it gave none, with the hook's model context beside it. The run's
// result is that turn's reply.
func TestW3Init_RunSubagentStopHook_BlockedContinues(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, hookJSON string
		wantInput      []string
	}{
		{
			name:      "reason and context",
			hookJSON:  `{"decision":"block","reason":"address the feedback","hookSpecificOutput":{"additionalContext":"model context note"},"systemMessage":"user visible note"}`,
			wantInput: []string{"address the feedback", "model context note"},
		},
		{name: "no reason", hookJSON: `{"decision":"block"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sub, adapter := w3init_stopHookSession(t, tc.hookJSON)
			out, err := sub.runSubagentStopHook(context.Background(), "done", nil, nil)
			if err != nil || out != "continued" {
				t.Fatalf("runSubagentStopHook = (%q, %v), want the follow-up turn's reply", out, err)
			}
			requests := adapter.Requests()
			if len(requests) != 1 {
				t.Fatalf("follow-up requests = %d, want 1", len(requests))
			}
			var input strings.Builder
			for _, msg := range requests[0].Messages {
				if msg.Role == llm.RoleUser {
					input.WriteString(msg.Text())
				}
			}
			for _, want := range tc.wantInput {
				if !strings.Contains(input.String(), want) {
					t.Errorf("follow-up input %q lacks %q", input.String(), want)
				}
			}
			sub.sess.mu.Lock()
			turns := slices.Clone(sub.sess.history)
			sub.sess.mu.Unlock()
			i := slices.IndexFunc(turns, func(turn schema.Turn) bool { return turn.Kind == schema.TurnUserInput })
			if i < 0 || strings.TrimSpace(turns[i].Message.Text()) == "" {
				t.Error("follow-up turn has no input")
			}
		})
	}
}
