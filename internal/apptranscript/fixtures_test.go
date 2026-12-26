package apptranscript

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// testMaxLineBytes is the maxLineBytes ceiling used throughout this package's
// tests; it is generous enough that no fixture ever trips it by accident.
const testMaxLineBytes = 1 << 20

// sequentialTestProjector adapts boundedTestProjector into an EntryProjector,
// threading one tool-name resolver across a whole file read.
func sequentialTestProjector() EntryProjector {
	reg := NewToolCallRegistry()
	return func(turn schema.Turn, turnID string, turnIndex int) []appwire.ThreadItem {
		return boundedTestProjector(turn, turnID, turnIndex, reg)
	}
}

func boundedTestProjector(turn schema.Turn, turnID string, turnIndex int, reg *ToolCallRegistry) []appwire.ThreadItem {
	items, _ := ProjectTurnParts(turnID, turnIndex, turn, reg, nil, nil)
	return items
}

// requireItemTurnsFromFile is the one full-projection entry point every
// still-live grouping/identity test in this package reads through.
func requireItemTurnsFromFile(t testing.TB, path string, maxLineBytes int, project EntryProjector) []appwire.Turn {
	t.Helper()
	proj, err := ItemTurnProjectionFromFile(path, maxLineBytes, project)
	if err != nil {
		t.Fatalf("ItemTurnProjectionFromFile: %v", err)
	}
	return proj.Turns
}

// allTurnsItems flattens every turn's items, in turn order, for assertions
// that don't care which turn an item belongs to.
func allTurnsItems(turns []appwire.Turn) []appwire.ThreadItem {
	var out []appwire.ThreadItem
	for _, turn := range turns {
		out = append(out, turn.Items...)
	}
	return out
}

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
func singlePassProjector(turn schema.Turn, turnID string, _ int) []appwire.ThreadItem {
	return []appwire.ThreadItem{{Type: "agentMessage", ID: turnID, TurnID: turnID, Text: string(turn.Kind)}}
}

func writeEntries(t testing.TB, entries ...transcript.Entry) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "entries.transcript.jsonl")
	data := transcriptHeaderLine(t)
	for _, entry := range entries {
		data = append(data, marshalEntryLine(t, entry)...)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func userEntry(seq int, text string) transcript.Entry {
	return transcript.Entry{Kind: "entry", Seq: seq, Turn: schema.Turn{Kind: schema.TurnUserInput, Message: llm.User(text)}}
}

func assistantTextEntry(seq int, text string) transcript.Entry {
	return transcript.Entry{Kind: "entry", Seq: seq, Turn: schema.Turn{Kind: schema.TurnAssistant, Message: llm.Assistant(text)}}
}

func reservedUserEntry(seq int, text, stableTurnID string) transcript.Entry {
	entry := userEntry(seq, text)
	entry.Turn.StableTurnID = stableTurnID
	return entry
}

func assistantToolCallEntry(seq int, id, name, arguments string) transcript.Entry {
	return transcript.Entry{Kind: "entry", Seq: seq, Turn: schema.Turn{Kind: schema.TurnAssistant, Message: llm.Message{Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: id, Name: name, Arguments: json.RawMessage(arguments)}}}}}}
}

func toolResultEntry(seq int, id, name, content string) transcript.Entry {
	return transcript.Entry{Kind: "entry", Seq: seq, Turn: schema.Turn{Kind: schema.TurnToolResults, Message: llm.Message{Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: id, Name: name, Content: content}}}}}}
}

func turnIDs(turns []appwire.Turn) []string {
	ids := make([]string, len(turns))
	for i := range turns {
		ids[i] = turns[i].ID
	}
	return ids
}

func transcriptHeaderLine(t testing.TB) []byte {
	t.Helper()
	line, err := json.Marshal(transcript.Header{Kind: "header", FormatVersion: transcript.FormatVersion})
	if err != nil {
		t.Fatal(err)
	}
	return append(line, '\n')
}

func marshalEntryLine(t testing.TB, entry transcript.Entry) []byte {
	t.Helper()
	line, err := json.Marshal(entry)
	if err != nil {
		t.Fatal(err)
	}
	return append(line, '\n')
}
