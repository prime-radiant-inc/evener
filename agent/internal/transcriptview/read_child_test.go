package transcriptview

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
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
