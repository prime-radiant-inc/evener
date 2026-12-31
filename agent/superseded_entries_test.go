package agent

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

// What a restore derives from the whole transcript must not depend on whether
// superseded entries still carry their payloads.
func TestReleasedEntriesAnswerRestoreLikeFullOnes(t *testing.T) {
	accepted := json.RawMessage(`{"communicate_accepted":true,"communicate_end_turn":true,"communicate_await_answer":true}`)
	if state, ok := schema.DecodeCommunicateToolState(accepted); !ok || !state.IsAwaitAnswer() {
		t.Fatalf("fixture tool state does not decode as an awaited answer: %+v", state)
	}
	assistant := schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
		{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "reasoning", Signature: "sig"}},
		{Kind: llm.ContentText, Text: "prose"},
		{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "call_1", Name: "shell", Arguments: json.RawMessage(`{"command":"ls"}`)}},
	}})
	assistant.TurnID = "turn_1"
	assistant.Usage = llm.Usage{InputTokens: 7, Raw: map[string]any{"input_tokens": 7.0}}
	assistant.ResponseFinishReason = llm.FinishReasonStop
	results := schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
		{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call_1", Name: "shell", IsError: true, Content: "output", ToolState: json.RawMessage(`{"big":"state"}`)}},
		{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call_2", Name: "finish", Content: "sent", ToolState: accepted}},
	}})
	results.TurnID = "turn_1"
	attention := schema.NewTurn(schema.TurnSteering, llm.User("owed attention"))
	attention.AttentionID = "attention_1"

	delivery := schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
		{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call_3", Name: "shell", Content: "delegate report"}},
	}})
	delivery.DelegateDeliveryCommits = []schema.DelegateDeliveryCommit{{DeliveryID: "delivery_1", ToolCallID: "call_3"}}
	summary := schema.NewTurn(schema.TurnSummary, llm.User("an older summary"))

	full := []transcript.Entry{{Seq: 0, Turn: attention}, {Seq: 1, Turn: delivery}, {Seq: 2, Turn: summary}, {Seq: 3, Turn: assistant}, {Seq: 4, Turn: results}}
	released := append([]transcript.Entry(nil), full...)
	failures := transcript.NewFailureCounter(0)
	for i := range released {
		releaseSupersededEntry("finish", failures)(&released[i])
	}

	isCommunicate := communicateToolMatcher("finish")
	awaiting, turnID := admission.DeriveRestoredAwaitingAnswer(transcript.EntriesOf(released), isCommunicate, 0, nil)
	if wantAwaiting, wantTurnID := admission.DeriveRestoredAwaitingAnswer(transcript.EntriesOf(full), isCommunicate, 0, nil); !wantAwaiting || awaiting != wantAwaiting || turnID != wantTurnID {
		t.Errorf("awaiting answer = %v %q, want %v %q", awaiting, turnID, wantAwaiting, wantTurnID)
	}
	wantFailures := transcript.NewFailureCounter(0)
	for _, entry := range full {
		wantFailures.Observe(entry.Turn)
	}
	if got, want := failures.Count(), wantFailures.Count(); want == 0 || got != want {
		t.Errorf("failed tool calls = %d, want %d", got, want)
	}
	gotFold, err := attentionfold.FromEntries(released)
	if err != nil {
		t.Fatal(err)
	}
	wantFold, err := attentionfold.FromEntries(full)
	if err != nil {
		t.Fatal(err)
	}
	if len(wantFold.PendingIDs()) != 1 || len(wantFold.DeliveryCommits) != 1 || !reflect.DeepEqual(gotFold, wantFold) {
		t.Errorf("attention fold = %+v, want %+v", gotFold, wantFold)
	}

	for _, entry := range released[1:] {
		if entry.Turn.Usage.Raw != nil {
			t.Errorf("%s still holds its provider usage", entry.Turn.Kind)
		}
		if entry.Turn.ResponseFinishReason != "" {
			t.Errorf("%s still holds its finish reason %q", entry.Turn.Kind, entry.Turn.ResponseFinishReason)
		}
		for _, part := range entry.Turn.Message.Content {
			if part.Text != "" || part.Thinking != nil || (part.ToolCall != nil && part.ToolCall.Arguments != nil) ||
				(part.ToolResult != nil && (part.ToolResult.Content != nil || (part.ToolResult.Name == "shell" && part.ToolResult.ToolState != nil))) {
				t.Errorf("%s still holds its payload: %+v", entry.Turn.Kind, part)
			}
		}
	}
	if results.Message.Content[0].ToolResult.Content != "output" {
		t.Error("releasing one entry changed another holder of the same turn")
	}
}

// A long session is mostly superseded entries, and a restore holds them all
// until it finishes.
func TestRestoreScanKeepsSupersededEntriesSmall(t *testing.T) {
	// Serial: process-global heap statistics.
	const rounds = 2000
	path := filepath.Join(t.TempDir(), "restore.jsonl")
	writer, err := transcript.NewWriter(path, transcript.Header{SessionID: "restore", CreatedAt: time.Unix(0, 0).UTC()})
	if err != nil {
		t.Fatal(err)
	}
	writer.SyncInterval = time.Hour
	record := func(turn schema.Turn) {
		t.Helper()
		turn.TurnID, turn.Model, turn.ResultToolName = "turn_1", "model", "finish"
		if _, err := writer.Record(turn, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range rounds {
		id := fmt.Sprintf("call_%d", i)
		assistant := schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: id, Name: "shell", Arguments: json.RawMessage(`{"command":"ls"}`)}},
		}})
		assistant.RoundID, assistant.AttemptGroupID = id, id
		assistant.ResponseID, assistant.ResponseIDHash, assistant.ResponseModel, assistant.ResponseProvider = id, id, "model", "provider"
		assistant.ConversationProvenance = &schema.ConversationOutputProvenance{Version: 1, InstanceID: "restore", RequestID: id, FrontierID: "frontier"}
		record(assistant)
		record(schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: id, Name: "shell", IsError: i%2 == 0, Content: strings.Repeat("x", 500)}},
		}}))
	}
	record(schema.NewTurn(schema.TurnCheckpoint, llm.User("checkpoint")))
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	before := settledHeapAlloc(t)
	failures := transcript.NewFailureCounter(0)
	resumed, entries, _, err := transcript.OpenWriterForRestore(path, "restore", releaseSupersededEntry("finish", failures))
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Close()
	if entries.Len() != 2*rounds+1 || failures.Count() != rounds/2 {
		t.Fatalf("restored %d entries and %d failures, want %d and %d", entries.Len(), failures.Count(), 2*rounds+1, rounds/2)
	}
	// Everything the scan keeps counts, its ranges and failure counter included.
	// The difference is signed: garbage from earlier tests can go meanwhile.
	perEntry := (int64(settledHeapAlloc(t)) - int64(before)) / int64(entries.Len())
	runtime.KeepAlive(entries)
	runtime.KeepAlive(failures)
	if perEntry > 700 {
		t.Errorf("a superseded entry keeps %d bytes, want at most 700", perEntry)
	}
}
