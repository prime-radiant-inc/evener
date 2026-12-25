package fsatomictest

import (
	"encoding/binary"
	"errors"
	"syscall"
	"testing"
)

const inotifyEventHeader = 16

// DirOpens returns a function that reports how often dir itself was opened
// since the last call. A process opens a directory it writes into only to sync
// it or to list it.
//
// The kernel joins equal events that follow each other, so the watch also takes
// what tells two opens apart: the close, and a name created between them.
func DirOpens(t testing.TB, dir string) func() int {
	t.Helper()
	fd, err := syscall.InotifyInit1(syscall.IN_NONBLOCK | syscall.IN_CLOEXEC)
	if err != nil {
		t.Fatalf("watch %s: %v", dir, err)
	}
	t.Cleanup(func() { _ = syscall.Close(fd) })
	if _, err := syscall.InotifyAddWatch(fd, dir, syscall.IN_OPEN|syscall.IN_CLOSE|syscall.IN_CREATE); err != nil {
		t.Fatalf("watch %s: %v", dir, err)
	}
	return func() int {
		t.Helper()
		opens := 0
		events := make([]byte, 64<<10)
		for {
			n, err := syscall.Read(fd, events)
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			if errors.Is(err, syscall.EAGAIN) {
				return opens
			}
			if err != nil {
				t.Fatalf("read the watch of %s: %v", dir, err)
			}
			for rest := events[:n]; len(rest) >= inotifyEventHeader; {
				mask := binary.NativeEndian.Uint32(rest[4:])
				// An event about the watched directory carries no name; one about
				// an entry in it does.
				name := binary.NativeEndian.Uint32(rest[12:])
				if name == 0 && mask&syscall.IN_OPEN != 0 {
					opens++
				}
				rest = rest[inotifyEventHeader+int(name):]
			}
		}
	}
}
