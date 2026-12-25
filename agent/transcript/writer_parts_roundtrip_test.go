package transcript

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// Text, tool call, tool result and thinking parts survive a trip through the
// file: each line decodes to the turn that was recorded, in sequence. The file is
// read while the writer is still open, because readers follow a live session: a
// record must reach the file when it is recorded, not when the writer closes.
func TestRecordedTurnPartsRoundTripThroughTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	w, err := NewWriter(path, Header{SessionID: "sess-parts"})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	defer w.Close() //nolint:errcheck // assertion fixture
	turns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("Hello world")),
		schema.NewTurn(schema.TurnAssistant, llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{
				{Kind: llm.ContentText, Text: "Let me check that."},
				{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
					ID:        "call-1",
					Name:      "read_file",
					Arguments: json.RawMessage(`{"path":"/tmp/foo"}`),
				}},
			},
		}),
		schema.NewTurn(schema.TurnToolResults, llm.Message{
			Role: llm.RoleUser,
			Content: []llm.ContentPart{
				{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
					ToolCallID: "call-1",
					Name:       "read_file",
					Content:    "file contents here",
				}},
			},
		}),
		schema.NewTurn(schema.TurnAssistant, llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{
				{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "Let me think about this..."}},
				{Kind: llm.ContentText, Text: "Here's what I found."},
			},
		}),
	}
	for i, turn := range turns {
		if _, err := w.Record(turn, RecordOptions{Door: DoorBuffered}); err != nil {
			t.Fatalf("Record %d: %v", i, err)
		}
	}

	lines := readTranscriptLines(t, path)
	if len(lines) != 1+len(turns) {
		t.Fatalf("lines = %d, want header and %d entries", len(lines), len(turns))
	}
	entries := make([]Entry, len(turns))
	for i := range turns {
		entry, err := DecodeEntry([]byte(lines[1+i]))
		if err != nil {
			t.Fatalf("entry %d does not decode: %v", i, err)
		}
		if entry.Seq != i || entry.Turn.Kind != turns[i].Kind {
			t.Fatalf("entry %d = seq %d kind %q, want seq %d kind %q", i, entry.Seq, entry.Turn.Kind, i, turns[i].Kind)
		}
		entries[i] = entry
	}

	if got := entries[0].Turn.Message.Text(); got != "Hello world" {
		t.Errorf("user text = %q", got)
	}

	call := entries[1].Turn.Message.Content
	if len(call) != 2 || call[0].Text != "Let me check that." || call[1].ToolCall == nil {
		t.Fatalf("tool call turn parts = %+v", call)
	}
	if got := call[1].ToolCall; got.ID != "call-1" || got.Name != "read_file" || string(got.Arguments) != `{"path":"/tmp/foo"}` {
		t.Errorf("tool call = %+v", got)
	}

	result := entries[2].Turn.Message.Content
	if len(result) != 1 || result[0].ToolResult == nil {
		t.Fatalf("tool result turn parts = %+v", result)
	}
	if got := result[0].ToolResult; got.ToolCallID != "call-1" || got.Name != "read_file" || got.Content != "file contents here" {
		t.Errorf("tool result = %+v", got)
	}

	thinking := entries[3].Turn.Message.Content
	if len(thinking) != 2 || thinking[0].Thinking == nil || thinking[1].Text != "Here's what I found." {
		t.Fatalf("thinking turn parts = %+v", thinking)
	}
	if got := thinking[0].Thinking.Text; got != "Let me think about this..." {
		t.Errorf("thinking text = %q", got)
	}
}
