package transcriptview

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/llm"
)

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
