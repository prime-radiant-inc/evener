package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

func makeEntry(turn schema.Turn) transcript.Entry {
	return transcript.Entry{Kind: "entry", Turn: turn}
}

func toolCallEntry(calls ...*llm.ToolCallData) transcript.Entry {
	parts := make([]llm.ContentPart, 0, len(calls))
	for _, c := range calls {
		parts = append(parts, llm.ContentPart{Kind: llm.ContentToolCall, ToolCall: c})
	}
	msg := llm.Message{Role: llm.RoleAssistant, Content: parts}
	return makeEntry(schema.Turn{Kind: schema.TurnAssistant, Message: msg})
}

func toolResultEntry(results ...*llm.ToolResultData) transcript.Entry {
	parts := make([]llm.ContentPart, 0, len(results))
	for _, r := range results {
		parts = append(parts, llm.ContentPart{Kind: llm.ContentToolResult, ToolResult: r})
	}
	msg := llm.Message{Role: llm.RoleTool, Content: parts}
	return makeEntry(schema.Turn{Kind: schema.TurnToolResults, Message: msg})
}

func call(id, name, args string) *llm.ToolCallData {
	return &llm.ToolCallData{ID: id, Name: name, Arguments: []byte(args)}
}

func result(callID, name string, content any, isErr bool) *llm.ToolResultData {
	return &llm.ToolResultData{ToolCallID: callID, Name: name, Content: content, IsError: isErr}
}

func writeEntriesTranscript(t *testing.T, entries []transcript.Entry) (path, root, ref string, meta schema.SessionMeta) {
	t.Helper()
	root = t.TempDir()
	const sessionID = "test-session"
	path = schema.SessionTranscriptPath(root, sessionID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	header, err := json.Marshal(transcript.Header{Kind: "header", FormatVersion: 2, SessionID: sessionID})
	if err != nil {
		t.Fatal(err)
	}
	b.Write(header)
	b.WriteByte('\n')
	for _, entry := range entries {
		if entry.Kind == "" {
			entry.Kind = "entry"
		}
		line, err := json.Marshal(entry)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return path, root, "local:" + sessionID, schema.SessionMeta{ID: sessionID}
}

func renderEntriesPageMarkdown(t *testing.T, entries []transcript.Entry, opts transcriptview.MarkdownOptions) string {
	t.Helper()
	path, root, ref, meta := writeEntriesTranscript(t, entries)
	envelope, err := transcriptview.ReadMarkdownPage(context.Background(), path, root, ref, meta, opts)
	if err != nil {
		t.Fatal(err)
	}
	return envelope.Content
}

func renderEntriesPageOutline(t *testing.T, entries []transcript.Entry) string {
	t.Helper()
	path, root, ref, _ := writeEntriesTranscript(t, entries)
	envelope, err := transcriptview.ReadOutline(context.Background(), path, root, ref, transcriptview.OutlineOptions{
		Range: fmt.Sprintf("0-%d", len(entries)-1),
	})
	if err != nil {
		t.Fatal(err)
	}
	return envelope.Content
}

func renderedToolCardLine(t *testing.T, name, argsJSON string) string {
	t.Helper()
	out := renderEntriesPageMarkdown(t, []transcript.Entry{
		toolCallEntry(call("c_card", name, argsJSON)),
	}, transcriptview.MarkdownOptions{})
	marker := "`" + name + "`"
	for line := range strings.SplitSeq(out, "\n") {
		if strings.Contains(line, marker) && strings.Contains(line, "- [") {
			return line
		}
	}
	t.Fatalf("no card line for %s in:\n%s", name, out)
	return ""
}

// transcriptOnlyFixtureTurns is a session's history in file order: a finished
// tool round, a round whose call never got a result (orphan repair inserts
// one), and a later turn.
func transcriptOnlyFixtureTurns() []schema.Turn {
	call := func(id string) llm.ContentPart {
		return llm.ContentPart{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: id, Name: "read_file", Arguments: json.RawMessage(`{}`)}}
	}
	result := func(id string) llm.ContentPart {
		return llm.ContentPart{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: id, Name: "read_file", Content: "ok"}}
	}
	return []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("first")),
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{call("c1")}}),
		schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{result("c1")}}),
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{call("c2")}}),
		schema.NewTurn(schema.TurnUserInput, llm.User("second")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("done")),
	}
}

// entriesOf wraps turns in transcript entries at consecutive sequence numbers.
func entriesOf(turns []schema.Turn) []transcript.Entry {
	entries := make([]transcript.Entry, len(turns))
	for i, turn := range turns {
		entries[i] = transcript.Entry{Kind: "entry", Seq: i, Turn: turn}
	}
	return entries
}
