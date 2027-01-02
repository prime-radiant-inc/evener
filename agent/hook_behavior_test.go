package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/execsupport/shellquote"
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

// writePluginHooks creates a plugin directory named name with the given
// hooks.json contents and returns the plugin dir.
func writePluginHooks(t *testing.T, name, hooksJSON string) string {
	t.Helper()
	dir := makePluginDir(t, name)
	hooksDir := filepath.Join(dir, "hooks")
	if err := os.MkdirAll(hooksDir, 0755); err != nil {
		t.Fatalf("mkdir hooks: %v", err)
	}
	if err := os.WriteFile(filepath.Join(hooksDir, "hooks.json"), []byte(hooksJSON), 0644); err != nil {
		t.Fatalf("write hooks.json: %v", err)
	}
	return dir
}

// sessionWarnings builds a session that loads the given plugin dir(s), closes
// it, and returns every WarningData emitted on the session event stream.
func sessionWarnings(t *testing.T, pluginDirs ...string) []events.WarningData {
	t.Helper()
	client := llm.NewClient()
	workDir := t.TempDir()
	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workDir), SessionConfig{PluginDirs: pluginDirs, testOnly: testConfig{skipGitSnapshot: true}})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	return drainWarnings(t, sess)
}

// TestInitPlugins_UnknownHookEventWarnsLoudly asserts that a plugin declaring a
// hook for an unknown event name (a typo such as "PreToolUze") produces a loud
// WARNING on the session stream naming the plugin and the offending event, and
// saying the hook will never fire. Silent non-execution is the failure mode this
// guards against.
func TestInitPlugins_UnknownHookEventWarnsLoudly(t *testing.T) {
	t.Parallel()
	dir := writePluginHooks(t, "typo-plugin", `{
		"hooks": {
			"PreToolUze": [
				{"matcher": "*", "hooks": [{"type": "command", "command": "echo oops"}]}
			]
		}
	}`)

	warnings := sessionWarnings(t, dir)

	var found *events.WarningData
	for i := range warnings {
		if warnings[i].EventName == "PreToolUze" {
			found = &warnings[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("expected a WARNING naming the unknown event PreToolUze; got %+v", warnings)
	}
	if found.PluginName != "typo-plugin" {
		t.Errorf("PluginName = %q, want %q", found.PluginName, "typo-plugin")
	}
	msg := strings.ToLower(found.Message)
	if !strings.Contains(msg, "not") || !strings.Contains(msg, "fire") {
		t.Errorf("warning %q should say the event is not recognized and the hook will not fire", found.Message)
	}
}

// TestInitPlugins_UnsupportedHookEventWarns asserts that a plugin declaring a
// hook for a recognized-but-unsupported Claude event (one evener does not fire
// yet, e.g. WorktreeCreate) produces a visible WARNING that the hook is
// declared for a reserved event evener does not yet fire, so it will not run.
func TestInitPlugins_UnsupportedHookEventWarns(t *testing.T) {
	t.Parallel()
	dir := writePluginHooks(t, "reserved-plugin", `{
		"hooks": {
			"WorktreeCreate": [
				{"matcher": "*", "hooks": [{"type": "command", "command": "echo reserved"}]}
			]
		}
	}`)

	warnings := sessionWarnings(t, dir)

	var found *events.WarningData
	for i := range warnings {
		if warnings[i].EventName == "WorktreeCreate" {
			found = &warnings[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("expected a WARNING naming the reserved event WorktreeCreate; got %+v", warnings)
	}
	if found.PluginName != "reserved-plugin" {
		t.Errorf("PluginName = %q, want %q", found.PluginName, "reserved-plugin")
	}
}

// TestInitPlugins_UnsupportedHandlerTypeWarns asserts that a plugin declaring a
// hook whose handler "type" is reserved/unsupported (http, mcp_tool, agent, or
// anything other than command/prompt) on a SUPPORTED event produces a visible
// WARNING naming the plugin, event, and the unsupported type, and saying the
// handler will not run. Today such a handler is a silent no-op at dispatch; this
// guards the docs' claim that these are "reserved and skipped WITH A DIAGNOSTIC".
func TestInitPlugins_UnsupportedHandlerTypeWarns(t *testing.T) {
	t.Parallel()
	dir := writePluginHooks(t, "http-plugin", `{
		"hooks": {
			"PreToolUse": [
				{"matcher": "*", "hooks": [{"type": "http", "url": "http://example"}]}
			]
		}
	}`)

	warnings := sessionWarnings(t, dir)

	var found *events.WarningData
	for i := range warnings {
		if warnings[i].PluginName == "http-plugin" && strings.Contains(warnings[i].Message, "http") {
			found = &warnings[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("expected a WARNING naming the unsupported handler type http; got %+v", warnings)
	}
	if found.EventName != "PreToolUse" {
		t.Errorf("EventName = %q, want %q", found.EventName, "PreToolUse")
	}
	msg := strings.ToLower(found.Message)
	if !strings.Contains(msg, "http") {
		t.Errorf("warning %q should name the unsupported handler type", found.Message)
	}
	if !strings.Contains(msg, "not run") && !strings.Contains(msg, "will not") {
		t.Errorf("warning %q should say the handler will not run", found.Message)
	}
}

// TestInitPlugins_SupportedHandlerTypesNoTypeWarning is the negative control:
// command and prompt handlers must NOT trigger an unsupported-handler-type
// warning (Fix 4 must not over-warn on the supported types).
func TestInitPlugins_SupportedHandlerTypesNoTypeWarning(t *testing.T) {
	t.Parallel()
	dir := writePluginHooks(t, "typed-plugin", `{
		"hooks": {
			"PreToolUse": [
				{"matcher": "*", "hooks": [
					{"type": "command", "command": "echo ok"},
					{"type": "prompt", "prompt": "check it"}
				]}
			]
		}
	}`)

	for _, w := range sessionWarnings(t, dir) {
		if w.PluginName == "typed-plugin" && strings.Contains(strings.ToLower(w.Title), "handler") {
			t.Errorf("command/prompt handlers must not warn as unsupported type; got %+v", w)
		}
	}
}

// TestInitPlugins_MCPPrefixedMatcherWarns proves a Claude-style
// mcp__<server>__<tool> hook matcher — the form evener does not use, because
// dispatch presents MCP tools by their registered <server>__<tool> name —
// produces one recorded load diagnostic naming the matcher, and that the
// flagged hook still registers. The registered-form plugin is the negative
// control: a matcher that will match must stay silent.
func TestInitPlugins_MCPPrefixedMatcherWarns(t *testing.T) {
	t.Parallel()
	claudeForm := writePluginHooks(t, "porting-plugin", `{
		"hooks": {
			"PreToolUse": [
				{"matcher": "mcp__memory__search", "hooks": [{"type": "command", "command": "echo claude-form"}]}
			]
		}
	}`)
	registeredForm := writePluginHooks(t, "registered-plugin", `{
		"hooks": {
			"PreToolUse": [
				{"matcher": "memory__.*", "hooks": [{"type": "command", "command": "echo registered-form"}]}
			]
		}
	}`)

	// The session itself, so the same run also proves the flagged hook was not
	// dropped: a diagnostic never refuses a matcher, it only reports one.
	sess, err := NewSession(llm.NewClient(), NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		SessionConfig{PluginDirs: []string{claudeForm, registeredForm}, testOnly: testConfig{skipGitSnapshot: true}})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	var found []events.WarningData
	var registered int
	for _, w := range drainWarnings(t, sess) {
		switch w.PluginName {
		case "porting-plugin":
			found = append(found, w)
		case "registered-plugin":
			registered++
		}
	}
	if len(found) != 1 {
		t.Fatalf("expected exactly 1 diagnostic for the mcp__-form matcher, got %d: %+v", len(found), found)
	}
	if found[0].EventName != "PreToolUse" {
		t.Errorf("EventName = %q, want %q", found[0].EventName, "PreToolUse")
	}
	if registered != 0 {
		t.Errorf("a registered <server>__<tool> matcher must not warn; got %d warnings", registered)
	}
	if got := sess.hookRunner.SupportedSummary()[plugin.HookPreToolUse]; got != 2 {
		t.Errorf("SupportedSummary[PreToolUse] = %d, want 2: both matchers must still register and load", got)
	}
}

// TestInitPlugins_ValidHooksProduceNoWarning is the negative control: a plugin
// whose hooks are all well-formed and target supported events must produce no
// hook-misconfiguration warning (this is purely additive diagnostics; it must
// not warn on healthy configs).
func TestInitPlugins_ValidHooksProduceNoWarning(t *testing.T) {
	t.Parallel()
	dir := writePluginHooks(t, "good-plugin", `{
		"hooks": {
			"PreToolUse": [
				{"matcher": "Bash|Edit", "hooks": [{"type": "command", "command": "echo ok"}]}
			]
		}
	}`)

	for _, w := range sessionWarnings(t, dir) {
		if w.PluginName == "good-plugin" {
			t.Errorf("well-formed hooks must not warn; got %+v", w)
		}
	}
}

// A plugin with one malformed command file still starts the session with its
// healthy commands usable, and the skipped file is reported on the event stream
// against the plugin that owns it.
func TestNewSession_MalformedPluginCommandFileSkippedWithDiagnostic(t *testing.T) {
	t.Parallel()
	dir := makePluginDir(t, "partial")
	commandsDir := filepath.Join(dir, "commands")
	if err := os.MkdirAll(commandsDir, 0755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"good.md": "do the good thing\n",
		"bad.md":  "---\n: : not valid yaml :\n---\nbody\n",
	} {
		if err := os.WriteFile(filepath.Join(commandsDir, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}

	sess, err := NewSession(llm.NewClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()),
		SessionConfig{PluginDirs: []string{dir}, testOnly: testConfig{skipGitSnapshot: true}})
	if err != nil {
		t.Fatalf("NewSession must start with the healthy commands of a plugin that has a malformed one: %v", err)
	}
	if _, err := plugin.ResolveCommand(sess.plugins.commands, "partial:good"); err != nil {
		t.Errorf("healthy command is not usable: %v", err)
	}
	if _, err := plugin.ResolveCommand(sess.plugins.commands, "partial:bad"); err == nil {
		t.Error("malformed command resolved")
	}

	var named bool
	for _, w := range drainWarnings(t, sess) {
		if w.PluginName == "partial" && strings.Contains(w.Message, "bad.md") {
			named = true
		}
	}
	if !named {
		t.Fatal("no warning for the plugin names the skipped file")
	}
}

// A registered handler that declares no type is not one evener runs, so it is
// reported once for its plugin and event like any other unsupported type.
func TestUnsupportedHandlerTypeWarnings_UntypedHandlerWarns(t *testing.T) {
	t.Parallel()
	p := plugin.Instance{
		Manifest: plugin.Manifest{Name: "untyped-plugin"},
		Hooks: map[plugin.HookEvent][]plugin.RegisteredHook{
			plugin.HookPreToolUse: {
				{Matcher: "*", Type: "command", Command: "echo ok"},
				{Matcher: "*"},
			},
		},
	}
	got := unsupportedHandlerTypeWarnings(p)
	if len(got) != 1 {
		t.Fatalf("warnings = %+v, want exactly the untyped handler", got)
	}
	if got[0].PluginName != "untyped-plugin" || got[0].EventName != string(plugin.HookPreToolUse) {
		t.Fatalf("warning = %+v, want it attributed to the plugin and event", got[0])
	}
}

// postToolBatchSentinel is the only text the fixture hook injects, so a request
// carrying it carries the hook's additionalContext and nothing the prompt or a
// steering turn wrote.
const postToolBatchSentinel = "POST-TOOL-BATCH-SENTINEL"

// postToolBatchFixture is a session whose plugin declares one PostToolBatch
// command hook. The hook appends a line to a marker file on every run and, when
// context is requested, prints additionalContext; a block script prints its
// reason to stderr and exits 2.
type postToolBatchFixture struct {
	sess   *Session
	choice *choiceAdapter
}

// choiceAdapter answers from a per-request responder, so a test can branch on
// how many model requests have happened so far.
type choiceAdapter struct {
	name     string
	respond  func(round int, req llm.Request) llm.Response
	mu       sync.Mutex
	requests []llm.Request
}

func newChoiceAdapter(name string, respond func(round int, req llm.Request) llm.Response) *choiceAdapter {
	return &choiceAdapter{name: name, respond: respond}
}

func (a *choiceAdapter) Name() string { return a.name }

func (a *choiceAdapter) Complete(_ context.Context, req llm.Request) (llm.Response, error) {
	a.mu.Lock()
	round := len(a.requests)
	a.requests = append(a.requests, req)
	a.mu.Unlock()

	resp := a.respond(round, req)
	resp.Provider = a.name
	if resp.Model == "" {
		resp.Model = req.Model
	}
	return resp, nil
}

func (a *choiceAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func (a *choiceAdapter) Requests() []llm.Request {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]llm.Request(nil), a.requests...)
}

// newPostToolBatchFixture builds the session with one PostToolBatch hook whose
// command is supplied by the caller and whose runs are recorded in marker.
func newPostToolBatchFixture(t *testing.T, mats []any, respond func(round int, req llm.Request) llm.Response) postToolBatchFixture {
	t.Helper()
	hooksJSON, err := json.Marshal(map[string]any{"hooks": map[string]any{"PostToolBatch": mats}})
	if err != nil {
		t.Fatalf("encode hooks.json: %v", err)
	}
	pluginDir := writePluginHooks(t, "post-tool-batch-plugin", string(hooksJSON))

	adapter := newChoiceAdapter("openai", respond)
	client := llm.NewClient()
	client.Register(adapter)
	sess := newSession(t, withClient(client), withConfig(SessionConfig{
		StateDir:   t.TempDir(),
		PluginDirs: []string{pluginDir},
		testOnly:   testConfig{skipGitSnapshot: true},
	}))
	if sess.hookRunner == nil {
		t.Fatal("test setup: the plugin's PostToolBatch hook did not reach a hook runner")
	}
	return postToolBatchFixture{sess: sess, choice: adapter}
}

// runCount counts the lines the fixture hook appended.
func postToolBatchRunCount(t *testing.T, marker string) int {
	t.Helper()
	raw, err := os.ReadFile(marker)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatalf("read hook marker: %v", err)
	}
	return len(strings.Fields(string(raw)))
}

// batchShellCall is one successful shell call, the round's tool work.
func batchShellCall(id string) llm.ToolCallData {
	raw, _ := json.Marshal(map[string]any{"command": "echo ok", "description": "batch test"})
	return llm.ToolCallData{ID: id, Name: "exec_command", Arguments: raw, Type: "function"}
}

// capturedBatchCall is one tool_calls entry decoded from a fixture hook's
// captured batch input.
type capturedBatchCall struct {
	ToolName     string         `json:"tool_name"`
	ToolInput    map[string]any `json:"tool_input"`
	ToolUseID    string         `json:"tool_use_id"`
	ToolResponse string         `json:"tool_response"`
}

// newPostToolBatchCaptureFixture builds the fixture whose hook appends every
// batch input to a capture file, and returns a reader for the first captured
// batch. It is the shared capture protocol for tests that assert what the
// session rendered into PostToolBatch.
func newPostToolBatchCaptureFixture(t *testing.T, respond func(round int, req llm.Request) llm.Response) (postToolBatchFixture, func() []capturedBatchCall) {
	t.Helper()
	capture := filepath.Join(t.TempDir(), "batch-input.jsonl")
	captureCmd := fmt.Sprintf("cat >> %[1]s; echo >> %[1]s", shellquote.Literal(capture))
	mats := []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": captureCmd}}}}
	f := newPostToolBatchFixture(t, mats, respond)
	read := func() []capturedBatchCall {
		t.Helper()
		raw, err := os.ReadFile(capture)
		if err != nil {
			t.Fatalf("read captured hook input: %v", err)
		}
		first, _, _ := strings.Cut(strings.TrimSpace(string(raw)), "\n")
		var decoded struct {
			ToolCalls []capturedBatchCall `json:"tool_calls"`
		}
		if err := json.Unmarshal([]byte(first), &decoded); err != nil {
			t.Fatalf("decode captured hook input: %v (raw: %s)", err, first)
		}
		return decoded.ToolCalls
	}
	return f, read
}

// TestPostToolBatch_ContextReachesTheSameNextRequest proves the hook's
// additionalContext is in the model request that follows the batch, not the one
// after it.
//
// Round 1 runs one tool. The hook fires in the round tail; its context must be
// drained by injectPostToolSteering, the last drain before round 2's request.
// Fired after that drain instead, the context would still be queued when round
// 2's request is built and would only reach round 3.
func TestPostToolBatch_ContextReachesTheSameNextRequest(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "runs")
	contextCmd := fmt.Sprintf("printf 'run\\n' >> %s; printf '%%s' %s",
		shellquote.Literal(marker),
		shellquote.Literal(`{"hookSpecificOutput":{"hookEventName":"PostToolBatch","additionalContext":"`+postToolBatchSentinel+`"}}`))
	mats := []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": contextCmd}}}}

	// Round 0 asks for a tool, round 1 asks for a tool again, round 2 answers
	// with communicate (itself a tool call). Two tool rounds before the answer
	// guarantee a third request exists, so "the request after the first batch"
	// and "the one after that" are different requests.
	f := newPostToolBatchFixture(t, mats, func(round int, req llm.Request) llm.Response {
		switch round {
		case 0, 1:
			return agenttest.ToolCallResponse(batchShellCall(fmt.Sprintf("shell-%d", round)))
		default:
			return agenttest.FinalResponse("done")
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := f.sess.ProcessInput(ctx, "run a tool", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	// Three rounds executed tools (two shell rounds and the communicate round),
	// so the event fires three times.
	if got := postToolBatchRunCount(t, marker); got != 3 {
		t.Fatalf("hook runs = %d, want 3 (once per round that executed tools)", got)
	}
	requests := f.choice.Requests()
	if len(requests) < 3 {
		t.Fatalf("model requests = %d, want at least 3 (two tool rounds plus an answer)", len(requests))
	}
	if requestContainsText(requests[0], postToolBatchSentinel) {
		t.Fatalf("the first request already carries the hook context: %v", requests[0].Messages)
	}
	if !requestContainsText(requests[1], postToolBatchSentinel) {
		t.Fatalf("the request after the first batch does not carry the hook context.\nrequests[1] = %#v", requests[1].Messages)
	}
}

// TestPostToolBatch_BlockDoesNotSwallowCommunicateReply proves a block on a
// round that also called communicate returns the reply, not a failure boundary.
// The same round's reply owns the turn; the hook's block is recorded and then
// discarded once deliverIfCommunicated reports done.
func TestPostToolBatch_BlockDoesNotSwallowCommunicateReply(t *testing.T) {
	t.Parallel()
	blockCmd := `printf 'batch blocks the loop\n' >&2; exit 2`
	mats := []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": blockCmd}}}}

	reply := "Here is your answer."
	f := newPostToolBatchFixture(t, mats, func(round int, req llm.Request) llm.Response {
		if round > 0 {
			t.Fatalf("a communicate round must end the turn; reached request %d", round)
		}
		return agenttest.ToolCallResponse(batchShellCall("shell-0"), communicateCall("c1", reply))
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := f.sess.ProcessInput(ctx, "do it", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if strings.TrimSpace(out) != reply {
		t.Fatalf("ProcessInput returned %q, want the communicate reply %q (the block must not pre-empt it)", out, reply)
	}
	if got := f.sess.State(); got != SessionIdle {
		t.Fatalf("state = %q, want %q: a blocked batch on a communicate round settles idle", got, SessionIdle)
	}
}

// TestPostToolBatch_BlockDoesNotStrandPendingAsk proves a round posting ask_user
// stays awaiting when the batch hook blocks: the ask boundary wins, so the
// question is not abandoned behind a failure boundary.
func TestPostToolBatch_BlockDoesNotStrandPendingAsk(t *testing.T) {
	t.Parallel()
	blockCmd := `printf 'batch blocks the loop\n' >&2; exit 2`
	mats := []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": blockCmd}}}}

	f := newPostToolBatchFixture(t, mats, func(round int, req llm.Request) llm.Response {
		if round > 0 {
			t.Fatalf("an ask round must end the turn; reached request %d", round)
		}
		return agenttest.ToolCallResponse(agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid()))
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := f.sess.ProcessInput(ctx, "which db?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := f.sess.State(); got != SessionAwaiting {
		t.Fatalf("state = %q, want %q: a batch block must not strand the posted question", got, SessionAwaiting)
	}
	if got := f.sess.askPendingCount(); got != 1 {
		t.Fatalf("askPendingCount = %d, want 1", got)
	}
}

// TestPostToolBatch_BlockEndsTheLoopWhenNothingElseDoes proves the block is
// applied on an ordinary round: the reason reaches the user and the loop stops
// before another request, with the tool results already persisted.
func TestPostToolBatch_BlockEndsTheLoopWhenNothingElseDoes(t *testing.T) {
	t.Parallel()
	blockCmd := `printf 'batch blocks the loop\n' >&2; exit 2`
	mats := []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": blockCmd}}}}

	f := newPostToolBatchFixture(t, mats, func(round int, req llm.Request) llm.Response {
		if round > 0 {
			t.Fatalf("the batch block must end the loop; reached request %d", round)
		}
		return agenttest.ToolCallResponse(batchShellCall("shell-0"))
	})

	var warnings []events.WarningData
	warningsDone := make(chan struct{})
	go func() {
		defer close(warningsDone)
		for ev := range f.sess.Events() {
			if w, ok := ev.Data.(events.WarningData); ok {
				warnings = append(warnings, w)
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := f.sess.ProcessInput(ctx, "run a tool", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	f.sess.Close()
	<-warningsDone

	if got := len(f.choice.Requests()); got != 1 {
		t.Fatalf("model requests = %d, want 1: the block stops the loop before the next request", got)
	}
	if !warningContains(warnings, "batch blocks the loop") {
		t.Fatalf("warnings = %+v, want the block reason delivered as a user-visible warning", warnings)
	}
	if _, ok := findToolResultInHistory(f.sess.history, "shell-0"); !ok {
		t.Fatal("the round's tool result is missing from history: results are persisted before the hook fires")
	}
	var steering []schema.Turn
	for _, turn := range f.sess.history {
		if turn.Kind == schema.TurnSteering && turn.SteeringKind == events.SteeringKindHookContext {
			steering = append(steering, turn)
		}
	}
	if len(steering) != 1 || !strings.Contains(steering[0].Message.Text(), "batch blocks the loop") {
		t.Fatalf("hook-context steering turns = %+v, want one carrying the block reason", steering)
	}
}

func warningContains(warnings []events.WarningData, want string) bool {
	for _, w := range warnings {
		if strings.Contains(w.Message, want) {
			return true
		}
	}
	return false
}

// TestPostToolBatch_NoCallsMeansNoHook pins the "batch of nothing has no
// tool_calls" rule: a round that executed no tools must not fire the event. The
// rounds after the shell round answer with bare text, which execute nothing (and
// retry until the bare-text budget is spent), so the hook must fire exactly once.
func TestPostToolBatch_NoCallsMeansNoHook(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "runs")
	contextCmd := "printf 'run\\n' >> " + shellquote.Literal(marker)
	mats := []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": contextCmd}}}}

	f := newPostToolBatchFixture(t, mats, func(round int, req llm.Request) llm.Response {
		if round == 0 {
			return agenttest.ToolCallResponse(batchShellCall("shell-0"))
		}
		return textResponse("bare text, no tool call")
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// The bare-text rounds exhaust their retry budget, so the turn ends in an
	// error; that is both expected and irrelevant to the hook count.
	if _, err := f.sess.ProcessInput(ctx, "run a tool", nil); err == nil {
		t.Fatal("ProcessInput: want the bare-text retry budget to exhaust, got nil")
	}
	if got := postToolBatchRunCount(t, marker); got != 1 {
		t.Fatalf("hook runs = %d, want 1: only the shell round fires the event, not the tool-free rounds", got)
	}
}

// TestPostToolBatch_RunnerIsWired proves the session's runner actually offers
// RunPostToolBatch with the registered hook, so a wiring regression fails here
// rather than as a silent missing context.
func TestPostToolBatch_RunnerIsWired(t *testing.T) {
	t.Parallel()
	mats := []any{map[string]any{"matcher": "Bash", "hooks": []any{map[string]any{
		"type": "command", "timeout": 5,
		"command": `printf '%s' '{"hookSpecificOutput":{"hookEventName":"PostToolBatch","additionalContext":"wired"}}'`,
	}}}}
	f := newPostToolBatchFixture(t, mats, func(round int, req llm.Request) llm.Response { return agenttest.FinalResponse("done") })
	res := f.sess.hookRunner.RunPostToolBatch(context.Background(), hooks.Input{HookEventName: string(plugin.HookPostToolBatch)})
	if len(res.ModelContext) != 1 || res.ModelContext[0] != "wired" {
		t.Fatalf("RunPostToolBatch = %+v, want the hook's context despite its Bash matcher", res)
	}
}

// TestPostToolBatch_ToolCallsCarryClaudeNameAndModelOutput covers the session's
// own batch rendering, which the hand-built Input in the runner test cannot:
// tool_name is the Claude name for the canonical tool, and tool_response is
// res.Output (the model-facing text), not res.FullOutput.
//
// The probe is a TextResult whose Output and FullOutput differ, so swapping one
// for the other here fails. It also proves the round's batch hook saw both calls.
func TestPostToolBatch_ToolCallsCarryClaudeNameAndModelOutput(t *testing.T) {
	t.Parallel()
	f, capturedCalls := newPostToolBatchCaptureFixture(t, func(round int, req llm.Request) llm.Response {
		if round == 0 {
			return agenttest.ToolCallResponse(batchShellCall("shell-0"))
		}
		return agenttest.FinalResponse("done")
	})
	f.sess.registerTool("read_file", "returns distinct model and event text",
		map[string]any{
			"type":       "object",
			"properties": map[string]any{"file_path": map[string]any{"type": "string"}},
		},
		func(context.Context, any) (any, error) {
			return tool.TextResult{Output: "model-facing text", FullOutput: "event-facing text"}, nil
		})
	res := f.sess.execTool(context.Background(), llm.ToolCallData{
		ID:        "read-0",
		Name:      "read_file",
		Arguments: json.RawMessage(`{"file_path":"/tmp/x"}`),
	}, "")
	if res.IsError {
		t.Fatalf("read_file probe failed: %s", res.Output)
	}
	if res.Output == res.FullOutput {
		t.Fatalf("probe Output %q equals FullOutput; the assertion could not tell them apart", res.Output)
	}

	// Render the batch the round tail renders, so the assertion covers the
	// session's mapping rather than a hand-built Input.
	hi := f.sess.hookInput(plugin.HookPostToolBatch)
	hi.ToolCalls = f.sess.batchToolCalls([]llm.ToolCallData{{
		ID:        "read-0",
		Name:      "read_file",
		Arguments: json.RawMessage(`{"file_path":"/tmp/x"}`),
	}}, []tool.ExecResult{res})
	batchRes := f.sess.hookRunner.RunPostToolBatch(context.Background(), hi)
	if len(batchRes.UserMessages) != 0 || len(batchRes.ModelContext) != 0 {
		t.Fatalf("capture hook produced output: %+v", batchRes)
	}

	captured := capturedCalls()
	if len(captured) != 1 {
		t.Fatalf("tool_calls = %+v, want one entry", captured)
	}
	call := captured[0]
	if call.ToolName != "Read" {
		t.Errorf("tool_calls[0].tool_name = %q, want the Claude name %q", call.ToolName, "Read")
	}
	if call.ToolResponse != "model-facing text" {
		t.Errorf("tool_calls[0].tool_response = %q, want the model-facing Output %q", call.ToolResponse, "model-facing text")
	}
	if call.ToolUseID != "read-0" {
		t.Errorf("tool_calls[0].tool_use_id = %q, want read-0", call.ToolUseID)
	}
	if got := call.ToolInput["file_path"]; got != "/tmp/x" {
		t.Errorf("tool_calls[0].tool_input.file_path = %v, want /tmp/x", got)
	}
}

// TestPostToolBatch_RejectedArgumentsAndSynthesizedCallID pins #6020's two
// edge cases in the session's own batch rendering: a call whose raw arguments
// fail validation carries no tool_input (the same omission PostToolUse makes),
// and a call the provider sent without an ID resolves the CallID dispatch
// synthesized for it, so the event names the call that actually ran. The
// batch is sent through the registered PostToolBatch hook, and the captured
// hook input is asserted, so a regression fails where the hook sees it.
func TestPostToolBatch_RejectedArgumentsAndSynthesizedCallID(t *testing.T) {
	t.Parallel()
	f, capturedCalls := newPostToolBatchCaptureFixture(t, func(round int, req llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	})

	const synthesized = "batch-synthesized-1"
	// Dispatch records the arguments a call actually ran with under the
	// synthesized ID. Resolving that ID after the batch lookup would show the
	// originals instead, so the repaired command below is what the event must
	// carry for the id-less call.
	f.sess.recordDispatchedToolArguments(llm.ToolCallData{
		ID:        synthesized,
		Arguments: json.RawMessage(`{"command":"echo repaired","description":"batch test"}`),
	})
	valid := batchShellCall("batch-valid-0")
	calls := []llm.ToolCallData{
		valid,
		// Invalid UTF-8 is the shape only the prevalidation bound rejects;
		// json.Unmarshal would lossily replace it and decode the rest.
		{ID: "batch-invalid-1", Name: "exec_command", Type: "function", Arguments: json.RawMessage("{\"command\":\"\xff\"}")},
		{Name: "exec_command", Type: "function", Arguments: valid.Arguments},
	}
	results := []tool.ExecResult{
		{CallID: "batch-valid-0", Output: "ok"},
		{CallID: "batch-invalid-1", Output: "invalid arguments", IsError: true},
		{CallID: synthesized, Output: "ok"},
	}

	batch := f.sess.batchToolCalls(calls, results)
	if len(batch) != len(calls) {
		t.Fatalf("batchToolCalls returned %d entries, want %d", len(batch), len(calls))
	}
	if batch[0].ToolInput["command"] != "echo ok" {
		t.Fatalf("valid call tool_input = %v, want the decoded arguments", batch[0].ToolInput)
	}
	if batch[1].ToolInput != nil {
		t.Fatalf("rejected raw arguments produced tool_input %v, want nil", batch[1].ToolInput)
	}
	if batch[2].ToolUseID != synthesized {
		t.Fatalf("id-less call tool_use_id = %q, want the synthesized CallID %q", batch[2].ToolUseID, synthesized)
	}
	if got := batch[2].ToolInput["command"]; got != "echo repaired" {
		t.Fatalf("id-less call tool_input = %v, want the dispatched repaired arguments", batch[2].ToolInput)
	}

	hi := f.sess.hookInput(plugin.HookPostToolBatch)
	hi.ToolCalls = batch
	batchRes := f.sess.hookRunner.RunPostToolBatch(context.Background(), hi)
	if len(batchRes.UserMessages) != 0 || len(batchRes.ModelContext) != 0 {
		t.Fatalf("capture hook produced output: %+v", batchRes)
	}

	captured := capturedCalls()
	if len(captured) != len(calls) {
		t.Fatalf("captured tool_calls = %+v, want %d entries", captured, len(calls))
	}
	if captured[1].ToolInput != nil {
		t.Errorf("captured rejected call tool_input = %v, want nil", captured[1].ToolInput)
	}
	if captured[2].ToolUseID != synthesized {
		t.Errorf("captured id-less call tool_use_id = %q, want %q", captured[2].ToolUseID, synthesized)
	}
	if got := captured[2].ToolInput["command"]; got != "echo repaired" {
		t.Errorf("captured id-less call tool_input = %v, want the dispatched repaired arguments", captured[2].ToolInput)
	}
}

// TestPostToolBatch_DeniedCallKeepsSpelledToolInput pins the batch rendering of
// a call a PreToolUse hook denied. Nothing recorded dispatched arguments, so
// the fallback must be the call's wire spelling: HTML escaping expands `<`,
// `>`, and `&`, and here the canonical bytes cross the 2 MiB argument cap while
// the provider's formatted original stays under it. Falling back to Arguments
// therefore drops tool_input entirely.
func TestPostToolBatch_DeniedCallKeepsSpelledToolInput(t *testing.T) {
	t.Parallel()
	f, capturedCalls := newPostToolBatchCaptureFixture(t, func(round int, req llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	})
	// cat drains the oversized hook input so the deny's own output still lands.
	denyCmd := `cat >/dev/null; printf '%s' '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"denied by batch test"}}'`
	f.sess.hookRunner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{Matcher: "Grep", Type: "command", Command: denyCmd, Timeout: 10})

	const want = "<x&y>"
	payload := strings.Repeat(want, 120_000)
	spelling := `{ "pattern" : "` + payload + `" }`
	canonical, kept := llm.NormalizeToolArguments([]byte(spelling))
	if kept == "" {
		t.Fatal("test setup: NormalizeToolArguments kept no spelling")
	}
	if len(spelling) > tool.MaxToolArgumentBytes || len(canonical) <= tool.MaxToolArgumentBytes {
		t.Fatalf("test setup: spelling %d bytes, canonical %d bytes, want spelling under and canonical over the %d-byte cap",
			len(spelling), len(canonical), tool.MaxToolArgumentBytes)
	}
	call := llm.ToolCallData{ID: "denied-spelled", Name: "grep", Arguments: canonical, ArgumentsSpelling: kept, Type: "function"}
	res := f.sess.execTool(context.Background(), call, "")
	if !res.IsError || res.PrevalOnly || res.Rejected {
		t.Fatalf("denied grep = %+v, want a plain PreToolUse deny", res)
	}
	batch := f.sess.batchToolCalls([]llm.ToolCallData{call}, []tool.ExecResult{res})
	if len(batch) != 1 {
		t.Fatalf("batchToolCalls = %+v, want one entry", batch)
	}
	f.sess.mu.Lock()
	_, dispatched := f.sess.dispatchedToolArgs[call.ID]
	f.sess.mu.Unlock()
	if dispatched {
		t.Fatalf("denied call %q has a dispatch record, so the batch input did not come from the fallback", call.ID)
	}
	hi := f.sess.hookInput(plugin.HookPostToolBatch)
	hi.ToolCalls = batch
	batchRes := f.sess.hookRunner.RunPostToolBatch(context.Background(), hi)
	if len(batchRes.UserMessages) != 0 || len(batchRes.ModelContext) != 0 {
		t.Fatalf("capture hook produced output: %+v", batchRes)
	}
	captured := capturedCalls()
	if len(captured) != 1 {
		t.Fatalf("captured tool_calls = %d, want 1", len(captured))
	}
	for name, got := range map[string]any{"batch": batch[0].ToolInput["pattern"], "captured": captured[0].ToolInput["pattern"]} {
		if got != payload {
			t.Fatalf("%s tool_input.pattern = %d chars, want the spelled %d-char value", name, len(fmt.Sprint(got)), len(payload))
		}
	}
}
