package agent

import (
	"context"
	"encoding/base64"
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

func decodeEnvelopeExpansion(expansion *transcriptview.TurnExpansion) ([]byte, error) {
	if expansion.Encoding == "base64" {
		decoded, err := base64.StdEncoding.DecodeString(expansion.Data)
		if err != nil {
			return nil, fmt.Errorf("decode transcript expansion: %w", err)
		}
		return decoded, nil
	}
	return []byte(expansion.Data), nil
}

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

func textTurns(n int, body func(i int) string) []transcript.Entry {
	entries := make([]transcript.Entry, n)
	for i := range n {
		entries[i] = makeEntry(schema.Turn{
			Kind:    schema.TurnAssistant,
			Message: llm.Assistant(body(i)),
		})
	}
	return entries
}

func makeNumberedLines(n int) string {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, "line%03d\n", i)
	}
	return b.String()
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
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, marker) && strings.Contains(line, "- [") {
			return line
		}
	}
	t.Fatalf("no card line for %s in:\n%s", name, out)
	return ""
}
