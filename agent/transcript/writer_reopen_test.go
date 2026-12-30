package transcript

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func TestOpenWriterFS_HappyReopen(t *testing.T) {
	base, _ := makeValidTranscript(t)
	w, err := openWriterFS(base, faultTranscriptPath)
	if err != nil {
		t.Fatalf("openWriterFS: %v", err)
	}
	// Two entries at seq 0 and 1 => next seq is 2.
	seq := tailNextSeq(w)
	if seq != 2 {
		t.Fatalf("resumed seq = %d, want 2 (maxSeq+1)", seq)
	}
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("c")), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("Record after resume: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	data, err := afero.ReadFile(base, faultTranscriptPath)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	lines := bytes.Split(bytes.TrimRight(data, "\n"), []byte{'\n'})
	if len(lines) != 4 {
		t.Fatalf("lines = %d, want 4 (header + 3 entries)", len(lines))
	}
	var last Entry
	if err := json.Unmarshal(lines[3], &last); err != nil {
		t.Fatalf("unmarshal resumed entry: %v", err)
	}
	if last.Seq != 2 {
		t.Fatalf("resumed entry seq = %d, want 2", last.Seq)
	}
}

func TestOpenWriterFS_PartialLineTruncated(t *testing.T) {
	_, data := makeValidTranscript(t)
	// Append a trailing partial line with no newline to simulate a crash.
	partial := append(append([]byte{}, data...), []byte("partial-junk-no-nl")...)
	mem := memWithFile(t, partial)

	w, err := openWriterFS(mem, faultTranscriptPath)
	if err != nil {
		t.Fatalf("openWriterFS on partial tail: %v", err)
	}
	// Recovery truncates to the last newline: file equals the original valid bytes.
	recovered, err := afero.ReadFile(mem, faultTranscriptPath)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if !bytes.Equal(recovered, data) {
		t.Fatalf("recovered file = %q, want truncated to %q", recovered, data)
	}
	// Resume still counts the two entries: next seq is 2.
	seq := tailNextSeq(w)
	if seq != 2 {
		t.Fatalf("resumed seq = %d, want 2", seq)
	}
	// The next record starts on its own line, right after the recovered bytes.
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("after crash")), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("Record after recovery: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	appended, err := afero.ReadFile(mem, faultTranscriptPath)
	if err != nil {
		t.Fatalf("read back after append: %v", err)
	}
	line, ok := bytes.CutPrefix(appended, data)
	if !ok {
		t.Fatalf("append after recovery changed the recovered bytes: %q", appended)
	}
	entry, err := DecodeEntry(bytes.TrimSuffix(line, []byte{'\n'}))
	if err != nil {
		t.Fatalf("decode the record appended after recovery: %v", err)
	}
	if entry.Seq != 2 || entry.Turn.Message.Text() != "after crash" {
		t.Fatalf("appended entry = seq %d text %q, want seq 2 and the appended text", entry.Seq, entry.Turn.Message.Text())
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
