package apptranscript

import (
	"encoding/json"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// textlessAssistantEchoesAssistantTextFixture is the four-entry shape from
// issue #2320 finding 2: a text-bearing assistant turn followed by a
// text-less assistant turn whose healed communicate message echoes the
// first turn's text. All four entries are continuations of the same logical
// turn (no USER_INPUT opener; the first ASSISTANT starts a group that stays
// open for continuations).
//
//  1. ASSISTANT(text "the answer", read_file)
//  2. TOOL_RESULTS(read_file result, IsError=false)
//  3. ASSISTANT(no text, communicate, Arguments={}, RawArguments=`{message: "the answer"}`)
//  4. TOOL_RESULTS(communicate result, IsError=false — healed)
//
// The live projector records lastAssistantText only when text is non-empty
// and scopes the echo check to the logical turn (matchesLastAssistantMessage).
// Since all four entries share one turn, the healed communicate echoes the
// first turn's text within the same turn → live suppresses the echo and
// renders ONE agentMessage. Before the fix, ProjectTurn unconditionally set
// reg.LastAssistantText at the end of every ASSISTANT record, zeroing it on
// the text-less record 3; the healed communicate's echo check then failed
// (LastAssistantText was "") and reload rendered TWO agentMessages.
func textlessAssistantEchoesAssistantTextFixture() []transcript.Entry {
	const commRawArgs = `{message: "the answer"}` // malformed JSON — bare key, healed
	return []transcript.Entry{
		// 1. ASSISTANT(text "the answer", read_file)
		{Kind: "entry", Seq: 1, Turn: schema.Turn{Kind: schema.TurnAssistant, Message: llm.Message{Content: []llm.ContentPart{
			{Kind: llm.ContentText, Text: "the answer"},
			{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
				ID:        "call_read_echo",
				Name:      "read_file",
				Arguments: json.RawMessage(`{"path":"README.md"}`),
			}},
		}}}},
		// 2. TOOL_RESULTS(read_file result, IsError=false)
		{Kind: "entry", Seq: 2, Turn: schema.Turn{Kind: schema.TurnToolResults, Message: llm.Message{Content: []llm.ContentPart{
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
				ToolCallID: "call_read_echo",
				Name:       "read_file",
				Content:    "file content",
				IsError:    false,
			}},
		}}}},
		// 3. ASSISTANT(no text, communicate with malformed raw args echoing "the answer")
		{Kind: "entry", Seq: 3, Turn: schema.Turn{Kind: schema.TurnAssistant, Message: llm.Message{Content: []llm.ContentPart{
			{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
				ID:           "call_comm_echo_turn",
				Name:         "communicate",
				Arguments:    json.RawMessage(`{}`),
				RawArguments: commRawArgs,
			}},
		}}}},
		// 4. TOOL_RESULTS(communicate result, IsError=false — healed)
		{Kind: "entry", Seq: 4, Turn: schema.Turn{Kind: schema.TurnToolResults, Message: llm.Message{Content: []llm.ContentPart{
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
				ToolCallID: "call_comm_echo_turn",
				Name:       "communicate",
				Content:    `{"accepted":true}`,
				IsError:    false,
			}},
		}}}},
	}
}

// countAgentMessagesWithText counts agentMessage items whose Text matches.
func countAgentMessagesWithText(items []appwire.ThreadItem, text string) int {
	count := 0
	for _, item := range items {
		if item.Type == "agentMessage" && item.Text == text {
			count++
		}
	}
	return count
}

func TestTextlessAssistantEchoState(t *testing.T) {
	for _, tc := range []struct {
		name    string
		project func(t *testing.T, entries []transcript.Entry) []appwire.ThreadItem
		want    int
	}{
		{
			name: "same_turn_suppresses_echo",
			project: func(t *testing.T, entries []transcript.Entry) []appwire.ThreadItem {
				t.Helper()
				reg := NewToolCallRegistry()
				var allItems []appwire.ThreadItem
				for i, entry := range entries {
					items, _ := ProjectTurnParts("turn_1", i+1, entry.Turn, reg, nil, nil)
					allItems = append(allItems, items...)
				}
				return allItems
			},
			want: 1,
		},
		{
			name: "cross_turn_keeps_message",
			project: func(t *testing.T, entries []transcript.Entry) []appwire.ThreadItem {
				t.Helper()
				reg := NewToolCallRegistry()
				turnIDs := []string{"turn_1", "turn_1", "turn_2", "turn_2"}
				var allItems []appwire.ThreadItem
				for i, entry := range entries {
					items, _ := ProjectTurnParts(turnIDs[i], i+1, entry.Turn, reg, nil, nil)
					allItems = append(allItems, items...)
				}
				return allItems
			},
			want: 2,
		},
		{
			name: "grouping_propagates_opener_turn_id",
			project: func(t *testing.T, entries []transcript.Entry) []appwire.ThreadItem {
				t.Helper()
				entries[0].Turn.StableTurnID = "turn_a"
				entries[2].Turn.StableTurnID = "turn_b"
				reg := NewToolCallRegistry()
				projector := func(turn schema.Turn, turnID string, turnIndex int) []appwire.ThreadItem {
					items, _ := ProjectTurnParts(turnID, turnIndex, turn, reg, nil, nil)
					return items
				}
				turns, err := itemTurnsFromEntries(transcript.Header{}, entries, projector)
				if err != nil {
					t.Fatalf("itemTurnsFromEntries: %v", err)
				}
				FlushUnpairedCommunicates(&turns, reg)
				return allTurnsItems(turns)
			},
			want: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items := tc.project(t, textlessAssistantEchoesAssistantTextFixture())
			if got := countAgentMessagesWithText(items, "the answer"); got != tc.want {
				t.Fatalf("agentMessage count for %q = %d, want %d; items: %+v", "the answer", got, tc.want, items)
			}
		})
	}
}
