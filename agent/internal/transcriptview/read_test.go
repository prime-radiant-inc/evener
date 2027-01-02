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

// A missing file surfaces the open error rather than a corruption error.
func TestW2Tail_readStrictChildTranscript_OpenError(t *testing.T) {
	t.Parallel()
	_, err := ReadStrictChildTranscript(filepath.Join(t.TempDir(), "nope.jsonl"), "", "01SESS", 0)
	if err == nil || errors.Is(err, ErrStrictChildTranscriptCorrupt) {
		t.Fatalf("open error = %v, want a plain open failure", err)
	}
}

// A truncated final line (no trailing newline, invalid JSON) is tolerated: the
// partial record is skipped and the read succeeds.
func TestW2Tail_readStrictChildTranscript_FinalIncompleteLine(t *testing.T) {
	t.Parallel()
	content := "{\"kind\":\"header\",\"format_version\":2,\"session_id\":\"01SESS\"}\n{trunc"
	data, err := ReadStrictChildTranscript(writeTranscriptFixture(t, "t.jsonl", content), "", "01SESS", 0)
	if err != nil {
		t.Fatalf("final-incomplete should be tolerated: %v", err)
	}
	if data.Skipped != 1 {
		t.Fatalf("Skipped = %d, want 1", data.Skipped)
	}
}

// A truncated final entry (valid kind, incomplete body, no newline) is also
// skipped rather than treated as corruption.
func TestW2Tail_readStrictChildTranscript_FinalIncompleteEntry(t *testing.T) {
	t.Parallel()
	content := "{\"kind\":\"header\",\"format_version\":2,\"session_id\":\"01SESS\"}\n{\"kind\":\"entry\",\"turn\":"
	data, err := ReadStrictChildTranscript(writeTranscriptFixture(t, "t.jsonl", content), "", "01SESS", 0)
	if err != nil {
		t.Fatalf("final-incomplete entry should be tolerated: %v", err)
	}
	if data.Skipped != 1 {
		t.Fatalf("Skipped = %d, want 1", data.Skipped)
	}
}

// A header line longer than the byte cap is reported as corrupt.
func TestW2Tail_readStrictChildTranscript_LineTooLong(t *testing.T) {
	t.Parallel()
	content := "{\"kind\":\"header\",\"format_version\":2,\"session_id\":\"01SESS\"}\n"
	_, err := ReadStrictChildTranscript(writeTranscriptFixture(t, "t.jsonl", content), "", "01SESS", 10)
	if !errors.Is(err, ErrStrictChildTranscriptCorrupt) {
		t.Fatalf("err = %v, want corrupt (line too long)", err)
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
			path := writeTranscriptFixture(t, "transcript.jsonl", tc.line+"\n")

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
	path := writeTranscriptFixture(t, "transcript.jsonl", strings.Repeat("x", 65)+"\n")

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

func TestStrictChildTranscriptUsesPayloadOnlyLineBoundAndDiscardsTail(t *testing.T) {
	t.Parallel()
	header := `{"kind":"header","format_version":2,"session_id":"01SESS"}`
	path := writeTranscriptFixture(t, "transcript.jsonl", header+"\n"+strings.Repeat("x", len(header)+1))
	data, err := ReadStrictChildTranscript(path, "", "01SESS", len(header))
	if err != nil {
		t.Fatalf("ReadStrictChildTranscript exact-max header plus unterminated tail: %v", err)
	}
	if data.Skipped != 1 {
		t.Fatalf("Skipped = %d, want 1 discarded tail", data.Skipped)
	}

	path = writeTranscriptFixture(t, "transcript.jsonl", header+"x\n")
	if _, err := ReadStrictChildTranscript(path, "", "01SESS", len(header)); err == nil {
		t.Fatal("ReadStrictChildTranscript accepted max+1 complete header")
	}
}

// --- ReadStrictChildTranscript / ValidateStrictChildTranscript ---

func TestS4covStrictChildTranscript_HappyPath(t *testing.T) {
	t.Parallel()
	content := `{"kind":"header","format_version":2,"session_id":"01SESS"}
{"kind":"entry","seq":1,"turn":{}}
`
	path := writeTranscriptFixture(t, "transcript.jsonl", content)
	data, err := ReadStrictChildTranscript(path, "", "01SESS", 0)
	if err != nil {
		t.Fatalf("ReadStrictChildTranscript: %v", err)
	}
	if data.Header.SessionID != "01SESS" {
		t.Fatalf("header session = %q, want 01SESS", data.Header.SessionID)
	}
	if len(data.Entries) != 1 {
		t.Fatalf("Entries = %d, want 1 (retained)", len(data.Entries))
	}
}

func TestS4covStrictChildTranscript_ValidateDoesNotRetain(t *testing.T) {
	t.Parallel()
	content := `{"kind":"header","format_version":2,"session_id":"01SESS"}
{"kind":"entry","seq":1,"turn":{}}
`
	path := writeTranscriptFixture(t, "transcript.jsonl", content)
	header, err := ValidateStrictChildTranscript(path, "", "01SESS", 0)
	if err != nil {
		t.Fatalf("ValidateStrictChildTranscript: %v", err)
	}
	if header.SessionID != "01SESS" {
		t.Fatalf("header session = %q, want 01SESS", header.SessionID)
	}
}

func TestS4covStrictChildTranscript_EmptyFile(t *testing.T) {
	t.Parallel()
	path := writeTranscriptFixture(t, "transcript.jsonl", "")
	_, err := ReadStrictChildTranscript(path, "", "01SESS", 0)
	if !errors.Is(err, ErrStrictChildTranscriptCorrupt) {
		t.Fatalf("err = %v, want ErrStrictChildTranscriptCorrupt", err)
	}
	if !errors.Is(err, transcript.ErrMissingHeader) {
		t.Fatalf("err = %v, want ErrMissingHeader", err)
	}
}

func TestS4covStrictChildTranscript_HeaderKindWrong(t *testing.T) {
	t.Parallel()
	content := `{"kind":"entry","session_id":"01SESS"}
`
	path := writeTranscriptFixture(t, "transcript.jsonl", content)
	_, err := ReadStrictChildTranscript(path, "", "01SESS", 0)
	if !errors.Is(err, transcript.ErrUnsupportedFormat) {
		t.Fatalf("err = %v, want transcript.ErrUnsupportedFormat", err)
	}
}

func TestS4covStrictChildTranscript_BadHeaderJSON(t *testing.T) {
	t.Parallel()
	path := writeTranscriptFixture(t, "transcript.jsonl", "{bad header json\n")
	_, err := ReadStrictChildTranscript(path, "", "01SESS", 0)
	if !errors.Is(err, ErrStrictChildTranscriptCorrupt) {
		t.Fatalf("err = %v, want ErrStrictChildTranscriptCorrupt", err)
	}
	if !isTranscriptLineError(err) {
		t.Fatalf("err = %v, want a transcript line error", err)
	}
}

func TestS4covStrictChildTranscript_SessionMismatch(t *testing.T) {
	t.Parallel()
	content := `{"kind":"header","format_version":2,"session_id":"01SESS"}
`
	path := writeTranscriptFixture(t, "transcript.jsonl", content)
	_, err := ReadStrictChildTranscript(path, "", "01OTHER", 0)
	if !errors.Is(err, ErrStrictChildTranscriptSessionMismatch) {
		t.Fatalf("err = %v, want ErrStrictChildTranscriptSessionMismatch", err)
	}
}

func TestS4covStrictChildTranscript_CorruptNonFinalLine(t *testing.T) {
	t.Parallel()
	// A corrupt line that is NOT the final line (a valid entry follows) must
	// abort the whole read as corrupt.
	content := `{"kind":"header","format_version":2,"session_id":"01SESS"}
{this is broken json
{"kind":"entry","seq":1,"turn":{}}
`
	path := writeTranscriptFixture(t, "transcript.jsonl", content)
	_, err := ReadStrictChildTranscript(path, "", "01SESS", 0)
	if !errors.Is(err, ErrStrictChildTranscriptCorrupt) {
		t.Fatalf("err = %v, want ErrStrictChildTranscriptCorrupt", err)
	}
	if !isTranscriptLineError(err) {
		t.Fatalf("err = %v, want a transcript line error", err)
	}
}

func TestS4covStrictChildTranscript_UnknownKind(t *testing.T) {
	t.Parallel()
	content := `{"kind":"header","format_version":2,"session_id":"01SESS"}
{"kind":"mystery","seq":1}
`
	path := writeTranscriptFixture(t, "transcript.jsonl", content)
	_, err := ReadStrictChildTranscript(path, "", "01SESS", 0)
	if !errors.Is(err, transcript.ErrUnsupportedFormat) {
		t.Fatalf("err = %v, want transcript.ErrUnsupportedFormat", err)
	}
}

func TestS4covStrictChildTranscript_LineExceedsMaxBytes(t *testing.T) {
	t.Parallel()
	content := `{"kind":"header","format_version":2,"session_id":"01SESS"}
`
	path := writeTranscriptFixture(t, "transcript.jsonl", content)
	// A tiny maxLineBytes makes even the header line exceed the cap.
	_, err := ReadStrictChildTranscript(path, "", "01SESS", 4)
	if !errors.Is(err, ErrStrictChildTranscriptCorrupt) {
		t.Fatalf("err = %v, want ErrStrictChildTranscriptCorrupt", err)
	}
	if !strings.Contains(err.Error(), "exceeds 4 bytes") {
		t.Fatalf("err = %v, want 'exceeds 4 bytes'", err)
	}
}

func TestS4covStrictChildTranscript_FinalIncompleteTolerated(t *testing.T) {
	t.Parallel()
	// A truncated final line (no trailing newline, unparseable) is tolerated:
	// it increments Skipped and the read returns cleanly.
	content := `{"kind":"header","format_version":2,"session_id":"01SESS"}
{"kind":"entry","seq":1,"turn":{}}
{"kind":"entry","seq":2,"tur`
	path := writeTranscriptFixture(t, "transcript.jsonl", content)
	data, err := ReadStrictChildTranscript(path, "", "01SESS", 0)
	if err != nil {
		t.Fatalf("ReadStrictChildTranscript: %v", err)
	}
	if data.Header.SessionID != "01SESS" {
		t.Fatalf("header session = %q, want 01SESS", data.Header.SessionID)
	}
	if data.Skipped != 1 {
		t.Fatalf("Skipped = %d, want 1", data.Skipped)
	}
	if len(data.Entries) != 1 {
		t.Fatalf("Entries = %d, want 1 (the one complete entry)", len(data.Entries))
	}
}

func TestS4covStrictChildTranscript_OpenFail(t *testing.T) {
	t.Parallel()
	_, err := ReadStrictChildTranscript(filepath.Join(t.TempDir(), "missing.jsonl"), "", "01SESS", 0)
	if err == nil || !strings.Contains(err.Error(), "open transcript") {
		t.Fatalf("err = %v, want 'open transcript'", err)
	}
}

// failAfterPrefixReader yields prefix, then fails every read with err.
type failAfterPrefixReader struct {
	prefix []byte
	err    error
}

func (r *failAfterPrefixReader) Read(p []byte) (int, error) {
	if len(r.prefix) > 0 {
		n := copy(p, r.prefix)
		r.prefix = r.prefix[n:]
		return n, nil
	}
	return 0, r.err
}

// Every transcript reader reports an I/O failure of the underlying file,
// whether it hits before the header is complete or after it. A reader that
// returned the partial data as if the file were whole would hand a caller a
// truncated history with no error.
func TestTranscriptReadersReportAnIOFailureOfTheFile(t *testing.T) {
	want := errors.New("injected transcript read failure")
	oldOpen := OpenTranscriptFile
	t.Cleanup(func() { OpenTranscriptFile = oldOpen })

	const header = `{"kind":"header","format_version":2}` + "\n"
	const childHeader = `{"kind":"header","format_version":2,"session_id":"child"}` + "\n"
	lenient := func(path string) error {
		_, _, _, err := ReadTranscript(context.Background(), path, "")
		return err
	}
	full := func(path string) error {
		_, err := ReadTranscriptFull(context.Background(), path, "")
		return err
	}
	strict := func(path string) error {
		_, err := ReadStrictChildTranscript(path, "", "child", 64)
		return err
	}
	for _, tc := range []struct {
		name string
		body string
		read func(string) error
	}{
		{name: "lenient before the header", read: lenient},
		{name: "lenient after the header", body: header, read: lenient},
		{name: "full before the header", read: full},
		{name: "full after the header", body: header, read: full},
		{name: "strict before the header", read: strict},
		{name: "strict after the header", body: childHeader, read: strict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			OpenTranscriptFile = func(string, string) (io.ReadCloser, error) {
				return io.NopCloser(&failAfterPrefixReader{prefix: []byte(tc.body), err: want}), nil
			}
			if err := tc.read("ignored"); !errors.Is(err, want) {
				t.Fatalf("error = %v, want the injected failure", err)
			}
		})
	}
}

// The raw read counts entries first and reads the lines second. A failure of
// the second pass is returned to the caller and not replaced by an empty page.
func TestReadRawReturnsTheSecondPassReadFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "raw.jsonl")
	body := `{"kind":"header","format_version":2,"session_id":"child"}` + "\n" +
		`{"kind":"entry","turn":{"kind":"USER_INPUT"}}` + "\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write transcript: %v", err)
	}
	want := errors.New("injected second-pass failure")
	old := readRawLinesForRange
	t.Cleanup(func() { readRawLinesForRange = old })
	readRawLinesForRange = func(context.Context, string, string, int, int) (string, int, int, bool, error) {
		return "", 0, 0, false, want
	}
	if _, err := readRaw(context.Background(), path, "", "local:child", ""); !errors.Is(err, want) {
		t.Fatalf("readRaw error = %v, want the injected failure", err)
	}
}

// A jsonl read cancelled after its first scan stops in the second pass that
// projects the requested range.
func TestReadTranscriptRawSecondPassHonorsCancellation(t *testing.T) {
	dir := newBucket(t)
	const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
	transcripttest.SeedTranscript(t, dir, schema.SessionMeta{ID: sessionID}, schema.NewTurn(schema.TurnUserInput, llm.User("semantic turn")))
	path := transcriptPath(dir, sessionID)

	ctx, cancel := context.WithCancel(t.Context())
	original := readRawLinesForRange
	readRawLinesForRange = func(ctx context.Context, path, root string, start, end int) (string, int, int, bool, error) {
		cancel()
		return original(ctx, path, root, start, end)
	}
	t.Cleanup(func() { readRawLinesForRange = original })

	if _, err := readRaw(ctx, path, dir, "local:"+sessionID, ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("readRaw error = %v, want context.Canceled", err)
	}
}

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
