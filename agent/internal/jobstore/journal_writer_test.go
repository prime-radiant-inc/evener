package jobstore

import (
	"path/filepath"
	"testing"
)

func noteEvent(jobID string) Event {
	return Event{Kind: EventJobStarted, JobID: jobID, Type: JobShell}
}

func requireRisingNumbers(t *testing.T, path string, want ...string) {
	t.Helper()
	events, err := ReadEvents(path)
	if err != nil {
		t.Fatalf("read the journal: %v", err)
	}
	if len(events) != len(want) {
		t.Fatalf("journal holds %d records, want %d: %+v", len(events), len(want), events)
	}
	for i, event := range events {
		if event.Seq != int64(i+1) || event.JobID != want[i] {
			t.Fatalf("record %d is %s with number %d, want %s with %d", i, event.JobID, event.Seq, want[i], i+1)
		}
	}
}

func appendNote(t *testing.T, store *Store, jobID string) {
	t.Helper()
	if err := store.Append(noteEvent(jobID)); err != nil {
		t.Fatalf("append %s: %v", jobID, err)
	}
}

func TestWithStoreWritesThroughTheOpenStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	open, err := Open(path)
	if err != nil {
		t.Fatalf("open the journal: %v", err)
	}
	appendNote(t, open, "first")
	if err := WithStore(path, func(store *Store) error { return store.Append(noteEvent("second")) }); err != nil {
		t.Fatalf("append beside the open store: %v", err)
	}
	appendNote(t, open, "third")
	if err := open.Close(); err != nil {
		t.Fatalf("close the journal: %v", err)
	}
	// Nothing holds the journal now, and the caller still gets it.
	if err := WithStore(path, func(store *Store) error { return store.Append(noteEvent("fourth")) }); err != nil {
		t.Fatalf("append to the closed journal: %v", err)
	}
	requireRisingNumbers(t, path, "first", "second", "third", "fourth")
}

func TestAStoreOpensAfterTheJournalsUserIsDone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	opened := make(chan error, 1)
	err := WithStore(path, func(store *Store) error {
		appendNote(t, store, "first")
		go func() {
			next, err := Open(path)
			if err == nil {
				if err = next.Append(noteEvent("third")); err == nil {
					err = next.Close()
				}
			}
			opened <- err
		}()
		appendNote(t, store, "second")
		return nil
	})
	if err != nil {
		t.Fatalf("use the journal: %v", err)
	}
	if err := <-opened; err != nil {
		t.Fatalf("open the journal afterwards: %v", err)
	}
	requireRisingNumbers(t, path, "first", "second", "third")
}

// A store that lost track of the journal's bytes writes nothing more, and
// nobody has to wait for its owner to close it.
func TestWithStorePassesOverAStoreThatCannotWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	broken, err := Open(path)
	if err != nil {
		t.Fatalf("open the journal: %v", err)
	}
	t.Cleanup(func() { _ = broken.Close() })
	appendNote(t, broken, "first")
	broken.mu.Lock()
	broken.refused = new(refusedAppend)
	broken.mu.Unlock()
	if err := WithStore(path, func(store *Store) error { return store.Append(noteEvent("second")) }); err != nil {
		t.Fatalf("append beside the broken store: %v", err)
	}
	requireRisingNumbers(t, path, "first", "second")
}
