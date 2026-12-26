package hooks

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/llm"
)

// TestInput_PromptFieldMarshalsAlongsideUserPrompt verifies that a
// UserPromptSubmit-style Input carries the official Claude "prompt" field as well
// as the legacy "user_prompt" alias, with the same value. A Claude-style hook
// reads "prompt"; before this fix evener sent only "user_prompt" (Fix 5).
func TestInput_PromptFieldMarshalsAlongsideUserPrompt(t *testing.T) {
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

// TestRunUserPromptSubmit_PipesPromptToStdin verifies the runner pipes the
// official "prompt" field to a command hook's stdin (the end-to-end wire path),
// not only the legacy alias. A command hook echoes its stdin; the parsed output
// must contain the prompt value under "prompt" (Fix 5).
func TestRunUserPromptSubmit_PipesPromptToStdin(t *testing.T) {
	r := newRunner(nil, "")
	// The hook prints whether stdin carried a top-level "prompt" key with our value.
	r.Add(plugin.HookUserPromptSubmit, plugin.RegisteredHook{
		Matcher: "*",
		Type:    "command",
		Timeout: 5,
		Command: `grep -q '"prompt":"hello world"' && echo "prompt-present" || echo "prompt-MISSING"`,
	})

	out := r.RunUserPromptSubmit(context.Background(), Input{
		HookEventName: "UserPromptSubmit",
		Prompt:        "hello world",
		UserPrompt:    "hello world",
	})
	joined := strings.Join(out.ModelContext, " ")
	if !strings.Contains(joined, "prompt-present") {
		t.Fatalf("command hook did not see top-level \"prompt\" on stdin; messages = %v", out.ModelContext)
	}
}

// --- Task 8: Command Hook Execution ---

func TestExecuteCommandHook(t *testing.T) {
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

func TestHookRunner_MatcherRegex(t *testing.T) {
	runner := newRunner(nil, "")
	runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{
		Matcher: "Write|Edit",
		Type:    "command",
		Command: "echo matched",
		Timeout: 5,
	})

	matched := runner.MatchHooks(plugin.HookPreToolUse, "Write")
	if len(matched) != 1 {
		t.Fatalf("expected 1 match for Write, got %d", len(matched))
	}

	matched = runner.MatchHooks(plugin.HookPreToolUse, "Edit")
	if len(matched) != 1 {
		t.Fatalf("expected 1 match for Edit, got %d", len(matched))
	}

	matched = runner.MatchHooks(plugin.HookPreToolUse, "Bash")
	if len(matched) != 0 {
		t.Fatalf("expected 0 matches for Bash, got %d", len(matched))
	}
}

func TestHookRunner_WildcardMatcher(t *testing.T) {
	runner := newRunner(nil, "")
	runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{
		Matcher: "*",
		Type:    "command",
		Command: "echo wildcard",
		Timeout: 5,
	})

	for _, tool := range []string{"Write", "Read", "Bash", "anything"} {
		matched := runner.MatchHooks(plugin.HookPreToolUse, tool)
		if len(matched) != 1 {
			t.Errorf("expected 1 match for %q with wildcard, got %d", tool, len(matched))
		}
	}
}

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

// TestRunSubagentStartFor_MatchesAgentType proves SubagentStart hooks match on
// the child's agent type, the same value its agent_type input carries.
func TestRunSubagentStartFor_MatchesAgentType(t *testing.T) {
	r := newRunner(nil, "")
	r.Add(plugin.HookSubagentStart, plugin.RegisteredHook{Matcher: "^toolsmith:toolsmith$", Type: "command", Timeout: 5,
		Command: `echo '{"hookSpecificOutput":{"hookEventName":"SubagentStart","additionalContext":"injected"}}'`})
	got := r.RunSubagentStartFor(context.Background(), Input{HookEventName: "SubagentStart"}, "toolsmith:toolsmith")
	if len(got.ModelContext) != 1 || got.ModelContext[0] != "injected" {
		t.Fatalf("ModelContext = %v, want the injected context", got.ModelContext)
	}
	miss := r.RunSubagentStartFor(context.Background(), Input{HookEventName: "SubagentStart"}, "other")
	if len(miss.ModelContext) != 0 {
		t.Fatalf("another agent type must not match, got %v", miss.ModelContext)
	}
}

// TestRunSubagentStartFor_MatchesAnAgentTypeThatLooksLikeAToolName proves a
// non-tool matcher target is never rewritten into Claude's tool vocabulary. An
// agent type named "shell" is not a tool name: translating it would match "Bash"
// while the input's agent_type stayed "shell", so the hook aimed at the agent
// would silently never fire.
func TestRunSubagentStartFor_MatchesAnAgentTypeThatLooksLikeAToolName(t *testing.T) {
	r := newRunner(nil, "")
	r.Add(plugin.HookSubagentStart, plugin.RegisteredHook{Matcher: "^shell$", Type: "command", Timeout: 5,
		Command: `echo '{"hookSpecificOutput":{"hookEventName":"SubagentStart","additionalContext":"shell injected"}}'`})
	got := r.RunSubagentStartFor(context.Background(), Input{HookEventName: "SubagentStart", AgentType: "shell"}, "shell")
	if len(got.ModelContext) != 1 || got.ModelContext[0] != "shell injected" {
		t.Fatalf("ModelContext = %v, want the context for an agent type named \"shell\"", got.ModelContext)
	}
	// The translated spelling must NOT be what the matcher sees, or the hook would
	// fire for a differently-named agent.
	if wrong := r.RunSubagentStartFor(context.Background(), Input{HookEventName: "SubagentStart", AgentType: "Bash"}, "Bash"); len(wrong.ModelContext) != 0 {
		t.Fatalf("an agent type named \"Bash\" matched ^shell$: %v", wrong.ModelContext)
	}
}

// TestRunSubagentStartFor_Exit2IsUserOnly proves a spawn warning reaches the
// operator and never the child's model, as one summarized line.
func TestRunSubagentStartFor_Exit2IsUserOnly(t *testing.T) {
	r := newRunner(nil, "")
	r.Add(plugin.HookSubagentStart, plugin.RegisteredHook{Type: "command", Timeout: 5,
		Command: `echo "spawn warning" >&2; exit 2`})
	got := r.RunSubagentStartFor(context.Background(), Input{HookEventName: "SubagentStart"}, "subagent")
	if len(got.ModelContext) != 0 {
		t.Fatalf("exit 2 must not reach the model, got %v", got.ModelContext)
	}
	if len(got.UserMessages) != 1 {
		t.Fatalf("exit 2 stderr must reach the user, got %v", got.UserMessages)
	}
	if !strings.Contains(got.UserMessages[0], "SubagentStart") {
		t.Fatalf("a failed SubagentStart hook must warn with the event, hook, and exit code; got %q", got.UserMessages[0])
	}

	// SubagentStart has no decision control in Claude, so decision:"block" must
	// not stop the child either: the exit-2 warning above is the only effect.
	blocked := newRunner(nil, "")
	blocked.Add(plugin.HookSubagentStart, plugin.RegisteredHook{Type: "command", Timeout: 5,
		Command: `echo '{"decision":"block","reason":"no spawn"}'`})
	if res := blocked.RunSubagentStartFor(context.Background(), Input{HookEventName: "SubagentStart"}, "subagent"); res.Stopped {
		t.Fatalf("SubagentStart decision:block must be dropped, got Stopped with %q", res.StopReason)
	}
}

// TestRunSubagentStartFor_HonorsContinueFalse covers Claude's universal continue
// field on the new event: the runner reports the stop and its reason, and the
// dispatch site decides how to end the launch.
func TestRunSubagentStartFor_HonorsContinueFalse(t *testing.T) {
	r := newRunner(nil, "")
	r.Add(plugin.HookSubagentStart, plugin.RegisteredHook{Type: "command", Timeout: 5,
		Command: `echo '{"continue":false,"stopReason":"no spawn"}'`})
	got := r.RunSubagentStartFor(context.Background(), Input{HookEventName: "SubagentStart"}, "subagent")
	if !got.Stopped || got.StopReason != "no spawn" {
		t.Fatalf("Stopped/StopReason = %t/%q, want true/%q", got.Stopped, got.StopReason, "no spawn")
	}
}

func TestHookRunner_PreToolUse_Deny(t *testing.T) {
	runner := newRunner(nil, "")
	// A command hook that outputs a deny JSON
	runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{
		Matcher: "*",
		Type:    "command",
		Command: `echo '{"hookSpecificOutput":{"permissionDecision":"deny","permissionDecisionReason":"not allowed"}}'`,
		Timeout: 5,
	})

	input := Input{
		CWD:           "/tmp",
		HookEventName: "PreToolUse",
		ToolName:      "Write",
	}

	result := runner.RunPreToolUse(context.Background(), input)
	if !result.Denied {
		t.Error("expected Denied=true")
	}
	if result.DenyMessage != "not allowed" {
		t.Errorf("DenyMessage = %q, want \"not allowed\"", result.DenyMessage)
	}
}

func TestHookRunner_PreToolUse_ExitCode2Denies(t *testing.T) {
	runner := newRunner(nil, "")
	runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{
		Matcher: "*",
		Type:    "command",
		Command: `echo "blocked by hook" >&2; exit 2`,
		Timeout: 5,
	})

	result := runner.RunPreToolUse(context.Background(), Input{
		CWD:           "/tmp",
		HookEventName: "PreToolUse",
		ToolName:      "Write",
	})
	if !result.Denied {
		t.Fatal("expected exit code 2 to deny PreToolUse")
	}
	if !strings.Contains(result.DenyMessage, "blocked by hook") {
		t.Fatalf("DenyMessage = %q, want hook stderr", result.DenyMessage)
	}
	// An exit-2 deny's stderr is ONLY the DenyMessage — it must not also leak into
	// the model or user buckets (guards the `!denied || !o.IsError` routing guard).
	if len(result.ModelContext) != 0 {
		t.Fatalf("exit-2 deny must not populate ModelContext: %v", result.ModelContext)
	}
	if len(result.UserMessages) != 0 {
		t.Fatalf("exit-2 deny must not populate UserMessages: %v", result.UserMessages)
	}
}

func TestHookRunner_NoHooks(t *testing.T) {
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

func TestParseHookOutput_PreToolUseDeny(t *testing.T) {
	output := `{"hookSpecificOutput":{"permissionDecision":"deny","permissionDecisionReason":"dangerous operation"}}`
	result := parseHookOutput(output, 0, nil)
	if result.PermissionDecision != "deny" {
		t.Errorf("PermissionDecision = %q, want deny", result.PermissionDecision)
	}
	if result.PermissionReason != "dangerous operation" {
		t.Errorf("PermissionReason = %q, want %q", result.PermissionReason, "dangerous operation")
	}
}

func TestParseHookOutput_PermissionDecisionAllow(t *testing.T) {
	o := parseHookOutput(`{"hookSpecificOutput":{"permissionDecision":"allow","permissionDecisionReason":"looks fine"}}`, 0, nil)
	if o.PermissionDecision != "allow" {
		t.Fatalf("PermissionDecision = %q, want allow", o.PermissionDecision)
	}
	if o.PermissionReason != "looks fine" {
		t.Fatalf("PermissionReason = %q, want \"looks fine\"", o.PermissionReason)
	}
}

func TestParseHookOutput_PermissionDecisionReason(t *testing.T) {
	o := parseHookOutput(`{"hookSpecificOutput":{"permissionDecision":"deny","permissionDecisionReason":"dangerous"}}`, 0, nil)
	if o.PermissionDecision != "deny" {
		t.Fatalf("PermissionDecision = %q, want deny", o.PermissionDecision)
	}
	if o.PermissionReason != "dangerous" {
		t.Fatalf("PermissionReason = %q, want dangerous", o.PermissionReason)
	}
	if o.SystemMessage != "" {
		t.Fatalf("SystemMessage = %q, want empty (reason routes to PermissionReason)", o.SystemMessage)
	}
}

func TestParseHookOutput_DeprecatedTopLevelDecision(t *testing.T) {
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
	output := `{"decision": "block", "reason": "not ready to stop"}`
	result := parseHookOutput(output, 0, nil)
	if !result.Blocked {
		t.Error("expected Blocked=true")
	}
	if result.BlockReason != "not ready to stop" {
		t.Errorf("BlockReason = %q, want %q", result.BlockReason, "not ready to stop")
	}
}

func TestParseHookOutput_ExitCode2(t *testing.T) {
	result := parseHookOutput("error details here", 2, nil)
	if !result.IsError {
		t.Error("expected IsError=true for exit code 2")
	}
	if result.SystemMessage != "error details here" {
		t.Errorf("SystemMessage = %q, want %q", result.SystemMessage, "error details here")
	}
}

func TestParseHookOutput_UpdatedInput(t *testing.T) {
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

func TestHookRunner_NoCallbackNoEvents(t *testing.T) {
	runner := newRunner(nil, "")
	runner.Add(plugin.HookSessionStart, plugin.RegisteredHook{
		Matcher: "*",
		Type:    "command",
		Command: "echo hello",
		Timeout: 5,
	})

	// Should not panic when no callback is set, and must still return correct output.
	// SessionStart is a context event: plain stdout routes to ModelContext.
	input := Input{
		CWD:           "/tmp",
		HookEventName: "SessionStart",
	}
	result := runner.RunSessionStartFor(context.Background(), input, plugin.SessionStartKindStartup)
	if len(result.ModelContext) != 1 || result.ModelContext[0] != "hello" {
		t.Errorf("RunSessionStart without callback: ModelContext = %v, want [hello]", result.ModelContext)
	}
}

func TestHookRunner_SupportedSummary_CountsRunnableHooksPerEvent(t *testing.T) {
	runner := newRunner(nil, "")
	runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{Matcher: "*", Type: "command", Command: "echo a"})
	runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{Matcher: "Write", Type: "command", Command: "echo b"})
	runner.Add(plugin.HookPostToolUse, plugin.RegisteredHook{Matcher: "*", Type: "prompt", Prompt: "check"})
	runner.Add(plugin.HookSessionStart, plugin.RegisteredHook{Matcher: "*", Type: "command", Command: "echo start"})

	summary := runner.SupportedSummary()

	if summary[plugin.HookPreToolUse] != 2 {
		t.Errorf("PreToolUse count = %d, want 2", summary[plugin.HookPreToolUse])
	}
	if summary[plugin.HookPostToolUse] != 1 {
		t.Errorf("PostToolUse count = %d, want 1", summary[plugin.HookPostToolUse])
	}
	if summary[plugin.HookSessionStart] != 1 {
		t.Errorf("SessionStart count = %d, want 1", summary[plugin.HookSessionStart])
	}
	// Events with no hooks should not appear.
	if _, ok := summary[plugin.HookStop]; ok {
		t.Error("Stop should not be in summary when no hooks registered")
	}
}

func TestHookRunner_SupportedSummary_Empty(t *testing.T) {
	runner := newRunner(nil, "")
	summary := runner.SupportedSummary()
	if len(summary) != 0 {
		t.Errorf("expected empty summary, got %v", summary)
	}
}

// TestHookRunner_SupportedSummary verifies that SupportedSummary counts only hooks
// that can actually run: a hook with an unsupported handler type (http) or an
// invalid-regex matcher is excluded, and an event with zero runnable hooks is
// omitted entirely.
func TestHookRunner_SupportedSummary(t *testing.T) {
	runner := newRunner(nil, "")
	// PreToolUse: one runnable command + one dead http handler → runnable count 1.
	runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{Matcher: "*", Type: "command", Command: "echo a"})
	runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{Matcher: "*", Type: "http"})
	// PostToolUse: only a command hook with an invalid matcher → runnable count 0.
	runner.Add(plugin.HookPostToolUse, plugin.RegisteredHook{Matcher: "(", Type: "command", Command: "echo b"})
	// SessionStart: one runnable prompt hook.
	runner.Add(plugin.HookSessionStart, plugin.RegisteredHook{Matcher: "Write", Type: "prompt", Prompt: "check"})

	sup := runner.SupportedSummary()

	if sup[plugin.HookPreToolUse] != 1 {
		t.Errorf("PreToolUse runnable count = %d, want 1 (http handler excluded)", sup[plugin.HookPreToolUse])
	}
	if _, ok := sup[plugin.HookPostToolUse]; ok {
		t.Errorf("PostToolUse has only an invalid-matcher hook; it must be omitted, got %d", sup[plugin.HookPostToolUse])
	}
	if sup[plugin.HookSessionStart] != 1 {
		t.Errorf("SessionStart runnable count = %d, want 1", sup[plugin.HookSessionStart])
	}
}

// --- Phase 1: Characterization tests (lock current behavior) ---

func TestRunPreToolUse_DenyReasonFromPermissionDecisionReason(t *testing.T) {
	runner := newRunner(nil, "")
	runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{
		Matcher: "*", Type: "command", Timeout: 5,
		Command: `echo '{"hookSpecificOutput":{"permissionDecision":"deny","permissionDecisionReason":"nope"}}'`,
	})
	r := runner.RunPreToolUse(context.Background(), Input{CWD: "/tmp", HookEventName: "PreToolUse", ToolName: "Bash"})
	if !r.Denied {
		t.Fatal("expected deny")
	}
	if r.DenyMessage != "nope" {
		t.Fatalf("DenyMessage = %q, want nope", r.DenyMessage)
	}
}

func TestRunPreToolUse_DeprecatedBlockDenies(t *testing.T) {
	runner := newRunner(nil, "")
	runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{
		Matcher: "*", Type: "command", Timeout: 5,
		Command: `echo '{"decision":"block","reason":"legacy"}'`,
	})
	r := runner.RunPreToolUse(context.Background(), Input{CWD: "/tmp", HookEventName: "PreToolUse", ToolName: "Bash"})
	if !r.Denied {
		t.Fatal("deprecated top-level block must deny PreToolUse")
	}
	if r.DenyMessage != "legacy" {
		t.Fatalf("DenyMessage = %q, want legacy", r.DenyMessage)
	}
}

func TestRunPreToolUse_AskProceeds(t *testing.T) {
	runner := newRunner(nil, "")
	runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{
		Matcher: "*", Type: "command", Timeout: 5,
		Command: `echo '{"hookSpecificOutput":{"permissionDecision":"ask"}}'`,
	})
	r := runner.RunPreToolUse(context.Background(), Input{CWD: "/tmp", HookEventName: "PreToolUse", ToolName: "Bash"})
	if r.Denied {
		t.Fatal("ask must not deny (evener has no permission prompt)")
	}
	// The unsupported decision must surface a user-visible diagnostic.
	if len(r.UserMessages) != 1 || !strings.Contains(r.UserMessages[0], "ask") {
		t.Fatalf("ask must add a UserMessages diagnostic naming the decision; got %v", r.UserMessages)
	}
}

func TestRunPreToolUse_AllowDoesNotOverrideDeny(t *testing.T) {
	runner := newRunner(nil, "")
	runner.Add(plugin.HookPreToolUse,
		plugin.RegisteredHook{Matcher: "*", Type: "command", Timeout: 5,
			Command: `echo '{"hookSpecificOutput":{"permissionDecision":"allow"}}'`},
		plugin.RegisteredHook{Matcher: "*", Type: "command", Timeout: 5,
			Command: `echo '{"hookSpecificOutput":{"permissionDecision":"deny","permissionDecisionReason":"no"}}'`},
	)
	r := runner.RunPreToolUse(context.Background(), Input{CWD: "/tmp", HookEventName: "PreToolUse", ToolName: "Bash"})
	if !r.Denied {
		t.Fatal("a deny from any hook must win over a co-occurring allow")
	}
}

func TestRunPreToolUse_NonDenyErrorStderrToModel(t *testing.T) {
	runner := newRunner(nil, "")
	runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{
		Matcher: "*", Type: "command", Timeout: 5,
		Command: `echo "infra" >&2; exit 1`,
	})
	r := runner.RunPreToolUse(context.Background(), Input{CWD: "/tmp", HookEventName: "PreToolUse", ToolName: "Bash"})
	if r.Denied {
		t.Fatal("exit 1 is a non-blocking error, not a deny")
	}
	if len(r.ModelContext) == 0 || !strings.Contains(r.ModelContext[0], "infra") {
		t.Fatalf("non-deny PreToolUse error stderr must reach the model: ModelContext = %v", r.ModelContext)
	}
}

func TestRunPreToolUse_DenyStillRoutesAdditionalContext(t *testing.T) {
	runner := newRunner(nil, "")
	runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{
		Matcher: "*", Type: "command", Timeout: 5,
		Command: `echo '{"hookSpecificOutput":{"permissionDecision":"deny","permissionDecisionReason":"no","additionalContext":"ctx-for-model"}}'`,
	})
	r := runner.RunPreToolUse(context.Background(), Input{CWD: "/tmp", HookEventName: "PreToolUse", ToolName: "Bash"})
	if !r.Denied || r.DenyMessage != "no" {
		t.Fatalf("expected deny with reason; Denied=%v DenyMessage=%q", r.Denied, r.DenyMessage)
	}
	if len(r.ModelContext) != 1 || r.ModelContext[0] != "ctx-for-model" {
		t.Fatalf("denied call must still deliver additionalContext to the model; ModelContext = %v", r.ModelContext)
	}
	if len(r.UserMessages) != 0 {
		t.Fatalf("deny reason must not leak to UserMessages; got %v", r.UserMessages)
	}
}

func TestRunPreToolUse_DenySystemMessageToUser(t *testing.T) {
	runner := newRunner(nil, "")
	runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{
		Matcher: "*", Type: "command", Timeout: 5,
		Command: `echo '{"systemMessage":"contact security","hookSpecificOutput":{"permissionDecision":"deny","permissionDecisionReason":"blocked"}}'`,
	})
	r := runner.RunPreToolUse(context.Background(), Input{CWD: "/tmp", HookEventName: "PreToolUse", ToolName: "Bash"})
	if !r.Denied || r.DenyMessage != "blocked" {
		t.Fatalf("expected deny with reason 'blocked'; Denied=%v DenyMessage=%q", r.Denied, r.DenyMessage)
	}
	// A top-level systemMessage is user-visible guidance distinct from the deny
	// reason; a deny must not suppress it.
	if len(r.UserMessages) != 1 || r.UserMessages[0] != "contact security" {
		t.Fatalf("deny must still surface the systemMessage to the user; UserMessages = %v", r.UserMessages)
	}
}

func TestRunPreToolUse_DeferProceeds(t *testing.T) {
	runner := newRunner(nil, "")
	runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{
		Matcher: "*", Type: "command", Timeout: 5,
		Command: `echo '{"hookSpecificOutput":{"permissionDecision":"defer"}}'`,
	})
	r := runner.RunPreToolUse(context.Background(), Input{CWD: "/tmp", HookEventName: "PreToolUse", ToolName: "Bash"})
	if r.Denied {
		t.Fatal("defer must not deny")
	}
	if len(r.UserMessages) != 1 || !strings.Contains(r.UserMessages[0], "defer") {
		t.Fatalf("defer must add a UserMessages diagnostic naming the decision; got %v", r.UserMessages)
	}
}

func TestRouting_JSONSystemMessageOnContextEventToUser(t *testing.T) {
	runner := newRunner(nil, "")
	runner.Add(plugin.HookSessionStart, plugin.RegisteredHook{
		Matcher: "*", Type: "command", Timeout: 5,
		Command: `echo '{"systemMessage":"user-msg"}'`,
	})
	r := runner.RunSessionStartFor(context.Background(), Input{CWD: "/tmp", HookEventName: "SessionStart"}, plugin.SessionStartKindStartup)
	// On a context event, plain stdout reaches the model, but the JSON systemMessage
	// field is still user-visible only.
	if len(r.UserMessages) != 1 || r.UserMessages[0] != "user-msg" {
		t.Fatalf("JSON systemMessage on a context event must go to the user; UserMessages = %v", r.UserMessages)
	}
	if len(r.ModelContext) != 0 {
		t.Fatalf("JSON systemMessage must not reach the model; ModelContext = %v", r.ModelContext)
	}
}

func TestRunNotification_Routing(t *testing.T) {
	runner := newRunner(nil, "")
	runner.Add(plugin.HookNotification, plugin.RegisteredHook{
		Matcher: "*", Type: "command", Timeout: 5,
		Command: `echo '{"hookSpecificOutput":{"additionalContext":"to-model"}}'`,
	})
	r := runner.RunNotification(context.Background(), Input{CWD: "/tmp", HookEventName: "Notification"})
	if len(r.ModelContext) != 1 || r.ModelContext[0] != "to-model" {
		t.Fatalf("Notification additionalContext must reach the model; ModelContext = %v", r.ModelContext)
	}
}

func TestRunNotification_PlainStdoutToUser(t *testing.T) {
	runner := newRunner(nil, "")
	runner.Add(plugin.HookNotification, plugin.RegisteredHook{
		Matcher: "*", Type: "command", Timeout: 5, Command: `echo notice`,
	})
	r := runner.RunNotification(context.Background(), Input{CWD: "/tmp", HookEventName: "Notification"})
	if len(r.UserMessages) != 1 || r.UserMessages[0] != "notice" {
		t.Fatalf("Notification plain stdout must go to the user; UserMessages = %v", r.UserMessages)
	}
	if len(r.ModelContext) != 0 {
		t.Fatalf("Notification plain stdout must not reach the model; ModelContext = %v", r.ModelContext)
	}
}

func TestRunPreCompact_Routing(t *testing.T) {
	runner := newRunner(nil, "")
	runner.Add(plugin.HookPreCompact, plugin.RegisteredHook{
		Matcher: "*", Type: "command", Timeout: 5,
		Command: `echo '{"hookSpecificOutput":{"additionalContext":"to-model"}}'`,
	})
	r := runner.RunPreCompactFor(context.Background(), Input{CWD: "/tmp", HookEventName: "PreCompact"}, "auto")
	if len(r.ModelContext) != 1 || r.ModelContext[0] != "to-model" {
		t.Fatalf("PreCompact additionalContext must reach the model; ModelContext = %v", r.ModelContext)
	}
}

func TestRunPreCompact_PlainStdoutToUser(t *testing.T) {
	runner := newRunner(nil, "")
	runner.Add(plugin.HookPreCompact, plugin.RegisteredHook{
		Matcher: "*", Type: "command", Timeout: 5, Command: `echo compacting`,
	})
	r := runner.RunPreCompactFor(context.Background(), Input{CWD: "/tmp", HookEventName: "PreCompact"}, "auto")
	if len(r.UserMessages) != 1 || r.UserMessages[0] != "compacting" {
		t.Fatalf("PreCompact plain stdout must go to the user; UserMessages = %v", r.UserMessages)
	}
}

// TestMatchHooks_ExactModeNoSubstring verifies that a plain word matcher like
// "Bash" uses exact-match semantics and does NOT substring-match "BashOutput".
// This is the headline fix from Task 3 (claude-compatible-subset).
func TestMatchHooks_ExactModeNoSubstring(t *testing.T) {
	r := newRunner(nil, "")
	r.Add(plugin.HookPreToolUse, plugin.RegisteredHook{Matcher: "Bash", Type: "command", Command: "echo x"})
	// Exact mode: "Bash" must not match "BashOutput".
	if got := r.MatchHooks(plugin.HookPreToolUse, "BashOutput"); len(got) != 0 {
		t.Fatalf("exact mode: Bash must not match BashOutput; got %d matches", len(got))
	}
	// Sanity: "Bash" does match "Bash".
	if got := r.MatchHooks(plugin.HookPreToolUse, "Bash"); len(got) != 1 {
		t.Fatalf("exact mode: Bash must match Bash; got %d matches", len(got))
	}
}

// TestMatchHooks_NegativeMatcherCoverage covers the 07-spec acceptance cases:
// pipe-list non-tool, MCP regex-vs-exact, and invalid-regex skip (no panic).
func TestMatchHooks_NegativeMatcherCoverage(t *testing.T) {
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
	// In exec form, $HOME must NOT be expanded by a shell.
	hook := plugin.RegisteredHook{Type: "command", Command: "printf", Args: []string{"%s", "$HOME"}, Timeout: 5, PluginDir: "/tmp"}
	res, _ := executeCommandHook(context.Background(), hook, Input{CWD: "/tmp", HookEventName: "X"}, newSystemCommandHookRuntime())
	if res.Stdout != "$HOME" {
		t.Fatalf("exec-form expanded shell var: %q", res.Stdout)
	}
}

func TestExecuteCommandHook_UnknownShellRejected(t *testing.T) {
	hook := plugin.RegisteredHook{Type: "command", Command: "echo x", Shell: "fish", Timeout: 5, PluginDir: "/tmp"}
	_, err := executeCommandHook(context.Background(), hook, Input{CWD: "/tmp", HookEventName: "X"}, newSystemCommandHookRuntime())
	if err == nil {
		t.Fatal("unknown shell should error")
	}
}

// TestHookInput_OfficialFields verifies that the new official Claude-compatible input
// fields serialize with the correct JSON tags and that legacy aliases are preserved.
func TestHookInput_OfficialFields(t *testing.T) {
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

func TestRouting_AdditionalContextToModel_SystemMessageToUser(t *testing.T) {
	runner := newRunner(nil, "")
	runner.Add(plugin.HookPostToolUse, plugin.RegisteredHook{
		Matcher: "*", Type: "command", Timeout: 5,
		Command: `echo '{"systemMessage":"to-user","hookSpecificOutput":{"additionalContext":"to-model"}}'`,
	})
	r := runner.RunPostToolUse(context.Background(), Input{CWD: "/tmp", HookEventName: "PostToolUse", ToolName: "Bash"})
	if len(r.ModelContext) != 1 || r.ModelContext[0] != "to-model" {
		t.Fatalf("ModelContext = %v, want [to-model]", r.ModelContext)
	}
	if len(r.UserMessages) != 1 || r.UserMessages[0] != "to-user" {
		t.Fatalf("UserMessages = %v, want [to-user]", r.UserMessages)
	}
}

func TestRouting_PostToolUseExit2StderrToModel(t *testing.T) {
	runner := newRunner(nil, "")
	runner.Add(plugin.HookPostToolUse, plugin.RegisteredHook{
		Matcher: "*", Type: "command", Timeout: 5,
		Command: `echo "boom" >&2; exit 2`,
	})
	r := runner.RunPostToolUse(context.Background(), Input{CWD: "/tmp", HookEventName: "PostToolUse", ToolName: "Bash"})
	if len(r.ModelContext) == 0 || !strings.Contains(r.ModelContext[0], "boom") {
		t.Fatalf("PostToolUse exit-2 stderr must reach the model: ModelContext = %v", r.ModelContext)
	}
	if len(r.UserMessages) != 0 {
		t.Fatalf("PostToolUse exit-2 stderr must not go to the user: UserMessages = %v", r.UserMessages)
	}
}

func TestRouting_StopExit2StderrToModel(t *testing.T) {
	runner := newRunner(nil, "")
	runner.Add(plugin.HookStop, plugin.RegisteredHook{
		Matcher: "*", Type: "command", Timeout: 5,
		Command: `echo "stay" >&2; exit 2`,
	})
	r := runner.RunStop(context.Background(), Input{CWD: "/tmp", HookEventName: "Stop"})
	if !r.Blocked {
		t.Fatal("Stop exit 2 must block")
	}
	if len(r.ModelContext) == 0 || !strings.Contains(r.ModelContext[0], "stay") {
		t.Fatalf("Stop exit-2 stderr must reach the model: ModelContext = %v", r.ModelContext)
	}
}

func TestRouting_ContextEventPlainStdoutToModel(t *testing.T) {
	runner := newRunner(nil, "")
	runner.Add(plugin.HookSessionStart, plugin.RegisteredHook{
		Matcher: "*", Type: "command", Timeout: 5, Command: `echo bootstrap`,
	})
	r := runner.RunSessionStartFor(context.Background(), Input{CWD: "/tmp", HookEventName: "SessionStart"}, plugin.SessionStartKindStartup)
	if len(r.ModelContext) != 1 || r.ModelContext[0] != "bootstrap" {
		t.Fatalf("SessionStart plain stdout must reach the model: ModelContext = %v", r.ModelContext)
	}
}

func TestRouting_NonContextPlainStdoutToUser(t *testing.T) {
	runner := newRunner(nil, "")
	runner.Add(plugin.HookPostToolUse, plugin.RegisteredHook{
		Matcher: "*", Type: "command", Timeout: 5, Command: `echo logged`,
	})
	r := runner.RunPostToolUse(context.Background(), Input{CWD: "/tmp", HookEventName: "PostToolUse", ToolName: "Bash"})
	if len(r.UserMessages) != 1 || r.UserMessages[0] != "logged" {
		t.Fatalf("PostToolUse plain stdout must go to the user: UserMessages = %v", r.UserMessages)
	}
	if len(r.ModelContext) != 0 {
		t.Fatalf("PostToolUse plain stdout must not reach the model: ModelContext = %v", r.ModelContext)
	}
}

// TestHookInput_CurrentWireShape_Characterization locks the JSON field names present
// today. Later tasks may ADD fields but must never remove or rename these.
func TestHookInput_CurrentWireShape_Characterization(t *testing.T) {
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

// TestSessionStartFailureIsOneSummarizedWarning pins the rendering of a FAILED
// SessionStart hook. A SessionStart hook's output is the session's FIRST steering
// input, so a hook that dies — the exit-126 sandbox denial that motivated this,
// or any other failure — must never dump raw shell stderr into the model's
// context. It surfaces as exactly ONE user-facing warning line naming the hook
// and its exit code.
func TestSessionStartFailureIsOneSummarizedWarning(t *testing.T) {
	runner := newRunner(nil, "")
	runner.Add(plugin.HookSessionStart, plugin.RegisteredHook{
		Matcher: "*", Type: "command", Timeout: 5, PluginName: "superpowers",
		Command: `printf 'line one\nline two\n' >&2; exit 126`,
	})
	r := runner.RunSessionStartFor(context.Background(), Input{CWD: "/tmp", HookEventName: "SessionStart"}, plugin.SessionStartKindStartup)

	if len(r.ModelContext) != 0 {
		t.Fatalf("a failed SessionStart hook must not steer the model at all; ModelContext = %q", r.ModelContext)
	}
	if len(r.UserMessages) != 1 {
		t.Fatalf("a failed SessionStart hook must surface exactly one warning; UserMessages = %q", r.UserMessages)
	}
	line := r.UserMessages[0]
	if strings.Contains(line, "\n") {
		t.Errorf("the warning must be ONE line, got:\n%s", line)
	}
	if !strings.HasPrefix(line, "SessionStart hook superpowers failed (exit 126)") {
		t.Errorf("the warning must name the event, the hook, and the exit code; got %q", line)
	}
	if strings.Contains(line, "line two") {
		t.Errorf("the warning must not carry the hook's whole stderr; got %q", line)
	}
}

// TestSessionStartFailureNamesAnUnattributedHook: a hook with no plugin name
// still gets a legible one-line warning rather than a bare exit code.
func TestSessionStartFailureNamesAnUnattributedHook(t *testing.T) {
	runner := newRunner(nil, "")
	runner.Add(plugin.HookSessionStart, plugin.RegisteredHook{
		Matcher: "*", Type: "command", Timeout: 5,
		Command: `exit 3`,
	})
	r := runner.RunSessionStartFor(context.Background(), Input{CWD: "/tmp", HookEventName: "SessionStart"}, plugin.SessionStartKindStartup)
	if len(r.UserMessages) != 1 || r.UserMessages[0] != "SessionStart hook failed (exit 3)" {
		t.Fatalf("UserMessages = %q, want one %q", r.UserMessages, "SessionStart hook failed (exit 3)")
	}
	if len(r.ModelContext) != 0 {
		t.Fatalf("ModelContext = %q, want none", r.ModelContext)
	}
}

// TestToolEventFailureStillFeedsTheModel guards the blast radius: the summarized
// SessionStart line is a SessionStart-only change. The Claude-compatible contract
// that a tool event's exit-2 stderr reaches the model (so the model can correct
// itself) is untouched.
func TestToolEventFailureStillFeedsTheModel(t *testing.T) {
	runner := newRunner(nil, "")
	runner.Add(plugin.HookPostToolUse, plugin.RegisteredHook{
		Matcher: "*", Type: "command", Timeout: 5, PluginName: "superpowers",
		Command: `echo 'raw stderr for the model' >&2; exit 2`,
	})
	r := runner.RunPostToolUse(context.Background(), Input{CWD: "/tmp", HookEventName: "PostToolUse", ToolName: "shell"})
	if len(r.ModelContext) != 1 || !strings.Contains(r.ModelContext[0], "raw stderr for the model") {
		t.Fatalf("PostToolUse exit-2 stderr must still reach the model; ModelContext = %q", r.ModelContext)
	}
}

// --- Claude hook lifecycle compat: shared input layer ---

func TestInput_EffortSerializesAsLevelObject(t *testing.T) {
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

func TestRunNotification_ContinueFalseIsDiscarded(t *testing.T) {
	r := newRunner(nil, "")
	r.Add(plugin.HookNotification, plugin.RegisteredHook{Type: "command", Timeout: 5,
		Command: `echo '{"continue":false,"stopReason":"no more"}'`})
	out := r.RunNotification(context.Background(), Input{HookEventName: "Notification"})
	if out.Stopped {
		t.Fatalf("Notification must discard continue:false")
	}
}

func TestRunPostToolUse_ContinueFalseStops(t *testing.T) {
	r := newRunner(nil, "")
	r.Add(plugin.HookPostToolUse, plugin.RegisteredHook{Type: "command", Timeout: 5,
		Command: `echo '{"continue":false,"stopReason":"stop here"}'`})
	out := r.RunPostToolUse(context.Background(), Input{HookEventName: "PostToolUse"})
	if !out.Stopped {
		t.Fatalf("PostToolUse must honor continue:false")
	}
	if out.StopReason == "" {
		t.Fatalf("StopReason must be carried")
	}
}

// TestRunPreToolUse_ContinueFalseStops covers the PreToolUse aggregation site:
// a stop is recorded there independently of the event's own deny decision.
func TestRunPreToolUse_ContinueFalseStops(t *testing.T) {
	r := newRunner(nil, "")
	r.Add(plugin.HookPreToolUse, plugin.RegisteredHook{Type: "command", Timeout: 5,
		Command: `echo '{"continue":false,"stopReason":"stop"}'`})
	out := r.RunPreToolUse(context.Background(), Input{HookEventName: "PreToolUse", ToolName: "Bash"})
	if !out.Stopped {
		t.Fatalf("PreToolUse must honor continue:false")
	}
	if out.StopReason != "stop" {
		t.Fatalf("StopReason = %q, want %q", out.StopReason, "stop")
	}
}

// TestRunStop_ContinueFalseStops covers the Stop aggregation site.
func TestRunStop_ContinueFalseStops(t *testing.T) {
	r := newRunner(nil, "")
	r.Add(plugin.HookStop, plugin.RegisteredHook{Type: "command", Timeout: 5,
		Command: `echo '{"continue":false,"stopReason":"stop"}'`})
	out := r.RunStop(context.Background(), Input{HookEventName: "Stop"})
	if !out.Stopped {
		t.Fatalf("Stop must honor continue:false")
	}
	if out.StopReason != "stop" {
		t.Fatalf("StopReason = %q, want %q", out.StopReason, "stop")
	}
}

// TestRunStopFailureFor_MatchesErrorName proves the event's matcher target is
// the error name: a hook matched on "rate_limit" fires for a rate limit and not
// for another name.
func TestRunStopFailureFor_MatchesErrorName(t *testing.T) {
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

// TestRunStopFailureFor_DiscardsOutputAndNeverStops proves the event is
// fire-and-discard: a hook's continue:false, systemMessage, additionalContext,
// and exit 2 all leave the run result free of stops, model context, and user
// messages. Only terminalSequence is carried, parsed for a delivery site it
// does not yet have.
func TestRunStopFailureFor_DiscardsOutputAndNeverStops(t *testing.T) {
	r := newRunner(nil, "")
	r.Add(plugin.HookStopFailure, plugin.RegisteredHook{
		Matcher: "*", Type: "command", Timeout: 5,
		Command: `printf '%s' '{"continue":false,"stopReason":"stop","systemMessage":"user","hookSpecificOutput":{"additionalContext":"model"},"terminalSequence":"done"}'`,
	})
	r.Add(plugin.HookStopFailure, plugin.RegisteredHook{
		Matcher: "*", Type: "command", Timeout: 5,
		Command: `echo "failure-hook-stderr" >&2; exit 2`,
	})

	got := r.RunStopFailureFor(context.Background(), Input{HookEventName: "StopFailure"}, "rate_limit")
	if got.Stopped || got.StopReason != "" {
		t.Fatalf("Stopped = %v (%q), want no stop: continue:false and exit 2 are discarded", got.Stopped, got.StopReason)
	}
	if len(got.ModelContext) != 0 || len(got.UserMessages) != 0 {
		t.Fatalf("ModelContext = %q, UserMessages = %q, want all output discarded", got.ModelContext, got.UserMessages)
	}
	if len(got.TerminalSequences) != 1 || got.TerminalSequences[0] != "done" {
		t.Fatalf("TerminalSequences = %q, want the parsed terminal sequence", got.TerminalSequences)
	}
}

func zeroRunResult(r RunResult) bool {
	return !r.Stopped && r.StopReason == "" && len(r.TerminalSequences) == 0 &&
		len(r.ModelContext) == 0 && len(r.UserMessages) == 0
}

// TestRunPostToolUseFailure_DispatchesAndRoutes proves the failure event has a
// runner that dispatches its own hooks (never PostToolUse's), matches the
// Bash-style name, and routes additionalContext to the model and a JSON
// systemMessage to the user — the same routing PostToolUse uses.
func TestRunPostToolUseFailure_DispatchesAndRoutes(t *testing.T) {
	r := newRunner(nil, "")
	r.Add(plugin.HookPostToolUseFailure, plugin.RegisteredHook{
		Matcher: "Bash", Type: "command", Timeout: 5,
		Command: `echo '{"systemMessage":"failure-to-user","hookSpecificOutput":{"hookEventName":"PostToolUseFailure","additionalContext":"failure-to-model"}}'`,
	})
	// A PostToolUse hook in the same runner must not fire for the failure event.
	r.Add(plugin.HookPostToolUse, plugin.RegisteredHook{
		Matcher: "*", Type: "command", Timeout: 5, Command: `echo '{"systemMessage":"success-hook-fired"}'`,
	})

	out := r.RunPostToolUseFailure(context.Background(), Input{CWD: "/tmp", HookEventName: "PostToolUseFailure", ToolName: "Bash"})
	if len(out.ModelContext) != 1 || out.ModelContext[0] != "failure-to-model" {
		t.Fatalf("ModelContext = %v, want [failure-to-model]", out.ModelContext)
	}
	if len(out.UserMessages) != 1 || out.UserMessages[0] != "failure-to-user" {
		t.Fatalf("UserMessages = %v, want [failure-to-user]", out.UserMessages)
	}
	for _, msg := range append(out.ModelContext, out.UserMessages...) {
		if strings.Contains(msg, "success-hook-fired") {
			t.Fatalf("RunPostToolUseFailure dispatched a PostToolUse hook: %v", msg)
		}
	}
}

// TestRunPostToolUseFailure_HonorsContinueFalse keeps the failure event in the
// honored-continue set, matching Claude's table.
func TestRunPostToolUseFailure_HonorsContinueFalse(t *testing.T) {
	r := newRunner(nil, "")
	r.Add(plugin.HookPostToolUseFailure, plugin.RegisteredHook{Type: "command", Timeout: 5,
		Command: `echo '{"continue":false,"stopReason":"stop after failure"}'`})
	out := r.RunPostToolUseFailure(context.Background(), Input{HookEventName: "PostToolUseFailure", ToolName: "Bash"})
	if !out.Stopped {
		t.Fatal("PostToolUseFailure must honor continue:false")
	}
	if out.StopReason != "stop after failure" {
		t.Fatalf("StopReason = %q, want %q", out.StopReason, "stop after failure")
	}
}

// TestRunSubagentStop_ContinueFalseStops covers the SubagentStop aggregation
// site, which shares runStopEvent but has its own event key and block row.
func TestRunSubagentStop_ContinueFalseStops(t *testing.T) {
	r := newRunner(nil, "")
	r.Add(plugin.HookSubagentStop, plugin.RegisteredHook{Type: "command", Timeout: 5,
		Command: `echo '{"continue":false,"stopReason":"stop"}'`})
	out := r.RunSubagentStopFor(context.Background(), Input{HookEventName: "SubagentStop"}, "subagent")
	if !out.Stopped {
		t.Fatalf("SubagentStop must honor continue:false")
	}
	if out.StopReason != "stop" {
		t.Fatalf("StopReason = %q, want %q", out.StopReason, "stop")
	}
}

// TestRunSubagentStopFor_MatchesAgentType proves SubagentStop's matcher target is
// the child's agent type, the same value SubagentStart matches on: a hook for one
// type fires and a hook for another does not.
func TestRunSubagentStopFor_MatchesAgentType(t *testing.T) {
	r := newRunner(nil, "")
	hit := filepath.Join(t.TempDir(), "agent-type-hit")
	miss := filepath.Join(t.TempDir(), "agent-type-miss")
	r.Add(plugin.HookSubagentStop, plugin.RegisteredHook{
		Matcher: "toolsmith:toolsmith", Type: "command", Timeout: 5,
		Command: "touch " + shellquote.Literal(hit),
	})
	r.Add(plugin.HookSubagentStop, plugin.RegisteredHook{
		Matcher: "subagent", Type: "command", Timeout: 5,
		Command: "touch " + shellquote.Literal(miss),
	})
	out := r.RunSubagentStopFor(context.Background(), Input{HookEventName: "SubagentStop"}, "toolsmith:toolsmith")
	if out.Blocked || out.Stopped {
		t.Fatalf("a plain touch hook must not block or stop: %+v", out)
	}
	if _, err := os.Stat(hit); err != nil {
		t.Fatalf("the toolsmith:toolsmith hook did not fire: %v", err)
	}
	if _, err := os.Stat(miss); !os.IsNotExist(err) {
		t.Fatalf("a subagent-matched hook fired for a plugin agent; stat err = %v", err)
	}
}

// TestRunSessionEndFor_MatchesReason proves SessionEnd's matcher target is the
// Claude session end reason: a clear close fires only the clear hook, a plain
// close only the other hook.
func TestRunSessionEndFor_MatchesReason(t *testing.T) {
	dir := t.TempDir()
	clearMarker := filepath.Join(dir, "clear")
	otherMarker := filepath.Join(dir, "other")
	r := newRunner(nil, "")
	r.Add(plugin.HookSessionEnd, plugin.RegisteredHook{
		Matcher: "clear", Type: "command", Timeout: 5,
		Command: "touch " + shellquote.Literal(clearMarker),
	})
	r.Add(plugin.HookSessionEnd, plugin.RegisteredHook{
		Matcher: "other", Type: "command", Timeout: 5,
		Command: "touch " + shellquote.Literal(otherMarker),
	})

	r.RunSessionEndFor(context.Background(), Input{HookEventName: "SessionEnd", Reason: "clear"}, "clear")
	if _, err := os.Stat(clearMarker); err != nil {
		t.Fatalf("the clear-matched hook did not fire for reason clear: %v", err)
	}
	if _, err := os.Stat(otherMarker); !os.IsNotExist(err) {
		t.Fatalf("the other-matched hook fired for reason clear; stat err = %v", err)
	}
}

// TestRunSessionEndFor_MatchesPromptInputExit proves the shutdown close's reason
// is a matcher target too, and that the never-sent words stay separate from it.
func TestRunSessionEndFor_MatchesPromptInputExit(t *testing.T) {
	dir := t.TempDir()
	promptExit := filepath.Join(dir, "prompt-input-exit")
	resume := filepath.Join(dir, "resume")
	logout := filepath.Join(dir, "logout")
	r := newRunner(nil, "")
	r.Add(plugin.HookSessionEnd, plugin.RegisteredHook{
		Matcher: "prompt_input_exit", Type: "command", Timeout: 5,
		Command: "touch " + shellquote.Literal(promptExit),
	})
	r.Add(plugin.HookSessionEnd, plugin.RegisteredHook{
		Matcher: "resume", Type: "command", Timeout: 5,
		Command: "touch " + shellquote.Literal(resume),
	})
	r.Add(plugin.HookSessionEnd, plugin.RegisteredHook{
		Matcher: "logout", Type: "command", Timeout: 5,
		Command: "touch " + shellquote.Literal(logout),
	})

	r.RunSessionEndFor(context.Background(), Input{HookEventName: "SessionEnd", Reason: "prompt_input_exit"}, "prompt_input_exit")
	if _, err := os.Stat(promptExit); err != nil {
		t.Fatalf("the prompt_input_exit-matched hook did not fire: %v", err)
	}
	for name, path := range map[string]string{"resume": resume, "logout": logout} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("a %s-matched hook fired for prompt_input_exit; stat err = %v", name, err)
		}
	}
}

// TestRunStop_IgnoresConfiguredMatcher proves Claude's "no matcher" for Stop: a
// hook configured with an exact tool matcher still fires, because there is no
// tool to match against at a turn boundary. Consulting the matcher would skip
// every such hook silently, which is what the old target did.
func TestRunStop_IgnoresConfiguredMatcher(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "stop-ran")
	r := newRunner(nil, "")
	r.Add(plugin.HookStop, plugin.RegisteredHook{
		Matcher: "Bash", Type: "command", Timeout: 5,
		Command: "touch " + shellquote.Literal(marker),
	})
	out := r.RunStop(context.Background(), Input{HookEventName: "Stop"})
	if out.Blocked || out.Stopped {
		t.Fatalf("a plain touch hook must not block or stop: %+v", out)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("a Bash-matched Stop hook did not fire at a turn boundary: %v", err)
	}
}

// TestRunNotification_MatchesNotificationType proves Notification's matcher
// target is the input's notification_type: a hook for the emitted type fires and
// one for a Claude type evener never emits does not.
func TestRunNotification_MatchesNotificationType(t *testing.T) {
	dir := t.TempDir()
	warningMarker := filepath.Join(dir, "warning")
	idleMarker := filepath.Join(dir, "idle")
	r := newRunner(nil, "")
	r.Add(plugin.HookNotification, plugin.RegisteredHook{
		Matcher: "warning", Type: "command", Timeout: 5,
		Command: "touch " + shellquote.Literal(warningMarker),
	})
	r.Add(plugin.HookNotification, plugin.RegisteredHook{
		Matcher: "idle_prompt", Type: "command", Timeout: 5,
		Command: "touch " + shellquote.Literal(idleMarker),
	})

	r.RunNotification(context.Background(), Input{HookEventName: "Notification", NotificationType: "warning"})
	if _, err := os.Stat(warningMarker); err != nil {
		t.Fatalf("the warning-matched hook did not fire: %v", err)
	}
	if _, err := os.Stat(idleMarker); !os.IsNotExist(err) {
		t.Fatalf("an idle_prompt-matched hook fired for a warning; stat err = %v", err)
	}
}

// TestRunPostToolBatch_IgnoresConfiguredMatcher proves Claude's "There is no
// matcher for this event": a configured matcher naming one tool must not skip
// a PostToolBatch hook, because the event describes a whole batch.
func TestRunPostToolBatch_IgnoresConfiguredMatcher(t *testing.T) {
	r := newRunner(nil, "")
	r.Add(plugin.HookPostToolBatch, plugin.RegisteredHook{Matcher: "Bash", Type: "command", Timeout: 5,
		Command: `echo '{"hookSpecificOutput":{"hookEventName":"PostToolBatch","additionalContext":"batch-note"}}'`})
	got := r.RunPostToolBatch(context.Background(), Input{HookEventName: "PostToolBatch"})
	if len(got.ModelContext) != 1 {
		t.Fatalf("a matcher must not skip PostToolBatch; ModelContext = %v", got.ModelContext)
	}
}

// TestRunPostToolBatch_ToolCallsMarshal pins the event's input: the batch's
// tool_calls array carries each call's Claude tool name, id, and the
// model-facing tool_response, and an exit-2 hook blocks the round.
func TestRunPostToolBatch_ToolCallsMarshal(t *testing.T) {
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

// TestRunPostToolBatch_Exit2Blocks keeps the runner's exit-2 contract pinned at
// the runner rather than only through the exitBehavior table.
func TestRunPostToolBatch_Exit2Blocks(t *testing.T) {
	r := newRunner(nil, "")
	r.Add(plugin.HookPostToolBatch, plugin.RegisteredHook{Type: "command", Timeout: 5,
		Command: `echo "stop the loop" >&2; exit 2`})
	got := r.RunPostToolBatch(context.Background(), Input{HookEventName: "PostToolBatch"})
	if !got.Stopped {
		t.Fatalf("exit 2 must stop the loop, got %+v", got)
	}
}

// TestRunPostToolBatch_DecisionBlockStops covers the JSON block form, whose
// reason is the top-level reason field rather than exit-2 stderr.
func TestRunPostToolBatch_DecisionBlockStops(t *testing.T) {
	r := newRunner(nil, "")
	r.Add(plugin.HookPostToolBatch, plugin.RegisteredHook{Type: "command", Timeout: 5,
		Command: `echo '{"decision":"block","reason":"batch says stop"}'`})
	got := r.RunPostToolBatch(context.Background(), Input{HookEventName: "PostToolBatch"})
	if !got.Stopped || got.StopReason != "batch says stop" {
		t.Fatalf("decision:block = %+v, want Stopped with the reason", got)
	}
}

// TestRunPostToolBatch_ContinueFalseCarriesReason covers continue:false with a
// top-level reason but no stopReason: spec §4.4 says the block message comes
// from JSON reason/stopReason, so the reason must reach StopReason rather than
// falling back to the dispatch site's generic line.
func TestRunPostToolBatch_ContinueFalseCarriesReason(t *testing.T) {
	r := newRunner(nil, "")
	r.Add(plugin.HookPostToolBatch, plugin.RegisteredHook{Type: "command", Timeout: 5,
		Command: `echo '{"continue":false,"reason":"batch says stop"}'`})
	got := r.RunPostToolBatch(context.Background(), Input{HookEventName: "PostToolBatch"})
	if !got.Stopped {
		t.Fatalf("continue:false must stop the loop, got %+v", got)
	}
	if got.StopReason != "batch says stop" {
		t.Fatalf("StopReason = %q, want the JSON reason %q", got.StopReason, "batch says stop")
	}
}

// TestRunPostToolBatch_ReasonIsOneLine bounds the reason: multi-line shell
// stderr must not dump a wall of text into the user warning and the steering
// turn it becomes downstream.
func TestRunPostToolBatch_ReasonIsOneLine(t *testing.T) {
	r := newRunner(nil, "")
	r.Add(plugin.HookPostToolBatch, plugin.RegisteredHook{Type: "command", Timeout: 5,
		Command: `printf 'first line\nsecond line\nthird line\n' >&2; exit 2`})
	got := r.RunPostToolBatch(context.Background(), Input{HookEventName: "PostToolBatch"})
	if !got.Stopped {
		t.Fatalf("exit 2 must stop the loop, got %+v", got)
	}
	if got.StopReason != "first line" {
		t.Fatalf("StopReason = %q, want just the first line %q", got.StopReason, "first line")
	}
}

// TestSupportedSummary_PostToolBatchMatcherIsRunnable proves the runnable-hook
// count does not probe a matcher that PostToolBatch never consults: a hook whose
// matcher names no tool still fires, so it must be counted.
func TestSupportedSummary_PostToolBatchMatcherIsRunnable(t *testing.T) {
	r := newRunner(nil, "")
	// "(" is the only value the old matchTarget(matcher, "") probe rejected, so
	// this is a real red-before-green: "Bash" was always runnable.
	r.Add(plugin.HookPostToolBatch, plugin.RegisteredHook{Matcher: "(", Type: "command", Command: "echo batch"})
	if got := r.SupportedSummary()[plugin.HookPostToolBatch]; got != 1 {
		t.Fatalf("SupportedSummary[PostToolBatch] = %d, want 1: the matcher is not consulted", got)
	}
}

// TestValidate_PostToolBatchMatcherIsNotDiagnosed proves the load-time warning
// agrees with dispatch: a PostToolBatch matcher that is not a valid regex never
// skips the hook, so it must not be reported as one that "will not fire".
func TestValidate_PostToolBatchMatcherIsNotDiagnosed(t *testing.T) {
	r := newRunner(nil, "")
	r.Add(plugin.HookPostToolBatch, plugin.RegisteredHook{Matcher: "(", Type: "command", Command: "echo batch", PluginName: "batch-plugin"})
	if diags := r.Validate(); len(diags) != 0 {
		t.Fatalf("Validate() = %+v, want none: no matcher can skip PostToolBatch", diags)
	}
}

// TestValidate_StopMatcherIsNotDiagnosed proves the load-time warning agrees with
// dispatch for Stop too: RunStop bypasses matching, so an uncompilable matcher
// never skips the hook and "will not fire" would be a false alarm. This is the
// exact regression the review found — Validate and hookCanRun probed a matcher
// that dispatch never consulted.
func TestValidate_StopMatcherIsNotDiagnosed(t *testing.T) {
	r := newRunner(nil, "")
	r.Add(plugin.HookStop, plugin.RegisteredHook{Matcher: "(", Type: "command", Command: "echo stop", PluginName: "stop-plugin"})
	if diags := r.Validate(); len(diags) != 0 {
		t.Fatalf("Validate() = %+v, want none: no matcher can skip Stop", diags)
	}
}

// TestValidate_MCPPrefixedMatcherIsDiagnosed proves the load-time check for a
// Claude-style mcp__<server>__<tool> matcher: dispatch presents MCP tools by
// their registered <server>__<tool> name. The registered-form matcher beside it
// is the negative control.
func TestValidate_MCPPrefixedMatcherIsDiagnosed(t *testing.T) {
	r := newRunner(nil, "")
	r.Add(plugin.HookPreToolUse,
		plugin.RegisteredHook{Matcher: "mcp__memory__search", Type: "command", Command: "echo claude-form", PluginName: "porting-plugin"},
		plugin.RegisteredHook{Matcher: "memory__.*", Type: "command", Command: "echo registered-form", PluginName: "porting-plugin"},
	)

	diags := r.Validate()
	if len(diags) != 1 {
		t.Fatalf("expected exactly 1 matcher diagnostic, got %d: %+v", len(diags), diags)
	}
	d := diags[0]
	if d.PluginName != "porting-plugin" {
		t.Errorf("PluginName = %q, want %q", d.PluginName, "porting-plugin")
	}
	if d.Event != string(plugin.HookPreToolUse) {
		t.Errorf("Event = %q, want %q", d.Event, plugin.HookPreToolUse)
	}
	if d.Matcher != "mcp__memory__search" {
		t.Errorf("Matcher = %q, want the mcp__-form matcher", d.Matcher)
	}
}

// TestSupportedSummary_StopMatcherIsRunnable proves the runnable-hook count (the
// /status number) agrees with dispatch for Stop: a "(" matcher still fires, so
// the hook is counted rather than omitted.
func TestSupportedSummary_StopMatcherIsRunnable(t *testing.T) {
	r := newRunner(nil, "")
	r.Add(plugin.HookStop, plugin.RegisteredHook{Matcher: "(", Type: "command", Command: "echo stop"})
	if got := r.SupportedSummary()[plugin.HookStop]; got != 1 {
		t.Fatalf("SupportedSummary[Stop] = %d, want 1: the matcher is not consulted", got)
	}
}

// TestSupportedSummary_UserPromptSubmitMatcherIsRunnable is the same statement
// for UserPromptSubmit, whose matcher dispatch also ignores.
func TestSupportedSummary_UserPromptSubmitMatcherIsRunnable(t *testing.T) {
	r := newRunner(nil, "")
	r.Add(plugin.HookUserPromptSubmit, plugin.RegisteredHook{Matcher: "(", Type: "command", Command: "echo prompt"})
	if got := r.SupportedSummary()[plugin.HookUserPromptSubmit]; got != 1 {
		t.Fatalf("SupportedSummary[UserPromptSubmit] = %d, want 1: the matcher is not consulted", got)
	}
}

// TestRunUserPromptSubmit_IgnoresConfiguredMatcher proves Claude's "no matcher"
// for UserPromptSubmit: a hook with an exact, non-empty matcher ("startup") still
// fires, because there is no value to match it against. Before this, the runner
// matched against an empty target, so an exact matcher never fired.
func TestRunUserPromptSubmit_IgnoresConfiguredMatcher(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "user-prompt-ran")
	r := newRunner(nil, "")
	r.Add(plugin.HookUserPromptSubmit, plugin.RegisteredHook{
		Matcher: "startup", Type: "command", Timeout: 5,
		Command: "touch " + shellquote.Literal(marker),
	})
	out := r.RunUserPromptSubmit(context.Background(), Input{HookEventName: "UserPromptSubmit", Prompt: "hello"})
	if out.Stopped {
		t.Fatalf("a plain touch hook must not stop the prompt: %+v", out)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("a startup-matched UserPromptSubmit hook did not fire: %v", err)
	}
}

// TestRunPostToolBatch_EmitsHookLifecycleEvents keeps the HOOK_START/HOOK_END
// announcements on the bypass path; runMatched owns them for every event.
func TestRunPostToolBatch_EmitsHookLifecycleEvents(t *testing.T) {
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

// TestRunPreCompactFor_MatchesTrigger proves PreCompact's matcher target is the
// fold's trigger: a "manual" hook fires for /compact and not for a pressure
// fold.
func TestRunPreCompactFor_MatchesTrigger(t *testing.T) {
	r := newRunner(nil, "")
	r.Add(plugin.HookPreCompact, plugin.RegisteredHook{Matcher: "manual", Type: "command", Timeout: 5,
		Command: `echo '{"hookSpecificOutput":{"hookEventName":"PreCompact","additionalContext":"manual-note"}}'`})
	if got := r.RunPreCompactFor(context.Background(), Input{}, "manual"); len(got.ModelContext) != 1 {
		t.Fatalf("manual must match, got %v", got.ModelContext)
	}
	if got := r.RunPreCompactFor(context.Background(), Input{}, "auto"); len(got.ModelContext) != 0 {
		t.Fatalf("auto must not match a manual hook, got %v", got.ModelContext)
	}
}

// TestRunPreCompactFor_MatchesTriggerWithoutJSONEventName proves the trigger
// alone decides the match, independent of any input field.
func TestRunPreCompactFor_MatchesTriggerWithoutJSONEventName(t *testing.T) {
	r := newRunner(nil, "")
	r.Add(plugin.HookPreCompact, plugin.RegisteredHook{Matcher: "auto|manual", Type: "command", Timeout: 5,
		Command: `echo '{"hookSpecificOutput":{"hookEventName":"PreCompact","additionalContext":"either-note"}}'`})
	if got := r.RunPreCompactFor(context.Background(), Input{}, "auto"); len(got.ModelContext) != 1 {
		t.Fatalf("auto must match an either-trigger hook, got %v", got.ModelContext)
	}
	if got := r.RunPreCompactFor(context.Background(), Input{}, "manual"); len(got.ModelContext) != 1 {
		t.Fatalf("manual must match an either-trigger hook, got %v", got.ModelContext)
	}
}

// TestRunPostCompactFor_DiscardsOutputAndContinue pins PostCompact's contract:
// it has no decision control, and systemMessage, additionalContext, and
// continue:false are all discarded.
func TestRunPostCompactFor_DiscardsOutputAndContinue(t *testing.T) {
	r := newRunner(nil, "")
	r.Add(plugin.HookPostCompact, plugin.RegisteredHook{Type: "command", Timeout: 5,
		Command: `echo '{"systemMessage":"x","continue":false,"hookSpecificOutput":{"hookEventName":"PostCompact","additionalContext":"y"}}'`})
	got := r.RunPostCompactFor(context.Background(), Input{}, "auto")
	if len(got.ModelContext) != 0 || len(got.UserMessages) != 0 || got.Stopped {
		t.Fatalf("PostCompact output must be discarded, got %+v", got)
	}
}

// TestRunPostCompactFor_MatchesTrigger proves PostCompact matches the trigger
// the same way PreCompact does, so a hook pair with one matcher stays
// consistent.
func TestRunPostCompactFor_MatchesTrigger(t *testing.T) {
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

// TestRunPostCompactFor_FailureIsUserOnly proves the one output PostCompact
// keeps: a failed hook's summarized warning — which names the event, the hook,
// and its exit code before the first stderr line — reaches the operator, and
// never the model.
func TestRunPostCompactFor_FailureIsUserOnly(t *testing.T) {
	r := newRunner(nil, "")
	r.Add(plugin.HookPostCompact, plugin.RegisteredHook{Type: "command", Timeout: 5, PluginName: "compact-plugin",
		Command: `printf 'first line\nsecond line\n' >&2; exit 2`})
	got := r.RunPostCompactFor(context.Background(), Input{}, "auto")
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
