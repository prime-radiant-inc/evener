package transcript

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

func TestNewWriterEmitsFormatVersionTwoAndSemanticEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	w, err := NewWriter(path, Header{SessionID: "sess_v2"})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	if _, err := w.Record(schema.NewTurn(schema.TurnUserInput, llm.User("hello")), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	entries := readEntries(t, afero.NewOsFs(), path)
	// The header line is not an entry: one entry was written.
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want one after the header", len(entries))
	}
	if FormatVersion != 2 {
		t.Fatalf("FormatVersion = %d, want header version 2", FormatVersion)
	}
	entry := entries[0]
	if entry.Kind != "entry" || entry.Seq != 0 {
		t.Fatalf("entry = kind %q seq %d, want entry seq 0", entry.Kind, entry.Seq)
	}
}

func TestOpenWriterRejectsSymlinkWithoutChangingTarget(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.jsonl")
	path := filepath.Join(dir, "transcript.jsonl")
	body := `{"kind":"header","format_version":2,"session_id":"session-a"}` + "\npartial-tail"
	if err := os.WriteFile(target, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile target: %v", err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	w, err := OpenWriter(path)
	if w != nil {
		_ = w.Close()
	}
	if err == nil {
		t.Fatal("OpenWriter followed a symlink")
	}
	got, readErr := os.ReadFile(target)
	if readErr != nil {
		t.Fatalf("ReadFile target: %v", readErr)
	}
	if string(got) != body {
		t.Fatalf("symlink target changed: got %q want %q", got, body)
	}
}

func TestTranscriptAuthorshipStrictRoundtrip(t *testing.T) {
	turn := schema.NewTurn(schema.TurnAssistant, llm.Assistant("author-sentinel"))
	turn.Authorship = &schema.TranscriptAuthorship{Author: schema.TranscriptAuthor{Kind: schema.TranscriptAuthorAgent, SessionID: "sess_author", OwnerSessionID: "sess_owner", DelegateID: "dlg_author", DelegateName: "Author"}, Inherited: true}
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	w, err := NewWriter(path, Header{SessionID: "sess_author"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Record(turn, RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	entries := readEntries(t, afero.NewOsFs(), path)
	entry := entries[0]
	if entry.Turn.Authorship == nil || *entry.Turn.Authorship != *turn.Authorship {
		t.Fatalf("authorship = %#v", entry.Turn.Authorship)
	}
	for _, raw := range []string{
		`{"kind":"entry","seq":0,"turn":{"kind":"ASSISTANT","authorship":{"author":{"kind":"agent","extra":1},"inherited":false}}}`,
		`{"kind":"entry","seq":0,"turn":{"kind":"ASSISTANT","authorship":{"author":{"kind":2},"inherited":false}}}`,
	} {
		if _, err := DecodeEntry([]byte(raw)); err == nil {
			t.Fatal("strict reader accepted malformed authorship")
		}
	}
}

// TestOpenWriterForSessionWithFS_OpenError covers the open-error path in
// OpenWriterForSessionWithFS.
func TestOpenWriterForSessionWithFS_OpenError(t *testing.T) {
	fs := afero.NewMemMapFs()
	_, _, err := OpenWriterForSessionWithFS(fs, "/nonexistent/path/transcript.jsonl", "sid")
	if err == nil {
		t.Error("OpenWriterForSessionWithFS on nonexistent path should return error")
	}
}

// TestOpenTranscriptAppendFile_NonRegular covers the non-regular-file branch: opening a device special file (which succeeds with
// O_RDWR|O_NOFOLLOW) and then detecting it is not a regular file.
func TestOpenTranscriptAppendFile_NonRegular(t *testing.T) {
	// /dev/null is a character device — open succeeds, but Stat().IsRegular()
	// returns false, triggering the "not a regular file" error.
	_, err := openTranscriptAppendFile("/dev/null")
	if err == nil {
		t.Fatal("expected error opening non-regular file as transcript")
	}
	if !errors.Is(err, identifier.ErrNotRegularFile) {
		t.Fatalf("error = %v, want identifier.ErrNotRegularFile", err)
	}
}

// TestOpenTranscriptAppendFile_NotExist covers the open-error branch: a missing path returns an error.
func TestOpenTranscriptAppendFile_NotExist(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "nope.jsonl")
	_, err := openTranscriptAppendFile(missing)
	if err == nil {
		t.Fatal("expected error for missing file")
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("error = %v, want fs.ErrNotExist", err)
	}
}

func TestDelegateAttentionSchemaStrictRoundTrip(t *testing.T) {
	t.Parallel()
	entries := [][]byte{
		[]byte(`{"kind":"entry","seq":0,"turn":{"kind":"STEERING","message":{},"timestamp":"0001-01-01T00:00:00Z","usage":{},"attention_id":"shell:job-shell:terminal-1"}}`),
		[]byte(`{"kind":"entry","seq":1,"turn":{"kind":"ATTENTION_RESOLUTION","message":{},"timestamp":"0001-01-01T00:00:00Z","usage":{},"attention_resolution":{"attention_id":"shell:job-shell:terminal-1","disposition":"discarded"}}}`),
	}
	for _, raw := range entries {
		entry, err := DecodeEntry(raw)
		if err != nil {
			t.Fatalf("strict decode %s: %v", raw, err)
		}
		encoded, err := json.Marshal(entry)
		if err != nil {
			t.Fatalf("marshal decoded entry: %v", err)
		}
		if bytes.Contains(raw, []byte(`"attention_id"`)) && !bytes.Contains(encoded, []byte(`"attention_id"`)) {
			t.Fatalf("private attention identity was dropped: %s", encoded)
		}
	}
}
