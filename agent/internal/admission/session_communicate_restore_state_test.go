package admission

import (
	"encoding/json"
	"fmt"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func restoreAssistantTurn(calls ...llm.ToolCallData) schema.Turn {
	parts := make([]llm.ContentPart, 0, len(calls))
	for i := range calls {
		parts = append(parts, llm.ContentPart{Kind: llm.ContentToolCall, ToolCall: &calls[i]})
	}
	return schema.Turn{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: parts}}
}

func restoreToolResultsTurn(parts ...llm.ContentPart) schema.Turn {
	return schema.Turn{Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: parts}}
}

func restoreToolResult(id, name string) llm.ContentPart {
	return llm.ContentPart{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: id, Name: name, Content: name + " result"}}
}

// restoreCommunicateResult is a communicate call's completed result. The call
// the input accepted carries its end reason in its tool state; a call that
// lost the terminal capture (reason "") carries none.
func restoreCommunicateResult(id, acceptedReason string) llm.ContentPart {
	part := restoreToolResult(id, "communicate")
	if acceptedReason != "" {
		part.ToolResult.ToolState = json.RawMessage(fmt.Sprintf(`{"communicate_end_reason":%q}`, acceptedReason))
	}
	return part
}

// A communicate reply never restores as an unanswered question, whatever its
// end reason: only ask_user rounds hold the session in the awaiting state.
func TestRestoreFromCommunicateHistoryNeverAwaitsAnAsk(t *testing.T) {
	call := func(id, args string) llm.ToolCallData {
		return llm.ToolCallData{ID: id, Name: "communicate", Arguments: json.RawMessage(args), Type: "function"}
	}
	in := func(turnID string, turns ...schema.Turn) []schema.Turn {
		for i := range turns {
			turns[i].TurnID = turnID
		}
		return turns
	}
	const (
		done          = `{"message":"done","end_turn":true}`
		needsResponse = `{"message":"which?","end_turn":true,"end_reason":"needs_response"}`
	)
	user := schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("go")}
	steer := schema.Turn{Kind: schema.TurnSteering, Message: llm.User("job finished")}
	erroredNeedsResponse := restoreCommunicateResult("c1", "needs_response")
	erroredNeedsResponse.ToolResult.IsError = true
	otherToolEndReason := restoreToolResult("w1", "job_watch")
	otherToolEndReason.ToolResult.ToolState = json.RawMessage(`{"end_reason":"needs_response"}`)

	for _, tc := range []struct {
		name  string
		turns []schema.Turn
	}{
		{"plain reply", in("t1", user, restoreAssistantTurn(call("c1", done)), restoreToolResultsTurn(restoreCommunicateResult("c1", "done")))},
		{"waiting on work", in("t1", user, restoreAssistantTurn(call("c1", done)), restoreToolResultsTurn(restoreCommunicateResult("c1", "waiting_on_work")))},
		{"needs response", in("t1", user, restoreAssistantTurn(call("c1", needsResponse)), restoreToolResultsTurn(restoreCommunicateResult("c1", "needs_response"), restoreToolResult("other", "other")))},
		{"needs response that lost the capture", in("t1", user, restoreAssistantTurn(call("c1", done), call("c2", needsResponse)), restoreToolResultsTurn(restoreCommunicateResult("c1", "done"), restoreCommunicateResult("c2", "")))},
		{"needs response a Stop hook carried past", in("t1",
			user,
			restoreAssistantTurn(call("c1", needsResponse)), restoreToolResultsTurn(restoreCommunicateResult("c1", "needs_response")),
			restoreAssistantTurn(call("c2", done)), restoreToolResultsTurn(restoreCommunicateResult("c2", "")),
		)},
		{"needs response whose hook context failed", in("t1", user, restoreAssistantTurn(call("c1", needsResponse)), restoreToolResultsTurn(erroredNeedsResponse))},
		{"an attempt recovery reran under the same TurnID", in("t1",
			user,
			restoreAssistantTurn(call("c1", needsResponse)), restoreToolResultsTurn(restoreCommunicateResult("c1", "needs_response")),
			restoreAssistantTurn(call("c2", done)), restoreToolResultsTurn(restoreCommunicateResult("c2", "done")),
		)},
		{"needs response in an earlier input", append(
			in("t1", user, restoreAssistantTurn(call("c1", needsResponse)), restoreToolResultsTurn(restoreCommunicateResult("c1", "needs_response"))),
			in("t2", user, restoreAssistantTurn(call("c2", done)), restoreToolResultsTurn(restoreCommunicateResult("c2", "done")))...,
		)},
		{"needs response before a notification-opened input", append(
			in("t1", user, restoreAssistantTurn(call("c1", needsResponse)), restoreToolResultsTurn(restoreCommunicateResult("c1", "needs_response"))),
			in("t2", steer, restoreAssistantTurn(call("c2", done)), restoreToolResultsTurn(restoreCommunicateResult("c2", "done")))...,
		)},
		{"another tool's end_reason state", in("t1", user, restoreAssistantTurn(call("c1", done)), restoreToolResultsTurn(restoreCommunicateResult("c1", "done"), otherToolEndReason))},
		{"history without turn ids reads only the decisive round", []schema.Turn{
			user,
			restoreAssistantTurn(call("c1", needsResponse)), restoreToolResultsTurn(restoreCommunicateResult("c1", "needs_response")),
			restoreAssistantTurn(call("c2", done)), restoreToolResultsTurn(restoreCommunicateResult("c2", "")),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if state, _, _ := DeriveRestoredState(tc.turns, 0, nil); state != appwire.SessionStateIdle {
				t.Fatalf("restored as %q, want %q", state, appwire.SessionStateIdle)
			}
			if pending, isAskRound := deriveRestoredAskPending(tc.turns, 0, nil); isAskRound || len(pending) != 0 {
				t.Fatalf("created ask state: pending=%#v isAskRound=%v", pending, isAskRound)
			}
		})
	}
}
