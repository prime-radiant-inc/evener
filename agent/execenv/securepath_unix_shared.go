//go:build linux || darwin

package execenv

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	"primeradiant.com/evener/agent/sandbox"
)

// This file holds the platform-independent helpers that only the Unix
// fd-anchored enforcement paths call. They stay out of securepath.go so a
// build without those paths does not carry declarations with no caller, while
// the supported Unix build still shares one definition between its Linux,
// Darwin, and fd-operation files.

var canonicalPathForFd = canonicalPathOfFd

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

// checkReadableFile verifies that an already-opened file's canonical kernel
// path is permitted by the active file-tool read policy. It uses SyscallConn
// so obtaining the descriptor does not switch f into blocking mode.
func (s *sandboxFS) checkReadableFile(tool, path string, f *os.File) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	var canon string
	var canonErr error
	raw, err := f.SyscallConn()
	if err != nil {
		canonErr = err
	} else if ctrlErr := raw.Control(func(fd uintptr) {
		canon, canonErr = canonicalPathForFd(int(fd))
	}); ctrlErr != nil {
		canonErr = ctrlErr
	}
	if canonErr != nil || canon == "" {
		if s.canonicalRecheck {
			return s.deny(tool, abs, denyReasonOutsideRead)
		}
		return canonErr
	}
	switch {
	case s.policy.FileToolCanRead(canon):
		return nil
	case s.policy.Masks(canon):
		return s.deny(tool, abs, denyReasonMasked)
	default:
		return s.deny(tool, abs, denyReasonOutsideRead)
	}
}

// tempName returns an unpredictable temp basename for the atomic write. The
// randomness avoids a griefing pre-create DoS (a predictable name could be
// pre-planted to make O_EXCL creation fail); combined with O_EXCL, a collision
// fails the create rather than clobbering anything.
func tempName() string {
	var b [12]byte
	_, _ = rand.Read(b[:]) // never returns an error
	return ".evener-sbtmp-" + hex.EncodeToString(b[:])
}
