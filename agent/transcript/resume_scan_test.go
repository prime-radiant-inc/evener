package transcript

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// resumeDecodeFixtureEntries is how many entries the fixture transcript holds.
// Large enough that a second parse per entry shows up in the counted bytes,
// small enough that building and resuming it stays well inside a test's budget.
const resumeDecodeFixtureEntries = 400

// TestResumeDecodesEachEntryOnce pins the resume scan's decode work: one strict
// parse per entry record, not two.
//
// The measure is the bytes the scan hands a decoder, counted by the decoder
// itself rather than inferred from elapsed time or from an allocation count.
// Resume is the whole-file read that gates a session's restart, and on a real
// transcript DecodeEntry's two parses — the boundary read, then the whole
// entry — were 4.02 s of a 4.25 s scan in the measurement on issue #6418, so a
// second parse is the cost this scan exists to avoid. A wall-clock assertion
// cannot hold that: this host runs at load 38 on 16 cores, where the same scan
// varies by a factor of several.
//
// The scan before this change parsed every entry twice (a boundary read, then
// DecodeEntry's whole-record decode), so it counted just under twice these
// bytes. The assertion is one parse's worth plus the records' framing.
//
// The counter belongs to the process, so this test must not run in parallel:
// the decodes of a test beside it would count as this scan's.
func TestResumeDecodesEachEntryOnce(t *testing.T) {
	path, entryBytes, headerBytes := writeResumeDecodeFixture(t)

	before := resumeDecodedEntryBytes.Load()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open fixture: %v", err)
	}
	header, entries, _, _, _, stats, err := scanForResumeCounting(f, 0, "RESUME_DECODE", false, nil)
	_ = f.Close()
	if err != nil {
		t.Fatalf("scan fixture: %v", err)
	}
	decoded := resumeDecodedEntryBytes.Load() - before

	if entries.Len() != resumeDecodeFixtureEntries {
		t.Fatalf("resumed %d entries, want %d", entries.Len(), resumeDecodeFixtureEntries)
	}
	if stats.EntriesDecoded != resumeDecodeFixtureEntries {
		t.Fatalf("decode stats report %d entries decoded, want %d", stats.EntriesDecoded, resumeDecodeFixtureEntries)
	}
	if stats.EntryBytesDecoded != entryBytes {
		t.Fatalf("decode stats report %d entry bytes, want the fixture's %d", stats.EntryBytesDecoded, entryBytes)
	}
	if header.SessionID != "RESUME_DECODE" {
		t.Fatalf("resumed header session = %q, want RESUME_DECODE", header.SessionID)
	}

	// One parse of every entry record, plus the header's own decode. Anything
	// near twice the entry bytes means the record was parsed twice.
	once := entryBytes + headerBytes
	ceiling := once + once/4
	if decoded > ceiling {
		t.Fatalf("resume handed decoders %d bytes for %d entries (%d payload bytes, one parse = %d), want at most %d: "+
			"the scan must parse each record once, and the second parse is what issue #6418 measured at 4 s per resume",
			decoded, entries.Len(), entryBytes, once, ceiling)
	}
	t.Logf("decoded %d bytes for %d entries: %d payload bytes + %d header, one parse = %d, ceiling %d, ratio %.2fx",
		decoded, entries.Len(), entryBytes, headerBytes, once, ceiling, float64(decoded)/float64(once))
}

// writeResumeDecodeFixture writes a transcript shaped like a real resume: a
// header, then entries carrying the fields a prefix fold reads. It returns the
// path, the exact payload bytes of the entry records, and the header line's
// bytes.
func writeResumeDecodeFixture(t *testing.T) (path string, entryBytes, headerBytes int64) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "resume-decode.transcript.jsonl")
	w, err := NewWriter(path, Header{SessionID: "RESUME_DECODE", ProfileID: "p", Model: "m"})
	if err != nil {
		t.Fatalf("create fixture: %v", err)
	}
	payloads := make([]int, 0, resumeDecodeFixtureEntries)
	for i := range resumeDecodeFixtureEntries {
		turn := schema.NewTurn(schema.TurnUserInput, llm.User("entry body for the resume decode fixture"))
		turn.TurnID = "t_" + strconv.Itoa(i)
		turn.ClientMutationID = "cm-" + strconv.Itoa(i)
		before, err := os.Stat(path)
		if err != nil {
			_ = w.Close()
			t.Fatalf("stat fixture: %v", err)
		}
		if _, err := w.Record(turn, RecordOptions{Door: DoorBuffered}); err != nil {
			_ = w.Close()
			t.Fatalf("append entry %d: %v", i, err)
		}
		after, err := os.Stat(path)
		if err != nil {
			_ = w.Close()
			t.Fatalf("stat fixture after append: %v", err)
		}
		// The line is the delta: one record plus its newline framing.
		payloads = append(payloads, int(after.Size()-before.Size()-1))
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close fixture: %v", err)
	}

	encoded, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	for i, b := range encoded {
		if b == '\n' {
			headerBytes = int64(i)
			break
		}
	}
	if headerBytes == 0 {
		t.Fatal("fixture has no header line")
	}
	for _, p := range payloads {
		if p <= 0 {
			t.Fatalf("fixture entry payload = %d, want positive", p)
		}
		entryBytes += int64(p)
	}
	return path, entryBytes, headerBytes
}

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

func TestRestoreScanSupersedesOnlyEntriesBeforeTheLastCompaction(t *testing.T) {
	t.Parallel()
	user, checkpoint, summary := schema.TurnUserInput, schema.TurnCheckpoint, schema.TurnSummary
	for name, tc := range map[string]struct {
		kinds []schema.TurnKind
		want  []int
	}{
		"never compacted":        {[]schema.TurnKind{user, user}, nil},
		"compacted twice":        {[]schema.TurnKind{user, checkpoint, user, user, summary, user}, []int{0, 1, 2, 3}},
		"ends at a compaction":   {[]schema.TurnKind{user, checkpoint}, []int{0}},
		"starts at a compaction": {[]schema.TurnKind{checkpoint, user}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "restore.jsonl")
			writer, err := NewWriter(path, Header{SessionID: "restore", CreatedAt: time.Unix(0, 0).UTC()})
			if err != nil {
				t.Fatal(err)
			}
			for _, kind := range tc.kinds {
				if _, err := writer.Record(schema.NewTurn(kind, llm.User("text")), RecordOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}

			var superseded []int
			resumed, entries, _, err := OpenWriterForRestore(path, "restore", func(entry *Entry) {
				superseded = append(superseded, entry.Seq)
				entry.Turn.Message.Content = nil
			})
			if err != nil {
				t.Fatal(err)
			}
			defer resumed.Close()
			if !slices.Equal(superseded, tc.want) {
				t.Errorf("superseded entries %v, want %v", superseded, tc.want)
			}
			for i, entry := range entries.All() {
				if dropped := entry.Turn.Message.Content == nil; dropped != slices.Contains(tc.want, i) {
					t.Errorf("entry %d payload dropped = %v", i, dropped)
				}
			}
		})
	}
}
