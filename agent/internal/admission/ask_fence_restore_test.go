package admission_test

import (
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/agenttest/asktest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func TestAskFenceRestoreSubtractsCapturedCompositesAndLegacyCount(t *testing.T) {
	t.Parallel()
	for _, tail := range []string{"answer", "assistant_final", "generic_result", "new_ask_round"} {
		t.Run(tail, func(t *testing.T) {
			history := []schema.Turn{{Kind: schema.TurnUserInput}}
			history = append(history, asktest.FenceAskRound(t, "ask-turn", true, "first", "second")...)
			history = append(history, schema.Turn{Kind: schema.TurnUserInput, AskResolution: &schema.AskResolution{Calls: []appwire.PendingAskCall{{TurnID: "ask-turn", CallID: "first"}}}})
			switch tail {
			case "assistant_final":
				history = append(history, schema.Turn{Kind: schema.TurnAssistant})
			case "generic_result":
				history = append(history, schema.Turn{Kind: schema.TurnToolResults, Message: llm.Message{Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{Name: "other"}}}}})
			case "new_ask_round":
				history = append(history, asktest.FenceAskRound(t, "answer-turn", true, "third")...)
			}
			state, pending, found := admission.DeriveRestoredState(history, 0, nil)
			want := 1
			if tail == "new_ask_round" {
				want = 2
			}
			if !found || len(pending) != want || pending[0].CallID != "second" {
				t.Fatalf("pending=%+v found=%v", pending, found)
			}
			if state != appwire.SessionStateAwaiting {
				t.Fatalf("state=%s", state)
			}
		})
	}
	for _, mixed := range []bool{false, true} {
		history := []schema.Turn{{Kind: schema.TurnUserInput}}
		history = append(history, asktest.FenceAskRound(t, "legacy", false, "legacy-call")...)
		if mixed {
			history = append(history, schema.Turn{Kind: schema.TurnSteering, SteeringSource: events.SteeringSourceUser, SteeringKind: events.SteeringKindHumanNote})
			history = append(history, asktest.FenceAskRound(t, "named", true, "named-call", "survivor")...)
		}
		resolution := &schema.AskResolution{LegacyCount: 1}
		if mixed {
			resolution.Calls = []appwire.PendingAskCall{{TurnID: "named", CallID: "named-call"}}
		}
		history = append(history, schema.Turn{Kind: schema.TurnUserInput, AskResolution: resolution})
		_, pending, found := admission.DeriveRestoredState(history, 0, nil)
		if mixed {
			if !found || len(pending) != 1 || pending[0].CallID != "survivor" {
				t.Fatalf("mixed pending=%+v found=%v", pending, found)
			}
		} else if found || len(pending) != 0 {
			t.Fatalf("legacy pending=%+v found=%v", pending, found)
		}
	}
}
