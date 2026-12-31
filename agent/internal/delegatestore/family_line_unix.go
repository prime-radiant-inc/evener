//go:build linux || darwin

package delegatestore

import "golang.org/x/sys/unix"

// Release wide lines before the worker starts archiving. Only the scratch is
// mapped: truncating a journal must yield a read error, never a memory fault.
func newFamilyLine(size int) ([]byte, error) {
	return unix.Mmap(-1, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
}

func releaseFamilyLine(line []byte) error { return unix.Munmap(line) }
