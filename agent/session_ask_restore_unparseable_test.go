package agent

import (
	"encoding/json"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// An ask round whose arguments cannot be parsed still owns the awaiting
// projection, with no questions to rebuild.
func TestRestoreAskRoundWithUnparseableArgumentsKeepsTheRoundWithoutQuestions(t *testing.T) {
	badJSON := llm.ToolCallData{ID: "bad-json", Name: "ask_user", Arguments: json.RawMessage(`{`)}
	duplicateLabels := llm.ToolCallData{ID: "bad-sem", Name: "ask_user", Arguments: json.RawMessage(`{"questions":[{"options":[{"label":"x"},{"label":"x"}]}]}`)}
	other := llm.ToolCallData{ID: "other", Name: "communicate", Arguments: json.RawMessage(`{}`)}
	history := []schema.Turn{
		restoreAssistantTurn(other, badJSON, duplicateLabels),
		restoreToolResultsTurn(restoreToolResult("bad-json", "ask_user"), restoreToolResult("bad-sem", "ask_user")),
	}
	pending, isAskRound := deriveRestoredAskPending(history, 0, nil)
	if !isAskRound || len(pending) != 0 {
		t.Fatalf("restored asks = %#v, ask round %v, want an ask round with no questions", pending, isAskRound)
	}
}

// A tool-results turn with no assistant turn before it names no questions.
func TestRestoreAskResultsWithoutTheirAssistantTurnYieldNoQuestions(t *testing.T) {
	history := []schema.Turn{restoreToolResultsTurn(restoreToolResult("ask", "ask_user"))}
	if got := questionsFromAskCalls(history, 0, map[string]bool{"ask": true}); got != nil {
		t.Fatalf("questions without an assistant turn = %#v", got)
	}
}
