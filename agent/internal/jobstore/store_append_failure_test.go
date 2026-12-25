package jobstore

import (
	"encoding/json"
	"errors"
	"io"
	"math"
	"testing"

	"github.com/spf13/afero"
	"primeradiant.com/evener/fuzz/fault"
)

// A failed append leaves the journal and the store's sequence exactly as they
// were, so the next append succeeds from where the store left off.

func requireJournalUnchanged(t *testing.T, s *Store, want string) {
	t.Helper()
	got, err := afero.ReadFile(s.fs, s.path)
	if err != nil {
		t.Fatalf("read journal: %v", err)
	}
	if string(got) != want {
		t.Fatalf("journal = %q, want %q", got, want)
	}
	if s.seq != 0 {
		t.Fatalf("seq after a failed append = %d, want 0", s.seq)
	}
}

// AppendBatch's whole-batch rollback on a marshal failure is pinned by
// TestStoreAppendBatchRollsBackWholeBatchOnMarshalFailure.
func TestStoreAppendRejectsEventThatCannotBeMarshaled(t *testing.T) {
	s := openMemStore(t)
	err := s.Append(Event{Kind: EventJobStarted, JobID: "job_A", StructuredResult: math.Inf(1)})
	if _, ok := errors.AsType[*json.UnsupportedValueError](err); !ok {
		t.Fatalf("Append = %v, want the marshal error", err)
	}
	requireJournalUnchanged(t, s, "")
	if err := s.Append(Event{Kind: EventJobStarted, JobID: "job_B"}); err != nil {
		t.Fatalf("append after the failure: %v", err)
	}
	events, err := s.LoadEvents()
	if err != nil || len(events) != 1 || events[0].Seq != 1 {
		t.Fatalf("events = %+v, %v; want only the second event at seq 1", events, err)
	}
}

// A device that accepts part of a line and then nothing more must fail the
// append, never report the event as written.
func TestStoreRejectsWritesThatComeUpShort(t *testing.T) {
	for _, tc := range []struct {
		name   string
		append func(*Store) error
	}{
		{"Append", func(s *Store) error { return s.Append(Event{Kind: EventJobStarted, JobID: "job_A"}) }},
		{"AppendBatch", func(s *Store) error {
			return s.AppendBatch([]Event{{Kind: EventJobStarted, JobID: "job_A"}, {Kind: EventJobStarted, JobID: "job_B"}})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := openFs(badWriteFs{Fs: afero.NewMemMapFs(), shortWrite: true}, "/jobs.jsonl")
			if err != nil {
				t.Fatalf("openFs: %v", err)
			}
			t.Cleanup(func() { _ = s.Close() })
			if err := tc.append(s); !errors.Is(err, io.ErrShortWrite) {
				t.Fatalf("append = %v, want io.ErrShortWrite", err)
			}
			requireJournalUnchanged(t, s, "")
		})
	}
}

// When the rollback fails at both of its steps, the error carries the original
// failure, and the next append takes the rollback up again before it adds to the
// journal.
func TestStoreRollbackThatFailsTwiceIsTakenUpAgain(t *testing.T) {
	s := faultStore(t, planFaultAt(2, 3, 4)) // the write, then the rollback's truncate and seek
	err := s.Append(Event{Kind: EventJobStarted, JobID: "job_A"})
	if !errors.Is(err, fault.ErrInjected) {
		t.Fatalf("append = %v, want the injected error", err)
	}
	if err := s.Append(Event{Kind: EventJobStarted, JobID: "job_B"}); err != nil {
		t.Fatalf("append once the faults have passed: %v", err)
	}
	events, err := s.LoadEvents()
	if err != nil || len(events) != 1 || events[0].JobID != "job_B" || events[0].Seq != 1 {
		t.Fatalf("events = %+v, %v; want only the second event at seq 1", events, err)
	}
}

// However the storage fails while a later event is appended, the events
// committed before it are still the journal's first records on the next open,
// and an append that reported success is in the journal.
func TestStoreAppendFaultNeverLosesCommittedEvent(t *testing.T) {
	const path = "/fault-jobs.jsonl"
	sawInjectedAppendError := false
	for k := range 48 {
		base := afero.NewMemMapFs()
		seed, err := openFs(base, path)
		if err != nil {
			t.Fatalf("open seed store: %v", err)
		}
		seed.disableSync = true
		if err := seed.Append(Event{Kind: EventJobStarted, JobID: "job_committed"}); err != nil {
			t.Fatalf("append committed event: %v", err)
		}
		if err := seed.Close(); err != nil {
			t.Fatalf("close seed store: %v", err)
		}

		appendSucceeded := false
		faulted, err := openFs(fault.FS(base, fault.FromBytes(failAtPlan(k))), path)
		if err == nil {
			appendErr := faulted.Append(Event{Kind: EventJobStarted, JobID: "job_candidate"})
			appendSucceeded = appendErr == nil
			sawInjectedAppendError = sawInjectedAppendError || errors.Is(appendErr, fault.ErrInjected)
			_ = faulted.Close()
		}

		clean, err := openFs(base, path)
		if err != nil {
			t.Fatalf("fault at op %d: reopen on a healthy filesystem: %v", k, err)
		}
		events, err := clean.LoadEvents()
		_ = clean.Close()
		if err != nil {
			t.Fatalf("fault at op %d: load after reopen: %v", k, err)
		}
		if len(events) == 0 || events[0].JobID != "job_committed" {
			t.Fatalf("fault at op %d lost the committed event: %+v", k, events)
		}
		if appendSucceeded && (len(events) != 2 || events[1].JobID != "job_candidate") {
			t.Fatalf("fault at op %d: append reported success but the journal holds %+v", k, events)
		}
	}
	if !sawInjectedAppendError {
		t.Fatal("no fault landed on the append, so the sweep exercised nothing")
	}
}
