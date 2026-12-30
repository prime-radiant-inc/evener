//go:build linux

package sandbox

import (
	"errors"

	"golang.org/x/sys/unix"
)

var openat2 = unix.Openat2

// OpenBeneath opens rel beneath dirfd such that no symlink is traversed and
// the result can never escape dirfd. On Linux this is a single openat2(2) with
// RESOLVE_BENEATH (stay under the anchor) and RESOLVE_NO_SYMLINKS (refuse every
// symlink, including the final component). rel is slash-relative and cleaned
// (never absolute, never containing ".."). flags/mode are the usual open args.
func OpenBeneath(dirfd int, rel string, flags int, mode uint32) (int, error) {
	how := &unix.OpenHow{
		Flags:   uint64(flags) | unix.O_CLOEXEC,
		Mode:    uint64(mode),
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS,
	}
	return openat2Retry(dirfd, rel, how)
}

// OpenNoSymlinks opens an absolute path such that no symlink is traversed
// anywhere in it (RESOLVE_NO_SYMLINKS), but without confining to a root.
// Because no symlink is followed, the cleaned textual path is canonical, so a
// check the caller ran on that text is authoritative; a mid-flight symlink swap
// makes this open fail (ELOOP) rather than redirect.
func OpenNoSymlinks(abs string, flags int, mode uint32) (int, error) {
	how := &unix.OpenHow{
		Flags:   uint64(flags) | unix.O_CLOEXEC,
		Mode:    uint64(mode),
		Resolve: unix.RESOLVE_NO_SYMLINKS,
	}
	return openat2Retry(unix.AT_FDCWD, abs, how)
}

// openat2Retry retries openat2 across EINTR (and EAGAIN, which openat2 can return
// while the kernel resolves a large path).
func openat2Retry(dirfd int, path string, how *unix.OpenHow) (int, error) {
	for {
		fd, err := openat2(dirfd, path, how)
		if errors.Is(err, unix.EINTR) || errors.Is(err, unix.EAGAIN) {
			continue
		}
		return fd, err
	}
}

// DirOpenFlags open a directory to resolve beneath it. O_PATH needs no read
// permission.
const DirOpenFlags = unix.O_PATH | unix.O_DIRECTORY
