//go:build unix

package task

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/spf13/afero"
)

// lockTaskStoreCrossProcess takes the exclusive cross-process lock that every
// writer of one task store file holds across its whole load-modify-save cycle.
// It is the outer layer of the store's writer seam: taskFileWriter's mutex
// serializes stores inside one process, and this flock serializes writers in
// different processes over the same file.
//
// The lock file is the sidecar <stateDir>/tasks/<sessionID>.json.lock beside the
// data file. The data file keeps its atomic rename save, so the sidecar carries
// only the flock. The sidecar is created on the first write and left in place.
//
// Two contracts bind the lock file:
//
//   - Stale locks cannot wedge a writer. flock belongs to the open file
//     description, and the OS releases it when the holder closes the file,
//     exits, or dies. A crashed or killed holder therefore never leaves a lock
//     that blocks a healthy writer; no timeout, lease, or cleanup step is
//     needed.
//   - Every external writer must JOIN this lock. A process that mutates the
//     store file outside this package must hold this same lock across its own
//     load-modify-save, or its cycle can interleave with a store writer's and
//     lose a write. The hub's future task-steering writer is bound by this
//     contract because it shares the file, not because a plan says so.
//
// The returned func releases the lock; it is never nil when err is nil. An
// injected non-OS filesystem (tests, fuzzers) has no shared file to lock, so no
// lock is taken and the release func does nothing.
func lockTaskStoreCrossProcess(fs afero.Fs, storePath string) (func(), error) {
	// afero.NewOsFs returns *afero.OsFs; the value form is accepted too so an
	// OS-backed filesystem passed by value still gets the flock.
	switch fs.(type) {
	case *afero.OsFs, afero.OsFs:
	default:
		return func() {}, nil
	}
	lockPath := storePath + ".lock"
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return nil, fmt.Errorf("create task store lock dir: %w", err)
	}
	// Open per acquisition: flock belongs to the open file description, so each
	// cycle unlocks only its own claim and concurrent writers in this process
	// still contend exactly as separate processes do.
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open task store lock: %w", err)
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("lock task store: %w", err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}
