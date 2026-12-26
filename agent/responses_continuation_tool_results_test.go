package agent

import (
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// A tool result that carries an image cannot be replayed as a delta, even
// though it answers a call from the anchor turn: the request falls back to full
// history.
func TestResponsesContinuationAnchorCandidateRejectsAnImageToolResult(t *testing.T) {
	t.Parallel()
	anchor := responsesContinuationEligibleAssistantTurn("resp_1")
	anchor.Message = llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{
		Kind:     llm.ContentToolCall,
		ToolCall: &llm.ToolCallData{ID: "call_anchor", Name: "read_file", Type: "function"},
	}}}
	result := llm.ToolResultNamed("call_anchor", "read_file", "image", false)
	result.Content[0].ToolResult.ImageData = []byte{1}
	result.Content[0].ToolResult.ImageMediaType = "image/png"
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("first")),
		anchor,
		schema.NewTurn(schema.TurnToolResults, result),
	}

	_, decision := selectResponsesContinuationAnchorCandidate(SessionConfig{}, history)
	if decision.HistoryMode != llm.HistoryModeFullHistory || decision.Reason != "continuation_delta_unsafe_content" {
		t.Fatalf("decision = %+v, want full history for unsafe content", decision)
	}
}
