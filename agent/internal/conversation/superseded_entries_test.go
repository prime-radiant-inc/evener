package conversation_test

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/conversation"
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
		conversation.ReleaseSupersededEntry("finish", failures)(&released[i])
	}

	isCommunicate := conversation.CommunicateToolMatcher("finish")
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

func TestCommunicateToolMatcherUsesRecordedResultToolName(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		recorded        string
		toolName        string
		wantCommunicate bool
	}{
		{name: "default name", toolName: "communicate", wantCommunicate: true},
		{name: "recorded custom name", recorded: "finish", toolName: "finish", wantCommunicate: true},
		{name: "recorded name differs", recorded: "finish", toolName: "communicate", wantCommunicate: true},
		{name: "unrelated tool", recorded: "finish", toolName: "shell", wantCommunicate: false},
		{name: "empty name", recorded: "finish", toolName: "", wantCommunicate: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := conversation.CommunicateToolMatcher(tc.recorded)(tc.toolName); got != tc.wantCommunicate {
				t.Errorf("matches(%q) = %t, want %t", tc.toolName, got, tc.wantCommunicate)
			}
		})
	}
}

func TestReleaseSupersededEntryKeepsPauseInputs(t *testing.T) {
	t.Parallel()
	attention := schema.NewTurn(schema.TurnSteering, llm.User("delegate attention"))
	attention.AttentionID = "attention_1"
	for _, tc := range []struct {
		name string
		turn schema.Turn
	}{
		{name: "user input", turn: schema.NewTurn(schema.TurnUserInput, llm.User("answer a question"))},
		{name: "steering", turn: schema.NewTurn(schema.TurnSteering, llm.User("steer the turn"))},
		{name: "attention", turn: attention},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := transcript.Entry{Turn: tc.turn}
			entry.Turn.Message.Content = slices.Clone(tc.turn.Message.Content)
			conversation.ReleaseSupersededEntry("finish", transcript.NewFailureCounter(0))(&entry)
			if !reflect.DeepEqual(entry.Turn, tc.turn) {
				t.Errorf("released turn = %#v, want %#v", entry.Turn, tc.turn)
			}
		})
	}
}
