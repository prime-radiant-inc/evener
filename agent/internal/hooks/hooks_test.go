package hooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/cappedoutput"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/llm"
)

// TestInput_PromptFieldMarshalsAlongsideUserPrompt verifies that a
// UserPromptSubmit-style Input carries the official Claude "prompt" field as well
// as the legacy "user_prompt" alias, with the same value. A Claude-style hook
// reads "prompt"; before this fix evener sent only "user_prompt" (Fix 5).
func TestInput_PromptFieldMarshalsAlongsideUserPrompt(t *testing.T) {
	t.Parallel()
	in := Input{
		HookEventName: "UserPromptSubmit",
		Prompt:        "do the thing",
		UserPrompt:    "do the thing",
	}
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if m["prompt"] != "do the thing" {
		t.Errorf("prompt = %v, want %q", m["prompt"], "do the thing")
	}
	if m["user_prompt"] != "do the thing" {
		t.Errorf("user_prompt = %v, want %q", m["user_prompt"], "do the thing")
	}
}

// --- Task 8: Command Hook Execution ---

func TestExecuteCommandHook(t *testing.T) {
	t.Parallel()
	hook := plugin.RegisteredHook{
		Type:      "command",
		Command:   "cat",
		Timeout:   5,
		PluginDir: "/tmp",
	}
	input := Input{
		SessionID:     "sess-123",
		CWD:           "/tmp",
		HookEventName: "PreToolUse",
		ToolName:      "Write",
	}

	result, err := executeCommandHook(context.Background(), hook, input, newSystemCommandHookRuntime())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.ExitCode != 0 {
		t.Errorf("ExitCode = %d, want 0", result.ExitCode)
	}
	// cat echoes stdin, so output should contain the JSON input
	if !strings.Contains(result.Stdout, "sess-123") {
		t.Errorf("stdout should contain session_id, got %q", result.Stdout)
	}
	if !strings.Contains(result.Stdout, "PreToolUse") {
		t.Errorf("stdout should contain hook_event_name, got %q", result.Stdout)
	}
}

func TestExecuteCommandHook_Timeout(t *testing.T) {
	t.Parallel()
	hook := plugin.RegisteredHook{
		Type:      "command",
		Command:   "sleep 60",
		Timeout:   1,
		PluginDir: "/tmp",
	}
	input := Input{
		CWD:           "/tmp",
		HookEventName: "PreToolUse",
	}

	_, err := executeCommandHook(context.Background(), hook, input, newSystemCommandHookRuntime())
	if err == nil {
		t.Fatal("expected error for timeout")
	}
	if !strings.Contains(err.Error(), "killed") && !strings.Contains(err.Error(), "deadline") {
		t.Errorf("error should indicate timeout/kill, got %q", err.Error())
	}
}

func TestExecuteCommandHook_ExitCode2(t *testing.T) {
	t.Parallel()
	hook := plugin.RegisteredHook{
		Type:      "command",
		Command:   "exit 2",
		Timeout:   5,
		PluginDir: "/tmp",
	}
	input := Input{
		CWD:           "/tmp",
		HookEventName: "PreToolUse",
	}

	result, err := executeCommandHook(context.Background(), hook, input, newSystemCommandHookRuntime())
	// Non-zero exit is not a Go error — it's captured in ExitCode
	if err != nil {
		t.Fatalf("unexpected Go error: %v", err)
	}
	if result.ExitCode != 2 {
		t.Errorf("ExitCode = %d, want 2", result.ExitCode)
	}
}

func TestExecuteCommandHook_Environment(t *testing.T) {
	t.Parallel()
	hook := plugin.RegisteredHook{
		Type:      "command",
		Command:   "echo CLAUDE_PLUGIN=$CLAUDE_PLUGIN_ROOT PLUGIN=$PLUGIN_ROOT PROJECT=$CLAUDE_PROJECT_DIR",
		Timeout:   5,
		PluginDir: "/my/plugin/dir",
	}
	project := t.TempDir()
	input := Input{
		CWD:           project,
		HookEventName: "PreToolUse",
	}

	result, err := executeCommandHook(context.Background(), hook, input, newSystemCommandHookRuntime())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(result.Stdout, "CLAUDE_PLUGIN=/my/plugin/dir") {
		t.Errorf("stdout should contain CLAUDE_PLUGIN=/my/plugin/dir, got %q", result.Stdout)
	}
	if !strings.Contains(result.Stdout, "PLUGIN=/my/plugin/dir") {
		t.Errorf("stdout should contain PLUGIN=/my/plugin/dir, got %q", result.Stdout)
	}
	if !strings.Contains(result.Stdout, "PROJECT="+project) {
		t.Errorf("stdout should contain PROJECT=%s, got %q", project, result.Stdout)
	}
}

// TestExecuteCommandHookRunsInTheSessionDirectory: a hook acts on the session's
// tree, so a relative path or a git command it runs resolves against the
// session's working directory, never evener's own process directory.
func TestExecuteCommandHookRunsInTheSessionDirectory(t *testing.T) {
	t.Parallel()
	session, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hook := plugin.RegisteredHook{Type: "command", Command: "pwd -P", Timeout: 5}
	result, err := executeCommandHook(context.Background(), hook, Input{CWD: session, HookEventName: "PreToolUse"}, newSystemCommandHookRuntime())
	if err != nil {
		t.Fatalf("executeCommandHook: %v", err)
	}
	if got := strings.TrimSpace(result.Stdout); got != session {
		t.Errorf("hook ran in %q, want the session directory %q", got, session)
	}
}

// TestExecuteCommandHook_OfficialEnv verifies that CLAUDE_EFFORT is set from
// input.Effort and that the existing CLAUDE_PLUGIN_ROOT / PLUGIN_ROOT aliases
// are still present. CLAUDE_CODE_REMOTE is intentionally not set here.
// Tier: CLAUDE_EFFORT = claude-compatible-subset; PLUGIN_ROOT = evener-native.
func TestExecuteCommandHook_OfficialEnv(t *testing.T) {
	t.Parallel()
	hook := plugin.RegisteredHook{
		Type:      "command",
		Timeout:   5,
		PluginDir: "/pd",
		Command:   "echo EFFORT=$CLAUDE_EFFORT PLUGIN=$PLUGIN_ROOT CR=$CLAUDE_PLUGIN_ROOT",
	}
	res, err := executeCommandHook(context.Background(), hook, Input{CWD: t.TempDir(), HookEventName: "X", Effort: &Effort{Level: "high"}}, newSystemCommandHookRuntime())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Stdout, "PLUGIN=/pd") || !strings.Contains(res.Stdout, "CR=/pd") {
		t.Fatalf("plugin env missing: %q", res.Stdout)
	}
	if !strings.Contains(res.Stdout, "EFFORT=high") {
		t.Fatalf("CLAUDE_EFFORT missing: %q", res.Stdout)
	}
}

// TestExecuteCommandHook_OfficialEnv_NoEffort verifies that CLAUDE_EFFORT is
// not set (empty) when input.Effort is empty.
func TestExecuteCommandHook_OfficialEnv_NoEffort(t *testing.T) {
	// Simulate evener itself running under an agent that exports CLAUDE_EFFORT:
	// the parent's value must not leak into hooks when the session has none.
	t.Setenv("CLAUDE_EFFORT", "high")
	hook := plugin.RegisteredHook{
		Type:      "command",
		Timeout:   5,
		PluginDir: "/pd",
		Command:   "echo EFFORT=$CLAUDE_EFFORT",
	}
	res, err := executeCommandHook(context.Background(), hook, Input{CWD: t.TempDir(), HookEventName: "X"}, newSystemCommandHookRuntime())
	if err != nil {
		t.Fatal(err)
	}
	// When Effort is empty, CLAUDE_EFFORT should not be set → the shell expands
	// $CLAUDE_EFFORT to an empty string, so we get "EFFORT=" with nothing after.
	if strings.Contains(res.Stdout, "EFFORT=high") || strings.Contains(res.Stdout, "EFFORT=low") {
		t.Fatalf("CLAUDE_EFFORT should be unset when Effort is empty, got: %q", res.Stdout)
	}
}

// --- Task 9: Prompt Hook Execution ---

type mockPromptHookClient struct {
	response string
	err      error
	lastReq  llm.Request // captured for inspection
}

func (m *mockPromptHookClient) Generate(ctx context.Context, req llm.Request) (llm.Response, error) {
	m.lastReq = req
	if m.err != nil {
		return llm.Response{}, m.err
	}
	return llm.Response{
		Message: llm.Message{
			Role:    llm.RoleAssistant,
			Content: []llm.ContentPart{{Kind: llm.ContentText, Text: m.response}},
		},
	}, nil
}

func TestSubstituteHookVariables(t *testing.T) {
	t.Parallel()
	input := Input{
		ToolName:   "Write",
		ToolInput:  map[string]any{"file": "test.go", "content": "hello"},
		ToolResult: "file written successfully",
		UserPrompt: "write a test",
		Message:    "disk is full",
	}

	prompt := "Tool: $TOOL_NAME, Input: $TOOL_INPUT, Result: $TOOL_RESULT, Prompt: $USER_PROMPT, Message: $MESSAGE"
	result := substituteHookVariables(prompt, input)

	if !strings.Contains(result, "Tool: Write") {
		t.Errorf("expected TOOL_NAME substitution, got %q", result)
	}
	if !strings.Contains(result, `"file":"test.go"`) {
		t.Errorf("expected TOOL_INPUT JSON substitution, got %q", result)
	}
	if !strings.Contains(result, "Result: file written successfully") {
		t.Errorf("expected TOOL_RESULT substitution, got %q", result)
	}
	if !strings.Contains(result, "Prompt: write a test") {
		t.Errorf("expected USER_PROMPT substitution, got %q", result)
	}
	if !strings.Contains(result, "Message: disk is full") {
		t.Errorf("expected MESSAGE substitution, got %q", result)
	}
}

func TestSubstituteHookVariables_EmptyValues(t *testing.T) {
	t.Parallel()
	input := Input{} // all zero values

	prompt := "Tool: $TOOL_NAME, Input: $TOOL_INPUT, Result: $TOOL_RESULT, Prompt: $USER_PROMPT"
	result := substituteHookVariables(prompt, input)

	if !strings.Contains(result, "Tool: ") {
		t.Errorf("expected empty TOOL_NAME, got %q", result)
	}
	if !strings.Contains(result, "Input: null") {
		t.Errorf("expected null TOOL_INPUT, got %q", result)
	}
	if !strings.Contains(result, "Result: null") {
		t.Errorf("expected null TOOL_RESULT, got %q", result)
	}
	if !strings.Contains(result, "Prompt: null") {
		t.Errorf("expected null USER_PROMPT, got %q", result)
	}
}

func TestExecutePromptHook(t *testing.T) {
	t.Parallel()
	client := &mockPromptHookClient{response: "approve"}
	hook := plugin.RegisteredHook{
		Type:    "prompt",
		Prompt:  "Check $TOOL_NAME usage",
		Timeout: 30,
	}
	input := Input{
		ToolName:      "Write",
		HookEventName: "PreToolUse",
	}

	result, err := executePromptHook(context.Background(), client, "default-model", hook, input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Stdout != "approve" {
		t.Errorf("Stdout = %q, want %q", result.Stdout, "approve")
	}
	if result.ExitCode != 0 {
		t.Errorf("ExitCode = %d, want 0", result.ExitCode)
	}
	// The prompt hook must substitute $TOOL_NAME before sending to the LLM.
	// If substituteHookVariables is skipped, the LLM receives the raw template
	// "Check $TOOL_NAME usage" instead of the expected "Check Write usage".
	if got := client.lastReq.Messages[0].Text(); got != "Check Write usage" {
		t.Errorf("LLM received unsubstituted prompt: got %q, want %q", got, "Check Write usage")
	}
}

func TestExecutePromptHook_UsesHookModel(t *testing.T) {
	t.Parallel()
	client := &mockPromptHookClient{response: "ok"}
	hook := plugin.RegisteredHook{
		Type:   "prompt",
		Prompt: "check",
		Model:  "custom-model-v2",
	}
	input := Input{HookEventName: "PreToolUse"}

	_, err := executePromptHook(context.Background(), client, "default-model", hook, input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if client.lastReq.Model != "custom-model-v2" {
		t.Errorf("Model = %q, want %q", client.lastReq.Model, "custom-model-v2")
	}
}

// --- Task 10: Runner ---

// rendezvousHookRuntime holds each hook until all of them have started, so only
// hooks that run at the same time complete.
type rendezvousHookRuntime struct {
	started sync.WaitGroup
}

func (r *rendezvousHookRuntime) Environ() []string { return nil }

func (r *rendezvousHookRuntime) Run(_ context.Context, invocation commandHookInvocation) (hookResult, error) {
	r.started.Done()
	all := make(chan struct{})
	go func() { r.started.Wait(); close(all) }()
	select {
	case <-all:
		return hookResult{Stdout: "ran beside the other hook"}, nil
	case <-time.After(invocation.Timeout):
		return hookResult{}, errors.New("no other hook started")
	}
}

func TestHookRunner_ParallelExecution(t *testing.T) {
	t.Parallel()
	runner := newRunner(nil, "")
	runtime := &rendezvousHookRuntime{}
	runtime.started.Add(2)
	runner.commandHookRuntime = runtime
	hook := plugin.RegisteredHook{Matcher: "*", Type: "command", Command: "unused", Timeout: 5}
	runner.Add(plugin.HookSessionStart, hook, hook)

	result := runner.RunSessionStartFor(context.Background(), Input{HookEventName: "SessionStart"}, plugin.SessionStartKindStartup)
	// SessionStart is a context event, so plain stdout routes to ModelContext.
	if len(result.ModelContext) != 2 {
		t.Fatalf("hooks that met = %v, want both", result.ModelContext)
	}
}

func TestHookRunner_SessionStartUsesExplicitKind(t *testing.T) {
	t.Parallel()
	runner := newRunner(nil, "")
	runner.Add(plugin.HookSessionStart, plugin.RegisteredHook{
		Matcher: "startup|clear|compact",
		Type:    "command",
		Command: "echo lifecycle-bootstrap",
		Timeout: 5,
	})

	input := Input{
		CWD:           "/tmp",
		HookEventName: "SessionStart",
	}

	if got := runner.RunSessionStartFor(context.Background(), input, plugin.SessionStartKindResume); len(got.ModelContext) != 0 {
		t.Fatalf("resume SessionStart matched startup-only hook: %+v", got.ModelContext)
	}
	if got := runner.RunSessionStartFor(context.Background(), input, plugin.SessionStartKindStartup); len(got.ModelContext) != 1 {
		t.Fatalf("startup SessionStart model context = %d, want 1", len(got.ModelContext))
	}
	if got := runner.RunSessionStartFor(context.Background(), input, plugin.SessionStartKindClear); len(got.ModelContext) != 1 {
		t.Fatalf("clear SessionStart model context = %d, want 1", len(got.ModelContext))
	}
}

func TestHookRunner_NoHooks(t *testing.T) {
	t.Parallel()
	runner := newRunner(nil, "")
	input := Input{
		CWD:           "/tmp",
		HookEventName: "PreToolUse",
		ToolName:      "Write",
	}

	preResult := runner.RunPreToolUse(context.Background(), input)
	if preResult.Denied {
		t.Error("empty runner should not deny")
	}
	if len(preResult.ModelContext) != 0 || len(preResult.UserMessages) != 0 {
		t.Error("empty runner should have no messages")
	}

	StopResult := runner.RunStop(context.Background(), input)
	if StopResult.Blocked {
		t.Error("empty runner should not block")
	}

	hookResult := runner.RunPostToolUse(context.Background(), input)
	if len(hookResult.ModelContext) != 0 || len(hookResult.UserMessages) != 0 {
		t.Error("empty runner should have no messages")
	}
}

func TestHookRunner_ToolNameMapping(t *testing.T) {
	t.Parallel()
	runner := newRunner(nil, "")
	// Register a hook that matches Claude name "Write"
	runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{
		Matcher: "Write",
		Type:    "command",
		Command: "echo matched",
		Timeout: 5,
	})

	// Pass evener tool name "write_file" — should match after conversion to "Write"
	matched := runner.MatchHooks(plugin.HookPreToolUse, "Write")
	if len(matched) != 1 {
		t.Fatalf("expected 1 match for Claude name Write, got %d", len(matched))
	}

	// RunPreToolUse must convert the evener tool name "write_file" to "Write" before
	// matching, so the hook registered for "Write" actually fires. The hook's stdout
	// "matched" routes to UserMessages for non-context PreToolUse events.
	input := Input{
		CWD:           "/tmp",
		HookEventName: "PreToolUse",
		ToolName:      "write_file", // evener name; must be converted to "Write" for matching
	}
	result := runner.RunPreToolUse(context.Background(), input)
	if len(result.UserMessages) == 0 || !strings.Contains(result.UserMessages[0], "matched") {
		t.Errorf("RunPreToolUse with evener tool name 'write_file' should have matched the 'Write' hook and run it; got UserMessages=%v", result.UserMessages)
	}
}

// --- Task 11: Hook Output Parsing ---

func TestParseHookOutput_PlainText(t *testing.T) {
	t.Parallel()
	result := parseHookOutput("some plain text output", 0, nil)
	if result.SystemMessage != "some plain text output" {
		t.Errorf("SystemMessage = %q, want %q", result.SystemMessage, "some plain text output")
	}
	if result.PermissionDecision != "" {
		t.Error("plain text should not set a permission decision")
	}
	if result.Blocked {
		t.Error("plain text should not be blocked")
	}
	if result.IsError {
		t.Error("plain text should not be error")
	}
	if !result.Continue {
		t.Error("plain text should have Continue=true")
	}
}

func TestParseHookOutput_StructuredJSON(t *testing.T) {
	t.Parallel()
	output := `{"continue": false, "suppressOutput": true, "systemMessage": "pausing"}`
	result := parseHookOutput(output, 0, nil)
	if result.Continue {
		t.Error("expected Continue=false")
	}
	if !result.SuppressOutput {
		t.Error("expected SuppressOutput=true")
	}
	if result.SystemMessage != "pausing" {
		t.Errorf("SystemMessage = %q, want %q", result.SystemMessage, "pausing")
	}
}

func TestParseHookOutput_PermissionDecisionAllow(t *testing.T) {
	t.Parallel()
	o := parseHookOutput(`{"hookSpecificOutput":{"permissionDecision":"allow","permissionDecisionReason":"looks fine"}}`, 0, nil)
	if o.PermissionDecision != "allow" {
		t.Fatalf("PermissionDecision = %q, want allow", o.PermissionDecision)
	}
	if o.PermissionReason != "looks fine" {
		t.Fatalf("PermissionReason = %q, want \"looks fine\"", o.PermissionReason)
	}
}

func TestParseHookOutput_DeprecatedTopLevelDecision(t *testing.T) {
	t.Parallel()
	approve := parseHookOutput(`{"decision":"approve","reason":"ok"}`, 0, nil)
	if approve.PermissionDecision != "allow" {
		t.Fatalf("approve -> PermissionDecision = %q, want allow", approve.PermissionDecision)
	}
	if approve.PermissionReason != "ok" {
		t.Fatalf("top-level reason -> PermissionReason = %q, want ok", approve.PermissionReason)
	}
	both := parseHookOutput(`{"decision":"approve","hookSpecificOutput":{"permissionDecision":"deny"}}`, 0, nil)
	if both.PermissionDecision != "deny" {
		t.Fatalf("preferred should win: PermissionDecision = %q, want deny", both.PermissionDecision)
	}
}

func TestParseHookOutput_SystemMessageIsJSONField(t *testing.T) {
	t.Parallel()
	plain := parseHookOutput("hello", 0, nil)
	if plain.SystemMessageIsJSONField {
		t.Fatal("plain stdout must have SystemMessageIsJSONField=false")
	}
	jsonField := parseHookOutput(`{"systemMessage":"hi"}`, 0, nil)
	if !jsonField.SystemMessageIsJSONField {
		t.Fatal("JSON systemMessage field must have SystemMessageIsJSONField=true")
	}
	errOut := parseHookOutput("boom", 2, nil)
	if errOut.SystemMessageIsJSONField {
		t.Fatal("exit!=0 stderr must have SystemMessageIsJSONField=false")
	}
}

func TestParseHookOutput_StopBlock(t *testing.T) {
	t.Parallel()
	output := `{"decision": "block", "reason": "not ready to stop"}`
	result := parseHookOutput(output, 0, nil)
	if !result.Blocked {
		t.Error("expected Blocked=true")
	}
	if result.BlockReason != "not ready to stop" {
		t.Errorf("BlockReason = %q, want %q", result.BlockReason, "not ready to stop")
	}
}

func TestParseHookOutput_UpdatedInput(t *testing.T) {
	t.Parallel()
	output := `{"hookSpecificOutput":{"updatedInput":{"file_path":"/safe/path","content":"sanitized"}}}`
	result := parseHookOutput(output, 0, nil)
	if result.UpdatedInput == nil {
		t.Fatal("expected UpdatedInput to be non-nil")
	}
	if result.UpdatedInput["file_path"] != "/safe/path" {
		t.Errorf("file_path = %v, want %q", result.UpdatedInput["file_path"], "/safe/path")
	}
	if result.UpdatedInput["content"] != "sanitized" {
		t.Errorf("content = %v, want %q", result.UpdatedInput["content"], "sanitized")
	}
}

func TestParseHookOutput_EmptyOutput(t *testing.T) {
	t.Parallel()
	result := parseHookOutput("", 0, nil)
	if result.SystemMessage != "" {
		t.Errorf("SystemMessage = %q, want empty", result.SystemMessage)
	}
	if result.PermissionDecision != "" {
		t.Error("empty output should not set a permission decision")
	}
	if result.Blocked {
		t.Error("empty output should not block")
	}
	if !result.Continue {
		t.Error("empty output should have Continue=true")
	}
}

// Verify Input JSON marshaling is correct.
func TestHookInput_JSON(t *testing.T) {
	t.Parallel()
	input := Input{
		SessionID:     "s1",
		CWD:           "/tmp",
		HookEventName: "PreToolUse",
		ToolName:      "Write",
		ToolInput:     map[string]any{"file": "test.go"},
	}
	data, err := json.Marshal(input)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	s := string(data)
	if !strings.Contains(s, `"session_id":"s1"`) {
		t.Errorf("missing session_id in JSON: %s", s)
	}
	if !strings.Contains(s, `"tool_name":"Write"`) {
		t.Errorf("missing tool_name in JSON: %s", s)
	}
	// Empty fields should be omitted
	if strings.Contains(s, `"user_prompt"`) {
		t.Errorf("empty user_prompt should be omitted: %s", s)
	}
}

// --- Task 17: Runner event callback ---

func TestHookRunner_EmitsHookEvents(t *testing.T) {
	t.Parallel()
	runner := newRunner(nil, "")
	runner.Add(plugin.HookSessionStart, plugin.RegisteredHook{
		Matcher:    "*",
		Type:       "command",
		Command:    "echo hello",
		Timeout:    5,
		PluginName: "my-plugin",
	})

	var collected []events.SessionEvent
	runner.SetEventCallbackContext(func(_ context.Context, kind events.EventKind, data events.EventData) {
		collected = append(collected, events.SessionEvent{Kind: kind, Data: data})
	})

	input := Input{
		CWD:           "/tmp",
		HookEventName: "SessionStart",
	}
	runner.RunSessionStartFor(context.Background(), input, plugin.SessionStartKindStartup)

	// Should have emitted HookStart and HookEnd
	var starts, ends int
	for _, ev := range collected {
		switch ev.Kind {
		case events.EventHookStart:
			starts++
			d, ok := ev.Data.(events.HookStartData)
			if !ok {
				t.Fatal("HookStart data wrong type")
			}
			if d.Event != "SessionStart" {
				t.Errorf("Event = %q, want %q", d.Event, "SessionStart")
			}
			if d.HookType != "command" {
				t.Errorf("HookType = %q, want %q", d.HookType, "command")
			}
			if d.Matcher != "*" {
				t.Errorf("Matcher = %q, want %q", d.Matcher, "*")
			}
			if d.PluginName != "my-plugin" {
				t.Errorf("PluginName = %q, want %q", d.PluginName, "my-plugin")
			}
		case events.EventHookEnd:
			ends++
			d, ok := ev.Data.(events.HookEndData)
			if !ok {
				t.Fatal("HookEnd data wrong type")
			}
			if d.Event != "SessionStart" {
				t.Errorf("Event = %q, want %q", d.Event, "SessionStart")
			}
			if d.HookType != "command" {
				t.Errorf("HookType = %q, want %q", d.HookType, "command")
			}
			if d.PluginName != "my-plugin" {
				t.Errorf("PluginName = %q, want %q", d.PluginName, "my-plugin")
			}
			if d.DurationMS < 0 {
				t.Errorf("DurationMS = %d, want >= 0", d.DurationMS)
			}
		}
	}
	if starts != 1 {
		t.Errorf("expected 1 HookStart event, got %d", starts)
	}
	if ends != 1 {
		t.Errorf("expected 1 HookEnd event, got %d", ends)
	}
}

// --- Phase 1: Characterization tests (lock current behavior) ---

// TestMatchHooks_NegativeMatcherCoverage covers the 07-spec acceptance cases:
// pipe-list non-tool, MCP regex-vs-exact, and invalid-regex skip (no panic).
func TestMatchHooks_NegativeMatcherCoverage(t *testing.T) {
	t.Parallel()
	// Pipe-list: "startup|clear|compact" must not match "resume".
	r := newRunner(nil, "")
	r.Add(plugin.HookSessionStart, plugin.RegisteredHook{
		Matcher: "startup|clear|compact",
		Type:    "command",
		Command: "echo lifecycle",
		Timeout: 5,
	})
	if got := r.MatchHooks(plugin.HookSessionStart, "resume"); len(got) != 0 {
		t.Errorf("pipe-list: startup|clear|compact must not match resume; got %d", len(got))
	}
	if got := r.MatchHooks(plugin.HookSessionStart, "startup"); len(got) != 1 {
		t.Errorf("pipe-list: startup|clear|compact must match startup; got %d", len(got))
	}

	// MCP regex-vs-exact, on evener's registered names (no mcp__ prefix):
	// "memory__.*" (regex) matches; "memory" (exact) does not.
	r2 := newRunner(nil, "")
	r2.Add(plugin.HookPreToolUse,
		plugin.RegisteredHook{Matcher: "memory__.*", Type: "command", Command: "echo regex", Timeout: 5},
		plugin.RegisteredHook{Matcher: "memory", Type: "command", Command: "echo exact", Timeout: 5},
	)
	if got := r2.MatchHooks(plugin.HookPreToolUse, "memory__search"); len(got) != 1 {
		t.Errorf("MCP: regex memory__.* must match memory__search; got %d", len(got))
	}
	if got := r2.MatchHooks(plugin.HookPreToolUse, "memory__write"); len(got) != 1 {
		t.Errorf("MCP: regex memory__.* must match memory__write; got %d", len(got))
	}

	// Invalid regex: hook must be skipped, must not panic, and runner must not run it.
	r3 := newRunner(nil, "")
	r3.Add(plugin.HookPreToolUse, plugin.RegisteredHook{
		Matcher: "(",
		Type:    "command",
		Command: "echo should-not-run",
		Timeout: 5,
	})
	if got := r3.MatchHooks(plugin.HookPreToolUse, "Bash"); len(got) != 0 {
		t.Errorf("invalid regex: hook must be skipped; got %d matches", len(got))
	}
	// Ensure RunPreToolUse also does not panic with an invalid-regex hook.
	result := r3.RunPreToolUse(context.Background(), Input{
		CWD:           "/tmp",
		HookEventName: "PreToolUse",
		ToolName:      "Bash",
	})
	if result.Denied {
		t.Error("invalid regex hook must not cause denial")
	}
}

// TestMatchHooks_InvalidMatcherEmitsWarning verifies that an invalid-regex matcher
// produces exactly one loud, sanitized diagnostic naming the plugin, event, and
// matcher — now surfaced at LOAD time via Validate rather than at dispatch (the
// dispatch-time emit was the root of the Notification-hook recursion and the
// per-tool-call warning storm). MatchHooks itself must skip silently and emit
// nothing. The matcher string is the only matcher-derived data exposed; no
// payload is leaked.
func TestMatchHooks_InvalidMatcherEmitsWarning(t *testing.T) {
	t.Parallel()
	r := newRunner(nil, "")
	r.Add(plugin.HookPreToolUse, plugin.RegisteredHook{
		Matcher:    "(", // invalid regex
		Type:       "command",
		Command:    "echo should-not-run",
		Timeout:    5,
		PluginName: "broken-plugin",
	})

	// The dispatch path must be silent: skip the hook, emit nothing.
	var emitted int
	r.SetEventCallbackContext(func(_ context.Context, kind events.EventKind, data events.EventData) {
		emitted++
	})
	if got := r.MatchHooks(plugin.HookPreToolUse, "Bash"); len(got) != 0 {
		t.Fatalf("invalid regex: hook must be skipped; got %d matches", len(got))
	}
	if emitted != 0 {
		t.Fatalf("MatchHooks must not emit on dispatch; got %d events", emitted)
	}

	// The diagnostic is surfaced once at load time via Validate.
	diags := r.Validate()
	if len(diags) != 1 {
		t.Fatalf("expected exactly 1 invalid-matcher diagnostic, got %d", len(diags))
	}
	d := diags[0]
	if d.PluginName != "broken-plugin" {
		t.Errorf("PluginName = %q, want %q", d.PluginName, "broken-plugin")
	}
	if d.Event != string(plugin.HookPreToolUse) {
		t.Errorf("Event = %q, want %q", d.Event, plugin.HookPreToolUse)
	}
	if !strings.Contains(d.Message, "(") {
		t.Errorf("diagnostic message %q should name the offending matcher", d.Message)
	}
	if !strings.Contains(strings.ToLower(d.Message), "matcher") {
		t.Errorf("diagnostic message %q should explain the matcher is invalid", d.Message)
	}
}

// TestParseHookOutput_CurrentContracts_Characterization locks two behavioral contracts:
// exit code 2 → IsError=true with stdout as SystemMessage, and hookSpecificOutput.additionalContext
// is routed into AdditionalContext (separate from SystemMessage).
func TestParseHookOutput_CurrentContracts_Characterization(t *testing.T) {
	t.Parallel()
	if o := parseHookOutput("boom", 2, nil); !o.IsError || o.SystemMessage != "boom" {
		t.Fatalf("exit2 contract drifted: %+v", o)
	}
	o := parseHookOutput(`{"hookSpecificOutput":{"additionalContext":"ctx"}}`, 0, nil)
	if o.SystemMessage != "" {
		t.Fatalf("additionalContext must NOT fold into SystemMessage; SystemMessage=%q", o.SystemMessage)
	}
	if o.AdditionalContext != "ctx" {
		t.Fatalf("additionalContext must route to AdditionalContext; got %q", o.AdditionalContext)
	}
}

// --- Task 4: exec-form args + explicit shell selection ---

func TestExecuteCommandHook_ExecFormArgs(t *testing.T) {
	t.Parallel()
	hook := plugin.RegisteredHook{Type: "command", Command: "printf", Args: []string{"%s", "a b c"}, Timeout: 5, PluginDir: "/tmp"}
	res, err := executeCommandHook(context.Background(), hook, Input{CWD: "/tmp", HookEventName: "PreToolUse"}, newSystemCommandHookRuntime())
	if err != nil {
		t.Fatal(err)
	}
	if res.Stdout != "a b c" {
		t.Fatalf("exec-form stdout=%q want %q", res.Stdout, "a b c")
	}
}

func TestExecuteCommandHook_ExecForm_NoShellExpansion(t *testing.T) {
	t.Parallel()
	// In exec form, $HOME must NOT be expanded by a shell.
	hook := plugin.RegisteredHook{Type: "command", Command: "printf", Args: []string{"%s", "$HOME"}, Timeout: 5, PluginDir: "/tmp"}
	res, _ := executeCommandHook(context.Background(), hook, Input{CWD: "/tmp", HookEventName: "X"}, newSystemCommandHookRuntime())
	if res.Stdout != "$HOME" {
		t.Fatalf("exec-form expanded shell var: %q", res.Stdout)
	}
}

func TestExecuteCommandHook_UnknownShellRejected(t *testing.T) {
	t.Parallel()
	hook := plugin.RegisteredHook{Type: "command", Command: "echo x", Shell: "fish", Timeout: 5, PluginDir: "/tmp"}
	_, err := executeCommandHook(context.Background(), hook, Input{CWD: "/tmp", HookEventName: "X"}, newSystemCommandHookRuntime())
	if err == nil {
		t.Fatal("unknown shell should error")
	}
}

// TestHookInput_OfficialFields verifies that the new official Claude-compatible input
// fields serialize with the correct JSON tags and that legacy aliases are preserved.
func TestHookInput_OfficialFields(t *testing.T) {
	t.Parallel()
	b, _ := json.Marshal(Input{
		SessionID: "s", CWD: "/w", HookEventName: "PreToolUse", ToolName: "Bash",
		TranscriptPath: "/t.jsonl", PermissionMode: "default", ToolUseID: "call-1",
		ToolResponse: "ok", AgentID: "ag1", AgentType: "Explore",
		ToolResult: "ok", // legacy alias preserved
	})
	for _, w := range []string{`"transcript_path":"/t.jsonl"`, `"permission_mode":"default"`, `"tool_use_id":"call-1"`, `"tool_response":"ok"`, `"agent_id":"ag1"`, `"agent_type":"Explore"`, `"tool_result":"ok"`} {
		if !strings.Contains(string(b), w) {
			t.Fatalf("missing %s in %s", w, b)
		}
	}
}

// TestParseHookOutput_AdditionalContextSeparate verifies that additionalContext from
// hookSpecificOutput is routed into AdditionalContext (not folded into SystemMessage).
func TestParseHookOutput_AdditionalContextSeparate(t *testing.T) {
	t.Parallel()
	o := parseHookOutput(`{"systemMessage":"user-visible","hookSpecificOutput":{"additionalContext":"model-ctx"}}`, 0, nil)
	if o.SystemMessage != "user-visible" {
		t.Fatalf("systemMessage=%q", o.SystemMessage)
	}
	if o.AdditionalContext != "model-ctx" {
		t.Fatalf("additionalContext=%q", o.AdditionalContext)
	}
	o2 := parseHookOutput(`{"terminalSequence":""}`, 0, nil)
	if o2.TerminalSequence != "" {
		t.Fatalf("terminalSequence=%q", o2.TerminalSequence)
	}
}

// --- Task 3: Routing tests ---

// TestHookInput_CurrentWireShape_Characterization locks the JSON field names present
// today. Later tasks may ADD fields but must never remove or rename these.
func TestHookInput_CurrentWireShape_Characterization(t *testing.T) {
	t.Parallel()
	b, _ := json.Marshal(Input{SessionID: "s", CWD: "/w", HookEventName: "PreToolUse", ToolName: "Write"})
	for _, want := range []string{`"session_id":"s"`, `"cwd":"/w"`, `"hook_event_name":"PreToolUse"`, `"tool_name":"Write"`} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("missing %s in %s", want, b)
		}
	}
	bb, _ := json.Marshal(Input{UserPrompt: "p", ToolResult: "r", HookEventName: "X"})
	for _, want := range []string{`"user_prompt":"p"`, `"tool_result":"r"`} {
		if !strings.Contains(string(bb), want) {
			t.Fatalf("alias dropped: missing %s in %s", want, bb)
		}
	}
}

// --- Claude hook lifecycle compat: shared input layer ---

func TestInput_EffortSerializesAsLevelObject(t *testing.T) {
	t.Parallel()
	b, err := json.Marshal(Input{Effort: &Effort{Level: "high"}})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	eff, ok := m["effort"].(map[string]any)
	if !ok || eff["level"] != "high" {
		t.Fatalf("effort = %v, want {\"level\":\"high\"}", m["effort"])
	}
}

func TestInput_EffortAbsentWhenUnset(t *testing.T) {
	t.Parallel()
	b, _ := json.Marshal(Input{})
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	if _, present := m["effort"]; present {
		t.Fatalf("effort must be absent, got %v", m["effort"])
	}
}

// TestInput_EventFieldsJSONNames pins the Claude field names the later event
// tasks fill. A rename here silently breaks every hook that reads them.
func TestInput_EventFieldsJSONNames(t *testing.T) {
	t.Parallel()
	zero := false
	var dur int64
	b, err := json.Marshal(Input{
		Trigger:              "manual",
		CustomInstructions:   new("condense"),
		CompactSummary:       "summary",
		StopHookActive:       &zero,
		LastAssistantMessage: "last",
		Error:                "boom",
		ErrorDetails:         "429",
		IsInterrupt:          &zero,
		DurationMS:           &dur,
		ToolCalls:            []BatchToolCall{{ToolName: "Bash", ToolUseID: "id-1", ToolResponse: "ok"}},
		NotificationType:     "warning",
		Title:                "title",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"trigger":"manual"`, `"custom_instructions":"condense"`, `"compact_summary":"summary"`,
		`"stop_hook_active":false`, `"last_assistant_message":"last"`, `"error":"boom"`,
		`"error_details":"429"`, `"is_interrupt":false`, `"duration_ms":0`,
		`"tool_calls":[{"tool_name":"Bash","tool_use_id":"id-1","tool_response":"ok"}]`,
		`"notification_type":"warning"`, `"title":"title"`,
	} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("missing %s in %s", want, b)
		}
	}

	// Every event field is omitempty, so an Input carrying none of them emits
	// none of their keys. Claude hooks distinguish absent from zero.
	empty, err := json.Marshal(Input{})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{
		`"trigger"`, `"custom_instructions"`, `"compact_summary"`, `"stop_hook_active"`,
		`"last_assistant_message"`, `"error"`, `"error_details"`, `"is_interrupt"`,
		`"duration_ms"`, `"tool_calls"`, `"notification_type"`, `"title"`,
	} {
		if strings.Contains(string(empty), key) {
			t.Errorf("%s must be omitted from an empty Input, got %s", key, empty)
		}
	}
}

// TestHonorsContinue names the five events where Claude discards
// continue/stopReason, and proves every other event honors it.
func TestHonorsContinue(t *testing.T) {
	t.Parallel()
	for _, event := range []plugin.HookEvent{
		plugin.HookStopFailure, plugin.HookNotification, plugin.HookPreCompact,
		plugin.HookPostCompact, plugin.HookSessionEnd,
	} {
		if HonorsContinue(event) {
			t.Errorf("%s must discard continue:false", event)
		}
	}
	for _, event := range []plugin.HookEvent{
		plugin.HookPreToolUse, plugin.HookPostToolUse, plugin.HookPostToolBatch,
		plugin.HookPostToolUseFailure, plugin.HookUserPromptSubmit, plugin.HookSessionStart,
		plugin.HookStop, plugin.HookSubagentStop, plugin.HookSubagentStart,
	} {
		if !HonorsContinue(event) {
			t.Errorf("%s must honor continue:false", event)
		}
	}
}

// TestRunStopFailureFor_MatchesErrorName proves the event's matcher target is
// the error name: a hook matched on "rate_limit" fires for a rate limit and not
// for another name.
func TestRunStopFailureFor_MatchesErrorName(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "failure-ran")
	r := newRunner(nil, "")
	r.Add(plugin.HookStopFailure, plugin.RegisteredHook{
		Matcher: "rate_limit", Type: "command", Timeout: 5,
		Command: "cat >> " + shellquote.Literal(marker),
	})

	if got := r.RunStopFailureFor(context.Background(), Input{HookEventName: "StopFailure"}, "server_error"); !zeroRunResult(got) {
		t.Fatalf("RunStopFailureFor(server_error) = %+v, want a zero result", got)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("a rate_limit matcher must not fire for server_error; stat err = %v", err)
	}

	_ = r.RunStopFailureFor(context.Background(), Input{HookEventName: "StopFailure"}, "rate_limit")
	data, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("rate_limit matcher did not fire: %v", err)
	}
	if !strings.Contains(string(data), `"hook_event_name":"StopFailure"`) {
		t.Fatalf("hook input = %s, want the StopFailure event name", data)
	}
}

func zeroRunResult(r RunResult) bool {
	return !r.Stopped && r.StopReason == "" && len(r.TerminalSequences) == 0 &&
		len(r.ModelContext) == 0 && len(r.UserMessages) == 0
}

// TestRunPostToolBatch_ToolCallsMarshal pins the event's input: the batch's
// tool_calls array carries each call's Claude tool name, id, and the
// model-facing tool_response, and an exit-2 hook blocks the round.
func TestRunPostToolBatch_ToolCallsMarshal(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	capture := filepath.Join(dir, "batch-input.json")
	r := newRunner(nil, "")
	r.Add(plugin.HookPostToolBatch, plugin.RegisteredHook{Type: "command", Timeout: 5,
		Command: `cat > ` + shellquote.Literal(capture) + `; printf 'stop the loop\n' >&2; exit 2`})

	got := r.RunPostToolBatch(context.Background(), Input{
		CWD:           dir,
		HookEventName: "PostToolBatch",
		ToolCalls: []BatchToolCall{{
			ToolName:     "Read",
			ToolInput:    map[string]any{"file_path": "/tmp/x"},
			ToolUseID:    "call_1",
			ToolResponse: "file text",
		}},
	})
	if !got.Stopped {
		t.Fatalf("exit 2 marks the batch blocked, got %+v", got)
	}
	if got.StopReason != "stop the loop" {
		t.Fatalf("StopReason = %q, want the exit-2 stderr", got.StopReason)
	}
	for _, msg := range got.ModelContext {
		if strings.Contains(msg, "stop the loop") {
			t.Fatalf("the exit-2 stderr is the block reason, not model context: %v", got.ModelContext)
		}
	}

	raw, err := os.ReadFile(capture)
	if err != nil {
		t.Fatalf("read captured hook input: %v", err)
	}
	var captured struct {
		HookEventName string `json:"hook_event_name"`
		ToolCalls     []struct {
			ToolName     string         `json:"tool_name"`
			ToolInput    map[string]any `json:"tool_input"`
			ToolUseID    string         `json:"tool_use_id"`
			ToolResponse string         `json:"tool_response"`
		} `json:"tool_calls"`
	}
	if err := json.Unmarshal(raw, &captured); err != nil {
		t.Fatalf("decode captured hook input: %v (raw: %s)", err, raw)
	}
	if captured.HookEventName != "PostToolBatch" {
		t.Errorf("hook_event_name = %q, want PostToolBatch", captured.HookEventName)
	}
	if len(captured.ToolCalls) != 1 {
		t.Fatalf("tool_calls = %+v, want one entry", captured.ToolCalls)
	}
	call := captured.ToolCalls[0]
	if call.ToolName != "Read" || call.ToolUseID != "call_1" || call.ToolResponse != "file text" {
		t.Errorf("tool_calls[0] = %+v, want Read/call_1/file text", call)
	}
	if got := call.ToolInput["file_path"]; got != "/tmp/x" {
		t.Errorf("tool_calls[0].tool_input.file_path = %v, want /tmp/x", got)
	}
}

// TestRunPostToolBatch_EmitsHookLifecycleEvents keeps the HOOK_START/HOOK_END
// announcements on the bypass path; runMatched owns them for every event.
func TestRunPostToolBatch_EmitsHookLifecycleEvents(t *testing.T) {
	t.Parallel()
	r := newRunner(nil, "")
	r.Add(plugin.HookPostToolBatch, plugin.RegisteredHook{Type: "command", Timeout: 5, Command: "true"})
	var starts, ends int
	r.SetEventCallbackContext(func(_ context.Context, kind events.EventKind, data events.EventData) {
		switch kind {
		case events.EventHookStart:
			if start, ok := data.(events.HookStartData); ok && start.Event == string(plugin.HookPostToolBatch) {
				starts++
			}
		case events.EventHookEnd:
			if end, ok := data.(events.HookEndData); ok && end.Event == string(plugin.HookPostToolBatch) {
				ends++
			}
		}
	})
	r.RunPostToolBatch(context.Background(), Input{HookEventName: "PostToolBatch"})
	if starts != 1 || ends != 1 {
		t.Fatalf("hook lifecycle events = %d start / %d end, want 1/1", starts, ends)
	}
}

// TestRunPostCompactFor_MatchesTrigger proves PostCompact matches the trigger
// the same way PreCompact does, so a hook pair with one matcher stays
// consistent.
func TestRunPostCompactFor_MatchesTrigger(t *testing.T) {
	t.Parallel()
	r := newRunner(nil, "")
	var runs int
	r.Add(plugin.HookPostCompact, plugin.RegisteredHook{Matcher: "^manual$", Type: "command", Timeout: 5,
		Command: "true"})
	r.SetEventCallbackContext(func(_ context.Context, kind events.EventKind, data events.EventData) {
		if kind == events.EventHookStart {
			if start, ok := data.(events.HookStartData); ok && start.Event == string(plugin.HookPostCompact) {
				runs++
			}
		}
	})
	r.RunPostCompactFor(context.Background(), Input{}, "auto")
	if runs != 0 {
		t.Fatalf("an auto fold ran a manual PostCompact %d time(s)", runs)
	}
	r.RunPostCompactFor(context.Background(), Input{}, "manual")
	if runs != 1 {
		t.Fatalf("a manual fold ran the manual PostCompact %d time(s), want 1", runs)
	}
}

// --- Table-driven hook runner cases ---

// eventHook pairs a hook with the event it is registered under.
type eventHook struct {
	event plugin.HookEvent
	hook  plugin.RegisteredHook
}

// commandHook builds a command hook with the five-second timeout the runner
// cases use.
func commandHook(event plugin.HookEvent, matcher, command string) eventHook {
	return eventHook{event: event, hook: plugin.RegisteredHook{
		Matcher: matcher, Type: "command", Timeout: 5, Command: command,
	}}
}

// namedCommandHook builds a command hook whose plugin name identifies it in
// operator-facing failure warnings.
func namedCommandHook(event plugin.HookEvent, matcher, pluginName, command string) eventHook {
	h := commandHook(event, matcher, command)
	h.hook.PluginName = pluginName
	return h
}

// hookRunOutcome carries the result from whichever hook runner a table row
// dispatches.
type hookRunOutcome struct {
	run  RunResult
	stop StopResult
	pre  PreToolUseResult
}

// runHooks registers hooks on a fresh runner and dispatches one event.
func runHooks(t *testing.T, event plugin.HookEvent, hooks []eventHook, input Input, target string) hookRunOutcome {
	t.Helper()
	r := newRunner(nil, "")
	for _, h := range hooks {
		r.Add(h.event, h.hook)
	}
	return dispatchHooks(t, r, event, input, target)
}

// dispatchHooks calls the runner method for event with input and matcher
// target.
func dispatchHooks(t *testing.T, r *Runner, event plugin.HookEvent, input Input, target string) hookRunOutcome {
	t.Helper()
	ctx := context.Background()
	switch event {
	case plugin.HookPreToolUse:
		return hookRunOutcome{pre: r.RunPreToolUse(ctx, input)}
	case plugin.HookStop:
		return hookRunOutcome{stop: r.RunStop(ctx, input)}
	case plugin.HookSubagentStop:
		return hookRunOutcome{stop: r.RunSubagentStopFor(ctx, input, target)}
	case plugin.HookPostToolUse:
		return hookRunOutcome{run: r.RunPostToolUse(ctx, input)}
	case plugin.HookPostToolUseFailure:
		return hookRunOutcome{run: r.RunPostToolUseFailure(ctx, input)}
	case plugin.HookPostToolBatch:
		return hookRunOutcome{run: r.RunPostToolBatch(ctx, input)}
	case plugin.HookUserPromptSubmit:
		return hookRunOutcome{run: r.RunUserPromptSubmit(ctx, input)}
	case plugin.HookSessionStart:
		return hookRunOutcome{run: r.RunSessionStartFor(ctx, input, plugin.SessionStartKind(target))}
	case plugin.HookSubagentStart:
		return hookRunOutcome{run: r.RunSubagentStartFor(ctx, input, target)}
	case plugin.HookSessionEnd:
		r.RunSessionEndFor(ctx, input, target)
	case plugin.HookPreCompact:
		return hookRunOutcome{run: r.RunPreCompactFor(ctx, input, target)}
	case plugin.HookPostCompact:
		return hookRunOutcome{run: r.RunPostCompactFor(ctx, input, target)}
	case plugin.HookNotification:
		return hookRunOutcome{run: r.RunNotification(ctx, input)}
	case plugin.HookStopFailure:
		return hookRunOutcome{run: r.RunStopFailureFor(ctx, input, target)}
	default:
		t.Fatalf("dispatchHooks: unsupported event %q", event)
	}
	return hookRunOutcome{}
}

func TestRunResultHookOutcomes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		event  plugin.HookEvent
		hooks  []eventHook
		input  Input
		target string
		check  func(t *testing.T, got RunResult)
	}{
		{
			name:   "SessionStart plain stdout reaches the model without a callback",
			event:  plugin.HookSessionStart,
			hooks:  []eventHook{commandHook(plugin.HookSessionStart, "*", `echo bootstrap`)},
			input:  Input{CWD: "/tmp", HookEventName: "SessionStart"},
			target: "startup",
			check: func(t *testing.T, got RunResult) {
				if len(got.ModelContext) != 1 || got.ModelContext[0] != "bootstrap" {
					t.Fatalf("SessionStart plain stdout must reach the model: ModelContext = %v", got.ModelContext)
				}
			},
		},
		{
			name:   "SessionStart JSON systemMessage goes to the user",
			event:  plugin.HookSessionStart,
			hooks:  []eventHook{commandHook(plugin.HookSessionStart, "*", `echo '{"systemMessage":"user-msg"}'`)},
			input:  Input{CWD: "/tmp", HookEventName: "SessionStart"},
			target: "startup",
			check: func(t *testing.T, got RunResult) {
				if len(got.UserMessages) != 1 || got.UserMessages[0] != "user-msg" {
					t.Fatalf("JSON systemMessage on a context event must go to the user; UserMessages = %v", got.UserMessages)
				}
				if len(got.ModelContext) != 0 {
					t.Fatalf("JSON systemMessage must not reach the model; ModelContext = %v", got.ModelContext)
				}
			},
		},
		{
			name:   "SessionStart failure is one summarized warning",
			event:  plugin.HookSessionStart,
			hooks:  []eventHook{namedCommandHook(plugin.HookSessionStart, "*", "superpowers", `printf 'line one\nline two\n' >&2; exit 126`)},
			input:  Input{CWD: "/tmp", HookEventName: "SessionStart"},
			target: "startup",
			check: func(t *testing.T, got RunResult) {
				if len(got.ModelContext) != 0 {
					t.Fatalf("a failed SessionStart hook must not steer the model at all; ModelContext = %q", got.ModelContext)
				}
				if len(got.UserMessages) != 1 {
					t.Fatalf("a failed SessionStart hook must surface exactly one warning; UserMessages = %q", got.UserMessages)
				}
				line := got.UserMessages[0]
				if strings.Contains(line, "\n") {
					t.Errorf("the warning must be ONE line, got:\n%s", line)
				}
				if !strings.HasPrefix(line, "SessionStart hook superpowers failed (exit 126)") {
					t.Errorf("the warning must name the event, the hook, and the exit code; got %q", line)
				}
				if strings.Contains(line, "line two") {
					t.Errorf("the warning must not carry the hook's whole stderr; got %q", line)
				}
			},
		},
		{
			name:   "SessionStart failure names an unattributed hook",
			event:  plugin.HookSessionStart,
			hooks:  []eventHook{commandHook(plugin.HookSessionStart, "*", `exit 3`)},
			input:  Input{CWD: "/tmp", HookEventName: "SessionStart"},
			target: "startup",
			check: func(t *testing.T, got RunResult) {
				if len(got.UserMessages) != 1 || got.UserMessages[0] != "SessionStart hook failed (exit 3)" {
					t.Fatalf("UserMessages = %q, want one %q", got.UserMessages, "SessionStart hook failed (exit 3)")
				}
				if len(got.ModelContext) != 0 {
					t.Fatalf("ModelContext = %q, want none", got.ModelContext)
				}
			},
		},
		{
			name:  "UserPromptSubmit pipes the prompt field to stdin",
			event: plugin.HookUserPromptSubmit,
			hooks: []eventHook{commandHook(plugin.HookUserPromptSubmit, "*", `grep -q '"prompt":"hello world"' && echo "prompt-present" || echo "prompt-MISSING"`)},
			input: Input{HookEventName: "UserPromptSubmit", Prompt: "hello world", UserPrompt: "hello world"},
			check: func(t *testing.T, got RunResult) {
				joined := strings.Join(got.ModelContext, " ")
				if !strings.Contains(joined, "prompt-present") {
					t.Fatalf("command hook did not see top-level \"prompt\" on stdin; messages = %v", got.ModelContext)
				}
			},
		},
		{
			name:  "Notification additionalContext reaches the model",
			event: plugin.HookNotification,
			hooks: []eventHook{commandHook(plugin.HookNotification, "*", `echo '{"hookSpecificOutput":{"additionalContext":"to-model"}}'`)},
			input: Input{CWD: "/tmp", HookEventName: "Notification"},
			check: func(t *testing.T, got RunResult) {
				if len(got.ModelContext) != 1 || got.ModelContext[0] != "to-model" {
					t.Fatalf("Notification additionalContext must reach the model; ModelContext = %v", got.ModelContext)
				}
			},
		},
		{
			name:  "Notification plain stdout goes to the user",
			event: plugin.HookNotification,
			hooks: []eventHook{commandHook(plugin.HookNotification, "*", `echo notice`)},
			input: Input{CWD: "/tmp", HookEventName: "Notification"},
			check: func(t *testing.T, got RunResult) {
				if len(got.UserMessages) != 1 || got.UserMessages[0] != "notice" {
					t.Fatalf("Notification plain stdout must go to the user; UserMessages = %v", got.UserMessages)
				}
				if len(got.ModelContext) != 0 {
					t.Fatalf("Notification plain stdout must not reach the model; ModelContext = %v", got.ModelContext)
				}
			},
		},
		{
			name:  "Notification discards continue:false",
			event: plugin.HookNotification,
			hooks: []eventHook{commandHook(plugin.HookNotification, "", `echo '{"continue":false,"stopReason":"no more"}'`)},
			input: Input{HookEventName: "Notification"},
			check: func(t *testing.T, got RunResult) {
				if got.Stopped {
					t.Fatalf("Notification must discard continue:false")
				}
			},
		},
		{
			name:   "PreCompact additionalContext reaches the model",
			event:  plugin.HookPreCompact,
			hooks:  []eventHook{commandHook(plugin.HookPreCompact, "*", `echo '{"hookSpecificOutput":{"additionalContext":"to-model"}}'`)},
			input:  Input{CWD: "/tmp", HookEventName: "PreCompact"},
			target: "auto",
			check: func(t *testing.T, got RunResult) {
				if len(got.ModelContext) != 1 || got.ModelContext[0] != "to-model" {
					t.Fatalf("PreCompact additionalContext must reach the model; ModelContext = %v", got.ModelContext)
				}
			},
		},
		{
			name:   "PreCompact plain stdout goes to the user",
			event:  plugin.HookPreCompact,
			hooks:  []eventHook{commandHook(plugin.HookPreCompact, "*", `echo compacting`)},
			input:  Input{CWD: "/tmp", HookEventName: "PreCompact"},
			target: "auto",
			check: func(t *testing.T, got RunResult) {
				if len(got.UserMessages) != 1 || got.UserMessages[0] != "compacting" {
					t.Fatalf("PreCompact plain stdout must go to the user; UserMessages = %v", got.UserMessages)
				}
			},
		},
		{
			name:  "PostToolUse routes additionalContext to the model and systemMessage to the user",
			event: plugin.HookPostToolUse,
			hooks: []eventHook{commandHook(plugin.HookPostToolUse, "*", `echo '{"systemMessage":"to-user","hookSpecificOutput":{"additionalContext":"to-model"}}'`)},
			input: Input{CWD: "/tmp", HookEventName: "PostToolUse", ToolName: "Bash"},
			check: func(t *testing.T, got RunResult) {
				if len(got.ModelContext) != 1 || got.ModelContext[0] != "to-model" {
					t.Fatalf("ModelContext = %v, want [to-model]", got.ModelContext)
				}
				if len(got.UserMessages) != 1 || got.UserMessages[0] != "to-user" {
					t.Fatalf("UserMessages = %v, want [to-user]", got.UserMessages)
				}
			},
		},
		{
			name:  "PostToolUse exit 2 stderr reaches the model",
			event: plugin.HookPostToolUse,
			hooks: []eventHook{namedCommandHook(plugin.HookPostToolUse, "*", "superpowers", `echo "raw stderr for the model" >&2; exit 2`)},
			input: Input{CWD: "/tmp", HookEventName: "PostToolUse", ToolName: "shell"},
			check: func(t *testing.T, got RunResult) {
				if len(got.ModelContext) != 1 || !strings.Contains(got.ModelContext[0], "raw stderr for the model") {
					t.Fatalf("PostToolUse exit-2 stderr must still reach the model; ModelContext = %q", got.ModelContext)
				}
				if len(got.UserMessages) != 0 {
					t.Fatalf("PostToolUse exit-2 stderr must not go to the user: UserMessages = %v", got.UserMessages)
				}
			},
		},
		{
			name:  "PostToolUse plain stdout goes to the user",
			event: plugin.HookPostToolUse,
			hooks: []eventHook{commandHook(plugin.HookPostToolUse, "*", `echo logged`)},
			input: Input{CWD: "/tmp", HookEventName: "PostToolUse", ToolName: "Bash"},
			check: func(t *testing.T, got RunResult) {
				if len(got.UserMessages) != 1 || got.UserMessages[0] != "logged" {
					t.Fatalf("PostToolUse plain stdout must go to the user: UserMessages = %v", got.UserMessages)
				}
				if len(got.ModelContext) != 0 {
					t.Fatalf("PostToolUse plain stdout must not reach the model: ModelContext = %v", got.ModelContext)
				}
			},
		},
		{
			name:  "PostToolUse honors continue:false",
			event: plugin.HookPostToolUse,
			hooks: []eventHook{commandHook(plugin.HookPostToolUse, "", `echo '{"continue":false,"stopReason":"stop here"}'`)},
			input: Input{HookEventName: "PostToolUse"},
			check: func(t *testing.T, got RunResult) {
				if !got.Stopped {
					t.Fatalf("PostToolUse must honor continue:false")
				}
				if got.StopReason == "" {
					t.Fatalf("StopReason must be carried")
				}
			},
		},
		{
			name:  "PostToolUseFailure dispatches its own hooks and routes both buckets",
			event: plugin.HookPostToolUseFailure,
			hooks: []eventHook{
				commandHook(plugin.HookPostToolUseFailure, "Bash", `echo '{"systemMessage":"failure-to-user","hookSpecificOutput":{"hookEventName":"PostToolUseFailure","additionalContext":"failure-to-model"}}'`),
				commandHook(plugin.HookPostToolUse, "*", `echo '{"systemMessage":"success-hook-fired"}'`),
			},
			input: Input{CWD: "/tmp", HookEventName: "PostToolUseFailure", ToolName: "Bash"},
			check: func(t *testing.T, got RunResult) {
				if len(got.ModelContext) != 1 || got.ModelContext[0] != "failure-to-model" {
					t.Fatalf("ModelContext = %v, want [failure-to-model]", got.ModelContext)
				}
				if len(got.UserMessages) != 1 || got.UserMessages[0] != "failure-to-user" {
					t.Fatalf("UserMessages = %v, want [failure-to-user]", got.UserMessages)
				}
				for _, msg := range append(got.ModelContext, got.UserMessages...) {
					if strings.Contains(msg, "success-hook-fired") {
						t.Fatalf("RunPostToolUseFailure dispatched a PostToolUse hook: %v", msg)
					}
				}
			},
		},
		{
			name:  "PostToolUseFailure honors continue:false",
			event: plugin.HookPostToolUseFailure,
			hooks: []eventHook{commandHook(plugin.HookPostToolUseFailure, "", `echo '{"continue":false,"stopReason":"stop after failure"}'`)},
			input: Input{HookEventName: "PostToolUseFailure", ToolName: "Bash"},
			check: func(t *testing.T, got RunResult) {
				if !got.Stopped {
					t.Fatal("PostToolUseFailure must honor continue:false")
				}
				if got.StopReason != "stop after failure" {
					t.Fatalf("StopReason = %q, want %q", got.StopReason, "stop after failure")
				}
			},
		},
		{
			name:   "SubagentStart honors continue:false",
			event:  plugin.HookSubagentStart,
			hooks:  []eventHook{commandHook(plugin.HookSubagentStart, "", `echo '{"continue":false,"stopReason":"no spawn"}'`)},
			input:  Input{HookEventName: "SubagentStart"},
			target: "subagent",
			check: func(t *testing.T, got RunResult) {
				if !got.Stopped || got.StopReason != "no spawn" {
					t.Fatalf("Stopped/StopReason = %t/%q, want true/%q", got.Stopped, got.StopReason, "no spawn")
				}
			},
		},
		{
			name:   "SubagentStart exit 2 warns the user only",
			event:  plugin.HookSubagentStart,
			hooks:  []eventHook{commandHook(plugin.HookSubagentStart, "", `echo "spawn warning" >&2; exit 2`)},
			input:  Input{HookEventName: "SubagentStart"},
			target: "subagent",
			check: func(t *testing.T, got RunResult) {
				if len(got.ModelContext) != 0 {
					t.Fatalf("exit 2 must not reach the model, got %v", got.ModelContext)
				}
				if len(got.UserMessages) != 1 {
					t.Fatalf("exit 2 stderr must reach the user, got %v", got.UserMessages)
				}
				if !strings.Contains(got.UserMessages[0], "SubagentStart") {
					t.Fatalf("a failed SubagentStart hook must warn with the event, hook, and exit code; got %q", got.UserMessages[0])
				}
			},
		},
		{
			name:   "SubagentStart drops decision block",
			event:  plugin.HookSubagentStart,
			hooks:  []eventHook{commandHook(plugin.HookSubagentStart, "", `echo '{"decision":"block","reason":"no spawn"}'`)},
			input:  Input{HookEventName: "SubagentStart"},
			target: "subagent",
			check: func(t *testing.T, got RunResult) {
				if got.Stopped {
					t.Fatalf("SubagentStart decision:block must be dropped, got Stopped with %q", got.StopReason)
				}
			},
		},
		{
			name:   "PostCompact discards output and continue:false",
			event:  plugin.HookPostCompact,
			hooks:  []eventHook{commandHook(plugin.HookPostCompact, "", `echo '{"systemMessage":"x","continue":false,"hookSpecificOutput":{"hookEventName":"PostCompact","additionalContext":"y"}}'`)},
			input:  Input{},
			target: "auto",
			check: func(t *testing.T, got RunResult) {
				if len(got.ModelContext) != 0 || len(got.UserMessages) != 0 || got.Stopped {
					t.Fatalf("PostCompact output must be discarded, got %+v", got)
				}
			},
		},
		{
			name:   "PostCompact failure reaches only the user",
			event:  plugin.HookPostCompact,
			hooks:  []eventHook{namedCommandHook(plugin.HookPostCompact, "", "compact-plugin", `printf 'first line\nsecond line\n' >&2; exit 2`)},
			input:  Input{},
			target: "auto",
			check: func(t *testing.T, got RunResult) {
				if len(got.ModelContext) != 0 {
					t.Fatalf("PostCompact failure must not reach the model, got %v", got.ModelContext)
				}
				if len(got.UserMessages) != 1 {
					t.Fatalf("PostCompact failure must reach the user as one line, got %v", got.UserMessages)
				}
				line := got.UserMessages[0]
				for _, want := range []string{"PostCompact", "compact-plugin", "first line"} {
					if !strings.Contains(line, want) {
						t.Fatalf("failure line %q must name the event, hook, exit code, and stderr; missing %q", line, want)
					}
				}
				if strings.Contains(line, "second line") {
					t.Fatalf("failure line %q must be bounded to the first output line", line)
				}
				if got.Stopped {
					t.Fatalf("PostCompact has no decision control, got Stopped")
				}
			},
		},
		{
			name:  "StopFailure discards output and carries only the terminal sequence",
			event: plugin.HookStopFailure,
			hooks: []eventHook{
				commandHook(plugin.HookStopFailure, "*", `printf '%s' '{"continue":false,"stopReason":"stop","systemMessage":"user","hookSpecificOutput":{"additionalContext":"model"},"terminalSequence":"done"}'`),
				commandHook(plugin.HookStopFailure, "*", `echo "failure-hook-stderr" >&2; exit 2`),
			},
			input:  Input{HookEventName: "StopFailure"},
			target: "rate_limit",
			check: func(t *testing.T, got RunResult) {
				if got.Stopped || got.StopReason != "" {
					t.Fatalf("Stopped = %v (%q), want no stop: continue:false and exit 2 are discarded", got.Stopped, got.StopReason)
				}
				if len(got.ModelContext) != 0 || len(got.UserMessages) != 0 {
					t.Fatalf("ModelContext = %q, UserMessages = %q, want all output discarded", got.ModelContext, got.UserMessages)
				}
				if len(got.TerminalSequences) != 1 || got.TerminalSequences[0] != "done" {
					t.Fatalf("TerminalSequences = %q, want the parsed terminal sequence", got.TerminalSequences)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := runHooks(t, tc.event, tc.hooks, tc.input, tc.target).run
			tc.check(t, got)
		})
	}
}

func TestRunPostToolBatchHookOutcomes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		matcher string
		command string
		check   func(t *testing.T, got RunResult)
	}{
		{
			name:    "configured matcher is ignored",
			matcher: "Bash",
			command: `echo '{"hookSpecificOutput":{"hookEventName":"PostToolBatch","additionalContext":"batch-note"}}'`,
			check: func(t *testing.T, got RunResult) {
				if len(got.ModelContext) != 1 {
					t.Fatalf("a matcher must not skip PostToolBatch; ModelContext = %v", got.ModelContext)
				}
			},
		},
		{
			name:    "exit 2 stops the loop and carries the first stderr line",
			command: `printf 'first line\nsecond line\nthird line\n' >&2; exit 2`,
			check: func(t *testing.T, got RunResult) {
				if !got.Stopped {
					t.Fatalf("exit 2 must stop the loop, got %+v", got)
				}
				if got.StopReason != "first line" {
					t.Fatalf("StopReason = %q, want just the first line %q", got.StopReason, "first line")
				}
			},
		},
		{
			name:    "decision block stops with the reason",
			command: `echo '{"decision":"block","reason":"batch says stop"}'`,
			check: func(t *testing.T, got RunResult) {
				if !got.Stopped || got.StopReason != "batch says stop" {
					t.Fatalf("decision:block = %+v, want Stopped with the reason", got)
				}
			},
		},
		{
			name:    "continue:false carries the reason",
			command: `echo '{"continue":false,"reason":"batch says stop"}'`,
			check: func(t *testing.T, got RunResult) {
				if !got.Stopped {
					t.Fatalf("continue:false must stop the loop, got %+v", got)
				}
				if got.StopReason != "batch says stop" {
					t.Fatalf("StopReason = %q, want the JSON reason %q", got.StopReason, "batch says stop")
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := runHooks(t, plugin.HookPostToolBatch,
				[]eventHook{commandHook(plugin.HookPostToolBatch, tc.matcher, tc.command)},
				Input{HookEventName: "PostToolBatch"}, "").run
			tc.check(t, got)
		})
	}
}

func TestRunPreToolUseHookOutcomes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		hooks []eventHook
		input Input
		check func(t *testing.T, got PreToolUseResult)
	}{
		{
			name:  "permissionDecision deny",
			hooks: []eventHook{commandHook(plugin.HookPreToolUse, "*", `echo '{"hookSpecificOutput":{"permissionDecision":"deny","permissionDecisionReason":"not allowed"}}'`)},
			input: Input{CWD: "/tmp", HookEventName: "PreToolUse", ToolName: "Write"},
			check: func(t *testing.T, got PreToolUseResult) {
				if !got.Denied {
					t.Fatal("expected Denied=true")
				}
				if got.DenyMessage != "not allowed" {
					t.Fatalf("DenyMessage = %q, want %q", got.DenyMessage, "not allowed")
				}
			},
		},
		{
			name:  "exit 2 denies with stderr",
			hooks: []eventHook{commandHook(plugin.HookPreToolUse, "*", `echo "blocked by hook" >&2; exit 2`)},
			input: Input{CWD: "/tmp", HookEventName: "PreToolUse", ToolName: "Write"},
			check: func(t *testing.T, got PreToolUseResult) {
				if !got.Denied {
					t.Fatal("expected exit code 2 to deny PreToolUse")
				}
				if !strings.Contains(got.DenyMessage, "blocked by hook") {
					t.Fatalf("DenyMessage = %q, want hook stderr", got.DenyMessage)
				}
				if len(got.ModelContext) != 0 {
					t.Fatalf("exit-2 deny must not populate ModelContext: %v", got.ModelContext)
				}
				if len(got.UserMessages) != 0 {
					t.Fatalf("exit-2 deny must not populate UserMessages: %v", got.UserMessages)
				}
			},
		},
		{
			name:  "deprecated top-level block denies",
			hooks: []eventHook{commandHook(plugin.HookPreToolUse, "*", `echo '{"decision":"block","reason":"legacy"}'`)},
			input: Input{CWD: "/tmp", HookEventName: "PreToolUse", ToolName: "Bash"},
			check: func(t *testing.T, got PreToolUseResult) {
				if !got.Denied {
					t.Fatal("deprecated top-level block must deny PreToolUse")
				}
				if got.DenyMessage != "legacy" {
					t.Fatalf("DenyMessage = %q, want legacy", got.DenyMessage)
				}
			},
		},
		{
			name:  "ask proceeds with a user diagnostic",
			hooks: []eventHook{commandHook(plugin.HookPreToolUse, "*", `echo '{"hookSpecificOutput":{"permissionDecision":"ask"}}'`)},
			input: Input{CWD: "/tmp", HookEventName: "PreToolUse", ToolName: "Bash"},
			check: func(t *testing.T, got PreToolUseResult) {
				if got.Denied {
					t.Fatal("ask must not deny (evener has no permission prompt)")
				}
				if len(got.UserMessages) != 1 || !strings.Contains(got.UserMessages[0], "ask") {
					t.Fatalf("ask must add a UserMessages diagnostic naming the decision; got %v", got.UserMessages)
				}
			},
		},
		{
			name: "allow does not override deny",
			hooks: []eventHook{
				commandHook(plugin.HookPreToolUse, "*", `echo '{"hookSpecificOutput":{"permissionDecision":"allow"}}'`),
				commandHook(plugin.HookPreToolUse, "*", `echo '{"hookSpecificOutput":{"permissionDecision":"deny","permissionDecisionReason":"no"}}'`),
			},
			input: Input{CWD: "/tmp", HookEventName: "PreToolUse", ToolName: "Bash"},
			check: func(t *testing.T, got PreToolUseResult) {
				if !got.Denied {
					t.Fatal("a deny from any hook must win over a co-occurring allow")
				}
			},
		},
		{
			name:  "non-deny error stderr routes to the model",
			hooks: []eventHook{commandHook(plugin.HookPreToolUse, "*", `echo "infra" >&2; exit 1`)},
			input: Input{CWD: "/tmp", HookEventName: "PreToolUse", ToolName: "Bash"},
			check: func(t *testing.T, got PreToolUseResult) {
				if got.Denied {
					t.Fatal("exit 1 is a non-blocking error, not a deny")
				}
				if len(got.ModelContext) == 0 || !strings.Contains(got.ModelContext[0], "infra") {
					t.Fatalf("non-deny PreToolUse error stderr must reach the model: ModelContext = %v", got.ModelContext)
				}
			},
		},
		{
			name:  "deny still routes additionalContext",
			hooks: []eventHook{commandHook(plugin.HookPreToolUse, "*", `echo '{"hookSpecificOutput":{"permissionDecision":"deny","permissionDecisionReason":"no","additionalContext":"ctx-for-model"}}'`)},
			input: Input{CWD: "/tmp", HookEventName: "PreToolUse", ToolName: "Bash"},
			check: func(t *testing.T, got PreToolUseResult) {
				if !got.Denied || got.DenyMessage != "no" {
					t.Fatalf("expected deny with reason; Denied=%v DenyMessage=%q", got.Denied, got.DenyMessage)
				}
				if len(got.ModelContext) != 1 || got.ModelContext[0] != "ctx-for-model" {
					t.Fatalf("denied call must still deliver additionalContext to the model; ModelContext = %v", got.ModelContext)
				}
				if len(got.UserMessages) != 0 {
					t.Fatalf("deny reason must not leak to UserMessages; got %v", got.UserMessages)
				}
			},
		},
		{
			name:  "deny still surfaces systemMessage to the user",
			hooks: []eventHook{commandHook(plugin.HookPreToolUse, "*", `echo '{"systemMessage":"contact security","hookSpecificOutput":{"permissionDecision":"deny","permissionDecisionReason":"blocked"}}'`)},
			input: Input{CWD: "/tmp", HookEventName: "PreToolUse", ToolName: "Bash"},
			check: func(t *testing.T, got PreToolUseResult) {
				if !got.Denied || got.DenyMessage != "blocked" {
					t.Fatalf("expected deny with reason 'blocked'; Denied=%v DenyMessage=%q", got.Denied, got.DenyMessage)
				}
				if len(got.UserMessages) != 1 || got.UserMessages[0] != "contact security" {
					t.Fatalf("deny must still surface the systemMessage to the user; UserMessages = %v", got.UserMessages)
				}
			},
		},
		{
			name:  "defer proceeds with a user diagnostic",
			hooks: []eventHook{commandHook(plugin.HookPreToolUse, "*", `echo '{"hookSpecificOutput":{"permissionDecision":"defer"}}'`)},
			input: Input{CWD: "/tmp", HookEventName: "PreToolUse", ToolName: "Bash"},
			check: func(t *testing.T, got PreToolUseResult) {
				if got.Denied {
					t.Fatal("defer must not deny")
				}
				if len(got.UserMessages) != 1 || !strings.Contains(got.UserMessages[0], "defer") {
					t.Fatalf("defer must add a UserMessages diagnostic naming the decision; got %v", got.UserMessages)
				}
			},
		},
		{
			name:  "continue:false stops",
			hooks: []eventHook{commandHook(plugin.HookPreToolUse, "", `echo '{"continue":false,"stopReason":"stop"}'`)},
			input: Input{HookEventName: "PreToolUse", ToolName: "Bash"},
			check: func(t *testing.T, got PreToolUseResult) {
				if !got.Stopped {
					t.Fatal("PreToolUse must honor continue:false")
				}
				if got.StopReason != "stop" {
					t.Fatalf("StopReason = %q, want %q", got.StopReason, "stop")
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := runHooks(t, plugin.HookPreToolUse, tc.hooks, tc.input, "").pre
			tc.check(t, got)
		})
	}
}

func TestRunStopHookOutcomes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		event  plugin.HookEvent
		hooks  []eventHook
		input  Input
		target string
		check  func(t *testing.T, got StopResult)
	}{
		{
			name:  "Stop exit 2 blocks and routes stderr to the model",
			event: plugin.HookStop,
			hooks: []eventHook{commandHook(plugin.HookStop, "*", `echo "stay" >&2; exit 2`)},
			input: Input{CWD: "/tmp", HookEventName: "Stop"},
			check: func(t *testing.T, got StopResult) {
				if !got.Blocked {
					t.Fatal("Stop exit 2 must block")
				}
				if len(got.ModelContext) == 0 || !strings.Contains(got.ModelContext[0], "stay") {
					t.Fatalf("Stop exit-2 stderr must reach the model: ModelContext = %v", got.ModelContext)
				}
			},
		},
		{
			name:  "Stop honors continue:false",
			event: plugin.HookStop,
			hooks: []eventHook{commandHook(plugin.HookStop, "", `echo '{"continue":false,"stopReason":"stop"}'`)},
			input: Input{HookEventName: "Stop"},
			check: func(t *testing.T, got StopResult) {
				if !got.Stopped {
					t.Fatal("Stop must honor continue:false")
				}
				if got.StopReason != "stop" {
					t.Fatalf("StopReason = %q, want %q", got.StopReason, "stop")
				}
			},
		},
		{
			name:   "SubagentStop honors continue:false",
			event:  plugin.HookSubagentStop,
			hooks:  []eventHook{commandHook(plugin.HookSubagentStop, "", `echo '{"continue":false,"stopReason":"stop"}'`)},
			input:  Input{HookEventName: "SubagentStop"},
			target: "subagent",
			check: func(t *testing.T, got StopResult) {
				if !got.Stopped {
					t.Fatal("SubagentStop must honor continue:false")
				}
				if got.StopReason != "stop" {
					t.Fatalf("StopReason = %q, want %q", got.StopReason, "stop")
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := runHooks(t, tc.event, tc.hooks, tc.input, tc.target).stop
			tc.check(t, got)
		})
	}
}

type matchTargetCount struct {
	target string
	want   int
}

func TestMatchHooks_TargetCounts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		hook    plugin.RegisteredHook
		targets []matchTargetCount
	}{
		{
			name:    "pipe-list matches each listed tool",
			hook:    plugin.RegisteredHook{Matcher: "Write|Edit", Type: "command", Command: "echo matched", Timeout: 5},
			targets: []matchTargetCount{{"Write", 1}, {"Edit", 1}, {"Bash", 0}},
		},
		{
			name:    "wildcard matches every tool",
			hook:    plugin.RegisteredHook{Matcher: "*", Type: "command", Command: "echo wildcard", Timeout: 5},
			targets: []matchTargetCount{{"Write", 1}, {"Read", 1}, {"Bash", 1}, {"anything", 1}},
		},
		{
			name:    "exact matcher does not substring-match",
			hook:    plugin.RegisteredHook{Matcher: "Bash", Type: "command", Command: "echo x"},
			targets: []matchTargetCount{{"BashOutput", 0}, {"Bash", 1}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRunner(nil, "")
			r.Add(plugin.HookPreToolUse, tc.hook)
			for _, target := range tc.targets {
				if got := r.MatchHooks(plugin.HookPreToolUse, target.target); len(got) != target.want {
					t.Fatalf("MatchHooks(%q) = %d matches, want %d", target.target, len(got), target.want)
				}
			}
		})
	}
}

func TestRunSubagentStartFor_AgentTypeMatcher(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		hook        plugin.RegisteredHook
		input       Input
		target      string
		wantContext []string
		missInput   Input
		missTarget  string
	}{
		{
			name: "matches the plugin agent type",
			hook: plugin.RegisteredHook{Matcher: "^toolsmith:toolsmith$", Type: "command", Timeout: 5,
				Command: `echo '{"hookSpecificOutput":{"hookEventName":"SubagentStart","additionalContext":"injected"}}'`},
			input:       Input{HookEventName: "SubagentStart"},
			target:      "toolsmith:toolsmith",
			wantContext: []string{"injected"},
			missInput:   Input{HookEventName: "SubagentStart"},
			missTarget:  "other",
		},
		{
			name: "matches an agent type named like a tool",
			hook: plugin.RegisteredHook{Matcher: "^shell$", Type: "command", Timeout: 5,
				Command: `echo '{"hookSpecificOutput":{"hookEventName":"SubagentStart","additionalContext":"shell injected"}}'`},
			input:       Input{HookEventName: "SubagentStart", AgentType: "shell"},
			target:      "shell",
			wantContext: []string{"shell injected"},
			missInput:   Input{HookEventName: "SubagentStart", AgentType: "Bash"},
			missTarget:  "Bash",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRunner(nil, "")
			r.Add(plugin.HookSubagentStart, tc.hook)
			got := r.RunSubagentStartFor(context.Background(), tc.input, tc.target)
			if !slices.Equal(got.ModelContext, tc.wantContext) {
				t.Fatalf("ModelContext = %v, want %v", got.ModelContext, tc.wantContext)
			}
			miss := r.RunSubagentStartFor(context.Background(), tc.missInput, tc.missTarget)
			if len(miss.ModelContext) != 0 {
				t.Fatalf("a non-matching agent type must not match, got %v", miss.ModelContext)
			}
		})
	}
}

type triggerExpectation struct {
	trigger   string
	wantModel int
}

func TestRunPreCompactFor_TriggerMatcher(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		hook     plugin.RegisteredHook
		triggers []triggerExpectation
	}{
		{
			name: "manual matcher fires only for manual",
			hook: plugin.RegisteredHook{Matcher: "manual", Type: "command", Timeout: 5,
				Command: `echo '{"hookSpecificOutput":{"hookEventName":"PreCompact","additionalContext":"manual-note"}}'`},
			triggers: []triggerExpectation{{"manual", 1}, {"auto", 0}},
		},
		{
			name: "either-trigger matcher fires for both",
			hook: plugin.RegisteredHook{Matcher: "auto|manual", Type: "command", Timeout: 5,
				Command: `echo '{"hookSpecificOutput":{"hookEventName":"PreCompact","additionalContext":"either-note"}}'`},
			triggers: []triggerExpectation{{"auto", 1}, {"manual", 1}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRunner(nil, "")
			r.Add(plugin.HookPreCompact, tc.hook)
			for _, tr := range tc.triggers {
				got := r.RunPreCompactFor(context.Background(), Input{}, tr.trigger)
				if len(got.ModelContext) != tr.wantModel {
					t.Fatalf("RunPreCompactFor(%q) ModelContext = %v, want %d entries", tr.trigger, got.ModelContext, tr.wantModel)
				}
			}
		})
	}
}

type markerHook struct {
	matcher string
	marker  string
}

func TestHookMatcherTargets(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		event      plugin.HookEvent
		input      Input
		target     string
		hooks      []markerHook
		check      func(t *testing.T, got hookRunOutcome)
		wantRan    []string
		wantNotRan []string
	}{
		{
			name:   "SessionEnd matches the clear reason",
			event:  plugin.HookSessionEnd,
			input:  Input{HookEventName: "SessionEnd", Reason: "clear"},
			target: "clear",
			hooks: []markerHook{
				{matcher: "clear", marker: "clear"},
				{matcher: "other", marker: "other"},
			},
			wantRan:    []string{"clear"},
			wantNotRan: []string{"other"},
		},
		{
			name:   "SessionEnd matches prompt_input_exit",
			event:  plugin.HookSessionEnd,
			input:  Input{HookEventName: "SessionEnd", Reason: "prompt_input_exit"},
			target: "prompt_input_exit",
			hooks: []markerHook{
				{matcher: "prompt_input_exit", marker: "prompt-input-exit"},
				{matcher: "resume", marker: "resume"},
				{matcher: "logout", marker: "logout"},
			},
			wantRan:    []string{"prompt-input-exit"},
			wantNotRan: []string{"resume", "logout"},
		},
		{
			name:   "SubagentStop matches the child agent type",
			event:  plugin.HookSubagentStop,
			input:  Input{HookEventName: "SubagentStop"},
			target: "toolsmith:toolsmith",
			hooks: []markerHook{
				{matcher: "toolsmith:toolsmith", marker: "agent-type-hit"},
				{matcher: "subagent", marker: "agent-type-miss"},
			},
			check: func(t *testing.T, got hookRunOutcome) {
				if got.stop.Blocked || got.stop.Stopped {
					t.Fatalf("a plain touch hook must not block or stop: %+v", got.stop)
				}
			},
			wantRan:    []string{"agent-type-hit"},
			wantNotRan: []string{"agent-type-miss"},
		},
		{
			name:  "Notification matches the notification type",
			event: plugin.HookNotification,
			input: Input{HookEventName: "Notification", NotificationType: "warning"},
			hooks: []markerHook{
				{matcher: "warning", marker: "warning"},
				{matcher: "idle_prompt", marker: "idle"},
			},
			wantRan:    []string{"warning"},
			wantNotRan: []string{"idle"},
		},
		{
			name:  "Stop ignores a configured matcher",
			event: plugin.HookStop,
			input: Input{HookEventName: "Stop"},
			hooks: []markerHook{
				{matcher: "Bash", marker: "stop-ran"},
			},
			check: func(t *testing.T, got hookRunOutcome) {
				if got.stop.Blocked || got.stop.Stopped {
					t.Fatalf("a plain touch hook must not block or stop: %+v", got.stop)
				}
			},
			wantRan: []string{"stop-ran"},
		},
		{
			name:  "UserPromptSubmit ignores a configured matcher",
			event: plugin.HookUserPromptSubmit,
			input: Input{HookEventName: "UserPromptSubmit", Prompt: "hello"},
			hooks: []markerHook{
				{matcher: "startup", marker: "user-prompt-ran"},
			},
			check: func(t *testing.T, got hookRunOutcome) {
				if got.run.Stopped {
					t.Fatalf("a plain touch hook must not stop the prompt: %+v", got.run)
				}
			},
			wantRan: []string{"user-prompt-ran"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			r := newRunner(nil, "")
			for _, mh := range tc.hooks {
				r.Add(tc.event, plugin.RegisteredHook{
					Matcher: mh.matcher,
					Type:    "command",
					Timeout: 5,
					Command: "touch " + shellquote.Literal(filepath.Join(dir, mh.marker)),
				})
			}
			got := dispatchHooks(t, r, tc.event, tc.input, tc.target)
			if tc.check != nil {
				tc.check(t, got)
			}
			for _, name := range tc.wantRan {
				if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
					t.Fatalf("the %s-matched hook did not fire: %v", name, err)
				}
			}
			for _, name := range tc.wantNotRan {
				if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
					t.Fatalf("the %s-matched hook fired unexpectedly; stat err = %v", name, err)
				}
			}
		})
	}
}

func TestSupportedSummaryRunnableHooks(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		hooks []eventHook
		want  map[plugin.HookEvent]int
	}{
		{
			name: "counts runnable hooks per event",
			hooks: []eventHook{
				{event: plugin.HookPreToolUse, hook: plugin.RegisteredHook{Matcher: "*", Type: "command", Command: "echo a"}},
				{event: plugin.HookPreToolUse, hook: plugin.RegisteredHook{Matcher: "Write", Type: "command", Command: "echo b"}},
				{event: plugin.HookPostToolUse, hook: plugin.RegisteredHook{Matcher: "*", Type: "prompt", Prompt: "check"}},
				{event: plugin.HookSessionStart, hook: plugin.RegisteredHook{Matcher: "*", Type: "command", Command: "echo start"}},
			},
			want: map[plugin.HookEvent]int{
				plugin.HookPreToolUse:   2,
				plugin.HookPostToolUse:  1,
				plugin.HookSessionStart: 1,
			},
		},
		{
			name: "empty runner has no events",
			want: map[plugin.HookEvent]int{},
		},
		{
			name: "excludes unsupported handlers and invalid matchers",
			hooks: []eventHook{
				{event: plugin.HookPreToolUse, hook: plugin.RegisteredHook{Matcher: "*", Type: "command", Command: "echo a"}},
				{event: plugin.HookPreToolUse, hook: plugin.RegisteredHook{Matcher: "*", Type: "http"}},
				{event: plugin.HookPostToolUse, hook: plugin.RegisteredHook{Matcher: "(", Type: "command", Command: "echo b"}},
				{event: plugin.HookSessionStart, hook: plugin.RegisteredHook{Matcher: "Write", Type: "prompt", Prompt: "check"}},
			},
			want: map[plugin.HookEvent]int{
				plugin.HookPreToolUse:   1,
				plugin.HookSessionStart: 1,
			},
		},
		{
			name: "PostToolBatch counts a hook with an invalid matcher",
			hooks: []eventHook{
				{event: plugin.HookPostToolBatch, hook: plugin.RegisteredHook{Matcher: "(", Type: "command", Command: "echo batch"}},
			},
			want: map[plugin.HookEvent]int{plugin.HookPostToolBatch: 1},
		},
		{
			name: "Stop counts a hook with an invalid matcher",
			hooks: []eventHook{
				{event: plugin.HookStop, hook: plugin.RegisteredHook{Matcher: "(", Type: "command", Command: "echo stop"}},
			},
			want: map[plugin.HookEvent]int{plugin.HookStop: 1},
		},
		{
			name: "UserPromptSubmit counts a hook with an invalid matcher",
			hooks: []eventHook{
				{event: plugin.HookUserPromptSubmit, hook: plugin.RegisteredHook{Matcher: "(", Type: "command", Command: "echo prompt"}},
			},
			want: map[plugin.HookEvent]int{plugin.HookUserPromptSubmit: 1},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRunner(nil, "")
			for _, eh := range tc.hooks {
				r.Add(eh.event, eh.hook)
			}
			summary := r.SupportedSummary()
			if len(summary) != len(tc.want) {
				t.Fatalf("SupportedSummary() = %v, want %v", summary, tc.want)
			}
			for event, want := range tc.want {
				if summary[event] != want {
					t.Fatalf("SupportedSummary()[%s] = %d, want %d", event, summary[event], want)
				}
			}
		})
	}
}

func TestValidateMatcherDiagnostics(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		hooks       []eventHook
		wantDiags   int
		wantPlugin  string
		wantEvent   string
		wantMatcher string
	}{
		{
			name: "PostToolBatch invalid matcher is not diagnosed",
			hooks: []eventHook{
				{event: plugin.HookPostToolBatch, hook: plugin.RegisteredHook{Matcher: "(", Type: "command", Command: "echo batch", PluginName: "batch-plugin"}},
			},
			wantDiags: 0,
		},
		{
			name: "Stop invalid matcher is not diagnosed",
			hooks: []eventHook{
				{event: plugin.HookStop, hook: plugin.RegisteredHook{Matcher: "(", Type: "command", Command: "echo stop", PluginName: "stop-plugin"}},
			},
			wantDiags: 0,
		},
		{
			name: "MCP-prefixed matcher is diagnosed",
			hooks: []eventHook{
				{event: plugin.HookPreToolUse, hook: plugin.RegisteredHook{Matcher: "mcp__memory__search", Type: "command", Command: "echo claude-form", PluginName: "porting-plugin"}},
				{event: plugin.HookPreToolUse, hook: plugin.RegisteredHook{Matcher: "memory__.*", Type: "command", Command: "echo registered-form", PluginName: "porting-plugin"}},
			},
			wantDiags:   1,
			wantPlugin:  "porting-plugin",
			wantEvent:   string(plugin.HookPreToolUse),
			wantMatcher: "mcp__memory__search",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRunner(nil, "")
			for _, eh := range tc.hooks {
				r.Add(eh.event, eh.hook)
			}
			diags := r.Validate()
			if len(diags) != tc.wantDiags {
				t.Fatalf("Validate() = %+v, want %d diagnostics", diags, tc.wantDiags)
			}
			if tc.wantDiags == 0 {
				return
			}
			d := diags[0]
			if d.PluginName != tc.wantPlugin {
				t.Fatalf("PluginName = %q, want %q", d.PluginName, tc.wantPlugin)
			}
			if d.Event != tc.wantEvent {
				t.Fatalf("Event = %q, want %q", d.Event, tc.wantEvent)
			}
			if d.Matcher != tc.wantMatcher {
				t.Fatalf("Matcher = %q, want the mcp__-form matcher", d.Matcher)
			}
		})
	}
}

func TestParseHookOutput_PermissionDecisionDeny(t *testing.T) {
	t.Parallel()
	o := parseHookOutput(`{"hookSpecificOutput":{"permissionDecision":"deny","permissionDecisionReason":"dangerous operation"}}`, 0, nil)
	if o.PermissionDecision != "deny" {
		t.Fatalf("PermissionDecision = %q, want deny", o.PermissionDecision)
	}
	if o.PermissionReason != "dangerous operation" {
		t.Fatalf("PermissionReason = %q, want %q", o.PermissionReason, "dangerous operation")
	}
	if o.SystemMessage != "" {
		t.Fatalf("SystemMessage = %q, want empty (reason routes to PermissionReason)", o.SystemMessage)
	}
}

// Verify that clientAdapter implements promptHookClient at compile time.
var _ promptHookClient = clientAdapter{}

// TestClientAdapterGenerate verifies that clientAdapter.Generate delegates to
// the wrapped client's Complete. The promptHookClient check is the package-level
// compile-time assertion above.
func TestClientAdapterGenerate(t *testing.T) {
	calls := 0
	client := llm.NewClient()
	client.Register(&fakeProviderAdapter{
		name: "fake",
		completeFn: func(ctx context.Context, req llm.Request) (llm.Response, error) {
			calls++
			return llm.Response{
				Message: llm.Message{
					Role:    llm.RoleAssistant,
					Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "hello from fake"}},
				},
			}, nil
		},
	})
	ca := clientAdapter{client}
	resp, err := ca.Generate(context.Background(), llm.Request{
		Model:    "any-model",
		Provider: "fake",
		Messages: []llm.Message{llm.User("test")},
	})
	if err != nil {
		t.Fatalf("Generate error: %v", err)
	}
	if calls != 1 {
		t.Errorf("expected 1 Complete call, got %d", calls)
	}
	if resp.Message.Text() != "hello from fake" {
		t.Errorf("response text = %q, want %q", resp.Message.Text(), "hello from fake")
	}
}

// fakeProviderAdapter is a minimal llm.ProviderAdapter for testing.
type fakeProviderAdapter struct {
	name       string
	completeFn func(ctx context.Context, req llm.Request) (llm.Response, error)
}

func (f *fakeProviderAdapter) Name() string { return f.name }
func (f *fakeProviderAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	return f.completeFn(ctx, req)
}
func (f *fakeProviderAdapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	return nil, nil
}

// floodCommand is a bash fragment that writes head, then n filler bytes, then
// tail to the stream redirect names ("" for stdout, ">&2" for stderr).
func floodCommand(head string, n int, tail, redirect string) string {
	return fmt.Sprintf(`printf %%s %q %[4]s; head -c %[2]d /dev/zero | tr '\0' x %[4]s; printf %%s %[3]q %[4]s`, head, n, tail, redirect)
}

// assertCappedCapture fails unless got stays within capBytes plus the
// omission marker for a total-byte stream, and still starts with head and
// ends with tail: the cap bounds memory without losing either end.
func assertCappedCapture(t *testing.T, stream, got string, capBytes, total int, head, tail string) {
	t.Helper()
	if limit := capBytes + len(fmt.Sprintf(cappedoutput.OmissionMarker, total)); len(got) > limit {
		t.Fatalf("%s capture = %d bytes for a %d-byte stream, want at most %d (the %d-byte cap plus the omission marker)", stream, len(got), total, limit, capBytes)
	}
	if !strings.HasPrefix(got, head) {
		t.Fatalf("%s capture lost the stream's head %q; starts with %q", stream, head, got[:min(len(got), 32)])
	}
	if !strings.HasSuffix(got, tail) {
		t.Fatalf("%s capture lost the stream's tail %q; ends with %q", stream, tail, got[max(0, len(got)-32):])
	}
}

// TestCommandHookCaptureIsBoundedPerStream pins #4561: a hook that floods its
// stdout and stderr far past the cap still runs to completion with its exit
// code, and each stream's capture holds at most the cap, keeping the stream's
// head and tail. The production default applies when no override is set.
func TestCommandHookCaptureIsBoundedPerStream(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		override int
		capBytes int
	}{
		{name: "override", override: 4096, capBytes: 4096},
		{name: "production default", capBytes: maxHookOutputBytes},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			filler := 2*tc.capBytes + 1
			command := floodCommand("OUT-HEAD", filler, "OUT-TAIL", "") + "; " +
				floodCommand("ERR-HEAD", filler, "ERR-TAIL", ">&2") + "; exit 3"
			runtime := newSystemCommandHookRuntime()
			runtime.outputCapBytes = tc.override

			hr, err := executeCommandHook(context.Background(),
				plugin.RegisteredHook{Type: "command", Command: command, Timeout: 30},
				Input{CWD: t.TempDir(), HookEventName: string(plugin.HookPostToolUse)}, runtime)
			if err != nil {
				t.Fatalf("flooding hook returned an infrastructure error: %v", err)
			}
			if hr.ExitCode != 3 {
				t.Fatalf("ExitCode = %d, want the hook's own exit 3", hr.ExitCode)
			}
			total := len("OUT-HEAD") + filler + len("OUT-TAIL")
			assertCappedCapture(t, "stdout", hr.Stdout, tc.capBytes, total, "OUT-HEAD", "OUT-TAIL")
			assertCappedCapture(t, "stderr", hr.Stderr, tc.capBytes, total, "ERR-HEAD", "ERR-TAIL")
		})
	}
}

// TestPreToolUseExit2StillBlocksWhenItsStderrOverflowsTheCap pins that the cap
// never changes a hook's decision: a PreToolUse hook exiting 2 blocks the tool
// on its exit code, and its capped stderr still carries the reason's opening.
func TestPreToolUseExit2StillBlocksWhenItsStderrOverflowsTheCap(t *testing.T) {
	t.Parallel()
	const capBytes = 4096
	runtime := newSystemCommandHookRuntime()
	runtime.outputCapBytes = capBytes
	runner := newRunner(nil, "")
	runner.commandHookRuntime = runtime
	runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{
		Matcher: "*", Type: "command", Timeout: 30,
		Command: floodCommand("REASON-HEAD", 1<<20, "REASON-TAIL", ">&2") + "; exit 2",
	})

	r := runner.RunPreToolUse(context.Background(), Input{CWD: t.TempDir(), HookEventName: "PreToolUse", ToolName: "Bash"})
	if !r.Denied {
		t.Fatal("an exit-2 PreToolUse hook must block even when its stderr overflows the capture cap")
	}
	total := len("REASON-HEAD") + 1<<20 + len("REASON-TAIL")
	assertCappedCapture(t, "deny reason", r.DenyMessage, capBytes, total, "REASON-HEAD", "REASON-TAIL")
}

// TestClaudeErrorName pins the StopFailure error vocabulary. Anything not
// provable maps to "unknown": a hook matcher keys on this string, so a
// plausible-looking wrong name is worse than an honest one.
func TestClaudeErrorName(t *testing.T) {
	cases := []struct {
		name string
		err  error
		// kind is what llm.Kind reports for the fixture. Pinning it keeps the
		// suite honest about WHY each name is expected: llm.Kind re-derives the
		// category from the concrete error type, so a fixture that classifies
		// differently would make the name assertion prove nothing.
		kind llm.ErrorKind
		want string
	}{
		{"nil", nil, llm.KindUnknown, "unknown"},
		{"rate limit", llm.ErrorFromHTTPStatus("p", 429, "slow", nil, nil), llm.KindRateLimit, "rate_limit"},
		{"overloaded 529", llm.ErrorFromHTTPStatus("p", 529, "slow", nil, nil), llm.KindUnknown, "overloaded"},
		{"auth", llm.ErrorFromHTTPStatus("p", 401, "bad key", nil, nil), llm.KindAuthentication, "authentication_failed"},
		{"quota", llm.ErrorFromHTTPStatus("p", 400, "quota exceeded", nil, nil), llm.KindQuotaExceeded, "billing_error"},
		{"billing", llm.ErrorFromHTTPStatus("p", 422, "billing problem", nil, nil), llm.KindQuotaExceeded, "billing_error"},
		{"not found", llm.ErrorFromHTTPStatus("p", 404, "no model", nil, nil), llm.KindNotFound, "model_not_found"},
		// KindNotFound alone does not prove a missing model. An endpoint that
		// does not speak the protocol, and a continuation anchor the provider
		// forgot, both land here while the model exists.
		{"unsupported endpoint", llm.NewUnsupportedEndpointError("p", "responses stream closed with no events", nil), llm.KindNotFound, "unknown"},
		{"stale continuation anchor", llm.ErrorFromHTTPStatus("p", 404, "previous response not found", map[string]any{
			"error": map[string]any{"code": "previous_response_not_found"},
		}, nil), llm.KindNotFound, "unknown"},
		{"invalid", llm.ErrorFromHTTPStatus("p", 400, "bad", nil, nil), llm.KindInvalidRequest, "invalid_request"},
		{"server", llm.ErrorFromHTTPStatus("p", 500, "boom", nil, nil), llm.KindServer, "server_error"},
		// A missing or unrefreshable credential rides a ConfigurationError, which
		// is KindUnknown with no status. It is still provably an auth failure:
		// ProviderFailureSummary reports it as one, and it is the common auth
		// failure here (only a provider 401 arrives as KindAuthentication).
		{"sign in required", &llm.ConfigurationError{Message: "sign in to codex", Cause: llm.ErrSignInRequired}, llm.KindUnknown, "authentication_failed"},
		{"no credential", &llm.ConfigurationError{Message: "no credential found", Cause: llm.ErrNoCredential}, llm.KindUnknown, "authentication_failed"},
		{"other configuration error", &llm.ConfigurationError{Message: "auth = header needs auth_header"}, llm.KindUnknown, "unknown"},
		{"access denied without a code", llm.ErrorFromHTTPStatus("p", 403, "forbidden", nil, nil), llm.KindAccessDenied, "unknown"},
		{"access denied oauth org", llm.ErrorFromHTTPStatus("p", 403, "org not allowed", map[string]any{
			"error": map[string]any{"type": "oauth_org_not_allowed"},
		}, nil), llm.KindAccessDenied, "oauth_org_not_allowed"},
		{"context length", llm.ErrorFromHTTPStatus("p", 413, "too long", nil, nil), llm.KindContextLength, "unknown"},
		{"timeout", llm.ErrorFromHTTPStatus("p", 408, "timed out", nil, nil), llm.KindTimeout, "unknown"},
		{"content filter", llm.ErrorFromHTTPStatus("p", 400, "content filter policy violated", nil, nil), llm.KindContentFilter, "unknown"},
		{"unknown", errors.New("weird"), llm.KindUnknown, "unknown"},
		{"wrapped overloaded", &wrappedOverloadedError{llm.ErrorFromHTTPStatus("p", 529, "slow", nil, nil)}, llm.KindUnknown, "overloaded"},
	}
	for _, c := range cases {
		if got := llm.Kind(c.err); got != c.kind {
			t.Fatalf("%s: fixture classifies as %v, want %v — fix the fixture, not the mapping", c.name, got, c.kind)
		}
		if got := ClaudeErrorName(c.err); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

// wrappedOverloadedError buries the provider error behind another error, the shape a
// retry-group verdict takes in production. The mapping must read the provider
// error through the chain rather than report "server_error" for status 529.
type wrappedOverloadedError struct{ err error }

func (w *wrappedOverloadedError) Error() string { return "wrapped: " + w.err.Error() }
func (w *wrappedOverloadedError) Unwrap() error { return w.err }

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

func TestMatchTarget(t *testing.T) {
	cases := []struct {
		matcher string
		target  string
		want    bool
		wantErr bool
	}{
		{"", "Bash", true, false},
		{"*", "anything", true, false},
		{"Bash", "Bash", true, false},
		{"Bash", "BashOutput", false, false}, // exact mode — the headline fix
		{"Edit|Write|MultiEdit", "Write", true, false},
		{"Edit|Write", "Read", false, false},
		{"memory__.*", "memory__search", true, false}, // regex (has '.')
		{"memory", "memory__search", false, false},    // exact, no substring
		{".*__write.*", "fs__write_file", true, false},
		{"(", "Bash", false, true}, // invalid regex => no match + error
	}
	for _, c := range cases {
		got, err := matchTarget(c.matcher, c.target)
		if got != c.want || (err != nil) != c.wantErr {
			t.Errorf("matchTarget(%q,%q)=%v,err=%v want %v,err=%v", c.matcher, c.target, got, err, c.want, c.wantErr)
		}
	}
}

func TestMatchTarget_CommaAndSpaceSeparator(t *testing.T) {
	cases := []struct {
		matcher, target string
		want            bool
	}{
		{"Edit, Write", "Write", true},
		{"Edit,Write", "Edit", true},
		{"Edit, Write", "Read", false},
		{" Edit , Write ", "Write", true},
	}
	for _, c := range cases {
		got, err := matchTarget(c.matcher, c.target)
		if err != nil {
			t.Fatalf("matchTarget(%q,%q): %v", c.matcher, c.target, err)
		}
		if got != c.want {
			t.Errorf("matchTarget(%q,%q) = %v, want %v", c.matcher, c.target, got, c.want)
		}
	}
}

func TestMatchTarget_HyphenatedNameIsExact(t *testing.T) {
	if got, err := matchTarget("code-reviewer", "code-reviewer"); err != nil || !got {
		t.Errorf("code-reviewer must match itself, got %v err %v", got, err)
	}
	if got, _ := matchTarget("code-reviewer", "code-reviewers"); got {
		t.Errorf("code-reviewer must not match code-reviewers")
	}
}

// TestInvalidMatcherHandling covers an invalid-regex matcher at dispatch and
// load time: Notification dispatch must not emit an EventWarning that could
// re-enter Notification dispatch, PreToolUse dispatch skips the hook silently,
// and Validate reports each invalid matcher once with its plugin, event, and
// matcher.
func TestInvalidMatcherHandling(t *testing.T) {
	for _, tc := range []struct {
		name  string
		hooks []eventHook
		check func(t *testing.T, r *Runner)
	}{
		{
			name: "Notification dispatch does not emit a warning",
			hooks: []eventHook{
				namedCommandHook(plugin.HookNotification, "(", "broken-plugin", "echo should-not-run"),
			},
			check: func(t *testing.T, r *Runner) {
				const bound = 50
				depth := 0
				r.SetEventCallbackContext(func(_ context.Context, kind events.EventKind, data events.EventData) {
					if kind != events.EventWarning {
						return
					}
					depth++
					if depth > bound {
						// Stop the runaway so the test process survives to report the failure.
						return
					}
					r.RunNotification(context.Background(), Input{HookEventName: string(plugin.HookNotification)})
				})
				r.RunNotification(context.Background(), Input{HookEventName: string(plugin.HookNotification)})
				if depth > bound {
					t.Fatalf("invalid-matcher dispatch recursed past depth %d; MatchHooks must not emit on dispatch", bound)
				}
			},
		},
		{
			name: "PreToolUse dispatch skips the hook without emitting",
			hooks: []eventHook{
				namedCommandHook(plugin.HookPreToolUse, "(", "broken-plugin", "echo should-not-run"),
			},
			check: func(t *testing.T, r *Runner) {
				var emitted int
				r.SetEventCallbackContext(func(_ context.Context, kind events.EventKind, data events.EventData) {
					emitted++
				})
				for range 3 {
					if got := r.MatchHooks(plugin.HookPreToolUse, "Bash"); len(got) != 0 {
						t.Fatalf("invalid regex: hook must be skipped; got %d matches", len(got))
					}
				}
				if emitted != 0 {
					t.Fatalf("MatchHooks must not emit on the dispatch path; got %d events", emitted)
				}
			},
		},
		{
			name: "Validate reports an invalid matcher once",
			hooks: []eventHook{
				{event: plugin.HookPreToolUse, hook: plugin.RegisteredHook{Matcher: "(", Type: "command", Command: "echo x", PluginName: "broken-plugin"}},
				{event: plugin.HookPreToolUse, hook: plugin.RegisteredHook{Matcher: "Bash|Edit", Type: "command", Command: "echo ok", PluginName: "good-plugin"}},
				{event: plugin.HookPreToolUse, hook: plugin.RegisteredHook{Matcher: "*", Type: "command", Command: "echo all", PluginName: "good-plugin"}},
				{event: plugin.HookPreToolUse, hook: plugin.RegisteredHook{Matcher: "memory__.*", Type: "command", Command: "echo mcp", PluginName: "good-plugin"}},
			},
			check: func(t *testing.T, r *Runner) {
				diags := r.Validate()
				if len(diags) != 1 {
					t.Fatalf("expected exactly 1 invalid-matcher diagnostic, got %d: %+v", len(diags), diags)
				}
				d := diags[0]
				if d.PluginName != "broken-plugin" {
					t.Errorf("PluginName = %q, want %q", d.PluginName, "broken-plugin")
				}
				if d.Event != string(plugin.HookPreToolUse) {
					t.Errorf("Event = %q, want %q", d.Event, plugin.HookPreToolUse)
				}
				if !strings.Contains(d.Message, "broken-plugin") {
					t.Errorf("message %q should name the plugin", d.Message)
				}
				if !strings.Contains(d.Message, "(") {
					t.Errorf("message %q should name the offending matcher", d.Message)
				}
				if !strings.Contains(strings.ToLower(d.Message), "matcher") {
					t.Errorf("message %q should explain the matcher is invalid", d.Message)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRunner(nil, "")
			for _, h := range tc.hooks {
				r.Add(h.event, h.hook)
			}
			tc.check(t, r)
		})
	}
}

// scriptedCommandRuntime answers command hooks by program name without starting
// a process, and records every invocation it was asked to run.
type scriptedCommandRuntime struct {
	env     []string
	results map[string]hookResult

	mu          sync.Mutex
	invocations []commandHookInvocation
}

func (r *scriptedCommandRuntime) Environ() []string { return r.env }

func (r *scriptedCommandRuntime) Run(_ context.Context, invocation commandHookInvocation) (hookResult, error) {
	r.mu.Lock()
	r.invocations = append(r.invocations, invocation)
	r.mu.Unlock()
	result, ok := r.results[invocation.Program]
	if !ok {
		return hookResult{}, errors.New("no scripted result for " + invocation.Program)
	}
	return result, nil
}

func (r *scriptedCommandRuntime) invocationCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.invocations)
}

// scriptedExecHook is a command hook in exec form, so its Program is the
// command name the scripted runtime keys on.
func scriptedExecHook(matcher, program string) plugin.RegisteredHook {
	return plugin.RegisteredHook{
		Matcher: matcher, Type: "command", Command: program,
		Args: []string{"--scripted"}, Timeout: 5, PluginName: "scripted-plugin",
	}
}

func scriptedRunner(results map[string]hookResult) (*Runner, *scriptedCommandRuntime) {
	runtime := &scriptedCommandRuntime{results: results}
	runner := newRunner(nil, "")
	runner.commandHookRuntime = runtime
	return runner, runtime
}

func envEntries(t *testing.T, env []string) map[string]string {
	t.Helper()
	values := make(map[string]string, len(env))
	for _, entry := range env {
		name, value, ok := strings.Cut(entry, "=")
		if !ok {
			t.Fatalf("malformed environment entry %q", entry)
		}
		if _, duplicate := values[name]; duplicate {
			t.Fatalf("environment names %q twice: %v", name, env)
		}
		values[name] = value
	}
	return values
}

func TestPrepareCommandHookInvocation_ExecFormPlan(t *testing.T) {
	inherited := []string{
		"PATH=/inherited/bin",
		"SAFE=kept",
		"API_KEY=must-not-leak",
		"PRIVATE_TOKEN=must-not-leak",
		"CLAUDE_EFFORT=parent-value",
	}
	hook := plugin.RegisteredHook{
		Type: "command", Command: "/plugin/bin/check", Args: []string{"--pre", "literal"},
		Timeout: 17, PluginDir: "/plugin",
	}
	input := Input{
		SessionID: "session-1", CWD: "/session/dir", HookEventName: "PreToolUse",
		ToolName: "write_file", ToolInput: map[string]any{"path": "a.txt"},
		Effort: &Effort{Level: "high"},
	}

	invocation, err := prepareCommandHookInvocation(hook, input, inherited, nil)
	if err != nil {
		t.Fatalf("prepareCommandHookInvocation: %v", err)
	}

	if invocation.Program != "/plugin/bin/check" || !reflect.DeepEqual(invocation.Args, []string{"--pre", "literal"}) {
		t.Fatalf("command = %q %q, want the exec form unchanged", invocation.Program, invocation.Args)
	}
	if invocation.Timeout != 17*time.Second {
		t.Fatalf("Timeout = %v, want the configured 17s", invocation.Timeout)
	}
	if invocation.Dir != "/session/dir" {
		t.Fatalf("Dir = %q, want the session directory", invocation.Dir)
	}
	var stdin Input
	if err := json.Unmarshal(invocation.InputJSON, &stdin); err != nil {
		t.Fatalf("stdin JSON: %v", err)
	}
	if !reflect.DeepEqual(stdin, input) {
		t.Fatalf("stdin input = %#v, want %#v", stdin, input)
	}

	env := envEntries(t, invocation.Env)
	want := map[string]string{
		"PATH": "/inherited/bin", "SAFE": "kept",
		"CLAUDE_PLUGIN_ROOT": "/plugin", "PLUGIN_ROOT": "/plugin",
		"CLAUDE_PROJECT_DIR": "/session/dir", "CLAUDE_EFFORT": "high",
	}
	if !reflect.DeepEqual(env, want) {
		t.Fatalf("environment = %v, want %v", env, want)
	}
}

func TestPrepareCommandHookInvocation_NoEffortDropsTheInheritedOne(t *testing.T) {
	invocation, err := prepareCommandHookInvocation(
		plugin.RegisteredHook{Type: "command", Command: "check", Args: []string{"x"}},
		Input{CWD: "/session/dir"},
		[]string{"CLAUDE_EFFORT=parent-value"}, nil)
	if err != nil {
		t.Fatalf("prepareCommandHookInvocation: %v", err)
	}
	if _, present := envEntries(t, invocation.Env)["CLAUDE_EFFORT"]; present {
		t.Fatalf("a session without effort inherited the parent's: %v", invocation.Env)
	}
}

func TestPrepareCommandHookInvocation_ShellForm(t *testing.T) {
	for _, shell := range []string{"", "bash"} {
		invocation, err := prepareCommandHookInvocation(
			plugin.RegisteredHook{Type: "command", Command: "echo hi", Shell: shell}, Input{}, nil, nil)
		if err != nil {
			t.Fatalf("shell %q: %v", shell, err)
		}
		if invocation.Program != "bash" || !reflect.DeepEqual(invocation.Args, []string{"-c", "echo hi"}) {
			t.Fatalf("shell %q command = %q %q, want bash -c", shell, invocation.Program, invocation.Args)
		}
	}
	for _, shell := range []string{"powershell", "zsh"} {
		if _, err := prepareCommandHookInvocation(
			plugin.RegisteredHook{Type: "command", Command: "echo hi", Shell: shell}, Input{}, nil, nil); err == nil {
			t.Fatalf("shell %q was accepted", shell)
		}
	}
}

// A tool input that cannot be marshaled must stop the hook before it runs:
// launching it with no stdin would let a guard hook judge nothing.
func TestExecuteCommandHook_UnmarshalableToolInputRunsNothing(t *testing.T) {
	runtime := &scriptedCommandRuntime{results: map[string]hookResult{"check": {}}}
	_, err := executeCommandHook(context.Background(),
		plugin.RegisteredHook{Type: "command", Command: "check", Args: []string{"x"}},
		Input{ToolInput: map[string]any{"unsupported": func() {}}}, runtime)
	if err == nil {
		t.Fatal("a tool input that cannot be marshaled prepared a command")
	}
	if runtime.invocationCount() != 0 {
		t.Fatalf("the hook ran %d times despite the marshal failure", runtime.invocationCount())
	}
}

// A hook whose context is already canceled must not start its command.
func TestRunPostToolUse_CanceledContextStartsNoCommand(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	runner := newRunner(nil, "")
	runner.Add(plugin.HookPostToolUse, plugin.RegisteredHook{
		Matcher: "*", Type: "command", Timeout: 5, Command: "touch " + marker,
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	result := runner.RunPostToolUse(ctx, Input{CWD: t.TempDir(), HookEventName: "PostToolUse", ToolName: "Edit"})

	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the hook command ran under a canceled context")
	}
	if len(result.ModelContext) != 1 {
		t.Fatalf("a canceled hook must report one failure to the model, got %q", result.ModelContext)
	}
}

func TestExecuteCommandHook_NilRuntimeRunsThroughTheSystemRuntime(t *testing.T) {
	result, err := executeCommandHook(context.Background(),
		plugin.RegisteredHook{Type: "command", Command: "printf", Args: []string{"%s", "ran"}, Timeout: 5},
		Input{CWD: t.TempDir()}, nil)
	if err != nil {
		t.Fatalf("executeCommandHook: %v", err)
	}
	if result.Stdout != "ran" {
		t.Fatalf("stdout = %q, want the command's output", result.Stdout)
	}
}

type exitCodeError int

func (e exitCodeError) Error() string { return "scripted exit" }
func (e exitCodeError) ExitCode() int { return int(e) }

func TestSystemCommandHookRuntime_RunOutcomes(t *testing.T) {
	t.Setenv("RUNTIME_ENVIRON_PROBE", "inherited")
	if !strings.Contains(strings.Join(systemCommandHookRuntime{}.Environ(), "\n"), "RUNTIME_ENVIRON_PROBE=inherited") {
		t.Fatal("a runtime without an environ override must report the process environment")
	}

	recheck := sandbox.NewBackendRecheck(func() sandbox.CheckOutcome { return sandbox.CheckPassed })
	host := sandbox.HostFacts{OS: "linux", Home: t.TempDir(), BwrapPath: "/usr/bin/bwrap", BwrapRecheck: recheck}
	rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite}, host, t.TempDir())
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	wrapper, err := sandbox.NewWrapper(rp, host.BwrapPath, sandbox.SessionDirs{Scratch: t.TempDir()})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}

	for name, sandboxWrapper := range map[string]*sandbox.Wrapper{"unconfined": nil, "confined": wrapper} {
		t.Run(name, func(t *testing.T) {
			processErr := error(nil)
			runtime := systemCommandHookRuntime{run: func(_ context.Context, _ commandHookInvocation, cmd *exec.Cmd) error {
				_, _ = cmd.Stdout.Write([]byte("captured"))
				return processErr
			}}
			invocation := commandHookInvocation{Program: "scripted-hook", Timeout: time.Second, SandboxWrapper: sandboxWrapper}

			result, err := runtime.Run(context.Background(), invocation)
			if err != nil || result.Stdout != "captured" || result.ExitCode != 0 {
				t.Fatalf("clean exit = %#v, %v", result, err)
			}

			processErr = exitCodeError(2)
			result, err = runtime.Run(context.Background(), invocation)
			if err != nil || result.ExitCode != 2 {
				t.Fatalf("a nonzero exit is a result, not an error: %#v, %v", result, err)
			}

			processErr = errors.New("scripted process failure")
			if _, err = runtime.Run(context.Background(), invocation); !errors.Is(err, processErr) {
				t.Fatalf("a process that could not run must surface its error, got %v", err)
			}
		})
	}
}

// Hooks run in parallel, but their updatedInput merges in registration order:
// a later hook extends the earlier one's change and wins a shared key. A hook
// that denies the call still contributes its change.
func TestRunPreToolUse_MergesUpdatedInputAcrossHooks(t *testing.T) {
	runner, _ := scriptedRunner(map[string]hookResult{
		"first":  {Stdout: `{"hookSpecificOutput":{"permissionDecision":"deny","updatedInput":{"source":"first","shared":"first"}}}`},
		"second": {Stdout: `{"hookSpecificOutput":{"updatedInput":{"shared":"second","answer":"yes"}}}`},
	})
	runner.Add(plugin.HookPreToolUse, scriptedExecHook("*", "first"), scriptedExecHook("*", "second"))

	result := runner.RunPreToolUse(context.Background(), Input{CWD: "/tmp", HookEventName: "PreToolUse", ToolName: "Bash"})

	if !result.Denied {
		t.Fatal("the first hook's deny was lost")
	}
	want := map[string]any{"source": "first", "shared": "second", "answer": "yes"}
	if !reflect.DeepEqual(result.UpdatedInput, want) {
		t.Fatalf("UpdatedInput = %v, want %v", result.UpdatedInput, want)
	}
}

// Every event that reports terminal sequences delivers each hook's, in
// registration order, and skips a hook that sent none.
func TestTerminalSequencesAreCollectedOnEveryReportingEvent(t *testing.T) {
	ctx := context.Background()
	input := Input{CWD: "/tmp", ToolName: "Bash"}
	cases := map[string]struct {
		event plugin.HookEvent
		run   func(*Runner) []string
	}{
		"PreToolUse":   {plugin.HookPreToolUse, func(r *Runner) []string { return r.RunPreToolUse(ctx, input).TerminalSequences }},
		"PostToolUse":  {plugin.HookPostToolUse, func(r *Runner) []string { return r.RunPostToolUse(ctx, input).TerminalSequences }},
		"Stop":         {plugin.HookStop, func(r *Runner) []string { return r.RunStop(ctx, input).TerminalSequences }},
		"SubagentStop": {plugin.HookSubagentStop, func(r *Runner) []string { return r.RunSubagentStopFor(ctx, input, "agent").TerminalSequences }},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			runner, _ := scriptedRunner(map[string]hookResult{
				"a":    {Stdout: `{"terminalSequence":"seq-a"}`},
				"none": {Stdout: `{}`},
				"b":    {Stdout: `{"terminalSequence":"seq-b"}`},
			})
			runner.Add(tc.event, scriptedExecHook("*", "a"), scriptedExecHook("*", "none"), scriptedExecHook("*", "b"))

			if got := tc.run(runner); !reflect.DeepEqual(got, []string{"seq-a", "seq-b"}) {
				t.Fatalf("terminal sequences = %q, want [seq-a seq-b]", got)
			}
		})
	}
}

func TestRunStop_JSONBlockDecisionBlocksWithItsReason(t *testing.T) {
	ctx := context.Background()
	input := Input{CWD: "/tmp"}
	runner, _ := scriptedRunner(map[string]hookResult{
		"block":   {Stdout: `{"decision":"block","reason":"keep going"}`},
		"approve": {Stdout: `{"decision":"approve","reason":"fine"}`},
	})
	runner.Add(plugin.HookStop, scriptedExecHook("*", "block"))
	runner.Add(plugin.HookSubagentStop, scriptedExecHook("*", "approve"))

	if stop := runner.RunStop(ctx, input); !stop.Blocked || stop.BlockReason != "keep going" {
		t.Fatalf("RunStop = %#v, want blocked with the hook's reason", stop)
	}
	if stop := runner.RunSubagentStopFor(ctx, input, "agent"); stop.Blocked {
		t.Fatalf("RunSubagentStopFor blocked on an approval: %#v", stop)
	}
}

// A blank SessionStart kind is an ordinary startup, so a hook aimed at startup
// runs and one aimed at another kind does not.
func TestRunSessionStartFor_BlankKindMeansStartup(t *testing.T) {
	runner, _ := scriptedRunner(map[string]hookResult{
		"startup": {Stdout: "startup context"},
		"resume":  {Stdout: "resume context"},
	})
	runner.Add(plugin.HookSessionStart, scriptedExecHook("startup", "startup"), scriptedExecHook("resume", "resume"))
	ctx := context.Background()
	input := Input{CWD: "/tmp", HookEventName: "SessionStart"}

	startup := runner.RunSessionStartFor(ctx, input, plugin.SessionStartKindStartup)
	for _, blank := range []plugin.SessionStartKind{"", "  "} {
		if got := runner.RunSessionStartFor(ctx, input, blank); !reflect.DeepEqual(got, startup) {
			t.Fatalf("kind %q = %#v, want the startup result %#v", blank, got, startup)
		}
	}
	if !reflect.DeepEqual(startup.ModelContext, []string{"startup context"}) {
		t.Fatalf("startup model context = %q, want only the startup hook's", startup.ModelContext)
	}
}

func TestHookLifecycleEventsCarryTheCommandExitCode(t *testing.T) {
	runner, _ := scriptedRunner(map[string]hookResult{
		"deny": {ExitCode: 2, Stderr: "no"},
		"pass": {},
	})
	runner.Add(plugin.HookPreToolUse, scriptedExecHook("Bash", "deny"), scriptedExecHook("Bash|Read", "pass"))
	var mu sync.Mutex
	starts := 0
	exitCodes := map[string]int{}
	runner.SetEventCallbackContext(func(_ context.Context, kind events.EventKind, data events.EventData) {
		mu.Lock()
		defer mu.Unlock()
		switch kind {
		case events.EventHookStart:
			starts++
		case events.EventHookEnd:
			end := data.(events.HookEndData)
			exitCodes[end.Matcher] = end.ExitCode
		}
	})

	runner.RunPreToolUse(context.Background(), Input{CWD: "/tmp", ToolName: "Bash"})

	if starts != 2 {
		t.Fatalf("hook starts = %d, want 2", starts)
	}
	if want := map[string]int{"Bash": 2, "Bash|Read": 0}; !reflect.DeepEqual(exitCodes, want) {
		t.Fatalf("HookEnd exit codes by matcher = %v, want %v", exitCodes, want)
	}
}

func TestNewRunner_PromptHookThroughTheClient(t *testing.T) {
	calls := 0
	client := llm.NewClient()
	client.Register(&fakeProviderAdapter{
		name: "fake",
		completeFn: func(_ context.Context, req llm.Request) (llm.Response, error) {
			calls++
			return llm.Response{Message: llm.Assistant("client output")}, nil
		},
	})
	runner := NewRunner(client, "any-model")
	runner.Add(plugin.HookNotification, plugin.RegisteredHook{Matcher: "*", Type: "prompt", Prompt: "check"})

	result := runner.RunNotification(context.Background(), Input{CWD: "/tmp", HookEventName: "Notification"})

	if calls != 1 || !reflect.DeepEqual(result.UserMessages, []string{"client output"}) {
		t.Fatalf("prompt hook through the client = %#v after %d calls", result, calls)
	}
}

func TestNewRunner_NilClientSkipsPromptHooks(t *testing.T) {
	runner := NewRunner(nil, "unused")
	runner.Add(plugin.HookNotification, plugin.RegisteredHook{Matcher: "*", Type: "prompt", Prompt: "check"})

	result := runner.RunNotification(context.Background(), Input{CWD: "/tmp", HookEventName: "Notification"})

	if len(result.UserMessages) != 1 || len(result.ModelContext) != 0 {
		t.Fatalf("a prompt hook without a client must be skipped with one notice to the user: %#v", result)
	}
}

func TestPromptHookClientFailureReachesTheModel(t *testing.T) {
	failure := errors.New("scripted client failure")
	client := &mockPromptHookClient{err: failure}
	hook := plugin.RegisteredHook{Matcher: "*", Type: "prompt", Prompt: "check"}

	if _, err := executePromptHook(context.Background(), client, "model", hook, Input{}); !errors.Is(err, failure) {
		t.Fatalf("executePromptHook error = %v, want the client's failure", err)
	}

	runner := newRunner(client, "model")
	runner.Add(plugin.HookPostToolUse, hook)
	result := runner.RunPostToolUse(context.Background(), Input{CWD: "/tmp", ToolName: "Bash"})
	if len(result.ModelContext) != 1 || len(result.UserMessages) != 0 {
		t.Fatalf("a failed prompt hook must report once to the model only: %#v", result)
	}
}

// NewRunner wires a prompt-hook adapter for a client and leaves it unset for
// nil while still constructing a usable Runner.
func TestNewRunner(t *testing.T) {
	for _, tc := range []struct {
		name   string
		client *llm.Client
		model  string
		check  func(t *testing.T, r *Runner)
	}{
		{
			name:   "client wires prompt-hook adapter",
			client: llm.NewClient(),
			model:  "gpt-test",
			check: func(t *testing.T, r *Runner) {
				if r == nil || r.client == nil {
					t.Fatal("NewRunner with a client should wire a prompt-hook client")
				}
				if r.model != "gpt-test" {
					t.Errorf("model = %q, want gpt-test", r.model)
				}
			},
		},
		{
			name: "nil client leaves prompt-hook client unset",
			check: func(t *testing.T, r *Runner) {
				if r == nil || r.client != nil {
					t.Fatal("NewRunner(nil) should leave the prompt-hook client unset")
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.check(t, NewRunner(tc.client, tc.model))
		})
	}
}

// executeCommandHook rejects the reserved powershell shell and any non-bash
// shell selection.
func TestExecuteCommandHook_ShellSelection(t *testing.T) {
	for _, tc := range []struct {
		name    string
		shell   string
		wantErr string
	}{
		{name: "powershell is rejected", shell: "powershell", wantErr: "powershell"},
		{name: "non-bash shell is rejected", shell: "tcsh", wantErr: "unsupported shell"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := executeCommandHook(context.Background(),
				plugin.RegisteredHook{Type: "command", Command: "echo hi", Shell: tc.shell, Timeout: 5}, Input{}, newSystemCommandHookRuntime())
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("%s shell should be rejected, got %v", tc.shell, err)
			}
		})
	}
}

// runHook skips a prompt hook without a client, treats an unknown handler type
// as a no-op that continues, and surfaces an infrastructure error as a
// non-blocking IsError output.
func TestRunHookOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name  string
		hook  plugin.RegisteredHook
		check func(t *testing.T, out parsedHookOutput)
	}{
		{
			name: "prompt hook without a client is skipped",
			hook: plugin.RegisteredHook{Type: "prompt"},
			check: func(t *testing.T, out parsedHookOutput) {
				if !out.Continue || !strings.Contains(out.SystemMessage, "no LLM client") {
					t.Errorf("prompt hook without a client should be skipped, got %+v", out)
				}
			},
		},
		{
			name: "unknown hook type continues",
			hook: plugin.RegisteredHook{Type: "mystery"},
			check: func(t *testing.T, out parsedHookOutput) {
				if !out.Continue {
					t.Errorf("unknown hook type should continue, got %+v", out)
				}
			},
		},
		{
			name: "command shell error is non-blocking",
			hook: plugin.RegisteredHook{Type: "command", Command: "echo hi", Shell: "tcsh", Timeout: 5},
			check: func(t *testing.T, out parsedHookOutput) {
				if !out.Continue || !out.IsError {
					t.Errorf("a shell error should yield a non-blocking IsError output, got %+v", out)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRunner(nil, "")
			tc.check(t, r.runHook(context.Background(), tc.hook, plugin.HookPreToolUse, Input{}))
		})
	}
}

func TestMergeHookInputMaps(t *testing.T) {
	for _, tc := range []struct {
		name string
		dst  map[string]any
		src  map[string]any
		want map[string]any
	}{
		{
			name: "empty source returns destination",
			dst:  map[string]any{"a": 1},
			want: map[string]any{"a": 1},
		},
		{
			name: "nil destination is allocated from source",
			src:  map[string]any{"x": 1, "y": 2},
			want: map[string]any{"x": 1, "y": 2},
		},
		{
			name: "source overrides destination keys",
			dst:  map[string]any{"x": 1},
			src:  map[string]any{"x": 9, "z": 3},
			want: map[string]any{"x": 9, "z": 3},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := mergeHookInputMaps(tc.dst, tc.src); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("mergeHookInputMaps = %v, want %v", got, tc.want)
			}
		})
	}
}

// RunSessionEndFor dispatches SessionEnd hooks (fire-and-forget, no result).
func TestRunSessionEndFor(t *testing.T) {
	r := newRunner(nil, "")
	h := namedCommandHook(plugin.HookSessionEnd, "*", "p", "true")
	r.Add(h.event, h.hook)
	// Must not panic and must complete synchronously.
	r.RunSessionEndFor(context.Background(), Input{}, "other")
}
