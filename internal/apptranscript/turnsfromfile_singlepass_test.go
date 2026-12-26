package apptranscript

import (
	"encoding/json"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// writeSinglePassFixture writes a transcript with header prelude content
// (system prompt), user input, an assistant tool call, a tool result, and a
// usage/timestamp-carrying assistant turn: every shape ItemTurnsFromFile stamps.
func writeSinglePassFixture(t testing.TB) string {
	t.Helper()
	ts := time.Unix(1_700_000_000, 0).UTC()
	call := llm.ToolCallData{ID: "call_read", Name: "read_file", Arguments: json.RawMessage(`{"path":"a"}`)}
	usageTurn := schema.NewTurn(schema.TurnAssistant, llm.Assistant("done"))
	usageTurn.Usage = llm.Usage{InputTokens: 3, OutputTokens: 4, TotalTokens: 7}
	usageTurn.Timestamp = ts
	return writeProjectionFixture(t, transcript.Header{
		SessionID:    "th_single",
		SystemPrompt: "You are Evener.",
	},
		schema.NewTurn(schema.TurnUserInput, llm.User("run")),
		schema.Turn{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &call}}}},
		schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("call_read", "read_file", "out", false)),
		usageTurn,
	)
}

// singlePassProjector is the projector shape the server installs: it emits
// one item per turn so len(turns) tracks the entry count, and reads the turn
// it was handed (which is the point of the EntryProjector contract).
func singlePassProjector(turn schema.Turn, turnID string, entryIndex int) []appwire.ThreadItem {
	return []appwire.ThreadItem{{Type: "agentMessage", ID: turnID, TurnID: turnID, Text: string(turn.Kind)}}
}
