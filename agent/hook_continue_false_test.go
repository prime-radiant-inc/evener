package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// These tests prove the `continue: false` contract at each dispatch site that
// consumes it: the hook's stopReason becomes the user-visible (or model-facing)
// message AND the action the event guards actually stops. Each uses a real
// `bash -c` hook echoing JSON on stdout, and asserts the real effect — a tool
// that never ran, a turn that ended — never the hook script's raw output.

// TestIntg_ExecTool_PreToolUseContinueFalseStopsTheTool proves a PreToolUse
// continue:false stops the call: the tool never runs and the model receives the
// hook's stopReason as the call's error result.
func TestIntg_ExecTool_PreToolUseContinueFalseStopsTheTool(t *testing.T) {
	t.Parallel()
	sess, ran := intg_hookSession(t, `{
		"hooks": {
			"PreToolUse": [
				{"matcher": "*", "hooks": [{"type": "command", "command": "echo '{\"continue\":false,\"stopReason\":\"stopped-by-intg-hook\"}'"}]}
			]
		}
	}`)
	collect := drainEvents(sess)

	res := sess.execTool(context.Background(), intg_probeCall(`{"path":"original"}`), "")

	if !res.IsError {
		t.Fatalf("a continue:false tool call should be an error result; got %+v", res)
	}
	if res.Output != "stopped-by-intg-hook" {
		t.Errorf("stop message = %q, want %q", res.Output, "stopped-by-intg-hook")
	}
	if got := ran.Load(); got != 0 {
		t.Errorf("probe tool ran %d time(s) despite continue:false; want 0", got)
	}
	sess.Close()
	collect()
}

// postHookFixture builds a session whose plugin declares one command hook on the
// named event, answered by a scripted adapter so a test can see exactly how many
// model requests happened.
func postHookFixture(t *testing.T, event, command string, respond func(round int, req llm.Request) llm.Response) (*Session, *choiceAdapter) {
	t.Helper()
	hooksJSON, err := json.Marshal(map[string]any{"hooks": map[string]any{event: []any{
		map[string]any{"hooks": []any{map[string]any{"type": "command", "command": command}}},
	}}})
	if err != nil {
		t.Fatalf("encode hooks.json: %v", err)
	}
	pluginDir := writePluginHooks(t, "continue-false-plugin", string(hooksJSON))
	adapter := newChoiceAdapter("openai", respond)
	client := llm.NewClient()
	client.Register(adapter)
	sess := newSession(t, withClient(client), withConfig(SessionConfig{
		StateDir:   t.TempDir(),
		PluginDirs: []string{pluginDir},
		testOnly:   testConfig{skipGitSnapshot: true},
	}))
	if sess.hookRunner == nil {
		t.Fatalf("test setup: the plugin's %s hook did not reach a hook runner", event)
	}
	return sess, adapter
}

// TestPostToolUse_ContinueFalseEndsTheTurnAfterPersisting proves a PostToolUse
// continue:false ends the turn after the round's tool results are already
// durable: one model request total, the reason delivered as a user warning and a
// steering turn, and the tool result still in history.
func TestPostToolUse_ContinueFalseEndsTheTurnAfterPersisting(t *testing.T) {
	t.Parallel()
	cmd := `printf '%s' '{"continue":false,"stopReason":"post-tool-use stopped the turn"}'`
	sess, adapter := postHookFixture(t, "PostToolUse", cmd, func(round int, req llm.Request) llm.Response {
		if round > 0 {
			t.Fatalf("the tool hook's continue:false must end the turn; reached request %d", round)
		}
		return agenttest.ToolCallResponse(batchShellCall("shell-0"))
	})
	warnings := collectWarnings(sess)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "run a tool", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	awaitWarningNaming(t, warnings, "post-tool-use stopped the turn")
	sess.Close()

	if got := len(adapter.Requests()); got != 1 {
		t.Fatalf("model requests = %d, want 1: continue:false stops the round loop", got)
	}
	if _, ok := findToolResultInHistory(sess.history, "shell-0"); !ok {
		t.Fatal("the round's tool result is missing from history: results are persisted before the stop")
	}
	var steering []schema.Turn
	for _, turn := range sess.history {
		if turn.Kind == schema.TurnSteering && turn.SteeringKind == events.SteeringKindHookContext {
			steering = append(steering, turn)
		}
	}
	if len(steering) != 1 || !strings.Contains(steering[0].Message.Text(), "post-tool-use stopped the turn") {
		t.Fatalf("hook-context steering turns = %+v, want one carrying the stop reason", steering)
	}
}

// TestSubagentStop_ContinueFalseEndsTheRunWithNoContinuation proves a
// SubagentStop continue:false ends the child run instead of starting the
// continuation a block would: the stop reason becomes the run's result and no
// model request follows.
func TestSubagentStop_ContinueFalseEndsTheRunWithNoContinuation(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	subSess := newSession(t, withSteps(func(llm.Request) llm.Response {
		requests.Add(1)
		return agenttest.FinalResponse("ok")
	}))
	runner := hooks.NewRunner(nil, "")
	runner.Add(plugin.HookSubagentStop, plugin.RegisteredHook{
		Matcher: "*",
		Type:    "command",
		Command: `printf '%s' '{"continue":false,"stopReason":"subagent stop ended the run"}'`,
		Timeout: 5,
	})
	subSess.hookRunner = runner
	sub := &subagent{id: subSess.id, sess: subSess, status: SubagentRunning}
	got, err := sub.runSubagentStopHook(context.Background(), "the delivered report", nil, nil)
	if err != nil {
		t.Fatalf("runSubagentStopHook: %v", err)
	}
	subSess.Close()

	if got != "subagent stop ended the run" {
		t.Errorf("run result = %q, want the hook's stopReason", got)
	}
	if n := requests.Load(); n != 0 {
		t.Errorf("model requests = %d, want 0: a stop starts no continuation", n)
	}
	// The child reported on an earlier turn. The hook ended THIS run, so the
	// terminal packet must carry the hook's reason, not the stale report.
	subSess.mu.Lock()
	subSess.comm.phase = commBoundarySettled
	subSess.comm.reply = "the earlier report"
	subSess.mu.Unlock()
	finish := sub.buildDelegateFinish(got, nil, nil)
	if finish.packet == nil {
		t.Fatal("the hook-stopped run built no terminal packet")
	}
	var message string
	if err := json.Unmarshal(finish.packet.Message, &message); err != nil {
		t.Fatalf("decode terminal message: %v", err)
	}
	if message != "subagent stop ended the run" {
		t.Errorf("terminal message = %q, want the hook's stopReason, not the child's earlier report", message)
	}
}

// TestSessionStart_ContinueFalseDoesNotLeakPastAFailedAdmission proves a stop
// recorded for an input that never ran does not swallow the next prompt. The
// first prompt fails before its user turn is recorded; the second prompt is an
// ordinary turn, must reach the model, and must get the model's answer.
func TestSessionStart_ContinueFalseDoesNotLeakPastAFailedAdmission(t *testing.T) {
	t.Parallel()
	cmd := `printf '%s' '{"continue":false,"stopReason":"startup hook stopped the session"}'`
	sess, adapter := postHookFixture(t, "SessionStart", cmd, func(_ int, _ llm.Request) llm.Response {
		return agenttest.FinalResponse("second prompt answered")
	})
	if blockers := sess.retirementInputBlockers(); len(blockers) != 1 || blockers[0].Category != "input" {
		t.Fatalf("pending startup stop blockers = %+v", blockers)
	}
	// Fail exactly the first input, before its user turn is recorded. The seam
	// is the pre-incorporation failure a SessionStart stop can be recorded
	// across; nil in production.
	var refused atomic.Bool
	sess.cfg.testOnly.failTurnBeforeRecording = func() error {
		if refused.CompareAndSwap(false, true) {
			return errors.New("first prompt refused")
		}
		return nil
	}
	warnings := collectWarnings(sess)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := sess.ProcessInput(ctx, "first prompt", nil)
	if err == nil || !strings.Contains(err.Error(), "first prompt refused") {
		t.Fatalf("first prompt error = %v, want the injected refusal", err)
	}
	if got := len(adapter.Requests()); got != 0 {
		t.Fatalf("model requests after the failed admission = %d, want 0", got)
	}
	awaitWarningNaming(t, warnings, "startup hook stopped the session")
	if blockers := sess.retirementInputBlockers(); len(blockers) != 0 {
		t.Fatalf("consumed startup stop blockers = %+v", blockers)
	}

	text, err := sess.ProcessInput(ctx, "second prompt", nil)
	if err != nil {
		t.Fatalf("second prompt: %v", err)
	}
	sess.Close()

	if got := len(adapter.Requests()); got != 1 {
		t.Fatalf("model requests = %d, want 1: a stale SessionStart stop swallowed the second prompt", got)
	}
	if text != "second prompt answered" {
		t.Fatalf("second prompt's answer = %q, want the model's reply: the stop leaked onto it", text)
	}
}

// TestSubagentStop_ContinueFalseKeepsTheRunError proves a stop ends the run
// without laundering a failure into success: a child whose run errored still
// reports its error, even though the hook's stop supplies the result text.
func TestSubagentStop_ContinueFalseKeepsTheRunError(t *testing.T) {
	t.Parallel()
	subSess := newSession(t, withSteps(func(llm.Request) llm.Response { return agenttest.FinalResponse("ok") }))
	runner := hooks.NewRunner(nil, "")
	runner.Add(plugin.HookSubagentStop, plugin.RegisteredHook{
		Matcher: "*",
		Type:    "command",
		Command: `printf '%s' '{"continue":false,"stopReason":"subagent stop ended the run"}'`,
		Timeout: 5,
	})
	subSess.hookRunner = runner
	sub := &subagent{id: subSess.id, sess: subSess, status: SubagentRunning}
	runErr := errors.New("provider exploded")

	got, err := sub.runSubagentStopHook(context.Background(), "the delivered report", runErr, nil)
	subSess.Close()

	if got != "subagent stop ended the run" {
		t.Errorf("run result = %q, want the hook's stopReason", got)
	}
	if !errors.Is(err, runErr) {
		t.Fatalf("run error = %v, want the original run error: a stop must not report a failed child as completed", err)
	}
}

// TestStop_ContinueFalseKeepsTerminalCommunicateBookkeeping proves a Stop hook's
// continue:false does not skip the terminal-communicate latch the ordinary
// communicate boundary performs. In a TurnEndsProcess session that latch is what
// lets the drain discard watch frames the model declined to wait for and keeps
// the process from waiting on undeliverable watch-send residue.
func TestStop_ContinueFalseKeepsTerminalCommunicateBookkeeping(t *testing.T) {
	t.Parallel()
	cmd := `printf '%s' '{"continue":false,"stopReason":"stop hook ended the turn"}'`
	sess, adapter := postHookFixture(t, "Stop", cmd, func(round int, req llm.Request) llm.Response {
		if round > 0 {
			t.Fatalf("the Stop hook's continue:false must end the turn; reached request %d", round)
		}
		return agenttest.FinalResponse("the vetoed reply")
	})
	sess.cfg.TurnEndsProcess = true
	warnings := collectWarnings(sess)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "answer me", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	if !sess.hasAcceptedTerminalCommunicate() {
		t.Error("the session never latched its terminal communicate; a TurnEndsProcess drain would keep waiting on watch residue")
	}
	if got := len(adapter.Requests()); got != 1 {
		t.Errorf("model requests = %d, want 1", got)
	}
	awaitWarningNaming(t, warnings, "stop hook ended the turn")
	sess.Close()
}

func TestPostToolHooks_ContinueFalseOnQuietYieldPublishesReason(t *testing.T) {
	t.Parallel()
	for _, event := range []string{"PostToolUse", "PostToolBatch"} {
		t.Run(event, func(t *testing.T) {
			t.Parallel()
			cmd := `printf '%s' '{"continue":false,"stopReason":"hook stopped quiet yield"}'`
			sess, adapter := postHookFixture(t, event, cmd, func(round int, _ llm.Request) llm.Response {
				if round > 0 {
					t.Fatalf("%s continue:false must end the turn; reached request %d", event, round)
				}
				return quietYieldResponse("quiet-0", `{"content":"no action needed","next":"log_quietly_and_end_turn"}`)
			})
			warnings := collectWarnings(sess)
			enqueueCompletedJobNotification(t, sess, "finished-job")

			ctx := tripwireCtx(t)
			if _, err := sess.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
				t.Fatalf("ProcessInputKind: %v", err)
			}
			requireQuietToolResult(t, sess, "quiet-0")
			var steering []schema.Turn
			for _, turn := range sess.history {
				if turn.Kind == schema.TurnSteering && turn.SteeringKind == events.SteeringKindHookContext {
					steering = append(steering, turn)
				}
			}
			if len(steering) != 1 || !strings.Contains(steering[0].Message.Text(), "hook stopped quiet yield") {
				t.Fatalf("hook-context steering turns = %+v, want one carrying the stop reason", steering)
			}
			if sess.quietlyYielded() {
				t.Fatal("quietlyYielded() = true after a post-tool hook stopped the round")
			}
			awaitWarningNaming(t, warnings, "hook stopped quiet yield")
			sess.Close()

			if got := len(adapter.Requests()); got != 1 {
				t.Fatalf("model requests = %d, want 1", got)
			}
		})
	}
}
