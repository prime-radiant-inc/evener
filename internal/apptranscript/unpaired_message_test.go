package apptranscript

import (
	"slices"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// The whole-file read shows a message no result answered in the turn that sent
// it, ahead of the input that goes on, and nothing more when the result comes
// later.
func TestAnUnpairedMessageStaysAheadOfTheNextInput(t *testing.T) {
	stamped := func(turnID string, kind schema.TurnSpanKind, turn schema.Turn) schema.Turn {
		turn.Format, turn.TurnID, turn.TurnKind = schema.TurnFormatIdentity, turnID, kind
		return turn
	}
	late := schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{
		Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "k1", Name: "communicate", Content: "delivered"},
	}}})
	for name, next := range map[string][]schema.Turn{
		"legacy input": {schema.NewTurn(schema.TurnUserInput, llm.User("next"))},
		"new-format input": {
			stamped("turn_m2", schema.TurnSpanExecution, schema.NewTurn(schema.TurnUserInput, llm.User("next"))),
			stamped("turn_m2", "", late),
		},
	} {
		t.Run(name, func(t *testing.T) {
			entries := []transcript.Entry{userEntry(1, "question"), {Kind: "entry", Seq: 2, Turn: schema.NewTurn(schema.TurnAssistant,
				llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{
					Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "k1", Name: "communicate", RawArguments: `{"message":"the answer"}`},
				}}})}}
			for i, turn := range next {
				entries = append(entries, transcript.Entry{Kind: "entry", Seq: 3 + i, Turn: turn})
			}
			reg := NewToolCallRegistry()
			turns := requireItemTurnsFromFile(t, writeEntries(t, entries...), testMaxLineBytes,
				SettlingUnpaired(reg, func(turn schema.Turn, turnID string, entryIndex int) []appwire.ThreadItem {
					return boundedTestProjector(turn, turnID, entryIndex, reg)
				}))
			FlushUnpairedCommunicates(&turns, reg)
			var got [][]string
			for _, turn := range turns {
				var texts []string
				for _, item := range turn.Items {
					texts = append(texts, item.Text)
				}
				got = append(got, texts)
			}
			if len(got) != 2 || !slices.Equal(got[0], []string{"question", "the answer"}) || !slices.Equal(got[1], []string{"next"}) {
				t.Fatalf("turns hold %q", got)
			}
		})
	}
}
