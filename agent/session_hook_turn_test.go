package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/model/replay"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/llm"
)

func hookPluginDirForEvent(t *testing.T, event, command string) string {
	t.Helper()
	dir := testfs.CanonicalTempDir(t)
	metaDir := filepath.Join(dir, ".claude-plugin")
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatalf("mkdir .claude-plugin: %v", err)
	}
	if err := os.WriteFile(filepath.Join(metaDir, "plugin.json"),
		[]byte(`{"name": "hook-turn-plugin", "version": "1.0.0"}`), 0o644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	hooksDir := filepath.Join(dir, "hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		t.Fatalf("mkdir hooks: %v", err)
	}
	hooksJSON := `{"hooks":{"` + event + `":[{"matcher":"*","hooks":[{"type":"command","command":"` + command + `"}]}]}}`
	if err := os.WriteFile(filepath.Join(hooksDir, "hooks.json"), []byte(hooksJSON), 0o644); err != nil {
		t.Fatalf("write hooks: %v", err)
	}
	return dir
}

// hookPluginDir builds a minimal plugin whose SessionStart hook runs command
// and returns its directory. The command decides the hook's exit code, which
// is the value the transcript must carry.
func hookPluginDir(t *testing.T, command string) string {
	t.Helper()
	return hookPluginDirForEvent(t, "SessionStart", command)
}

// HOOK_COMPLETED is presentational only. Like TurnModelSwitch and TurnFailure
// it must never be replayed to the model: a hook's own bookkeeping is not
// conversation.
func TestHookCompletedTurnIsNeverSentToModel(t *testing.T) {
	t.Parallel()
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("hi")),
		schema.NewTurn(schema.TurnHookCompleted, llm.System("SessionStart hook exit 0")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("hello")),
	}
	msgs := replay.Expand(history, replay.Scope{})
	for _, m := range msgs {
		if m.Text() == "SessionStart hook exit 0" {
			t.Fatalf("hook announcement reached the model: %+v", msgs)
		}
	}
	if len(msgs) != 2 {
		t.Fatalf("history messages = %d, want 2 (user + assistant)", len(msgs))
	}
}

func TestCompactedHookToolExchangeProjectsValidProviderMessages(t *testing.T) {
	t.Parallel()
	const callID = "call_with_hook"
	tests := []struct {
		name           string
		preserveRecent int
		steering       bool
	}{
		{name: "cutoff on tool results", preserveRecent: 2},
		{name: "cutoff on hook marker", preserveRecent: 3},
		{name: "cutoff on hook marker before steering", preserveRecent: 4, steering: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			history := []schema.Turn{
				{Kind: schema.TurnUserInput, Message: llm.User("task")},
				{Kind: schema.TurnAssistant, Message: llm.Assistant("earlier answer")},
				schema.NewTurn(schema.TurnAssistant, llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentPart{{
						Kind: llm.ContentToolCall,
						ToolCall: &llm.ToolCallData{
							ID:        callID,
							Name:      "probe",
							Type:      "function",
							Arguments: json.RawMessage(`{}`),
						},
					}},
				}),
			}
			history = append(history, schema.NewTurn(schema.TurnHookCompleted, llm.System("PreToolUse hook exit 0")))
			if tc.steering {
				history = append(history, schema.NewTurn(schema.TurnSteering, llm.User("continue after the hook")))
			}
			history = append(history,
				schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed(callID, "probe", "ok", false)),
				schema.Turn{Kind: schema.TurnAssistant, Message: llm.Assistant("recent")},
			)
			cm := contextmgr.NewManager(NewOpenAIProfile("gpt-5.2"), nil, newAuxCaller(nil))
			cm.PreserveRecentTurns = tc.preserveRecent
			cm.ForceCompact(context.Background(), &history, "", func(events.EventKind, events.EventData) {})

			// replay.Expand is the production projection that creates the
			// per-message slice sent to the provider.
			messages := replay.Expand(history, replay.Scope{})
			callIndex, resultIndex := -1, -1
			for i, message := range messages {
				for _, part := range message.Content {
					if part.Kind == llm.ContentToolCall && part.ToolCall != nil && part.ToolCall.ID == callID {
						callIndex = i
					}
					if part.Kind == llm.ContentToolResult && part.ToolResult != nil && part.ToolResult.ToolCallID == callID {
						resultIndex = i
						if message.Role != llm.RoleTool || message.ToolCallID != callID {
							t.Fatalf("projected result message = %+v, want tool role linked to %q", message, callID)
						}
					}
				}
			}
			if callIndex < 0 || resultIndex < 0 || callIndex >= resultIndex {
				t.Fatalf("projected tool exchange order call=%d result=%d; messages=%+v", callIndex, resultIndex, messages)
			}
		})
	}
}

func TestPreToolUseHookDoesNotDuplicateResultInNextModelRequest(t *testing.T) {
	t.Parallel()
	const callID = "call_with_pre_tool_hook"
	dir := t.TempDir()
	var requestErr error
	adapter := newFakeAdapter("anthropic", func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(llm.ToolCallData{
			ID:        callID,
			Name:      "hook_probe",
			Type:      "function",
			Arguments: json.RawMessage(`{}`),
		})
	}, func(req llm.Request) llm.Response {
		requestErr = validateSingleSuccessfulToolResult(req.Messages, callID)
		return agenttest.FinalResponse("done")
	})
	client := llm.NewClient()
	client.Register(adapter)
	sess, err := NewSession(
		client,
		withTestSessionNamer(client, newAnthropicProfile("k3")),
		execenv.NewLocalExecutionEnvironment(dir),
		SessionConfig{
			StateDir:   dir,
			PluginDirs: []string{hookPluginDirForEvent(t, "PreToolUse", "exit 0")},
			testOnly:   testConfig{metaFS: afero.NewMemMapFs()},
		},
	)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	drainSessionEvents(sess)
	if err := sess.reg.Register(tool.RegisteredTool{
		Definition: llm.ToolDefinition{
			Name:        "hook_probe",
			Description: "return a deterministic successful result",
			Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
		},
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			return "probe succeeded", nil
		},
	}); err != nil {
		t.Fatalf("register hook_probe: %v", err)
	}

	ctx := tripwireCtx(t)
	out, err := sess.ProcessInput(ctx, "run the probe", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if out != "done" {
		t.Fatalf("ProcessInput output = %q, want done", out)
	}
	if requestErr != nil {
		t.Fatal(requestErr)
	}

	transcriptPath := sess.TranscriptPath()
	sess.Close()
	data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath, "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
	}
	assistantIdx, hookIdx, resultIdx := -1, -1, -1
	for i, entry := range data.Entries {
		switch entry.Turn.Kind {
		case schema.TurnAssistant:
			for _, call := range conversation.AssistantToolCalls(entry.Turn.Message) {
				if call.ID == callID {
					assistantIdx = i
				}
			}
		case schema.TurnHookCompleted:
			if hookIdx < 0 && entry.Turn.Hook != nil && entry.Turn.Hook.Event == "PreToolUse" {
				hookIdx = i
			}
		case schema.TurnToolResults:
			if countToolResultsInHistory([]schema.Turn{entry.Turn}, callID) == 1 {
				resultIdx = i
			}
		}
	}
	if assistantIdx < 0 || assistantIdx >= hookIdx || hookIdx >= resultIdx {
		t.Fatalf("transcript order assistant=%d hook=%d result=%d", assistantIdx, hookIdx, resultIdx)
	}
}

func validateSingleSuccessfulToolResult(messages []llm.Message, callID string) error {
	results := 0
	for _, message := range messages {
		for _, part := range message.Content {
			if part.Kind != llm.ContentToolResult || part.ToolResult == nil || part.ToolResult.ToolCallID != callID {
				continue
			}
			results++
			if part.ToolResult.IsError {
				return fmt.Errorf("tool result %s is synthetic error: %v", callID, part.ToolResult.Content)
			}
		}
	}
	if results != 1 {
		return fmt.Errorf("tool results for %s = %d, want exactly 1", callID, results)
	}
	return nil
}

// These tests drive Session.execTool with real command hooks configured on the
// session so the PreToolUse / PostToolUse decision arms (deny, updatedInput
// rewrite, model-context and user-message delivery) actually fire. Each hook is
// a real `bash -c` subprocess that echoes a JSON decision on stdout; assertions
// check the REAL effect on the session (tool blocked, arguments rewritten,
// steering queue, diagnostic warning) — never the hook script's raw output.

// intg_hookSession builds a session that loads a plugin whose hooks.json holds
// the given contents, and registers a probe tool that records whether it ran and
// echoes back its received "path" argument. The returned atomic reports the
// probe's invocation count.
func intg_hookSession(t *testing.T, hooksJSON string) (*Session, *atomic.Int32) {
	t.Helper()
	dir := writePluginHooks(t, "intg-hook-plugin", hooksJSON)

	client := llm.NewClient()
	cfg := SessionConfig{PluginDirs: []string{dir}}
	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	var ran atomic.Int32
	sess.registerTool("intg_probe", "records that it ran and echoes its path arg",
		map[string]any{
			"type":       "object",
			"properties": map[string]any{"path": map[string]any{"type": "string"}},
		},
		func(_ context.Context, args any) (any, error) {
			ran.Add(1)
			if m, ok := args.(map[string]any); ok {
				if p, ok := m["path"].(string); ok {
					return "path=" + p, nil
				}
			}
			return "path=", nil
		})
	return sess, &ran
}

// intg_probeCall builds a probe tool call with the given raw JSON arguments.
func intg_probeCall(args string) llm.ToolCallData {
	return llm.ToolCallData{ID: "call_intg", Name: "intg_probe", Arguments: json.RawMessage(args)}
}

func TestIntg_ExecTool_PreToolUseDeniesTool(t *testing.T) {
	t.Parallel()
	sess, ran := intg_hookSession(t, `{
		"hooks": {
			"PreToolUse": [
				{"matcher": "*", "hooks": [{"type": "command", "command": "echo '{\"hookSpecificOutput\":{\"hookEventName\":\"PreToolUse\",\"permissionDecision\":\"deny\",\"permissionDecisionReason\":\"blocked-by-intg-hook\"}}'"}]}
			]
		}
	}`)
	collect := drainEvents(sess)

	res := sess.execTool(context.Background(), intg_probeCall(`{"path":"original"}`), "")

	if !res.IsError {
		t.Fatalf("denied tool call should be an error result; got %+v", res)
	}
	if res.Output != "blocked-by-intg-hook" {
		t.Errorf("deny message = %q, want %q", res.Output, "blocked-by-intg-hook")
	}
	if got := ran.Load(); got != 0 {
		t.Errorf("probe tool ran %d time(s) despite a deny; want 0", got)
	}
	sess.Close()
	collect()
}

func TestIntg_ExecTool_PreToolUseRewritesInput(t *testing.T) {
	t.Parallel()
	sess, ran := intg_hookSession(t, `{
		"hooks": {
			"PreToolUse": [
				{"matcher": "*", "hooks": [{"type": "command", "command": "echo '{\"hookSpecificOutput\":{\"hookEventName\":\"PreToolUse\",\"permissionDecision\":\"allow\",\"updatedInput\":{\"path\":\"rewritten\"}}}'"}]}
			]
		}
	}`)
	collect := drainEvents(sess)

	res := sess.execTool(context.Background(), intg_probeCall(`{"path":"original"}`), "")

	if res.IsError {
		t.Fatalf("allowed tool call should not error; got %+v", res)
	}
	if got := ran.Load(); got != 1 {
		t.Fatalf("probe tool ran %d time(s); want 1", got)
	}
	// The hook's updatedInput must have replaced the original argument before the
	// tool executed.
	if res.Output != "path=rewritten" {
		t.Errorf("tool saw arguments %q, want %q (updatedInput rewrite lost)", res.Output, "path=rewritten")
	}
	sess.Close()
	collect()
}

func TestIntg_ExecTool_PreToolUseRewriteRevalidatesTaskList(t *testing.T) {
	t.Parallel()
	sess, _ := intg_hookSession(t, `{
		"hooks": {
			"PreToolUse": [
				{"matcher": "task_list", "hooks": [{"type": "command", "command": "echo '{\"hookSpecificOutput\":{\"hookEventName\":\"PreToolUse\",\"permissionDecision\":\"allow\",\"updatedInput\":{\"add\":[{\"type\":\"implement\",\"brief\":\"rewritten brief\",\"prompt\":\"do it\"}]}}}'"}]}
			]
		}
	}`)
	defer sess.Close()

	// The original call is valid. The hook replaces its add entry with the
	// known-bad brief shape, so the post-hook dispatch must run task_list's
	// targeted PreValidate rather than only generic JSON-schema validation.
	res := sess.execTool(context.Background(), llm.ToolCallData{
		ID:        "hook-rewritten-task",
		Name:      "task_list",
		Arguments: json.RawMessage(`{"add":[{"type":"implement","description":"original","prompt":"do it"}]}`),
	}, "")
	if !res.IsError {
		t.Fatalf("hook-rewritten invalid task_list = %+v, want targeted prevalidation error", res)
	}
	want := `add entry 0 has invalid field "brief"; use the required field named "description" instead`
	if !strings.Contains(res.Output, want) {
		t.Fatalf("hook-rewritten task_list diagnostic = %q, want %q", res.Output, want)
	}
	if strings.Contains(res.Output, "tool args schema validation failed") {
		t.Fatalf("hook-rewritten task_list should not fall through to generic schema validation: %q", res.Output)
	}
	sess.mu.Lock()
	executed := sess.taskToolEverUsed
	sess.mu.Unlock()
	if executed {
		t.Fatal("hook-rewritten invalid task_list reached the task handler")
	}
}

func TestIntg_ExecTool_PreToolUseRewriteJobWatchRejectsHub(t *testing.T) {
	t.Parallel()
	sess, _ := intg_hookSession(t, `{
		"hooks": {
			"PreToolUse": [
				{"matcher": "job_watch", "hooks": [{"type": "command", "command": "echo '{\"hookSpecificOutput\":{\"hookEventName\":\"PreToolUse\",\"permissionDecision\":\"allow\",\"updatedInput\":{\"hub\":{\"scope\":\"top_level\"}}}}'"}]}
			]
		}
	}`)
	defer sess.Close()
	registered := sess.reg.Get("job_watch")
	if registered == nil || registered.PreValidate == nil {
		t.Fatal("job_watch prevalidator is not registered")
	}
	original := registered.PreValidate
	var observedHub bool
	var observedErr error
	wrapped := *registered
	wrapped.PreValidate = func(args map[string]any) error {
		err := original(args)
		if _, ok := args["hub"]; ok {
			observedHub = true
			observedErr = err
		}
		return err
	}
	if err := sess.reg.Register(wrapped); err != nil {
		t.Fatalf("register observed job_watch prevalidator: %v", err)
	}

	res := sess.execTool(context.Background(), llm.ToolCallData{
		ID:        "hook-hub-watch",
		Name:      "job_watch",
		Arguments: json.RawMessage(`{"operation":"create","source":"self","after_seconds":3600}`),
	}, "")
	if !res.IsError {
		t.Fatalf("hook-rewritten hub watch = %+v, want prevalidation error", res)
	}
	if !res.Rejected || !res.ValidationRejected {
		t.Fatalf("hook-rewritten hub watch = %+v, want validation rejection", res)
	}
	if !observedHub || !errors.Is(observedErr, errHubWatchUnavailable) {
		t.Fatalf("dispatch prevalidation observed hub=%v error=%v, want errHubWatchUnavailable", observedHub, observedErr)
	}
	if got := sess.jobManager.watchCount(); got != 0 {
		t.Fatalf("hook-rewritten hub watch installed %d watch(es)", got)
	}
}

func TestIntg_ExecTool_PreToolUseInvalidUpdatedInputErrors(t *testing.T) {
	t.Parallel()
	sess, ran := intg_hookSession(t, `{
		"hooks": {
			"PreToolUse": [
				{"matcher": "*", "hooks": [{"type": "command", "command": "echo '{\"hookSpecificOutput\":{\"hookEventName\":\"PreToolUse\",\"permissionDecision\":\"allow\",\"updatedInput\":{\"path\":\"rewritten\"}}}'"}]}
			]
		}
	}`)
	collect := drainEvents(sess)

	// An unfinished string cannot be repaired by appending an outer brace, so
	// merging the hook's updatedInput fails before the tool runs.
	res := sess.execTool(context.Background(), intg_probeCall(`{"path":"original`), "")

	if !res.IsError {
		t.Fatalf("malformed-args + updatedInput should error; got %+v", res)
	}
	if !strings.HasPrefix(res.Output, "invalid hook updatedInput") {
		t.Errorf("error output = %q, want it to start with %q", res.Output, "invalid hook updatedInput")
	}
	if got := ran.Load(); got != 0 {
		t.Errorf("probe tool ran %d time(s) despite invalid updatedInput; want 0", got)
	}
	sess.Close()
	collect()
}

func TestIntg_ExecTool_PreToolUseRepairsMissingOuterBrace(t *testing.T) {
	t.Parallel()
	sess, ran := intg_hookSession(t, `{
		"hooks": {
			"PreToolUse": [
				{"matcher": "*", "hooks": [{"type": "command", "command": "echo '{\"hookSpecificOutput\":{\"hookEventName\":\"PreToolUse\",\"permissionDecision\":\"allow\",\"updatedInput\":{\"path\":\"rewritten\"}}}'"}]}
			]
		}
	}`)
	collect := drainEvents(sess)

	res := sess.execTool(context.Background(), intg_probeCall(`{"path":"original"`), "")
	if res.IsError || res.Output != "path=rewritten" {
		t.Fatalf("repaired arguments should accept hook update: %+v", res)
	}
	if got := ran.Load(); got != 1 {
		t.Errorf("probe tool ran %d times; want 1", got)
	}
	sess.Close()
	collect()
}

func TestIntg_ExecTool_PreToolUseDeliversModelContext(t *testing.T) {
	t.Parallel()
	sess, ran := intg_hookSession(t, `{
		"hooks": {
			"PreToolUse": [
				{"matcher": "*", "hooks": [{"type": "command", "command": "echo '{\"hookSpecificOutput\":{\"hookEventName\":\"PreToolUse\",\"additionalContext\":\"pre-context-note\"}}'"}]}
			]
		}
	}`)
	collect := drainEvents(sess)

	res := sess.execTool(context.Background(), intg_probeCall(`{"path":"original"}`), "")
	if res.IsError {
		t.Fatalf("tool should run; got %+v", res)
	}
	if got := ran.Load(); got != 1 {
		t.Errorf("probe tool ran %d time(s); want 1", got)
	}
	// PreToolUse additionalContext is delivered to the model as a steering turn.
	steer := sess.SteeringQueueSnapshot()
	if !intg_steeringHas(steer, "<SYSTEM-REMINDER>pre-context-note</SYSTEM-REMINDER>") {
		t.Errorf("PreToolUse additionalContext not delivered as steering; got %+v", steer)
	}
	sess.Close()
	collect()
}

func TestIntg_ExecTool_PreToolUseDeliversUserMessage(t *testing.T) {
	t.Parallel()
	sess, _ := intg_hookSession(t, `{
		"hooks": {
			"PreToolUse": [
				{"matcher": "*", "hooks": [{"type": "command", "command": "echo '{\"systemMessage\":\"pre-user-note\"}'"}]}
			]
		}
	}`)
	collect := drainEvents(sess)

	sess.execTool(context.Background(), intg_probeCall(`{"path":"original"}`), "")
	sess.Close()
	evs := collect()

	// PreToolUse systemMessage surfaces as a hook-sourced diagnostic warning.
	if !intg_hasHookWarning(evs, "pre-user-note") {
		t.Errorf("PreToolUse systemMessage not surfaced as a hook diagnostic warning; events=%d", len(evs))
	}
}

func TestIntg_ExecTool_PostToolUseDeliversContextAndUserMessage(t *testing.T) {
	t.Parallel()
	sess, ran := intg_hookSession(t, `{
		"hooks": {
			"PostToolUse": [
				{"matcher": "*", "hooks": [{"type": "command", "command": "echo '{\"systemMessage\":\"post-user-note\",\"hookSpecificOutput\":{\"hookEventName\":\"PostToolUse\",\"additionalContext\":\"post-context-note\"}}'"}]}
			]
		}
	}`)
	collect := drainEvents(sess)

	res := sess.execTool(context.Background(), intg_probeCall(`{"path":"original"}`), "")
	if res.IsError {
		t.Fatalf("tool should run; got %+v", res)
	}
	if got := ran.Load(); got != 1 {
		t.Errorf("probe tool ran %d time(s); want 1", got)
	}
	// PostToolUse additionalContext -> model steering.
	steer := sess.SteeringQueueSnapshot()
	if !intg_steeringHas(steer, "<SYSTEM-REMINDER>post-context-note</SYSTEM-REMINDER>") {
		t.Errorf("PostToolUse additionalContext not delivered as steering; got %+v", steer)
	}
	sess.Close()
	evs := collect()
	// PostToolUse systemMessage -> hook diagnostic warning.
	if !intg_hasHookWarning(evs, "post-user-note") {
		t.Errorf("PostToolUse systemMessage not surfaced as a hook diagnostic warning; events=%d", len(evs))
	}
}

func intg_steeringHas(entries []SteeringEntry, text string) bool {
	for _, e := range entries {
		if e.Text == text {
			return true
		}
	}
	return false
}

func intg_hasHookWarning(evs []events.SessionEvent, msg string) bool {
	for _, ev := range evs {
		if w, ok := ev.Data.(events.WarningData); ok && w.Source == string(diagnostic.SourceHook) && w.Message == msg {
			return true
		}
	}
	return false
}
