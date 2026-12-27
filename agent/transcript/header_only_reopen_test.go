package transcript

import (
	"path/filepath"
	"testing"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// TestOpenWriterForSessionHeaderOnlyReturnsNonNilEntries pins the resume
// contract at the transcript layer: a successful open over a header-only
// file returns a NON-NIL empty entry slice: the delegate-attention fold
// keys on that nilness to skip re-reading the file, so this must not
// regress to var-style nil initialization.
func TestOpenWriterForSessionHeaderOnlyReturnsNonNilEntries(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "header-only.transcript.jsonl")
	const sessionID = "034FwfafTaAYeTEUVT9lSR"
	writer, err := NewWriter(path, Header{SessionID: sessionID, ProfileID: "openai", Model: "gpt-test"})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	resumed, entries, err := OpenWriterForSession(path, sessionID)
	if err != nil {
		t.Fatalf("OpenWriterForSession: %v", err)
	}
	defer func() { _ = resumed.Close() }()
	if entries == nil {
		t.Fatal("entries = nil over a header-only transcript, want non-nil empty: ok sentinels key on nilness")
	}
	if len(entries) != 0 {
		t.Fatalf("entries = %d, want 0 over a header-only transcript", len(entries))
	}
}

// The first append after reopening a header-only transcript takes sequence 0
// and lands as the line after the header.
func TestOpenWriterOnHeaderOnlyFileAppendsFirstEntryAtSeqZero(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	writer, err := NewWriter(path, Header{SessionID: "sess-header-only"})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	resumed, err := OpenWriter(path)
	if err != nil {
		t.Fatalf("OpenWriter: %v", err)
	}
	if _, err := resumed.Record(schema.NewTurn(schema.TurnUserInput, llm.User("first after header")), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	if err := resumed.Close(); err != nil {
		t.Fatalf("Close resumed: %v", err)
	}

	entries := readEntries(t, afero.NewOsFs(), path)
	// The header line is not an entry: one entry was written.
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want one after the header", len(entries))
	}
	entry := entries[0]
	if entry.Seq != 0 || entry.Turn.Message.Text() != "first after header" {
		t.Fatalf("entry = seq %d text %q, want seq 0 and the appended text", entry.Seq, entry.Turn.Message.Text())
	}
}
