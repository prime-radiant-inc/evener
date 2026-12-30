//go:build linux || darwin

package worktree

import (
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/execsupport/fsatomic"
	"primeradiant.com/evener/identifier"
)

// registryFileMaxBytes caps a registry entry file evener reads. They hold a
// path or a one-line lock reason.
const registryFileMaxBytes = 64 << 10

// registryEntry is a worktree registry entry directory held by a descriptor
// opened with no symlink on the way. Every lock edit goes through it, so the
// edits land in that directory.
type registryEntry struct {
	fd   int
	path string
	// sync puts a file on the disk; tests make it fail.
	sync func(*os.File) error
}

// openRegistryEntry opens entry beneath registry, refusing a link at the
// registry, anywhere above it, or at the entry.
func openRegistryEntry(registry, entry string) (*registryEntry, error) {
	rfd, err := sandbox.OpenNoSymlinks(registry, sandbox.DirOpenFlags, 0)
	if err != nil {
		return nil, fmt.Errorf("opening the worktree registry %s: %w", registry, err)
	}
	defer func() { _ = unix.Close(rfd) }()
	fd, err := sandbox.OpenBeneath(rfd, entry, sandbox.DirOpenFlags, 0)
	if err != nil {
		return nil, fmt.Errorf("opening the worktree registry entry %s: %w", filepath.Join(registry, entry), err)
	}
	return &registryEntry{fd: fd, path: filepath.Join(registry, entry), sync: (*os.File).Sync}, nil
}

func (e *registryEntry) Close() { _ = unix.Close(e.fd) }

// file is the path of name in the entry, for messages and the policy probe.
func (e *registryEntry) file(name string) string { return filepath.Join(e.path, name) }

// read returns name's contents, refusing a link and anything but a regular file
// of at most registryFileMaxBytes.
func (e *registryEntry) read(name string) ([]byte, error) {
	fd, err := unix.Openat(e.fd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: e.file(name), Err: err}
	}
	f := os.NewFile(uintptr(fd), e.file(name))
	defer func() { _ = f.Close() }()
	return identifier.ReadRegularDescriptor(f, registryFileMaxBytes)
}

// create makes name exclusively, holding data that is on the disk when it
// returns; it fails with an existence error when name exists.
func (e *registryEntry) create(name string, data []byte) error {
	fd, err := unix.Openat(e.fd, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o644)
	if err != nil {
		return &os.PathError{Op: "create", Path: e.file(name), Err: err}
	}
	f := os.NewFile(uintptr(fd), e.file(name))
	_, werr := f.Write(data)
	if werr == nil {
		if serr := e.sync(f); serr != nil && !fsatomic.SyncUnsupported(serr) {
			werr = serr
		}
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	return werr
}

// replace puts data in the place of name, which stays occupied throughout. The
// new contents are on the disk before they take the name, so a power cut leaves
// the old file or the new one, whole.
func (e *registryEntry) replace(name string, data []byte) error {
	staged := name + ".rewrite-" + rand.Text()
	err := e.create(staged, data)
	if err == nil {
		err = e.rename(staged, name)
	}
	if err != nil {
		_ = e.remove(staged)
	}
	return err
}

func (e *registryEntry) rename(from, to string) error {
	if err := unix.Renameat(e.fd, from, e.fd, to); err != nil {
		return &os.LinkError{Op: "rename", Old: e.file(from), New: e.file(to), Err: err}
	}
	return nil
}

func (e *registryEntry) link(from, to string) error {
	if err := unix.Linkat(e.fd, from, e.fd, to, 0); err != nil {
		return &os.LinkError{Op: "link", Old: e.file(from), New: e.file(to), Err: err}
	}
	return nil
}

func (e *registryEntry) remove(name string) error {
	if err := unix.Unlinkat(e.fd, name, 0); err != nil {
		return &os.PathError{Op: "remove", Path: e.file(name), Err: err}
	}
	return nil
}
