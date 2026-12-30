//go:build linux

package execenv

import (
	"os"
	"path/filepath"
	"slices"

	"golang.org/x/sys/unix"

	"primeradiant.com/evener/agent/sandbox"
)

// canonicalRecheckRequired is false on Linux: ext4/xfs/btrfs are case-sensitive,
// so a path with its links resolved is spelled as the kernel would report it. The
// file tools judge that resolved path as well as the requested one (realPathIn),
// which leaves the fd re-check as a second layer: a path the kernel can't report
// (/proc unavailable, or a path over PATH_MAX) is not a refusal. Individual
// policies on case-folding mounts (ext4 +F, CIFS/SMB, vfat, exFAT) enable the
// per-instance recheck through policyNeedsCaseRecheck.
const canonicalRecheckRequired = false

// secureStatLeafFlags open a stat's leaf beneath its admitted parent fd
// without following it or needing read permission: O_PATH opens symlinks and
// mode-0000 files as themselves while /proc/self/fd resolves the opened inode's
// path.
var secureStatLeafFlags = unix.O_PATH | unix.O_NOFOLLOW | unix.O_CLOEXEC

// fsCasefoldFlag is Linux's FS_CASEFOLD_FL inode attribute (linux/fs.h).
const fsCasefoldFlag = 0x40000000

// caseRecheckProbe reports whether dir sits on a case-insensitive filesystem.
// Tests replace it to exercise policyNeedsCaseRecheck deterministically on a
// case-sensitive host.
var caseRecheckProbe = dirIsCaseInsensitive

// policyNeedsCaseRecheck reports whether any existing directory referenced by
// policy resides on a case-insensitive mount, requiring per-instance fd
// canonical rechecks and case-folded mask matching.
func policyNeedsCaseRecheck(policy *sandbox.ResolvedPolicy) bool {
	if policy == nil {
		return false
	}
	seen := make(map[string]struct{})
	check := func(dir string) bool {
		if dir == "" {
			return false
		}
		dir = filepath.Clean(dir)
		if _, ok := seen[dir]; ok {
			return false
		}
		seen[dir] = struct{}{}
		return caseRecheckProbe(dir)
	}
	if slices.ContainsFunc(policy.FileTool.ReadRoots, check) ||
		slices.ContainsFunc(policy.FileTool.WriteRoots, check) {
		return true
	}
	if check(policy.Git.WorktreeRoot) || check(policy.Git.GitDir) || check(policy.Git.CommonDir) {
		return true
	}
	return slices.ContainsFunc(policy.MaskedPaths, func(m string) bool {
		return check(filepath.Dir(m))
	})
}

// dirIsCaseInsensitive performs a strictly read-only, non-blocking probe for
// case-folding on dir: it opens dir once with O_DIRECTORY|O_NONBLOCK (so a
// FIFO or non-directory returns false immediately), checks FS_CASEFOLD_FL via
// FS_IOC_GETFLAGS on that fd, and tests whether flipping an ASCII letter in
// dir's basename or a bounded sample of its children resolves to the same
// inode via os.SameFile.
func dirIsCaseInsensitive(dir string) bool {
	if dir == "" {
		return false
	}
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	f := os.NewFile(uintptr(fd), dir)
	defer func() { _ = f.Close() }()
	if flags, ierr := unix.IoctlGetInt(int(f.Fd()), unix.FS_IOC_GETFLAGS); ierr == nil && flags&fsCasefoldFlag != 0 {
		return true
	}
	if sameFileWithFlippedCase(dir) {
		return true
	}
	names, err := f.Readdirnames(32)
	if len(names) == 0 && err != nil {
		return false
	}
	for _, name := range names {
		if sameFileWithFlippedCase(filepath.Join(dir, name)) {
			return true
		}
	}
	return false
}

// flipFirstASCIILetter returns p with the first ASCII letter in its basename
// flipped in case, or "" if the basename contains no ASCII letter.
func flipFirstASCIILetter(p string) string {
	dir, base := filepath.Split(filepath.Clean(p))
	b := []byte(base)
	for i, c := range b {
		switch {
		case c >= 'a' && c <= 'z':
			b[i] = c - ('a' - 'A')
			return filepath.Join(dir, string(b))
		case c >= 'A' && c <= 'Z':
			b[i] = c + ('a' - 'A')
			return filepath.Join(dir, string(b))
		}
	}
	return ""
}

func sameFileWithFlippedCase(p string) bool {
	flipped := flipFirstASCIILetter(p)
	if flipped == "" {
		return false
	}
	origInfo, err := os.Lstat(p)
	if err != nil {
		return false
	}
	flippedInfo, err := os.Lstat(flipped)
	if err != nil {
		return false
	}
	return os.SameFile(origInfo, flippedInfo)
}
