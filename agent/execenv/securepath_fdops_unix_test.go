//go:build linux || darwin

package execenv

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"golang.org/x/sys/unix"

	"primeradiant.com/evener/agent/sandbox"
)

// TestListDirEntryMetadataResolvesBeneathFd: a confined ListDirectory must fill
// each entry's Size/IsExec from the entry beneath the listing directory fd, never
// from a same-named path at the host root. readDirEntries wraps a dup of the
// directory fd as os.NewFile(fd, ""), whose DirEntry.Info() lstat's "/"+name, so
// before the fix an entry named after a host root path inherited that path's
// size/mode and any other name silently lost its size.
func TestListDirEntryMetadataResolvesBeneathFd(t *testing.T) {
	t.Parallel()
	s, _, worktree := newSB(t, sandbox.ModeRestricted)

	content := []byte("abc")
	// "etc" exists at the host root (a 0755 directory on Linux/macOS); the listed
	// entry is a 3-byte 0644 regular file, so host-root resolution reports the
	// wrong size and sets the exec bit.
	if err := os.WriteFile(filepath.Join(worktree, "etc"), content, 0o644); err != nil {
		t.Fatal(err)
	}
	// A name absent from the host root: host-root resolution drops size entirely.
	if err := os.WriteFile(filepath.Join(worktree, "canary-no-such"), content, 0o600); err != nil {
		t.Fatal(err)
	}

	ents, err := s.listDir("list_dir", worktree, 1, false)
	if err != nil {
		t.Fatalf("listDir: %v", err)
	}
	byName := map[string]DirEntry{}
	for _, e := range ents {
		byName[e.Name] = e
	}

	etc, ok := byName["etc"]
	if !ok {
		t.Fatalf("listing omitted etc: %+v", ents)
	}
	if etc.Size != int64(len(content)) {
		t.Errorf("etc Size = %d, want %d (host-root metadata leaked)", etc.Size, len(content))
	}
	if etc.IsExec {
		t.Errorf("etc IsExec = true, want false (mode 0644)")
	}

	canary, ok := byName["canary-no-such"]
	if !ok {
		t.Fatalf("listing omitted canary-no-such: %+v", ents)
	}
	if canary.Size != int64(len(content)) {
		t.Errorf("canary-no-such Size = %d, want %d (metadata dropped)", canary.Size, len(content))
	}
}

// A write that fails leaves the target as it was and no temporary file beside it.
func TestAtomicWriteAtFailureLeavesTheDirectoryUnchanged(t *testing.T) {
	// Not parallel: it swaps the package's secureWrite.
	orig := secureWrite
	t.Cleanup(func() { secureWrite = orig })
	for _, tc := range []struct {
		name  string
		write func(int, []byte) (int, error)
		leaf  string
		want  error
	}{
		{"the write fails", func(int, []byte) (int, error) { return 0, unix.ENOSPC }, "target", unix.ENOSPC},
		{"the rename fails", orig, "directory", unix.EISDIR},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "target"), []byte("old"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(dir, "directory"), 0o700); err != nil {
				t.Fatal(err)
			}
			fd, err := openRootDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = unix.Close(fd) })

			secureWrite = tc.write
			if err := atomicWriteAt(fd, tc.leaf, []byte("new"), 0o600); !errors.Is(err, tc.want) {
				t.Fatalf("atomicWriteAt = %v, want %v", err, tc.want)
			}
			if got, err := os.ReadFile(filepath.Join(dir, "target")); err != nil || string(got) != "old" {
				t.Fatalf("target = %q (%v), want it unchanged", got, err)
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 2 {
				t.Fatalf("directory holds %v (%v), want only the target and the directory", entries, err)
			}
		})
	}
}

// The re-validation also judges the directory actually opened, not only the
// path checked just before: a content root that opens as another directory is
// refused.
func TestFileToolsJudgeTheOpenedCarveOutRoot(t *testing.T) {
	// Not parallel: it swaps the package's canonicalPathForFd.
	home := realTempDir(t)
	worktree := filepath.Join(home, "project")
	cache := filepath.Join(home, ".config", "evener", "plugins", "cache")
	for _, dir := range []string{worktree, cache} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	content := filepath.Join(cache, "content.txt")
	if err := os.WriteFile(content, []byte("plugin content\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	host := sbTestHost(home)
	host.EvenerContentRoots = []string{cache}
	policy := sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted}
	if _, err := sbTestEnv(t, policy, host, worktree).ReadFile(content, nil, nil); err != nil {
		t.Fatalf("read_file through an intact content root: %v", err)
	}

	orig := canonicalPathForFd
	t.Cleanup(func() { canonicalPathForFd = orig })
	canonicalPathForFd = func(fd int) (string, error) {
		path, err := orig(fd)
		if path == cache {
			path = filepath.Join(home, "elsewhere")
		}
		return path, err
	}
	_, err := sbTestEnv(t, policy, host, worktree).ReadFile(content, nil, nil)
	mustDenied(t, err, "read_file through a content root that opened as another directory")
}

// A write the system interrupts before any byte lands starts again.
func TestWriteFileRetriesAnInterruptedWrite(t *testing.T) {
	// Not parallel: it swaps the package's secureWrite.
	env, _, worktree := sandboxedEnv(t, sandbox.ModeWorkspaceWrite)
	orig := secureWrite
	t.Cleanup(func() { secureWrite = orig })
	interrupted := false
	secureWrite = func(fd int, data []byte) (int, error) {
		if !interrupted {
			interrupted = true
			return 0, unix.EINTR
		}
		return orig(fd, data)
	}
	target := filepath.Join(worktree, "target")
	if _, err := env.WriteFile(target, "new"); err != nil {
		t.Fatalf("WriteFile after an interrupted write = %v", err)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "new" {
		t.Fatalf("target = %q (%v), want the whole content", got, err)
	}
	if !interrupted {
		t.Fatal("the write was never interrupted")
	}
}

// Some filesystems report a failed write only when the file closes. The target
// then keeps its old content and no temporary file stays behind.
func TestWriteFileReportsAFailedClose(t *testing.T) {
	// Not parallel: it swaps the package's secureClose.
	env, _, worktree := sandboxedEnv(t, sandbox.ModeWorkspaceWrite)
	target := filepath.Join(worktree, "target")
	if err := os.WriteFile(target, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadDir(worktree)
	if err != nil {
		t.Fatal(err)
	}
	orig := secureClose
	t.Cleanup(func() { secureClose = orig })
	secureClose = func(fd int) error {
		if err := orig(fd); err != nil {
			return err
		}
		return unix.EDQUOT
	}
	if _, err := env.WriteFile(target, "new"); !errors.Is(err, unix.EDQUOT) {
		t.Fatalf("WriteFile = %v, want %v", err, unix.EDQUOT)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "old" {
		t.Fatalf("target = %q (%v), want it unchanged", got, err)
	}
	after, err := os.ReadDir(worktree)
	if err != nil || len(after) != len(before) {
		t.Fatalf("workspace holds %v (%v), want only what it held before", after, err)
	}
}

// A folder that stops reading partway through a listing fails the listing, so
// a partial tree never looks complete.
func TestListDirectoryReportsAFolderThatStopsReading(t *testing.T) {
	// Not parallel: it swaps the package's secureReadDirEntries.
	env, _, worktree := sandboxedEnv(t, sandbox.ModeWorkspaceWrite)
	listed := filepath.Join(worktree, "listed")
	if err := os.MkdirAll(filepath.Join(listed, "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	orig := secureReadDirEntries
	t.Cleanup(func() { secureReadDirEntries = orig })
	for name, failing := range map[string]int{"the listed folder": 1, "a folder inside it": 2} {
		t.Run(name, func(t *testing.T) {
			reads := 0
			secureReadDirEntries = func(fd int) ([]os.DirEntry, error) {
				if reads++; reads == failing {
					return nil, unix.EIO
				}
				return orig(fd)
			}
			if entries, err := env.ListDirectory(listed, 2); !errors.Is(err, unix.EIO) {
				t.Fatalf("ListDirectory = %v, %v, want %v", entries, err, unix.EIO)
			}
		})
	}
}

// A folder the user may not open is listed by name, and the rest of the
// listing continues.
func TestListDirectoryContinuesPastAFolderItCannotOpen(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root opens every folder")
	}
	env, _, worktree := sandboxedEnv(t, sandbox.ModeWorkspaceWrite)
	listed := filepath.Join(worktree, "listed")
	closed := filepath.Join(listed, "closed")
	if err := os.MkdirAll(closed, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(listed, "later"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(closed, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(closed, 0o755) })
	entries, err := env.ListDirectory(listed, 2)
	if err != nil {
		t.Fatalf("ListDirectory = %v", err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name)
	}
	if want := []string{"closed", "later"}; !slices.Equal(names, want) {
		t.Fatalf("listed %v, want %v", names, want)
	}
}

// Nothing exists beneath a folder that does not.
func TestFileExistsIsFalseBeneathAMissingFolder(t *testing.T) {
	t.Parallel()
	env, _, worktree := sandboxedEnv(t, sandbox.ModeWorkspaceWrite)
	if env.FileExists(filepath.Join(worktree, "missing", "file")) {
		t.Fatal("a file beneath a missing folder exists")
	}
}
