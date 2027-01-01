package transcript

import (
	"bytes"
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/fuzz/fault"
	"primeradiant.com/evener/llm"
)

// AppendBatch writes every turn in one write and one fsync, reports the seq the
// first turn took, and leaves the seqs contiguous.
func TestAppendBatchWritesEveryTurnAtContiguousSeqs(t *testing.T) {
	fs := afero.NewMemMapFs()
	w, err := NewWriterWithFS(fs, "/batch.jsonl", Header{SessionID: "sess-batch"})
	if err != nil {
		t.Fatalf("NewWriterWithFS: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })

	turns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("one")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("two")),
		schema.NewTurn(schema.TurnUserInput, llm.User("three")),
	}
	records, _, err := w.appendBatch(turns, PlaceVerbatim, DoorDurable)
	if err != nil {
		t.Fatalf("appendBatch: %v", err)
	}
	firstSeq := firstRecord(records).Seq
	if firstSeq != 0 {
		t.Fatalf("firstSeq = %d, want 0", firstSeq)
	}
	entries := readEntries(t, fs, "/batch.jsonl")
	if len(entries) != 3 {
		t.Fatalf("entries = %d, want 3", len(entries))
	}
	for i, e := range entries {
		if e.Seq != firstSeq+i {
			t.Fatalf("entry %d seq = %d, want %d: batch seqs must be contiguous", i, e.Seq, firstSeq+i)
		}
	}
	nextRecords, _, err := w.appendBatch([]schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.User("four"))}, PlaceVerbatim, DoorDurable)
	if err != nil {
		t.Fatalf("appendBatch (second): %v", err)
	}
	next := firstRecord(nextRecords).Seq
	if next != len(turns) {
		t.Fatalf("second batch firstSeq = %d, want %d: the first batch spent %d seqs", next, len(turns), len(turns))
	}
}

// A batch whose write fails and rolls back cleanly is all-or-nothing: nothing
// is in the file and no entry ordinal is spent. Its sequence numbers ARE
// spent: a reader in another process may have seen the lines before the
// rollback took them out, so no later record may reuse them. A retry lands
// the whole batch at the next ordinals and fresh sequence numbers.
// Batch ops, from created on: Seek 0, Write 1 (faulted).
func TestAppendBatchRollsBackWholeBatchOnWriteFailure(t *testing.T) {
	base := afero.NewMemMapFs()
	w, err := newWriterFS(fault.FS(base, fault.FromBytes(faultPlan(created+1))), faultTranscriptPath, faultTestHeader(), true)
	if err != nil {
		t.Fatalf("newWriterFS: %v", err)
	}
	turns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("alpha")),
		schema.NewTurn(schema.TurnUserInput, llm.User("bravo")),
	}
	if _, _, err := w.appendBatch(turns, PlaceVerbatim, DoorDurable); err == nil {
		t.Fatal("appendBatch reported success; the injected write failure never reached it")
	}
	if entries := readEntries(t, base, faultTranscriptPath); len(entries) != 0 {
		t.Fatalf("entries after a rolled-back batch = %d, want 0: all-or-nothing", len(entries))
	}
	records, _, err := w.appendBatch(turns, PlaceVerbatim, DoorDurable)
	if err != nil {
		t.Fatalf("retry after rollback: %v", err)
	}
	firstSeq := firstRecord(records).Seq
	if firstSeq != 2 {
		t.Fatalf("retry firstSeq = %d, want 2: the rolled-back batch consumed seq 0 and 1", firstSeq)
	}
	entries := readEntries(t, base, faultTranscriptPath)
	if len(entries) != 2 || entries[0].Seq != 2 || entries[1].Seq != 3 {
		t.Fatalf("entries after the retry = %+v, want two at seq 2 and 3", entries)
	}
	if next, err := w.Record(schema.NewTurn(schema.TurnUserInput, llm.User("charlie")), RecordOptions{Door: DoorDurable}); err != nil || next.Ordinal != 2 || next.Seq != 4 {
		t.Fatalf("next record = %+v, %v; want ordinal 2 (the rolled-back batch took none)", next, err)
	}
}

// AppendSynced records AND establishes durability. When the append's own sync
// fails and its rollback cannot take the whole line back out — a retained
// record — the entry is in the file but not durable; AppendSynced's barrier
// then fsyncs the whole file and, if that succeeds, the record is durable and
// AppendSynced returns nil. Durable ops, from created on: Seek 0, Write 1,
// Sync 2 (faulted), rollback Truncate 3 (faulted), Seek 4; barrier Sync 5
// succeeds.
func TestAppendSyncedReturnsNilWhenTheBarrierConfirmsARetainedRecord(t *testing.T) {
	plan := faultPlan(created+2, created+3) // sync and rollback Truncate fail: a retained record
	base := afero.NewMemMapFs()
	w, err := newWriterFS(fault.FS(base, fault.FromBytes(plan)), faultTranscriptPath, faultTestHeader(), true)
	if err != nil {
		t.Fatalf("newWriterFS: %v", err)
	}
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("recorded and then synced")), RecordOptions{Door: DoorSynced}); err != nil {
		t.Fatalf("Record(DoorSynced) error = %v, want nil: the barrier made the retained record durable", err)
	}
	if w.Poisoned() {
		t.Fatal("a retained-then-synced record poisoned the writer; retained is debt, not poison")
	}
	if warnings := w.DrainWarnings(); len(warnings) != 0 {
		t.Fatalf("AppendSynced left %d warnings; it reports through its return, not the warning channel", len(warnings))
	}
	if entries := readEntries(t, base, faultTranscriptPath); len(entries) != 1 {
		t.Fatalf("entries = %d, want the one durable record", len(entries))
	}
}

// AppendSynced reports durability through its return, not the shared warning
// queue, so it must not drop a diagnostic another append left there. A buffered
// append whose sync failed queues its retained warning (ops Write 0, Sync 1);
// a following clean AppendSynced must leave that warning for the session to
// drain.
func TestAppendSyncedDoesNotDropAnotherAppendsQueuedWarning(t *testing.T) {
	base := afero.NewMemMapFs()
	w, err := newWriterFS(fault.FS(base, fault.FromBytes(faultPlan(created+1))), faultTranscriptPath, faultTestHeader(), true)
	if err != nil {
		t.Fatalf("newWriterFS: %v", err)
	}
	// Buffered append: whole line lands, its fsync (op 1) fails → retained,
	// warning queued, writer usable.
	if _, err := w.Record(schema.NewTurn(schema.TurnUserInput, llm.User("buffered retained")), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("buffered Record error = %v, want nil", err)
	}
	// A following DoorSynced Record (clean, past the single faulted op) must not
	// touch the queued warning.
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("synced clean")), RecordOptions{Door: DoorSynced}); err != nil {
		t.Fatalf("Record(DoorSynced) error = %v, want nil", err)
	}
	warnings := w.DrainWarnings()
	if len(warnings) != 1 {
		t.Fatalf("queued warnings after AppendSynced = %d, want the buffered append's one, undropped", len(warnings))
	}
}

// AppendSynced raises its recovery barrier only for a retained append; a clean
// durable append is already synced and needs no second fsync. Durable append
// ops, from created on: Seek 0, Write 1, Sync 2. If AppendSynced fsynced again
// it would be op 3 — faulting op 3 must not reach it, so the call succeeds.
func TestAppendSyncedDoesNotDoubleFsyncACleanAppend(t *testing.T) {
	base := afero.NewMemMapFs()
	w, err := newWriterFS(fault.FS(base, fault.FromBytes(faultPlan(created+3))), faultTranscriptPath, faultTestHeader(), true)
	if err != nil {
		t.Fatalf("newWriterFS: %v", err)
	}
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("clean and synced")), RecordOptions{Door: DoorSynced}); err != nil {
		t.Fatalf("Record(DoorSynced) error = %v, want nil: a clean append needs no second barrier fsync", err)
	}
	if entries := readEntries(t, base, faultTranscriptPath); len(entries) != 1 {
		t.Fatalf("entries = %d, want the one durable record", len(entries))
	}
}

// AppendSynced must let a durability owner tell "recorded but not durable" from
// "not recorded", or the owner discards and re-appends and the record lands
// twice. When the append's fsync, its rollback, and the recovery barrier all
// fail, the whole line is retained in the file: AppendSynced returns
// *RetainedUnsyncedError (errors.Is ErrRetainedUnsynced) carrying the seq, and
// the writer holds exactly one line — an owner that adopts it and does not
// re-append keeps the file duplicate-free. Durable ops, from created on: Seek 0,
// Write 1, Sync 2 (fault), rollback Truncate 3 (fault); barrier Sync 5 (fault).
func TestAppendSyncedReportsRetainedUnsyncedForAdoptionWithoutDuplication(t *testing.T) {
	plan := faultPlan(created+2, created+3, created+5) // sync, rollback truncate, barrier fsync fail
	base := afero.NewMemMapFs()
	w, err := newWriterFS(fault.FS(base, fault.FromBytes(plan)), faultTranscriptPath, faultTestHeader(), true)
	if err != nil {
		t.Fatalf("newWriterFS: %v", err)
	}
	_, err = w.Record(schema.NewTurn(schema.TurnUserInput, llm.User("recorded, not durable")), RecordOptions{Door: DoorSynced})
	if !errors.Is(err, ErrRetainedUnsynced) {
		t.Fatalf("Record(DoorSynced) error = %v, want ErrRetainedUnsynced so the owner adopts rather than re-appends", err)
	}
	var retained *RetainedUnsyncedError
	if !errors.As(err, &retained) || retained.Seq != 0 {
		t.Fatalf("AppendSynced error = %v, want a RetainedUnsyncedError carrying seq 0", err)
	}
	if !errors.Is(err, fault.ErrInjected) {
		t.Fatalf("Record(DoorSynced) error = %v, want the injected barrier failure", err)
	}
	if w.Poisoned() {
		t.Fatal("an unsynced whole line poisoned the writer; only a partial line does")
	}
	// An owner that heeds this does not re-append; the file holds one line.
	if entries := readEntries(t, base, faultTranscriptPath); len(entries) != 1 {
		t.Fatalf("entries = %d, want the one retained record (an owner that re-appended here would duplicate it)", len(entries))
	}
	// The diagnostic is queued for the session to surface, not returned only.
	if len(w.DrainWarnings()) != 1 {
		t.Fatal("the retained record queued no warning for the session to surface")
	}
}

// RetainedUnsyncedError boundary: a retained record's durability debt is not
// permanent. AppendSynced adopts it (returns *RetainedUnsyncedError) when its
// own fsync, its rollback, and the recovery barrier all fail; a LATER,
// unfaulted EstablishDurability call (an owner's periodic barrier, or the
// next successful append's own fsync) settles the debt without touching the
// file again. Durable ops, from created on: Seek 0, Write 1, Sync 2 (fault),
// rollback Truncate 3 (fault), barrier Sync 5 (fault) -- matching
// TestAppendSyncedReportsRetainedUnsyncedForAdoptionWithoutDuplication. Every
// op past 5 is unfaulted.
func TestRetainedUnsyncedRecordIsSettledByALaterSuccessfulFsync(t *testing.T) {
	plan := faultPlan(created+2, created+3, created+5) // sync, rollback truncate, barrier fsync fail
	base := afero.NewMemMapFs()
	w, err := newWriterFS(fault.FS(base, fault.FromBytes(plan)), faultTranscriptPath, faultTestHeader(), true)
	if err != nil {
		t.Fatalf("newWriterFS: %v", err)
	}
	_, err = w.Record(schema.NewTurn(schema.TurnUserInput, llm.User("retained, settled later")), RecordOptions{Door: DoorSynced})
	if !errors.Is(err, ErrRetainedUnsynced) {
		t.Fatalf("Record(DoorSynced) error = %v, want ErrRetainedUnsynced", err)
	}
	if !w.dirty {
		t.Fatal("setup: a retained record must leave the writer dirty (durability owed)")
	}
	// A later barrier call, past every faulted op, succeeds and settles the debt.
	if err := w.EstablishDurability(); err != nil {
		t.Fatalf("later EstablishDurability = %v, want nil: the barrier eventually succeeds", err)
	}
	if w.dirty {
		t.Fatal("a successful later barrier left the writer dirty; the debt should be settled")
	}
	if entries := readEntries(t, base, faultTranscriptPath); len(entries) != 1 {
		t.Fatalf("entries = %d, want the one record, still not duplicated after settling", len(entries))
	}
}

// RetainedUnsyncedError boundary: a crash between adoption and the next fsync.
// The retained record is a whole line in the file (a returning reader finds
// it) even though the process that adopted it never gets to fsync again.
// Reopening the file (openWriterFS, the resume path a restart takes) must
// find the entry exactly once: resume's own recovery (the tail's framed scan
// and its own EstablishDurability-equivalent) neither drops it nor duplicates
// it, and the reopened writer's next Seq continues past it.
func TestRetainedUnsyncedRecordSurvivesACrashBeforeTheNextFsync(t *testing.T) {
	plan := faultPlan(created+2, created+3, created+5) // sync, rollback truncate, barrier fsync fail
	base := afero.NewMemMapFs()
	w, err := newWriterFS(fault.FS(base, fault.FromBytes(plan)), faultTranscriptPath, faultTestHeader(), true)
	if err != nil {
		t.Fatalf("newWriterFS: %v", err)
	}
	_, err = w.Record(schema.NewTurn(schema.TurnUserInput, llm.User("retained across a crash")), RecordOptions{Door: DoorSynced})
	if !errors.Is(err, ErrRetainedUnsynced) {
		t.Fatalf("Record(DoorSynced) error = %v, want ErrRetainedUnsynced", err)
	}
	// A crash: the process never closes w, and never fsyncs again. Reopen the
	// same underlying file directly (no Close on w), as a restart would.
	reopened, err := openWriterFS(base, faultTranscriptPath)
	if err != nil {
		t.Fatalf("openWriterFS after a crash: %v", err)
	}
	entries := readEntries(t, base, faultTranscriptPath)
	if len(entries) != 1 {
		t.Fatalf("entries after reopen = %d, want the retained entry exactly once", len(entries))
	}
	if got := entries[0].Turn.Kind; got != schema.TurnUserInput {
		t.Fatalf("recovered entry kind = %s, want %s", got, schema.TurnUserInput)
	}
	if _, err := reopened.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("after reopen")), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("Record after reopen: %v", err)
	}
	if entries := readEntries(t, base, faultTranscriptPath); len(entries) != 2 {
		t.Fatalf("entries after reopen and one more append = %d, want 2 (no duplicate of the retained one)", len(entries))
	}
}

// TestEstablishDurabilityNilAndClosed covers the nil- and closed-writer guards.
func TestEstablishDurabilityNilAndClosed(t *testing.T) {
	t.Run("nil writer", func(t *testing.T) {
		var w *Writer
		if err := w.EstablishDurability(); err == nil {
			t.Error("EstablishDurability on nil writer should return error")
		}
	})
	t.Run("closed writer", func(t *testing.T) {
		fs := afero.NewMemMapFs()
		w, err := newWriterFS(fs, faultTranscriptPath, faultTestHeader(), true)
		if err != nil {
			t.Fatalf("newWriterFS: %v", err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := w.EstablishDurability(); err == nil {
			t.Error("EstablishDurability on closed writer should return error")
		}
	})
}

// backgroundSyncFS hands out files that log when they are synced and can
// refuse a sync, a write halfway, or a truncate.
type backgroundSyncFS struct {
	afero.Fs
	files []*backgroundSyncFile
}

func (fs *backgroundSyncFS) wrap(file afero.File, err error) (afero.File, error) {
	if err != nil {
		return nil, err
	}
	fs.files = append(fs.files, &backgroundSyncFile{File: file})
	return fs.files[len(fs.files)-1], nil
}

func (fs *backgroundSyncFS) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	return fs.wrap(fs.Fs.OpenFile(name, flag, perm))
}

type backgroundSyncFile struct {
	afero.File
	mu                          sync.Mutex // the background sync runs beside the test
	syncs                       []time.Time
	syncErr, writeErr, truncErr error
}

func (f *backgroundSyncFile) change(apply func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	apply()
}

func (f *backgroundSyncFile) syncTimes() []time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.syncs)
}

func (f *backgroundSyncFile) Sync() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.syncs = append(f.syncs, time.Now())
	if f.syncErr != nil {
		return f.syncErr
	}
	return f.File.Sync()
}

func (f *backgroundSyncFile) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.writeErr != nil {
		n, _ := f.File.Write(p[:len(p)/2])
		return n, f.writeErr
	}
	return f.File.Write(p)
}

func (f *backgroundSyncFile) Truncate(size int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.truncErr != nil {
		return f.truncErr
	}
	return f.File.Truncate(size)
}

var errBackgroundDisk = errors.New("the disk refuses")

// quietWriter is a writer with an interval of one second whose file has synced
// nothing but its header, and the time its interval began.
func quietWriter(t *testing.T) (*Writer, *backgroundSyncFile, time.Time) {
	t.Helper()
	fs := &backgroundSyncFS{Fs: afero.NewMemMapFs()}
	w, err := newWriterFS(fs, faultTranscriptPath, faultTestHeader(), true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	w.SyncInterval = time.Second
	fs.files[0].change(func() { fs.files[0].syncs = nil })
	return w, fs.files[0], time.Now()
}

func recordThrough(t *testing.T, w *Writer, door Door) {
	t.Helper()
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("said")), RecordOptions{Door: door}); err != nil {
		t.Fatal(err)
	}
}

func pass(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

func assertNoSyncPending(t *testing.T, w *Writer) {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.syncTimer != nil {
		t.Fatal("a writer that owes no sync has one pending")
	}
}

// What the interval left unsynced is synced when it ends, once for however many
// records, though nothing more is written.
func TestQuietWriterSyncsAtTheEndOfTheInterval(t *testing.T) {
	for name, door := range map[string]Door{"buffered": DoorBuffered, "deferred": DoorDeferred} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, file, began := quietWriter(t)
				assertNoSyncPending(t, w)
				pass(300 * time.Millisecond)
				recordThrough(t, w, door)
				pass(300 * time.Millisecond)
				recordThrough(t, w, door)
				if len(file.syncTimes()) != 0 {
					t.Fatalf("synced inside the interval at %v", file.syncTimes())
				}
				pass(10 * time.Minute)
				if len(file.syncTimes()) != 1 || file.syncTimes()[0].Sub(began) != time.Second {
					t.Fatalf("syncs = %v, want one, a second after %v", file.syncTimes(), began)
				}
				assertNoSyncPending(t, w)
			})
		})
	}
}

// Whatever settles the debt first takes the pending sync with it.
func TestSettledWriterHasNoPendingSync(t *testing.T) {
	for _, tt := range []struct {
		name   string
		settle func(t *testing.T, w *Writer)
	}{
		{"synced record", func(t *testing.T, w *Writer) { recordThrough(t, w, DoorSynced) }},
		{"durability barrier", func(t *testing.T, w *Writer) {
			if err := w.EstablishDurability(); err != nil {
				t.Fatal(err)
			}
		}},
		{"Close", func(t *testing.T, w *Writer) {
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, file, _ := quietWriter(t)
				recordThrough(t, w, DoorDeferred)
				tt.settle(t, w)
				assertNoSyncPending(t, w)
				pass(time.Minute)
				if len(file.syncTimes()) != 1 {
					t.Fatalf("syncs = %v, want the settling one", file.syncTimes())
				}
			})
		})
	}
}

// A timer that fired while Close held the writer has ended when Close returns,
// and touches the closed file no more.
func TestCloseWaitsForAFiredSync(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, file, _ := quietWriter(t)
		recordThrough(t, w, DoorDeferred)
		w.mu.Lock()
		time.Sleep(time.Second) // the timer fires and waits for the writer
		w.mu.Unlock()
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		if len(file.syncTimes()) != 1 {
			t.Fatalf("syncs when Close returned = %v, want one", file.syncTimes())
		}
		pass(time.Minute)
		if len(file.syncTimes()) != 1 {
			t.Fatalf("the closed file was synced: %v", file.syncTimes())
		}
	})
}

// A disk that refuses the background sync is asked again at a growing distance,
// reported once, and the debt settles by itself when it heals.
func TestRefusedBackgroundSyncKeepsTheDebt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, file, _ := quietWriter(t)
		file.change(func() { file.syncErr = errBackgroundDisk })
		recordThrough(t, w, DoorDeferred)
		pass(10 * time.Minute)
		if n := len(file.syncTimes()); n < 3 || n > 30 {
			t.Fatalf("%d attempts in ten minutes, want a paced retry", n)
		}
		for i := 2; i < len(file.syncTimes()); i++ {
			if file.syncTimes()[i].Sub(file.syncTimes()[i-1]) < file.syncTimes()[i-1].Sub(file.syncTimes()[i-2]) {
				t.Fatalf("attempts got closer: %v", file.syncTimes())
			}
		}
		if warnings := w.DrainWarnings(); len(warnings) != 1 || !errors.Is(warnings[0], errBackgroundDisk) {
			t.Fatalf("warnings = %v, want the refusal once", warnings)
		}

		file.change(func() { file.syncErr = nil })
		pass(time.Minute)
		attempts := len(file.syncTimes())
		assertNoSyncPending(t, w)
		if warnings := w.DrainWarnings(); len(warnings) != 0 {
			t.Fatalf("warnings after recovery = %v", warnings)
		}
		pass(10 * time.Minute)
		if len(file.syncTimes()) != attempts {
			t.Fatal("a settled writer synced again")
		}
	})
}

// A write that failed and was taken back out owes nothing, and one that left
// half a line does not cost the whole records before it their sync.
func TestFailedWriteLeavesOnlyTheEarlierDebt(t *testing.T) {
	for _, tt := range []struct {
		name     string
		earlier  bool
		truncErr error
	}{
		{name: "rolled back, nothing owed"},
		{name: "rolled back, record owed", earlier: true},
		{name: "poisoned, record owed", earlier: true, truncErr: errBackgroundDisk},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, file, began := quietWriter(t)
				if tt.earlier {
					recordThrough(t, w, DoorDeferred)
				}
				file.change(func() { file.writeErr, file.truncErr = errBackgroundDisk, tt.truncErr })
				if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("lost")), RecordOptions{Door: DoorDeferred}); err == nil {
					t.Fatal("the failed write was recorded")
				}
				if w.Poisoned() != (tt.truncErr != nil) {
					t.Fatalf("poisoned = %t", w.Poisoned())
				}
				file.change(func() { file.syncs = nil }) // the rollback's own
				if !tt.earlier {
					assertNoSyncPending(t, w)
				}
				pass(time.Minute)
				if tt.earlier != (len(file.syncTimes()) == 1) || tt.earlier && file.syncTimes()[0].Sub(began) != time.Second {
					t.Fatalf("syncs = %v", file.syncTimes())
				}
			})
		})
	}
}

// A writer that syncs every record itself has no background sync, not even for
// a record whose own sync failed: its next record tries again.
func TestWriterWithoutAnIntervalHasNoBackgroundSync(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, file, _ := quietWriter(t)
		w.SyncInterval = 0
		file.change(func() { file.syncErr = errBackgroundDisk })
		recordThrough(t, w, DoorBuffered)
		assertNoSyncPending(t, w)
		pass(time.Minute)
		if len(file.syncTimes()) != 1 {
			t.Fatalf("syncs = %v, want the record's own", file.syncTimes())
		}
	})
}

// Writers that share a file each settle their own debt: closing one neither
// takes the other's pending sync nor leaves its own behind.
func TestSharedFileWritersKeepTheirOwnPendingSync(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shared.jsonl")
	synctest.Test(t, func(t *testing.T) {
		fs := &backgroundSyncFS{Fs: afero.NewOsFs()}
		first, err := newWriterFS(fs, path, faultTestHeader(), true)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = first.Close() })
		second, err := OpenWriter(path)
		if err != nil {
			t.Fatal(err)
		}
		if first.tail != second.tail {
			t.Fatal("the writers do not share the file's tail")
		}
		first.SyncInterval, second.SyncInterval = time.Second, time.Second
		file := fs.files[0]
		file.change(func() { file.syncs = nil })
		recordThrough(t, first, DoorDeferred)
		recordThrough(t, second, DoorDeferred)
		if err := second.Close(); err != nil {
			t.Fatal(err)
		}
		assertNoSyncPending(t, second)
		pass(time.Minute)
		if len(file.syncTimes()) != 1 {
			t.Fatalf("syncs = %v, want the first writer's own", file.syncTimes())
		}
	})
}

// syncCountingFS counts the fsyncs its transcript file makes, so a door's own
// sync is observable without a timing budget: a writer held to a long
// SyncInterval syncs only when a door forces it.
type syncCountingFS struct {
	afero.Fs
	file *syncCountingFile
}

func (fs *syncCountingFS) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	file, err := fs.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	fs.file = &syncCountingFile{File: file}
	return fs.file, nil
}

type syncCountingFile struct {
	afero.File
	syncs int
}

func (f *syncCountingFile) Sync() error {
	f.syncs++
	return f.File.Sync()
}

// A deferred append records the whole line, readable through the normal read
// path, without an fsync of its own: with the SyncInterval gate an hour away,
// the only sync a deferred append makes is none. Close settles the debt.
func TestDeferredDoorRecordsWithoutForcingASync(t *testing.T) {
	fs := &syncCountingFS{Fs: afero.NewMemMapFs()}
	w, err := newWriterFS(fs, faultTranscriptPath, faultTestHeader(), true)
	if err != nil {
		t.Fatalf("newWriterFS: %v", err)
	}
	w.SyncInterval = time.Hour
	before := fs.file.syncs

	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("deferred")), RecordOptions{Door: DoorDeferred}); err != nil {
		t.Fatalf("deferred record: %v", err)
	}
	if got := fs.file.syncs - before; got != 0 {
		t.Fatalf("deferred append made %d syncs, want none: the interval gate covers it", got)
	}
	w.mu.Lock()
	dirty := w.dirty
	w.mu.Unlock()
	if !dirty {
		t.Fatal("deferred append left the writer clean; Close flushes only what it is told is dirty")
	}
	entries := readEntries(t, fs, faultTranscriptPath)
	if len(entries) != 1 || entries[0].Turn.Message.Text() != "deferred" {
		t.Fatalf("unsynced transcript has %d entries, want one readable deferred entry", len(entries))
	}

	before = fs.file.syncs
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := fs.file.syncs - before; got != 1 {
		t.Fatalf("Close made %d syncs, want the one that settles the deferred debt", got)
	}
}

// The deferred door keeps the durable door's recorded-or-error contract: a
// write it cannot record is rolled back, so a power crash can only ever cost a
// suffix and never a half-line. A whole line that landed and then failed is
// taken back out, which is what separates this door from the buffered one.
func TestDeferredDoorRollsBackAFailedWrite(t *testing.T) {
	fs := &partialWriteFS{Fs: afero.NewMemMapFs()}
	w, err := newWriterFS(fs, faultTranscriptPath, faultTestHeader(), true)
	if err != nil {
		t.Fatalf("newWriterFS: %v", err)
	}
	w.SyncInterval = time.Hour
	// The whole line reaches the file and then the write reports failure; the
	// rollback truncate is left working, so the door can take the line back out.
	fs.file.transferBeforeFailure = math.MaxInt32
	fs.file.writeFailure = errors.New("injected transcript write failure")

	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("never recorded")), RecordOptions{Door: DoorDeferred}); err == nil {
		t.Fatal("deferred append reported success over a failed write")
	}
	w.mu.Lock()
	poisoned := w.poisoned
	w.mu.Unlock()
	if poisoned {
		t.Fatal("a clean rollback poisoned the writer")
	}
	entries := readEntries(t, fs, faultTranscriptPath)
	if len(entries) != 0 {
		t.Fatalf("rolled-back deferred write left %d entries: the failed line must be gone", len(entries))
	}
}

// Every truncation of a transcript a deferred door wrote yields a valid prefix:
// whole records only, never half a line, so a reader recovers at any point a
// power crash could have cut the file. The cut runs over every byte offset
// after the header, where a torn tail can begin.
func TestDeferredDoorTruncatedAtAnyPointYieldsAValidPrefix(t *testing.T) {
	fs := afero.NewMemMapFs()
	w, err := newWriterFS(fs, faultTranscriptPath, faultTestHeader(), true)
	if err != nil {
		t.Fatalf("newWriterFS: %v", err)
	}
	w.SyncInterval = time.Hour
	const written = 4
	for i := range written {
		turn := schema.NewTurn(schema.TurnAssistant, llm.Assistant("deferred line"))
		if _, err := w.Record(turn, RecordOptions{Door: DoorDeferred}); err != nil {
			t.Fatalf("deferred record %d: %v", i, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	full, err := afero.ReadFile(fs, faultTranscriptPath)
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}
	headerEnd := bytes.IndexByte(full, '\n') + 1
	if headerEnd <= 0 {
		t.Fatal("transcript has no header line")
	}
	for cut := headerEnd; cut <= len(full); cut++ {
		var entries []Entry
		result, scanErr := Scan(context.Background(), bytes.NewReader(full[:cut]), DefaultMaxLineBytes, func(_ []byte, entry Entry) error {
			entries = append(entries, entry)
			return nil
		})
		if scanErr != nil {
			t.Fatalf("truncated at %d/%d bytes: %v", cut, len(full), scanErr)
		}
		for i, entry := range entries {
			if entry.Seq != i || entry.Turn.Kind != schema.TurnAssistant {
				t.Fatalf("truncated at %d/%d bytes: entry %d = (seq %d, %s), want the prefix in order", cut, len(full), i, entry.Seq, entry.Turn.Kind)
			}
		}
		if wantTorn := cut < len(full) && full[cut-1] != '\n'; result.TornTail != wantTorn {
			t.Fatalf("truncated at %d/%d bytes: TornTail = %t, want %t", cut, len(full), result.TornTail, wantTorn)
		}
	}
}

// Phase 3 hands each recorded entry to its thread's projection queue from this
// hook, so projection sees entries in ordinal order whichever goroutine
// appended them. Two writers on one file append concurrently; the hook must
// see every ordinal exactly once, in order, with the recorded length already
// covering each line.
func TestRecordedHookSeesEveryOrdinalInOrderUnderConcurrentAppends(t *testing.T) {
	path := newSharedFileTranscript(t) // one entry already recorded
	a := openSharedFileWriter(t, path)
	defer a.Close() //nolint:errcheck // fixture
	b := openSharedFileWriter(t, path)
	defer b.Close() //nolint:errcheck // fixture
	var seen []uint64
	var ends []int64
	var lengthsAtCall []int64
	a.OnRecorded(func(r Record) {
		// Called under the append lock: no other append interleaves, so the
		// unsynchronised appends here are race-free by construction.
		seen = append(seen, r.Ordinal)
		ends = append(ends, r.Offset+r.Length)
		lengthsAtCall = append(lengthsAtCall, a.tail.recordedLength)
	})
	const perWriter = 200
	var wg sync.WaitGroup
	for _, w := range []*Writer{a, b} {
		wg.Go(func() {
			for i := range perWriter {
				door := DoorBuffered
				if i%3 == 0 {
					door = DoorDurable
				}
				if _, err := w.Record(steeringTurn(strconv.Itoa(i)), RecordOptions{Door: door, Place: PlaceAsync}); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	if len(seen) != 2*perWriter {
		t.Fatalf("hook saw %d records, want %d", len(seen), 2*perWriter)
	}
	for i, ordinal := range seen {
		if ordinal != uint64(i+1) {
			t.Fatalf("hook call %d saw ordinal %d, want %d", i, ordinal, i+1)
		}
		if lengthsAtCall[i] != ends[i] {
			t.Fatalf("hook call %d: recorded length %d does not yet cover the line ending at %d", i, lengthsAtCall[i], ends[i])
		}
	}
	if got := a.RecordedLength(); got != ends[len(ends)-1] {
		t.Fatalf("recorded length %d, last hooked end %d", got, ends[len(ends)-1])
	}
}

// The hook belongs to the file, not the writer that installed it: a cold
// writer's append reaches it too.
func TestRecordedHookSeesAnotherWritersAppend(t *testing.T) {
	path := newSharedFileTranscript(t)
	session := openSharedFileWriter(t, path)
	defer session.Close() //nolint:errcheck // fixture
	var seen []string
	session.OnRecorded(func(r Record) { seen = append(seen, r.Turn.Message.Text()) })
	cold := openSharedFileWriter(t, path)
	if _, err := cold.Record(steeringTurn("cold"), RecordOptions{Door: DoorSynced, Place: PlaceDelivery}); err != nil {
		t.Fatal(err)
	}
	if err := cold.Close(); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 1 || seen[0] != "cold" {
		t.Fatalf("hook saw %q", seen)
	}
	session.OnRecorded(nil)
	if _, err := session.Record(steeringTurn("unhooked"), RecordOptions{Place: PlaceSession}); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 1 {
		t.Fatalf("a removed hook still ran: %q", seen)
	}
}

// A rolled-back append is never announced: the hook sees only the record that
// takes its ordinal afterwards.
func TestRecordedHookNeverSeesARolledBackAppend(t *testing.T) {
	base := afero.NewMemMapFs()
	w, err := newWriterFS(fault.FS(base, fault.FromBytes(faultPlan(created+1))), faultTranscriptPath, faultTestHeader(), true)
	if err != nil {
		t.Fatal(err)
	}
	var hooked []Record
	w.OnRecorded(func(r Record) { hooked = append(hooked, r) })
	if rec, err := w.Record(schema.NewTurn(schema.TurnUserInput, llm.User("rolled back")), RecordOptions{Door: DoorDurable}); err == nil || rec.Recorded {
		t.Fatalf("faulted append = %+v, %v", rec, err)
	}
	kept, err := w.Record(schema.NewTurn(schema.TurnUserInput, llm.User("kept")), RecordOptions{Door: DoorDurable})
	if err != nil || kept.Ordinal != 0 || kept.Seq != 1 {
		t.Fatalf("kept = %+v, %v; want ordinal 0 and seq 1", kept, err)
	}
	if len(hooked) != 1 || hooked[0].Ordinal != 0 || hooked[0].Turn.Message.Text() != "kept" {
		t.Fatalf("hook saw %+v", hooked)
	}
}

// AtRecordedBoundary runs its func under the file's append lock, with the
// recorded length every writer on the file shares: no append can record
// between what the func sees and what it does.
func TestAtRecordedBoundaryRunsUnderTheAppendLock(t *testing.T) {
	path := newSharedFileTranscript(t)
	w := openSharedFileWriter(t, path)
	defer w.Close() //nolint:errcheck // fixture
	rec, err := w.Record(steeringTurn("one"), RecordOptions{Place: PlaceAsync})
	if err != nil || !rec.Recorded {
		t.Fatalf("record = %+v, %v", rec, err)
	}
	var seen int64
	var next uint64
	held := false
	found, err := AtRecordedBoundary(path, func(recordedLength int64, nextOrdinal uint64) {
		seen, next = recordedLength, nextOrdinal
		if w.tail.mu.TryLock() {
			w.tail.mu.Unlock()
		} else {
			held = true
		}
	})
	if err != nil || !found {
		t.Fatalf("AtRecordedBoundary = %v, %v; want the open writer's tail", found, err)
	}
	if seen != rec.Offset+rec.Length || seen != w.RecordedLength() {
		t.Fatalf("recorded length at the boundary = %d, want %d", seen, rec.Offset+rec.Length)
	}
	if next != rec.Ordinal+1 {
		t.Fatalf("next ordinal at the boundary = %d, want %d", next, rec.Ordinal+1)
	}
	if !held {
		t.Fatal("the func ran without the append lock held")
	}
}

// A file no writer in this process has open has no in-process boundary:
// nothing in this process can append to it.
func TestAtRecordedBoundaryWithNoOpenWriter(t *testing.T) {
	path := newSharedFileTranscript(t)
	called := false
	found, err := AtRecordedBoundary(path, func(int64, uint64) { called = true })
	if err != nil || found || called {
		t.Fatalf("AtRecordedBoundary on a closed file = %v, %v (called %v); want not found", found, err, called)
	}
	if _, err := AtRecordedBoundary(filepath.Join(t.TempDir(), "missing.jsonl"), func(int64, uint64) {}); err == nil {
		t.Fatal("a missing transcript reported no error")
	}
}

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
