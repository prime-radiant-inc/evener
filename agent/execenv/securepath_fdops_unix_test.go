//go:build linux || darwin

package execenv

import (
	"errors"
	"os"
	"path/filepath"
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
