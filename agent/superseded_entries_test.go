package agent

import (
	"encoding/json"
	"reflect"
	"testing"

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
	results := schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
		{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call_1", Name: "shell", IsError: true, Content: "output", ToolState: json.RawMessage(`{"big":"state"}`)}},
		{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call_2", Name: "finish", Content: "sent", ToolState: accepted}},
	}})
	results.TurnID = "turn_1"
	attention := schema.NewTurn(schema.TurnSteering, llm.User("owed attention"))
	attention.AttentionID = "attention_1"

	full := []transcript.Entry{{Seq: 0, Turn: attention}, {Seq: 1, Turn: assistant}, {Seq: 2, Turn: results}}
	released := append([]transcript.Entry(nil), full...)
	for i := range released {
		releaseSupersededPayload("finish")(&released[i])
	}

	awaiting, turnID := deriveRestoredAwaitingAnswer(released, "finish", 0, nil)
	if wantAwaiting, wantTurnID := deriveRestoredAwaitingAnswer(full, "finish", 0, nil); !wantAwaiting || awaiting != wantAwaiting || turnID != wantTurnID {
		t.Errorf("awaiting answer = %v %q, want %v %q", awaiting, turnID, wantAwaiting, wantTurnID)
	}
	count := func(entries []transcript.Entry) int {
		counter := transcript.NewFailureCounter(0)
		for _, entry := range entries {
			counter.Observe(entry.Turn)
		}
		return counter.Count()
	}
	if got, want := count(released), count(full); want == 0 || got != want {
		t.Errorf("failed tool calls = %d, want %d", got, want)
	}
	gotFold, err := foldDelegateAttention(released)
	if err != nil {
		t.Fatal(err)
	}
	wantFold, err := foldDelegateAttention(full)
	if err != nil {
		t.Fatal(err)
	}
	if len(wantFold.pendingIDs()) != 1 || !reflect.DeepEqual(gotFold, wantFold) {
		t.Errorf("attention fold = %+v, want %+v", gotFold, wantFold)
	}

	for _, entry := range released[1:] {
		if entry.Turn.Usage.Raw != nil {
			t.Errorf("%s still holds its provider usage", entry.Turn.Kind)
		}
		for _, part := range entry.Turn.Message.Content {
			if part.Text != "" || part.Thinking != nil || (part.ToolCall != nil && part.ToolCall.Arguments != nil) ||
				(part.ToolResult != nil && (part.ToolResult.Content != nil || (part.ToolResult.Name == "shell" && part.ToolResult.ToolState != nil))) {
				t.Errorf("%s still holds its payload: %+v", entry.Turn.Kind, part)
			}
		}
	}
	if full[2].Turn.Message.Content[0].ToolResult.Content != "output" {
		t.Error("releasing one entry changed another holder of the same turn")
	}
}
