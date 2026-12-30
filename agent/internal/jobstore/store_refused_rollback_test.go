package jobstore

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/afero"
)

var errDiskRefuses = errors.New("the test disk refuses")

// refusingDisk is a disk that may refuse a journal's syncs, truncates, or the
// second half of a write.
type refusingDisk struct {
	sync, truncate, tear bool
	// asked counts the syncs and truncates the disk was asked for.
	asked int
}

func (d *refusingDisk) heal() { d.sync, d.truncate, d.tear = false, false, false }

type refusingFile struct {
	afero.File
	disk *refusingDisk
}

func (f refusingFile) Write(p []byte) (int, error) {
	if !f.disk.tear {
		return f.File.Write(p)
	}
	n, err := f.File.Write(p[:len(p)/2])
	return n, errors.Join(err, errDiskRefuses)
}

func (f refusingFile) Truncate(size int64) error {
	f.disk.asked++
	if f.disk.truncate {
		return errDiskRefuses
	}
	return f.File.Truncate(size)
}

func (f refusingFile) Sync() error {
	f.disk.asked++
	if f.disk.sync {
		return errDiskRefuses
	}
	return f.File.Sync()
}

func openOnDisk(t *testing.T, open func(string) (*Store, error), path string) (*Store, *refusingDisk) {
	t.Helper()
	store, err := open(path)
	if err != nil {
		t.Fatalf("open the journal: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	disk := &refusingDisk{}
	store.f = refusingFile{File: store.f, disk: disk}
	return store, disk
}

func requireRefused(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, errDiskRefuses) {
		t.Fatalf("%s = %v, want the disk's refusal", what, err)
	}
}

func journalLength(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat the journal: %v", err)
	}
	return info.Size()
}

// A store goes on by itself once a disk that refused an append and its rollback
// is well again. Until then it adds nothing, vouches for nothing, and still
// answers from the records it acknowledged.
func TestStoreGoesOnAfterADiskThatRefusedARollback(t *testing.T) {
	appendOne := func(s *Store) error { return s.Append(noteEvent("refused")) }
	appendTwo := func(s *Store) error {
		return s.AppendBatch([]Event{noteEvent("refused"), noteEvent("refused too")})
	}
	for _, tc := range []struct {
		name  string
		open  func(string) (*Store, error)
		fault refusingDisk
		add   func(*Store) error
	}{
		{"unsynced record", Open, refusingDisk{sync: true}, appendOne},
		{"unsynced batch", Open, refusingDisk{sync: true}, appendTwo},
		{"unsynced record that stays", Open, refusingDisk{sync: true, truncate: true}, appendOne},
		{"unsynced batch that stays", Open, refusingDisk{sync: true, truncate: true}, appendTwo},
		{"torn record that stays", Open, refusingDisk{tear: true, truncate: true}, appendOne},
		{"torn record that stays without syncs", OpenNoSync, refusingDisk{tear: true, truncate: true}, appendOne},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "jobs.jsonl")
			store, disk := openOnDisk(t, tc.open, path)
			appendNote(t, store, "first")
			durable := journalLength(t, path)

			*disk = tc.fault
			requireRefused(t, "append on a failing disk", tc.add(store))

			asked := disk.asked
			if records, err := store.Load(); err != nil || len(records) != 1 || records["first"] == nil {
				t.Fatalf("records on a failing disk = %+v, %v, want the first alone", records, err)
			}
			if record, err := store.LoadJob("refused"); err != nil || record != nil {
				t.Fatalf("refused record on a failing disk = %+v, %v, want none", record, err)
			}
			if held, err := store.HasJobEvent(EventJobStarted, "refused", ""); err != nil || held {
				t.Fatalf("journal claims the refused event = %t, %v", held, err)
			}
			if events, err := store.LoadEvents(); err != nil || len(events) != 1 || events[0].JobID != "first" {
				t.Fatalf("events on a failing disk = %+v, %v, want the first alone", events, err)
			}
			boundary, err := store.CommittedJournal(context.Background())
			if err != nil || boundary.Size != durable {
				t.Fatalf("committed journal on a failing disk = %+v, %v, want %d bytes", boundary, err, durable)
			}
			if again, err := store.CommittedJournal(context.Background()); err != nil || again != boundary {
				t.Fatalf("committed journal moved between two reads: %+v, then %+v, %v", boundary, again, err)
			}
			if disk.asked != asked {
				t.Fatalf("reads asked a failing disk for %d changes", disk.asked-asked)
			}

			requireRefused(t, "second append on a failing disk", store.Append(noteEvent("refused")))
			requireRefused(t, "empty batch on a failing disk", store.AppendBatch(nil))
			requireRefused(t, "retirement on a failing disk", store.CheckRetirementReady())

			disk.heal()
			appendNote(t, store, "second")
			if err := store.CheckRetirementReady(); err != nil {
				t.Fatalf("retirement on the healed disk: %v", err)
			}
			requireRisingNumbers(t, path, "first", "second")
			healed, err := store.CommittedJournal(context.Background())
			if err != nil || healed.Size != journalLength(t, path) {
				t.Fatalf("committed journal on the healed disk = %+v, %v, want the whole file", healed, err)
			}
			if records, err := store.Load(); err != nil || len(records) != 2 || records["second"] == nil {
				t.Fatalf("records on the healed disk = %+v, %v, want the first and the second", records, err)
			}
		})
	}
}

// Whoever opens the journal after a store closed takes what it finds for
// records, so Close takes a refused append back. It closes either way.
func TestStoreCloseTakesBackARefusedAppend(t *testing.T) {
	for _, tc := range []struct {
		name string
		heal bool
		want []string
	}{
		{"healed disk", true, []string{"first"}},
		{"failing disk", false, []string{"first", "refused"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "jobs.jsonl")
			store, disk := openOnDisk(t, Open, path)
			appendNote(t, store, "first")
			disk.sync, disk.truncate = true, true
			requireRefused(t, "append on a failing disk", store.Append(noteEvent("refused")))
			if tc.heal {
				disk.heal()
			}
			if err := store.Close(); err != nil {
				t.Fatalf("close: %v", err)
			}
			if err := store.Append(noteEvent("late")); !errors.Is(err, ErrStoreClosed) {
				t.Fatalf("append after close = %v, want ErrStoreClosed", err)
			}
			requireRisingNumbers(t, path, tc.want...)
		})
	}
}

// Everyone who writes a journal in this process goes through the store that
// knows which of its bytes were refused.
func TestWithStoreWaitsForTheDiskOfTheOpenStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	store, disk := openOnDisk(t, Open, path)
	appendNote(t, store, "first")
	disk.sync, disk.truncate = true, true
	requireRefused(t, "append on a failing disk", store.Append(noteEvent("refused")))

	add := func(store *Store) error { return store.Append(noteEvent("second")) }
	requireRefused(t, "append beside a store on a failing disk", WithStore(path, add))
	disk.heal()
	if err := WithStore(path, add); err != nil {
		t.Fatalf("append beside a store on a healed disk: %v", err)
	}
	appendNote(t, store, "third")
	requireRisingNumbers(t, path, "first", "second", "third")
}

// A second store opened on the journal reads no refused append the first can
// still take back, and from then on the first cuts nothing the second may hold.
func TestAStoreCutsNothingAnotherStoreHolds(t *testing.T) {
	t.Run("opened on a healed disk", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "jobs.jsonl")
		store, disk := openOnDisk(t, Open, path)
		appendNote(t, store, "first")
		disk.sync, disk.truncate = true, true
		requireRefused(t, "append on a failing disk", store.Append(noteEvent("refused")))
		disk.heal()
		next := openStore(t, path)
		t.Cleanup(func() { _ = next.Close() })
		appendNote(t, next, "second")
		requireRisingNumbers(t, path, "first", "second")
	})
	for _, tc := range []struct {
		name string
		add  []string
	}{
		{"opened on a failing disk", nil},
		{"opened on a failing disk and written", []string{"second"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "jobs.jsonl")
			store, disk := openOnDisk(t, Open, path)
			appendNote(t, store, "first")
			disk.sync, disk.truncate = true, true
			requireRefused(t, "append on a failing disk", store.Append(noteEvent("refused")))
			next := openStore(t, path)
			t.Cleanup(func() { _ = next.Close() })
			for _, jobID := range tc.add {
				appendNote(t, next, jobID)
			}
			disk.heal()
			if err := store.Append(noteEvent("late")); err == nil {
				t.Fatal("a store that lost its journal to another one appended to it")
			}
			if err := store.Close(); err != nil {
				t.Fatalf("close the first store: %v", err)
			}
			requireRisingNumbers(t, path, append([]string{"first", "refused"}, tc.add...)...)
		})
	}
}

// Bytes in place of the refused ones belong to a writer this process does not
// know, and a journal cut below its durable end is not padded back to it.
func TestStoreTakesBackOnlyItsOwnBytes(t *testing.T) {
	refuse := func(t *testing.T) (string, *Store, *refusingDisk, []byte) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "jobs.jsonl")
		store, disk := openOnDisk(t, Open, path)
		appendNote(t, store, "first")
		durable, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		disk.sync, disk.truncate = true, true
		requireRefused(t, "append on a failing disk", store.Append(noteEvent("refused")))
		return path, store, disk, durable
	}
	t.Run("replaced", func(t *testing.T) {
		path, store, disk, durable := refuse(t)
		foreign := append(bytes.Clone(durable), mustEventLine(t, noteEvent("x"), 2)...)
		if err := os.WriteFile(path, foreign, 0o644); err != nil {
			t.Fatal(err)
		}
		disk.heal()
		if err := store.Append(noteEvent("late")); err == nil {
			t.Fatal("appended after another writer's record")
		}
		requireRisingNumbers(t, path, "first", "x")
	})
	t.Run("cut", func(t *testing.T) {
		path, store, disk, _ := refuse(t)
		if err := os.Truncate(path, 0); err != nil {
			t.Fatal(err)
		}
		disk.heal()
		appendNote(t, store, "second")
		if events, err := ReadEvents(path); err != nil || len(events) != 1 || events[0].JobID != "second" {
			t.Fatalf("journal after the cut = %+v, %v, want the second record alone", events, err)
		}
	})
}
