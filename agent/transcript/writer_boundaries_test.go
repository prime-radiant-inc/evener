package transcript

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/fuzz/fault"
	"primeradiant.com/evener/llm"
)

type zeroProgressFS struct {
	afero.Fs
	file *zeroProgressFile
}

func (fs *zeroProgressFS) Create(name string) (afero.File, error) {
	file, err := fs.Fs.Create(name)
	if err != nil {
		return nil, err
	}
	fs.file = &zeroProgressFile{File: file}
	return fs.file, nil
}

type zeroProgressFile struct {
	afero.File
	zeroNextWrite bool
}

func (f *zeroProgressFile) Write(p []byte) (int, error) {
	if f.zeroNextWrite {
		f.zeroNextWrite = false
		return 0, nil
	}
	return f.File.Write(p)
}

func TestWriterZeroProgressReturnsErrShortWrite(t *testing.T) {
	fs := &zeroProgressFS{Fs: afero.NewMemMapFs()}
	w, err := newWriterFS(fs, faultTranscriptPath, faultTestHeader(), true)
	if err != nil {
		t.Fatalf("newWriterFS: %v", err)
	}
	fs.file.zeroNextWrite = true

	_, err = w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("not persisted")), RecordOptions{Door: DoorBuffered})
	if !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("Record error = %v, want io.ErrShortWrite", err)
	}
	// The attempt consumed its sequence number but recorded no ordinal.
	if seq := tailNextSeq(w); seq != 1 {
		t.Fatalf("next sequence = %d, want 1: a failed append consumes its sequence", seq)
	}
	if w.tail.nextOrdinal != 0 {
		t.Fatalf("next ordinal = %d, want 0: nothing was recorded", w.tail.nextOrdinal)
	}

	data, err := afero.ReadFile(fs, faultTranscriptPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSuffix(data, []byte{'\n'}), []byte{'\n'})
	if len(lines) != 1 {
		t.Fatalf("persisted lines = %d, want only the v2 header", len(lines))
	}
	var header Header
	if err := json.Unmarshal(lines[0], &header); err != nil {
		t.Fatal(err)
	}
	if err := ValidateHeader(header); err != nil {
		t.Fatalf("persisted header: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestWriterAppendRechecksClosedStateAfterLock(t *testing.T) {
	previousProcs := runtime.GOMAXPROCS(1)
	t.Cleanup(func() { runtime.GOMAXPROCS(previousProcs) })

	fs := afero.NewMemMapFs()
	w, err := newWriterFS(fs, faultTranscriptPath, faultTestHeader(), true)
	if err != nil {
		t.Fatalf("newWriterFS: %v", err)
	}
	before, err := afero.ReadFile(fs, faultTranscriptPath)
	if err != nil {
		t.Fatal(err)
	}

	w.mu.Lock()
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		started <- struct{}{}
		_, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("closed")), RecordOptions{Door: DoorBuffered})
		done <- err
	}()
	<-started
	runtime.Gosched()
	w.closed.Store(true)
	w.mu.Unlock()

	if err := <-done; err != nil {
		t.Fatalf("Append after closed-state transition: %v", err)
	}
	after, err := afero.ReadFile(fs, faultTranscriptPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, before) {
		t.Fatalf("post-lock closed-state append changed transcript:\nbefore=%q\nafter=%q", before, after)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

// partialWriteFS fails one Write after letting it transfer a chosen number of
// bytes, and can fail the rollback truncate that answers it. The two together
// are the shape no rollback can undo: bytes at the tail that are not a record.
type partialWriteFS struct {
	afero.Fs
	file *partialWriteFile
}

func (fs *partialWriteFS) Create(name string) (afero.File, error) {
	file, err := fs.Fs.Create(name)
	if err != nil {
		return nil, err
	}
	fs.file = &partialWriteFile{File: file}
	return fs.file, nil
}

type partialWriteFile struct {
	afero.File
	transferBeforeFailure int
	writeFailure          error
	truncateFailure       error
	syncs                 int
}

func (f *partialWriteFile) Sync() error {
	f.syncs++
	return f.File.Sync()
}

func (f *partialWriteFile) Write(p []byte) (int, error) {
	if f.writeFailure == nil {
		return f.File.Write(p)
	}
	failure := f.writeFailure
	f.writeFailure = nil
	transfer := min(f.transferBeforeFailure, len(p))
	n, err := f.File.Write(p[:transfer])
	if err != nil {
		return n, err
	}
	return n, failure
}

func (f *partialWriteFile) Truncate(size int64) error {
	if f.truncateFailure == nil {
		return f.File.Truncate(size)
	}
	failure := f.truncateFailure
	f.truncateFailure = nil
	return failure
}

// armPartialWriteFailure returns a writer whose next entry write transfers
// transferBytes and then fails, with the rollback truncate failing behind it.
func armPartialWriteFailure(t *testing.T, transferBytes int) (*Writer, *partialWriteFS) {
	t.Helper()
	fs := &partialWriteFS{Fs: afero.NewMemMapFs()}
	w, err := newWriterFS(fs, faultTranscriptPath, faultTestHeader(), true)
	if err != nil {
		t.Fatalf("newWriterFS: %v", err)
	}
	w.TrackFailures(nil, 0)
	fs.file.transferBeforeFailure = transferBytes
	fs.file.writeFailure = errors.New("injected transcript write failure")
	fs.file.truncateFailure = errors.New("injected transcript rollback failure")
	return w, fs
}

// A write that stopped mid-line and could not be rolled back leaves bytes that
// are not a record. Appending after them would weld the next entry onto the
// remains of this one, so the writer has to refuse rather than hand a reader a
// file it will reject whole.
func TestAppendDurable_PartialLineRollbackFailurePoisonsWriter(t *testing.T) {
	w, fs := armPartialWriteFailure(t, 12)

	_, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("interrupted")), RecordOptions{Door: DoorDurable})
	if !errors.Is(err, ErrRollbackFailed) {
		t.Fatalf("append error = %v, want a rollback failure over the partial line", err)
	}
	if seq := tailNextSeq(w); seq != 1 {
		t.Fatalf("next sequence = %d, want 1: an append consumes its sequence even when it records nothing", seq)
	}
	if w.tail.nextOrdinal != 0 {
		t.Fatalf("next ordinal = %d, want 0: a partial line is no entry", w.tail.nextOrdinal)
	}

	before, err := afero.ReadFile(fs, faultTranscriptPath)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("would weld onto the partial line")), RecordOptions{Door: DoorDurable}); !errors.Is(err, ErrWriterPoisoned) {
		t.Fatalf("append after an unresolved partial write = %v, want ErrWriterPoisoned", err)
	}
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("the buffered door too")), RecordOptions{Door: DoorBuffered}); !errors.Is(err, ErrWriterPoisoned) {
		t.Fatalf("buffered append after an unresolved partial write = %v, want ErrWriterPoisoned", err)
	}
	after, err := afero.ReadFile(fs, faultTranscriptPath)
	if err != nil {
		t.Fatalf("read back after refusals: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("refused appends changed the file: %q then %q", before, after)
	}
}

// A write that transferred the whole line before failing leaves a record a
// reader will see, so the append returns nil and the failure surfaces as a
// warning. Its sequence number is spent and the failure it settles is counted,
// exactly as the retained-entry path does — and the writer stays USABLE: a
// whole line is dirty debt the next fsync settles, not a partial-line poison.
func TestAppendDurable_WholeLineWriteFailureSpendsSequence(t *testing.T) {
	w, fs := armPartialWriteFailure(t, math.MaxInt32)

	retained := toolResultTurn(llm.ToolResultData{ToolCallID: "call_1", Name: "read_file", IsError: true})
	if _, err := w.Record(retained, RecordOptions{Door: DoorDurable}); err != nil {
		t.Fatalf("append error = %v, want nil: the whole line is a record", err)
	}
	if len(w.DrainWarnings()) != 1 {
		t.Fatal("the retained write surfaced no warning")
	}
	if seq := tailNextSeq(w); seq != 1 {
		t.Fatalf("next sequence = %d, want 1: a whole line a reader sees spends its sequence", seq)
	}
	if count, ok := w.FailedToolCalls(); !ok || count != 1 {
		t.Fatalf("failure count = %d (counted=%v), want the 1 a reader of the transcript counts", count, ok)
	}
	// A whole line that landed is a record, not a partial-line poison: the
	// writer stays usable and the next fsync settles the debt.
	if w.Poisoned() {
		t.Fatal("a retained whole line poisoned the writer; only a partial line does")
	}

	data, err := afero.ReadFile(fs, faultTranscriptPath)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	lines := bytes.Split(bytes.TrimRight(data, "\n"), []byte{'\n'})
	if len(lines) != 2 {
		t.Fatalf("lines = %d, want the header and the retained entry", len(lines))
	}
	entry, err := DecodeEntry(lines[1])
	if err != nil {
		t.Fatalf("decode retained entry: %v", err)
	}
	if entry.Seq != 0 {
		t.Fatalf("retained entry seq = %d, want the 0 the next append must not reuse", entry.Seq)
	}
}

// The buffered door attempts no rollback, so whatever a failed write left at
// the tail simply stays. That is harmless only while nothing follows it: the
// next append would run its record onto the remains of this one and make the
// file unreadable whole, so the writer has to stop here too.
func TestAppend_PartialLineFailurePoisonsWriter(t *testing.T) {
	w, fs := armPartialWriteFailure(t, 12)

	_, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("interrupted")), RecordOptions{Door: DoorBuffered})
	if err == nil || errors.Is(err, ErrWriterPoisoned) {
		t.Fatalf("buffered append error = %v, want the write failure itself", err)
	}
	if seq := tailNextSeq(w); seq != 1 {
		t.Fatalf("next sequence = %d, want 1: an append consumes its sequence even when it records nothing", seq)
	}
	if w.tail.nextOrdinal != 0 {
		t.Fatalf("next ordinal = %d, want 0: a partial line is no entry", w.tail.nextOrdinal)
	}

	before, err := afero.ReadFile(fs, faultTranscriptPath)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("would weld onto the partial line")), RecordOptions{Door: DoorBuffered}); !errors.Is(err, ErrWriterPoisoned) {
		t.Fatalf("buffered append after an unresolved partial write = %v, want ErrWriterPoisoned", err)
	}
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("the durable door too")), RecordOptions{Door: DoorDurable}); !errors.Is(err, ErrWriterPoisoned) {
		t.Fatalf("durable append after an unresolved partial write = %v, want ErrWriterPoisoned", err)
	}
	after, err := afero.ReadFile(fs, faultTranscriptPath)
	if err != nil {
		t.Fatalf("read back after refusals: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("refused appends changed the file: %q then %q", before, after)
	}
}

// A buffered write that transferred the whole line before failing left a record
// a reader will see, so the append returns nil and the failure surfaces as a
// warning; it spends its sequence number and counts the failures it settles —
// the same accounting the durable door does for a retained line.
func TestAppend_WholeLineFailureSpendsSequence(t *testing.T) {
	w, _ := armPartialWriteFailure(t, math.MaxInt32)

	retained := toolResultTurn(llm.ToolResultData{ToolCallID: "call_1", Name: "read_file", IsError: true})
	if _, err := w.Record(retained, RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("buffered append error = %v, want nil: the whole line is a record", err)
	}
	if len(w.DrainWarnings()) != 1 {
		t.Fatal("the retained buffered write surfaced no warning")
	}
	if seq := tailNextSeq(w); seq != 1 {
		t.Fatalf("next sequence = %d, want 1: a whole line a reader sees spends its sequence", seq)
	}
	if count, ok := w.FailedToolCalls(); !ok || count != 1 {
		t.Fatalf("failure count = %d (counted=%v), want the 1 a reader of the transcript counts", count, ok)
	}
	// The whole line is a record, so the writer stays usable — a partial line
	// is the only thing that poisons it.
	if w.Poisoned() {
		t.Fatal("a retained whole line poisoned the buffered writer; only a partial line does")
	}
}

// A write that transferred nothing is the shape every pre-existing
// write-failure fixture produces, and it leaves the file and the writer's
// position exactly as they were. There is nothing at the tail to guard, so the
// writer stays usable and a retry still lands.
func TestAppend_NoBytesWrittenLeavesWriterUsable(t *testing.T) {
	w, fs := armPartialWriteFailure(t, 0)

	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("never left the caller")), RecordOptions{Door: DoorBuffered}); err == nil {
		t.Fatal("buffered append reported success over an injected write failure")
	}
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("retry")), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("retry after a write that transferred nothing: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	data, err := afero.ReadFile(fs, faultTranscriptPath)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	lines := bytes.Split(bytes.TrimRight(data, "\n"), []byte{'\n'})
	if len(lines) != 2 {
		t.Fatalf("lines = %d, want the header and the landed retry", len(lines))
	}
	entry, err := DecodeEntry(lines[1])
	if err != nil {
		t.Fatalf("decode retry entry: %v", err)
	}
	if entry.Seq != 1 {
		t.Fatalf("retry entry seq = %d, want 1: the failed append consumed 0", entry.Seq)
	}
}

// faultedOsWriter builds a writer over a real filesystem under a fault plan, so
// a write past the file's end behaves the way a filesystem really behaves
// rather than the way a memory map chooses to.
func faultedOsWriter(t *testing.T, plan []byte) (*Writer, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "session", "transcript.jsonl")
	w, err := newWriterFS(fault.FS(afero.NewOsFs(), fault.FromBytes(plan)), path, faultTestHeader(), true)
	if err != nil {
		t.Fatalf("newWriterFS: %v", err)
	}
	return w, path
}

// rollbackLostPositionPlan faults the entry sync (2) and the seek that closes
// the rollback (4), letting the truncate between them succeed: the entry is
// removed from the file while the writer's own position stays where the entry
// ended, past the file's new end.
func rollbackLostPositionPlan(extraFaults ...int) []byte {
	plan := bytes.Repeat([]byte{0x01}, 128)
	plan[created+2] = 0x00
	plan[created+4] = 0x00
	for _, op := range extraFaults {
		plan[created+op] = 0x00
	}
	return plan
}

// assertSingleLandedEntry requires the file to parse as the header plus exactly
// one entry carrying text, with no zero-filled gap anywhere in it.
func assertSingleLandedEntry(t *testing.T, path, text string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if i := bytes.IndexByte(data, 0); i >= 0 {
		t.Fatalf("transcript holds a zero-filled gap at byte %d: a write landed past the file's end\n%q", i, data)
	}
	lines := bytes.Split(bytes.TrimRight(data, "\n"), []byte{'\n'})
	if len(lines) != 2 {
		t.Fatalf("lines = %d, want the header and one entry\n%q", len(lines), data)
	}
	entry, err := DecodeEntry(lines[1])
	if err != nil {
		t.Fatalf("decode entry: %v\n%q", err, lines[1])
	}
	if entry.Turn.Message.Text() != text {
		t.Fatalf("entry text = %q, want %q", entry.Turn.Message.Text(), text)
	}
	if entry.Seq != 1 {
		t.Fatalf("entry seq = %d, want 1: the rolled-back entry consumed 0", entry.Seq)
	}
}

// A rollback whose truncate removed the entry but whose seek could not restore
// the file position leaves the writer pointing past the file's end. The durable
// door seeks for itself before every append, but the buffered door does not, so
// without repositioning its record lands past the end behind a gap the
// filesystem zero-fills — a line no reader can decode, in a file every reader
// then rejects whole. The writer is right to stay usable here (the file is
// consistent and the re-emit path needs it), so it has to re-establish the end
// instead.
func TestAppend_RepositionsAfterRollbackLostTheFileEnd(t *testing.T) {
	w, path := faultedOsWriter(t, rollbackLostPositionPlan())

	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("rolled back")), RecordOptions{Door: DoorDurable}); !errors.Is(err, ErrRollbackFailed) {
		t.Fatalf("durable append error = %v, want the rollback failure that lost the position", err)
	}
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("lands at the end")), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("buffered append after the rollback: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	assertSingleLandedEntry(t, path, "lands at the end")
}

// Re-establishing the end can itself fail. That append must write nothing and
// say so, and the writer must still know its end is unestablished so the next
// attempt tries again rather than writing into the gap.
func TestAppend_RetriesAfterAFailedReposition(t *testing.T) {
	w, path := faultedOsWriter(t, rollbackLostPositionPlan(5))

	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("rolled back")), RecordOptions{Door: DoorDurable}); !errors.Is(err, ErrRollbackFailed) {
		t.Fatalf("durable append error = %v, want the rollback failure that lost the position", err)
	}
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("never left the caller")), RecordOptions{Door: DoorBuffered}); err == nil {
		t.Fatal("buffered append reported success over a failed reposition")
	}
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("lands at the end")), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("buffered append after the reposition recovered: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	assertSingleLandedEntry(t, path, "lands at the end")
}

// A buffered write that landed the whole line before failing left bytes in the
// file that nothing has synced. Close is the writer's last chance to make them
// durable and it syncs only what it knows is dirty, so a failure path that
// counts the entry and leaves the writer clean hands back a file whose last
// record never reached the disk.
func TestAppend_WholeLineFailureLeavesTheWriterDirtyForClose(t *testing.T) {
	w, fs := armPartialWriteFailure(t, math.MaxInt32)

	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("landed unsynced")), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("buffered append error = %v, want nil: the whole line is a record", err)
	}
	before := fs.file.syncs
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := fs.file.syncs - before; got != 1 {
		t.Fatalf("Close made %d syncs, want the one that flushes the line the failed append left in the file", got)
	}
}

// A write that stopped mid-line and could not be rolled back leaves bytes that
// are not a record. Both doors poison the writer so no later append welds onto
// the remains; the durable door reports its failed rollback, the buffered door
// reports the write failure itself.
func TestAppend_PartialLinePoisonsWriter(t *testing.T) {
	cases := []struct {
		name             string
		door, otherDoor  Door
		wantRollbackFail bool
	}{
		{"durable", DoorDurable, DoorBuffered, true},
		{"buffered", DoorBuffered, DoorDurable, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, fs := armPartialWriteFailure(t, 12)

			_, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("interrupted")), RecordOptions{Door: tc.door})
			if err == nil {
				t.Fatal("append over an injected write failure reported success")
			}
			if tc.wantRollbackFail {
				if !errors.Is(err, ErrRollbackFailed) {
					t.Fatalf("append error = %v, want a rollback failure over the partial line", err)
				}
			} else if errors.Is(err, ErrWriterPoisoned) {
				t.Fatalf("buffered append error = %v, want the write failure itself", err)
			}
			if seq := tailNextSeq(w); seq != 1 {
				t.Fatalf("next sequence = %d, want 1: an append consumes its sequence even when it records nothing", seq)
			}
			if w.tail.nextOrdinal != 0 {
				t.Fatalf("next ordinal = %d, want 0: a partial line is no entry", w.tail.nextOrdinal)
			}

			before, err := afero.ReadFile(fs, faultTranscriptPath)
			if err != nil {
				t.Fatalf("read back: %v", err)
			}
			if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("would weld onto the partial line")), RecordOptions{Door: tc.door}); !errors.Is(err, ErrWriterPoisoned) {
				t.Fatalf("append after an unresolved partial write = %v, want ErrWriterPoisoned", err)
			}
			if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("the other door too")), RecordOptions{Door: tc.otherDoor}); !errors.Is(err, ErrWriterPoisoned) {
				t.Fatalf("append through the other door after an unresolved partial write = %v, want ErrWriterPoisoned", err)
			}
			after, err := afero.ReadFile(fs, faultTranscriptPath)
			if err != nil {
				t.Fatalf("read back after refusals: %v", err)
			}
			if !bytes.Equal(before, after) {
				t.Fatalf("refused appends changed the file: %q then %q", before, after)
			}
		})
	}
}

// A write that transferred the whole line before failing leaves a record a
// reader sees, so both doors return nil and surface the failure as a warning.
// Its sequence number is spent, the failure is counted, and the writer stays
// usable: a whole line is dirty debt the next fsync settles, not a poison.
func TestAppend_WholeLineFailureSpendsSequenceAcrossDoors(t *testing.T) {
	cases := []struct {
		name string
		door Door
	}{
		{"durable", DoorDurable},
		{"buffered", DoorBuffered},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, fs := armPartialWriteFailure(t, math.MaxInt32)

			retained := toolResultTurn(llm.ToolResultData{ToolCallID: "call_1", Name: "read_file", IsError: true})
			if _, err := w.Record(retained, RecordOptions{Door: tc.door}); err != nil {
				t.Fatalf("append error = %v, want nil: the whole line is a record", err)
			}
			if len(w.DrainWarnings()) != 1 {
				t.Fatal("the retained write surfaced no warning")
			}
			if seq := tailNextSeq(w); seq != 1 {
				t.Fatalf("next sequence = %d, want 1: a whole line a reader sees spends its sequence", seq)
			}
			if count, ok := w.FailedToolCalls(); !ok || count != 1 {
				t.Fatalf("failure count = %d (counted=%v), want the 1 a reader of the transcript counts", count, ok)
			}
			if w.Poisoned() {
				t.Fatal("a retained whole line poisoned the writer; only a partial line does")
			}

			data, err := afero.ReadFile(fs, faultTranscriptPath)
			if err != nil {
				t.Fatalf("read back: %v", err)
			}
			lines := bytes.Split(bytes.TrimRight(data, "\n"), []byte{'\n'})
			if len(lines) != 2 {
				t.Fatalf("lines = %d, want the header and the retained entry", len(lines))
			}
			entry, err := DecodeEntry(lines[1])
			if err != nil {
				t.Fatalf("decode retained entry: %v", err)
			}
			if entry.Seq != 0 {
				t.Fatalf("retained entry seq = %d, want the 0 the next append must not reuse", entry.Seq)
			}
		})
	}
}

// A write that transferred nothing leaves the file and the writer's position
// exactly as they were. There is nothing at the tail to guard, so the writer
// stays usable and a retry still lands through either door.
func TestAppend_WriteTransferredNothingLeavesWriterUsable(t *testing.T) {
	cases := []struct {
		name             string
		door             Door
		wantRollbackFail bool
		retryText        string
	}{
		{"durable", DoorDurable, true, "lands"},
		{"buffered", DoorBuffered, false, "retry"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, fs := armPartialWriteFailure(t, 0)

			_, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("never left the caller")), RecordOptions{Door: tc.door})
			if err == nil {
				t.Fatal("append reported success over an injected write failure")
			}
			if tc.wantRollbackFail {
				if !errors.Is(err, ErrRollbackFailed) {
					t.Fatalf("append error = %v, want the rollback failure over a write that transferred nothing", err)
				}
			} else if errors.Is(err, ErrRollbackFailed) {
				t.Fatalf("buffered append error = %v, want the write failure itself, not a rollback failure", err)
			}
			if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant(tc.retryText)), RecordOptions{Door: tc.door}); err != nil {
				t.Fatalf("append after a write that transferred nothing: %v", err)
			}
			if err := w.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			entries := faultTestEntries(t, fs)
			if len(entries) != 1 {
				t.Fatalf("entries a reader sees = %d, want only the append that landed", len(entries))
			}
			if got := entries[0].Turn.Message.Text(); got != tc.retryText {
				t.Fatalf("entry text = %q, want the append that landed", got)
			}
			if entries[0].Seq != 1 {
				t.Fatalf("entry seq = %d, want 1: the failed append consumed 0", entries[0].Seq)
			}
		})
	}
}
