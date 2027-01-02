package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/modelavailability"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"

	"github.com/spf13/afero"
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
	sess := newPluginHookSession(t, t.TempDir(), dir)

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

// recordedLog collects the records a recorded-entry hook sees. Its mutex is a
// leaf: the hook runs under the transcript's append lock.
type recordedLog struct {
	mu      sync.Mutex
	records []transcript.Record
}

func (l *recordedLog) record(rec transcript.Record) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.records = append(l.records, rec)
}

func (l *recordedLog) snapshot() []transcript.Record {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]transcript.Record(nil), l.records...)
}

// requireRecordsCoverEntries checks that records are exactly the file's
// entries from ordinal first on, in ordinal order, and that the last one ends
// at the session's recorded length, which is the file's size.
func requireRecordsCoverEntries(t *testing.T, s *Session, records []transcript.Record, first int) {
	t.Helper()
	entries := transcriptEntries(t, s)
	if len(records) != len(entries)-first {
		t.Fatalf("hook saw %d records, the file has %d entries after the first %d", len(records), len(entries)-first, first)
	}
	for i, rec := range records {
		entry := entries[first+i]
		if !rec.Recorded || rec.Ordinal != uint64(first+i) || rec.Seq != entry.Seq || rec.Turn.Kind != entry.Turn.Kind {
			t.Fatalf("record %d = ordinal %d seq %d %s, want ordinal %d seq %d %s", i, rec.Ordinal, rec.Seq, rec.Turn.Kind, first+i, entry.Seq, entry.Turn.Kind)
		}
	}
	last := records[len(records)-1]
	info, err := os.Stat(s.TranscriptPath())
	if err != nil {
		t.Fatal(err)
	}
	if end := last.Offset + last.Length; end != s.TranscriptRecordedLength() || end != info.Size() {
		t.Fatalf("last record ends at %d; recorded length %d, file size %d", end, s.TranscriptRecordedLength(), info.Size())
	}
}

// The recorded func sees every entry the session records, in ordinal order,
// across a writer attention recovery reopened.
func TestRecordedHookSeesEveryEntryAcrossAttentionRecovery(t *testing.T) {
	s, adapter := newExecutionSession(t)
	var log recordedLog
	first := len(transcriptEntries(t, s))
	s.SetTranscriptRecordedFunc(log.record)
	args, _ := json.Marshal(map[string]any{"file_path": "missing.txt"})
	adapter.Script(respond(agenttest.ToolCallResponse(llm.ToolCallData{ID: "read-1", Name: "read_file", Arguments: args, Type: "function"})))
	if _, err := s.ProcessInput(context.Background(), "a tool round", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.appendDelegateNotificationDurably("attention-probe", "a delegate reports first"); err != nil {
		t.Fatalf("attention write: %v", err)
	}
	original := s.attachedTranscript()
	if err := s.stabilizeAttentionForStop("attention-probe"); err != nil {
		t.Fatalf("stabilize attention: %v", err)
	}
	if s.attachedTranscript() == original {
		t.Fatal("attention recovery did not reopen the writer")
	}
	if _, err := s.appendDelegateNotificationDurably("attention-after-reopen", "a delegate reports"); err != nil {
		t.Fatalf("attention write after reopen: %v", err)
	}
	if _, err := s.ProcessInput(context.Background(), "after recovery", nil); err != nil {
		t.Fatal(err)
	}
	records := log.snapshot()
	requireRecordsCoverEntries(t, s, records, first)
	sawAttention := false
	for _, rec := range records {
		sawAttention = sawAttention || rec.Turn.AttentionID == "attention-after-reopen"
	}
	if !sawAttention {
		t.Fatal("the hook did not see the attention write after the reopen")
	}
}

// A func set before the transcript attaches is installed at attach.
func TestRecordedHookSetBeforeAttachIsInstalledAtAttach(t *testing.T) {
	stateDir := t.TempDir()
	const sessionID = "recorded-before-attach"
	writer, err := transcript.NewWriter(transcriptPath(stateDir, sessionID), transcript.Header{SessionID: sessionID})
	if err != nil {
		t.Fatal(err)
	}
	s := &Session{id: sessionID, stateDir: stateDir}
	var log recordedLog
	s.SetTranscriptRecordedFunc(log.record)
	if got := s.TranscriptRecordedLength(); got != 0 {
		t.Fatalf("recorded length with no transcript = %d, want 0", got)
	}
	s.attachTranscript(writer, nil)
	t.Cleanup(func() { _ = s.closeAttachedTranscript() })
	if err := s.writeTranscript(schema.NewTurn(schema.TurnUserInput, llm.User("hello"))); err != nil {
		t.Fatal(err)
	}
	records := log.snapshot()
	if len(records) != 1 || records[0].Turn.Kind != schema.TurnUserInput {
		t.Fatalf("hook saw %d records, want the USER_INPUT", len(records))
	}
	if end := records[0].Offset + records[0].Length; end != s.TranscriptRecordedLength() {
		t.Fatalf("record ends at %d, recorded length %d", end, s.TranscriptRecordedLength())
	}
}

// A delegate child's entries reach the root's descendant recorded func under
// the child's session id.
func TestRecordedHookDescendantEntriesCarryTheChildSessionID(t *testing.T) {
	root, _, _ := newDelegateResourceBootstrapSession(t)
	var mu sync.Mutex
	bySession := map[string][]transcript.Record{}
	completed := make(chan string, 16)
	root.setDescendantRecordedFunc(func(sessionID string, rec transcript.Record) {
		mu.Lock()
		bySession[sessionID] = append(bySession[sessionID], rec)
		mu.Unlock()
		if rec.Turn.Kind == schema.TurnCompletion {
			completed <- sessionID
		}
	})
	result := root.createDelegate(context.Background(), delegateArgs{
		Task:                "report the recorded entries",
		DelegationAllowance: new(0),
	})
	if result.Err != nil {
		t.Fatalf("createDelegate: %v", result.Err)
	}
	children := root.subagents.sessions()
	if len(children) != 1 {
		t.Fatalf("tracked child count = %d, want 1", len(children))
	}
	child := children[0]
	select {
	case sessionID := <-completed:
		if sessionID != child.ID() {
			t.Fatalf("a completion arrived for session %q, want the child %q", sessionID, child.ID())
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the child's completion never reached the descendant recorded func")
	}
	mu.Lock()
	defer mu.Unlock()
	if _, ok := bySession[root.ID()]; ok {
		t.Fatal("the root's own entries reached the descendant recorded func")
	}
	records := bySession[child.ID()]
	if len(records) == 0 {
		t.Fatal("no child records")
	}
	for i := 1; i < len(records); i++ {
		if records[i].Ordinal != records[i-1].Ordinal+1 {
			t.Fatalf("child records out of order: ordinal %d after %d", records[i].Ordinal, records[i-1].Ordinal)
		}
	}
}

type numberHookClient struct {
	managerQuestionClient
	intents []string
}

func (c *numberHookClient) Invoke(ctx context.Context, request appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	c.intents = append(c.intents, tool.IntentFromContext(ctx))
	return c.managerQuestionClient.Invoke(ctx, request)
}

// The hook is a real command process. It records stdin without interpreting
// numbers and emits the supplied patch unchanged.
func numberHookPlugin(t *testing.T, updated map[string]any) (string, string) {
	t.Helper()
	output := numberHookJSON(t, map[string]any{"hookSpecificOutput": map[string]any{
		"hookEventName": "PreToolUse", "permissionDecision": "allow", "updatedInput": updated,
	}})
	return numberHookOutputPlugin(t, output)
}

func numberHookOutputPlugin(t *testing.T, output string) (string, string) {
	t.Helper()
	capture := filepath.Join(t.TempDir(), "hook-input.json")
	command := fmt.Sprintf("cat > %q && printf '%%s' '%s'", capture, output)
	raw, err := json.Marshal(map[string]any{"hooks": map[string]any{"PreToolUse": []any{
		map[string]any{"matcher": "*", "hooks": []any{map[string]any{"type": "command", "command": command}}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	return writePluginHooks(t, "number-hook", string(raw)), capture
}

func numberHookJSON(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func numberHookView(t *testing.T, capture, callID string) json.RawMessage {
	t.Helper()
	raw, err := os.ReadFile(capture)
	if err != nil {
		t.Fatalf("real hook did not capture stdin: %v", err)
	}
	var input struct {
		Event string          `json:"hook_event_name"`
		ID    string          `json:"tool_use_id"`
		Input json.RawMessage `json:"tool_input"`
	}
	if err := json.Unmarshal(raw, &input); err != nil {
		t.Fatal(err)
	}
	if input.Event != "PreToolUse" || input.ID != callID {
		t.Fatalf("hook identity = %+v", input)
	}
	return input.Input
}

func TestPreToolHookManagerSendNumbers(t *testing.T) {
	t.Parallel()
	pluginDir, capture := numberHookPlugin(t, map[string]any{"intent": "hook-intent-sentinel"})
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) {
		cfg.Manager = true
		cfg.PluginDirs = []string{pluginDir}
	})
	client := &numberHookClient{}
	root.SetHubClient(client)
	for _, mode := range []string{"start", "queue", "steer"} {
		for _, revision := range []*uint64{nil, new(uint64(0)), new(uint64(1<<53 + 1)), new(^uint64(0))} {
			name := "absent"
			if revision != nil {
				name = strconv.FormatUint(*revision, 10)
			}
			t.Run(mode+"/"+name, func(t *testing.T) {
				args := map[string]any{"to": "local:worker", "input_mode": mode, "content": "answer-sentinel", "client_mutation_id": "mutation-sentinel", "expected_instance_id": "instance-sentinel"}
				boot := ""
				if revision != nil {
					args["expected_ask_revision"] = *revision
					boot = "boot-sentinel"
					args["expected_ask_boot_generation"] = boot
				}
				raw, err := json.Marshal(args)
				if err != nil {
					t.Fatal(err)
				}
				call := llm.ToolCallData{ID: mode + "-" + name, Name: "delegate_send", Arguments: raw}
				before := len(client.requests)
				result := root.execTool(t.Context(), call, "")
				var view struct {
					Revision *uint64 `json:"expected_ask_revision"`
					Boot     string  `json:"expected_ask_boot_generation"`
				}
				if err := json.Unmarshal(numberHookView(t, capture, call.ID), &view); err != nil {
					t.Errorf("hook revision is not uint64: %v", err)
				} else if !reflect.DeepEqual(view.Revision, revision) || view.Boot != boot {
					t.Errorf("hook ask identity = %s, want revision=%s boot=%q", numberHookJSON(t, view), numberHookJSON(t, revision), boot)
				}
				want := appwire.SessionOperationRequest{}
				input := []appwire.InputItem{{Type: "text", Text: "answer-sentinel"}}
				switch mode {
				case "start":
					want.Start = &appwire.TurnStartParams{Ref: "local:worker", Input: input, ClientMutationID: "mutation-sentinel", ExpectedInstanceID: "instance-sentinel", ExpectedAskRevision: revision, ExpectedAskBootGeneration: boot}
				case "queue":
					want.Queue = &appwire.TurnQueueParams{Ref: "local:worker", Input: input, ClientMutationID: "mutation-sentinel", ExpectedInstanceID: "instance-sentinel", ExpectedAskRevision: revision, ExpectedAskBootGeneration: boot}
				case "steer":
					want.Steer = &appwire.TurnSteerParams{Ref: "local:worker", Input: input, ClientMutationID: "mutation-sentinel", ExpectedInstanceID: "instance-sentinel", ExpectedAskRevision: revision, ExpectedAskBootGeneration: boot}
				}
				if result.IsError || len(client.requests) != before+1 || !reflect.DeepEqual(client.requests[before], want) {
					t.Errorf("hook-mutated send lost exact forwarding: result=%+v requests=%s want=%s", result, numberHookJSON(t, client.requests[before:]), numberHookJSON(t, want))
				} else if client.intents[before] != "hook-intent-sentinel" {
					t.Errorf("Manager send did not receive the hook mutation: intent=%q", client.intents[before])
				}
			})
		}
	}
}

func TestPreToolHookManagerPageNumbers(t *testing.T) {
	t.Parallel()
	pluginDir, capture := numberHookPlugin(t, map[string]any{"intent": "hook-intent-sentinel"})
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) {
		cfg.Manager = true
		cfg.PluginDirs = []string{pluginDir}
	})
	client := &numberHookClient{}
	root.SetHubClient(client)
	maxInt := int(^uint(0) >> 1)
	for _, revision := range []uint64{0, 1<<53 + 1, ^uint64(0)} {
		for _, bounds := range []struct {
			name          string
			offset, limit *int
		}{
			{"absent", nil, nil},
			{"zero", new(0), new(0)},
			{"signed", new(-1), new(3)},
			{"signed_extremes", new(maxInt), new(-maxInt - 1)},
		} {
			t.Run(strconv.FormatUint(revision, 10)+"/"+bounds.name, func(t *testing.T) {
				hub := map[string]any{"ref": "local:worker", "expected_ask_revision": revision, "expected_ask_boot_generation": "boot-sentinel"}
				if bounds.offset != nil {
					hub["offset"], hub["limit"] = *bounds.offset, *bounds.limit
				}
				raw, err := json.Marshal(map[string]any{"hub": hub})
				if err != nil {
					t.Fatal(err)
				}
				call := llm.ToolCallData{ID: "page-" + strconv.FormatUint(revision, 10) + "-" + bounds.name, Name: "job_status", Arguments: raw}
				before := len(client.requests)
				result := root.execTool(t.Context(), call, "")
				var view struct {
					Hub struct {
						Revision *uint64 `json:"expected_ask_revision"`
						Boot     string  `json:"expected_ask_boot_generation"`
						Offset   *int    `json:"offset"`
						Limit    *int    `json:"limit"`
					} `json:"hub"`
				}
				if err := json.Unmarshal(numberHookView(t, capture, call.ID), &view); err != nil {
					t.Errorf("hook page identity or bounds are not representable: %v", err)
				} else if !reflect.DeepEqual(view.Hub.Revision, &revision) || view.Hub.Boot != "boot-sentinel" || !reflect.DeepEqual(view.Hub.Offset, bounds.offset) || !reflect.DeepEqual(view.Hub.Limit, bounds.limit) {
					t.Errorf("hook page = %s, want revision=%d offset=%s limit=%s", numberHookJSON(t, view.Hub), revision, numberHookJSON(t, bounds.offset), numberHookJSON(t, bounds.limit))
				}
				want := appwire.SessionOperationRequest{Read: &appwire.ThreadReadParams{Ref: "local:worker", ExpectedAskRevision: &revision, ExpectedAskBootGeneration: "boot-sentinel", Offset: bounds.offset, Limit: bounds.limit}}
				if result.IsError || len(client.requests) != before+1 || !reflect.DeepEqual(client.requests[before], want) {
					t.Errorf("hook-mutated page lost exact forwarding: result=%+v requests=%s want=%s", result, numberHookJSON(t, client.requests[before:]), numberHookJSON(t, want))
				} else if client.intents[before] != "hook-intent-sentinel" {
					t.Errorf("Manager page did not receive the hook mutation: intent=%q", client.intents[before])
				}
			})
		}
	}
}

func TestPreToolHookOrdinaryNumbersStayFloat64(t *testing.T) {
	t.Parallel()
	pluginDir, capture := numberHookPlugin(t, map[string]any{"intent": "hook-intent-sentinel"})
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.PluginDirs = []string{pluginDir} })
	snapshot := modelavailability.Capture(t.Context(), []string{"provider"}, "provider", func(context.Context, string) ([]string, error) {
		return []string{"a", "b"}, nil
	}, 30*time.Second)
	root.modelSnapshot = &snapshot
	call := llm.ToolCallData{ID: "ordinary-model-bound", Name: "model_list", Arguments: []byte(`{"max_count":1}`)}
	result := root.execTool(t.Context(), call, "")
	var page modelavailability.Page
	if err := json.Unmarshal([]byte(result.Output), &page); err != nil || result.IsError {
		t.Fatalf("ordinary model-list result=%+v: %v", result, err)
	}
	if !reflect.DeepEqual(page.Choices, []string{"provider/a"}) || page.Next == "" || page.Terminal {
		t.Errorf("ordinary float-dependent max_count was not applied: %+v", page)
	}
	var view map[string]any
	if err := json.Unmarshal(numberHookView(t, capture, call.ID), &view); err != nil || view["max_count"] != float64(1) {
		t.Fatalf("ordinary hook view=%#v: %v", view, err)
	}
	var forwarded map[string]any
	var intent string
	root.registerTool("number_probe", "records numeric arguments", map[string]any{"type": "object", "properties": map[string]any{
		"integer": map[string]any{"type": "number"}, "fraction": map[string]any{"type": "number"},
	}}, func(ctx context.Context, args any) (any, error) {
		forwarded = args.(map[string]any)
		intent = tool.IntentFromContext(ctx)
		return nil, nil
	})
	call = llm.ToolCallData{ID: "ordinary-number-types", Name: "number_probe", Arguments: []byte(`{"integer":9007199254740993,"fraction":1.25}`)}
	result = root.execTool(t.Context(), call, "")
	if result.IsError || forwarded["integer"] != float64(9007199254740992) || forwarded["fraction"] != float64(1.25) || intent != "hook-intent-sentinel" {
		t.Errorf("ordinary hook-mutated types/values changed: result=%+v args=%#v intent=%q", result, forwarded, intent)
	}
	view = nil
	if err := json.Unmarshal(numberHookView(t, capture, call.ID), &view); err != nil || view["integer"] != float64(9007199254740992) || view["fraction"] != float64(1.25) {
		t.Errorf("ordinary hook view=%#v: %v", view, err)
	}
	t.Run("numeric_replacements", func(t *testing.T) {
		pluginDir, capture := numberHookPlugin(t, map[string]any{
			"intent": "hook-intent-sentinel", "integer": json.Number("9007199254740993"), "fraction": 2.5,
		})
		root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.PluginDirs = []string{pluginDir} })
		var forwarded map[string]any
		root.registerTool("number_probe", "records numeric arguments", map[string]any{"type": "object", "properties": map[string]any{
			"integer": map[string]any{"type": "number"}, "fraction": map[string]any{"type": "number"},
		}}, func(_ context.Context, args any) (any, error) {
			forwarded = args.(map[string]any)
			return nil, nil
		})
		call := llm.ToolCallData{ID: "ordinary-numeric-replacements", Name: "number_probe", Arguments: []byte(`{"integer":0,"fraction":1.25}`)}
		result := root.execTool(t.Context(), call, "")
		if result.IsError || forwarded["integer"] != float64(9007199254740992) || forwarded["fraction"] != float64(2.5) {
			t.Errorf("ordinary numeric replacement decoding changed: result=%+v args=%#v", result, forwarded)
		}
		var view map[string]any
		if err := json.Unmarshal(numberHookView(t, capture, call.ID), &view); err != nil || view["integer"] != float64(0) || view["fraction"] != float64(1.25) {
			t.Errorf("ordinary hook did not receive original input: %#v, %v", view, err)
		}
	})
}

func TestPreToolHookManagerNumberReplacements(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"delegate_send", "job_status"} {
		for _, revision := range []json.Number{"0", "9007199254740993", "18446744073709551615", "18446744073709551616", "1e400", "-1e400", "1e-400", "-1", "1.5", "9007199254740993.5"} {
			t.Run(name+"/"+revision.String(), func(t *testing.T) {
				pair := map[string]any{"expected_ask_revision": revision, "expected_ask_boot_generation": "boot-sentinel"}
				patch := map[string]any{"intent": "hook-intent-sentinel"}
				args := map[string]any{"to": "local:worker", "input_mode": "queue", "content": "answer-sentinel", "client_mutation_id": "mutation-sentinel", "expected_instance_id": "instance-sentinel", "expected_ask_revision": 1, "expected_ask_boot_generation": "boot-sentinel"}
				maxInt := int(^uint(0) >> 1)
				if name == "job_status" {
					pair["ref"], pair["offset"], pair["limit"] = "local:worker", maxInt, -maxInt-1
					patch["hub"] = pair
					args = map[string]any{"hub": map[string]any{"ref": "local:worker", "expected_ask_revision": 1, "expected_ask_boot_generation": "boot-sentinel"}}
				} else {
					patch["expected_ask_revision"] = revision
				}
				pluginDir, capture := numberHookPlugin(t, patch)
				root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) {
					cfg.Manager = true
					cfg.PluginDirs = []string{pluginDir}
				})
				client := &numberHookClient{}
				root.SetHubClient(client)
				call := llm.ToolCallData{ID: "numeric-replacement", Name: name, Arguments: []byte(numberHookJSON(t, args))}
				result := root.execTool(t.Context(), call, "")
				// The hook saw a valid, distinct original revision. The revision
				// below can only reach the hub by parsing the hook's real stdout.
				var view struct {
					Revision uint64 `json:"expected_ask_revision"`
					Hub      struct {
						Revision uint64 `json:"expected_ask_revision"`
					} `json:"hub"`
				}
				if err := json.Unmarshal(numberHookView(t, capture, call.ID), &view); err != nil || (name == "delegate_send" && view.Revision != 1) || (name == "job_status" && view.Hub.Revision != 1) {
					t.Fatalf("hook did not receive original arguments: %+v, %v", view, err)
				}
				wantRevision, err := strconv.ParseUint(revision.String(), 10, 64)
				if err != nil {
					if !result.IsError || len(client.requests) != 0 {
						t.Errorf("invalid hook replacement was forwarded: result=%+v requests=%s", result, numberHookJSON(t, client.requests))
					}
					return
				}
				want := appwire.SessionOperationRequest{}
				if name == "job_status" {
					want.Read = &appwire.ThreadReadParams{Ref: "local:worker", ExpectedAskRevision: &wantRevision, ExpectedAskBootGeneration: "boot-sentinel", Offset: new(maxInt), Limit: new(-maxInt - 1)}
				} else {
					want.Queue = &appwire.TurnQueueParams{Ref: "local:worker", Input: []appwire.InputItem{{Type: "text", Text: "answer-sentinel"}}, ClientMutationID: "mutation-sentinel", ExpectedInstanceID: "instance-sentinel", ExpectedAskRevision: &wantRevision, ExpectedAskBootGeneration: "boot-sentinel"}
				}
				if result.IsError || len(client.requests) != 1 || !reflect.DeepEqual(client.requests[0], want) {
					t.Errorf("hook numeric replacement lost exact forwarding: result=%+v requests=%s want=%s", result, numberHookJSON(t, client.requests), numberHookJSON(t, want))
				} else if client.intents[0] != "hook-intent-sentinel" {
					t.Errorf("numeric replacement lost hook intent: %q", client.intents[0])
				}
			})
		}
	}
}

func numberHookOriginalCall(t *testing.T, name string) (llm.ToolCallData, appwire.SessionOperationRequest) {
	t.Helper()
	args := map[string]any{"to": "local:worker", "input_mode": "queue", "content": "answer-sentinel", "client_mutation_id": "mutation-sentinel", "expected_instance_id": "instance-sentinel", "expected_ask_revision": 1, "expected_ask_boot_generation": "boot-sentinel"}
	want := appwire.SessionOperationRequest{Queue: &appwire.TurnQueueParams{Ref: "local:worker", Input: []appwire.InputItem{{Type: "text", Text: "answer-sentinel"}}, ClientMutationID: "mutation-sentinel", ExpectedInstanceID: "instance-sentinel", ExpectedAskRevision: new(uint64(1)), ExpectedAskBootGeneration: "boot-sentinel"}}
	if name == "job_status" {
		args = map[string]any{"hub": map[string]any{"ref": "local:worker", "expected_ask_revision": 1, "expected_ask_boot_generation": "boot-sentinel"}}
		want = appwire.SessionOperationRequest{Read: &appwire.ThreadReadParams{Ref: "local:worker", ExpectedAskRevision: new(uint64(1)), ExpectedAskBootGeneration: "boot-sentinel"}}
	}
	return llm.ToolCallData{ID: "hook-original", Name: name, Arguments: []byte(numberHookJSON(t, args))}, want
}

func TestPreToolHookManagerPageOverflowReplacements(t *testing.T) {
	t.Parallel()
	for _, key := range []string{"offset", "limit"} {
		for _, number := range []json.Number{"1e400", "-1e400", "1e-400"} {
			t.Run(key+"/"+number.String(), func(t *testing.T) {
				patch := map[string]any{"hub": map[string]any{"ref": "local:worker", "expected_ask_revision": 1, "expected_ask_boot_generation": "boot-sentinel", key: number}}
				pluginDir, capture := numberHookPlugin(t, patch)
				root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) {
					cfg.Manager = true
					cfg.PluginDirs = []string{pluginDir}
				})
				client := &numberHookClient{}
				root.SetHubClient(client)
				call, _ := numberHookOriginalCall(t, "job_status")
				result := root.execTool(t.Context(), call, "")
				numberHookView(t, capture, call.ID)
				if !result.IsError || len(client.requests) != 0 {
					t.Errorf("invalid page replacement reached hub: result=%+v requests=%s", result, numberHookJSON(t, client.requests))
				}
			})
		}
	}
}

func TestPreToolHookNumberFallbackPreservesOriginal(t *testing.T) {
	t.Parallel()
	wrap := func(update string) string {
		return "{\n  \"hookSpecificOutput\": {\"permissionDecision\":\"allow\",\"updatedInput\":" + update + "}}"
	}
	for _, name := range []string{"delegate_send", "job_status", "number_probe"} {
		for _, control := range []struct {
			name, output string
			fallback     bool
		}{
			{"nonselected_overflow", wrap(`{"unrelated":1e400,"intent":"patch-sentinel"}`), true},
			{"mixed_selected_and_nonselected", wrap(`{"expected_ask_revision":1e400,"unrelated":1e400}`), true},
			{"mixed_hub_selected_and_nonselected", wrap(`{"hub":{"expected_ask_revision":1e400,"unrelated":1e400}}`), true},
			{"envelope_overflow", `{"extra":1e400,"hookSpecificOutput":{"updatedInput":{"intent":"patch-sentinel"}}}`, true},
			{"case_sensitive_envelope", `{"HookSpecificOutput":{"updatedInput":{"expected_ask_revision":1e400}}}`, true},
			{"null_update", wrap(`null`), false},
			{"array_update", wrap(`[]`), false},
			{"scalar_update", wrap(`3`), false},
			{"malformed", wrap(`{"expected_ask_revision":1e400`), true},
			{"trailing_json", wrap(`{"intent":"patch-sentinel"}`) + ` null`, true},
		} {
			t.Run(name+"/"+control.name, func(t *testing.T) {
				output := control.output
				pluginDir, capture := numberHookOutputPlugin(t, output)
				root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) {
					cfg.Manager = name != "number_probe"
					cfg.PluginDirs = []string{pluginDir}
				})
				collect := drainEvents(root)
				client := &numberHookClient{}
				root.SetHubClient(client)
				call, want := numberHookOriginalCall(t, name)
				var ordinary map[string]any
				if name == "number_probe" {
					root.registerTool(name, "captures ordinary input", map[string]any{"type": "object"}, func(_ context.Context, args any) (any, error) {
						ordinary = args.(map[string]any)
						return nil, nil
					})
					call.Arguments = []byte(`{"value":1.25}`)
				}
				result := root.execTool(t.Context(), call, "")
				numberHookView(t, capture, call.ID)
				if result.IsError {
					t.Errorf("fallback refused original valid call: %+v", result)
				}
				if name == "number_probe" {
					if !reflect.DeepEqual(ordinary, map[string]any{"value": float64(1.25)}) {
						t.Errorf("ordinary fallback changed original input: %#v", ordinary)
					}
				} else if len(client.requests) != 1 || !reflect.DeepEqual(client.requests[0], want) || client.intents[0] != "" {
					t.Errorf("fallback applied an update: requests=%s want=%s intents=%v", numberHookJSON(t, client.requests), numberHookJSON(t, want), client.intents)
				}
				root.Close()
				var messages []string
				var exits []int
				for _, event := range collect() {
					if warning, ok := event.Data.(events.WarningData); ok && warning.Source == string(diagnostic.SourceHook) {
						messages = append(messages, warning.Message)
					}
					if end, ok := event.Data.(events.HookEndData); ok && end.Event == "PreToolUse" {
						exits = append(exits, end.ExitCode)
					}
				}
				if !reflect.DeepEqual(exits, []int{0}) {
					t.Errorf("real hook exit dispositions=%v", exits)
				}
				// This is the test-supplied raw protocol payload, not error copy.
				if control.fallback && !reflect.DeepEqual(messages, []string{output}) {
					t.Errorf("fallback changed original hook stdout bytes: got=%q want=%q", messages, output)
				} else if !control.fallback && len(messages) != 0 {
					t.Errorf("ignored nonobject update became plain output: %q", messages)
				}
			})
		}
	}
}

func TestManagerQuestionSelectedExponentDecoding(t *testing.T) {
	t.Parallel()
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	client := &managerQuestionClient{}
	root.SetHubClient(client)
	for _, name := range []string{"delegate_send", "job_status"} {
		keys := []string{"expected_ask_revision"}
		if name == "job_status" {
			keys = append(keys, "offset", "limit")
		}
		for _, key := range keys {
			for _, number := range []json.Number{"1e400", "-1e400", "1e-400"} {
				t.Run(name+"/"+key+"/"+number.String(), func(t *testing.T) {
					call, _ := numberHookOriginalCall(t, name)
					var args map[string]any
					if err := json.Unmarshal(call.Arguments, &args); err != nil {
						t.Fatal(err)
					}
					fields := args
					if name == "job_status" {
						fields = args["hub"].(map[string]any)
					}
					fields[key] = number
					call.Arguments = []byte(numberHookJSON(t, args))
					registered := root.reg.Get(name)
					var decoded map[string]any
					if err := registered.UnmarshalArguments(call.Arguments, &decoded); err != nil {
						t.Fatalf("selected number failed before schema/typed validation: %v", err)
					}
					fields = decoded
					if name == "job_status" {
						fields = decoded["hub"].(map[string]any)
					}
					if fields[key] != number {
						t.Errorf("selected numeric token=%#v, want %#v", fields[key], number)
					}
					_, err := registered.Exec(t.Context(), root.currentEnv(), decoded)
					var wire appwire.WireError
					if !errors.As(err, &wire) || wire.Code != appwire.CodeInvalidParams {
						t.Errorf("typed executor did not refuse selected number: %T, %v", err, err)
					}
					result := root.reg.ExecuteCall(t.Context(), root.currentEnv(), call)
					if !result.IsError {
						t.Errorf("registry executed invalid selected number: %+v", result)
					}
					for _, repair := range []bool{false, true} {
						input := call
						if repair {
							input.Arguments = input.Arguments[:len(input.Arguments)-1]
						}
						prepared := toolexec.PrepareToolCall(input, registered, []string{name}, name, "communicate", "")
						if prepared.PrevalErr == "" {
							result := root.reg.ExecutePreparedCall(t.Context(), root.currentEnv(), prepared.Call)
							if !result.IsError {
								t.Errorf("prepared invalid selected number executed, JSON repair=%v: %+v", repair, result)
							}
						}
					}
					if len(client.requests) != 0 {
						t.Fatalf("invalid selected number forwarded: %s", numberHookJSON(t, client.requests))
					}
				})
			}
		}
	}
}

// TestHookInput_SubagentIdentity proves hookInput reports a truthful subagent
// identity through the real spawn path: the child session id and the agent type
// the spawn resolved, with the root session reporting neither. Driving
// prepareSubagentRun (rather than assigning the spawn fields by hand) is what
// exercises the agent-type computation in prepareSubagentRunFromSelection.
func TestHookInput_SubagentIdentity(t *testing.T) {
	parent := newSession(t)
	if in := parent.hookInput(plugin.HookStop); in.AgentID != "" || in.AgentType != "" {
		t.Errorf("root identity must be empty, got %q/%q", in.AgentID, in.AgentType)
	}

	// An unnamed spawn is the default subagent, so its agent_type is the
	// resolved name "subagent" — never empty and never the "default" sentinel.
	prepared, err := prepareSubagentRunForTest(parent, "", parent.currentEnv().WorkingDirectory())
	if err != nil {
		t.Fatalf("prepare a subagent run: %v", err)
	}
	defer prepared.disposeUnadopted()

	in := prepared.sub.sess.hookInput(plugin.HookStop)
	if in.AgentID != prepared.sub.sess.ID() {
		t.Errorf("AgentID = %q, want %q", in.AgentID, prepared.sub.sess.ID())
	}
	if in.AgentType != "subagent" {
		t.Errorf("AgentType = %q, want subagent", in.AgentType)
	}
}

// TestHookInput_PluginAgentIdentity proves a spawn that names a plugin agent
// reports the plugin-scoped catalog key, the same value a matcher targets.
func TestHookInput_PluginAgentIdentity(t *testing.T) {
	parent := newSession(t)
	parent.plugins.agents["toolsmith:toolsmith"] = plugin.Agent{
		Name:         "toolsmith",
		PluginName:   "toolsmith",
		SystemPrompt: "you are a toolsmith",
	}

	prepared, err := prepareSubagentRunForTest(parent, "toolsmith:toolsmith", parent.currentEnv().WorkingDirectory())
	if err != nil {
		t.Fatalf("prepare a subagent run: %v", err)
	}
	defer prepared.disposeUnadopted()

	if got := prepared.sub.sess.hookInput(plugin.HookStop).AgentType; got != "toolsmith:toolsmith" {
		t.Errorf("AgentType = %q, want toolsmith:toolsmith", got)
	}
}

func TestSubagentHookAgentType(t *testing.T) {
	cases := []struct{ requested, name, want string }{
		{"toolsmith:toolsmith", "toolsmith", "toolsmith:toolsmith"},
		{"", "subagent", "subagent"},
		{"default", "subagent", "subagent"},
		{"  ", "subagent", "subagent"},
		// A legacy frozen descriptor and an unnamed plugin agent can both carry
		// an empty agent name; the type must still never be empty inside a
		// subagent.
		{"", "", "subagent"},
		{"default", "", "subagent"},
	}
	for _, c := range cases {
		if got := subagentHookAgentType(c.requested, c.name); got != c.want {
			t.Errorf("subagentHookAgentType(%q,%q) = %q, want %q", c.requested, c.name, got, c.want)
		}
	}
}

// prepareSubagentRunForTest runs the same selection-then-prepare path a
// delegate spawn takes, which is what exercises the agent-type computation in
// prepareSubagentRunFromSelection. Main deleted the Session.prepareSubagentRun
// convenience wrapper, so the two steps are joined here.
func prepareSubagentRunForTest(parent *Session, agentType, workingDir string) (*preparedSubagentRun, error) {
	selection, err := parent.selectSubagentModel(context.Background(), "", agentType)
	if err != nil {
		return nil, err
	}
	return parent.prepareSubagentRunFromSelection(
		context.Background(), "task", workingDir, 0, agentType, "", nil, nil, selection, nil, nil,
	)
}

// hookRunnerSession builds the canonical test session with a direct hook
// runner, so a hook fires without loading a plugin, and starts draining its
// event stream.
func hookRunnerSession(t *testing.T, runner *hooks.Runner, opts ...sessionOpt) *Session {
	t.Helper()
	sess := newSession(t, opts...)
	sess.hookRunner = runner
	drainSessionEvents(sess)
	return sess
}

// decodeHookCapture reads every JSON line a hook capture file holds, in order.
func decodeHookCapture(t *testing.T, path string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("read hook capture %s: %v", path, err)
	}
	var out []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var decoded map[string]any
		if err := json.Unmarshal([]byte(line), &decoded); err != nil {
			t.Fatalf("decode hook input %q: %v", line, err)
		}
		out = append(out, decoded)
	}
	return out
}

// appendStdinHook returns a command that copies its stdin (the hook input JSON)
// to path, one JSON object per line.
func appendStdinHook(path string) string {
	return "cat >> " + shellquote.Literal(path) + "; echo >> " + shellquote.Literal(path)
}

// TestStop_HookInputFields proves Stop carries stop_hook_active (false first,
// true after a block) and last_assistant_message equal to the delivered reply.
func TestStop_HookInputFields(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	capture := filepath.Join(dir, "stop-input.jsonl")
	readTarget := filepath.Join(dir, "read-me.txt")
	if err := os.WriteFile(readTarget, []byte("contents"), 0o644); err != nil {
		t.Fatalf("write read target: %v", err)
	}
	// The hook records every dispatch and blocks, so the turn never finishes and
	// the next explicit dispatch in the test is a continuation of the same turn.
	runner := hooks.NewRunner(nil, "")
	runner.Add(plugin.HookStop, plugin.RegisteredHook{
		Matcher: "*", Type: "command", Timeout: 5,
		Command: appendStdinHook(capture) + `; printf '%s' '{"decision":"block","reason":"keep going"}'`,
	})
	sess := hookRunnerSession(t, runner, withDir(dir))

	dispatch := func(reply string) bool {
		t.Helper()
		sess.mu.Lock()
		sess.state = SessionProcessing
		sess.comm = communicateResult{phase: commBoundarySettled, reply: reply}
		sess.mu.Unlock()
		done, text, err := sess.deliverIfCommunicated(context.Background(), false)
		if err != nil {
			t.Fatalf("deliverIfCommunicated(%q): %v", reply, err)
		}
		if done {
			t.Fatalf("a blocking Stop hook must not finish the turn (reply %q)", reply)
		}
		if text != "" {
			t.Fatalf("a blocked boundary must return no reply, got %q", text)
		}
		return done
	}

	dispatch("first reply")
	dispatch("second reply")

	// A tool call clears the flag: the continuation a Stop block started is over.
	if res := sess.execTool(context.Background(), llm.ToolCallData{
		ID:        "stop-flag-clear",
		Name:      "read_file",
		Arguments: json.RawMessage(`{"file_path":` + strconvQuote(readTarget) + `}`),
	}, ""); res.IsError {
		t.Fatalf("read_file failed: %s", res.FullOutput)
	}
	dispatch("third reply")

	captured := decodeHookCapture(t, capture)
	if len(captured) != 3 {
		t.Fatalf("Stop hook ran %d time(s), want 3: %+v", len(captured), captured)
	}
	wantActive := []bool{false, true, false}
	wantMessage := []string{"first reply", "second reply", "third reply"}
	for i, got := range captured {
		active, present := got["stop_hook_active"].(bool)
		if !present || active != wantActive[i] {
			t.Errorf("dispatch %d stop_hook_active = %v (present=%v), want %v", i, got["stop_hook_active"], present, wantActive[i])
		}
		if msg, _ := got["last_assistant_message"].(string); msg != wantMessage[i] {
			t.Errorf("dispatch %d last_assistant_message = %q, want %q", i, msg, wantMessage[i])
		}
	}
}

// TestStop_CancelledCallKeepsStopHookActive proves a call that never ran does not
// clear the flag: the close that skips the tool happens after "after_pre_hook",
// and the clear must sit past the closing check, at the call that dispatches.
// Moving the clear back above the check fails this test.
func TestStop_CancelledCallKeepsStopHookActive(t *testing.T) {
	t.Parallel()
	var sess *Session
	sess = newSession(t, withDir(t.TempDir()), withConfig(SessionConfig{
		testOnly: testConfig{
			skipGitSnapshot: true,
			execToolCheckpoint: func(name string) {
				if name != "after_pre_hook" {
					return
				}
				// The session starts closing between the pre-hook and dispatch, so
				// the call is skipped without ever running the tool.
				sess.mu.Lock()
				sess.closing = true
				sess.mu.Unlock()
			},
		},
	}))
	sess.registerTool("probe", "probe", map[string]any{"type": "object"},
		func(context.Context, any) (any, error) { return "ran", nil })
	sess.stopHookActive.Store(true)

	res := sess.execTool(context.Background(), llm.ToolCallData{ID: "cancelled", Name: "probe", Arguments: json.RawMessage(`{}`)}, "")
	if !res.IsError {
		t.Fatalf("a closing session must skip the call: %+v", res)
	}
	// A skipped call is an error result with a reason; the exact diagnostic is
	// production copy.
	if !res.IsError || strings.TrimSpace(res.Output) == "" {
		t.Fatalf("skipped call output = %q, want the skipped-tool result", res.Output)
	}
	if !sess.stopHookActive.Load() {
		t.Fatal("a call that never ran cleared stop_hook_active: the Stop hook's work is still undone")
	}
	sess.Close()
}

// TestStop_StopHookActiveResetsWithTheTurn proves stop_hook_active is per TURN,
// not per process: a turn whose Stop hook blocked leaves the flag set, and the
// next turn's first Stop dispatch must still report false. Removing the
// turn-start reset fails this test.
func TestStop_StopHookActiveResetsWithTheTurn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	capture := filepath.Join(dir, "stop-input.jsonl")
	// The hook records every dispatch and blocks only while the marker exists,
	// so turn one's boundary blocks and turn two's does not.
	marker := filepath.Join(dir, "block-turn-one")
	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		t.Fatalf("write block marker: %v", err)
	}
	runner := hooks.NewRunner(nil, "")
	runner.Add(plugin.HookStop, plugin.RegisteredHook{
		Matcher: "*", Type: "command", Timeout: 5,
		Command: appendStdinHook(capture) +
			"; if [ -e " + shellquote.Literal(marker) + ` ]; then printf '%s' '{"decision":"block","reason":"keep going"}'; fi`,
	})
	// The second turn's first model call observes the flag. A tool call would
	// clear it before the Stop dispatch, so the model call is the only point in
	// a turn that can prove the TURN-START reset and nothing else.
	var flagAtSecondTurnStart *bool
	var sess *Session
	sess = hookRunnerSession(t, runner, withDir(dir), withSteps(
		func(llm.Request) llm.Response {
			active := sess.stopHookActive.Load()
			flagAtSecondTurnStart = &active
			return agenttest.ToolCallResponse(communicateCall("c1", "turn two reply"))
		},
	))

	// Turn one ends with a Stop block, so its flag is set when the turn returns.
	sess.mu.Lock()
	sess.state = SessionProcessing
	sess.comm = communicateResult{phase: commBoundarySettled, reply: "turn one reply"}
	sess.mu.Unlock()
	if done, _, err := sess.deliverIfCommunicated(context.Background(), false); err != nil || done {
		t.Fatalf("turn one boundary = done %v, err %v; want a blocked (not done) boundary", done, err)
	}
	if !sess.stopHookActive.Load() {
		t.Fatal("setup: the Stop block did not set stopHookActive")
	}

	// Turn two starts through the real turn-start path, which is what must
	// clear it. It runs one scripted turn, then dispatches Stop again.
	before := len(decodeHookCapture(t, capture))
	if err := os.Remove(marker); err != nil {
		t.Fatalf("remove block marker: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if out, err := sess.ProcessInput(ctx, "second turn", nil); err != nil {
		t.Fatalf("turn two: %v", err)
	} else if strings.TrimSpace(out) != "turn two reply" {
		t.Fatalf("turn two delivered %q, want its communicate reply", out)
	}

	if flagAtSecondTurnStart == nil {
		t.Fatal("turn two never reached its model call")
	}
	if *flagAtSecondTurnStart {
		t.Fatal("the second turn's first model call saw stop_hook_active still set; the per-turn reset did not run")
	}

	captured := decodeHookCapture(t, capture)
	if len(captured) <= before {
		t.Fatalf("turn two dispatched no Stop hook: %d line(s), %d before", len(captured), before)
	}
	active, present := captured[before]["stop_hook_active"].(bool)
	if !present || active {
		t.Fatalf("the next turn's first dispatch stop_hook_active = %v (present=%v), want false", captured[before]["stop_hook_active"], present)
	}
	if msg, _ := captured[before]["last_assistant_message"].(string); msg != "turn two reply" {
		t.Errorf("last_assistant_message = %q, want the second turn's reply", msg)
	}
}

// strconvQuote renders s as a JSON string literal for RawMessage arguments.
func strconvQuote(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// TestSubagentStop_MatchesAgentTypeAndCarriesClosingText proves the agent-type
// matcher and that last_assistant_message is the child's last assistant turn,
// not the delivered report.
func TestSubagentStop_MatchesAgentTypeAndCarriesClosingText(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	capture := filepath.Join(dir, "subagent-stop-input.jsonl")
	agentMatched := filepath.Join(dir, "subagent-matched")
	otherMatched := filepath.Join(dir, "other-matched")

	child := newSession(t, withSteps(func(llm.Request) llm.Response { return agenttest.FinalResponse("ok") }))
	child.mu.Lock()
	child.history = append(child.history, schema.NewTurn(schema.TurnAssistant, llm.Assistant("the child's closing text")))
	child.mu.Unlock()

	runner := hooks.NewRunner(nil, "")
	runner.Add(plugin.HookSubagentStop, plugin.RegisteredHook{
		Matcher: "subagent", Type: "command", Timeout: 5,
		Command: appendStdinHook(capture) + "; touch " + shellquote.Literal(agentMatched),
	})
	runner.Add(plugin.HookSubagentStop, plugin.RegisteredHook{
		Matcher: "other-agent", Type: "command", Timeout: 5,
		Command: "touch " + shellquote.Literal(otherMatched),
	})
	child.hookRunner = runner

	sub := &subagent{id: child.id, sess: child, status: SubagentRunning}
	res, err := sub.runSubagentStopHook(context.Background(), "the delivered report", nil, nil)
	if err != nil {
		t.Fatalf("runSubagentStopHook: %v", err)
	}
	if res != "the delivered report" {
		t.Fatalf("result = %q, want the delivered report unchanged", res)
	}

	if _, err := os.Stat(agentMatched); err != nil {
		t.Fatalf("an agent_type-matched SubagentStop hook did not fire: %v", err)
	}
	if _, err := os.Stat(otherMatched); !os.IsNotExist(err) {
		t.Fatalf("a hook matched on another agent type fired; stat err = %v", err)
	}

	captured := decodeHookCapture(t, capture)
	if len(captured) != 1 {
		t.Fatalf("SubagentStop hook ran %d time(s), want 1", len(captured))
	}
	got := captured[0]
	if got["agent_type"] != "subagent" {
		t.Errorf("agent_type = %v, want subagent", got["agent_type"])
	}
	if msg, _ := got["last_assistant_message"].(string); msg != "the child's closing text" {
		t.Errorf("last_assistant_message = %q, want the child's last assistant turn", msg)
	}
	active, present := got["stop_hook_active"].(bool)
	if !present || active {
		t.Errorf("stop_hook_active = %v (present=%v), want false at the run's first dispatch", got["stop_hook_active"], present)
	}
}

// TestSessionEnd_ReasonVocabulary proves a clear close sends "clear" and a plain
// close sends "other", and a hook matcher for each fires only on its own.
func TestSessionEnd_ReasonVocabulary(t *testing.T) {
	t.Parallel()

	// closeWith builds a session carrying one SessionEnd hook per reason, each
	// writing its own marker and stdin capture, and returns what fired.
	closeWith := func(reason string, closeFn func(*Session)) (clearFired, otherFired bool, captured []map[string]any) {
		dir := t.TempDir()
		capture := filepath.Join(dir, "session-end-input.jsonl")
		clearMarker := filepath.Join(dir, "clear-matched")
		otherMarker := filepath.Join(dir, "other-matched")
		runner := hooks.NewRunner(nil, "")
		// The capture hook matches every reason so the test can read the reason
		// each close actually sent; the two markers prove the matcher itself.
		runner.Add(plugin.HookSessionEnd, plugin.RegisteredHook{
			Matcher: "*", Type: "command", Timeout: 5,
			Command: appendStdinHook(capture),
		})
		runner.Add(plugin.HookSessionEnd, plugin.RegisteredHook{
			Matcher: "clear", Type: "command", Timeout: 5,
			Command: "touch " + shellquote.Literal(clearMarker),
		})
		runner.Add(plugin.HookSessionEnd, plugin.RegisteredHook{
			Matcher: "other", Type: "command", Timeout: 5,
			Command: "touch " + shellquote.Literal(otherMarker),
		})
		sess := hookRunnerSession(t, runner)
		if reason == "" {
			closeFn(sess)
		} else {
			sess.CloseWithReason(reason)
		}
		_, clearErr := os.Stat(clearMarker)
		_, otherErr := os.Stat(otherMarker)
		return clearErr == nil, otherErr == nil, decodeHookCapture(t, capture)
	}

	clearFired, otherFired, captured := closeWith("clear", func(s *Session) { s.CloseWithReason("clear") })
	if !clearFired || otherFired {
		t.Fatalf("a clear close fired clear=%v other=%v, want only clear", clearFired, otherFired)
	}
	if len(captured) != 1 {
		t.Fatalf("SessionEnd ran %d time(s) for a clear close, want 1", len(captured))
	}
	if got, _ := captured[0]["reason"].(string); got != "clear" {
		t.Errorf("reason = %q, want clear", got)
	}

	plainFiredClear, plainFiredOther, plainCaptured := closeWith("", func(s *Session) { s.Close() })
	if plainFiredClear || !plainFiredOther {
		t.Fatalf("a plain close fired clear=%v other=%v, want only other", plainFiredClear, plainFiredOther)
	}
	if len(plainCaptured) != 1 {
		t.Fatalf("SessionEnd ran %d time(s) for a plain close, want 1", len(plainCaptured))
	}
	if got, _ := plainCaptured[0]["reason"].(string); got != "other" {
		t.Errorf("reason = %q, want other", got)
	}
}

// TestSessionEnd_RetirementRunsNoHook proves a retirement close skips SessionEnd
// hooks entirely. Retirement retires a runtime inside a live session (a resumed
// session's previous incarnation, a delegate being reclaimed), not an end of the
// session the hook describes; Claude's SessionEnd would be a lie there. The
// marker file must never appear.
func TestSessionEnd_RetirementRunsNoHook(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	marker := filepath.Join(dir, "session-end-fired")
	stdin := filepath.Join(dir, "session-end-input.jsonl")
	runner := hooks.NewRunner(nil, "")
	// Two hooks: a marker that must never appear, and a capture that says what
	// (if anything) ran.
	runner.Add(plugin.HookSessionEnd, plugin.RegisteredHook{
		Matcher: "*", Type: "command", Timeout: 5,
		Command: "touch " + shellquote.Literal(marker),
	})
	runner.Add(plugin.HookSessionEnd, plugin.RegisteredHook{
		Matcher: "*", Type: "command", Timeout: 5,
		Command: appendStdinHook(stdin),
	})
	sess := hookRunnerSession(t, runner, withDir(dir))

	if err := sess.releaseRuntime(context.Background(), closeOptions{}, releaseRetirement); err != nil {
		t.Fatalf("releaseRuntime(releaseRetirement): %v", err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a retirement close fired the SessionEnd hook")
	}
	if got := decodeHookCapture(t, stdin); len(got) != 0 {
		t.Fatalf("a retirement close ran SessionEnd %d time(s): %+v", len(got), got)
	}
	sess.Close()
}

// TestNotification_CarriesTypeAndTitle proves a diagnostic warning fires the
// "warning"-matched hook with notification_type present, and an
// "idle_prompt"-matched hook does not fire.
func TestNotification_CarriesTypeAndTitle(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	capture := filepath.Join(dir, "notification-input.jsonl")
	idleMatched := filepath.Join(dir, "idle-prompt-matched")
	runner := hooks.NewRunner(nil, "")
	runner.Add(plugin.HookNotification, plugin.RegisteredHook{
		Matcher: "warning", Type: "command", Timeout: 5,
		Command: appendStdinHook(capture),
	})
	runner.Add(plugin.HookNotification, plugin.RegisteredHook{
		Matcher: "idle_prompt", Type: "command", Timeout: 5,
		Command: "touch " + shellquote.Literal(idleMatched),
	})
	sess := hookRunnerSession(t, runner)

	sess.emit(events.WarningData{
		Source:  "evener",
		Title:   "Context warning",
		Message: "the context window is filling up",
	})

	if _, err := os.Stat(idleMatched); !os.IsNotExist(err) {
		t.Fatalf("an idle_prompt-matched Notification hook fired for a warning; stat err = %v", err)
	}
	captured := decodeHookCapture(t, capture)
	if len(captured) != 1 {
		t.Fatalf("warning-matched Notification hook ran %d time(s), want 1", len(captured))
	}
	if got := captured[0]["notification_type"]; got != "warning" {
		t.Errorf("notification_type = %v, want warning", got)
	}
	if got := captured[0]["title"]; got != "Context warning" {
		t.Errorf("title = %v, want the warning's title", got)
	}
}

// sessionEndReasonProbe closes one session through the daemon's shutdown path
// (CloseForShutdown) and reports which reason hooks fired and what reason the
// hook input carried.
func sessionEndReasonProbe(t *testing.T, seed func(*Session)) (promptExit, other bool, captured []map[string]any) {
	t.Helper()
	dir := t.TempDir()
	stdin := filepath.Join(dir, "session-end-input.jsonl")
	promptMarker := filepath.Join(dir, "prompt-input-exit-matched")
	otherMarker := filepath.Join(dir, "other-matched")
	runner := hooks.NewRunner(nil, "")
	runner.Add(plugin.HookSessionEnd, plugin.RegisteredHook{
		Matcher: "*", Type: "command", Timeout: 5,
		Command: appendStdinHook(stdin),
	})
	runner.Add(plugin.HookSessionEnd, plugin.RegisteredHook{
		Matcher: "prompt_input_exit", Type: "command", Timeout: 5,
		Command: "touch " + shellquote.Literal(promptMarker),
	})
	runner.Add(plugin.HookSessionEnd, plugin.RegisteredHook{
		Matcher: "other", Type: "command", Timeout: 5,
		Command: "touch " + shellquote.Literal(otherMarker),
	})
	sess := hookRunnerSession(t, runner)
	if seed != nil {
		seed(sess)
	}
	sess.CloseForShutdown()
	_, promptErr := os.Stat(promptMarker)
	_, otherErr := os.Stat(otherMarker)
	return promptErr == nil, otherErr == nil, decodeHookCapture(t, stdin)
}

// TestSessionEnd_PromptInputExitNeedsAnIdleShutdown proves Claude's
// prompt_input_exit is only claimed where evener can prove it: the daemon's
// shutdown close of an idle session. An idle shutdown fires the
// prompt_input_exit hook and not the other hook. So does a shutdown with a
// question on screen: a pending ask IS prompt input, so it is the most literal
// case rather than in-flight work. A shutdown with real work in flight (a
// running job, or a turn killed mid-stream) fires the other hook and not the
// prompt_input_exit one, because the user did not exit a prompt — the session
// died under work.
func TestSessionEnd_PromptInputExitNeedsAnIdleShutdown(t *testing.T) {
	t.Parallel()

	t.Run("idle", func(t *testing.T) {
		promptExit, other, captured := sessionEndReasonProbe(t, nil)
		if !promptExit || other {
			t.Fatalf("an idle shutdown fired prompt_input_exit=%v other=%v, want only prompt_input_exit", promptExit, other)
		}
		if len(captured) != 1 {
			t.Fatalf("SessionEnd ran %d time(s), want 1", len(captured))
		}
		if got, _ := captured[0]["reason"].(string); got != "prompt_input_exit" {
			t.Errorf("reason = %q, want prompt_input_exit", got)
		}
	})

	t.Run("pending ask", func(t *testing.T) {
		promptExit, other, captured := sessionEndReasonProbe(t, func(s *Session) {
			s.mu.Lock()
			s.questions.Replace([]admission.AskQuestion{{Question: "which database?"}})
			s.syncIdleBlockedLocked()
			s.mu.Unlock()
		})
		if !promptExit || other {
			t.Fatalf("a shutdown with a question on screen fired prompt_input_exit=%v other=%v, want only prompt_input_exit", promptExit, other)
		}
		if len(captured) != 1 {
			t.Fatalf("SessionEnd ran %d time(s), want 1", len(captured))
		}
		if got, _ := captured[0]["reason"].(string); got != "prompt_input_exit" {
			t.Errorf("reason = %q, want prompt_input_exit", got)
		}
	})

	t.Run("running job", func(t *testing.T) {
		promptExit, other, captured := sessionEndReasonProbe(t, func(s *Session) {
			// A zero grace keeps the close's own wait from spending its window;
			// the assertion is about the reason sampled before teardown.
			s.jobManager.closeGrace = 0
			if _, err := s.jobManager.createShell(createShellOpts{Command: "sleep 30"}); err != nil {
				t.Fatalf("create running job: %v", err)
			}
		})
		if promptExit || !other {
			t.Fatalf("a shutdown with a running job fired prompt_input_exit=%v other=%v, want only other", promptExit, other)
		}
		if len(captured) != 1 {
			t.Fatalf("SessionEnd ran %d time(s), want 1", len(captured))
		}
		if got, _ := captured[0]["reason"].(string); got != "other" {
			t.Errorf("reason = %q, want other", got)
		}
	})

	// A turn killed mid-stream settles itself to SessionIdle and clears its
	// pending ask (the interrupt branch), so a shutdown after it looks idle
	// unless the interrupt is recorded. Without that marker this subtest fires
	// prompt_input_exit for a user who killed a working session.
	t.Run("interrupted turn", func(t *testing.T) {
		promptExit, other, captured := sessionEndReasonProbe(t, func(s *Session) {
			// A blocking job stands in for the shutdown: the turn is cancelled
			// the way a SIGTERM cancels it, and ProcessInput settles idle.
			trigger := llm.ToolCallData{ID: "interrupt1", Name: "trigger_interrupt", Arguments: json.RawMessage(`{}`), Type: "function"}
			f := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.ToolCallResponse(trigger) })
			s.client.Register(f)

			ctx, cancel := context.WithCancel(context.Background())
			s.registerTool("trigger_interrupt", "cancels the test's ProcessInput context mid-turn",
				map[string]any{"type": "object", "properties": map[string]any{}},
				func(context.Context, any) (any, error) {
					cancel()
					return "cancelling", nil
				})
			if _, err := s.ProcessInput(ctx, "do a long turn", nil); !errors.Is(err, context.Canceled) {
				t.Fatalf("ProcessInput err = %v, want context.Canceled", err)
			}
			if got := s.State(); got != SessionIdle {
				t.Fatalf("state after interrupt = %q, want %q (the settle that hides the interrupt)", got, SessionIdle)
			}
		})
		if promptExit || !other {
			t.Fatalf("a shutdown after an interrupted turn fired prompt_input_exit=%v other=%v, want only other", promptExit, other)
		}
		if len(captured) != 1 {
			t.Fatalf("SessionEnd ran %d time(s), want 1", len(captured))
		}
		if got, _ := captured[0]["reason"].(string); got != "other" {
			t.Errorf("reason = %q, want other", got)
		}
	})
}

// useSkillCall builds a tool call to the use_skill tool.
func useSkillCall(id, skillName string) llm.ToolCallData {
	args, _ := json.Marshal(map[string]string{"skill_name": skillName})
	return llm.ToolCallData{
		ID:        id,
		Name:      "use_skill",
		Arguments: args,
		Type:      "function",
	}
}

func TestBuildPromptDataHasUseSkillTracksCallableDefinitions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		keep   []string
		legacy bool
		want   bool
	}{
		{name: "legacy uninitialized cache", legacy: true},
		{name: "empty final cache"},
		{name: "restricted final cache", keep: []string{"read_file"}},
		{name: "callable final cache", keep: []string{"use_skill"}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestSession(t)
			if tc.legacy {
				// A pre-cache/legacy session has no final definitions. This is the
				// only direct assignment here; the other cases exercise the real
				// registry restriction and rebuildToolDefsCache lifecycle below.
				s.toolAdvert = s.toolAdvert.Cleared()
			} else {
				rebuildPromptToolCacheForTest(s, tc.keep...)
			}
			data, _ := s.buildPromptData(s.currentEnv())
			if got := data.HasUseSkill; got != tc.want {
				t.Fatalf("HasUseSkill = %v, want %v", got, tc.want)
			}
		})
	}
}

// rebuildPromptToolCacheForTest models the production final-tool restriction
// boundary: restrict the initialized registry, then rebuild the cached provider
// definitions that are sent to the model. HasUseSkill must follow this cache,
// not the profile's larger initial definition set.
func rebuildPromptToolCacheForTest(s *Session, keep ...string) {
	allowed := make(map[string]bool, len(keep))
	for _, name := range keep {
		allowed[name] = true
	}
	for name := range s.reg.RegisteredNames() {
		if !allowed[name] {
			s.reg.Remove(name)
		}
	}
	s.rebuildToolDefsCache()
}

func newUseSkillSession(t *testing.T, root, name string) (*Session, *fakeAdapter) {
	t.Helper()
	adapter := newFakeAdapter("anthropic", func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(useSkillCall("s1", name))
	}, func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(communicateCall("c1", "done"))
	})
	client := llm.NewClient()
	client.Register(adapter)
	sess := newSession(t, withClient(client), withProfile(newAnthropicProfile("claude-test")), withDir(root), withConfig(SessionConfig{}))
	return sess, adapter
}

func TestUseSkill_ReturnsBody(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)
	writeSkillMD(t, root, "greet", "---\nname: greet\ndescription: \"Greeting skill\"\n---\nGreet people warmly.\n")

	sess, f := newUseSkillSession(t, root, "greet")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := sess.ProcessInput(ctx, "greet Jesse", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()

	// Verify the use_skill tool result was returned in the conversation.
	// The fakeAdapter captures requests; the second request should include
	// a tool result containing the skill body.
	reqs := f.Requests()
	if len(reqs) < 2 {
		t.Fatalf("expected at least 2 requests, got %d", len(reqs))
	}

	// Look for "Greet people warmly" in the second request's messages (tool result).
	found := false
	for _, msg := range reqs[1].Messages {
		for _, part := range msg.Content {
			if part.Kind == llm.ContentToolResult {
				content, _ := part.ToolResult.Content.(string)
				if strings.Contains(content, "Greet people warmly") {
					found = true
				}
			}
		}
	}
	if !found {
		t.Fatalf("expected skill body 'Greet people warmly' in tool result of second request")
	}
}

func TestUseSkill_InlineMentionPreservesUserInput(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)
	writeSkillMD(t, root, "greet", "---\nname: greet\ndescription: \"Greeting skill\"\n---\nGreet people warmly.\n")

	input := "Please use /greet for Jesse"
	skillBody := "Greet people warmly."
	sess, adapter := newUseSkillSession(t, root, "greet")
	collect := drainEvents(sess)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, input, nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()
	eventsSeen := collect()

	var userInputs []string
	for _, ev := range eventsSeen {
		if ev.Kind != events.EventUserInput {
			continue
		}
		data, ok := ev.Data.(events.UserInputData)
		if ok {
			userInputs = append(userInputs, data.Text)
		}
	}
	if len(userInputs) != 1 || userInputs[0] != input {
		t.Fatalf("user input events = %q, want complete sentence %q", userInputs, input)
	}
	if strings.Contains(userInputs[0], "Greet people warmly.") {
		t.Fatal("inline mention expanded the skill body before the model turn")
	}

	requests := adapter.Requests()
	if len(requests) < 2 {
		t.Fatalf("expected tool follow-up request, got %d requests", len(requests))
	}
	requestUserTexts := userMessageTexts(requests[0])
	if len(requestUserTexts) == 0 || requestUserTexts[len(requestUserTexts)-1] != input {
		t.Fatalf("provider user messages = %q, want final message exactly %q", requestUserTexts, input)
	}
	if strings.Contains(requestUserTexts[len(requestUserTexts)-1], skillBody) {
		t.Fatal("provider request expanded the inline skill body before the model turn")
	}

	foundSkillBody := false
	for _, msg := range requests[1].Messages {
		for _, part := range msg.Content {
			if part.Kind != llm.ContentToolResult {
				continue
			}
			content, _ := part.ToolResult.Content.(string)
			if strings.Contains(content, "Greet people warmly.") {
				foundSkillBody = true
			}
		}
	}
	if !foundSkillBody {
		t.Fatal("scripted inline use_skill call did not return the skill body")
	}
}

func TestStandaloneSkillActivationUsesCanonicalPluginName(t *testing.T) {
	s := newTestSession(t)
	s.skills.SetDiscovery(skill.Catalog{Entries: map[string]skill.Descriptor{
		"plugin:simplify": {CatalogName: "plugin:simplify", Controls: skill.InvocationControls{UserInvocable: true}, Meta: skill.SkillMeta{Name: "simplify", SkillFile: writeSkillBodyFile(t, "plugin steps")}},
	}}, nil)
	_ = drainSlashEvents(s)

	got := s.expandSlashCommand(context.Background(), "/plugin:simplify")
	if !got.Handled || got.Text != "/plugin:simplify" {
		t.Fatalf("expanded = %+v; want handled with the original input preserved", got)
	}
	// The activation event belongs to final dispatch admission; expansion
	// itself prepares the batch under the canonical plugin name.
	if got.Activations == nil || len(got.Activations.Items) != 1 {
		t.Fatalf("activations = %+v, want one prepared item", got.Activations)
	}
	item := got.Activations.Items[0]
	if item.Invocation.Name != "plugin:simplify" || item.Loaded.Body != "plugin steps" {
		t.Fatalf("prepared = %q/%q, want plugin:simplify with its body", item.Invocation.Name, item.Loaded.Body)
	}
	for _, ev := range drainSlashEvents(s) {
		if ev.Kind == events.EventSkillActivated {
			t.Fatal("expansion emitted a premature skill activation")
		}
	}
}

func TestUseSkill_NotFound_ReturnsError(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)
	// No skills directory — use_skill("nonexistent") should return error.

	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "anthropic"})

	sess := newSession(t, withClient(c), withProfile(newAnthropicProfile("claude-test")), withDir(root), withConfig(SessionConfig{}))
	defer sess.Close()

	res := sess.reg.ExecuteCall(context.Background(), sess.env, useSkillCall("s1", "nonexistent"))
	if !res.IsError {
		t.Fatalf("expected error for unknown skill, got: %s", res.Output)
	}
	if !strings.Contains(res.Output, "nonexistent") {
		t.Fatalf("error should mention skill name, got: %s", res.Output)
	}
}

func TestUseSkill_EmitsEvent(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)
	writeSkillMD(t, root, "deploy", "---\nname: deploy\ndescription: \"Deploy skill\"\n---\nDeploy instructions.\n")

	sess, _ := newUseSkillSession(t, root, "deploy")
	collect := drainEvents(sess)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := sess.ProcessInput(ctx, "deploy", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()
	evs := collect()

	var skillEvents []events.SessionEvent
	for _, ev := range evs {
		if ev.Kind == events.EventSkillActivated {
			skillEvents = append(skillEvents, ev)
		}
	}
	if len(skillEvents) != 1 {
		t.Fatalf("expected 1 SKILL_ACTIVATED event, got %d", len(skillEvents))
	}
	if d, ok := skillEvents[0].Data.(events.SkillActivatedData); !ok || d.Name != "deploy" {
		t.Fatalf("event name: got %+v want name %q", skillEvents[0].Data, "deploy")
	}
}

func TestUseSkill_SystemPromptContainsSkillList(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)
	writeSkillMD(t, root, "greet", "---\nname: greet\ndescription: \"Greeting skill\"\n---\nBody.\n")

	sess := newSession(t, withAdapter(&fakeAdapter{name: "anthropic"}), withProfile(newAnthropicProfile("claude-test")), withDir(root))

	data, _ := sess.buildPromptData(sess.currentEnv())
	if !slices.ContainsFunc(data.Skills, func(s skillEntry) bool {
		return s.CatalogNameOrName() == "greet" && s.Description == "Greeting skill"
	}) {
		t.Fatalf("prompt skills = %+v, want greet with its description", data.Skills)
	}
}

func TestOpenAI_SkillsSectionUsesUseSkill(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)
	writeSkillMD(t, root, "greet", "---\nname: greet\ndescription: \"Greeting skill\"\n---\nBody.\n")

	sess := newSession(t, withDir(root))

	data, _ := sess.buildPromptData(sess.currentEnv())
	if !data.HasUseSkill {
		t.Fatal("HasUseSkill = false, want true on the openai surface")
	}
	if !slices.ContainsFunc(data.Skills, func(s skillEntry) bool {
		return s.CatalogNameOrName() == "greet" && s.Description == "Greeting skill" &&
			strings.HasSuffix(s.SkillFile, filepath.Join("skills", "greet", "SKILL.md"))
	}) {
		t.Fatalf("prompt skills = %+v, want greet with its description and skill directory", data.Skills)
	}
}

func TestOpenAI_PluginSkillCatalogUsesNamespacedName(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)

	pluginDir := makePluginDir(t, "skill-plugin")
	skillDir := filepath.Join(pluginDir, "skills", "my-skill")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: my-skill\ndescription: \"Plugin skill\"\n---\nBody.\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	sess := newSession(t, withDir(root), withConfig(SessionConfig{
		PluginDirs:    []string{pluginDir},
		AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	}))

	data, _ := sess.buildPromptData(sess.currentEnv())
	if !slices.ContainsFunc(data.Skills, func(s skillEntry) bool { return s.CatalogNameOrName() == "skill-plugin:my-skill" }) {
		t.Fatalf("prompt skills = %+v, want the namespaced skill-plugin:my-skill", data.Skills)
	}
	if slices.ContainsFunc(data.Skills, func(s skillEntry) bool { return s.CatalogNameOrName() == "my-skill" }) {
		t.Fatalf("prompt skills = %+v, advertised the bare plugin skill name", data.Skills)
	}
	// The catalog must render the namespaced name: it is the key use_skill loads.
	prompt, warning, _ := sess.renderSystemPrompt(sess.currentEnv())
	if warning != "" {
		t.Fatalf("renderSystemPrompt warning: %s", warning)
	}
	if !strings.Contains(prompt, "skill-plugin:my-skill") {
		t.Fatal("rendered prompt lacks the namespaced catalog name skill-plugin:my-skill")
	}
}

func TestOpenAI_IncludesUseSkillTool(t *testing.T) {
	t.Parallel()
	p := NewOpenAIProfile("gpt-5.2")
	for _, td := range p.ToolDefinitions() {
		if td.Name == "use_skill" {
			return
		}
	}
	t.Fatal("OpenAI profile should include use_skill tool definition")
}

func TestOpenAIUseSkillToolExecutes(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)
	writeSkillMD(t, root, "greet", "---\nname: greet\ndescription: \"Greeting skill\"\n---\nUse greeting style.\n")

	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withDir(root), withConfig(SessionConfig{}))
	defer sess.Close()

	tool := sess.reg.Get("use_skill")
	if tool == nil {
		t.Fatal("OpenAI session registry missing use_skill executor")
	}

	result := sess.reg.ExecuteCall(context.Background(), execenv.NewLocalExecutionEnvironment(root), llm.ToolCallData{
		ID:        "call_use_skill",
		Name:      "use_skill",
		Arguments: json.RawMessage(`{"skill_name":"greet","intent":"test skill loading"}`),
		Type:      "function",
	})
	if result.IsError {
		t.Fatalf("use_skill returned error: %s", result.Output)
	}
	if !strings.Contains(result.Output, "Use greeting style.") {
		t.Fatalf("use_skill output missing skill body: %q", result.Output)
	}
}

// discoverProjectSkills returns the available skills Discover finds for env and
// extraDirs outside the bundled set, keyed by catalog name.
func discoverProjectSkills(t *testing.T, env execenv.ExecutionEnvironment, extraDirs ...string) map[string]skill.SkillMeta {
	t.Helper()
	out := map[string]skill.SkillMeta{}
	for name, d := range skill.Discover(env, skill.DiscoverOptions{ExtraDirs: extraDirs}).Entries {
		if d.Unavailable || d.Bundled {
			continue
		}
		out[name] = d.Meta
	}
	return out
}

func TestDiscover_NonGitDirectory(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)
	writeSkillMD(t, root, "greet", "---\nname: greet\ndescription: \"Greeting skill\"\n---\nBody.\n")

	// Verify discovery actually works at the filesystem level — the session
	// field test is in TestUseSkill_SystemPromptContainsSkillList above.
	// Also verify that a non-git directory (skill dir created manually) still works.
	nonGit := t.TempDir()
	writeSkillMD(t, nonGit, "manual", "---\nname: manual\ndescription: \"Manual skill\"\n---\nManual.\n")

	env := execenv.NewLocalExecutionEnvironment(nonGit)
	skills := discoverProjectSkills(t, env)
	if _, ok := skills["manual"]; !ok {
		t.Errorf("expected skill 'manual' discovered in non-git directory")
	}
}

func TestNewSessionAutomaticallyDiscoversUserSkill(t *testing.T) {
	user, project := newUserSkillProject(t)

	const body = "automatic user skill sentinel"
	writeSkillMD(t, user, "automatic-user", "---\nname: automatic-user\ndescription: automatic user skill\n---\n"+body+"\n")

	sess := newSkillDiscoverySession(t, project, SessionConfig{})

	if _, ok := sess.skills.Catalog().Entries["automatic-user"]; !ok {
		t.Fatal("automatic user skill was not discovered")
	}
	got := sess.expandSlashCommand(context.Background(), "/automatic-user")
	if !got.Handled || got.Activations == nil || len(got.Activations.Items) != 1 || !strings.Contains(got.Activations.Items[0].Loaded.Body, body) {
		t.Fatalf("slash skill expansion = %+v; want a handled activation with body %q", got, body)
	}
}

// TestNoUserSkillsEnvHidesUserAndPluginSkills pins the hermetic switch the
// tool-fluency harness sets: EVENER_NO_USER_SKILLS=1 drops the operator's home
// skills (~/.agents/skills), their user config skills, and installed plugins'
// skills, while bundled and project skills remain. Without it an eval round's
// catalog would depend on who runs it (#3227).
func TestNoUserSkillsEnvHidesUserAndPluginSkills(t *testing.T) {
	user, project := newUserSkillProject(t)
	t.Setenv(envvars.EVENERNoUserSkills.Name, "1")

	writeSkillMD(t, filepath.Join(os.Getenv("HOME"), ".agents"), "home-skill", "---\nname: home-skill\ndescription: home\n---\nHOME_BODY\n")
	writeSkillMD(t, user, "user-skill", "---\nname: user-skill\ndescription: user\n---\nUSER_BODY\n")
	writeSkillMD(t, project, "project-skill", "---\nname: project-skill\ndescription: project\n---\nPROJECT_BODY\n")

	pluginDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(pluginDir, ".claude-plugin"), 0o755); err != nil {
		t.Fatalf("MkdirAll plugin manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, ".claude-plugin", "plugin.json"), []byte(`{"name":"probe"}`), 0o644); err != nil {
		t.Fatalf("WriteFile plugin manifest: %v", err)
	}
	writeSkillMD(t, pluginDir, "plugin-skill", "---\nname: plugin-skill\ndescription: plugin\n---\nPLUGIN_BODY\n")

	sess := newSkillDiscoverySession(t, project, SessionConfig{PluginDirs: []string{pluginDir}})

	for _, hidden := range []string{"home-skill", "user-skill", "probe:plugin-skill"} {
		if _, ok := sess.skills.Catalog().Entries[hidden]; ok {
			t.Errorf("skill %q was discovered despite %s=1", hidden, envvars.EVENERNoUserSkills.Name)
		}
	}
	if _, ok := sess.skills.Catalog().Entries["project-skill"]; !ok {
		t.Error("project skill must remain discoverable")
	}
}

func TestConfiguredSkillDirShadowsAutomaticUserSkill(t *testing.T) {
	user, project := newUserSkillProject(t)

	writeSkillMD(t, user, "same-name", "---\nname: same-name\ndescription: user\n---\nuser body\n")

	extraDir := t.TempDir()
	writeSkillDirect(t, extraDir, "same-name", "---\nname: same-name\ndescription: configured\n---\nconfigured body\n")

	sess := newSkillDiscoverySession(t, project, SessionConfig{SkillsDirs: []string{extraDir}})

	if got := sess.skills.Catalog().Entries["same-name"].Meta.Description; got != "configured" {
		t.Fatalf("skill description = %q, want configured", got)
	}
}

func TestProjectSkillShadowsAutomaticUserSkill(t *testing.T) {
	user, project := newUserSkillProject(t)
	writeSkillMD(t, project, "same-name", "---\nname: same-name\ndescription: project\n---\nproject body\n")

	writeSkillMD(t, user, "same-name", "---\nname: same-name\ndescription: user\n---\nuser body\n")

	sess := newSkillDiscoverySession(t, project, SessionConfig{})

	if got := sess.skills.Catalog().Entries["same-name"].Meta.Description; got != "project" {
		t.Fatalf("skill description = %q, want project", got)
	}
}

func TestSkillCatalogPortableFilteredStartup(t *testing.T) {
	isolateSkillHomes(t)
	home, root := os.Getenv("HOME"), t.TempDir()
	for _, f := range []struct{ name, controls string }{{"portable-both", ""}, {"portable-user", "disable-model-invocation: true\n"}, {"portable-model", "user-invocable: false\n"}, {"portable-invalid", "user-invocable: \"true\"\n"}} {
		writeSkillMD(t, filepath.Join(home, ".agents"), f.name, "---\nname: "+f.name+"\ndescription: fixture\n"+f.controls+"---\nPORTABLE_SESSION_1\n")
	}
	sess := newSkillDiscoverySession(t, root, SessionConfig{})
	for _, fallback := range []bool{false, true} {
		if fallback {
			rebuildPromptToolCacheForTest(sess, "read_file")
		}
		got := map[string]bool{}
		data, _ := sess.buildPromptData(sess.currentEnv())
		for _, d := range data.Skills {
			got[d.CatalogName] = true
		}
		if !got["portable-both"] || !got["portable-model"] || got["portable-user"] || got["portable-invalid"] {
			t.Fatalf("model fallback=%v entries=%v", fallback, got)
		}
	}
	got := map[string]bool{}
	for _, d := range sess.DetailedStatus().Skills {
		got[d.Name] = true
		if d.SkillFile != "" || d.Dir != "" {
			t.Fatalf("completion leaked path: %+v", d)
		}
	}
	if !got["portable-both"] || !got["portable-user"] || got["portable-model"] || got["portable-invalid"] {
		t.Fatalf("user entries=%v", got)
	}
}

func TestSkillCatalogInspectionCopiesFullMetadata(t *testing.T) {
	isolateSkillHomes(t)
	root, plug := skillFixtureRoot(t), makePluginDir(t, "inspect")
	for _, f := range []struct{ name, controls string }{{"hidden", "disable-model-invocation: true\nuser-invocable: false\n"}, {"invalid", "user-invocable: \"true\"\n"}} {
		writeSkillMD(t, plug, f.name, "---\nname: "+f.name+"\ndescription: fixture\nallowed-tools: [read_file]\nmetadata:\n  nested: [ORIGINAL_1]\n"+f.controls+"---\nINSPECT_1\n")
	}
	sess := newSkillDiscoverySession(t, root, SessionConfig{PluginDirs: []string{plug}})
	status := sess.DetailedStatus()
	seen := map[string]skill.Descriptor{}
	previous := ""
	for _, d := range status.SkillCatalog {
		if d.CatalogName <= previous {
			t.Fatalf("unsorted catalog: %+v", status.SkillCatalog)
		}
		previous = d.CatalogName
		if d.Meta.Dir != "" || d.Meta.SkillFile != "" {
			t.Fatalf("inspection leaked paths: %+v", d)
		}
		seen[d.CatalogName] = d
	}
	hidden, ok := seen["inspect:hidden"]
	if !ok || hidden.Meta.Name != "hidden" || !hidden.Controls.DisableModelInvocation || hidden.Controls.UserInvocable || hidden.Unavailable {
		t.Fatalf("hidden=%+v", hidden)
	}
	invalid, ok := seen["inspect:invalid"]
	if !ok || !invalid.Unavailable {
		t.Fatalf("invalid=%+v", invalid)
	}
	for _, d := range status.Skills {
		if d.Name == "inspect:hidden" || d.Name == "inspect:invalid" {
			t.Fatalf("completion leaked %+v", d)
		}
	}
	found := false
	for i, d := range status.SkillDiagnostics {
		if d.Category == "invalid_control" && d.Name == "inspect:invalid" && d.Source == filepath.Join(plug, "skills", "invalid", "SKILL.md") {
			found = true
		}
		status.SkillDiagnostics[i].Source = "MUTATED_1"
	}
	if !found {
		t.Fatalf("diagnostic=%+v", status.SkillDiagnostics)
	}
	hidden.Meta.AllowedTools[0] = "MUTATED_1"
	hidden.Meta.Metadata["metadata"].(map[string]any)["nested"].([]any)[0] = "MUTATED_1"
	live := sess.skills.Catalog().Entries["inspect:hidden"]
	if live.Meta.AllowedTools[0] != "read_file" || live.Meta.Metadata["metadata"].(map[string]any)["nested"].([]any)[0] != "ORIGINAL_1" {
		t.Fatalf("inspection aliased live metadata: %+v", live)
	}
	for _, d := range sess.skills.Catalog().Diagnostics {
		if d.Source == "MUTATED_1" {
			t.Fatal("inspection aliased live diagnostics")
		}
	}
}

func TestSkillCatalogStatusCopiesNonStringKeyMetadata(t *testing.T) {
	isolateSkillHomes(t)
	root := t.TempDir()
	writeSkillMD(t, root, "numeric", "---\nname: numeric\ndescription: fixture\nmetadata:\n  1:\n    - ORIGINAL\n    - true: [ORIGINAL]\n---\nBODY\n")
	sess := newSkillDiscoverySession(t, root, SessionConfig{})
	descriptor, err := sess.skills.Catalog().ResolveExact("numeric")
	if err != nil || descriptor.Unavailable {
		t.Fatalf("parsed descriptor=%+v err=%v", descriptor, err)
	}
	want := map[any]any{1: []any{"ORIGINAL", map[any]any{true: []any{"ORIGINAL"}}}}
	if got := descriptor.Meta.Metadata["metadata"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("discovered metadata=%#v want=%#v", got, want)
	}
	var inspection skill.Descriptor
	for _, d := range sess.DetailedStatus().SkillCatalog {
		if d.CatalogName == "numeric" {
			inspection = d
		}
	}
	if got := inspection.Meta.Metadata["metadata"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("status metadata=%#v want=%#v", got, want)
	}
	nested := inspection.Meta.Metadata["metadata"].(map[any]any)
	nested[2] = "MUTATED"
	nested[1].([]any)[0] = "MUTATED"
	nested[1].([]any)[1].(map[any]any)[true].([]any)[0] = "MUTATED"
	if got := sess.skills.Catalog().Entries["numeric"].Meta.Metadata["metadata"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("status mutation changed live metadata=%#v want=%#v", got, want)
	}
}

// A relative HOME names no home directory, so session startup scans no home
// skills rather than a .agents directory under the working directory.
func TestNewSessionScansNoHomeSkillsForARelativeHOME(t *testing.T) {
	cwd := t.TempDir()
	t.Chdir(cwd)
	t.Setenv("HOME", "relative-home")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	project := t.TempDir()
	markGitRoot(t, project)
	writeSkillMD(t, filepath.Join(cwd, "relative-home", ".agents"), "cwd-home-skill", "---\nname: cwd-home-skill\ndescription: cwd\n---\nCWD_BODY\n")

	sess := newSkillDiscoverySession(t, project, SessionConfig{})

	if _, ok := sess.skills.Catalog().Entries["cwd-home-skill"]; ok {
		t.Fatal("session discovered a home skill under the working directory")
	}
}

// The following tests pin that a role preload reaches a child only when the
// child's own skillAvailableToSession accepts it. The preload is prepared on the
// creating parent, and a frozen descriptor replays the body frozen at creation,
// so construction is the first point either path can ask the receiving session.
// Fixture bodies are opaque sentinels; assertions read the typed skill-context
// document and the structured lifecycle inventory, never prose.

const (
	followablePreloadName     = "opaque-preload"
	secondPreloadName         = "opaque-second-preload"
	gardeningPreloadSentinel  = "GARDENING_PRELOAD_SENTINEL_4455"
	followablePreloadSentinel = "FOLLOWABLE_PRELOAD_SENTINEL_4455"
	secondPreloadSentinel     = "SECOND_PRELOAD_SENTINEL_4455"
)

// renderedPreloadFixture builds the exact rendered document a role preload
// freezes: the typed skill-context envelope wrapping an opaque body.
func renderedPreloadFixture(name, body string) string {
	return skill.Render(skill.LoadedSkill{
		Descriptor: skill.Descriptor{
			CatalogName: name,
			Meta: skill.SkillMeta{
				Name:        name,
				Description: "fixture " + name,
				SkillFile:   "/fixture/" + name + "/SKILL.md",
				Dir:         "/fixture/" + name,
			},
		},
		Body: body,
	}).Content
}

func preloadMetadataFixture(name string) schema.FrozenSkillPreload {
	return schema.FrozenSkillPreload{
		Name:           name,
		Description:    "fixture " + name,
		Source:         "/fixture/" + name + "/SKILL.md",
		FileDigest:     "file-" + name,
		RenderedDigest: "rendered-" + name,
	}
}

// preloadTestConfig binds a real memory state root so a root session in these
// tests can save memory, which is the premise the role preload must pass on the
// creating parent before the child's own capability is checked.
func preloadTestConfig(t *testing.T) SessionConfig {
	t.Helper()
	return SessionConfig{
		StateDir:         t.TempDir(),
		MemoryStateRoot:  t.TempDir(),
		MemoryProjectID:  "fixture-project",
		MaxSubagentDepth: 1,
		AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	}
}

func writePreloadSkill(t *testing.T, root, name, sentinel string) {
	t.Helper()
	writeSkillMD(t, root, name, "---\nname: "+name+"\ndescription: fixture\n---\n"+sentinel+"\n")
}

// requirePreloadEnvelopes asserts the provider request carries exactly the
// named typed skill-context documents, by canonical name.
func requirePreloadEnvelopes(t *testing.T, req llm.Request, want ...string) {
	t.Helper()
	var got []string
	for _, envelope := range requestSkillEnvelopes(t, req) {
		got = append(got, envelope.Doc.Name)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("delivered skill envelopes = %v, want %v", got, want)
	}
}

// requirePreloadRecords asserts the lifecycle inventory's preload half names
// exactly want and no other preload is present.
func requirePreloadRecords(t *testing.T, s *Session, want ...string) {
	t.Helper()
	var got []string
	for name, entry := range lifecycleInventory(s) {
		if entry.Preload != nil {
			got = append(got, name)
		}
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("inventory preload records = %v, want %v", got, want)
	}
}

// A save-capable root prepares a gardening-memory role preload on itself, so
// the parent gate passes. The child delegate never has the save tools (#4190),
// so the preload must not reach it; the followable preload beside it must.
func TestRolePreloadDropsUnfollowableSkillForIncapableDelegate(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	markGitRoot(t, root)
	writePreloadSkill(t, root, followablePreloadName, followablePreloadSentinel)
	adapter := &agenttest.ScriptedAdapter{Provider: "anthropic", Responder: func(llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	}}
	s := newSession(t, withAdapter(adapter), withDir(root),
		withProfile(newAnthropicProfile("claude-test")),
		withConfig(preloadTestConfig(t)))
	if !s.memorySaveInstructionsEnabled() {
		t.Fatal("fixture parent must be able to save memory, or the role preload never passes the parent gate")
	}
	s.plugins.agents["preload-role"] = plugin.Agent{
		Name: "preload-role", PluginName: "test", AllTools: true,
		SystemPrompt: "preload role",
		Skills:       []string{gardeningMemorySkillName, followablePreloadName},
	}
	sub := s.getSub(spawnRuntimeAgent(t, s, delegateArgs{Task: "child task", AgentType: "preload-role"}))
	if sub == nil {
		t.Fatalf("spawned subagent is not tracked")
	}
	select {
	case <-sub.done:
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for the preload child")
	}
	requests := adapter.Requests()
	if len(requests) != 1 {
		t.Fatalf("provider requests = %d, want exactly the child's one request", len(requests))
	}
	if sub.sess.skillAvailableToSession(gardeningMemorySkillName) {
		t.Fatal("fixture delegate unexpectedly can save memory")
	}
	requirePreloadEnvelopes(t, requests[0], followablePreloadName)
	requirePreloadRecords(t, sub.sess, followablePreloadName)
}

// A delegate created before this fix can have a gardening-memory preload record
// in its persisted SessionMeta.Skills. Restoring it through the exact
// delegateRuntime.restoreIdle path must drop both the body and the preload
// record, while an ordinary activation record for the same name stays as the
// retained-but-unavailable record #4458 established.
func TestRestoredDelegateDropsUnfollowablePreloadRecord(t *testing.T) {
	t.Parallel()
	gardenMetadata := preloadMetadataFixture(gardeningMemorySkillName)
	followableMetadata := preloadMetadataFixture(followablePreloadName)
	fixture := newColdDelegateFixtureConfigured(t, "", func(descriptor *delegatestore.Descriptor) {
		descriptor.FrozenSkillNames = []string{gardeningMemorySkillName, followablePreloadName}
		descriptor.FrozenSkillBodies = []string{
			renderedPreloadFixture(gardeningMemorySkillName, gardeningPreloadSentinel),
			renderedPreloadFixture(followablePreloadName, followablePreloadSentinel),
		}
		descriptor.FrozenSkillMetadata = []schema.FrozenSkillPreload{gardenMetadata, followableMetadata}
	})
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("done-1", "ok")) },
	})
	ordinary := schema.OrdinarySkillActivation{
		Identity: schema.SkillContentIdentity{
			Name:           gardeningMemorySkillName,
			DeclaredName:   gardeningMemorySkillName,
			Source:         gardenMetadata.Source,
			FileDigest:     gardenMetadata.FileDigest,
			RenderedDigest: gardenMetadata.RenderedDigest,
		},
		Description:  gardenMetadata.Description,
		Route:        "user_selection",
		InvocationID: "skill-op-1",
	}
	childMeta, err := schema.LoadSessionMeta(fixture.stateDir, fixture.childID)
	if err != nil {
		t.Fatalf("LoadSessionMeta(child): %v", err)
	}
	childMeta.Skills = &schema.SkillLifecycleSnapshot{
		Revision: 7,
		Inventory: map[string]schema.SkillInventoryEntry{
			gardeningMemorySkillName: {Preload: &gardenMetadata, Ordinary: &ordinary},
			followablePreloadName:    {Preload: &followableMetadata},
		},
	}
	if err := schema.SaveSessionMeta(fixture.stateDir, childMeta); err != nil {
		t.Fatalf("SaveSessionMeta(child): %v", err)
	}
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()
	// The restored child's construction reads this test config from the parent.
	root.cfg.testOnly.minimalSystemPrompt = false
	reservation, err := root.delegateController.ReserveStart(rootDelegateActor(root.id), fixture.delegateID)
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	started, err := root.delegateController.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	defer func() {
		_, _ = root.delegateController.FailCommittedRestart(started.lease, delegatePermanentStartFailure(context.Canceled, "test_cleanup"))
	}()
	sub, restored, err := (delegateRuntime{owner: root}).restoreIdle(started)
	if err != nil {
		t.Fatalf("restoreIdle: %v", err)
	}
	if !restored {
		t.Fatal("cold idle delegate was reported retained")
	}
	defer sub.sess.discardRestoredCandidate()
	if sub.sess.skillAvailableToSession(gardeningMemorySkillName) {
		t.Fatal("restored delegate unexpectedly can save memory")
	}
	if _, err := sub.sess.ProcessInput(context.Background(), "restored task", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	requests := fixture.adapter.Requests()
	if len(requests) != 1 {
		t.Fatalf("provider requests = %d, want 1", len(requests))
	}
	requirePreloadEnvelopes(t, requests[0], followablePreloadName)
	requirePreloadRecords(t, sub.sess, followablePreloadName)
	inventory := lifecycleInventory(sub.sess)
	entry, ok := inventory[gardeningMemorySkillName]
	if !ok || entry.Ordinary == nil {
		t.Fatalf("ordinary activation record for %s was not preserved: %+v", gardeningMemorySkillName, entry)
	}
	if entry.Preload != nil {
		t.Fatalf("restored inventory kept the unfollowable preload record: %+v", entry.Preload)
	}
	if inventory[followablePreloadName].Preload == nil {
		t.Fatalf("followable preload record was not preserved: %+v", inventory[followablePreloadName])
	}
}

// A restored inventory record can outlive the spawn carrier that delivered it.
// Construction prunes it by the same capability answer even when no carrier
// names it, so the durable record cannot claim a permanent body this session
// does not have.
func TestRestoredInventoryPreloadPrunedWithoutCarrier(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	profile := NewOpenAIProfile("gpt-5.2")
	parentID := identifier.MustNewSessionID()
	childID := identifier.MustNewSessionID()
	gardenMetadata := preloadMetadataFixture(gardeningMemorySkillName)
	meta := schema.SessionMeta{
		ID:              childID,
		ProfileID:       "openai",
		Model:           "gpt-5.2",
		IsSubagent:      true,
		ParentSessionID: parentID,
		Config:          SessionConfig{MaxSubagentDepth: 1}.toSnapshot(),
		Skills: &schema.SkillLifecycleSnapshot{
			Inventory: map[string]schema.SkillInventoryEntry{
				gardeningMemorySkillName: {Preload: &gardenMetadata},
			},
		},
	}
	restored, err := RestoreSessionFromMetaWithConfig(client, profile,
		execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{
			StateDir:        t.TempDir(),
			MemoryStateRoot: t.TempDir(),
			AgentsDocPath:   filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
			testOnly: testConfig{
				skipGitSnapshot: true,
				noSyncJobStore:  true,
			},
			spawn: spawnConfig{parentSessionID: parentID},
		})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	t.Cleanup(func() { restored.Close() })
	if restored.skillAvailableToSession(gardeningMemorySkillName) {
		t.Fatal("restored delegate unexpectedly can save memory")
	}
	if entry, ok := lifecycleInventory(restored)[gardeningMemorySkillName]; ok {
		t.Fatalf("preload record survived without a carrier: %+v", entry)
	}
}

// No production delegate can save memory (#4190), so the capability control
// uses the same construction seam on the shape the product permits: a
// save-capable root whose preload must survive.
func TestRolePreloadKeepsFollowableSkillForSaveCapableSession(t *testing.T) {
	t.Parallel()
	gardenMetadata := preloadMetadataFixture(gardeningMemorySkillName)
	followableMetadata := preloadMetadataFixture(followablePreloadName)
	s := newSession(t, withConfig(SessionConfig{
		StateDir:        t.TempDir(),
		MemoryStateRoot: t.TempDir(),
		MemoryProjectID: "fixture-project",
		AgentsDocPath:   filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
		spawn: spawnConfig{
			activatedSkillNames:  []string{gardeningMemorySkillName, followablePreloadName},
			activatedSkillBodies: []string{renderedPreloadFixture(gardeningMemorySkillName, gardeningPreloadSentinel), renderedPreloadFixture(followablePreloadName, followablePreloadSentinel)},
			frozenSkillMetadata:  []schema.FrozenSkillPreload{gardenMetadata, followableMetadata},
		},
	}))
	if !s.memorySaveInstructionsEnabled() {
		t.Fatal("fixture root must be able to save memory")
	}
	requirePreloadEnvelopes(t, llm.Request{Messages: []llm.Message{llm.System(s.cachedSystemPrompt)}},
		gardeningMemorySkillName, followablePreloadName)
	requirePreloadRecords(t, s, gardeningMemorySkillName, followablePreloadName)
	if got := s.cfg.spawn.activatedSkillBodies; len(got) != 2 {
		t.Fatalf("save-capable session preload bodies = %d, want 2", len(got))
	}
}

// drainWarnings closes the session and returns every WarningData emitted on its
// event stream. The session must already be constructed.
func drainWarnings(t *testing.T, sess *Session) []events.WarningData {
	t.Helper()
	sess.Close()
	var warnings []events.WarningData
	for ev := range sess.Events() {
		if w, ok := ev.Data.(events.WarningData); ok {
			warnings = append(warnings, w)
		}
	}
	return warnings
}

// newPluginHookSession builds a session that loads pluginDirs and runs hook
// commands in workDir.
func newPluginHookSession(t *testing.T, workDir string, pluginDirs ...string) *Session {
	t.Helper()
	sess, err := NewSession(llm.NewClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workDir), SessionConfig{PluginDirs: pluginDirs})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	return sess
}

// TestNewSession_InvalidMatcherNotificationHookDoesNotRecurse is the regression
// gate for the stack-overflow crash. A plugin arms the cycle with a Notification
// hook whose matcher is an invalid regex "(", and triggers it with a typo'd event
// that produces a load-time config warning. Before the fix, emitting that warning
// ran the Notification hook → RunNotification → MatchHooks → emit(EventWarning) →
// … unbounded recursion → fatal stack overflow at NewSession. After the fix,
// NewSession returns normally and the warnings stream is finite.
//
// A bare unbounded recursion would crash the whole test binary; this test simply
// asserts NewSession completes and Close drains a finite stream — both impossible
// if the recursion were still present.
func TestNewSession_InvalidMatcherNotificationHookDoesNotRecurse(t *testing.T) {
	t.Parallel()
	dir := writePluginHooks(t, "recur-plugin", `{
		"hooks": {
			"Notification": [
				{"matcher": "(", "hooks": [{"type": "command", "command": "echo notify"}]}
			],
			"PreToolUze": [
				{"matcher": "*", "hooks": [{"type": "command", "command": "echo typo"}]}
			]
		}
	}`)

	client := llm.NewClient()
	cfg := SessionConfig{PluginDirs: []string{dir}}

	done := make(chan *Session, 1)
	go func() {
		sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
		if err != nil {
			t.Errorf("NewSession: %v", err)
			done <- nil
			return
		}
		done <- sess
	}()

	var sess *Session
	select {
	case sess = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("NewSession did not return within 30s — likely the warning→Notification recursion")
	}
	if sess == nil {
		return
	}

	warnings := drainWarnings(t, sess)
	// The config diagnostics (typo + invalid matcher) must still be visible.
	if len(warnings) == 0 {
		t.Fatalf("expected the hook-config diagnostics to be emitted; got none")
	}
}

// TestNewSession_HookConfigWarningDoesNotRunNotificationHook asserts that a
// load-time hook-CONFIG diagnostic (a typo'd event name) and a warning published
// through EmitWarning do NOT spuriously run the plugin's Notification command
// hook. The Notification hook writes a marker file; the marker must not exist
// until a genuine model-facing warning is emitted through emit, which does run
// the hook.
func TestNewSession_HookConfigWarningDoesNotRunNotificationHook(t *testing.T) {
	t.Parallel()
	// The hook runs in the session's working directory, so a relative marker
	// name stays intact even when a temporary path contains a space.
	workDir := t.TempDir()
	marker := filepath.Join(workDir, "notification-ran")
	dir := writePluginHooks(t, "marker-plugin", `{
		"hooks": {
			"Notification": [
				{"matcher": "*", "hooks": [{"type": "command", "command": "touch notification-ran"}]}
			],
			"PreToolUze": [
				{"matcher": "*", "hooks": [{"type": "command", "command": "echo typo"}]}
			]
		}
	}`)

	sess := newPluginHookSession(t, workDir, dir)

	// The Notification command hook must not have run at session start.
	if _, err := os.Stat(marker); err == nil {
		t.Fatalf("Notification hook ran during NewSession (marker %q exists); config diagnostics must not fire the Notification hook", marker)
	}
	// EmitWarning is a user-visible diagnostic too: the warning must reach the
	// stream without dispatching the Notification hook.
	sess.EmitWarning(events.WarningData{Message: "diagnostic notice"})
	if _, err := os.Stat(marker); err == nil {
		t.Fatalf("Notification hook ran on EmitWarning (marker %q exists); diagnostic warnings must not fire the Notification hook", marker)
	}
	// A genuine model-facing warning still runs the Notification hook.
	sess.emit(events.WarningData{Message: "genuine warning"})
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("Notification hook did not run on an emitted warning (marker %q missing): %v", marker, err)
	}

	warnings := drainWarnings(t, sess)

	// The typo diagnostic and the EmitWarning message must be visible...
	var sawTypo, sawDiagnostic bool
	for _, w := range warnings {
		if w.EventName == "PreToolUze" {
			sawTypo = true
		}
		if w.Message == "diagnostic notice" {
			sawDiagnostic = true
		}
	}
	if !sawTypo {
		t.Fatalf("expected the PreToolUze typo diagnostic to be emitted; got %+v", warnings)
	}
	if !sawDiagnostic {
		t.Fatalf("expected the EmitWarning diagnostic to be emitted; got %+v", warnings)
	}
}

// TestEmitWarning_ConcurrentIndependentWarningsEachFireNotificationHook is the
// regression gate for the over-suppression bug: two GENUINE, independent warnings
// emitted concurrently from two goroutines (e.g. the session-namer goroutine's
// "log open failed" overlapping the turn loop's "context length exceeded") must
// EACH fire the Notification hook. A session-wide guard held for the full
// synchronous duration of runNotificationHook makes the second emit lose the
// CompareAndSwap and permanently drops its hook (no queue, no retry) — the hook
// runs only once.
//
// The hook uses a two-phase design to prove genuine concurrency without relying on
// wall-clock scheduling luck:
//
//  1. Each hook subprocess immediately appends to a "started" sentinel file, then
//     sleeps briefly.
//  2. The main goroutine polls the sentinel until it sees two entries, confirming
//     both hooks are in-flight simultaneously.
//  3. Only after that confirmation does the hook append to the final counter.
//
// If a session-wide guard drops the second invocation, the sentinel never reaches
// two entries and the test times out with a clear message — independent of
// scheduler ordering.
func TestEmitWarning_ConcurrentIndependentWarningsEachFireNotificationHook(t *testing.T) {
	t.Parallel()
	counter := filepath.Join(t.TempDir(), "ran.log")
	// started is the two-phase sentinel: each hook subprocess writes here first,
	// before it sleeps, so the main goroutine can confirm both are running
	// simultaneously before asserting the final counter.
	started := filepath.Join(t.TempDir(), "started.log")

	dir := writePluginHooks(t, "notif-plugin", fmt.Sprintf(`{
		"hooks": {
			"Notification": [
				{"matcher": "*", "hooks": [{"type": "command", "command": "echo x >> %s; sleep 1; echo x >> %s"}]}
			]
		}
	}`, started, counter))

	sess := newPluginHookSession(t, t.TempDir(), dir)
	var wg sync.WaitGroup
	defer wg.Wait() // join the emitters even if UntilSeen gives up first
	defer sess.Close()
	drainEvents(sess) // keep the event channel moving; emit is best-effort anyway

	// Two independent goroutines emit a genuine warning at the same time. emit runs
	// the Notification hook synchronously in the calling goroutine, so both hook
	// runs are in flight together — the collision the guard used to lose.
	start := make(chan struct{})
	for i := range 2 {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			<-start
			sess.emit(events.WarningData{
				Message: fmt.Sprintf("independent warning %d", n),
			})
		}(i)
	}
	close(start)

	// Poll until both hooks have written to the sentinel (proving they are running
	// simultaneously) or until the deadline. A session-wide guard that drops the
	// second invocation means only one hook ever starts, so the sentinel stays at
	// one entry and we time out — catching the bug regardless of scheduler ordering.
	const hookStartTimeout = 5 * time.Second
	deadline := time.Now().Add(hookStartTimeout)
	var startedCount int
	testwait.UntilSeen(t, "both concurrent Notification hooks to start", func() (bool, string) {
		if !time.Now().Before(deadline) {
			return true, fmt.Sprintf("%d of 2 hooks started", startedCount)
		}
		data, _ := os.ReadFile(started)
		startedCount = strings.Count(string(data), "x")
		return startedCount >= 2, fmt.Sprintf("%d of 2 hooks started", startedCount)
	})

	wg.Wait() // wait for all hook subprocesses to finish

	if startedCount < 2 {
		t.Fatalf("only %d of 2 Notification hooks started within %s; a session-wide guard is likely dropping the second concurrent invocation",
			startedCount, hookStartTimeout)
	}
	data, _ := os.ReadFile(counter)
	if got := strings.Count(string(data), "x"); got != 2 {
		t.Fatalf("two concurrent independent warnings fired the Notification hook %d time(s), want 2 (the second was dropped by an over-broad guard); counter=%q", got, string(data))
	}
}

// TestNewSession_InvalidMatcherWarnsOnce asserts that an invalid PreToolUse matcher
// produces exactly one diagnostic warning at session start, regardless of how many
// dispatches occur, and that the matcher diagnostic names the plugin.
func TestNewSession_InvalidMatcherWarnsOnce(t *testing.T) {
	t.Parallel()
	dir := writePluginHooks(t, "badmatch-plugin", `{
		"hooks": {
			"PreToolUse": [
				{"matcher": "(", "hooks": [{"type": "command", "command": "echo should-not-run"}]}
			]
		}
	}`)

	sess := newPluginHookSession(t, t.TempDir(), dir)

	// Dispatch the invalid-matcher event several times; this must NOT add warnings.
	for range 3 {
		sess.hookRunner.MatchHooks("PreToolUse", "Bash")
	}

	warnings := drainWarnings(t, sess)

	var matcherWarnings []events.WarningData
	for _, w := range warnings {
		if strings.Contains(strings.ToLower(w.Message), "matcher") {
			matcherWarnings = append(matcherWarnings, w)
		}
	}
	if len(matcherWarnings) != 1 {
		t.Fatalf("expected exactly 1 invalid-matcher warning regardless of dispatch count, got %d: %+v", len(matcherWarnings), matcherWarnings)
	}
	if matcherWarnings[0].PluginName != "badmatch-plugin" {
		t.Errorf("PluginName = %q, want %q", matcherWarnings[0].PluginName, "badmatch-plugin")
	}
}

// TestNotificationHook_SystemMessageOutputDoesNotRecurse is the Phase B recursion
// gate: a Notification hook whose OWN output is a systemMessage must not re-fire
// the Notification hook. The systemMessage is delivered via deliverHookUserMessage
// → emitDiagnosticWarning (which does not run the Notification hook); if it were
// delivered via emit, the EventWarning would re-enter runNotificationHook and
// recurse. The hook appends to a counter and prints a systemMessage; firing one
// warning must run the hook exactly once.
func TestNotificationHook_SystemMessageOutputDoesNotRecurse(t *testing.T) {
	t.Parallel()
	counter := filepath.Join(t.TempDir(), "ran.log")
	dir := writePluginHooks(t, "notif-sysmsg-plugin", `{
		"hooks": {
			"Notification": [
				{"matcher": "*", "hooks": [{"type": "command", "command": "echo x >> `+counter+`; echo '{\"systemMessage\":\"notice\"}'"}]}
			]
		}
	}`)

	sess := newPluginHookSession(t, t.TempDir(), dir)
	defer sess.Close()
	drainEvents(sess)

	// Fire one genuine warning; emit runs the Notification hook synchronously.
	sess.emit(events.WarningData{Message: "trigger"})

	data, _ := os.ReadFile(counter)
	if got := strings.Count(string(data), "x"); got != 1 {
		t.Fatalf("Notification hook ran %d time(s), want 1 — a systemMessage output must not re-fire the Notification hook; counter=%q", got, string(data))
	}
}

// TestStopFailure_FiresOnceAndNotStop proves a provider 429 ends the turn with
// error=rate_limit, fires StopFailure exactly once, fires no Stop, and keeps
// the salvaged draft.
//
// The failing round streams a draft and then dies mid-stream with a typed 429
// on every attempt, so the retry group's consume-phase streak rule ends it with
// a ProviderUnhealthyError wrapping that 429. Settlement therefore keeps the
// draft, and the mapping has to read the rate limit through the wrapper rather
// than call it unknown.
//
// The runner here has no hook lifecycle callback, while production wires one
// that records a TurnHookCompleted per hook. Production's history therefore ends
// TURN_FAILURE followed by one HOOK_COMPLETED per StopFailure hook; this test's
// ends at the TURN_FAILURE. Assertions that need the turn tail therefore walk
// the last non-hook turns rather than hardcode production's indices.
func TestStopFailure_FiresOnceAndNotStop(t *testing.T) {
	t.Parallel()
	const draft = "the plan so far: step one, step two"
	rateLimit := llm.ErrorFromHTTPStatus("openai", 429, "slow down", nil, nil)
	a := &scriptedStreamAdapter{
		provider: "openai",
		script: map[string]func(*llm.ChanStream){
			"primary": streamTextThenFail(draft, rateLimit),
		},
	}
	sess := settlementSession(t, a)

	dir := t.TempDir()
	capture := filepath.Join(dir, "stop-failure-input.jsonl")
	nameMatched := filepath.Join(dir, "stop-failure-runs.txt")
	wrongName := filepath.Join(dir, "stop-failure-wrong-name")
	stopMarker := filepath.Join(dir, "stop-ran")
	runner := hooks.NewRunner(nil, "")
	runner.Add(plugin.HookStopFailure, plugin.RegisteredHook{
		Matcher: "*", Type: "command", Timeout: 5,
		Command: "cat >> " + shellquote.Literal(capture),
	})
	runner.Add(plugin.HookStopFailure, plugin.RegisteredHook{
		Matcher: "rate_limit", Type: "command", Timeout: 5,
		Command: "printf 'run\\n' >> " + shellquote.Literal(nameMatched),
	})
	runner.Add(plugin.HookStopFailure, plugin.RegisteredHook{
		Matcher: "server_error", Type: "command", Timeout: 5,
		Command: "touch " + shellquote.Literal(wrongName),
	})
	runner.Add(plugin.HookStop, plugin.RegisteredHook{
		Matcher: "*", Type: "command", Timeout: 5,
		Command: "touch " + shellquote.Literal(stopMarker),
	})
	sess.hookRunner = runner
	drainSessionEvents(sess)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "write the plan", nil); err == nil {
		t.Fatal("expected a provider error from ProcessInput")
	}
	hist := sessionHistory(sess)

	// The dispatched input names the failure rate_limit. This is the mutation
	// target: a mapping that answers "unknown" fails right here.
	lines := captureLines(t, capture)
	if len(lines) != 1 {
		t.Fatalf("StopFailure ran %d times, want exactly once\n%s", len(lines), strings.Join(lines, "\n"))
	}
	var got struct {
		HookEventName        string `json:"hook_event_name"`
		Error                string `json:"error"`
		ErrorDetails         string `json:"error_details"`
		LastAssistantMessage string `json:"last_assistant_message"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &got); err != nil {
		t.Fatalf("StopFailure input is not JSON: %v\n%s", err, lines[0])
	}
	if got.HookEventName != "StopFailure" {
		t.Errorf("hook_event_name = %q, want %q", got.HookEventName, "StopFailure")
	}
	if got.Error != "rate_limit" {
		t.Errorf("error = %q, want %q", got.Error, "rate_limit")
	}
	if !strings.Contains(got.ErrorDetails, "429") {
		t.Errorf("error_details = %q, want the status %q", got.ErrorDetails, "429")
	}

	// The matcher target is the error name: the rate_limit hook fired once, the
	// server_error hook did not fire at all.
	if runs := captureLines(t, nameMatched); len(runs) != 1 {
		t.Fatalf("the rate_limit-matched hook ran %d times, want exactly once", len(runs))
	}
	if _, err := os.Stat(wrongName); !os.IsNotExist(err) {
		t.Fatalf("a server_error matcher fired for a rate limit; stat err = %v", err)
	}

	// The recorded failure text the conversation shows is last_assistant_message.
	tail := nonHookTurns(hist)
	failure := tail[len(tail)-1]
	if failure.Kind != schema.TurnFailure || failure.Error == nil {
		t.Fatalf("last turn = %s, want a TURN_FAILURE carrying its diagnostic", failure.Kind)
	}
	if got.LastAssistantMessage != failure.Error.Message {
		t.Errorf("last_assistant_message = %q, want the recorded failure text %q", got.LastAssistantMessage, failure.Error.Message)
	}

	// Stop does not fire: a failed turn never reaches deliverIfCommunicated.
	if _, err := os.Stat(stopMarker); !os.IsNotExist(err) {
		t.Fatalf("Stop fired on a failure turn; stat err = %v", err)
	}

	// The salvaged draft survives into the transcript.
	salvaged := tail[len(tail)-3]
	if salvaged.Message.Text() != draft {
		t.Errorf("salvaged turn text = %q, want the draft %q", salvaged.Message.Text(), draft)
	}
}

// nonHookTurns drops the TurnHookCompleted records a configured runner's
// lifecycle callback appends, so a test can assert on the turn tail a session
// without that callback builds.
func nonHookTurns(turns []schema.Turn) []schema.Turn {
	out := make([]schema.Turn, 0, len(turns))
	for _, turn := range turns {
		if turn.Kind == schema.TurnHookCompleted {
			continue
		}
		out = append(out, turn)
	}
	return out
}

func captureLines(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		// The hook never ran. An empty slice lets the caller report
		// "ran 0 times", which is the regression the assertion is about.
		return nil
	}
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var lines []string
	for line := range strings.SplitSeq(string(data), "\n") {
		if strings.TrimSpace(line) != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// TestHookErrorDetails pins the StopFailure error_details format, so Task 9 can
// state it as a contract: status and provider code, comma-separated, each part
// present only when the error carries it.
func TestHookErrorDetails(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"status only", llm.ErrorFromHTTPStatus("p", 429, "slow", nil, nil), "status=429"},
		{"status and code", llm.ErrorFromHTTPStatus("p", 401, "bad key", map[string]any{
			"error": map[string]any{"code": "invalid_api_key"},
		}, nil), "status=401, code=invalid_api_key"},
		{"neither", errors.New("weird"), ""},
		{"non-HTTP provider error", llm.NewUnsupportedEndpointError("p", "no events", nil), ""},
	}
	for _, c := range cases {
		if got := hookErrorDetails(c.err); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}
