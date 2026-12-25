package jobstore

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// A power cut can leave a journal longer than the bytes that reached the disk,
// and the rest reads as zero bytes. The records before them stay, a torn record
// before them goes, and the next append is readable.
func TestStoreCutsZeroBytesAtTheEnd(t *testing.T) {
	record := func(jobID string) Event {
		return Event{Kind: EventJobStarted, JobID: jobID, Type: JobShell}
	}
	for _, tc := range []struct {
		name string
		tail func(whole []byte) []byte
		jobs int
	}{
		{"after the last record", func(whole []byte) []byte { return whole }, 2},
		{"after a record without its newline", func(whole []byte) []byte { return whole[:len(whole)-1] }, 2},
		{"after a torn record", func(whole []byte) []byte { return whole[:len(whole)-9] }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "jobs.jsonl")
			store, err := OpenNoSync(path)
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"job-1", "job-2"} {
				if err := store.Append(record(id)); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			whole, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, append(bytes.Clone(tc.tail(whole)), make([]byte, 5000)...), 0o600); err != nil {
				t.Fatal(err)
			}

			if _, diagnostics, err := ReadEventsWhere(path, func(*Event) bool { return true }); err != nil || !diagnostics.TornTail {
				t.Errorf("read before the repair: torn = %v, error = %v; want a torn tail", diagnostics.TornTail, err)
			}
			store, err = OpenNoSync(path)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			defer func() { _ = store.Close() }()
			if err := store.Append(record("job-3")); err != nil {
				t.Fatalf("append: %v", err)
			}
			events, err := ReadEvents(path)
			if err != nil {
				t.Fatalf("read after the append: %v", err)
			}
			if len(events) != tc.jobs+1 || events[tc.jobs].JobID != "job-3" {
				t.Fatalf("events = %+v, want the %d records and the new one", events, tc.jobs)
			}
		})
	}
}

// Zero bytes in front of a record are damage no append leaves, so nothing is
// cut.
func TestStoreKeepsZeroBytesBeforeARecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	damaged := append(make([]byte, 100), `{"seq":1,"kind":"job_started","job_id":"job-1"}`+"\n"...)
	if err := os.WriteFile(path, damaged, 0o600); err != nil {
		t.Fatal(err)
	}
	if store, err := OpenNoSync(path); err == nil {
		_ = store.Close()
		t.Fatal("a journal damaged before a record opened")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, damaged) {
		t.Fatal("the damaged journal changed")
	}
}
