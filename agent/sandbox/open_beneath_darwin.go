//go:build darwin

package sandbox

import (
	"errors"

	"golang.org/x/sys/unix"
)

func isTraversalRefusal(err error) bool {
	return errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR)
}

// OpenBeneath opens rel beneath dirfd refusing every symlink and any escape
// above dirfd. macOS has no openat2, so this walks rel one component at a time
// with openat(O_NOFOLLOW): a symlinked component fails with ELOOP instead of being
// followed, and each open is relative to the previous component's fd so resolution
// stays anchored beneath dirfd. ".." is rejected outright (the RESOLVE_BENEATH
// analogue); callers only ever pass cleaned, "..-free" relative paths.
func OpenBeneath(dirfd int, rel string, flags int, mode uint32) (int, error) {
	return walkComponents(dirfd, RelComponents(rel), flags, mode)
}

// OpenNoSymlinks opens an absolute path refusing every symlink, without
// confining to a root. It walks from "/" with the same O_NOFOLLOW component
// discipline, so the opened fd corresponds exactly to the cleaned textual path
// the caller already checked.
func OpenNoSymlinks(abs string, flags int, mode uint32) (int, error) {
	rootFd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	defer func() { _ = unix.Close(rootFd) }()
	// abs is cleaned and absolute; its components are the path minus the leading "/".
	return walkComponents(rootFd, RelComponents(abs[1:]), flags, mode)
}

// walkComponents opens comps one at a time beneath startFd (which it does NOT
// close), applying O_NOFOLLOW at every step so no symlink is ever traversed. The
// final component is opened with the caller's flags; intermediates are opened as
// directories to search, which needs no read permission. A ".." component is
// rejected as an escape.
func walkComponents(startFd int, comps []string, flags int, mode uint32) (int, error) {
	if len(comps) == 0 {
		return unix.Openat(startFd, ".", flags|unix.O_CLOEXEC, mode)
	}
	cur := startFd
	curOwned := false
	closeCur := func() {
		if curOwned {
			_ = unix.Close(cur)
		}
	}
	for i, comp := range comps {
		if comp == ".." {
			closeCur()
			return -1, ErrEscapesRoot
		}
		last := i == len(comps)-1
		var (
			next int
			err  error
		)
		if last {
			next, err = unix.Openat(cur, comp, flags|unix.O_NOFOLLOW|unix.O_CLOEXEC, mode)
		} else {
			next, err = unix.Openat(cur, comp, unix.O_SEARCH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		}
		if err != nil {
			// A symlinked component (ELOOP) or a non-directory component (ENOTDIR
			// with O_DIRECTORY) is a traversal refusal; classify it into the shared
			// sentinel for a legible denial without a second, race-prone lstat.
			if isTraversalRefusal(err) {
				err = ErrSymlinkComponent
			}
			closeCur()
			return -1, err
		}
		closeCur()
		cur, curOwned = next, true
	}
	return cur, nil
}

// DirOpenFlags open a directory to resolve beneath it.
const DirOpenFlags = unix.O_RDONLY | unix.O_DIRECTORY
