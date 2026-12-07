package atif

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

// testHeader builds the transcript.Header the ATIF conversion tests carry:
// the given session id, model, build version and profile id.
func testHeader(session, model, build, profile string) transcript.Header {
	return transcript.Header{SessionID: session, Model: model, BuildVersion: build, ProfileID: profile}
}

func TestConvertToATIF_SimpleConversation(t *testing.T) {
	ts := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

	header := transcript.Header{
		SessionID:    "sess-001",
		Model:        "gpt-5.3-codex",
		BuildVersion: "v0.1.0-abc1234",
		ProfileID:    "openai",
		WorkingDir:   "/app",
		CreatedAt:    ts,
	}

	entries := []transcript.Entry{
		{
			Kind: "entry",
			Seq:  0,
			Turn: schema.Turn{
				Kind:      schema.TurnUserInput,
				Message:   llm.User("Hello, world!"),
				Timestamp: ts,
			},
		},
		{
			Kind: "entry",
			Seq:  1,
			Turn: schema.Turn{
				Kind:      schema.TurnAssistant,
				Message:   llm.Assistant("Hi there! How can I help?"),
				Timestamp: ts.Add(2 * time.Second),
				Usage: llm.Usage{
					InputTokens:  100,
					OutputTokens: 50,
				},
			},
		},
	}

	traj := Convert(header, entries, Options{})

	// --- Root trajectory fields ---
	if traj.SchemaVersion != "ATIF-v1.7" {
		t.Errorf("SchemaVersion = %q, want %q", traj.SchemaVersion, "ATIF-v1.7")
	}
	if traj.SessionID != "sess-001" {
		t.Errorf("SessionID = %q, want %q", traj.SessionID, "sess-001")
	}

	// --- Agent fields ---
	if traj.Agent.Name != "evener" {
		t.Errorf("Agent.Name = %q, want %q", traj.Agent.Name, "evener")
	}
	if traj.Agent.Version != "v0.1.0-abc1234" {
		t.Errorf("Agent.Version = %q, want %q", traj.Agent.Version, "v0.1.0-abc1234")
	}
	if traj.Agent.ModelName != "gpt-5.3-codex" {
		t.Errorf("Agent.ModelName = %q, want %q", traj.Agent.ModelName, "gpt-5.3-codex")
	}
	if traj.Agent.Extra == nil {
		t.Fatal("Agent.Extra is nil")
	}
	if traj.Agent.Extra["profile_id"] != "openai" {
		t.Errorf("Agent.Extra[profile_id] = %v, want %q", traj.Agent.Extra["profile_id"], "openai")
	}

	// --- Steps ---
	if len(traj.Steps) != 2 {
		t.Fatalf("len(Steps) = %d, want 2", len(traj.Steps))
	}

	// Step 1: user
	s1 := traj.Steps[0]
	if s1.StepID != 1 {
		t.Errorf("Step[0].StepID = %d, want 1", s1.StepID)
	}
	if s1.Source != "user" {
		t.Errorf("Step[0].Source = %q, want %q", s1.Source, "user")
	}
	if s1.Message != "Hello, world!" {
		t.Errorf("Step[0].Message = %q, want %q", s1.Message, "Hello, world!")
	}
	if s1.Timestamp != "2026-03-01T10:00:00Z" {
		t.Errorf("Step[0].Timestamp = %q, want %q", s1.Timestamp, "2026-03-01T10:00:00Z")
	}
	if s1.Extra == nil {
		t.Error("Step[0].Extra is nil")
	}

	// Step 2: agent
	s2 := traj.Steps[1]
	if s2.StepID != 2 {
		t.Errorf("Step[1].StepID = %d, want 2", s2.StepID)
	}
	if s2.Source != "agent" {
		t.Errorf("Step[1].Source = %q, want %q", s2.Source, "agent")
	}
	if s2.Message != "Hi there! How can I help?" {
		t.Errorf("Step[1].Message = %q, want %q", s2.Message, "Hi there! How can I help?")
	}
	if s2.Timestamp != "2026-03-01T10:00:02Z" {
		t.Errorf("Step[1].Timestamp = %q, want %q", s2.Timestamp, "2026-03-01T10:00:02Z")
	}
	if s2.Metrics == nil {
		t.Fatal("Step[1].Metrics is nil")
	}
	if s2.Metrics.PromptTokens != 100 {
		t.Errorf("Step[1].Metrics.PromptTokens = %d, want 100", s2.Metrics.PromptTokens)
	}
	if s2.Metrics.CompletionTokens != 50 {
		t.Errorf("Step[1].Metrics.CompletionTokens = %d, want 50", s2.Metrics.CompletionTokens)
	}

	// --- FinalMetrics ---
	if traj.FinalMetrics == nil {
		t.Fatal("FinalMetrics is nil")
	}
	if traj.FinalMetrics.TotalPromptTokens != 100 {
		t.Errorf("FinalMetrics.TotalPromptTokens = %d, want 100", traj.FinalMetrics.TotalPromptTokens)
	}
	if traj.FinalMetrics.TotalCompletionTokens != 50 {
		t.Errorf("FinalMetrics.TotalCompletionTokens = %d, want 50", traj.FinalMetrics.TotalCompletionTokens)
	}
	if traj.FinalMetrics.TotalSteps != 2 {
		t.Errorf("FinalMetrics.TotalSteps = %d, want 2", traj.FinalMetrics.TotalSteps)
	}

	// --- Root Extra ---
	if traj.Extra == nil {
		t.Fatal("Extra is nil")
	}
	if traj.Extra["working_dir"] != "/app" {
		t.Errorf("Extra[working_dir] = %v, want %q", traj.Extra["working_dir"], "/app")
	}

	// --- JSON round-trip: Extra maps should not be null ---
	data, err := json.Marshal(traj)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	// Step extras should be objects, not null
	steps := raw["steps"].([]any)
	for i, step := range steps {
		stepMap := step.(map[string]any)
		if stepMap["extra"] == nil {
			t.Errorf("Step[%d].extra is null in JSON", i)
		}
	}
}

func TestConvertToATIF_ToolUse(t *testing.T) {
	ts := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

	header := testHeader("sess-tool", "gpt-5.3-codex", "v0.2.0", "openai")

	entries := []transcript.Entry{
		{
			Kind: "entry",
			Seq:  0,
			Turn: schema.Turn{
				Kind:      schema.TurnUserInput,
				Message:   llm.User("List files in /app"),
				Timestamp: ts,
			},
		},
		{
			Kind: "entry",
			Seq:  1,
			Turn: schema.Turn{
				Kind: schema.TurnAssistant,
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentPart{
						{Kind: llm.ContentText, Text: "I'll list the files for you."},
						{
							Kind: llm.ContentToolCall,
							ToolCall: &llm.ToolCallData{
								ID:        "call-1",
								Name:      "shell",
								Arguments: json.RawMessage(`{"command":"ls /app"}`),
							},
						},
						{
							Kind: llm.ContentToolCall,
							ToolCall: &llm.ToolCallData{
								ID:        "call-2",
								Name:      "read_file",
								Arguments: json.RawMessage(`{"path":"/app/main.go","offset":0}`),
							},
						},
					},
				},
				Timestamp: ts.Add(1 * time.Second),
				Usage:     llm.Usage{InputTokens: 200, OutputTokens: 80},
			},
		},
		{
			Kind: "entry",
			Seq:  2,
			Turn: schema.Turn{
				Kind: schema.TurnToolResults,
				Message: llm.Message{
					Role: llm.RoleTool,
					Content: []llm.ContentPart{
						{
							Kind: llm.ContentToolResult,
							ToolResult: &llm.ToolResultData{
								ToolCallID: "call-1",
								Content:    "main.go\ngo.mod\n",
								DurationMS: 150,
							},
						},
						{
							Kind: llm.ContentToolResult,
							ToolResult: &llm.ToolResultData{
								ToolCallID: "call-2",
								Content:    "package main\n",
								DurationMS: 45,
							},
						},
					},
				},
				Timestamp: ts.Add(2 * time.Second),
			},
		},
	}

	traj := Convert(header, entries, Options{})

	// ASSISTANT + TOOL_RESULTS should merge into one step → 2 total steps (user + agent).
	if len(traj.Steps) != 2 {
		t.Fatalf("len(Steps) = %d, want 2", len(traj.Steps))
	}

	agentStep := traj.Steps[1]

	// Source and text
	if agentStep.Source != "agent" {
		t.Errorf("agentStep.Source = %q, want %q", agentStep.Source, "agent")
	}
	if agentStep.Message != "I'll list the files for you." {
		t.Errorf("agentStep.Message = %q, want %q", agentStep.Message, "I'll list the files for you.")
	}

	// Tool calls
	if len(agentStep.ToolCalls) != 2 {
		t.Fatalf("len(ToolCalls) = %d, want 2", len(agentStep.ToolCalls))
	}

	tc1 := agentStep.ToolCalls[0]
	if tc1.ToolCallID != "call-1" {
		t.Errorf("ToolCalls[0].ToolCallID = %q, want %q", tc1.ToolCallID, "call-1")
	}
	if tc1.FunctionName != "shell" {
		t.Errorf("ToolCalls[0].FunctionName = %q, want %q", tc1.FunctionName, "shell")
	}
	if tc1.Arguments["command"] != "ls /app" {
		t.Errorf("ToolCalls[0].Arguments[command] = %v, want %q", tc1.Arguments["command"], "ls /app")
	}

	tc2 := agentStep.ToolCalls[1]
	if tc2.ToolCallID != "call-2" {
		t.Errorf("ToolCalls[1].ToolCallID = %q, want %q", tc2.ToolCallID, "call-2")
	}
	if tc2.FunctionName != "read_file" {
		t.Errorf("ToolCalls[1].FunctionName = %q, want %q", tc2.FunctionName, "read_file")
	}
	if tc2.Arguments["path"] != "/app/main.go" {
		t.Errorf("ToolCalls[1].Arguments[path] = %v, want %q", tc2.Arguments["path"], "/app/main.go")
	}
	// Verify numeric argument parsed correctly (JSON numbers become float64 in map[string]any)
	if tc2.Arguments["offset"] != float64(0) {
		t.Errorf("ToolCalls[1].Arguments[offset] = %v (%T), want float64(0)", tc2.Arguments["offset"], tc2.Arguments["offset"])
	}

	// Observation (merged from TOOL_RESULTS)
	if agentStep.Observation == nil {
		t.Fatal("agentStep.Observation is nil")
	}
	if len(agentStep.Observation.Results) != 2 {
		t.Fatalf("len(Observation.Results) = %d, want 2", len(agentStep.Observation.Results))
	}

	r1 := agentStep.Observation.Results[0]
	if r1.SourceCallID != "call-1" {
		t.Errorf("Results[0].SourceCallID = %q, want %q", r1.SourceCallID, "call-1")
	}
	if r1.Content != "main.go\ngo.mod\n" {
		t.Errorf("Results[0].Content = %q, want %q", r1.Content, "main.go\ngo.mod\n")
	}

	r2 := agentStep.Observation.Results[1]
	if r2.SourceCallID != "call-2" {
		t.Errorf("Results[1].SourceCallID = %q, want %q", r2.SourceCallID, "call-2")
	}
	if r2.Content != "package main\n" {
		t.Errorf("Results[1].Content = %q, want %q", r2.Content, "package main\n")
	}

	// Tool durations in step.Extra
	durMap, ok := agentStep.Extra["tool_durations_ms"].(map[string]int64)
	if !ok {
		t.Fatalf("Extra[tool_durations_ms] type = %T, want map[string]int64", agentStep.Extra["tool_durations_ms"])
	}
	if durMap["call-1"] != 150 {
		t.Errorf("tool_durations_ms[call-1] = %d, want 150", durMap["call-1"])
	}
	if durMap["call-2"] != 45 {
		t.Errorf("tool_durations_ms[call-2] = %d, want 45", durMap["call-2"])
	}

	// No tool errors in this case
	if _, hasErrors := agentStep.Extra["tool_errors"]; hasErrors {
		t.Errorf("Extra[tool_errors] should not be present for successful tool calls")
	}

	// Metrics still populated
	if agentStep.Metrics == nil {
		t.Fatal("agentStep.Metrics is nil")
	}
	if agentStep.Metrics.PromptTokens != 200 {
		t.Errorf("Metrics.PromptTokens = %d, want 200", agentStep.Metrics.PromptTokens)
	}
	if agentStep.Metrics.CompletionTokens != 80 {
		t.Errorf("Metrics.CompletionTokens = %d, want 80", agentStep.Metrics.CompletionTokens)
	}

	// FinalMetrics totals
	if traj.FinalMetrics.TotalSteps != 2 {
		t.Errorf("FinalMetrics.TotalSteps = %d, want 2", traj.FinalMetrics.TotalSteps)
	}
	if traj.FinalMetrics.TotalPromptTokens != 200 {
		t.Errorf("FinalMetrics.TotalPromptTokens = %d, want 200", traj.FinalMetrics.TotalPromptTokens)
	}
}

func TestConvertToATIF_AttentionResolutionIsTransparentToToolRound(t *testing.T) {
	const (
		callID      = "call-through-private-marker"
		attentionID = "private-attention-id"
	)
	marker := schema.NewTurn(schema.TurnAttentionResolution, llm.System("Attention resolved."))
	marker.AttentionResolution = &schema.AttentionResolutionInfo{AttentionID: attentionID, Disposition: "consumed"}
	entries := []transcript.Entry{
		{Kind: "entry", Seq: 0, Turn: schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{
			Kind:     llm.ContentToolCall,
			ToolCall: &llm.ToolCallData{ID: callID, Name: "probe", Arguments: json.RawMessage(`{"value":"visible"}`)},
		}}})},
		{Kind: "entry", Seq: 1, Turn: marker},
		{Kind: "entry", Seq: 2, Turn: schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed(callID, "probe", "visible result", false))},
	}

	traj := Convert(transcript.Header{SessionID: "session-private-marker"}, entries, Options{})
	if len(traj.Steps) != 1 {
		t.Fatalf("steps = %#v, want one assistant/tool-result step", traj.Steps)
	}
	step := traj.Steps[0]
	if len(step.ToolCalls) != 1 || step.ToolCalls[0].ToolCallID != callID || step.Observation == nil || len(step.Observation.Results) != 1 || step.Observation.Results[0].Content != "visible result" {
		t.Fatalf("projected tool round = %#v", step)
	}
	encoded, err := json.Marshal(traj)
	if err != nil {
		t.Fatalf("marshal trajectory: %v", err)
	}
	for _, private := range []string{attentionID, "Attention resolved.", "attention_resolution"} {
		if strings.Contains(string(encoded), private) {
			t.Fatalf("ATIF leaked private resolution metadata %q: %s", private, encoded)
		}
	}
}

func TestConvertToATIF_ToolError(t *testing.T) {
	ts := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

	header := testHeader("sess-err", "gpt-5.3-codex", "v0.2.0", "openai")

	entries := []transcript.Entry{
		{
			Kind: "entry",
			Seq:  0,
			Turn: schema.Turn{
				Kind:      schema.TurnUserInput,
				Message:   llm.User("Delete the file"),
				Timestamp: ts,
			},
		},
		{
			Kind: "entry",
			Seq:  1,
			Turn: schema.Turn{
				Kind: schema.TurnAssistant,
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentPart{
						{Kind: llm.ContentText, Text: "Deleting the file."},
						{
							Kind: llm.ContentToolCall,
							ToolCall: &llm.ToolCallData{
								ID:        "call-ok",
								Name:      "shell",
								Arguments: json.RawMessage(`{"command":"ls"}`),
							},
						},
						{
							Kind: llm.ContentToolCall,
							ToolCall: &llm.ToolCallData{
								ID:        "call-err",
								Name:      "shell",
								Arguments: json.RawMessage(`{"command":"rm /protected"}`),
							},
						},
					},
				},
				Timestamp: ts.Add(1 * time.Second),
			},
		},
		{
			Kind: "entry",
			Seq:  2,
			Turn: schema.Turn{
				Kind: schema.TurnToolResults,
				Message: llm.Message{
					Role: llm.RoleTool,
					Content: []llm.ContentPart{
						{
							Kind: llm.ContentToolResult,
							ToolResult: &llm.ToolResultData{
								ToolCallID: "call-ok",
								Content:    "file1.txt\nfile2.txt\n",
								DurationMS: 50,
							},
						},
						{
							Kind: llm.ContentToolResult,
							ToolResult: &llm.ToolResultData{
								ToolCallID: "call-err",
								Content:    "permission denied",
								IsError:    true,
								DurationMS: 12,
							},
						},
					},
				},
				Timestamp: ts.Add(2 * time.Second),
			},
		},
	}

	traj := Convert(header, entries, Options{})

	if len(traj.Steps) != 2 {
		t.Fatalf("len(Steps) = %d, want 2", len(traj.Steps))
	}

	agentStep := traj.Steps[1]

	// Observation present with both results
	if agentStep.Observation == nil {
		t.Fatal("agentStep.Observation is nil")
	}
	if len(agentStep.Observation.Results) != 2 {
		t.Fatalf("len(Observation.Results) = %d, want 2", len(agentStep.Observation.Results))
	}

	// Verify error result content
	errResult := agentStep.Observation.Results[1]
	if errResult.SourceCallID != "call-err" {
		t.Errorf("error result SourceCallID = %q, want %q", errResult.SourceCallID, "call-err")
	}
	if errResult.Content != "permission denied" {
		t.Errorf("error result Content = %q, want %q", errResult.Content, "permission denied")
	}

	// tool_errors should flag only the errored call
	errFlags, ok := agentStep.Extra["tool_errors"].(map[string]bool)
	if !ok {
		t.Fatalf("Extra[tool_errors] type = %T, want map[string]bool", agentStep.Extra["tool_errors"])
	}
	if !errFlags["call-err"] {
		t.Errorf("tool_errors[call-err] = false, want true")
	}
	if errFlags["call-ok"] {
		t.Errorf("tool_errors[call-ok] = true, want absent or false")
	}
	if len(errFlags) != 1 {
		t.Errorf("len(tool_errors) = %d, want 1 (only errored calls)", len(errFlags))
	}

	// tool_durations_ms should have both
	durMap, ok := agentStep.Extra["tool_durations_ms"].(map[string]int64)
	if !ok {
		t.Fatalf("Extra[tool_durations_ms] type = %T, want map[string]int64", agentStep.Extra["tool_durations_ms"])
	}
	if durMap["call-ok"] != 50 {
		t.Errorf("tool_durations_ms[call-ok] = %d, want 50", durMap["call-ok"])
	}
	if durMap["call-err"] != 12 {
		t.Errorf("tool_durations_ms[call-err] = %d, want 12", durMap["call-err"])
	}
}

func TestConvertToATIF_ThinkingContent(t *testing.T) {
	ts := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

	header := testHeader("sess-think", "claude-sonnet-4-20250514", "v0.3.0", "anthropic")

	entries := []transcript.Entry{
		{
			Kind: "entry",
			Seq:  0,
			Turn: schema.Turn{
				Kind:      schema.TurnUserInput,
				Message:   llm.User("Explain recursion"),
				Timestamp: ts,
			},
		},
		{
			Kind: "entry",
			Seq:  1,
			Turn: schema.Turn{
				Kind: schema.TurnAssistant,
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentPart{
						{
							Kind: llm.ContentThinking,
							Thinking: &llm.ThinkingData{
								Text:      "Let me think about how to explain recursion clearly...",
								Signature: "sig-abc",
							},
						},
						{Kind: llm.ContentText, Text: "Recursion is when a function calls itself."},
					},
				},
				Timestamp: ts.Add(2 * time.Second),
				Usage:     llm.Usage{InputTokens: 50, OutputTokens: 30},
			},
		},
	}

	traj := Convert(header, entries, Options{})

	if len(traj.Steps) != 2 {
		t.Fatalf("len(Steps) = %d, want 2", len(traj.Steps))
	}

	agentStep := traj.Steps[1]
	if agentStep.Source != "agent" {
		t.Errorf("Source = %q, want %q", agentStep.Source, "agent")
	}
	if agentStep.Message != "Recursion is when a function calls itself." {
		t.Errorf("Message = %q, want %q", agentStep.Message, "Recursion is when a function calls itself.")
	}
	if agentStep.ReasoningContent != "Let me think about how to explain recursion clearly..." {
		t.Errorf("ReasoningContent = %q, want thinking text", agentStep.ReasoningContent)
	}
	if agentStep.Extra["thinking_signature"] != "sig-abc" {
		t.Errorf("Extra[thinking_signature] = %v, want %q", agentStep.Extra["thinking_signature"], "sig-abc")
	}
	if _, ok := agentStep.Extra["has_redacted_thinking"]; ok {
		t.Errorf("non-redacted thinking should not set has_redacted_thinking")
	}

	// Redacted thinking: separate entry using ContentRedThinking kind
	entries[1].Turn.Message.Content = []llm.ContentPart{
		{Kind: llm.ContentRedThinking},
		{Kind: llm.ContentText, Text: "Here is the answer."},
	}

	traj2 := Convert(header, entries, Options{})
	agentStep2 := traj2.Steps[1]
	if agentStep2.Extra["has_redacted_thinking"] != true {
		t.Errorf("Extra[has_redacted_thinking] = %v, want true (ContentRedThinking)", agentStep2.Extra["has_redacted_thinking"])
	}
	if agentStep2.ReasoningContent != "" {
		t.Errorf("ReasoningContent = %q, want empty for redacted thinking", agentStep2.ReasoningContent)
	}
	if agentStep2.Message != "Here is the answer." {
		t.Errorf("Message = %q, want %q", agentStep2.Message, "Here is the answer.")
	}

	// Redacted thinking via ThinkingData.Redacted flag
	entries[1].Turn.Message.Content = []llm.ContentPart{
		{
			Kind: llm.ContentThinking,
			Thinking: &llm.ThinkingData{
				Redacted: true,
			},
		},
		{Kind: llm.ContentText, Text: "Answer with redacted flag."},
	}

	traj3 := Convert(header, entries, Options{})
	agentStep3 := traj3.Steps[1]
	if agentStep3.Extra["has_redacted_thinking"] != true {
		t.Errorf("Extra[has_redacted_thinking] = %v, want true (Redacted flag)", agentStep3.Extra["has_redacted_thinking"])
	}
	if agentStep3.Message != "Answer with redacted flag." {
		t.Errorf("Message = %q, want %q", agentStep3.Message, "Answer with redacted flag.")
	}
}

func TestConvertToATIF_CheckpointAndSummary(t *testing.T) {
	ts := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

	header := testHeader("sess-compact", "gpt-5.3-codex", "v0.3.0", "openai")

	entries := []transcript.Entry{
		{
			Kind: "entry",
			Seq:  0,
			Turn: schema.Turn{
				Kind:      schema.TurnCheckpoint,
				Message:   llm.User("Checkpoint: 5 tool calls executed, 3 files modified."),
				Timestamp: ts,
			},
		},
		{
			Kind: "entry",
			Seq:  1,
			Turn: schema.Turn{
				Kind:      schema.TurnSummary,
				Message:   llm.User("Summary: The agent refactored the auth module."),
				Timestamp: ts.Add(1 * time.Second),
			},
		},
	}

	traj := Convert(header, entries, Options{})

	if len(traj.Steps) != 2 {
		t.Fatalf("len(Steps) = %d, want 2", len(traj.Steps))
	}

	// Checkpoint step
	cp := traj.Steps[0]
	if cp.StepID != 1 {
		t.Errorf("checkpoint StepID = %d, want 1", cp.StepID)
	}
	if cp.Source != "system" {
		t.Errorf("checkpoint Source = %q, want %q", cp.Source, "system")
	}
	if cp.Extra["evener_kind"] != "checkpoint" {
		t.Errorf("checkpoint Extra[evener_kind] = %v, want %q", cp.Extra["evener_kind"], "checkpoint")
	}
	if cp.Message != "Checkpoint: 5 tool calls executed, 3 files modified." {
		t.Errorf("checkpoint Message = %q, want checkpoint text", cp.Message)
	}

	// Summary step
	sm := traj.Steps[1]
	if sm.StepID != 2 {
		t.Errorf("summary StepID = %d, want 2", sm.StepID)
	}
	if sm.Source != "system" {
		t.Errorf("summary Source = %q, want %q", sm.Source, "system")
	}
	if sm.Extra["evener_kind"] != "summary" {
		t.Errorf("summary Extra[evener_kind] = %v, want %q", sm.Extra["evener_kind"], "summary")
	}
	if sm.Message != "Summary: The agent refactored the auth module." {
		t.Errorf("summary Message = %q, want summary text", sm.Message)
	}
}

func TestConvertToATIF_ModelSwitch(t *testing.T) {
	ts := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

	header := testHeader("sess-switch", "gpt-5.5", "v0.3.0", "openai")

	entries := []transcript.Entry{
		{
			Kind: "entry",
			Seq:  0,
			Turn: schema.Turn{
				Kind:      schema.TurnModelSwitch,
				Message:   llm.User("Switched model: anthropic/claude-opus-4-6 → openai/gpt-5.5"),
				Timestamp: ts,
			},
		},
	}

	traj := Convert(header, entries, Options{})

	if len(traj.Steps) != 1 {
		t.Fatalf("len(Steps) = %d, want 1", len(traj.Steps))
	}

	step := traj.Steps[0]
	if step.StepID != 1 {
		t.Errorf("model-switch StepID = %d, want 1", step.StepID)
	}
	if step.Source != "system" {
		t.Errorf("model-switch Source = %q, want %q", step.Source, "system")
	}
	if step.Extra["evener_kind"] != "model_switch" {
		t.Errorf("model-switch Extra[evener_kind] = %v, want %q", step.Extra["evener_kind"], "model_switch")
	}
	if step.Message != "Switched model: anthropic/claude-opus-4-6 → openai/gpt-5.5" {
		t.Errorf("model-switch Message = %q, want marker text", step.Message)
	}
}

func TestConvertToATIF_EmptyTranscript(t *testing.T) {
	header := testHeader("sess-empty", "gpt-5.3-codex", "v0.1.0", "openai")

	traj := Convert(header, nil, Options{})

	if traj.SchemaVersion != "ATIF-v1.7" {
		t.Errorf("SchemaVersion = %q, want %q", traj.SchemaVersion, "ATIF-v1.7")
	}
	if traj.SessionID != "sess-empty" {
		t.Errorf("SessionID = %q, want %q", traj.SessionID, "sess-empty")
	}
	if len(traj.Steps) != 0 {
		t.Errorf("len(Steps) = %d, want 0", len(traj.Steps))
	}
	if traj.FinalMetrics == nil {
		t.Fatal("FinalMetrics is nil")
	}
	if traj.FinalMetrics.TotalSteps != 0 {
		t.Errorf("FinalMetrics.TotalSteps = %d, want 0", traj.FinalMetrics.TotalSteps)
	}
	if traj.FinalMetrics.TotalPromptTokens != 0 {
		t.Errorf("FinalMetrics.TotalPromptTokens = %d, want 0", traj.FinalMetrics.TotalPromptTokens)
	}

	// JSON round-trip: steps should be null or empty array (not an error)
	data, err := json.Marshal(traj)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	// Agent and extra should be present
	if raw["agent"] == nil {
		t.Error("agent is nil in JSON")
	}
	if raw["extra"] == nil {
		t.Error("extra is nil in JSON")
	}
}

func TestConvertToATIF_MissingBuildVersion(t *testing.T) {
	header := transcript.Header{
		SessionID: "sess-noversion",
		Model:     "gpt-5.3-codex",
		ProfileID: "openai",
		// BuildVersion deliberately empty
	}

	traj := Convert(header, nil, Options{})

	if traj.Agent.Version != "unknown" {
		t.Errorf("Agent.Version = %q, want %q", traj.Agent.Version, "unknown")
	}
}

func TestConvertToATIF_SteeringTurn(t *testing.T) {
	ts := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

	header := testHeader("sess-steer", "gpt-5.3-codex", "v0.3.0", "openai")

	entries := []transcript.Entry{
		{
			Kind: "entry",
			Seq:  0,
			Turn: schema.Turn{
				Kind:      schema.TurnSteering,
				Message:   llm.User("You are now in verification mode."),
				Timestamp: ts,
			},
		},
	}

	traj := Convert(header, entries, Options{})

	if len(traj.Steps) != 1 {
		t.Fatalf("len(Steps) = %d, want 1", len(traj.Steps))
	}

	step := traj.Steps[0]
	if step.Source != "system" {
		t.Errorf("Source = %q, want %q", step.Source, "system")
	}
	if step.Message != "You are now in verification mode." {
		t.Errorf("Message = %q, want steering text", step.Message)
	}
	if step.Timestamp != "2026-03-01T10:00:00Z" {
		t.Errorf("Timestamp = %q, want %q", step.Timestamp, "2026-03-01T10:00:00Z")
	}
	// Steering turns should NOT have evener_kind (unlike checkpoint/summary)
	if _, has := step.Extra["evener_kind"]; has {
		t.Errorf("Extra[evener_kind] = %v, steering turns should not have evener_kind", step.Extra["evener_kind"])
	}
}

func TestConvertToATIF_OrphanedToolResults(t *testing.T) {
	ts := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

	header := testHeader("sess-orphan", "gpt-5.3-codex", "v0.3.0", "openai")

	// TOOL_RESULTS without a preceding ASSISTANT turn
	entries := []transcript.Entry{
		{
			Kind: "entry",
			Seq:  0,
			Turn: schema.Turn{
				Kind: schema.TurnToolResults,
				Message: llm.Message{
					Role: llm.RoleTool,
					Content: []llm.ContentPart{
						{
							Kind: llm.ContentToolResult,
							ToolResult: &llm.ToolResultData{
								ToolCallID: "orphan-call-1",
								Content:    "orphaned result",
								DurationMS: 100,
							},
						},
					},
				},
				Timestamp: ts,
			},
		},
	}

	traj := Convert(header, entries, Options{})

	if len(traj.Steps) != 1 {
		t.Fatalf("len(Steps) = %d, want 1", len(traj.Steps))
	}

	step := traj.Steps[0]
	if step.StepID != 1 {
		t.Errorf("StepID = %d, want 1", step.StepID)
	}
	// ATIF forbids an observation on a non-agent step and requires every
	// observation source_call_id to reference a tool_call in the same step.
	// An orphaned tool result has no originating tool_call, so it is emitted as
	// an agent step with the source_call_id nulled; the original ids are kept
	// in extra for traceability.
	if step.Source != "agent" {
		t.Errorf("Source = %q, want %q", step.Source, "agent")
	}
	if step.Extra["evener_kind"] != "orphaned_tool_results" {
		t.Errorf("Extra[evener_kind] = %v, want %q", step.Extra["evener_kind"], "orphaned_tool_results")
	}
	if step.Observation == nil {
		t.Fatal("Observation is nil")
	}
	if len(step.Observation.Results) != 1 {
		t.Fatalf("len(Observation.Results) = %d, want 1", len(step.Observation.Results))
	}
	if step.Observation.Results[0].SourceCallID != "" {
		t.Errorf("Results[0].SourceCallID = %q, want empty (nulled)", step.Observation.Results[0].SourceCallID)
	}
	origIDs, ok := step.Extra["orphaned_source_call_ids"].([]string)
	if !ok {
		t.Fatalf("Extra[orphaned_source_call_ids] type = %T, want []string", step.Extra["orphaned_source_call_ids"])
	}
	if len(origIDs) != 1 || origIDs[0] != "orphan-call-1" {
		t.Errorf("Extra[orphaned_source_call_ids] = %v, want [orphan-call-1]", origIDs)
	}
	if step.Observation.Results[0].Content != "orphaned result" {
		t.Errorf("Results[0].Content = %q, want %q", step.Observation.Results[0].Content, "orphaned result")
	}

	// Duration should be captured
	durMap, ok := step.Extra["tool_durations_ms"].(map[string]int64)
	if !ok {
		t.Fatalf("Extra[tool_durations_ms] type = %T, want map[string]int64", step.Extra["tool_durations_ms"])
	}
	if durMap["orphan-call-1"] != 100 {
		t.Errorf("tool_durations_ms[orphan-call-1] = %d, want 100", durMap["orphan-call-1"])
	}
}

func TestConvertToATIF_WebSearch(t *testing.T) {
	ts := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

	header := testHeader("sess-web", "gpt-5.3-codex", "v0.3.0", "openai")

	entries := []transcript.Entry{
		{
			Kind: "entry",
			Seq:  0,
			Turn: schema.Turn{
				Kind:      schema.TurnUserInput,
				Message:   llm.User("Search for Go testing best practices"),
				Timestamp: ts,
			},
		},
		{
			Kind: "entry",
			Seq:  1,
			Turn: schema.Turn{
				Kind: schema.TurnAssistant,
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentPart{
						{
							Kind:      llm.ContentWebSearch,
							WebSearch: &llm.WebSearchData{Query: "Go testing best practices 2026"},
						},
						{Kind: llm.ContentText, Text: "Here are the results from my search."},
					},
				},
				Timestamp: ts.Add(3 * time.Second),
				Usage:     llm.Usage{InputTokens: 80, OutputTokens: 40},
			},
		},
	}

	traj := Convert(header, entries, Options{})

	if len(traj.Steps) != 2 {
		t.Fatalf("len(Steps) = %d, want 2", len(traj.Steps))
	}

	agentStep := traj.Steps[1]
	if agentStep.Message != "Here are the results from my search." {
		t.Errorf("Message = %q, want search result text", agentStep.Message)
	}

	wsRaw, ok := agentStep.Extra["web_searches"]
	if !ok {
		t.Fatal("Extra[web_searches] not present")
	}
	wsList, ok := wsRaw.([]any)
	if !ok {
		t.Fatalf("Extra[web_searches] type = %T, want []any", wsRaw)
	}
	if len(wsList) != 1 {
		t.Fatalf("len(web_searches) = %d, want 1", len(wsList))
	}
	wsEntry, ok := wsList[0].(map[string]any)
	if !ok {
		t.Fatalf("web_searches[0] type = %T, want map[string]any", wsList[0])
	}
	if wsEntry["query"] != "Go testing best practices 2026" {
		t.Errorf("web_searches[0].query = %v, want %q", wsEntry["query"], "Go testing best practices 2026")
	}
}

func TestConvertToATIF_MultiRound(t *testing.T) {
	ts := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	cacheRead := 20

	header := testHeader("sess-multi", "gpt-5.3-codex", "v0.3.0", "openai")

	entries := []transcript.Entry{
		// Round 1: USER
		{
			Kind: "entry",
			Seq:  0,
			Turn: schema.Turn{
				Kind:      schema.TurnUserInput,
				Message:   llm.User("List files"),
				Timestamp: ts,
			},
		},
		// Round 1: ASSISTANT with tool call
		{
			Kind: "entry",
			Seq:  1,
			Turn: schema.Turn{
				Kind: schema.TurnAssistant,
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentPart{
						{Kind: llm.ContentText, Text: "Listing files."},
						{
							Kind: llm.ContentToolCall,
							ToolCall: &llm.ToolCallData{
								ID:        "mc-1",
								Name:      "shell",
								Arguments: json.RawMessage(`{"command":"ls"}`),
							},
						},
					},
				},
				Timestamp: ts.Add(1 * time.Second),
				Usage: llm.Usage{
					InputTokens:     100,
					OutputTokens:    40,
					CacheReadTokens: &cacheRead,
				},
			},
		},
		// Round 1: TOOL_RESULTS (merged with preceding ASSISTANT)
		{
			Kind: "entry",
			Seq:  2,
			Turn: schema.Turn{
				Kind: schema.TurnToolResults,
				Message: llm.Message{
					Role: llm.RoleTool,
					Content: []llm.ContentPart{
						{
							Kind: llm.ContentToolResult,
							ToolResult: &llm.ToolResultData{
								ToolCallID: "mc-1",
								Content:    "main.go\ngo.mod\n",
								DurationMS: 50,
							},
						},
					},
				},
				Timestamp: ts.Add(2 * time.Second),
			},
		},
		// Round 2: ASSISTANT (follow-up, no tool call)
		{
			Kind: "entry",
			Seq:  3,
			Turn: schema.Turn{
				Kind: schema.TurnAssistant,
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentPart{
						{Kind: llm.ContentText, Text: "Found 2 files: main.go and go.mod."},
					},
				},
				Timestamp: ts.Add(3 * time.Second),
				Usage:     llm.Usage{InputTokens: 150, OutputTokens: 25},
			},
		},
	}

	traj := Convert(header, entries, Options{})

	// USER + ASSISTANT/TOOL_RESULTS (merged) + ASSISTANT = 3 steps
	if len(traj.Steps) != 3 {
		t.Fatalf("len(Steps) = %d, want 3", len(traj.Steps))
	}

	// Verify sequential step IDs
	for i, step := range traj.Steps {
		expected := i + 1
		if step.StepID != expected {
			t.Errorf("Steps[%d].StepID = %d, want %d", i, step.StepID, expected)
		}
	}

	// Step 1: user
	if traj.Steps[0].Source != "user" {
		t.Errorf("Steps[0].Source = %q, want %q", traj.Steps[0].Source, "user")
	}

	// Step 2: agent with tool call + observation
	s2 := traj.Steps[1]
	if s2.Source != "agent" {
		t.Errorf("Steps[1].Source = %q, want %q", s2.Source, "agent")
	}
	if len(s2.ToolCalls) != 1 {
		t.Fatalf("Steps[1] len(ToolCalls) = %d, want 1", len(s2.ToolCalls))
	}
	if s2.Observation == nil {
		t.Fatal("Steps[1].Observation is nil")
	}
	if s2.Metrics.CachedTokens != 20 {
		t.Errorf("Steps[1].Metrics.CachedTokens = %d, want 20", s2.Metrics.CachedTokens)
	}

	// Step 3: agent follow-up (no tools)
	s3 := traj.Steps[2]
	if s3.Source != "agent" {
		t.Errorf("Steps[2].Source = %q, want %q", s3.Source, "agent")
	}
	if s3.Message != "Found 2 files: main.go and go.mod." {
		t.Errorf("Steps[2].Message = %q, want follow-up text", s3.Message)
	}
	if len(s3.ToolCalls) != 0 {
		t.Errorf("Steps[2] len(ToolCalls) = %d, want 0", len(s3.ToolCalls))
	}
	if s3.Observation != nil {
		t.Errorf("Steps[2].Observation should be nil")
	}

	// FinalMetrics: totals from both assistant turns
	fm := traj.FinalMetrics
	if fm == nil {
		t.Fatal("FinalMetrics is nil")
	}
	if fm.TotalSteps != 3 {
		t.Errorf("FinalMetrics.TotalSteps = %d, want 3", fm.TotalSteps)
	}
	// Inclusive prompt tokens: 100 + 20 cache-read + 150 = 270.
	if fm.TotalPromptTokens != 270 {
		t.Errorf("FinalMetrics.TotalPromptTokens = %d, want 270 inclusive prompt tokens", fm.TotalPromptTokens)
	}
	// 40 + 25 = 65 completion tokens
	if fm.TotalCompletionTokens != 65 {
		t.Errorf("FinalMetrics.TotalCompletionTokens = %d, want 65", fm.TotalCompletionTokens)
	}
	// Only step 2 has cached tokens: 20
	if fm.TotalCachedTokens != 20 {
		t.Errorf("FinalMetrics.TotalCachedTokens = %d, want 20", fm.TotalCachedTokens)
	}
}

// TestConvertToATIF_FinalMetricsPromptWireVolume pins ATIF's inclusive prompt
// token definition: prompt_tokens / total_prompt_tokens count every prompt
// token including cached ones, and cached_tokens / total_cached_tokens are the
// cache-read subset. The cache-miss figure the exporter used to publish as
// total_prompt_tokens stays available as final_metrics.extra.cache_miss_tokens.
func TestConvertToATIF_FinalMetricsPromptWireVolume(t *testing.T) {
	ts := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	cacheRead1, cacheRead2 := 500, 300
	cacheWrite, cacheWrite1h := 40, 10

	header := transcript.Header{SessionID: "sess-wire", Model: "claude-sonnet"}
	entries := []transcript.Entry{
		{Kind: "entry", Seq: 0, Turn: schema.Turn{
			Kind:      schema.TurnAssistant,
			Message:   llm.Assistant("first"),
			Timestamp: ts,
			Usage: llm.Usage{
				InputTokens:        1000,
				OutputTokens:       100,
				TotalTokens:        1650,
				CacheReadTokens:    &cacheRead1,
				CacheWriteTokens:   &cacheWrite,
				CacheWrite1hTokens: &cacheWrite1h,
			},
		}},
		{Kind: "entry", Seq: 1, Turn: schema.Turn{
			Kind:      schema.TurnAssistant,
			Message:   llm.Assistant("second"),
			Timestamp: ts.Add(time.Second),
			Usage: llm.Usage{
				InputTokens:     200,
				OutputTokens:    50,
				TotalTokens:     550,
				CacheReadTokens: &cacheRead2,
			},
		}},
	}

	traj := Convert(header, entries, Options{})
	fm := traj.FinalMetrics
	if fm == nil {
		t.Fatal("FinalMetrics is nil")
	}
	// Prompt totals are inclusive: cache-miss + cache-read + cache-write +
	// cache-write-1h across both steps.
	if fm.TotalPromptTokens != 2050 {
		t.Errorf("FinalMetrics.TotalPromptTokens = %d, want 2050 inclusive prompt tokens", fm.TotalPromptTokens)
	}
	if fm.TotalCompletionTokens != 150 {
		t.Errorf("FinalMetrics.TotalCompletionTokens = %d, want 150", fm.TotalCompletionTokens)
	}
	if fm.TotalCachedTokens != 800 {
		t.Errorf("FinalMetrics.TotalCachedTokens = %d, want 800 cache-read tokens (a subset of prompt)", fm.TotalCachedTokens)
	}
	// The documented non-cached split must stay non-negative and cover every
	// prompt token that was not a cache read: cache-miss plus both cache writes.
	if nonCached := fm.TotalPromptTokens - fm.TotalCachedTokens; nonCached != 1250 {
		t.Errorf("TotalPromptTokens - TotalCachedTokens = %d, want 1250", nonCached)
	}

	// Per-step metrics use the same inclusive definition, so the final totals
	// are the sums of the steps and cached_tokens stays a subset of
	// prompt_tokens at both levels.
	wantStepPrompt := []int{1550, 500}
	wantStepCached := []int{500, 300}
	for i, want := range wantStepPrompt {
		metrics := traj.Steps[i].Metrics
		if metrics == nil {
			t.Fatalf("Steps[%d].Metrics is nil", i)
		}
		if metrics.PromptTokens != want {
			t.Errorf("Steps[%d].Metrics.PromptTokens = %d, want %d inclusive prompt tokens", i, metrics.PromptTokens, want)
		}
		if metrics.CachedTokens != wantStepCached[i] {
			t.Errorf("Steps[%d].Metrics.CachedTokens = %d, want %d", i, metrics.CachedTokens, wantStepCached[i])
		}
		if metrics.CachedTokens > metrics.PromptTokens {
			t.Errorf("Steps[%d].Metrics.CachedTokens = %d exceeds PromptTokens %d", i, metrics.CachedTokens, metrics.PromptTokens)
		}
	}

	// The cache-miss split and the #4562 aliases are reported as their own
	// final-metrics keys. prompt_wire_tokens is now the same number as
	// total_prompt_tokens.
	extra := fm.Extra
	if extra == nil {
		t.Fatal("FinalMetrics.Extra is nil; want cache_miss_tokens, cache_read_tokens and prompt_wire_tokens")
	}
	if got := extra["cache_miss_tokens"]; got != 1200 {
		t.Errorf("FinalMetrics.Extra[cache_miss_tokens] = %v, want 1200", got)
	}
	if got := extra["cache_read_tokens"]; got != 800 {
		t.Errorf("FinalMetrics.Extra[cache_read_tokens] = %v, want 800", got)
	}
	if got := extra["prompt_wire_tokens"]; got != 2050 {
		t.Errorf("FinalMetrics.Extra[prompt_wire_tokens] = %v, want 2050", got)
	}

	// The exported JSON carries the same values under final_metrics.
	data, err := json.Marshal(traj)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var raw struct {
		FinalMetrics struct {
			TotalPromptTokens int            `json:"total_prompt_tokens"`
			TotalCachedTokens int            `json:"total_cached_tokens"`
			Extra             map[string]int `json:"extra"`
		} `json:"final_metrics"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if raw.FinalMetrics.TotalPromptTokens != 2050 || raw.FinalMetrics.TotalCachedTokens != 800 {
		t.Errorf("JSON final_metrics = %+v, want prompt 2050 and cached 800", raw.FinalMetrics)
	}
	if raw.FinalMetrics.Extra["cache_miss_tokens"] != 1200 || raw.FinalMetrics.Extra["cache_read_tokens"] != 800 || raw.FinalMetrics.Extra["prompt_wire_tokens"] != 2050 {
		t.Errorf("JSON final_metrics.extra = %v, want cache_miss_tokens 1200, cache_read_tokens 800 and prompt_wire_tokens 2050", raw.FinalMetrics.Extra)
	}

	// A trajectory with no usage reports explicit zeros rather than omitting
	// the keys, so an absent key always means an older exporter.
	empty := Convert(header, nil, Options{})
	if empty.FinalMetrics == nil || empty.FinalMetrics.Extra == nil {
		t.Fatal("empty trajectory FinalMetrics.Extra is nil; want explicit zero keys")
	}
	if got := empty.FinalMetrics.Extra["cache_miss_tokens"]; got != 0 {
		t.Errorf("empty trajectory cache_miss_tokens = %v, want 0", got)
	}
	if got := empty.FinalMetrics.Extra["cache_read_tokens"]; got != 0 {
		t.Errorf("empty trajectory cache_read_tokens = %v, want 0", got)
	}
	if got := empty.FinalMetrics.Extra["prompt_wire_tokens"]; got != 0 {
		t.Errorf("empty trajectory prompt_wire_tokens = %v, want 0", got)
	}
	emptyData, err := json.Marshal(empty)
	if err != nil {
		t.Fatalf("json.Marshal empty: %v", err)
	}
	var emptyRaw struct {
		FinalMetrics struct {
			Extra map[string]int `json:"extra"`
		} `json:"final_metrics"`
	}
	if err := json.Unmarshal(emptyData, &emptyRaw); err != nil {
		t.Fatalf("json.Unmarshal empty: %v", err)
	}
	for _, key := range []string{"cache_miss_tokens", "cache_read_tokens", "prompt_wire_tokens"} {
		got, ok := emptyRaw.FinalMetrics.Extra[key]
		if !ok {
			t.Errorf("empty trajectory JSON final_metrics.extra missing %q; want explicit zero", key)
			continue
		}
		if got != 0 {
			t.Errorf("empty trajectory JSON final_metrics.extra[%q] = %d, want 0", key, got)
		}
	}
}

// TestConvertToATIF_SkipsCompactionFoldCopies pins the fold-copy rule
// internal/apptranscript applies to usage totals: a compaction fold re-appends
// copies of the turns recorded during the fold after its markers, and those
// copies carry OriginalOrdinal. A trajectory has one step and one usage
// contribution per real turn, so the copies are neither steps nor spend.
func TestConvertToATIF_SkipsCompactionFoldCopies(t *testing.T) {
	ts := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	cacheRead, cacheWrite := 300, 10

	assistant := schema.Turn{
		Kind: schema.TurnAssistant,
		Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			{Kind: llm.ContentText, Text: "working"},
			{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "fold-call", Name: "shell", Arguments: json.RawMessage(`{"command":"ls"}`)}},
		}},
		Timestamp: ts.Add(time.Second),
		Usage: llm.Usage{
			InputTokens:      100,
			OutputTokens:     20,
			CacheReadTokens:  &cacheRead,
			CacheWriteTokens: &cacheWrite,
		},
	}
	results := schema.Turn{
		Kind: schema.TurnToolResults,
		Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "fold-call", Content: "out"}},
		}},
		Timestamp: ts.Add(2 * time.Second),
	}

	// The fold copies its post-snapshot pairs after its markers, stamping each
	// with the entry ordinal it copies.
	assistantCopy := assistant
	resultsCopy := results
	assistantOrdinal, resultsOrdinal := uint64(2), uint64(3)
	assistantCopy.OriginalOrdinal = &assistantOrdinal
	resultsCopy.OriginalOrdinal = &resultsOrdinal

	entries := []transcript.Entry{
		{Kind: "entry", Seq: 0, Turn: schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("start"), Timestamp: ts}},
		{Kind: "entry", Seq: 1, Turn: assistant},
		{Kind: "entry", Seq: 2, Turn: results},
		{Kind: "entry", Seq: 3, Turn: schema.Turn{Kind: schema.TurnCheckpoint, Message: llm.User("fold checkpoint"), Timestamp: ts.Add(3 * time.Second)}},
		{Kind: "entry", Seq: 4, Turn: schema.Turn{Kind: schema.TurnSummary, Message: llm.User("fold summary"), Timestamp: ts.Add(4 * time.Second)}},
		{Kind: "entry", Seq: 5, Turn: assistantCopy},
		{Kind: "entry", Seq: 6, Turn: resultsCopy},
		// A real turn recorded after the fold is written after the markers with
		// no OriginalOrdinal, and must survive. It also keeps the test from
		// passing for an exporter that drops everything after a marker.
		{Kind: "entry", Seq: 7, Turn: schema.Turn{
			Kind:      schema.TurnAssistant,
			Message:   llm.Assistant("after the fold"),
			Timestamp: ts.Add(5 * time.Second),
			Usage:     llm.Usage{InputTokens: 50, OutputTokens: 5},
		}},
	}

	traj := Convert(transcript.Header{SessionID: "sess-fold", Model: "claude-sonnet"}, entries, Options{})

	// user, the assistant/tool-result round, checkpoint, summary, the real turn
	// after the fold. The copied assistant and tool results are not a second
	// round.
	if len(traj.Steps) != 5 {
		t.Fatalf("len(Steps) = %d, want 5 with fold copies skipped: %+v", len(traj.Steps), traj.Steps)
	}
	if got := traj.Steps[1]; got.Source != "agent" || got.Observation == nil || len(got.Observation.Results) != 1 {
		t.Fatalf("Steps[1] = %+v, want the original assistant/tool-result round", got)
	}
	if got := traj.Steps[4]; got.Message != "after the fold" || got.Metrics == nil || got.Metrics.PromptTokens != 50 {
		t.Fatalf("Steps[4] = %+v, want the unmarked turn after the fold preserved", got)
	}

	fm := traj.FinalMetrics
	if fm == nil {
		t.Fatal("FinalMetrics is nil")
	}
	if fm.TotalSteps != 5 {
		t.Errorf("FinalMetrics.TotalSteps = %d, want 5", fm.TotalSteps)
	}
	// The copy carries the same usage as its original; counting it would double
	// all three totals. Prompt is inclusive: 100 cache-miss + 300 cache-read +
	// 10 cache-write, plus the post-fold turn's 50.
	if fm.TotalPromptTokens != 460 {
		t.Errorf("FinalMetrics.TotalPromptTokens = %d, want 460 counted once", fm.TotalPromptTokens)
	}
	if fm.TotalCompletionTokens != 25 {
		t.Errorf("FinalMetrics.TotalCompletionTokens = %d, want 25 counted once", fm.TotalCompletionTokens)
	}
	if fm.TotalCachedTokens != 300 {
		t.Errorf("FinalMetrics.TotalCachedTokens = %d, want 300 counted once", fm.TotalCachedTokens)
	}
	if got := fm.Extra["cache_miss_tokens"]; got != 150 {
		t.Errorf("FinalMetrics.Extra[cache_miss_tokens] = %v, want 150 counted once", got)
	}
}

// TestConvertToATIF_SkipsFoldCopyInSplitToolRound pins the split ordering a
// fold can leave behind: the original assistant is recorded before the markers,
// its copy lands after them, and its original tool results land after the copy
// because that write queued behind the fold. Skipping the copy leaves the
// results on the existing orphaned-tool-results path, which keeps the original
// call id in extra; the copy's usage is not counted.
func TestConvertToATIF_SkipsFoldCopyInSplitToolRound(t *testing.T) {
	ts := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	assistant := schema.Turn{
		Kind: schema.TurnAssistant,
		Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "split-call", Name: "shell", Arguments: json.RawMessage(`{"command":"ls"}`)}},
		}},
		Timestamp: ts.Add(time.Second),
		Usage:     llm.Usage{InputTokens: 10, OutputTokens: 1},
	}
	assistantCopy := assistant
	ordinal := uint64(2)
	assistantCopy.OriginalOrdinal = &ordinal
	results := schema.Turn{
		Kind: schema.TurnToolResults,
		Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "split-call", Content: "out"}},
		}},
		Timestamp: ts.Add(2 * time.Second),
	}

	entries := []transcript.Entry{
		{Kind: "entry", Seq: 0, Turn: schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("start"), Timestamp: ts}},
		{Kind: "entry", Seq: 1, Turn: assistant},
		{Kind: "entry", Seq: 2, Turn: schema.Turn{Kind: schema.TurnCheckpoint, Message: llm.User("fold checkpoint"), Timestamp: ts.Add(3 * time.Second)}},
		{Kind: "entry", Seq: 3, Turn: schema.Turn{Kind: schema.TurnSummary, Message: llm.User("fold summary"), Timestamp: ts.Add(4 * time.Second)}},
		{Kind: "entry", Seq: 4, Turn: assistantCopy},
		{Kind: "entry", Seq: 5, Turn: results},
	}

	traj := Convert(transcript.Header{SessionID: "sess-split-fold"}, entries, Options{})

	// user, the original assistant, checkpoint, summary, orphaned results. The
	// copy adds no step.
	if len(traj.Steps) != 5 {
		t.Fatalf("len(Steps) = %d, want 5 with the copy skipped: %+v", len(traj.Steps), traj.Steps)
	}
	if got := traj.Steps[1]; got.Observation != nil || len(got.ToolCalls) != 1 || got.ToolCalls[0].ToolCallID != "split-call" {
		t.Fatalf("Steps[1] = %+v, want the original assistant and no observation", got)
	}
	orphan := traj.Steps[4]
	if orphan.Extra["evener_kind"] != "orphaned_tool_results" || orphan.Observation == nil || len(orphan.Observation.Results) != 1 {
		t.Fatalf("Steps[4] = %+v, want orphaned tool results", orphan)
	}
	if got := orphan.Observation.Results[0].SourceCallID; got != "" {
		t.Errorf("orphaned result source_call_id = %q, want empty", got)
	}
	ids, ok := orphan.Extra["orphaned_source_call_ids"].([]string)
	if !ok || len(ids) != 1 || ids[0] != "split-call" {
		t.Errorf("orphaned_source_call_ids = %v, want [split-call]", orphan.Extra["orphaned_source_call_ids"])
	}
	if fm := traj.FinalMetrics; fm.TotalPromptTokens != 10 || fm.TotalCompletionTokens != 1 {
		t.Errorf("FinalMetrics = %+v, want the original turn's usage counted once", fm)
	}
}

func TestConvertToATIF_RawUsage(t *testing.T) {
	header := transcript.Header{SessionID: "sess-raw", Model: "gpt-5.3-codex"}
	entries := []transcript.Entry{
		{Kind: "entry", Seq: 0, Turn: schema.Turn{
			Kind: schema.TurnAssistant,
			Message: llm.Message{
				Role:    llm.RoleAssistant,
				Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "hello"}},
			},
			Timestamp: time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC),
			Usage: llm.Usage{
				InputTokens:  50,
				OutputTokens: 10,
				Raw: map[string]any{
					"prompt_tokens_details": map[string]any{"cached_tokens": 25},
					"some_provider_field":   "custom_value",
				},
			},
		}},
	}

	traj := Convert(header, entries, Options{})
	if len(traj.Steps) != 1 {
		t.Fatalf("len(Steps) = %d, want 1", len(traj.Steps))
	}
	m := traj.Steps[0].Metrics
	if m == nil {
		t.Fatal("Metrics is nil")
	}
	if m.Extra == nil {
		t.Fatal("Metrics.Extra is nil")
	}
	rawUsage, ok := m.Extra["raw_usage"].(map[string]any)
	if !ok {
		t.Fatalf("raw_usage type = %T, want map[string]any", m.Extra["raw_usage"])
	}
	if rawUsage["some_provider_field"] != "custom_value" {
		t.Errorf("raw_usage[some_provider_field] = %v", rawUsage["some_provider_field"])
	}
}

func TestConvertToATIF_WebSearchRaw(t *testing.T) {
	header := transcript.Header{SessionID: "sess-ws-raw", Model: "gpt-5.3-codex"}
	entries := []transcript.Entry{
		{Kind: "entry", Seq: 0, Turn: schema.Turn{
			Kind: schema.TurnAssistant,
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{Kind: llm.ContentText, Text: "searching"},
					{Kind: llm.ContentWebSearch, WebSearch: &llm.WebSearchData{
						Query: "golang testing",
						Raw:   json.RawMessage(`{"provider_data":"test123"}`),
					}},
				},
			},
			Timestamp: time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC),
		}},
	}

	traj := Convert(header, entries, Options{})
	if len(traj.Steps) != 1 {
		t.Fatalf("len(Steps) = %d, want 1", len(traj.Steps))
	}
	searches, ok := traj.Steps[0].Extra["web_searches"].([]any)
	if !ok {
		t.Fatalf("web_searches type = %T", traj.Steps[0].Extra["web_searches"])
	}
	if len(searches) != 1 {
		t.Fatalf("len(web_searches) = %d, want 1", len(searches))
	}
	ws := searches[0].(map[string]any)
	if ws["query"] != "golang testing" {
		t.Errorf("query = %v", ws["query"])
	}
	rawMsg, ok := ws["raw"].(json.RawMessage)
	if !ok {
		t.Fatalf("raw type = %T, want json.RawMessage", ws["raw"])
	}
	if string(rawMsg) != `{"provider_data":"test123"}` {
		t.Errorf("raw = %s", rawMsg)
	}
}

func TestConvertToATIF_ResponsesProviderHandlesRedacted(t *testing.T) {
	header := transcript.Header{SessionID: "sess-responses-redacted", Model: "gpt-5.3-codex"}
	entries := []transcript.Entry{
		{Kind: "entry", Seq: 0, Turn: schema.Turn{
			Kind:                            schema.TurnAssistant,
			Message:                         llm.Assistant("done"),
			ResponseID:                      "resp_raw_phase11",
			ResponseIDHash:                  "cont-handle-v1:response_id:phase11",
			ResponseEndpoint:                "https://api.openai.com/v1/responses",
			ResponseStorageScopeFingerprint: "scope-phase11",
			ResponseRequestFingerprint:      "request-phase11",
			ResponseContextMarker:           "ctx-phase11",
			Timestamp:                       time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC),
		}},
	}

	traj := Convert(header, entries, Options{})
	if len(traj.Steps) != 1 {
		t.Fatalf("len(Steps) = %d, want 1", len(traj.Steps))
	}
	extra := traj.Steps[0].Extra
	if _, ok := extra["response_id"]; ok {
		t.Fatalf("default ATIF export leaked raw response_id: %#v", extra["response_id"])
	}
	wantExtra := map[string]string{
		"response_id_hash":                   "cont-handle-v1:response_id:phase11",
		"response_endpoint":                  "https://api.openai.com/v1/responses",
		"response_storage_scope_fingerprint": "scope-phase11",
		"response_request_fingerprint":       "request-phase11",
		"response_context_marker":            "ctx-phase11",
	}
	for key, want := range wantExtra {
		if got := extra[key]; got != want {
			t.Fatalf("extra[%s] = %#v, want %q", key, got, want)
		}
	}
}

func TestConvertToATIF_ResponsesProviderHandlesRawLocal(t *testing.T) {
	header := transcript.Header{SessionID: "sess-responses-raw-local", Model: "gpt-5.3-codex"}
	entries := []transcript.Entry{
		{Kind: "entry", Seq: 0, Turn: schema.Turn{
			Kind:           schema.TurnAssistant,
			Message:        llm.Assistant("done"),
			ResponseID:     "resp_raw_phase11",
			ResponseIDHash: "cont-handle-v1:response_id:phase11",
			Timestamp:      time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC),
		}},
	}

	traj := Convert(header, entries, Options{ProviderHandles: ProviderHandleModeRawLocal})
	if len(traj.Steps) != 1 {
		t.Fatalf("len(Steps) = %d, want 1", len(traj.Steps))
	}
	extra := traj.Steps[0].Extra
	if got := extra["response_id"]; got != "resp_raw_phase11" {
		t.Fatalf("extra[response_id] = %#v, want raw response id", got)
	}
	if got := extra["response_id_hash"]; got != "cont-handle-v1:response_id:phase11" {
		t.Fatalf("extra[response_id_hash] = %#v, want hash", got)
	}
}

func TestConvertTranscriptToATIF_SemanticAttemptAttribution(t *testing.T) {
	header := transcript.Header{SessionID: "sess-responses-request", Model: "gpt-5.3-codex"}
	entries := []transcript.Entry{
		{Kind: "entry", Seq: 0, Turn: schema.Turn{
			Kind:                   schema.TurnAssistant,
			Message:                llm.Assistant("continued"),
			ResponseID:             "resp_raw_phase11",
			ResponseIDHash:         "cont-handle-v1:response_id:phase11",
			AttemptGroupID:         "ag_phase11",
			ResponseEndpointFamily: string(llm.ResponsesEndpointFamilyOpenAIPublic),
			Timestamp:              time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC),
		}},
	}

	traj := Convert(header, entries, Options{ProviderHandles: ProviderHandleModeRedacted})
	if len(traj.Steps) != 1 {
		t.Fatalf("len(Steps) = %d, want 1", len(traj.Steps))
	}
	extra := traj.Steps[0].Extra
	wantExtra := map[string]string{
		"attempt_group_id":         "ag_phase11",
		"response_endpoint_family": string(llm.ResponsesEndpointFamilyOpenAIPublic),
	}
	for key, want := range wantExtra {
		if got := extra[key]; got != want {
			t.Fatalf("extra[%s] = %#v, want %q", key, got, want)
		}
	}
}

func TestConvertToATIF_TurnSystem(t *testing.T) {
	header := transcript.Header{SessionID: "sess-sys", Model: "gpt-5.3-codex"}
	entries := []transcript.Entry{
		{Kind: "entry", Seq: 0, Turn: schema.Turn{
			Kind:      schema.TurnSystem,
			Message:   llm.User("System message content"),
			Timestamp: time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC),
		}},
	}

	traj := Convert(header, entries, Options{})
	if len(traj.Steps) != 1 {
		t.Fatalf("len(Steps) = %d, want 1", len(traj.Steps))
	}
	step := traj.Steps[0]
	if step.Source != "system" {
		t.Errorf("Source = %q, want system", step.Source)
	}
	if step.Message != "System message content" {
		t.Errorf("Message = %q", step.Message)
	}
}

// TestConvertToATIF_TurnFailure pins the property kata 3d56 was filed about:
// an exported trajectory must be able to say the run failed. A TURN_FAILURE
// turn that produced no step at all exported as a run that simply stopped.
func TestConvertToATIF_TurnFailure(t *testing.T) {
	ts := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	header := transcript.Header{SessionID: "sess-fail", Model: "gpt-5.5"}
	entries := []transcript.Entry{
		{Kind: "entry", Seq: 0, Turn: schema.Turn{
			Kind:      schema.TurnFailure,
			Message:   llm.System("provider error (status=529): overloaded"),
			Timestamp: ts,
			Error: &schema.TurnFailureInfo{
				Message: "provider error (status=529): overloaded",
				Source:  "provider",
				Title:   "Provider error",
				Hint:    "Retry the turn.",
				Cause: &schema.TurnFailureCause{
					Kind:     "provider",
					Provider: "anthropic",
					Model:    "claude-opus-4-6",
					Status:   529,
				},
			},
		}},
	}

	traj := Convert(header, entries, Options{})

	if len(traj.Steps) != 1 {
		t.Fatalf("len(Steps) = %d, want 1 — a failed turn must not vanish from the trajectory", len(traj.Steps))
	}
	step := traj.Steps[0]
	if step.Source != "system" {
		t.Errorf("Source = %q, want %q", step.Source, "system")
	}
	if step.Extra["evener_kind"] != "turn_failure" {
		t.Errorf("Extra[evener_kind] = %v, want %q", step.Extra["evener_kind"], "turn_failure")
	}
	if step.Message != "provider error (status=529): overloaded" {
		t.Errorf("Message = %q, want the failure text", step.Message)
	}

	// The diagnostic rides Turn.Error, so exporting the step without it would
	// be the same silent drop one level down.
	failure, ok := step.Extra["turn_error"].(*schema.TurnFailureInfo)
	if !ok {
		t.Fatalf("Extra[turn_error] = %#v, want *schema.TurnFailureInfo", step.Extra["turn_error"])
	}
	if failure.Source != "provider" || failure.Title != "Provider error" || failure.Hint != "Retry the turn." {
		t.Errorf("turn_error lost diagnostic fields: %+v", failure)
	}
	if failure.Cause == nil || failure.Cause.Status != 529 || failure.Cause.Provider != "anthropic" {
		t.Errorf("turn_error lost structured cause: %+v", failure.Cause)
	}

	// It has to survive marshalling: extra is what a harbor reader actually sees.
	blob, err := json.Marshal(traj)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var round Trajectory
	if err := json.Unmarshal(blob, &round); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	extra, ok := round.Steps[0].Extra["turn_error"].(map[string]any)
	if !ok {
		t.Fatalf("round-tripped Extra[turn_error] = %#v, want object", round.Steps[0].Extra["turn_error"])
	}
	if extra["source"] != "provider" {
		t.Errorf("round-tripped turn_error[source] = %v, want %q", extra["source"], "provider")
	}
	cause, ok := extra["cause"].(map[string]any)
	if !ok || cause["status"] != float64(529) {
		t.Errorf("round-tripped turn_error[cause] = %#v, want status 529", extra["cause"])
	}
}

// TestConvertToATIF_HookCompleted covers the second kind that landed in the
// same position as TURN_FAILURE (kata qm9y): the export must carry it, and the
// typed exit code the hook-exit toggles split on must survive.
func TestConvertToATIF_HookCompleted(t *testing.T) {
	ts := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	header := transcript.Header{SessionID: "sess-hook", Model: "gpt-5.5"}
	entries := []transcript.Entry{
		{Kind: "entry", Seq: 0, Turn: schema.Turn{
			Kind:      schema.TurnHookCompleted,
			Message:   llm.System("PreToolUse hook finished"),
			Timestamp: ts,
			Hook: &schema.HookInfo{
				Event:      "PreToolUse",
				HookType:   "command",
				PluginName: "superpowers",
				ExitCode:   0,
				DurationMS: 12,
			},
		}},
	}

	traj := Convert(header, entries, Options{})

	if len(traj.Steps) != 1 {
		t.Fatalf("len(Steps) = %d, want 1", len(traj.Steps))
	}
	step := traj.Steps[0]
	if step.Source != "system" {
		t.Errorf("Source = %q, want %q", step.Source, "system")
	}
	if step.Extra["evener_kind"] != "hook_completed" {
		t.Errorf("Extra[evener_kind] = %v, want %q", step.Extra["evener_kind"], "hook_completed")
	}
	hook, ok := step.Extra["hook"].(*schema.HookInfo)
	if !ok {
		t.Fatalf("Extra[hook] = %#v, want *schema.HookInfo", step.Extra["hook"])
	}
	if hook.Event != "PreToolUse" || hook.PluginName != "superpowers" || hook.DurationMS != 12 {
		t.Errorf("hook lost detail: %+v", hook)
	}

	// exit_code 0 is the common and meaningful value, so it must be a present
	// zero rather than an absent field (schema.HookInfo deliberately omits
	// omitempty for it).
	blob, err := json.Marshal(traj)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var round Trajectory
	if err := json.Unmarshal(blob, &round); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	extra, ok := round.Steps[0].Extra["hook"].(map[string]any)
	if !ok {
		t.Fatalf("round-tripped Extra[hook] = %#v, want object", round.Steps[0].Extra["hook"])
	}
	if _, present := extra["exit_code"]; !present {
		t.Errorf("round-tripped hook dropped exit_code: %#v", extra)
	}
}

// TestConvertToATIF_UnknownTurnKind is the point of the default arm. TurnKind
// is a growing enum and this exporter is not notified when it grows, so a kind
// it has never heard of must still reach the trajectory.
func TestConvertToATIF_UnknownTurnKind(t *testing.T) {
	header := transcript.Header{SessionID: "sess-unknown", Model: "gpt-5.5"}
	entries := []transcript.Entry{
		{Kind: "entry", Seq: 0, Turn: schema.Turn{
			Kind:      schema.TurnKind("SOME_FUTURE_KIND"),
			Message:   llm.System("a kind this exporter has never heard of"),
			Timestamp: time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC),
		}},
	}

	traj := Convert(header, entries, Options{})

	if len(traj.Steps) != 1 {
		t.Fatalf("len(Steps) = %d, want 1 — an unknown kind must not be dropped in silence", len(traj.Steps))
	}
	step := traj.Steps[0]
	if step.Source != "system" {
		t.Errorf("Source = %q, want %q", step.Source, "system")
	}
	if step.Extra["evener_kind"] != "some_future_kind" {
		t.Errorf("Extra[evener_kind] = %v, want the kind itself so a reader can tell what it was", step.Extra["evener_kind"])
	}
	if step.Message != "a kind this exporter has never heard of" {
		t.Errorf("Message = %q, want the turn text", step.Message)
	}
	if traj.FinalMetrics.TotalSteps != 1 {
		t.Errorf("FinalMetrics.TotalSteps = %d, want 1", traj.FinalMetrics.TotalSteps)
	}
}

func TestConvertToATIF_CountsToolResultsSubLMUsageAndCodeCalls(t *testing.T) {
	t.Parallel()
	ts := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	header := testHeader("sess-code-atif", "openai/gpt-5.2", "v1", "openai")

	assistCacheRead := 20
	subCacheRead := 35
	subCacheWrite := 10
	subReasoning := 8
	origOrd := uint64(2)

	codeCalls := []schema.CodeCallEvidence{{
		OuterCallID:    "call_code_1",
		ResultOrdinal:  0,
		CellID:         "cell_1",
		WorkspaceGenID: "gen_1",
		DurationMS:     150,
		Status:         "ok",
		LLMCalls: []schema.CodeLLMCallRecord{
			{
				QueryID:         "q1",
				RequestedRoute:  "fast",
				ActualRoute:     "openai/gpt-mini",
				InputTokens:     60,
				OutputTokens:    20,
				CacheReadTokens: 15,
				TotalTokens:     95,
				Status:          "ok",
			},
			{
				QueryID:          "q2",
				RequestedRoute:   "anthropic/claude-haiku-4-5-20251001",
				ActualRoute:      "anthropic/claude-haiku-4-5-20251001",
				InputTokens:      40,
				OutputTokens:     30,
				CacheReadTokens:  20,
				CacheWriteTokens: 10,
				ReasoningTokens:  8,
				TotalTokens:      108,
				Status:           "ok",
			},
		},
	}}

	toolResultsTurn := schema.Turn{
		Kind:      schema.TurnToolResults,
		Timestamp: ts.Add(2 * time.Second),
		Message: llm.Message{
			Role: llm.RoleTool,
			Content: []llm.ContentPart{{
				Kind: llm.ContentToolResult,
				ToolResult: &llm.ToolResultData{
					ToolCallID: "call_code_1",
					Name:       "run_code",
					Content:    "ok",
					DurationMS: 150,
				},
			}},
		},
		CodeCalls: codeCalls,
		Usage: llm.Usage{
			InputTokens:      100,
			OutputTokens:     50,
			TotalTokens:      203,
			CacheReadTokens:  &subCacheRead,
			CacheWriteTokens: &subCacheWrite,
			ReasoningTokens:  &subReasoning,
		},
	}
	foldCopyTurn := toolResultsTurn
	foldCopyTurn.OriginalOrdinal = &origOrd

	entries := []transcript.Entry{
		{Kind: "entry", Seq: 0, Turn: schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("run analysis"), Timestamp: ts}},
		{Kind: "entry", Seq: 1, Turn: schema.Turn{
			Kind:      schema.TurnAssistant,
			Timestamp: ts.Add(time.Second),
			Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{
				Kind:     llm.ContentToolCall,
				ToolCall: &llm.ToolCallData{ID: "call_code_1", Name: "run_code", Arguments: json.RawMessage(`{"code":"return 1"}`)},
			}}},
			Usage: llm.Usage{InputTokens: 200, OutputTokens: 40, CacheReadTokens: &assistCacheRead, TotalTokens: 260},
		}},
		{Kind: "entry", Seq: 2, Turn: toolResultsTurn},
		// Fold copy of TurnToolResults must NOT be double-counted.
		{Kind: "entry", Seq: 3, Turn: foldCopyTurn},
	}

	traj := Convert(header, entries, Options{})
	if len(traj.Steps) != 2 {
		t.Fatalf("len(Steps) = %d, want 2", len(traj.Steps))
	}
	agentStep := traj.Steps[1]
	if agentStep.Metrics == nil {
		t.Fatal("agent step Metrics is nil")
	}
	// PromptTokens = (200 + 20) + (100 + 35 + 10) = 365
	// CompletionTokens = 40 + 50 = 90
	// CachedTokens = 20 + 35 = 55
	if agentStep.Metrics.PromptTokens != 365 || agentStep.Metrics.CompletionTokens != 90 || agentStep.Metrics.CachedTokens != 55 {
		t.Fatalf("step Metrics = %+v, want Prompt=365 Completion=90 Cached=55", agentStep.Metrics)
	}
	if agentStep.Metrics.Extra["cache_write_tokens"] != 10 || agentStep.Metrics.Extra["reasoning_tokens"] != 8 {
		t.Fatalf("step Metrics.Extra = %#v, want cache_write_tokens=10 reasoning_tokens=8", agentStep.Metrics.Extra)
	}
	if traj.FinalMetrics.TotalPromptTokens != 365 || traj.FinalMetrics.TotalCompletionTokens != 90 || traj.FinalMetrics.TotalCachedTokens != 55 {
		t.Fatalf("FinalMetrics = %+v, want Prompt=365 Completion=90 Cached=55", traj.FinalMetrics)
	}
	if traj.FinalMetrics.Extra["cache_miss_tokens"] != 300 {
		t.Fatalf("FinalMetrics.Extra[cache_miss_tokens] = %v, want 300 (200+100)", traj.FinalMetrics.Extra["cache_miss_tokens"])
	}
	rawCodeCalls, ok := agentStep.Extra["code_calls"].([]schema.CodeCallEvidence)
	if !ok || len(rawCodeCalls) != 1 || len(rawCodeCalls[0].LLMCalls) != 2 {
		t.Fatalf("step.Extra[code_calls] = %#v, want 1 CodeCallEvidence with 2 LLMCalls", agentStep.Extra["code_calls"])
	}
	if rawCodeCalls[0].LLMCalls[0].ActualRoute != "openai/gpt-mini" || rawCodeCalls[0].LLMCalls[1].ActualRoute != "anthropic/claude-haiku-4-5-20251001" {
		t.Fatalf("multi-model routes lost in ATIF code_calls: %+v", rawCodeCalls[0].LLMCalls)
	}
}
