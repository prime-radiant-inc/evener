package transcript

import (
	"bytes"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/fuzz/fault"
	"primeradiant.com/evener/llm"
)

type zeroProgressFS struct {
	afero.Fs
	file *zeroProgressFile
}

func (fs *zeroProgressFS) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	file, err := fs.Fs.OpenFile(name, flag, perm)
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

	entries := readEntries(t, fs, faultTranscriptPath)
	// The header line is not an entry: no entries were written.
	if len(entries) != 0 {
		t.Fatalf("persisted entries = %d, want none: only the header line is present", len(entries))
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
	ops := []int{created + 2, created + 4}
	for _, op := range extraFaults {
		ops = append(ops, created+op)
	}
	return faultPlan(ops...)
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
	entries := readEntries(t, afero.NewOsFs(), path)
	// The header line is not an entry: one entry was written.
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want one entry after the header\n%q", len(entries), data)
	}
	entry := entries[0]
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

			entries := readEntries(t, fs, faultTranscriptPath)
			// The header line is not an entry: one entry was written.
			if len(entries) != 1 {
				t.Fatalf("entries = %d, want the retained entry after the header", len(entries))
			}
			entry := entries[0]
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

			entries := readEntries(t, fs, faultTranscriptPath)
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

const faultTranscriptPath = "/session/transcript.jsonl"

// created is how many operations newWriterFS spends on a transcript whose
// directory is new, below one that is there. An append's operations count on
// from it.
const created = 11

// --- 1. newWriterFS error arms -------------------------------------------------

// The op-index ordering for newWriterFS was established empirically:
//
//	0-1 = Stat   2 = MkdirAll   3-4 = Open and Sync of the parent directory
//	5 = Stat directory   6 = exclusive OpenFile   7 = header Write   8 = header Sync
//	9-10 = Open and Sync of the transcript's directory
func TestNewWriterFS_ErrorArms(t *testing.T) {
	cases := []struct {
		name    string
		faultOp int
		pathOp  string
	}{
		{"DirLookup", 0, "stat"},
		{"MkdirAll", 2, "mkdir"},
		{"DirNameSync", 4, ""},
		{"DirIdentity", 5, "stat"},
		{"Create", 6, "open"},
		{"HeaderWrite", 7, ""},
		{"HeaderSync", 8, ""},
		{"FileNameSync", 10, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			disk := afero.NewMemMapFs()
			fs := fault.FS(disk, fault.FromBytes(faultPlan(tc.faultOp)))
			w, err := newWriterFS(fs, faultTranscriptPath, faultTestHeader(), true)
			if err == nil {
				t.Fatalf("expected error faulting op %d", tc.faultOp)
			}
			if w != nil {
				t.Fatalf("writer leaked on error path: %+v", w)
			}
			var pathErr *os.PathError
			if errors.As(err, &pathErr) != (tc.pathOp != "") || pathErr != nil && pathErr.Op != tc.pathOp {
				t.Fatalf("fault at unexpected operation: %v", err)
			}
			if !errors.Is(err, fault.ErrInjected) {
				t.Fatalf("error = %v, want wrapped fault.ErrInjected", err)
			}
			if left, err := afero.Exists(disk, faultTranscriptPath); err != nil || left {
				t.Fatalf("a file without its header is left behind (%v, %v)", left, err)
			}
		})
	}
}

// --- 2. Append / append() paths ------------------------------------------------

// A durable append whose sync fails and whose rollback cannot truncate the
// entry back out leaves that entry in the file. The writer's own bookkeeping
// has to agree with what a later reader of the file sees: the seq the entry
// took is spent, so the next append must not reuse it, and the failure the
// entry settles is one that reader counts. Indices: entry Sync 2 (fault),
// rollback Truncate 3 (fault).
func TestAppendDurable_RetainedEntryAdvancesSequenceAndFailureCount(t *testing.T) {
	plan := faultPlan(created+2, created+3) // entry Sync, rollback Truncate
	base := afero.NewMemMapFs()
	w, err := newWriterFS(fault.FS(base, fault.FromBytes(plan)), faultTranscriptPath, faultTestHeader(), true)
	if err != nil {
		t.Fatalf("newWriterFS: %v", err)
	}
	w.TrackFailures(nil, 0)

	retained := toolResultTurn(llm.ToolResultData{ToolCallID: "call_1", Name: "read_file", IsError: true})
	// The entry is a record, so the durable append returns nil; it is not yet
	// durable (retained debt), which the writer tracks as dirty and the sync
	// failure surfaces as a warning. The writer stays usable.
	if _, err := w.Record(retained, RecordOptions{Door: DoorDurable}); err != nil {
		t.Fatalf("append error = %v, want nil: the whole line is a record", err)
	}
	if w.Poisoned() {
		t.Fatal("a retained whole line poisoned the writer; retained is debt, not poison")
	}
	if len(w.DrainWarnings()) != 1 {
		t.Fatal("the retained entry surfaced no warning")
	}
	// The next durable append settles the debt with its own fsync; no barrier
	// is needed to keep writing.
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("after")), RecordOptions{Door: DoorDurable}); err != nil {
		t.Fatalf("append after retained entry: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	entries := readEntries(t, base, faultTranscriptPath)
	if len(entries) != 2 {
		t.Fatalf("entries a reader sees = %d, want the retained entry and the one after it", len(entries))
	}
	if entries[1].Seq <= entries[0].Seq {
		t.Fatalf("seq %d follows retained seq %d, want a strictly greater sequence", entries[1].Seq, entries[0].Seq)
	}

	reader := NewFailureCounter(0)
	for _, entry := range entries {
		reader.Observe(entry.Turn)
	}
	count, ok := w.FailedToolCalls()
	if !ok || count != reader.Count() {
		t.Fatalf("writer failure count = %d (counted=%v), want the %d a reader of the transcript counts", count, ok, reader.Count())
	}
}

// The buffered door rolls nothing back, so a sync that fails leaves the whole
// line in the file — a record every reader of this transcript will see for the
// rest of the process. The append returns nil (the entry is a record) and
// surfaces the sync failure as a warning; its sequence number is spent, or the
// next append takes that number again and a reader finds two entries claiming
// one sequence. The writer stays usable — the position is still the file's
// end. This is the ordinary recordTurn door: the default SyncInterval of 0
// sends every buffered append through it. Indices: entry Write 0, entry Sync 1 (fault).
func TestAppend_SyncFailureSpendsTheSequenceOfTheLineItLeft(t *testing.T) {
	plan := faultPlan(created + 1) // entry Sync
	base := afero.NewMemMapFs()
	w, err := newWriterFS(fault.FS(base, fault.FromBytes(plan)), faultTranscriptPath, faultTestHeader(), true)
	if err != nil {
		t.Fatalf("newWriterFS: %v", err)
	}
	w.TrackFailures(nil, 0)

	retained := toolResultTurn(llm.ToolResultData{ToolCallID: "call_1", Name: "read_file", IsError: true})
	if _, err := w.Record(retained, RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("buffered append error = %v, want nil: the whole line is a record", err)
	}
	warnings := w.DrainWarnings()
	if len(warnings) != 1 {
		t.Fatal("the buffered sync failure surfaced no warning")
	}
	if msg := warnings[0].Error(); !strings.HasPrefix(msg, "sync transcript entry") {
		t.Fatalf("warning %q does not name the entry sync", msg)
	} else if strings.Contains(msg, "rollback") {
		t.Fatalf("buffered append warning %q names rollback; a buffered whole line must not roll back", msg)
	}
	if w.Poisoned() {
		t.Fatal("a buffered sync failure poisoned the writer; its whole line is a record and it stays usable")
	}
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("after")), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("append after the faulted sync: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	entries := readEntries(t, base, faultTranscriptPath)
	if len(entries) != 2 {
		t.Fatalf("entries a reader sees = %d, want the unsynced line and the one after it", len(entries))
	}
	if entries[1].Seq <= entries[0].Seq {
		t.Fatalf("seq %d follows seq %d, want a strictly greater sequence", entries[1].Seq, entries[0].Seq)
	}

	reader := NewFailureCounter(0)
	for _, entry := range entries {
		reader.Observe(entry.Turn)
	}
	count, ok := w.FailedToolCalls()
	if !ok || count != reader.Count() {
		t.Fatalf("writer failure count = %d (counted=%v), want the %d a reader of the transcript counts", count, ok, reader.Count())
	}
}

// --- 3. Durable append fault outcomes -----------------------------------------

// TestAppendDurable_Faults drives every durable append failure path through one
// fault-index table: a clean rollback surfaces the wrapped failure, a rollback
// that cannot truncate leaves a retained whole line, and the seek and sync
// rollback failures report their own detail.
func TestAppendDurable_Faults(t *testing.T) {
	cases := []struct {
		name             string
		faultOps         []int
		wantRetained     bool
		wantErrPrefix    string
		wantErrContains  []string
		wantErrAbsent    []string
		wantInjected     bool
		wantRollbackFail bool
		wantWarningHas   []string
		checkAccounting  bool
	}{
		{
			name:            "write fails, rollback succeeds",
			faultOps:        []int{1},
			wantErrPrefix:   "write transcript entry",
			wantErrAbsent:   []string{"rollback failed"},
			wantInjected:    true,
			checkAccounting: true,
		},
		{
			name:          "sync fails, rollback succeeds",
			faultOps:      []int{2},
			wantErrPrefix: "sync transcript entry",
			wantErrAbsent: []string{"rollback failed"},
			wantInjected:  true,
		},
		{
			name:          "seek start fails",
			faultOps:      []int{0},
			wantErrPrefix: "seek transcript append start",
			wantInjected:  true,
		},
		{
			name:             "write fails, rollback truncate fails",
			faultOps:         []int{1, 2},
			wantErrPrefix:    "write transcript entry",
			wantErrContains:  []string{"rollback failed"},
			wantRollbackFail: true,
		},
		{
			name:             "sync fails, rollback truncate fails",
			faultOps:         []int{2, 3},
			wantRetained:     true,
			wantRollbackFail: true,
			wantWarningHas:   []string{"rollback failed", "truncate to"},
		},
		{
			name:             "sync fails, rollback seek fails",
			faultOps:         []int{2, 4},
			wantErrPrefix:    "sync transcript entry",
			wantErrContains:  []string{"rollback failed", "seek eof"},
			wantRollbackFail: true,
		},
		{
			name:             "sync fails, rollback truncate and seek fail",
			faultOps:         []int{2, 3, 4},
			wantRetained:     true,
			wantRollbackFail: true,
			wantWarningHas:   []string{"rollback failed", "seek eof"},
		},
		{
			name:             "sync fails, rollback sync fails",
			faultOps:         []int{2, 5},
			wantErrPrefix:    "sync transcript entry",
			wantErrContains:  []string{"rollback failed", "sync rollback truncate"},
			wantRollbackFail: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ops := make([]int, len(tc.faultOps))
			for i, op := range tc.faultOps {
				ops[i] = created + op
			}
			plan := faultPlan(ops...)
			fs := fault.FS(afero.NewMemMapFs(), fault.FromBytes(plan))
			w, err := newWriterFS(fs, faultTranscriptPath, faultTestHeader(), true)
			if err != nil {
				t.Fatalf("newWriterFS: %v", err)
			}
			_, recordErr := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("x")), RecordOptions{Door: DoorDurable})
			if tc.wantRetained {
				if recordErr != nil {
					t.Fatalf("Record(DoorDurable) error = %v, want nil: the truncate failed, so the whole line is a record", recordErr)
				}
				warnings := w.DrainWarnings()
				if len(warnings) != 1 {
					t.Fatalf("warnings = %d, want the one retained entry", len(warnings))
				}
				msg := warnings[0].Error()
				for _, want := range tc.wantWarningHas {
					if !strings.Contains(msg, want) {
						t.Fatalf("warning = %q, want a rollback-failed %q detail", msg, want)
					}
				}
				if tc.wantRollbackFail && !errors.Is(warnings[0], ErrRollbackFailed) {
					t.Fatalf("warning = %v, want it to wrap ErrRollbackFailed", warnings[0])
				}
				if w.Poisoned() {
					t.Fatal("a retained whole line poisoned the writer; retained is debt the next fsync settles, not poison")
				}
				return
			}
			if recordErr == nil {
				t.Fatal("expected an error from the faulted durable append")
			}
			msg := recordErr.Error()
			if !strings.HasPrefix(msg, tc.wantErrPrefix) {
				t.Fatalf("error = %q, want prefix %q", msg, tc.wantErrPrefix)
			}
			for _, want := range tc.wantErrContains {
				if !strings.Contains(msg, want) {
					t.Fatalf("error = %q, want substring %q", msg, want)
				}
			}
			for _, absent := range tc.wantErrAbsent {
				if strings.Contains(msg, absent) {
					t.Fatalf("error = %q, want no %q suffix", msg, absent)
				}
			}
			if tc.wantInjected && !errors.Is(recordErr, fault.ErrInjected) {
				t.Fatalf("error = %v, want wrapped fault.ErrInjected", recordErr)
			}
			if tc.wantRollbackFail && !errors.Is(recordErr, ErrRollbackFailed) {
				t.Fatalf("error = %v, want an indeterminate-append outcome callers can reconcile on", recordErr)
			}
			if tc.checkAccounting {
				if seq := tailNextSeq(w); seq != 1 {
					t.Fatalf("seq = %d after failed durable append, want 1", seq)
				}
				if w.tail.nextOrdinal != 0 {
					t.Fatalf("ordinal = %d after failed durable append, want 0", w.tail.nextOrdinal)
				}
			}
		})
	}
}

// --- 4. Close ------------------------------------------------------------------

// The flush Sync inside Close faults. With a long interval the Append (Write at
// index 0) leaves the writer dirty; Close's Sync at index 1 fails.
func TestClose_SyncFails(t *testing.T) {
	fs := fault.FS(afero.NewMemMapFs(), fault.FromBytes(faultPlan(created+1)))
	w, err := newWriterFS(fs, faultTranscriptPath, faultTestHeader(), true)
	if err != nil {
		t.Fatalf("newWriterFS: %v", err)
	}
	w.SyncInterval = time.Hour
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("pending")), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	err = w.Close()
	if err == nil {
		t.Fatal("expected error from faulted flush sync on Close")
	}
	if !strings.HasPrefix(err.Error(), "sync transcript on close") {
		t.Fatalf("error = %q, want prefix %q", err.Error(), "sync transcript on close")
	}
	if !errors.Is(err, fault.ErrInjected) {
		t.Fatalf("error = %v, want wrapped fault.ErrInjected", err)
	}
}

// faultFile does not intercept Close, and MemMapFs double-close returns nil, so a
// real OS file is used to exercise the file.Close() failure branch: pre-closing
// the handle makes the Close inside Writer.Close return "file already closed".
func TestClose_FileCloseFails(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")
	w, err := NewWriter(path, faultTestHeader())
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	// Durable append leaves dirty == false so Close goes straight to file.Close().
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("a")), RecordOptions{Door: DoorDurable}); err != nil {
		t.Fatalf("Record(DoorDurable): %v", err)
	}
	w.mu.Lock()
	if err := w.file.Close(); err != nil {
		w.mu.Unlock()
		t.Fatalf("pre-close: %v", err)
	}
	w.mu.Unlock()

	err = w.Close()
	if err == nil {
		t.Fatal("expected error from faulted file.Close on Close")
	}
	if !strings.HasPrefix(err.Error(), "close transcript file") {
		t.Fatalf("error = %q, want prefix %q", err.Error(), "close transcript file")
	}
}

// --- 5. openWriterFS -----------------------------------------------------------

// makeValidTranscript writes a two-entry transcript (seqs 0 and 1) to a fresh
// MemMapFs and returns the fs plus the persisted bytes.
func makeValidTranscript(t *testing.T) (afero.Fs, []byte) {
	t.Helper()
	base := afero.NewMemMapFs()
	w, err := newWriterFS(base, faultTranscriptPath, faultTestHeader(), true)
	if err != nil {
		t.Fatalf("newWriterFS: %v", err)
	}
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("a")), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("Record a: %v", err)
	}
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("b")), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("Record b: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	data, err := afero.ReadFile(base, faultTranscriptPath)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	return base, data
}

// memWithFile returns a fresh MemMapFs holding data at the transcript path.
func memWithFile(t *testing.T, data []byte) afero.Fs {
	t.Helper()
	mem := afero.NewMemMapFs()
	if err := afero.WriteFile(mem, faultTranscriptPath, data, 0o644); err != nil {
		t.Fatalf("seed file: %v", err)
	}
	return mem
}

// TestOpenWriterFS_ErrorArms drives every reopen failure path through one fault
// table: open, read, partial-tail truncate and seek-to-end each surface their
// own wrapped error and leak no writer.
func TestOpenWriterFS_ErrorArms(t *testing.T) {
	cases := []struct {
		name        string
		partialTail bool
		faultOp     int
		wantPrefix  string
	}{
		{"open file fails", false, 0, "open transcript for resume"},
		{"read fails", false, 1, "read transcript for resume"},
		{"partial tail truncate fails", true, 5, "truncate partial line"},
		{"seek to end fails", false, 3, "seek to end of transcript"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, data := makeValidTranscript(t)
			if tc.partialTail {
				data = append(append([]byte{}, data...), []byte("partial-junk-no-nl")...)
			}
			fs := fault.FS(memWithFile(t, data), fault.FromBytes(faultPlan(tc.faultOp)))
			w, err := openWriterFS(fs, faultTranscriptPath)
			if err == nil {
				t.Fatal("expected error from faulted open")
			}
			if w != nil {
				t.Fatalf("writer leaked on error path: %+v", w)
			}
			if !strings.HasPrefix(err.Error(), tc.wantPrefix) {
				t.Fatalf("error = %q, want prefix %q", err.Error(), tc.wantPrefix)
			}
			if !errors.Is(err, fault.ErrInjected) {
				t.Fatalf("error = %v, want wrapped fault.ErrInjected", err)
			}
		})
	}
}
