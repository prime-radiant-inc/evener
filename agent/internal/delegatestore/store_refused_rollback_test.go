package delegatestore

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

var errDiskRefuses = errors.New("the test disk refuses")

// refusingDisk is a disk that may refuse a log's syncs, truncates, or the
// second half of a write.
type refusingDisk struct{ sync, truncate, tear bool }

func (d *refusingDisk) heal() { *d = refusingDisk{} }

func openOnDisk(t *testing.T, path string) (*Store, *refusingDisk) {
	t.Helper()
	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	disk := &refusingDisk{}
	ops := defaultFileOps()
	store.ops = fileOps{
		write: func(file *os.File, data []byte) (int, error) {
			if !disk.tear {
				return ops.write(file, data)
			}
			n, err := ops.write(file, data[:len(data)/2])
			return n, errors.Join(err, errDiskRefuses)
		},
		sync: func(file *os.File) error {
			if disk.sync {
				return errDiskRefuses
			}
			return ops.sync(file)
		},
		truncate: func(file *os.File, size int64) error {
			if disk.truncate {
				return errDiskRefuses
			}
			return ops.truncate(file, size)
		},
	}
	return store, disk
}

func requireRefused(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, errDiskRefuses) {
		t.Fatalf("%s = %v, want the disk's refusal", what, err)
	}
}

func appendCreated(t *testing.T, store *Store, state State, delegateID string) State {
	t.Helper()
	_, next, err := store.Append(state, createdEvent(delegateID, ""))
	if err != nil {
		t.Fatalf("append %s: %v", delegateID, err)
	}
	return next
}

// requireLog opens the log afresh and fails unless it folds to exactly the
// wanted delegates.
func requireLog(t *testing.T, path string, want ...string) {
	t.Helper()
	raw := mustReadFile(t, path)
	events, err := decodeLog(raw, false)
	if err != nil {
		t.Fatalf("decode the log: %v", err)
	}
	state, err := Fold(events)
	if err != nil {
		t.Fatalf("fold the log: %v", err)
	}
	if len(state) != len(want) {
		t.Fatalf("log holds %d delegates, want %v", len(state), want)
	}
	for _, delegateID := range want {
		if state[delegateID] == nil {
			t.Fatalf("log lost delegate %s", delegateID)
		}
	}
}

// A store goes on by itself once a disk that refused a batch and its rollback
// is well again, and until then neither adds to the log nor vouches for it.
func TestStoreGoesOnAfterADiskThatRefusedARollback(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fault refusingDisk
	}{
		{"unsynced batch", refusingDisk{sync: true}},
		{"unsynced batch that stays", refusingDisk{sync: true, truncate: true}},
		{"torn batch that stays", refusingDisk{tear: true, truncate: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "delegates.jsonl")
			store, disk := openOnDisk(t, path)
			state := appendCreated(t, store, make(State), "dlg_first")

			*disk = tc.fault
			_, _, err := store.Append(state, createdEvent("dlg_refused", ""))
			requireRefused(t, "append on a failing disk", err)
			_, _, err = store.Append(state, createdEvent("dlg_refused", ""))
			requireRefused(t, "second append on a failing disk", err)
			_, _, err = store.AppendBatch(state, nil)
			requireRefused(t, "empty batch on a failing disk", err)
			_, err = store.Load()
			requireRefused(t, "load on a failing disk", err)
			requireRefused(t, "retirement on a failing disk", store.CheckRetirementReady())

			disk.heal()
			if err := store.CheckRetirementReady(); err != nil {
				t.Fatalf("retirement on the healed disk: %v", err)
			}
			requireLog(t, path, "dlg_first")
			appendCreated(t, store, state, "dlg_second")
			requireLog(t, path, "dlg_first", "dlg_second")
		})
	}
}

// Whoever opens the log after a store closed takes what it finds for records,
// so Close takes a refused batch back. It closes either way.
func TestStoreCloseTakesBackARefusedBatch(t *testing.T) {
	for _, tc := range []struct {
		name string
		heal bool
		want []string
	}{
		{"healed disk", true, []string{"dlg_first"}},
		{"failing disk", false, []string{"dlg_first", "dlg_refused"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "delegates.jsonl")
			store, disk := openOnDisk(t, path)
			state := appendCreated(t, store, make(State), "dlg_first")
			disk.sync, disk.truncate = true, true
			_, _, err := store.Append(state, createdEvent("dlg_refused", ""))
			requireRefused(t, "append on a failing disk", err)
			if tc.heal {
				disk.heal()
			}
			if err := store.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if _, _, err := store.Append(state, createdEvent("dlg_late", "")); !errors.Is(err, ErrStoreClosed) {
				t.Fatalf("append after close = %v, want ErrStoreClosed", err)
			}
			requireLog(t, path, tc.want...)
		})
	}
}

// Bytes in place of the refused ones belong to another writer, and a log cut
// below its durable end is not padded back to it.
func TestStoreTakesBackOnlyItsOwnBytes(t *testing.T) {
	refuse := func(t *testing.T) (string, *Store, *refusingDisk, State) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "delegates.jsonl")
		store, disk := openOnDisk(t, path)
		state := appendCreated(t, store, make(State), "dlg_first")
		disk.sync, disk.truncate = true, true
		_, _, err := store.Append(state, createdEvent("dlg_refused", ""))
		requireRefused(t, "append on a failing disk", err)
		return path, store, disk, state
	}
	t.Run("another store added to the log", func(t *testing.T) {
		path, store, disk, state := refuse(t)
		next, err := Open(path)
		if err != nil {
			t.Fatalf("open a second store: %v", err)
		}
		t.Cleanup(func() { _ = next.Close() })
		events, err := next.Load()
		if err != nil {
			t.Fatalf("load the second store: %v", err)
		}
		held, err := Fold(events)
		if err != nil {
			t.Fatalf("fold the second store: %v", err)
		}
		appendCreated(t, next, held, "dlg_second")
		disk.heal()
		if _, _, err := store.Append(state, createdEvent("dlg_late", "")); err == nil {
			t.Fatal("appended after another store's records")
		}
		if err := store.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		requireLog(t, path, "dlg_first", "dlg_refused", "dlg_second")
	})
	t.Run("cut", func(t *testing.T) {
		path, store, disk, _ := refuse(t)
		header := mustReadFile(t, path)
		header = header[:bytes.IndexByte(header, '\n')+1]
		if err := os.WriteFile(path, header, 0o600); err != nil {
			t.Fatal(err)
		}
		disk.heal()
		if err := store.CheckRetirementReady(); err != nil {
			t.Fatalf("retirement of a cut log: %v", err)
		}
		if got := mustReadFile(t, path); !bytes.Equal(got, header) {
			t.Fatalf("log after the cut = %q, want %q", got, header)
		}
	})
}
