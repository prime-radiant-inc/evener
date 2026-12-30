package transcript

import (
	"bytes"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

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
