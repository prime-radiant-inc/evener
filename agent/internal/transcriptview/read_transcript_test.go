package transcriptview

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/llm"
)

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

// --- ReadTranscript tests ---

func TestReadTranscript_ReturnsHeaderAndEntries(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")

	header := transcript.Header{
		SessionID:  "sess-read-001",
		CreatedAt:  time.Date(2026, 2, 18, 12, 0, 0, 0, time.UTC),
		ProfileID:  "anthropic-default",
		Model:      "claude-opus-4-6",
		WorkingDir: "/tmp/test",
	}

	w, err := transcript.NewWriter(path, header)
	if err != nil {
		t.Fatalf("transcript.NewWriter: %v", err)
	}

	turns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("Hello")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("Hi there")),
		schema.NewTurn(schema.TurnToolResults, llm.ToolResult("call-1", "result", false)),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("Done")),
		schema.NewTurn(schema.TurnUserInput, llm.User("Thanks")),
	}
	for _, turn := range turns {
		if _, err := w.Record(turn, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatalf("Record: %v", err)
		}
	}
	w.Close()

	gotHeader, entries, _, err := ReadTranscript(context.Background(), path, "")
	if err != nil {
		t.Fatalf("ReadTranscript: %v", err)
	}

	if gotHeader.SessionID != "sess-read-001" {
		t.Errorf("header session_id = %q, want %q", gotHeader.SessionID, "sess-read-001")
	}
	if gotHeader.ProfileID != "anthropic-default" {
		t.Errorf("header profile_id = %q, want %q", gotHeader.ProfileID, "anthropic-default")
	}
	if gotHeader.Model != "claude-opus-4-6" {
		t.Errorf("header model = %q, want %q", gotHeader.Model, "claude-opus-4-6")
	}

	if len(entries) != 5 {
		t.Fatalf("expected 5 entries, got %d", len(entries))
	}

	for i, entry := range entries {
		if entry.Seq != i {
			t.Errorf("entry %d seq = %d, want %d", i, entry.Seq, i)
		}
		if entry.Turn.Kind != turns[i].Kind {
			t.Errorf("entry %d turn kind = %q, want %q", i, entry.Turn.Kind, turns[i].Kind)
		}
	}
}

func TestReadTranscript_PartialLastLine(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")

	header := transcript.Header{
		SessionID: "sess-partial",
		CreatedAt: time.Now().UTC(),
		ProfileID: "test",
		Model:     "test-model",
	}

	w, err := transcript.NewWriter(path, header)
	if err != nil {
		t.Fatalf("transcript.NewWriter: %v", err)
	}

	for i := range 3 {
		if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant(fmt.Sprintf("msg %d", i))), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatalf("Record %d: %v", i, err)
		}
	}
	w.Close()

	// Append a partial JSON line (no closing brace, no trailing newline) to simulate crash.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	f.WriteString(`{"kind":"entry","seq":3,"turn":{"kind":"ASSISTANT"`)
	f.Close()

	gotHeader, entries, _, err := ReadTranscript(context.Background(), path, "")
	if err != nil {
		t.Fatalf("ReadTranscript: %v", err)
	}

	if gotHeader.SessionID != "sess-partial" {
		t.Errorf("header session_id = %q, want %q", gotHeader.SessionID, "sess-partial")
	}

	if len(entries) != 3 {
		t.Fatalf("expected 3 entries (partial line skipped), got %d", len(entries))
	}

	for i, entry := range entries {
		if entry.Seq != i {
			t.Errorf("entry %d seq = %d, want %d", i, entry.Seq, i)
		}
	}
}

func TestReadTranscript_EmptyFile(t *testing.T) {
	t.Parallel()
	path := writeTranscriptFixture(t, "empty.jsonl", "")

	_, _, _, err := ReadTranscript(context.Background(), path, "")
	if err == nil {
		t.Fatal("expected error for empty file, got nil")
	}
}

func TestReadTranscript_HeaderOnly(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")

	header := transcript.Header{
		SessionID: "sess-header-only",
		CreatedAt: time.Now().UTC(),
		ProfileID: "test",
		Model:     "test-model",
	}

	w, err := transcript.NewWriter(path, header)
	if err != nil {
		t.Fatalf("transcript.NewWriter: %v", err)
	}
	w.Close()

	gotHeader, entries, _, err := ReadTranscript(context.Background(), path, "")
	if err != nil {
		t.Fatalf("ReadTranscript: %v", err)
	}

	if gotHeader.SessionID != "sess-header-only" {
		t.Errorf("header session_id = %q, want %q", gotHeader.SessionID, "sess-header-only")
	}

	if len(entries) != 0 {
		t.Errorf("expected 0 entries, got %d", len(entries))
	}
}

// --- Fix 2: ReadTranscript returns corrupt line count ---

func TestReadTranscript_RejectsCorruptInteriorLines(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")

	// Write a valid transcript with 3 entries.
	w, err := transcript.NewWriter(path, transcript.Header{
		SessionID: "sess-corrupt",
		CreatedAt: time.Now().UTC(),
		ProfileID: "test",
		Model:     "test-model",
	})
	if err != nil {
		t.Fatalf("transcript.NewWriter: %v", err)
	}
	for i := range 3 {
		if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant(fmt.Sprintf("msg %d", i))), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatalf("Record %d: %v", i, err)
		}
	}
	w.Close()

	// Insert two corrupt lines into the middle.
	data, _ := os.ReadFile(path)
	lines := bytes.Split(data, []byte("\n"))
	// lines: header, entry0, entry1, entry2, "" (trailing)
	// Insert corrupt lines between entry1 and entry2.
	rebuilt := [][]byte{
		lines[0], // header
		lines[1], // entry0
		[]byte(`{not valid json`),
		lines[2], // entry1
		[]byte(`also corrupt`),
		lines[3], // entry2
	}
	os.WriteFile(path, bytes.Join(rebuilt, []byte("\n")), 0o644)
	// Append final newline.
	f, _ := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	f.WriteString("\n")
	f.Close()

	_, entries, skipped, err := ReadTranscript(context.Background(), path, "")
	if !isTranscriptLineError(err) {
		t.Fatalf("ReadTranscript = entries %d skipped %d err %v, want corruption error", len(entries), skipped, err)
	}
}

func TestReadTranscript_ZeroCorruptLinesOnCleanFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")

	w, err := transcript.NewWriter(path, transcript.Header{
		SessionID: "sess-clean",
		CreatedAt: time.Now().UTC(),
		ProfileID: "test",
		Model:     "test-model",
	})
	if err != nil {
		t.Fatalf("transcript.NewWriter: %v", err)
	}
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("msg")), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	w.Close()

	_, entries, skipped, err := ReadTranscript(context.Background(), path, "")
	if err != nil {
		t.Fatalf("ReadTranscript: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(entries))
	}
	if skipped != 0 {
		t.Errorf("expected 0 skipped lines, got %d", skipped)
	}
}
func TestTranscriptReadersRejectCorruptNonFinalLine(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	w, err := transcript.NewWriter(path, transcript.Header{
		SessionID: "child-session",
		Model:     "test-model",
	})
	if err != nil {
		t.Fatalf("transcript.NewWriter: %v", err)
	}
	if _, err := w.Record(schema.NewTurn(schema.TurnUserInput, llm.User("hello")), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatalf("append turn: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close transcript: %v", err)
	}
	lines := readTranscriptLines(t, path)
	if len(lines) != 2 {
		t.Fatalf("transcript lines = %d, want header and entry", len(lines))
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open transcript for append: %v", err)
	}
	if _, err := f.WriteString("{not-json}\n"); err != nil {
		t.Fatalf("append corrupt line: %v", err)
	}
	if _, err := f.WriteString(lines[1] + "\n"); err != nil {
		t.Fatalf("append valid line: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close append handle: %v", err)
	}

	if _, err := ReadStrictChildTranscript(path, "", "child-session", 0); err == nil || !strings.Contains(err.Error(), "corrupt_child_transcript") {
		t.Fatalf("strict read error = %v, want corrupt_child_transcript", err)
	}
	_, entries, skipped, err := ReadTranscript(context.Background(), path, "")
	if !isTranscriptLineError(err) {
		t.Fatalf("ReadTranscript = entries %d skipped %d err %v, want corruption error", len(entries), skipped, err)
	}
}

// writeTranscriptFixture writes content to a fresh temp file and returns its path.
func writeTranscriptFixture(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write temp transcript: %v", err)
	}
	return path
}

func TestTranscriptReadersRejectUnsupportedFormat(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		body string
	}{
		{"version one", `{"kind":"header","format_version":1,"session_id":"01SESS"}` + "\n"},
		{"missing version", `{"kind":"header","session_id":"01SESS"}` + "\n"},
		{"mixed api call", `{"kind":"header","format_version":2,"session_id":"01SESS"}` + "\n" + `{"kind":"api_call"}` + "\n"},
		{"unknown record", `{"kind":"header","format_version":2,"session_id":"01SESS"}` + "\n" + `{"kind":"mystery"}` + "\n"},
		{"duplicate header", `{"kind":"header","format_version":2,"session_id":"01SESS"}` + "\n" + `{"kind":"header","format_version":2}` + "\n"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := writeTranscriptFixture(t, "transcript.jsonl", tc.body)
			if _, _, _, err := ReadTranscript(context.Background(), path, ""); !errors.Is(err, transcript.ErrUnsupportedFormat) {
				t.Fatalf("ReadTranscript error = %v, want ErrUnsupportedFormat", err)
			}
			if _, err := ReadTranscriptFull(context.Background(), path, ""); !errors.Is(err, transcript.ErrUnsupportedFormat) {
				t.Fatalf("ReadTranscriptFull error = %v, want ErrUnsupportedFormat", err)
			}
			if _, err := ReadStrictChildTranscript(path, "", "01SESS", 0); !errors.Is(err, transcript.ErrUnsupportedFormat) {
				t.Fatalf("ReadStrictChildTranscript error = %v, want ErrUnsupportedFormat", err)
			}
		})
	}
}

func TestTranscriptReadersAndRawOutputRejectUnknownFields(t *testing.T) {
	t.Parallel()
	header := `{"kind":"header","format_version":2,"session_id":"01SESS"}`
	tests := []struct {
		name string
		body string
	}{
		{"unknown header field", `{"kind":"header","format_version":2,"session_id":"01SESS","unknown":true}` + "\n"},
		{"unknown entry field", header + "\n" + `{"kind":"entry","seq":0,"turn":{},"unknown":true}` + "\n"},
		{"unknown turn field", header + "\n" + `{"kind":"entry","seq":0,"turn":{"unknown":true}}` + "\n"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := writeTranscriptFixture(t, "transcript.jsonl", tc.body)
			if _, _, _, err := ReadTranscript(context.Background(), path, ""); err == nil {
				t.Fatal("ReadTranscript accepted unknown field")
			}
			if _, err := ReadTranscriptFull(context.Background(), path, ""); err == nil {
				t.Fatal("ReadTranscriptFull accepted unknown field")
			}
			if _, err := ReadStrictChildTranscript(path, "", "01SESS", 0); err == nil {
				t.Fatal("ReadStrictChildTranscript accepted unknown field")
			}
			if content, _, _, _, err := rawLinesForRange(context.Background(), path, "", 0, 0); err == nil || content != "" {
				t.Fatalf("rawLinesForRange = (%q, %v), want no raw bytes and an error", content, err)
			}
		})
	}
}

// --- ReadTranscript ---

func TestS4covReadTranscript_HappyPath(t *testing.T) {
	t.Parallel()
	content := `{"kind":"header","format_version":2,"session_id":"01SESS"}
{"kind":"entry","seq":1,"turn":{}}
{"kind":"entry","seq":2,"turn":{}}
{"kind":"entry","seq":3,"turn":{}}
`
	path := writeTranscriptFixture(t, "transcript.jsonl", content)
	header, entries, skipped, err := ReadTranscript(context.Background(), path, "")
	if err != nil {
		t.Fatalf("ReadTranscript: %v", err)
	}
	if header.SessionID != "01SESS" {
		t.Fatalf("header session = %q, want 01SESS", header.SessionID)
	}
	if len(entries) != 3 {
		t.Fatalf("entries = %d, want 3", len(entries))
	}
	if skipped != 0 {
		t.Fatalf("skipped = %d, want 0", skipped)
	}
}

func TestS4covReadTranscript_CorruptInteriorLineRejected(t *testing.T) {
	t.Parallel()
	content := `{"kind":"header","format_version":2,"session_id":"01SESS"}
{"kind":"entry","seq":1,"turn":{}}
{this is not valid json
{"kind":"entry","seq":2,"turn":{}}
`
	path := writeTranscriptFixture(t, "transcript.jsonl", content)
	_, entries, skipped, err := ReadTranscript(context.Background(), path, "")
	if !isTranscriptLineError(err) {
		t.Fatalf("ReadTranscript = entries %d skipped %d err %v, want corruption error", len(entries), skipped, err)
	}
}

// isTranscriptLineError reports whether err carries the located transcript read
// failure every corrupt-line rejection returns.
func isTranscriptLineError(err error) bool {
	var lineErr *transcript.LineError
	return errors.As(err, &lineErr)
}

func TestS4covReadTranscript_EmptyFile(t *testing.T) {
	t.Parallel()
	path := writeTranscriptFixture(t, "transcript.jsonl", "")
	_, _, _, err := ReadTranscript(context.Background(), path, "")
	if !errors.Is(err, transcript.ErrMissingHeader) {
		t.Fatalf("err = %v, want ErrMissingHeader", err)
	}
}

func TestS4covReadTranscript_BadHeader(t *testing.T) {
	t.Parallel()
	path := writeTranscriptFixture(t, "transcript.jsonl", "{not valid json}\n")
	_, _, _, err := ReadTranscript(context.Background(), path, "")
	if !isTranscriptLineError(err) {
		t.Fatalf("err = %v, want a transcript line error", err)
	}
}

func TestS4covReadTranscript_OpenFail(t *testing.T) {
	t.Parallel()
	_, _, _, err := ReadTranscript(context.Background(), filepath.Join(t.TempDir(), "", "does-not-exist.jsonl"), "")
	if err == nil || !strings.Contains(err.Error(), "open transcript") {
		t.Fatalf("err = %v, want 'open transcript'", err)
	}
}

// --- ReadTranscriptFull ---

func TestS4covReadTranscriptFull_EmptyFile(t *testing.T) {
	t.Parallel()
	path := writeTranscriptFixture(t, "transcript.jsonl", "")
	_, err := ReadTranscriptFull(context.Background(), path, "")
	if !errors.Is(err, transcript.ErrMissingHeader) {
		t.Fatalf("err = %v, want ErrMissingHeader", err)
	}
}

func TestS4covReadTranscriptFull_BadHeader(t *testing.T) {
	t.Parallel()
	path := writeTranscriptFixture(t, "transcript.jsonl", "{bad header}\n")
	_, err := ReadTranscriptFull(context.Background(), path, "")
	if !isTranscriptLineError(err) {
		t.Fatalf("err = %v, want a transcript line error", err)
	}
}

func TestS4covReadTranscriptFull_OpenFail(t *testing.T) {
	t.Parallel()
	_, err := ReadTranscriptFull(context.Background(), filepath.Join(t.TempDir(), "", "nope.jsonl"), "")
	if err == nil || !strings.Contains(err.Error(), "open transcript") {
		t.Fatalf("err = %v, want 'open transcript'", err)
	}
}

func TestIdleTranscriptReaders(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const id = "idle"
	last := schema.NewTurn(schema.TurnAssistant, llm.Assistant("last"))
	last.Usage = llm.Usage{InputTokens: 2, OutputTokens: 3, TotalTokens: 5}
	path, plain := transcripttest.SeedIdle(t, root, id, last)
	offset := int64(bytes.LastIndexByte(plain[:len(plain)-1], '\n') + 1)
	length := int64(len(plain)) - offset
	if info, err := os.Stat(path); err != nil || offset <= info.Size() {
		t.Fatalf("entry at %d must be beyond physical EOF: %v", offset, err)
	}
	for _, dir := range []string{root, ""} {
		entry, err := ReadTranscriptEntryAt(t.Context(), path, dir, offset, length)
		if err != nil || entry.Turn.Usage.TotalTokens != 5 {
			t.Errorf("entry: %d tokens, %v", entry.Turn.Usage.TotalTokens, err)
		}
		if _, err := ReadTranscriptEntryAt(t.Context(), path, dir, offset, length+1); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("short read: %v", err)
		}
	}
	link := filepath.Join(root, "linked")
	if err := os.Symlink(filepath.Dir(path), link); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadTranscriptEntryAt(t.Context(), filepath.Join(link, filepath.Base(path)), root, offset, length); err == nil {
		t.Error("followed intermediate symlink")
	}
	header, entries, skipped, err := ReadTranscript(t.Context(), path, root)
	if err != nil || header.SessionID != id || skipped != 0 || len(entries) != 2 || entries[1].Turn.Usage.TotalTokens != 5 {
		t.Errorf("full read: %d entries, %d skipped: %v", len(entries), skipped, err)
	}
	moved := path + ".moved"
	data, err := readPublicTranscriptRange(t.Context(), path, root, func(total int) (int, int) {
		if err := os.Rename(path, moved); err != nil {
			t.Fatal(err)
		}
		return total - 1, total - 1
	})
	if err != nil || len(data.Entries) != 2 || data.Entries[1].Turn.Usage.TotalTokens != 5 {
		t.Fatalf("range after rename: %d entries, %v", len(data.Entries), err)
	}
	if err := os.Truncate(moved, 16); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadStrictChildTranscript(moved, root, id, transcript.DefaultMaxLineBytes); !errors.Is(err, ErrStrictChildTranscriptCorrupt) || !errors.Is(err, transcript.ErrArchiveRead) {
		t.Errorf("strict corrupt archive: %v", err)
	}
}
