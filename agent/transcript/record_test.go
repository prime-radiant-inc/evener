package transcript

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func TestRecordReportsOrdinalSeqAndRecordedLength(t *testing.T) {
	w, path := newRecordWriter(t)
	headerLen := w.RecordedLength()
	if headerLen <= 0 {
		t.Fatalf("a new transcript's recorded length is %d, want its header line", headerLen)
	}
	first, err := w.Record(steeringTurn("one"), RecordOptions{Door: DoorDurable})
	if err != nil || !first.Recorded || first.Ordinal != 0 || first.Seq != 0 || first.Offset != headerLen || first.Length <= 0 {
		t.Fatalf("first = %+v, %v", first, err)
	}
	second, err := w.Record(steeringTurn("two"), RecordOptions{Door: DoorBuffered})
	if err != nil || !second.Recorded || second.Ordinal != 1 || second.Seq != 1 || second.Offset != first.Offset+first.Length {
		t.Fatalf("second = %+v, %v", second, err)
	}
	if second.Turn.Message.Text() != "two" {
		t.Fatalf("record carries turn %+v", second.Turn)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if w.RecordedLength() != info.Size() {
		t.Fatalf("recorded length %d, file %d", w.RecordedLength(), info.Size())
	}

	// A writer resumed on the same file, while this one is open, continues
	// the ordinal and the recorded length from the shared tail.
	resumed := openSharedFileWriter(t, path)
	defer resumed.Close() //nolint:errcheck // fixture
	third, err := resumed.Record(steeringTurn("three"), RecordOptions{Door: DoorSynced})
	if err != nil || third.Ordinal != 2 || third.Seq != 2 || third.Offset != info.Size() {
		t.Fatalf("third = %+v, %v", third, err)
	}
	if w.RecordedLength() != third.Offset+third.Length || resumed.RecordedLength() != w.RecordedLength() {
		t.Fatalf("writers disagree on the recorded length: %d, %d", w.RecordedLength(), resumed.RecordedLength())
	}
	entries := readEntries(t, afero.NewOsFs(), path)
	if len(entries) != 3 {
		t.Fatalf("entries = %d, want 3", len(entries))
	}
	for i, want := range []string{"one", "two", "three"} {
		if entries[i].Seq != i {
			t.Fatalf("entry %d seq = %d, want %d", i, entries[i].Seq, i)
		}
		if got := entries[i].Turn.Message.Text(); got != want {
			t.Fatalf("entry %d text = %q, want %q", i, got, want)
		}
	}
}

func TestRecordOrdinalAfterResumeCountsEntryLines(t *testing.T) {
	path := newSharedFileTranscript(t) // header plus one entry, writer closed
	w := openSharedFileWriter(t, path)
	defer w.Close() //nolint:errcheck // fixture
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if w.RecordedLength() != info.Size() {
		t.Fatalf("resumed recorded length %d, file %d", w.RecordedLength(), info.Size())
	}
	rec, err := w.Record(steeringTurn("after resume"), RecordOptions{Door: DoorDurable})
	if err != nil || rec.Ordinal != 1 {
		t.Fatalf("record after resume = %+v, %v", rec, err)
	}
}

// TestRecordOnNilAndClosedWriter covers every door on both a nil and a closed
// receiver: ordinary doors are silent no-ops that leave the file unchanged, and
// only the synced owner fails closed so it never reads a dropped write as
// durable. The locked path is covered separately by
// TestWriterAppendRechecksClosedStateAfterLock.
func TestRecordOnNilAndClosedWriter(t *testing.T) {
	cases := []struct {
		name          string
		nilWriter     bool
		door          Door
		wantClosedErr bool
	}{
		{"nil writer buffered", true, DoorBuffered, false},
		{"nil writer durable", true, DoorDurable, false},
		{"nil writer synced", true, DoorSynced, false},
		{"closed writer buffered", false, DoorBuffered, false},
		{"closed writer durable", false, DoorDurable, false},
		{"closed writer synced", false, DoorSynced, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var w *Writer
			var path string
			var before []byte
			if !tc.nilWriter {
				w, path = newRecordWriter(t)
				var err error
				before, err = os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := w.Close(); err != nil {
					t.Fatal(err)
				}
			}

			turn := steeringTurn("x")
			rec, err := w.Record(turn, RecordOptions{Door: tc.door})
			if tc.wantClosedErr {
				if !errors.Is(err, ErrWriterClosed) || rec.Recorded {
					t.Fatalf("Record on %s: %+v, %v; want ErrWriterClosed and not recorded", tc.name, rec, err)
				}
			} else if err != nil || rec.Recorded {
				t.Fatalf("Record on %s: %+v, %v; want a no-op", tc.name, rec, err)
			}
			if tc.nilWriter {
				if w.RecordedLength() != 0 {
					t.Fatal("a nil writer reports a recorded length")
				}
				return
			}

			_, retained, err := w.appendBatch([]schema.Turn{turn}, PlaceVerbatim, tc.door)
			if tc.wantClosedErr {
				if !errors.Is(err, ErrWriterClosed) || retained != nil {
					t.Fatalf("appendBatch on %s = (retained %v, err %v), want ErrWriterClosed", tc.name, retained, err)
				}
			} else if err != nil || retained != nil {
				t.Fatalf("appendBatch on %s = (retained %v, err %v), want the silent nil no-op", tc.name, retained, err)
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, after) {
				t.Fatalf("writes on %s changed transcript:\nbefore=%q\nafter=%q", tc.name, before, after)
			}
		})
	}
}

// Text, tool call, tool result and thinking parts survive a trip through the
// file: each line decodes to the turn that was recorded, in sequence. The file is
// read while the writer is still open, because readers follow a live session: a
// record must reach the file when it is recorded, not when the writer closes.
func TestRecordedTurnPartsRoundTripThroughTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	w, err := NewWriter(path, Header{SessionID: "sess-parts"})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	defer w.Close() //nolint:errcheck // assertion fixture
	turns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("Hello world")),
		schema.NewTurn(schema.TurnAssistant, llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{
				{Kind: llm.ContentText, Text: "Let me check that."},
				{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
					ID:        "call-1",
					Name:      "read_file",
					Arguments: json.RawMessage(`{"path":"/tmp/foo"}`),
				}},
			},
		}),
		schema.NewTurn(schema.TurnToolResults, llm.Message{
			Role: llm.RoleUser,
			Content: []llm.ContentPart{
				{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
					ToolCallID: "call-1",
					Name:       "read_file",
					Content:    "file contents here",
				}},
			},
		}),
		schema.NewTurn(schema.TurnAssistant, llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{
				{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "Let me think about this..."}},
				{Kind: llm.ContentText, Text: "Here's what I found."},
			},
		}),
	}
	for i, turn := range turns {
		if _, err := w.Record(turn, RecordOptions{Door: DoorBuffered}); err != nil {
			t.Fatalf("Record %d: %v", i, err)
		}
	}

	lines := readTranscriptLines(t, path)
	if len(lines) != 1+len(turns) {
		t.Fatalf("lines = %d, want header and %d entries", len(lines), len(turns))
	}
	entries := make([]Entry, len(turns))
	for i := range turns {
		entry, err := DecodeEntry([]byte(lines[1+i]))
		if err != nil {
			t.Fatalf("entry %d does not decode: %v", i, err)
		}
		if entry.Seq != i || entry.Turn.Kind != turns[i].Kind {
			t.Fatalf("entry %d = seq %d kind %q, want seq %d kind %q", i, entry.Seq, entry.Turn.Kind, i, turns[i].Kind)
		}
		entries[i] = entry
	}

	if got := entries[0].Turn.Message.Text(); got != "Hello world" {
		t.Errorf("user text = %q", got)
	}

	call := entries[1].Turn.Message.Content
	if len(call) != 2 || call[0].Text != "Let me check that." || call[1].ToolCall == nil {
		t.Fatalf("tool call turn parts = %+v", call)
	}
	if got := call[1].ToolCall; got.ID != "call-1" || got.Name != "read_file" || string(got.Arguments) != `{"path":"/tmp/foo"}` {
		t.Errorf("tool call = %+v", got)
	}

	result := entries[2].Turn.Message.Content
	if len(result) != 1 || result[0].ToolResult == nil {
		t.Fatalf("tool result turn parts = %+v", result)
	}
	if got := result[0].ToolResult; got.ToolCallID != "call-1" || got.Name != "read_file" || got.Content != "file contents here" {
		t.Errorf("tool result = %+v", got)
	}

	thinking := entries[3].Turn.Message.Content
	if len(thinking) != 2 || thinking[0].Thinking == nil || thinking[1].Text != "Here's what I found." {
		t.Fatalf("thinking turn parts = %+v", thinking)
	}
	if got := thinking[0].Thinking.Text; got != "Let me think about this..." {
		t.Errorf("thinking text = %q", got)
	}
}
