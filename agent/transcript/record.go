package transcript

import (
	"errors"
	"fmt"
	"slices"

	"primeradiant.com/evener/agent/schema"
)

// Door is how an append reaches durability.
type Door int

const (
	// DoorBuffered fsyncs at most once per SyncInterval, at its end when nothing
	// more is written, without rolling back failed writes.
	DoorBuffered Door = iota
	// DoorDurable fsyncs unconditionally and rolls the line back on failure; a
	// whole line that landed and could not be removed is recorded (returns nil)
	// with the failure queued for DrainWarnings.
	DoorDurable
	// DoorSynced requires the line to be recorded AND durable: returns nil on
	// durability, *RetainedUnsyncedError (errors.Is ErrRetainedUnsynced) when
	// recorded without durability, ErrWriterClosed on a closed writer, or
	// another error when nothing was recorded.
	DoorSynced
	// DoorDeferred is the per-round door: a line it cannot record is rolled
	// back and reported exactly as the durable door's is, and its fsync is
	// left to the SyncInterval gate, so a busy session pays at most one sync
	// per interval rather than one per append. A power crash can drop what
	// the interval still covers; a process crash drops nothing handed to the
	// OS. The next sync — the end of the interval, a later append past it, a
	// turn completion, Close, or retirement — settles the debt.
	DoorDeferred
)

// RecordOptions chooses an append's door and the turn its entry joins.
type RecordOptions struct {
	Door  Door
	Place Placement
}

// Record is the outcome of one append: recorded, with the entry's ordinal and
// sequence number, or not recorded. Only a recorded line has an ordinal.
type Record struct {
	// Recorded reports that the whole line is in the file. The other fields
	// are meaningful only when it is set.
	Recorded bool
	// Ordinal is the entry ordinal: the 0-based index of the entry line among
	// the file's entry lines (the header excluded). FailureCounter's older
	// fromEntryOrdinal counts from 1: it is Ordinal+1.
	Ordinal uint64
	// Seq is the entry's sequence number.
	Seq int
	// Offset and Length locate the line in the file, its newline included.
	Offset int64
	Length int64
	// Turn is the turn as written, with whatever identity the placement
	// stamped on it.
	Turn schema.Turn
}

// Record appends one turn through opts.Door with placement opts.Place and
// reports whether it was recorded. Safe for concurrent use. A placement with
// nothing to place (a completion with no running execution) records nothing and
// returns no error through every door, as a nil writer does; check Recorded.
//
// The nil no-op exists so a session with no state directory can write without
// every call site nil-checking. A caller that can write before its writer
// exists must gate writes until the writer is opened; Evener's agent package
// routes writes through Session.writeTranscript/writeTranscriptDurable until
// Session.attachTranscript settles.
//
// Whole-line contract: a whole line that reached the file is a record — every
// returning reader finds it — even if the fsync that would make it durable
// failed. DoorBuffered, DoorDeferred, and DoorDurable therefore return nil for
// a retained record (tracked as dirty debt until the next successful fsync,
// with the sync failure queued once for DrainWarnings) and return an error
// only when nothing was recorded or a partial line could not be rolled back
// (which poisons the writer permanently with ErrWriterPoisoned). Through those
// doors, a closed writer is a silent nil no-op.
//
// DoorSynced has three outcomes for durability owners:
//   - nil: the record is durable (its own fsync or the recovery barrier
//     succeeded), or the receiver is nil.
//   - *RetainedUnsyncedError (errors.Is ErrRetainedUnsynced): the whole record
//     is in the file, but neither its fsync nor the barrier could make it
//     durable. Record reports Recorded=true alongside the error; the caller
//     must adopt the record rather than re-append, and the next successful
//     fsync settles the debt.
//   - any other error: nothing was recorded (including ErrWriterClosed on a
//     closed writer), so the caller may retry.
//
// DoorSynced raises the recovery barrier only when the append's own fsync
// failed; a clean durable append is not fsynced twice.
func (w *Writer) Record(turn schema.Turn, opts RecordOptions) (Record, error) {
	if opts.Door == DoorSynced {
		return w.recordSynced(turn, opts.Place)
	}
	records, _, err := w.appendBatch([]schema.Turn{turn}, opts.Place, opts.Door)
	return firstRecord(records), err
}

// Placed is a turn and the placement its entry takes.
type Placed struct {
	Turn  schema.Turn
	Place Placement
}

// RecordCommit appends turns, a whole compaction commit, as one write and one
// fsync through the durable door: every entry is recorded or none is. What a
// crash leaves of an unfinished one is no record either; see SettledLength.
func (w *Writer) RecordCommit(turns []Placed) ([]Record, error) {
	records, _, err := w.appendPlaced(slices.Clone(turns), DoorDurable)
	return records, err
}

func firstRecord(records []Record) Record {
	if len(records) == 0 {
		return Record{}
	}
	return records[0]
}

// recordSynced is the synced door: see Record for its three outcomes.
func (w *Writer) recordSynced(turn schema.Turn, place Placement) (Record, error) {
	records, retained, err := w.appendBatch([]schema.Turn{turn}, place, DoorSynced)
	if err != nil {
		return Record{}, err // not recorded (includes ErrWriterClosed)
	}
	rec := firstRecord(records)
	if retained == nil {
		return rec, nil // recorded and its own fsync succeeded: durable, or no writer
	}
	// Recorded but unsynced: the record is in the file, so a barrier that
	// fsyncs the whole file settles it.
	barrierErr := w.EstablishDurability()
	if barrierErr == nil {
		return rec, nil
	}
	// The record is durable neither by its own fsync nor the barrier. It is
	// still a record: queue its diagnostic for the session to surface, and tell
	// the owner to adopt it rather than re-append.
	w.mu.Lock()
	w.queueWarningLocked(errors.Join(retained, fmt.Errorf("establish durability: %w", barrierErr)))
	w.mu.Unlock()
	return rec, &RetainedUnsyncedError{Seq: rec.Seq, Cause: retained}
}

// RecordedLength is the length of the file's recorded prefix: the header and
// every recorded entry line. It never includes a rolled-back line. Nil-safe.
func (w *Writer) RecordedLength() int64 {
	if w == nil || w.tail == nil {
		return 0
	}
	w.tail.mu.Lock()
	defer w.tail.mu.Unlock()
	return w.tail.recordedLength
}

// OnRecorded installs fn as the file's recorded-entry hook, replacing any
// earlier one; nil removes it. The hook belongs to the file, so it sees every
// writer's appends in this process, not only this writer's.
//
// fn is called once for each recorded entry, in ordinal order, while the
// append lock is held and after the recorded length covers the entry. That
// is what lets a consumer (phase 3's per-thread projection queue) see entries
// in file order whichever goroutine appended them. The append lock is a leaf:
// fn must not append, and must not take any lock an appender may hold. It
// never sees an entry a rollback took back out. Nil-safe.
func (w *Writer) OnRecorded(fn func(Record)) {
	if w == nil || w.tail == nil {
		return
	}
	w.tail.mu.Lock()
	defer w.tail.mu.Unlock()
	w.tail.onRecorded = fn
}
