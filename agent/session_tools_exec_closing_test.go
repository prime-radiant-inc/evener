package agent

import (
	"context"
	"encoding/json"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/llm"
)

// probeSession is a session with a "probe" tool that counts its runs.
func probeSession(t *testing.T) (*Session, *int) {
	t.Helper()
	s := newSession(t)
	runs := 0
	s.registerTool("probe", "probe", map[string]any{"type": "object"}, func(context.Context, any) (any, error) {
		runs++
		return "ok", nil
	})
	return s, &runs
}

func probeCall(id string) llm.ToolCallData {
	return llm.ToolCallData{ID: id, Name: "probe", Arguments: json.RawMessage(`{}`), Type: "function"}
}

// toolCallEndErrors returns, by call id, the error text of every ToolCallEnd
// the closed session emitted.
func toolCallEndErrors(collect func() []events.SessionEvent) map[string]string {
	out := map[string]string{}
	for _, ev := range collect() {
		if end, ok := ev.Data.(events.ToolCallEndData); ok {
			out[end.CallID] = end.Error
		}
	}
	return out
}

func TestExecToolSkipsTheCallWhenTheSessionStartsClosing(t *testing.T) {
	for _, tc := range []struct {
		phase    string
		wantRuns int
		wantEnd  bool
	}{
		{"after_pre_hook", 0, false},
		{"before_side_effects", 0, false},
		{"after_start", 0, true},
		{"after_execute", 1, true},
		{"after_side_effect_lock", 1, true},
	} {
		t.Run(tc.phase, func(t *testing.T) {
			s, runs := probeSession(t)
			collect := drainEventsLossless(s)
			s.cfg.testOnly.execToolCheckpoint = func(got string) {
				if got == tc.phase {
					s.mu.Lock()
					s.closing = true
					s.mu.Unlock()
				}
			}
			call := probeCall("call-" + tc.phase)
			res := s.execTool(context.Background(), call, "")
			if !res.IsError || res.ToolName != call.Name || res.CallID != call.ID {
				t.Fatalf("result = %#v, want a skipped error result for %s/%s", res, call.Name, call.ID)
			}
			if *runs != tc.wantRuns {
				t.Fatalf("tool ran %d times, want %d", *runs, tc.wantRuns)
			}
			s.Close()
			errText, ended := toolCallEndErrors(collect)[call.ID]
			if ended != tc.wantEnd || (ended && errText == "") {
				t.Fatalf("tool-call end event = present %v error %q, want present %v with an error", ended, errText, tc.wantEnd)
			}
		})
	}
}

func sessionWithToolHook(t *testing.T, event plugin.HookEvent, response string) (*Session, *int) {
	t.Helper()
	s, runs := probeSession(t)
	client := llm.NewClient()
	client.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant(response)}
	}})
	runner := hooks.NewRunner(client, "gpt-5.2")
	runner.Add(event, plugin.RegisteredHook{Matcher: "*", Type: "prompt", Prompt: "hook"})
	s.hookRunner = runner
	return s, runs
}

func TestPreToolUseHookDenialStopsTheCall(t *testing.T) {
	s, runs := sessionWithToolHook(t, plugin.HookPreToolUse,
		`{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"denied"}}`)
	call := probeCall("denied")
	res := s.execTool(context.Background(), call, "")
	if !res.IsError || res.CallID != call.ID || *runs != 0 {
		t.Fatalf("denied call = %#v after %d runs, want an error result and no run", res, *runs)
	}
}

func TestPostToolUseHookDeliversItsUserMessageAfterTheToolRan(t *testing.T) {
	s, runs := sessionWithToolHook(t, plugin.HookPostToolUse,
		`{"systemMessage":"post-hook user message","hookSpecificOutput":{"additionalContext":"post-hook model context"}}`)
	collect := drainEventsLossless(s)
	call := probeCall("post")
	res := s.execTool(context.Background(), call, "")
	if res.IsError || *runs != 1 {
		t.Fatalf("call with a post hook = %#v after %d runs, want one successful run", res, *runs)
	}
	s.Close()
	delivered := 0
	for _, ev := range collect() {
		if w, ok := ev.Data.(events.WarningData); ok && w.Message == "post-hook user message" {
			delivered++
		}
	}
	if delivered != 1 {
		t.Fatalf("post hook user message delivered %d times, want 1", delivered)
	}
}

type grantRecordingEnv struct {
	*agenttest.DenyEnv
	grants []string
}

func (e *grantRecordingEnv) WithSandboxInvocationGrant(path, _ string) execenv.ExecutionEnvironment {
	e.grants = append(e.grants, path)
	return e
}

// Only a context carrying an approval grant widens the sandbox for the rerun.
func TestRerunToolAppliesTheInvocationGrantOnlyWhenTheContextCarriesOne(t *testing.T) {
	s, _ := probeSession(t)
	env := &grantRecordingEnv{DenyEnv: &agenttest.DenyEnv{WorkDir: t.TempDir()}}
	s.env = env
	call := probeCall("grant")

	s.rerunToolWithGrant(context.Background(), call)
	if len(env.grants) != 0 {
		t.Fatalf("a rerun without a grant widened the sandbox: %v", env.grants)
	}
	granted := withInvocationGrant(context.Background(), escalationGrant{path: "/granted", target: "/granted"})
	if res := s.rerunToolWithGrant(granted, call); res.IsError {
		t.Fatalf("granted rerun = %#v", res)
	}
	if len(env.grants) != 1 || env.grants[0] != "/granted" {
		t.Fatalf("grants after a granted rerun = %v, want [/granted]", env.grants)
	}
	(toolCallRerunner{session: s, call: call}).run(context.Background())
	if len(env.grants) != 1 {
		t.Fatalf("the rerunner widened the sandbox without a grant: %v", env.grants)
	}
}
