package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/llm"
)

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
