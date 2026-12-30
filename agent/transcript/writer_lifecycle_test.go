package transcript

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/fuzz/fault"
	"primeradiant.com/evener/llm"
)

func TestNewWriterCreatesMissingNestedDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "deeper", "transcript.jsonl")
	w, err := NewWriter(path, Header{SessionID: "sess-nested"})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	lines := readTranscriptLines(t, path)
	if len(lines) != 1 {
		t.Fatalf("lines = %d, want the header alone", len(lines))
	}
}

// The header's identifying fields are read back from the file, not from the
// Writer, because the file is what a resumed session and every reader see.
func TestNewWriterPersistsHeaderFieldsToTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	createdAt := time.Date(2026, 2, 18, 12, 0, 0, 0, time.UTC)
	w, err := NewWriter(path, Header{
		SessionID:  "sess-header-fields",
		CreatedAt:  createdAt,
		ProfileID:  "anthropic-default",
		Model:      "claude-opus-4-6",
		WorkingDir: "/tmp/test",
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}
	var got Header
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("decode header line: %v", err)
	}
	if got.Kind != "header" || got.FormatVersion != FormatVersion {
		t.Errorf("header kind/version = %q/%d, want header/%d", got.Kind, got.FormatVersion, FormatVersion)
	}
	if got.SessionID != "sess-header-fields" {
		t.Errorf("session_id = %q", got.SessionID)
	}
	if !got.CreatedAt.Equal(createdAt) {
		t.Errorf("created_at = %v, want %v", got.CreatedAt, createdAt)
	}
	if got.ProfileID != "anthropic-default" {
		t.Errorf("profile_id = %q", got.ProfileID)
	}
	if got.Model != "claude-opus-4-6" {
		t.Errorf("model = %q", got.Model)
	}
	if got.WorkingDir != "/tmp/test" {
		t.Errorf("working_dir = %q", got.WorkingDir)
	}
}

// Nil and closed receivers must swallow every write as a no-op, never panicking
// or erroring.
func TestWriter_NilAndClosedNoOps(t *testing.T) {
	turn := schema.NewTurn(schema.TurnAssistant, llm.Assistant("x"))

	var nilW *Writer
	if _, err := nilW.Record(turn, RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("nil Record(DoorBuffered): %v", err)
	}
	if _, err := nilW.Record(turn, RecordOptions{Door: DoorDurable}); err != nil {
		t.Fatalf("nil Record(DoorDurable): %v", err)
	}

	base := afero.NewMemMapFs()
	w, err := newWriterFS(base, faultTranscriptPath, faultTestHeader(), true)
	if err != nil {
		t.Fatalf("newWriterFS: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// After Close, further writes are no-ops (closed flag short-circuits).
	if _, err := w.Record(turn, RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("closed Record(DoorBuffered): %v", err)
	}
	// The persisted file still holds only the header: the closed writes did nothing.
	data, err := afero.ReadFile(base, faultTranscriptPath)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if lines := bytes.Count(data, []byte{'\n'}); lines != 1 {
		t.Fatalf("newline count = %d, want 1 (header only)", lines)
	}
}

func TestClose_FlushesAndIdempotent(t *testing.T) {
	// Nil receiver is a no-op.
	var nilW *Writer
	if err := nilW.Close(); err != nil {
		t.Fatalf("nil Close: %v", err)
	}

	base := afero.NewMemMapFs()
	w, err := newWriterFS(base, faultTranscriptPath, faultTestHeader(), true)
	if err != nil {
		t.Fatalf("newWriterFS: %v", err)
	}
	// Long interval leaves the append un-synced so Close must flush it.
	w.SyncInterval = time.Hour
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("pending")), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	w.mu.Lock()
	dirty := w.dirty
	w.mu.Unlock()
	if !dirty {
		t.Fatal("dirty = false before Close, want true (write within interval)")
	}

	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	w.mu.Lock()
	dirtyAfter := w.dirty
	w.mu.Unlock()
	if dirtyAfter {
		t.Fatal("dirty = true after Close, want false (Close must flush)")
	}
	// Second Close is a no-op.
	if err := w.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}

	data, err := afero.ReadFile(base, faultTranscriptPath)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if lines := bytes.Count(data, []byte{'\n'}); lines != 2 {
		t.Fatalf("newline count = %d, want 2 (header + flushed entry)", lines)
	}
}

// The first transcript of a new project is found again after a power cut, with
// its header.
func TestNewTranscriptOutlivesAPowerCut(t *testing.T) {
	fs, err := fault.NewPowerLossFs("/state")
	if err != nil {
		t.Fatal(err)
	}
	const path = "/state/projects/one/sessions/s1.transcript.jsonl"
	w, err := NewWriterWithFS(fs, path, Header{SessionID: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	written, err := afero.ReadFile(fs, path)
	if err != nil || len(written) == 0 {
		t.Fatalf("transcript = %q, %v", written, err)
	}
	if after, err := afero.ReadFile(fs.AfterPowerLoss()["names lost"], path); err != nil || !bytes.Equal(after, written) {
		t.Fatalf("after the cut the transcript = %q, %v; want %q", after, err, written)
	}
}
