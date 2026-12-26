package transcript

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/spf13/afero"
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
	entries := decodeMemEntries(t, fs, "/batch.jsonl")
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
	if entries := faultTestEntries(t, base); len(entries) != 0 {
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
	entries := faultTestEntries(t, base)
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
	plan := faultPlan(created + 2)
	plan[created+3] = 0x00 // rollback Truncate also fails, so the line stays: a retained record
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
	if entries := faultTestEntries(t, base); len(entries) != 1 {
		t.Fatalf("entries = %d, want the one durable record", len(entries))
	}
}

// AppendSynced returns an error when durability cannot be established, even
// though the line is a record in the file. The writer is NOT poisoned — a whole
// line is debt, not a partial-line poison — so the owner's own error path
// handles it. Durable ops, from created on: Sync 2 (faulted), rollback
// Truncate 3 (faulted); barrier Sync 5 (faulted).
func TestAppendSyncedReturnsErrorWhenDurabilityCannotBeEstablished(t *testing.T) {
	plan := faultPlan(created + 2)
	plan[created+3] = 0x00 // rollback Truncate fails: the line stays, unsynced
	plan[created+5] = 0x00 // barrier Sync fails: durability never established
	base := afero.NewMemMapFs()
	w, err := newWriterFS(fault.FS(base, fault.FromBytes(plan)), faultTranscriptPath, faultTestHeader(), true)
	if err != nil {
		t.Fatalf("newWriterFS: %v", err)
	}
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("recorded but never synced")), RecordOptions{Door: DoorSynced}); err == nil {
		t.Fatal("Record(DoorSynced) reported success; durability was never established")
	} else if !errors.Is(err, fault.ErrInjected) {
		t.Fatalf("Record(DoorSynced) error = %v, want the injected barrier failure", err)
	}
	if w.Poisoned() {
		t.Fatal("an unsynced whole line poisoned the writer; only a partial line does")
	}
	// The record is in the file (a returning reader finds it); durability is
	// what was missing, and the next successful fsync would settle it.
	if entries := faultTestEntries(t, base); len(entries) != 1 {
		t.Fatalf("entries = %d, want the one retained record", len(entries))
	}
}

func decodeMemEntries(t *testing.T, fs afero.Fs, path string) []Entry {
	t.Helper()
	data, err := afero.ReadFile(fs, path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var entries []Entry
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		if entry, err := DecodeEntry(line); err == nil {
			entries = append(entries, entry)
		}
	}
	return entries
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
	if entries := faultTestEntries(t, base); len(entries) != 1 {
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
	plan := faultPlan(created + 2)
	plan[created+3] = 0x00 // rollback truncate fails: the whole line stays
	plan[created+5] = 0x00 // recovery barrier fsync fails: durability unestablished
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
	if entries := faultTestEntries(t, base); len(entries) != 1 {
		t.Fatalf("entries = %d, want the one retained record (an owner that re-appended here would duplicate it)", len(entries))
	}
	// The diagnostic is queued for the session to surface, not returned only.
	if len(w.DrainWarnings()) != 1 {
		t.Fatal("the retained record queued no warning for the session to surface")
	}
}

// AppendSynced fails closed on a closed writer: a durability owner writing
// during shutdown (closeAttachedTranscript closes the writer without clearing
// the session's reference) must not read a dropped write as durable. The nil
// no-op is only for a writer that never existed (a stateless session).
func TestAppendSyncedFailsClosedOnAClosedWriter(t *testing.T) {
	w, err := NewWriterWithFS(afero.NewMemMapFs(), "/closed.jsonl", Header{SessionID: "sess-closed"})
	if err != nil {
		t.Fatalf("NewWriterWithFS: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := w.Record(schema.NewTurn(schema.TurnUserInput, llm.User("during shutdown")), RecordOptions{Door: DoorSynced}); !errors.Is(err, ErrWriterClosed) {
		t.Fatalf("Record(DoorSynced) on a closed writer = %v, want ErrWriterClosed (a synced owner must not read a dropped write as durable)", err)
	}
	// A writer that never existed stays a nil no-op, so a stateless session's
	// owners do not error.
	var nilWriter *Writer
	if _, err := nilWriter.Record(schema.NewTurn(schema.TurnUserInput, llm.User("no writer")), RecordOptions{Door: DoorSynced}); err != nil {
		t.Fatalf("Record(DoorSynced) on a nil writer = %v, want nil no-op", err)
	}
}

// The closed check must be made under appendBatch's lock, or a Close that lands
// between a caller's own unlocked check and the append leaves AppendSynced in
// the retained==nil branch, returning nil — durable — for a write that recorded
// nothing. This asserts the locked path directly: with failClosed the closed
// writer is ErrWriterClosed; without it, the silent nil no-op the ordinary
// doors depend on.
func TestAppendBatchFailClosedDistinguishesClosedFromRecorded(t *testing.T) {
	w, err := NewWriterWithFS(afero.NewMemMapFs(), "/closed-batch.jsonl", Header{SessionID: "sess-closed-batch"})
	if err != nil {
		t.Fatalf("NewWriterWithFS: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	turn := schema.NewTurn(schema.TurnUserInput, llm.User("after close"))

	// Ordinary door (failClosed=false): a closed writer is a silent nil no-op.
	if _, retained, err := w.appendBatch([]schema.Turn{turn}, PlaceVerbatim, DoorDurable); err != nil || retained != nil {
		t.Fatalf("ordinary appendBatch on a closed writer = (retained %v, err %v), want the silent nil no-op", retained, err)
	}
	// Synced owner (failClosed=true): a closed writer fails closed, so
	// AppendSynced never reads a dropped write as durable.
	if _, retained, err := w.appendBatch([]schema.Turn{turn}, PlaceVerbatim, DoorSynced); !errors.Is(err, ErrWriterClosed) || retained != nil {
		t.Fatalf("synced appendBatch on a closed writer = (retained %v, err %v), want ErrWriterClosed", retained, err)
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
	plan := faultPlan(created + 2)
	plan[created+3] = 0x00 // rollback truncate fails: the whole line stays
	plan[created+5] = 0x00 // recovery barrier fsync fails: durability unestablished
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
	if entries := faultTestEntries(t, base); len(entries) != 1 {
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
	plan := faultPlan(created + 2)
	plan[created+3] = 0x00 // rollback truncate fails: the whole line stays
	plan[created+5] = 0x00 // recovery barrier fsync fails: durability unestablished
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
	entries := faultTestEntries(t, base)
	if len(entries) != 1 {
		t.Fatalf("entries after reopen = %d, want the retained entry exactly once", len(entries))
	}
	if got := entries[0].Turn.Kind; got != schema.TurnUserInput {
		t.Fatalf("recovered entry kind = %s, want %s", got, schema.TurnUserInput)
	}
	if _, err := reopened.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("after reopen")), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("Record after reopen: %v", err)
	}
	if entries := faultTestEntries(t, base); len(entries) != 2 {
		t.Fatalf("entries after reopen and one more append = %d, want 2 (no duplicate of the retained one)", len(entries))
	}
}

// TestEstablishDurability_NilWriter covers the nil/nil-file guard in
// EstablishDurability.
func TestEstablishDurability_NilWriter(t *testing.T) {
	var w *Writer
	if err := w.EstablishDurability(); err == nil {
		t.Error("EstablishDurability on nil writer should return error")
	}
}

// TestEstablishDurability_ClosedWriter covers the closed-writer guard in
// EstablishDurability.
func TestEstablishDurability_ClosedWriter(t *testing.T) {
	fs := afero.NewMemMapFs()
	w, err := newWriterFS(fs, "/session/transcript.jsonl", Header{
		SessionID: "test",
		CreatedAt: time.Unix(0, 0).UTC(),
		ProfileID: "openai",
		Model:     "gpt-5.5",
	}, true)
	if err != nil {
		t.Fatalf("newWriterFS: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := w.EstablishDurability(); err == nil {
		t.Error("EstablishDurability on closed writer should return error")
	}
}
