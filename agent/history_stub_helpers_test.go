package agent

import (
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// newHistoryStubTestSession builds a session whose transcript writes land on
// disk, so a resident turn can be decoded back through its recorded range.
func newHistoryStubTestSession(t *testing.T) *Session {
	t.Helper()
	return newSession(t, withDir(t.TempDir()), withStateDir(t.TempDir()))
}

// sweepResidentHistory runs the turn-end sweep the way the processed boundary
// does: under both session locks, priced with the session's own resolved row.
func sweepResidentHistory(t *testing.T, s *Session) int {
	t.Helper()
	s.attentionMu.Lock()
	s.mu.Lock()
	stubbed := s.stubResidentHistoryLocked(s.profile.Resolved())
	s.mu.Unlock()
	s.attentionMu.Unlock()
	return stubbed
}

// residentHistoryCopy returns the resident history without its backing array.
func residentHistoryCopy(s *Session) []schema.Turn {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]schema.Turn{}, s.history...)
}

// recordResidentTurns records each turn through the durable transcript door, so
// every resident turn carries the range its own write reported.
func recordResidentTurns(t *testing.T, s *Session, turns ...schema.Turn) {
	t.Helper()
	for _, turn := range turns {
		s.recordTurn(turn, turn)
	}
}

// plainTurns builds n alternating user and assistant text turns.
func plainTurns(n int) []schema.Turn {
	turns := make([]schema.Turn, 0, n)
	for i := range n {
		text := "turn text " + string(rune('a'+i))
		if i%2 == 0 {
			turns = append(turns, schema.NewTurn(schema.TurnUserInput, llm.User(text)))
		} else {
			turns = append(turns, schema.NewTurn(schema.TurnAssistant, llm.Assistant(text)))
		}
	}
	return turns
}

// stringToolResultTurn builds a tool-results turn carrying one string result.
func stringToolResultTurn(callID, output string) schema.Turn {
	return schema.NewTurn(schema.TurnToolResults, llm.Message{
		Role:       llm.RoleTool,
		ToolCallID: callID,
		Content: []llm.ContentPart{{
			Kind:       llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{ToolCallID: callID, Name: "shell", Content: output},
		}},
	})
}
