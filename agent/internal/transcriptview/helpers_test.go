package transcriptview

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/llm"
)

func entriesOf(turns []schema.Turn) []transcript.Entry {
	entries := make([]transcript.Entry, len(turns))
	for i, turn := range turns {
		entries[i] = transcript.Entry{Kind: "entry", Seq: i, Turn: turn}
	}
	return entries
}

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

func newBucket(t testing.TB) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "evener", "projects", "test-bucket")
}

func transcriptPath(bucketDir, sessionID string) string {
	return schema.SessionTranscriptPath(bucketDir, sessionID)
}

func writeFindTranscript(t *testing.T, bucketDir, id string, created time.Time, turns ...schema.Turn) {
	t.Helper()
	transcripttest.SeedTranscript(t, bucketDir, schema.SessionMeta{ID: id, CreatedAt: created}, turns...)
}

func readMarkdownPage(ctx context.Context, path, root, ref string, meta schema.SessionMeta, rangeArg string, expandTurn *int, offsetBytes, maxBytes int) (any, error) {
	envelope, err := ReadMarkdownPage(ctx, path, root, ref, meta, MarkdownOptions{
		Range:       rangeArg,
		ExpandTurn:  expandTurn,
		OffsetBytes: offsetBytes,
		MaxBytes:    maxBytes,
	})
	if err != nil {
		return nil, err
	}
	return envelope, nil
}

func readOutline(ctx context.Context, path, root, ref, rangeArg string) (any, error) {
	envelope, err := ReadOutline(ctx, path, root, ref, OutlineOptions{Range: rangeArg})
	if err != nil {
		return nil, err
	}
	return envelope, nil
}

func readRaw(ctx context.Context, path, root, ref, rangeArg string) (any, error) {
	envelope, err := ReadRaw(ctx, path, root, ref, RawOptions{Range: rangeArg})
	if err != nil {
		return nil, err
	}
	return envelope, nil
}

func rawCommunicateCall(id, args string) llm.ToolCallData {
	return llm.ToolCallData{ID: id, Name: "communicate", Arguments: json.RawMessage(args), Type: "function"}
}

func assertOrdered(t *testing.T, label, text string, fragments ...string) {
	t.Helper()
	at := 0
	for _, fragment := range fragments {
		i := strings.Index(text[at:], fragment)
		if i < 0 {
			t.Fatalf("%s = \n%s\nwant %q after position %d", label, text, fragment, at)
		}
		at += i + len(fragment)
	}
}
