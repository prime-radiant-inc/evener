package transcript

import (
	"bytes"
	"os"
	"reflect"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// TestResumeScan_ReportsEntryRanges: a resumed entry names the exact line its
// turn was written to, so a retained history can re-read that entry without
// decoding the surrounding transcript.
func TestResumeScan_ReportsEntryRanges(t *testing.T) {
	t.Parallel()
	path := t.TempDir() + "/ranges.jsonl"
	writer, err := NewWriter(path, Header{SessionID: "ranges", CreatedAt: time.Unix(0, 0).UTC()})
	if err != nil {
		t.Fatal(err)
	}
	first := schema.NewTurn(schema.TurnUserInput, llm.User("first-entry"))
	second := schema.NewTurn(schema.TurnAssistant, llm.Assistant("second-entry"))
	for _, turn := range []schema.Turn{first, second} {
		if _, err := writer.Record(turn, RecordOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	resumed, restored, stored, err := OpenWriterForRestore(path, "ranges", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Close()
	entries := restored.Retained()
	if len(entries) != 2 || len(stored) != 2 {
		t.Fatalf("resumed %d entries and %d ranges, want 2 each", len(entries), len(stored))
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	plain, plainEntries, err := OpenWriterForSession(path, "ranges")
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	for i := range entries {
		if entries[i].Turn.Stored != nil || plainEntries[i].Turn.Stored != nil {
			t.Fatalf("entry %d carries provenance in the shared resume API", i)
		}
		r := stored[i]
		if r.Offset < 0 || r.Length <= 0 || r.Offset+r.Length > int64(len(raw)) {
			t.Fatalf("entry %d range = [%d,%d), want a line inside %d bytes", i, r.Offset, r.Offset+r.Length, len(raw))
		}
		decoded, err := DecodeEntry(bytes.TrimSpace(raw[r.Offset : r.Offset+r.Length]))
		if err != nil {
			t.Fatalf("decode entry %d from its range: %v", i, err)
		}
		if !reflect.DeepEqual(decoded.Turn.Message, entries[i].Turn.Message) {
			t.Fatalf("entry %d range decodes message %+v, want %+v", i, decoded.Turn.Message, entries[i].Turn.Message)
		}
	}
	if stored[0].Offset == stored[1].Offset {
		t.Fatal("both entries name the same line")
	}
}
