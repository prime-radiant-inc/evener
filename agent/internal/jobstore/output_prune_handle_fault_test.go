package jobstore

import (
	"bytes"
	"errors"
	"os"
	"testing"

	"github.com/spf13/afero"
	"primeradiant.com/evener/fuzz/fault"
)

// Compaction reads the retained tail through the store's own handle before it
// replaces the log. A failure on that handle must abort the compaction and
// return the handle's error; until the replacement is installed the original
// bytes stay in the log.

const prunedLog = "0123456789"

// storeReadyToPrune returns a store over base whose log holds prunedLog and
// whose next prune keeps two bytes.
func storeReadyToPrune(t *testing.T, base afero.Fs) *OutputStore {
	t.Helper()
	o, err := openOutputFsNoSync(base, outputFaultPath, 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	appendOutput(t, o, prunedLog)
	o.capBytes = 2
	return o
}

func TestOutputPruneSurfacesHandleFailureAndKeepsLog(t *testing.T) {
	// The handle's operations in a prune, after the one that opens it: seek to the
	// tail, read the tail, seek to the byte before it, read that byte.
	for _, tc := range []struct {
		name string
		op   int
	}{
		{"seek tail", 1},
		{"read tail", 2},
		{"seek boundary", 3},
		{"read boundary", 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := afero.NewMemMapFs()
			o := storeReadyToPrune(t, base)
			_ = o.f.Close()
			f, err := fault.FS(base, planFaultAt(tc.op)).OpenFile(outputFaultPath, os.O_RDWR|os.O_APPEND, 0o644)
			if err != nil {
				t.Fatalf("reopen under fault: %v", err)
			}
			o.f = f
			if err := o.pruneLocked(); !errors.Is(err, fault.ErrInjected) {
				t.Fatalf("prune = %v, want the injected error", err)
			}
			if got, _ := afero.ReadFile(base, outputFaultPath); string(got) != prunedLog {
				t.Fatalf("log after a failed prune = %q, want it untouched", got)
			}
		})
	}

	t.Run("stat, during an append", func(t *testing.T) {
		o := storeReadyToPrune(t, afero.NewMemMapFs())
		errStat := errors.New("stat failed")
		o.f = &badWriteFile{File: o.f, statErr: errStat}
		if _, err := o.Append([]byte("x")); !errors.Is(err, errStat) {
			t.Fatalf("Append whose prune cannot stat the log = %v, want the stat error", err)
		}
	})

	t.Run("close replaced handle", func(t *testing.T) {
		base := afero.NewMemMapFs()
		o := storeReadyToPrune(t, base)
		errClose := errors.New("close failed")
		o.f = &badWriteFile{File: o.f, closeErr: errClose}
		if err := o.pruneLocked(); !errors.Is(err, errClose) {
			t.Fatalf("prune = %v, want the close error", err)
		}
		// The replacement was already in place when the old handle failed to close.
		if got, _ := afero.ReadFile(base, outputFaultPath); !bytes.Equal(got, []byte("89")) {
			t.Fatalf("log = %q, want the retained tail", got)
		}
	})
}

// Publishing metadata ends by removing the pending journal. A journal that
// cannot be removed is reported, not left to be mistaken for a newer prune.
func TestOutputMetadataPublishSurfacesFailureToRemovePendingJournal(t *testing.T) {
	base := afero.NewMemMapFs()
	o := readerWithLog(t, base)
	// The publish's operations, in order: open the staging file, write it, rename
	// it over the sidecar, remove the pending journal.
	o.fs = fault.FS(base, planFaultAt(3))
	if err := o.persistMetaLocked(); !errors.Is(err, fault.ErrInjected) {
		t.Fatalf("persistMetaLocked = %v, want the injected error", err)
	}
}
