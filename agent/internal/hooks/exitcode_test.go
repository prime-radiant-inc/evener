package hooks

import (
	"context"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/plugin"
)

// The exit-code table claims a block on exit 2 for exactly the events whose
// runner enforces one. A row that blocks must supply its runner, so the table
// cannot claim a block nothing consumes. UserPromptSubmit and PreCompact block in
// the Claude contract, but evener does not enforce that at their dispatch sites.
func TestExitBehavior_BlockEntriesAreEnforced(t *testing.T) {
	type enforcer func(*Runner, Input) bool
	for event, blocks := range map[plugin.HookEvent]enforcer{
		plugin.HookPreToolUse: func(r *Runner, in Input) bool { return r.RunPreToolUse(context.Background(), in).Denied },
		plugin.HookStop:       func(r *Runner, in Input) bool { return r.RunStop(context.Background(), in).Blocked },
		plugin.HookSubagentStop: func(r *Runner, in Input) bool {
			return r.RunSubagentStopFor(context.Background(), in, "subagent").Blocked
		},
		plugin.HookPostToolBatch:      func(r *Runner, in Input) bool { return r.RunPostToolBatch(context.Background(), in).Stopped },
		plugin.HookUserPromptSubmit:   nil,
		plugin.HookPreCompact:         nil,
		plugin.HookPostToolUse:        nil,
		plugin.HookPostToolUseFailure: nil,
		plugin.HookSessionStart:       nil,
		plugin.HookSessionEnd:         nil,
		plugin.HookNotification:       nil,
		plugin.HookSubagentStart:      nil,
		plugin.HookStopFailure:        nil,
		plugin.HookPostCompact:        nil,
	} {
		t.Run(string(event), func(t *testing.T) {
			if got := exitBehavior(event).BlockOnExit2; got != (blocks != nil) {
				t.Fatalf("table claims a block on exit 2 = %t, runner enforces one = %t", got, blocks != nil)
			}
			if blocks == nil {
				return
			}
			r := newRunner(nil, "")
			r.Add(event, plugin.RegisteredHook{Matcher: "*", Type: "command", Command: "exit 2", Timeout: 5})
			if !blocks(r, Input{CWD: t.TempDir(), HookEventName: string(event), ToolName: "Bash"}) {
				t.Fatal("the runner did not block on exit 2")
			}
		})
	}
}

// TestRunHook_CommandJSONOnlyOnExit0 verifies that command hook JSON output is
// ignored when the process exits with code 2; only the stderr path is used.
// Tier: claude-compatible-subset.
func TestRunHook_CommandJSONOnlyOnExit0(t *testing.T) {
	r := newRunner(nil, "")
	h := plugin.RegisteredHook{
		Type:    "command",
		Matcher: "*",
		Timeout: 5,
		Command: `echo '{"continue":false,"systemMessage":"json"}'; echo "stderr-msg" >&2; exit 2`,
	}
	out := r.runHook(context.Background(), h, plugin.HookPreToolUse, Input{HookEventName: "PreToolUse"})
	if !out.IsError {
		t.Fatal("exit2 should be IsError")
	}
	if out.SystemMessage == "json" {
		t.Fatal("JSON must be ignored on exit 2")
	}
}

// TestHookRunner_PostToolUse_ExitCode2_DoesNotBlock verifies that PostToolUse
// exit 2 produces a system message (IsError) but does NOT deny/block.
// Tier: claude-compatible-subset.
func TestHookRunner_PostToolUse_ExitCode2_DoesNotBlock(t *testing.T) {
	runner := newRunner(nil, "")
	runner.Add(plugin.HookPostToolUse, plugin.RegisteredHook{
		Matcher: "*",
		Type:    "command",
		Command: `echo "post-tool-error" >&2; exit 2`,
		Timeout: 5,
	})

	result := runner.RunPostToolUse(context.Background(), Input{
		CWD:           "/tmp",
		HookEventName: "PostToolUse",
		ToolName:      "Write",
	})
	// PostToolUse exit 2: stderr routes to the model (IsError → ModelContext).
	if len(result.ModelContext) == 0 {
		t.Fatal("PostToolUse exit 2 should surface a model context message")
	}
	// PostToolUse exit 2: must NOT behave like a deny — RunResult has no Denied field,
	// so the key assertion is that the stderr content reaches the model without blocking.
	found := false
	for _, msg := range result.ModelContext {
		if strings.Contains(msg, "post-tool-error") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("PostToolUse exit 2 model context = %v, want it to contain the stderr", result.ModelContext)
	}
}

// TestHookRunner_PostToolUseFailure_ExitCode2_DoesNotBlock pins the failure
// event's exit-2 contract: RunResult has no Denied/Blocked field at all, so
// exit 2 can only route its stderr to the model. The action already failed;
// a failure hook cannot block it again.
func TestHookRunner_PostToolUseFailure_ExitCode2_DoesNotBlock(t *testing.T) {
	runner := newRunner(nil, "")
	runner.Add(plugin.HookPostToolUseFailure, plugin.RegisteredHook{
		Matcher: "*",
		Type:    "command",
		Command: `echo "post-failure-error" >&2; exit 2`,
		Timeout: 5,
	})

	result := runner.RunPostToolUseFailure(context.Background(), Input{
		CWD:           "/tmp",
		HookEventName: "PostToolUseFailure",
		ToolName:      "Bash",
	})
	if exitBehavior(plugin.HookPostToolUseFailure).BlockOnExit2 {
		t.Fatal("PostToolUseFailure must never claim block-on-exit-2")
	}
	if len(result.ModelContext) == 0 {
		t.Fatal("PostToolUseFailure exit 2 should surface the stderr to the model")
	}
	found := false
	for _, msg := range result.ModelContext {
		if strings.Contains(msg, "post-failure-error") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("PostToolUseFailure exit 2 model context = %v, want it to contain the stderr", result.ModelContext)
	}
	if len(result.UserMessages) != 0 {
		t.Fatalf("PostToolUseFailure exit 2 stderr must not go to the user: %v", result.UserMessages)
	}
}
