package jobstore

import (
	"errors"
	"regexp"
	"testing"

	"github.com/spf13/afero"
	"primeradiant.com/evener/fuzz/fault"
)

// Tail, Head and Grep read the log through a handle of their own. A failure at
// any step on that path has to reach the caller as the failure the filesystem
// reported, never as an empty or partial read.

var outputReaders = []struct {
	name string
	read func(*OutputStore) error
}{
	{"Tail", func(o *OutputStore) error { _, _, _, err := o.Tail(64); return err }},
	{"Head", func(o *OutputStore) error { _, _, _, err := o.Head(64); return err }},
	{"Grep", func(o *OutputStore) error { _, err := o.Grep(regexp.MustCompile(`ready`), 64); return err }},
}

// readerWithLog returns a store over base holding a small log, ready to read.
func readerWithLog(t *testing.T, base afero.Fs) *OutputStore {
	t.Helper()
	o, err := openOutputFsNoSync(base, outputFaultPath, 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = o.Close() })
	appendOutput(t, o, "ready\nlast\n")
	return o
}

// TestOutputReadsSurfaceFaultAtEachStep fails exactly one filesystem operation
// of a read. The read's operations, in order, are stat (Tail, Head), open, seek
// and the first read of the file; each must come back wrapping the injected
// error, and a run whose fault lands after the last operation must succeed.
func TestOutputReadsSurfaceFaultAtEachStep(t *testing.T) {
	const afterLastOp = 63
	for _, reader := range outputReaders {
		steps := map[string]int{"open": 0, "seek": 1, "read": 2}
		if reader.name != "Grep" {
			steps = map[string]int{"stat": 0, "open": 1, "seek": 2, "read": 3}
		}
		for step, op := range steps {
			t.Run(reader.name+"/"+step, func(t *testing.T) {
				base := afero.NewMemMapFs()
				o := readerWithLog(t, base)
				o.fs = fault.FS(base, planFaultAt(op))
				if err := reader.read(o); !errors.Is(err, fault.ErrInjected) {
					t.Fatalf("%s with the %s faulted = %v, want the injected error", reader.name, step, err)
				}
			})
		}
		t.Run(reader.name+"/no fault", func(t *testing.T) {
			base := afero.NewMemMapFs()
			o := readerWithLog(t, base)
			o.fs = fault.FS(base, planFaultAt(afterLastOp))
			if err := reader.read(o); err != nil {
				t.Fatalf("%s with no fault in its path = %v", reader.name, err)
			}
		})
	}
}

// TestOutputReadsSurfaceCloseFailure: the bytes were read, but the handle did not
// close cleanly; the read reports that rather than success.
func TestOutputReadsSurfaceCloseFailure(t *testing.T) {
	errClose := errors.New("close failed")
	for _, reader := range outputReaders {
		t.Run(reader.name, func(t *testing.T) {
			base := afero.NewMemMapFs()
			o := readerWithLog(t, base)
			o.fs = badWriteFs{Fs: base, closeErr: errClose}
			if err := reader.read(o); !errors.Is(err, errClose) {
				t.Fatalf("%s with a failing close = %v, want the close error", reader.name, err)
			}
		})
	}
}
