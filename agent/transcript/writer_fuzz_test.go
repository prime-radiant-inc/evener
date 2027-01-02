package transcript

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// FuzzTranscriptWriterPersistence drives the real OS persistence lifecycle of
// Writer under t.TempDir(): interleaved DoorBuffered and DoorDurable appends,
// Close, optional raw partial-line tail corruption simulating an unterminated
// write at crash, OpenWriter partial-line truncation and sequence recovery, and
// continued post-recovery writes.
//
// Oracles checked across the operation stream:
//   - Every Record returns Recorded=true and the exact next contiguous sequence.
//   - Every DoorDurable Record and every Close persists a newline-terminated
//     JSONL file whose header and entries decode to the exact committed turn
//     history in sequence order 0..N-1.
//   - Appending a raw non-newline fragment after Close and reopening through
//     OpenWriter truncates the partial tail (and rolls back any trailing
//     compaction markers that a torn final line cut short after earlier
//     entries, per settled.go), recovers the sequence counter without gap or
//     collision, and allows subsequent buffered and durable writes to extend
//     the recovered history.
func FuzzTranscriptWriterPersistence(f *testing.F) {
	f.Add([]byte{persistOpBuffered, 1, persistOpDurable, 2, persistOpBuffered, 3, persistOpReopen, 0})
	f.Add([]byte{persistOpBuffered, 5, persistOpBuffered, 6, persistOpReopen, 0, persistOpBuffered, 7})
	// Ordinary non-compaction turn (b=2 -> TurnToolResults) followed by torn tail: only torn tail truncated.
	f.Add([]byte{persistOpBuffered, 0, persistOpDurable, 2, persistOpReopen, 1, 42, persistOpBuffered, 8, persistOpDurable, 9})
	// Trailing compaction marker (b=3 -> TurnSummary) after earlier entries + torn tail: marker rolled back too.
	f.Add([]byte{persistOpBuffered, 1, persistOpBuffered, 2, persistOpDurable, 3, persistOpReopen, 1, 42, persistOpBuffered, 8, persistOpDurable, 9})
	f.Add([]byte{persistOpReopen, 1, 9, persistOpBuffered, 1, persistOpReopen, 1, 77, persistOpDurable, 2})
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, program []byte) {
		path := filepath.Join(t.TempDir(), "transcript.jsonl")
		header := Header{
			SessionID: "fuzz",
			CreatedAt: time.Unix(0, 0).UTC(),
			ProfileID: "openai",
			Model:     "gpt-5.5",
		}

		w, err := NewWriter(path, header)
		if err != nil {
			t.Fatalf("NewWriter: %v", err)
		}
		var wantTurns []schema.Turn

		r := &persistenceByteReader{b: program}
		const maxOps = 128
		for ops := 0; ops < maxOps && r.more(); ops++ {
			switch r.next() % persistOpCount {
			case persistOpBuffered:
				turn := makePersistenceTurn(r.next())
				rec, err := w.Record(turn, RecordOptions{Door: DoorBuffered})
				if err != nil {
					_ = w.Close()
					t.Fatalf("Record(DoorBuffered): %v", err)
				}
				if !rec.Recorded || rec.Seq != len(wantTurns) {
					_ = w.Close()
					t.Fatalf("Record(DoorBuffered) = (recorded=%v, seq=%d), want (true, %d)", rec.Recorded, rec.Seq, len(wantTurns))
				}
				wantTurns = append(wantTurns, turn)

			case persistOpDurable:
				turn := makePersistenceTurn(r.next())
				rec, err := w.Record(turn, RecordOptions{Door: DoorDurable})
				if err != nil {
					_ = w.Close()
					t.Fatalf("Record(DoorDurable): %v", err)
				}
				if !rec.Recorded || rec.Seq != len(wantTurns) {
					_ = w.Close()
					t.Fatalf("Record(DoorDurable) = (recorded=%v, seq=%d), want (true, %d)", rec.Recorded, rec.Seq, len(wantTurns))
				}
				wantTurns = append(wantTurns, turn)
				assertPersistedTranscript(t, path, header.SessionID, wantTurns)

			case persistOpReopen:
				if err := w.Close(); err != nil {
					t.Fatalf("Close before reopen: %v", err)
				}
				cleanBytes := assertPersistedTranscript(t, path, header.SessionID, wantTurns)

				corrupted := r.next()%2 == 1
				if corrupted {
					frag := makePartialTailFragment(r.next())
					appendRawOS(t, path, frag)
					wantTurns = settledTurnsAfterTornTail(wantTurns)
				}

				w, err = OpenWriter(path)
				if err != nil {
					t.Fatalf("OpenWriter(corrupted=%v): %v", corrupted, err)
				}
				if gotSeq := tailNextSeq(w); gotSeq != len(wantTurns) {
					_ = w.Close()
					t.Fatalf("recovered next seq = %d, want %d", gotSeq, len(wantTurns))
				}
				recoveredBytes := assertPersistedTranscript(t, path, header.SessionID, wantTurns)
				if !corrupted && !bytes.Equal(recoveredBytes, cleanBytes) {
					_ = w.Close()
					t.Fatalf("clean reopen altered persisted bytes:\ngot =%q\nwant=%q", recoveredBytes, cleanBytes)
				}
			}
		}

		if err := w.Close(); err != nil {
			t.Fatalf("final Close: %v", err)
		}
		assertPersistedTranscript(t, path, header.SessionID, wantTurns)
	})
}

const (
	persistOpBuffered = iota
	persistOpDurable
	persistOpReopen
	persistOpCount
)

type persistenceByteReader struct {
	b []byte
	i int
}

func (r *persistenceByteReader) more() bool { return r.i < len(r.b) }

func (r *persistenceByteReader) next() byte {
	if r.i >= len(r.b) {
		return 0
	}
	v := r.b[r.i]
	r.i++
	return v
}

func makePersistenceTurn(b byte) schema.Turn {
	kinds := []schema.TurnKind{
		schema.TurnUserInput,
		schema.TurnAssistant,
		schema.TurnToolResults,
		schema.TurnSummary,
	}
	return schema.Turn{
		Kind:      kinds[int(b)%len(kinds)],
		Message:   llm.Assistant(fmt.Sprintf("m%d", b)),
		Timestamp: time.Unix(int64(b), 0).UTC(),
	}
}

// settledTurnsAfterTornTail mirrors readSettledEnd for turns produced by
// makePersistenceTurn: when a torn line trails the file, any trailing
// compaction markers that follow at least one earlier entry are rolled back
// with the torn line, while a compaction marker at index 0 with nothing before
// it is kept.
func settledTurnsAfterTornTail(turns []schema.Turn) []schema.Turn {
	settled := len(turns)
	marker := -1
	for i, turn := range slices.Backward(turns) {
		if marker >= 0 {
			settled = marker
		}
		if turn.Kind.IsCompaction() {
			marker = i
		} else {
			break
		}
	}
	return turns[:settled]
}

func makePartialTailFragment(b byte) []byte {
	switch b % 4 {
	case 0:
		return fmt.Appendf(nil, `{"seq":%d,"turn":{"kind":"ASSISTANT"`, b)
	case 1:
		return fmt.Appendf(nil, "partial-junk-%d", b)
	case 2:
		return []byte{'{'}
	default:
		// Arbitrary single non-newline byte to exercise 1-byte tail truncation.
		c := b
		if c == '\n' || c == 0 {
			c = 'x'
		}
		return []byte{c}
	}
}

func appendRawOS(t *testing.T, path string, data []byte) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open for raw tail append: %v", err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		t.Fatalf("raw tail append write: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("raw tail append close: %v", err)
	}
}

func assertPersistedTranscript(t *testing.T, path, wantSessionID string, wantTurns []schema.Turn) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", path, err)
	}
	if len(data) == 0 || data[len(data)-1] != '\n' {
		t.Fatalf("persisted transcript is not newline-terminated: len=%d", len(data))
	}

	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 64*1024), DefaultMaxLineBytes)
	if !scanner.Scan() {
		t.Fatal("persisted transcript missing header line")
	}
	var hdr Header
	if err := json.Unmarshal(scanner.Bytes(), &hdr); err != nil {
		t.Fatalf("decode header: %v", err)
	}
	if hdr.SessionID != wantSessionID {
		t.Fatalf("header SessionID = %q, want %q", hdr.SessionID, wantSessionID)
	}

	idx := 0
	for scanner.Scan() {
		if idx >= len(wantTurns) {
			t.Fatalf("persisted extra entry beyond %d turns: %s", len(wantTurns), scanner.Bytes())
		}
		entry, err := DecodeEntry(scanner.Bytes())
		if err != nil {
			t.Fatalf("decode entry %d: %v\nline=%s", idx, err, scanner.Bytes())
		}
		if entry.Seq != idx {
			t.Fatalf("entry %d Seq = %d, want %d", idx, entry.Seq, idx)
		}
		want := wantTurns[idx]
		if entry.Turn.Kind != want.Kind || entry.Turn.Message.Text() != want.Message.Text() || !entry.Turn.Timestamp.Equal(want.Timestamp) {
			t.Fatalf("entry %d turn = (%s, %q, %v), want (%s, %q, %v)",
				idx, entry.Turn.Kind, entry.Turn.Message.Text(), entry.Turn.Timestamp,
				want.Kind, want.Message.Text(), want.Timestamp)
		}
		idx++
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan persisted transcript: %v", err)
	}
	if idx != len(wantTurns) {
		t.Fatalf("persisted %d entries, want %d", idx, len(wantTurns))
	}
	return data
}

// FuzzTranscriptWriterRoundTrip drives this package's own write + reopen seam:
// NewWriter → Append → Close → OpenWriter (the line-scanning seq-recovery parse
// at transcript.go's json.Unmarshal of each Entry) → Append → Close. Input is a
// JSON array of schema.Turn payloads. Beyond no-panic it asserts the invariant
// the reopen path exists to guarantee: every persisted entry decodes and the seq
// numbers are strictly increasing and collision-free across the reopen boundary
// ("resumed writes never collide with existing entries").
func FuzzTranscriptWriterRoundTrip(f *testing.F) {
	seeds := []string{
		`[{"kind":"USER_INPUT","message":{"role":"user","content":[{"kind":"text","text":"hi"}]},"timestamp":"2026-06-01T10:00:00Z"}]`,
		`[{"kind":"ASSISTANT","message":{"role":"assistant","content":[{"kind":"text","text":"hello"},{"kind":"tool_call","tool_call":{"id":"c1","name":"shell","arguments":{"command":"ls"}}}]},"timestamp":"2026-06-01T10:00:01Z"}]`,
		`[{"kind":"USER_INPUT","message":{"role":"user","content":[{"kind":"text","text":"a"}]}},{"kind":"SUMMARY","message":{"role":"assistant","content":[{"kind":"text","text":"sum"}]}}]`,
		`[]`,
		`not json`,
		``,
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}

	f.Fuzz(func(t *testing.T, raw []byte) {
		var turns []schema.Turn
		if err := json.Unmarshal(raw, &turns); err != nil {
			return // not a turn array: no-panic floor proven, stop
		}

		dir := t.TempDir()
		path := filepath.Join(dir, "transcript.jsonl")
		header := Header{Kind: "header", FormatVersion: 1, SessionID: "fuzz", CreatedAt: time.Unix(0, 0).UTC()}

		w, err := NewWriter(path, header)
		if err != nil {
			t.Fatalf("new writer: %v", err)
		}
		for _, turn := range turns {
			if _, err := w.Record(turn, RecordOptions{Door: DoorBuffered}); err != nil {
				t.Fatalf("append turn: %v", err)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatalf("close writer: %v", err)
		}

		// Reopen drives the json.Unmarshal seq-recovery scan, then append once
		// more so the recovered seq is exercised against a real subsequent write.
		w2, err := OpenWriter(path)
		if err != nil {
			t.Fatalf("reopen writer: %v", err)
		}
		if _, err := w2.Record(schema.Turn{Kind: schema.TurnUserInput}, RecordOptions{Door: DoorBuffered}); err != nil {
			t.Fatalf("append after reopen: %v", err)
		}
		if err := w2.Close(); err != nil {
			t.Fatalf("close reopened writer: %v", err)
		}

		assertSeqsStrictlyIncreasing(t, path)
	})
}

// assertSeqsStrictlyIncreasing scans every non-header line, confirms it decodes
// as an Entry, and that seq numbers form a strictly increasing (collision-free)
// sequence — the durability invariant OpenWriter's seq recovery upholds.
func assertSeqsStrictlyIncreasing(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back transcript: %v", err)
	}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 64*1024), DefaultMaxLineBytes)
	first := true
	prevSeq := -1
	for scanner.Scan() {
		if first {
			first = false
			continue // header
		}
		var e Entry
		if err := json.Unmarshal(scanner.Bytes(), &e); err != nil {
			t.Fatalf("persisted entry does not decode: %v\n line=%s", err, scanner.Bytes())
		}
		if e.Seq <= prevSeq {
			t.Fatalf("seq not strictly increasing: got %d after %d", e.Seq, prevSeq)
		}
		prevSeq = e.Seq
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan transcript: %v", err)
	}
}
