//go:build linux

package hub

import (
	"errors"
	"fmt"
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

func nativeHandleTestVolume(fs *unix.Statfs_t) bool {
	return fs.Type == unix.EXT4_SUPER_MAGIC || fs.Type == unix.XFS_SUPER_MAGIC || fs.Type == unix.BTRFS_SUPER_MAGIC
}

func TestLegacyTranscriptHandlesUnsupportedStorage(t *testing.T) {
	// A private memfd can accept a lease but is not a local store on disk.
	fd, err := unix.MemfdCreate("history", unix.MFD_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	pin, err := os.Open(fmt.Sprintf("/proc/self/fd/%d", fd))
	if closeErr := unix.Close(fd); closeErr != nil {
		t.Fatal(closeErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Close()
	if handlesClear, err := checkLegacyTranscriptHandles(pin); handlesClear || err != nil {
		t.Fatalf("memfd: clear = %t, err = %v", handlesClear, err)
	}
}

func TestLegacyTranscriptHandlesLeaseError(t *testing.T) {
	w, err := os.CreateTemp(legacyHandleTestDir(t), "history")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	// O_PATH has the O_RDONLY access bits and supports stat but not leases.
	pin, err := os.OpenFile(w.Name(), unix.O_PATH, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Close()
	if handlesClear, err := checkLegacyTranscriptHandles(pin); handlesClear || !errors.Is(err, unix.EBADF) {
		t.Fatalf("path-only fd: clear = %t, err = %v", handlesClear, err)
	}
}
