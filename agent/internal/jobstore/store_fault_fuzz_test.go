package jobstore

import (
	"testing"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/fuzz/fault"
)

// FuzzStoreFaultTolerance drives Store.Append/AppendBatch/reopen while a
// fuzzer-driven fault.Schedule injects filesystem errors (failed writes, reads,
// stats, renames) into the store's afero seam. MemMapFs never fails on its own,
// so the schedule is what exercises the error paths:
//
//  1. no injected I/O error makes the store panic; and
//  2. transient faults leave the log RECOVERABLE — after the program, reopening
//     the persisted bytes on the same, now fault-free, filesystem must load the
//     append-order fold cleanly. A failed append that left the tail torn beyond
//     the store's own trailing-line recovery, or a rollback that corrupted
//     state, would trip this.
//
// This drives the rollbackAppendLocked and trailing-recovery branches under
// adversarial failure timing. It is the first consumer of fuzz/fault: the
// whole fault rig is the single fault.FS wrap below.
//
// SAFETY: pure in-memory (MemMapFs) under a fault wrapper; no disk, network, or
// subprocess.
func FuzzStoreFaultTolerance(f *testing.F) {
	// Four passes clear the initial openFs (which consumes 4 fs ops), then the
	// fails land on the Append writes — deterministically driving the
	// write-error rollback path (rollbackAppendLocked), the whole point.
	f.Add([]byte{0x01, 0x01, 0x01, 0x01, 0x00, 0x00}, []byte{opAppend, 0, 0, 0, opAppend, 1, 1, 1})
	f.Add([]byte{0x00, 0x00}, []byte{opAppend, 0, opAppend, 1, opAppend, 2})
	f.Add([]byte{0x04, 0x01}, []byte{opBatch, 3, 0, opReopen, opAppend, 1})
	f.Add([]byte{0x08}, []byte{opAppend, 0, opReopen, opAppend, 1, opReopen})
	f.Add([]byte{}, []byte{opAppend, 0})

	f.Fuzz(func(t *testing.T, faultPlan, program []byte) {
		// Bound the input so the fuzzer spends its budget on failure-timing
		// interleavings, not on pathologically long op programs (each opReopen
		// re-reads and folds the whole log, so a huge program is O(ops x log)).
		if len(program) > 512 || len(faultPlan) > 128 {
			return
		}
		base := afero.NewMemMapFs()
		fs := fault.FS(base, fault.FromBytes(faultPlan))
		const path = "/jobs.jsonl"

		s, err := openFs(fs, path)
		if err != nil {
			return // the initial open faulted; nothing persisted to check
		}

		r := &progReader{b: program}
		ec := 0
		for ops := 0; ops < 128 && r.more(); ops++ {
			switch r.next() % 3 {
			case 0:
				_ = s.Append(drawEvent(r, &ec)) // may fault; must not panic
			case 1:
				n := int(r.next()%3) + 1
				batch := make([]Event, n)
				for i := range batch {
					batch[i] = drawEvent(r, &ec)
				}
				_ = s.AppendBatch(batch) // may fault; must not panic
			case 2:
				_ = s.Close()
				if s2, oerr := openFs(fs, path); oerr == nil {
					s = s2
				} else if s2, oerr := openFs(base, path); oerr == nil {
					s = s2 // reopen faulted; fall back to the clean fs to keep driving
				} else {
					return
				}
			}
		}
		_ = s.Close()

		// Recoverability oracle: the persisted bytes, reopened on the fault-free
		// base fs, must load cleanly. A transient write fault that left the log
		// unrecoverable — or a rollback that corrupted committed state — trips here.
		clean, err := openFs(base, path)
		if err != nil {
			t.Fatalf("log unrecoverable after transient faults: reopen: %v", err)
		}
		defer clean.Close() //nolint:errcheck
		if _, err := loadOrderedForTest(clean); err != nil {
			t.Fatalf("log unrecoverable after transient faults: loadOrderedForTest: %v", err)
		}
	})
}

// op codes for the fault-tolerance program.
const (
	opAppend byte = iota
	opBatch
	opReopen
)

// progReader reads the fuzz program one byte at a time, yielding 0 past the end.
type progReader struct {
	b   []byte
	pos int
}

func (r *progReader) more() bool { return r.pos < len(r.b) }

func (r *progReader) next() byte {
	if r.pos >= len(r.b) {
		return 0
	}
	v := r.b[r.pos]
	r.pos++
	return v
}

var (
	fuzzJobIDs   = []string{"job_1", "job_2", "job_3"}
	fuzzSessions = []string{"s1", "s2"}
	fuzzStatuses = []Status{StatusCompleted, StatusFailed, StatusCancelled, StatusStopped}
	fuzzEpoch    = time.Unix(1_700_000_000, 0).UTC()
)

// drawEvent builds one legal Event from the program bytes with a deterministic
// timestamp.
func drawEvent(r *progReader, ec *int) Event {
	*ec++
	e := Event{
		TS:    fuzzEpoch.Add(time.Duration(*ec) * time.Second),
		JobID: fuzzJobIDs[int(r.next())%len(fuzzJobIDs)],
	}
	sess := fuzzSessions[int(r.next())%len(fuzzSessions)]
	switch r.next() % 10 {
	case 0:
		e.Kind = EventJobStarted
		e.Type = JobShell
		e.Command = "cmd"
		e.OwnerSessionID = sess
		e.VisibleToSession = sess
	case 1:
		e.Kind = EventJobNotificationConsumed
		e.TerminalGen = "tg1"
	case 2:
		e.Kind = EventJobStarted
		e.Type = JobShell
		e.Command = "cmd-alt"
		e.OwnerSessionID = sess
		e.VisibleToSession = sess
	case 3:
		e.Kind = EventJobFinished
		e.Status = fuzzStatuses[int(r.next())%len(fuzzStatuses)]
		e.TerminalGen = "tg1"
	case 4:
		e.Kind = EventJobNotificationPending
		e.TerminalGen = "tg1"
	case 5:
		e.Kind = EventJobNotificationDelivered
		e.TerminalGen = "tg1"
	case 6:
		e.Kind = EventWatchRegistered
		e.WatchID = "watch_" + sess
		e.Watch = &WatchEvent{Generation: "wg1", OwnerSessionID: sess, VisibleSessionID: sess, Target: "job_target", ConfigHash: "h1"}
	case 7:
		e.Kind = EventWatchCleared
		e.WatchID = "watch_" + sess
		e.Watch = &WatchEvent{Generation: "wg1", EndReason: "done"}
	case 8:
		e.Kind = EventWatchSendPending
		e.WatchSend = &WatchSendState{
			Key:        WatchSendKey{VisibleSessionID: sess, WatchID: "watch_" + sess, WatchTarget: "job_t", ResolvedWatchedIdentity: "job_t", ResolvedSendTo: sess, WatchGeneration: "wg1"},
			DeliveryID: "wd1",
			UpdateSeq:  uint64(*ec),
			Frame:      "m",
		}
	}
	return e
}
