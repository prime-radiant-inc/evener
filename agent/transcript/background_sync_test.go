package transcript

import (
	"errors"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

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

func (fs *backgroundSyncFS) Create(name string) (afero.File, error) {
	return fs.wrap(fs.Fs.Create(name))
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

// A transaction taken back out takes its debt with it.
func TestRetractedRecordsOweNoSync(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, file, _ := quietWriter(t)
		boundary := w.CaptureCommitBoundary()
		recordThrough(t, w, DoorDeferred)
		if removed, err := w.RetractToBoundary(boundary); !removed || err != nil {
			t.Fatalf("retract = %t, %v", removed, err)
		}
		file.change(func() { file.syncs = nil })
		assertNoSyncPending(t, w)
		pass(time.Minute)
		if len(file.syncTimes()) != 0 {
			t.Fatalf("syncs = %v, want none", file.syncTimes())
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
