//go:build linux || darwin

package execenv

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"

	"golang.org/x/sys/unix"

	"primeradiant.com/evener/agent/sandbox"
)

// This file holds the platform-independent helpers that only the Unix
// fd-anchored enforcement paths call. They stay out of securepath.go so a
// build without those paths does not carry declarations with no caller, while
// the supported Unix build still shares one definition between its Linux,
// Darwin, and fd-operation files.

var (
	canonicalPathForFd = canonicalPathOfFd
	secureRandRead     = rand.Read
)

// canonicalPathOfFd returns the kernel's canonical path for an open fd, with its
// real on-disk casing and normalization. It is used to check the denylist again
// after opening, so no other spelling of a masked path gets through.
func canonicalPathOfFd(fd int) (string, error) { return sandbox.FdPath(fd) }

// openBeneathRoot opens rel beneath rootFd such that no symlink is traversed and
// the result can never escape rootFd (sandbox.OpenBeneath).
func openBeneathRoot(rootFd int, rel string, flags int, mode uint32) (int, error) {
	return sandbox.OpenBeneath(rootFd, rel, flags, mode)
}

// openRootDir opens an allowed root as a cached anchor fd.
func openRootDir(path string) (int, error) {
	return unix.Open(path, sandbox.DirOpenFlags|unix.O_CLOEXEC, 0)
}

// approvedTarget returns where the granted operation on abs lands: the target
// the human approved. It refuses when abs no longer resolves there — a symlink
// in its parent was retargeted after approval — so the operation never reaches
// a location the human did not see.
func (s *sandboxFS) approvedTarget(tool, abs string) (string, error) {
	if target, ok := grantTarget(abs); !ok || target != s.grant.target {
		return "", s.deny(tool, abs, denyReasonSymlink)
	}
	return s.grant.target, nil
}

// isGrantedRoot reports whether abs is exactly one of the policy's granted roots
// (file-tool read or write roots), whose parent may lie outside the policy.
// A root spelled through a symlinked ancestor names the same granted root, so
// containment is judged with the same ancestor tolerance the read and write
// paths use: statSync(".")+friends must recognize the root itself, not just
// files beneath it.
func (s *sandboxFS) isGrantedRoot(abs string) bool {
	for _, roots := range [][]string{s.policy.FileTool.ReadRoots, s.policy.FileTool.WriteRoots} {
		if _, rel, ok := containingRoot(roots, abs); ok && rel == "." {
			return true
		}
	}
	return false
}

// tempName returns an unpredictable temp basename for the atomic write. The
// randomness avoids a griefing pre-create DoS (a predictable name could be
// pre-planted to make O_EXCL creation fail); combined with O_EXCL, a collision
// fails the create rather than clobbering anything.
func tempName() string {
	var b [12]byte
	if _, err := secureRandRead(b[:]); err != nil {
		// crypto/rand should never fail; fall back to a pid-tagged name rather than
		// panicking. Still O_EXCL-guarded at the create site.
		return fmt.Sprintf(".evener-sbtmp-%d", os.Getpid())
	}
	return ".evener-sbtmp-" + hex.EncodeToString(b[:])
}
