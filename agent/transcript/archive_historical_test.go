//go:build linux || darwin

package transcript

import (
	"bytes"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func TestIdleHistoricalV2(t *testing.T) {
	t.Parallel()
	// A pre-flag entry and Scan's sparse entry precede the marked entries.
	// The older steering IDs do not imply persisted turn placement.
	w, path := newRecordWriter(t)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	paste := corpusTurn(schema.TurnUserInput, machineryBlock)
	appendRawOS(t, path, []byte(corpusLinePreFlag(t, 0, paste)+scanEntryLine+"\n"))
	w = openSharedFileWriter(t, path)
	recordPlaced(t, w, paste, PlaceVerbatim)
	steer := steeringTurn(strings.Repeat("s", 128<<10))
	steer.OwningTurnID, steer.StableTurnID = "turn_m1", "turn_m2"
	recordPlaced(t, w, steer, PlaceVerbatim)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	// Only the unmarked entry infers machinery from the block's text.
	inferred := paste
	inferred.Message = llm.UserMachinery(machineryBlock)
	want := []Entry{
		{Kind: "entry", Seq: 0, Turn: inferred},
		{Kind: "entry", Seq: 1},
		{Kind: "entry", Seq: 2, MachineryFlagged: true, Turn: paste},
		{Kind: "entry", Seq: 3, MachineryFlagged: true, Turn: steer},
	}
	plain := idleBytes(t, path)
	entries := readSharedFileEntries(t, path)
	if !bytes.Contains(plain, []byte(`"format_version":2`)) || !reflect.DeepEqual(entries, want) {
		t.Fatal("plain replay did not preserve the four semantic v2 entries")
	}
	for i, entry := range entries {
		if entry.Turn.Format != 0 || entry.Turn.TurnID != "" || entry.Turn.TurnKind != "" {
			t.Fatalf("entry %d unexpectedly carries persisted turn identity", i)
		}
	}

	ageIdleFile(t, path)
	requireIdleConversion(t, path, true)
	cold := idleLogicalBytes(t, path)
	if idleStat(t, path).Size() >= int64(len(plain)) || !bytes.Equal(cold, plain) {
		t.Fatal("archive did not preserve original JSONL bytes")
	}
	var archived Entries
	if err := archived.ReadAppended(bytes.NewReader(cold)); err != nil {
		t.Fatal(err)
	}
	if archived.End() != int64(len(plain)) || !reflect.DeepEqual(archived.Retained(), entries) {
		t.Fatal("archived replay differs from plain replay")
	}

	w, restored, err := OpenWriterForSession(path, sharedFileHeader.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if !bytes.Equal(idleBytes(t, path), plain) || !reflect.DeepEqual(restored, entries) {
		t.Fatal("restored history differs from plain history")
	}
	r, err := w.Record(steeringTurn("late"), RecordOptions{Door: DoorSynced, Place: PlaceSession})
	if err != nil || !r.Recorded || r.Offset != int64(len(plain)) || r.Seq != len(entries) || r.Ordinal != uint64(len(entries)) ||
		r.Turn.Format != schema.TurnFormatIdentity || r.Turn.TurnID == "" {
		t.Fatalf("append after legacy prefix: %+v, %v", r, err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	final := idleBytes(t, path)
	want = append(want, Entry{Kind: "entry", MachineryFlagged: true, Seq: r.Seq, Turn: r.Turn})
	if !bytes.HasPrefix(final, plain) || int64(len(final)) != r.Offset+r.Length || !reflect.DeepEqual(readSharedFileEntries(t, path), want) {
		t.Fatal("append changed the legacy prefix or failed to replay exactly once")
	}
}

func TestIdleHistoricalDeclines(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, old, replacement string
		line                   int
		unsupported            bool
	}{
		{"v1", `"format_version":2`, `"format_version":1`, 1, true},
		{"unknown turn field", `"turn":{`, `"turn":{"unknown":true,`, 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, plain := idleProcessFixture(t)
			original := bytes.Replace(plain, []byte(tc.old), []byte(tc.replacement), 1)
			if err := os.WriteFile(path, original, 0600); err != nil {
				t.Fatal(err)
			}
			ageIdleFile(t, path)
			before := idleStat(t, path)
			changed, err := new(IdleBatch).ArchiveIdle(t.Context(), path, sharedFileHeader.SessionID, time.Now(), publishIdle)
			var at *LineError
			if changed || !errors.As(err, &at) || at.Line != tc.line || errors.Is(err, ErrUnsupportedFormat) != tc.unsupported {
				t.Fatalf("changed=%t, expected rejection on line %d: %v", changed, tc.line, err)
			}
			if !os.SameFile(before, idleStat(t, path)) || !bytes.Equal(idleBytes(t, path), original) {
				t.Fatal("declined history was replaced or modified")
			}
		})
	}
}
