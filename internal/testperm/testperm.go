// Package testperm probes whether the host enforces POSIX permission bits, so
// a test that injects a permission failure with os.Chmod or os.Mkdir mode bits
// can skip where the runtime bypasses them instead of asserting a denied branch
// the host never took.
//
// Root, a Linux sandbox with CAP_DAC_OVERRIDE, and some permissive FUSE or
// overlay mounts read and write through a mode-0000 path. On an ordinary
// unprivileged Linux or macOS host the probes here are denied and the calling
// test runs in full.
package testperm

import (
	"os"
	"path/filepath"
	"testing"
)

// skipUnlessEnforced skips when a permission-denied access unexpectedly
// succeeded. skipf has the testing.TB.Skipf shape so the verdict itself can be
// exercised without a privileged host.
func skipUnlessEnforced(skipf func(string, ...any), what string, accessErr error) {
	if accessErr == nil {
		skipf("POSIX %s denial not enforced (euid=%d)", what, os.Geteuid())
	}
}

// RequireUnwritableDirEnforced skips tb when the host lets a file be created in
// a directory whose write bit is clear, as root and CAP_DAC_OVERRIDE do.
func RequireUnwritableDirEnforced(tb testing.TB) {
	tb.Helper()
	dir := filepath.Join(tb.TempDir(), "unwritable")
	if err := os.Mkdir(dir, 0o700); err != nil {
		tb.Fatalf("create permission probe directory: %v", err)
	}
	tb.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if err := os.Chmod(dir, 0o500); err != nil {
		tb.Fatalf("seal permission probe directory: %v", err)
	}
	f, err := os.OpenFile(filepath.Join(dir, "probe"), os.O_CREATE|os.O_WRONLY, 0o600)
	if err == nil {
		_ = f.Close()
	}
	skipUnlessEnforced(tb.Skipf, "directory write", err)
}

// RequireUnreadablePathEnforced skips tb when the host can list a mode-0000
// directory, search through a mode-0444 directory, or open a mode-0000 file,
// so a test that relies on any of those denials would take a branch the host
// cannot reach.
func RequireUnreadablePathEnforced(tb testing.TB) {
	tb.Helper()
	base := tb.TempDir()

	dir := filepath.Join(base, "unreadable-dir")
	if err := os.Mkdir(dir, 0o000); err != nil {
		tb.Fatalf("create permission probe directory: %v", err)
	}
	tb.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	_, dirErr := os.ReadDir(dir)
	skipUnlessEnforced(tb.Skipf, "directory read", dirErr)

	noExec := filepath.Join(base, "no-exec-dir")
	if err := os.Mkdir(noExec, 0o700); err != nil {
		tb.Fatalf("create permission probe directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(noExec, "child"), nil, 0o600); err != nil {
		tb.Fatalf("create permission probe file: %v", err)
	}
	tb.Cleanup(func() { _ = os.Chmod(noExec, 0o700) })
	if err := os.Chmod(noExec, 0o444); err != nil {
		tb.Fatalf("seal permission probe directory: %v", err)
	}
	_, traverseErr := os.Stat(filepath.Join(noExec, "child"))
	skipUnlessEnforced(tb.Skipf, "directory traverse", traverseErr)

	file := filepath.Join(base, "unreadable-file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		tb.Fatalf("create permission probe file: %v", err)
	}
	tb.Cleanup(func() { _ = os.Chmod(file, 0o600) })
	if err := os.Chmod(file, 0o000); err != nil {
		tb.Fatalf("seal permission probe file: %v", err)
	}
	f, fileErr := os.Open(file)
	if fileErr == nil {
		_ = f.Close()
	}
	skipUnlessEnforced(tb.Skipf, "file read", fileErr)
}
