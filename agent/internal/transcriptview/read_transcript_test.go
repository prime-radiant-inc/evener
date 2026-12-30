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
	dir := t.TempDir()
	path := filepath.Join(dir, "empty.jsonl")

	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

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

func TestStrictChildTranscriptSessionMismatch(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	w, err := transcript.NewWriter(path, transcript.Header{
		SessionID: "other-session",
		Model:     "test-model",
	})
	if err != nil {
		t.Fatalf("transcript.NewWriter: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close transcript: %v", err)
	}

	if _, err := ReadStrictChildTranscript(path, "", "child-session", 0); err == nil || !strings.Contains(err.Error(), "transcript_session_mismatch") {
		t.Fatalf("strict read error = %v, want transcript_session_mismatch", err)
	}
}

func TestStrictChildTranscriptCorruptBodyPrecedesSessionMismatch(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	w, err := transcript.NewWriter(path, transcript.Header{
		SessionID: "other-session",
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
	if err := os.WriteFile(path, []byte(lines[0]+"\n{not-json}\n"+lines[1]+"\n"), 0o644); err != nil {
		t.Fatalf("rewrite transcript: %v", err)
	}

	if _, err := ReadStrictChildTranscript(path, "", "child-session", 0); err == nil || !strings.Contains(err.Error(), "corrupt_child_transcript") {
		t.Fatalf("strict read error = %v, want corrupt_child_transcript", err)
	}
	_, entries, skipped, err := ReadTranscript(context.Background(), path, "")
	if !isTranscriptLineError(err) {
		t.Fatalf("ReadTranscript = entries %d skipped %d err %v, want corruption error", len(entries), skipped, err)
	}
}

func TestStrictChildTranscriptRejectsMalformedHeaderShape(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		line string
	}{
		{
			name: "missing kind",
			line: `{"session_id":"child-session","format_version":2}`,
		},
		{
			name: "wrong kind",
			line: `{"kind":"entry","session_id":"child-session","format_version":2}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "transcript.jsonl")
			if err := os.WriteFile(path, []byte(tc.line+"\n"), 0o644); err != nil {
				t.Fatalf("write transcript: %v", err)
			}

			if _, err := ReadStrictChildTranscript(path, "", "child-session", 0); !errors.Is(err, transcript.ErrUnsupportedFormat) {
				t.Fatalf("strict read error = %v, want ErrUnsupportedFormat", err)
			}
			if _, _, _, err := ReadTranscript(context.Background(), path, ""); !errors.Is(err, transcript.ErrUnsupportedFormat) {
				t.Fatalf("ReadTranscript error = %v, want ErrUnsupportedFormat", err)
			}
		})
	}
}

func TestStrictChildTranscriptRejectsOversizedHeaderLine(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	if err := os.WriteFile(path, []byte(strings.Repeat("x", 65)+"\n"), 0o644); err != nil {
		t.Fatalf("write transcript: %v", err)
	}

	if _, err := ReadStrictChildTranscript(path, "", "child-session", 64); err == nil || !strings.Contains(err.Error(), "corrupt_child_transcript") {
		t.Fatalf("strict read error = %v, want corrupt_child_transcript", err)
	}
}

func TestStrictChildTranscriptRejectsOversizedBodyLine(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	w, err := transcript.NewWriter(path, transcript.Header{
		SessionID: "child-session",
		Model:     "test-model",
	})
	if err != nil {
		t.Fatalf("transcript.NewWriter: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close transcript: %v", err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open transcript for append: %v", err)
	}
	if _, err := f.WriteString(strings.Repeat("x", 65) + "\n"); err != nil {
		t.Fatalf("append oversized line: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close append handle: %v", err)
	}

	if _, err := ReadStrictChildTranscript(path, "", "child-session", 64); err == nil || !strings.Contains(err.Error(), "corrupt_child_transcript") {
		t.Fatalf("strict read error = %v, want corrupt_child_transcript", err)
	}
	_, _, _, err = ReadTranscript(context.Background(), path, "")
	if !isTranscriptLineError(err) {
		t.Fatalf("ReadTranscript error = %v, want corruption error", err)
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
