package transcriptview

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/transcript"
)

// s4covWriteFile writes content to a fresh temp file and returns its path.
func s4covWriteFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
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
			path := s4covWriteFile(t, tc.body)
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
			path := s4covWriteFile(t, tc.body)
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

func TestStrictChildTranscriptUsesPayloadOnlyLineBoundAndDiscardsTail(t *testing.T) {
	t.Parallel()
	header := `{"kind":"header","format_version":2,"session_id":"01SESS"}`
	path := s4covWriteFile(t, header+"\n"+strings.Repeat("x", len(header)+1))
	data, err := ReadStrictChildTranscript(path, "", "01SESS", len(header))
	if err != nil {
		t.Fatalf("ReadStrictChildTranscript exact-max header plus unterminated tail: %v", err)
	}
	if data.Skipped != 1 {
		t.Fatalf("Skipped = %d, want 1 discarded tail", data.Skipped)
	}

	path = s4covWriteFile(t, header+"x\n")
	if _, err := ReadStrictChildTranscript(path, "", "01SESS", len(header)); err == nil {
		t.Fatal("ReadStrictChildTranscript accepted max+1 complete header")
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
	path := s4covWriteFile(t, content)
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
	path := s4covWriteFile(t, content)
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
	path := s4covWriteFile(t, "")
	_, _, _, err := ReadTranscript(context.Background(), path, "")
	if !errors.Is(err, transcript.ErrMissingHeader) {
		t.Fatalf("err = %v, want ErrMissingHeader", err)
	}
}

func TestS4covReadTranscript_BadHeader(t *testing.T) {
	t.Parallel()
	path := s4covWriteFile(t, "{not valid json}\n")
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
	path := s4covWriteFile(t, "")
	_, err := ReadTranscriptFull(context.Background(), path, "")
	if !errors.Is(err, transcript.ErrMissingHeader) {
		t.Fatalf("err = %v, want ErrMissingHeader", err)
	}
}

func TestS4covReadTranscriptFull_BadHeader(t *testing.T) {
	t.Parallel()
	path := s4covWriteFile(t, "{bad header}\n")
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

// --- ReadStrictChildTranscript / ValidateStrictChildTranscript ---

func TestS4covStrictChildTranscript_HappyPath(t *testing.T) {
	t.Parallel()
	content := `{"kind":"header","format_version":2,"session_id":"01SESS"}
{"kind":"entry","seq":1,"turn":{}}
`
	path := s4covWriteFile(t, content)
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
	path := s4covWriteFile(t, content)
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
	path := s4covWriteFile(t, "")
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
	path := s4covWriteFile(t, content)
	_, err := ReadStrictChildTranscript(path, "", "01SESS", 0)
	if !errors.Is(err, transcript.ErrUnsupportedFormat) {
		t.Fatalf("err = %v, want transcript.ErrUnsupportedFormat", err)
	}
}

func TestS4covStrictChildTranscript_BadHeaderJSON(t *testing.T) {
	t.Parallel()
	path := s4covWriteFile(t, "{bad header json\n")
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
	path := s4covWriteFile(t, content)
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
	path := s4covWriteFile(t, content)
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
	path := s4covWriteFile(t, content)
	_, err := ReadStrictChildTranscript(path, "", "01SESS", 0)
	if !errors.Is(err, transcript.ErrUnsupportedFormat) {
		t.Fatalf("err = %v, want transcript.ErrUnsupportedFormat", err)
	}
}

func TestS4covStrictChildTranscript_LineExceedsMaxBytes(t *testing.T) {
	t.Parallel()
	content := `{"kind":"header","format_version":2,"session_id":"01SESS"}
`
	path := s4covWriteFile(t, content)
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
	path := s4covWriteFile(t, content)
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
