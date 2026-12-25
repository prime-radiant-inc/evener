package transcript

import (
	"bytes"
	"context"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// commitTurns is a compaction commit over the entries named by its copies.
func commitTurns(originals ...uint64) []Placed {
	turns := []Placed{
		{Turn: schema.NewTurn(schema.TurnCheckpoint, llm.User("checkpoint")), Place: PlaceSession},
		{Turn: schema.NewTurn(schema.TurnSummary, llm.User("summary")), Place: PlaceSession},
	}
	for _, ordinal := range originals {
		turn := schema.NewTurn(schema.TurnUserInput, llm.User("copy"))
		turn.OriginalOrdinal = &ordinal
		turns = append(turns, Placed{Turn: turn, Place: PlaceVerbatim})
	}
	note := schema.NewTurn(schema.TurnSteering, llm.User("note"))
	note.SteeringKind = events.SteeringKindNoteHandoff
	return append(turns, Placed{Turn: note, Place: PlaceSession})
}

func scanTexts(t *testing.T, path string) (texts []string, torn bool) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close() //nolint:errcheck // read-only
	result, err := Scan(context.Background(), f, 0, func(_ []byte, entry Entry) error {
		texts = append(texts, entry.Turn.Message.Text())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return texts, result.TornTail
}

func entryTexts(entries []Entry) []string {
	var texts []string
	for _, entry := range entries {
		texts = append(texts, entry.Turn.Message.Text())
	}
	return texts
}

// Every reader of a transcript that ends in a torn line, and the resume that
// repairs it, agree on its entries.
func TestTornTailAfterACompactionMarker(t *testing.T) {
	t.Parallel()
	plain := func(text string) Placed { return Placed{Turn: steeringTurn(text), Place: PlaceSession} }
	whole := []string{"checkpoint", "summary", "copy", "note"}
	for name, test := range map[string]struct {
		batches [][]Placed // the last one's last line is torn
		want    []string
	}{
		"ordinary line":           {[][]Placed{{plain("a")}, {plain("b")}}, []string{"a"}},
		"in the commit":           {[][]Placed{{plain("a")}, {plain("b")}, commitTurns(1)}, []string{"a", "b"}},
		"second commit in a row":  {[][]Placed{{plain("a")}, commitTurns(0), commitTurns(0)}, append([]string{"a"}, whole...)},
		"after the session wrote": {[][]Placed{{plain("a")}, commitTurns(0), {plain("b")}, {plain("c")}}, slices.Concat([]string{"a"}, whole, []string{"b"})},
		"marker is all there is":  {[][]Placed{commitTurns()}, []string{"checkpoint"}},
		"copies without a marker": {[][]Placed{{plain("a")}, commitTurns(0)[2:]}, []string{"a", "copy"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w, path := newRecordWriter(t)
			for _, batch := range test.batches {
				if _, err := w.RecordCommit(batch); err != nil {
					t.Fatal(err)
				}
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Truncate(path, info.Size()-1); err != nil {
				t.Fatal(err)
			}

			if got, torn := scanTexts(t, path); !torn || !slices.Equal(got, test.want) {
				t.Fatalf("scan = %q, torn %v, want %q", got, torn, test.want)
			}
			w, entries, err := OpenWriterForSession(path, "")
			if err != nil {
				t.Fatal(err)
			}
			defer w.Close() //nolint:errcheck // fixture
			if got := entryTexts(entries); !slices.Equal(got, test.want) {
				t.Fatalf("resume = %q, want %q", got, test.want)
			}
			rec, err := w.Record(steeringTurn("next"), RecordOptions{Door: DoorDurable})
			if err != nil || rec.Ordinal != uint64(len(test.want)) || rec.Seq != len(test.want) {
				t.Fatalf("next = %+v, %v, want ordinal and sequence number %d", rec, err, len(test.want))
			}
			if got, torn := scanTexts(t, path); torn || !slices.Equal(got, append(slices.Clone(test.want), "next")) {
				t.Fatalf("scan after the next append = %q, torn %v", got, torn)
			}
		})
	}
}

// A writer still open on the file knows which commit it recorded: another open
// that finds a torn line behind it takes out that line alone.
func TestResumeKeepsACommitAnOpenWriterRecorded(t *testing.T) {
	t.Parallel()
	w, path := newRecordWriter(t)
	for _, batch := range [][]Placed{{{Turn: steeringTurn("a")}}, commitTurns(0)} {
		if _, err := w.RecordCommit(batch); err != nil {
			t.Fatal(err)
		}
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"kind":"entry","se`); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, entries, err := OpenWriterForSession(path, "")
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close() //nolint:errcheck // fixture
	if got, want := entryTexts(entries), []string{"a", "checkpoint", "summary", "copy", "note"}; !slices.Equal(got, want) {
		t.Fatalf("resume = %q, want %q", got, want)
	}
}

// syncFaultFS fails the syncs of the files it opened while it is armed.
type syncFaultFS struct {
	afero.Fs
	armed bool
}

type syncFaultFile struct {
	afero.File
	fs *syncFaultFS
}

func (fs *syncFaultFS) OpenFile(name string, flag int, mode os.FileMode) (afero.File, error) {
	f, err := fs.Fs.OpenFile(name, flag, mode)
	return &syncFaultFile{File: f, fs: fs}, err
}

func (f *syncFaultFile) Sync() error {
	if f.fs.armed {
		f.fs.armed = false
		return errors.New("sync refused")
	}
	return f.File.Sync()
}

// A commit is one write: when it fails, nothing of it is in the file, no
// consumer heard of it, and the next entry is placed as if it had not run.
func TestRecordCommitRecordsAllOrNothing(t *testing.T) {
	t.Parallel()
	created, path := newRecordWriter(t)
	if _, err := created.Record(steeringTurn("a"), RecordOptions{Door: DoorDurable}); err != nil {
		t.Fatal(err)
	}
	if err := created.Close(); err != nil {
		t.Fatal(err)
	}
	fs := &syncFaultFS{Fs: afero.NewOsFs()}
	w, _, err := OpenWriterForSessionWithFS(fs, path, "")
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close() //nolint:errcheck // fixture
	w.SyncInterval = time.Hour
	var heard []uint64
	w.OnRecorded(func(rec Record) { heard = append(heard, rec.Ordinal) })
	w.BeginExecution("turn_m9", false)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	fs.armed = true
	if records, err := w.RecordCommit(commitTurns(0)); err == nil || len(records) != 0 {
		t.Fatalf("refused commit = %+v, %v", records, err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, before) || w.RecordedLength() != int64(len(before)) || len(heard) != 0 {
		t.Fatalf("a refused commit left %d of %d bytes, recorded length %d, notifications %v", len(after), len(before), w.RecordedLength(), heard)
	}

	records, err := w.RecordCommit(commitTurns(0))
	if err != nil || len(records) != 4 {
		t.Fatalf("commit = %+v, %v", records, err)
	}
	if !slices.Equal(heard, []uint64{1, 2, 3, 4}) {
		t.Fatalf("notified of %v", heard)
	}
	if first := records[0].Turn; first.TurnID != "turn_m9" || first.TurnKind != schema.TurnSpanExecution {
		t.Fatalf("the execution's first entry = %+v", first)
	}
	if copied := records[2].Turn; copied.TurnID != "" {
		t.Fatalf("a copy took the running turn's identity: %+v", copied)
	}
}
