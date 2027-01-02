package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/modelavailability"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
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
	if got := sess.jobManager.WatchCount(); got != 0 {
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
