package replay

import (
	"encoding/json"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func FuzzNotesURLRemovalSelfEcho(f *testing.F) {
	const before = NotesBlockOpen + "Link: CI run (https://example.com/ci/42) [id: url_fixture_1]\n" + NotesBlockClose
	removed := []byte(`{"id":"url_fixture_1"}`)
	other := []byte(`{"id":"url_fixture_2"}`)
	broken := []byte(`{"id":"url_fixture_1"`)
	f.Add(removed, removed)
	f.Add(removed, broken)
	f.Add([]byte(nil), removed)
	f.Add(broken, broken)
	f.Add(other, other)

	identifiesLink := func(raw []byte) bool {
		var link struct{ ID string }
		return json.Unmarshal(raw, &link) == nil && link.ID == "url_fixture_1"
	}
	f.Fuzz(func(t *testing.T, state, args []byte) {
		call := llm.ToolCallData{ID: "call_urls_remove", Name: "urls_remove", Arguments: args}
		result := llm.ToolResultNamed(call.ID, call.Name, "URL removed.", false)
		result.Content[0].ToolResult.ToolState = state
		history := []schema.Turn{
			{Kind: schema.TurnNotesContext, Message: llm.UserMachinery(before)},
			{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
				{Kind: llm.ContentToolCall, ToolCall: &call},
			}}},
			{Kind: schema.TurnToolResults, Message: result},
			{Kind: schema.TurnNotesContext, Message: llm.UserMachinery(NotesClearedBlock)},
		}
		receipt := identifiesLink(state)
		if got, want := IsNotesSelfEchoTurn(history, len(history)-1), receipt || identifiesLink(args); got != want {
			t.Fatalf("matched call: self-echo = %t, want %t", got, want)
		}
		call.ID = "other_call"
		if got := IsNotesSelfEchoTurn(history, len(history)-1); got != receipt {
			t.Fatalf("unmatched call: self-echo = %t, want %t", got, receipt)
		}
	})
}
