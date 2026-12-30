package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/model/replay"

	"github.com/spf13/afero"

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
