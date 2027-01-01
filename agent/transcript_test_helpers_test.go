package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcripttool"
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

func findToolResultInEntries(entries []transcript.Entry, callID string) (llm.ToolResultData, bool) {
	for _, entry := range entries {
		for _, part := range entry.Turn.Message.Content {
			if part.Kind == llm.ContentToolResult && part.ToolResult != nil && part.ToolResult.ToolCallID == callID {
				return *part.ToolResult, true
			}
		}
	}
	return llm.ToolResultData{}, false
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

// readTranscriptLines reads all non-empty lines from a JSONL transcript file.
func readTranscriptLines(t *testing.T, path string) []string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open transcript file: %v", err)
	}
	defer f.Close()

	var lines []string
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 10*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			t.Fatal("unexpected blank line in transcript")
		}
		lines = append(lines, line)
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan transcript file: %v", err)
	}
	return lines
}

func transcriptEntries(t *testing.T, s *Session) []transcript.Entry {
	t.Helper()
	_, entries, _, err := transcriptview.ReadTranscript(context.Background(), s.TranscriptPath(), "")
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

// transcriptTurnKinds returns the kind of every entry in a transcript file.
func transcriptTurnKinds(t *testing.T, path string) []schema.TurnKind {
	t.Helper()
	data, err := transcriptview.ReadTranscriptFull(context.Background(), path, "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
	}
	kinds := make([]schema.TurnKind, 0, len(data.Entries))
	for _, e := range data.Entries {
		kinds = append(kinds, e.Turn.Kind)
	}
	return kinds
}

// withoutRecordedIdentity is turn as a session appended it, before the writer
// stamped the identity and model it records every entry with.
func withoutRecordedIdentity(turn schema.Turn) schema.Turn {
	turn.Format, turn.TurnID, turn.TurnKind, turn.Model = 0, "", "", ""
	return turn
}

func respond(resp llm.Response) func(context.Context) (llm.Response, error) {
	return func(context.Context) (llm.Response, error) { return resp, nil }
}

func entriesOfKind(turns []schema.Turn, kind schema.TurnKind) []schema.Turn {
	var out []schema.Turn
	for _, turn := range turns {
		if turn.Kind == kind {
			out = append(out, turn)
		}
	}
	return out
}

func readBoundTranscript(t *testing.T, sources *transcripttool.Sources, args map[string]any, dest any) {
	t.Helper()
	reg := tool.NewRegistry()
	for _, registered := range transcripttool.Tools(sources) {
		if err := reg.Register(registered); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	res := callRegisteredTool(t, reg, nil, "read_transcript", string(raw))
	if res.IsError || res.Truncated {
		t.Fatalf("read_transcript: %+v", res)
	}
	if err := json.Unmarshal([]byte(res.Output), dest); err != nil {
		t.Fatalf("decode read_transcript: %v (output: %s)", err, res.Output)
	}
}
