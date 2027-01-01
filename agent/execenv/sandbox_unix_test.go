//go:build unix

package execenv

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/execsupport/orphanpipe/orphanpipetest"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/internal/testwait"
)

// confinedWriteEnv builds an environment whose file-tool reads are confined
// to the worktree. writable adds the worktree to the writable root set, the
// shape a restricted session grants, so out-of-root targets are genuine
// denials rather than absent paths; a non-writable environment is the
// read-only shape.
func confinedWriteEnv(t *testing.T, writable bool) (env *LocalExecutionEnvironment, home, worktree string) {
	t.Helper()
	home = realTempDir(t)
	worktree = filepath.Join(home, "project")
	mkdirAll(t, worktree)
	env = NewLocalExecutionEnvironment(worktree)
	mode := sandbox.ModeRestricted
	var writeRoots []string
	if writable {
		writeRoots = []string{worktree}
	} else {
		mode = sandbox.ModeReadOnly
	}
	env.Sandbox = &sandbox.ResolvedPolicy{
		Mode: mode,
		FileTool: sandbox.AccessScope{
			Read:       sandbox.ReadWorktreeOnly,
			ReadRoots:  []string{worktree},
			WriteRoots: writeRoots,
		},
	}
	t.Cleanup(env.Cleanup)
	return env, home, worktree
}

// TestSandboxExclusiveWriteRefusesExistingLeafAndEscapes pins the confined Node
// write surface: exclusive create refuses existing leaves with os.ErrExist,
// missing parents fail with os.ErrNotExist instead of auto-creating, and
// out-of-root or symlinked targets never receive bytes.
func TestSandboxExclusiveWriteRefusesExistingLeafAndEscapes(t *testing.T) {
	t.Parallel()
	env, home, worktree := confinedWriteEnv(t, true)
	writeTestFile(t, filepath.Join(worktree, "existing.txt"), "orig")

	if err := env.WriteNodeFile("missing/fresh.txt", []byte("x"), 0o644, false, false); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("WriteNodeFile(missing parent) err = %v, want os.ErrNotExist", err)
	}

	if err := env.WriteNodeFile("existing.txt", []byte("clobber"), 0o644, true, true); !errors.Is(err, os.ErrExist) {
		t.Fatalf("WriteNodeFile(existing, exclusive) err = %v, want os.ErrExist", err)
	}
	onDisk, _ := os.ReadFile(filepath.Join(worktree, "existing.txt"))
	if string(onDisk) != "orig" {
		t.Fatalf("existing.txt = %q after refused exclusive write, want orig", onDisk)
	}

	if err := env.WriteNodeFile("fresh.txt", []byte("made"), 0o640, true, true); err != nil {
		t.Fatalf("WriteNodeFile(fresh, exclusive): %v", err)
	}
	fresh, err := os.ReadFile(filepath.Join(worktree, "fresh.txt"))
	if err != nil || string(fresh) != "made" {
		t.Fatalf("fresh.txt = %q (err=%v), want made", fresh, err)
	}
	if fi, err := os.Stat(filepath.Join(worktree, "fresh.txt")); err != nil || fi.Mode().Perm() != 0o640 {
		t.Fatalf("fresh.txt mode = %v (err=%v), want 0640", fi, err)
	}
	if err := env.WriteNodeFile("fresh.txt", []byte("again"), 0o644, true, true); !errors.Is(err, os.ErrExist) {
		t.Fatalf("second WriteNodeFile(fresh, exclusive) err = %v, want os.ErrExist", err)
	}

	// An out-of-root target is a sandbox denial, and the bytes never land.
	outside := filepath.Join(home, "outside.txt")
	if err := env.WriteNodeFile("../outside.txt", []byte("escape"), 0o644, false, true); err == nil || errors.Is(err, os.ErrExist) {
		t.Fatalf("WriteNodeFile(out-of-root) err = %v, want a sandbox denial", err)
	}
	if _, err := os.Stat(outside); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("an out-of-root exclusive write must not create the target")
	}

	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../outside.txt", filepath.Join(worktree, "link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := env.WriteNodeFile("link.txt", []byte("through"), 0o644, false, true); !errors.Is(err, os.ErrExist) {
		t.Fatalf("WriteNodeFile(symlink leaf, exclusive) err = %v, want os.ErrExist", err)
	}
	through, _ := os.ReadFile(outside)
	if string(through) != "secret" {
		t.Fatalf("outside.txt = %q, want the symlink target untouched", through)
	}
}

// TestSandboxAppendFileIsRealOAppend pins the confined append surface: a real
// O_APPEND open that never reads the target, preserves an existing file's
// permissions, refuses missing parents, refuses hard-links, refuses FIFOs
// without blocking, and refuses symlinks.
func TestSandboxAppendFileIsRealOAppend(t *testing.T) {
	t.Parallel()
	env, home, worktree := confinedWriteEnv(t, true)
	logPath := filepath.Join(worktree, "log.txt")
	if err := os.WriteFile(logPath, []byte("start"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := env.AppendNodeFile("missing/log.txt", []byte("x"), 0o644, false, false); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("AppendNodeFile(missing parent) err = %v, want os.ErrNotExist", err)
	}

	if err := env.AppendNodeFile("log.txt", []byte("+one"), 0o644, true, false); err != nil {
		t.Fatalf("AppendNodeFile: %v", err)
	}
	info, err := os.Stat(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("log.txt mode = %o after append, want 600 preserved", perm)
	}
	got, _ := os.ReadFile(logPath)
	if string(got) != "start+one" {
		t.Fatalf("log.txt = %q, want start+one", got)
	}

	if err := env.AppendNodeFile("log.txt", []byte("+two"), 0o644, false, true); !errors.Is(err, os.ErrExist) {
		t.Fatalf("exclusive AppendNodeFile(existing) err = %v, want os.ErrExist", err)
	}

	// Write-only file appends fine without reading.
	noRead := filepath.Join(worktree, "noread.txt")
	if err := os.WriteFile(noRead, []byte("base"), 0o200); err != nil {
		t.Fatal(err)
	}
	if err := env.AppendNodeFile("noread.txt", []byte("+tail"), 0o644, false, false); err != nil {
		t.Fatalf("AppendNodeFile to write-only file = %v", err)
	}
	if fi, err := os.Stat(noRead); err != nil || fi.Mode().Perm() != 0o200 {
		t.Fatalf("noread.txt mode = %v (err=%v), want 200 preserved", fi, err)
	} else if fi.Size() != int64(len("base+tail")) {
		t.Fatalf("noread.txt size = %d, want %d", fi.Size(), len("base+tail"))
	}

	// Directory target answers EISDIR.
	if err := os.Mkdir(filepath.Join(worktree, "adir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := env.AppendNodeFile("adir", []byte("x"), 0o644, false, false); !errors.Is(err, syscall.EISDIR) {
		t.Fatalf("AppendNodeFile(dir) err = %v, want EISDIR", err)
	}

	// Hard-link to an outside file is refused under sandbox so an out-of-root
	// inode cannot be mutated.
	outside := filepath.Join(home, "hardtarget.txt")
	if err := os.WriteFile(outside, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(outside, filepath.Join(worktree, "hl.txt")); err != nil {
		t.Fatal(err)
	}
	err = env.AppendNodeFile("hl.txt", []byte("+bad"), 0o644, false, false)
	var denied *sandbox.DeniedError
	if !errors.As(err, &denied) || denied.ReasonKind != sandbox.DenialSymlink {
		t.Fatalf("AppendNodeFile(hardlink) err = %v, want DenialSymlink", err)
	}
	if got, _ := os.ReadFile(outside); string(got) != "keep" {
		t.Fatalf("hard-linked outside target mutated: %q", got)
	}

	// Readerless FIFO fails promptly with EINVAL instead of blocking openat.
	fifoPath := filepath.Join(worktree, "pipe")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- env.AppendNodeFile("pipe", []byte("x"), 0o644, false, false) }()
	if err := testwait.Receive(t, "AppendNodeFile(fifo) to return", done); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("AppendNodeFile(fifo) err = %v, want EINVAL", err)
	}

	if err := env.AppendNodeFile("../escape.txt", []byte("x"), 0o644, false, false); err == nil {
		t.Fatal("AppendNodeFile(out-of-root) succeeded, want a sandbox denial")
	}
}

// TestSandboxMkdirConfinedToWritableRoots pins the confined mkdir and strict
// Node directory/removal/rename semantics.
func TestSandboxMkdirConfinedToWritableRoots(t *testing.T) {
	t.Parallel()
	env, _, worktree := confinedWriteEnv(t, true)

	if err := env.MkdirNode("missing/sub", 0o755, false, false); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("MkdirNode(missing parent, non-recursive) err = %v, want os.ErrNotExist", err)
	}
	if err := env.MkdirNode("a/b/c", 0o755, false, true); err != nil {
		t.Fatalf("MkdirNode(recursive): %v", err)
	}
	if fi, err := os.Stat(filepath.Join(worktree, "a", "b", "c")); err != nil || !fi.IsDir() {
		t.Fatalf("a/b/c = %v (err=%v), want a created directory", fi, err)
	}
	if err := env.MkdirNode("a/b/c", 0o755, false, false); !errors.Is(err, os.ErrExist) {
		t.Fatalf("MkdirNode(existing dir, non-recursive) err = %v, want os.ErrExist", err)
	}
	if err := env.MkdirNode("a/b/c", 0o755, false, true); err != nil {
		t.Fatalf("MkdirNode(existing dir, recursive) err = %v, want nil", err)
	}

	// Existing regular file: EEXIST on leaf, ENOTDIR on intermediate — never EACCES.
	writeTestFile(t, filepath.Join(worktree, "plain.txt"), "x")
	if err := env.MkdirNode("plain.txt", 0o755, false, false); !errors.Is(err, syscall.EEXIST) {
		t.Fatalf("MkdirNode(existing file, non-recursive) err = %v, want EEXIST", err)
	}
	if err := env.MkdirNode("plain.txt", 0o755, false, true); !errors.Is(err, syscall.EEXIST) {
		t.Fatalf("MkdirNode(existing file, recursive) err = %v, want EEXIST", err)
	}
	if err := env.MkdirNode("plain.txt/sub", 0o755, false, true); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("MkdirNode(file/sub, recursive) err = %v, want ENOTDIR", err)
	}

	if err := env.MkdirNode("../escape", 0o755, false, true); err == nil {
		t.Fatal("MkdirNode(out-of-root) succeeded, want a sandbox denial")
	}
	if err := env.UnlinkNode("missing.txt"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("UnlinkNode(missing) err = %v, want os.ErrNotExist", err)
	}
	if err := env.UnlinkNode("a/b/c"); !errors.Is(err, syscall.EISDIR) && !errors.Is(err, syscall.EPERM) {
		t.Fatalf("UnlinkNode(dir) err = %v, want EISDIR/EPERM", err)
	}
	if err := env.RmNode("a/b/c", false, false); !errors.Is(err, syscall.EISDIR) {
		t.Fatalf("RmNode(dir, non-recursive) err = %v, want EISDIR", err)
	}
	if err := env.RmNode("missing.txt", false, false); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("RmNode(missing, !force) err = %v, want os.ErrNotExist", err)
	}
	if err := env.RmNode("missing.txt", false, true); err != nil {
		t.Fatalf("RmNode(missing, force) err = %v, want nil", err)
	}
	if err := env.RmNode("a", true, false); err != nil {
		t.Fatalf("RmNode(a, recursive): %v", err)
	}
	if _, err := os.Stat(filepath.Join(worktree, "a")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a still exists after recursive RmNode")
	}
	if err := env.RenameNode("plain.txt", "missing/dest.txt"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("RenameNode(missing dst parent) err = %v, want os.ErrNotExist", err)
	}

	roEnv, _, roWorktree := confinedWriteEnv(t, false)
	writeTestFile(t, filepath.Join(roWorktree, "f.txt"), "x")
	roEnv.Sandbox.Git.ProtectedPaths = []string{filepath.Join(roWorktree, ".git", "config")}
	for name, err := range map[string]error{
		"WriteNodeFile":       roEnv.WriteNodeFile("new.txt", []byte("y"), 0o644, false, true),
		"AppendNodeFile":      roEnv.AppendNodeFile("f.txt", []byte("y"), 0o644, false, false),
		"MkdirNode":           roEnv.MkdirNode("d", 0o755, false, false),
		"UnlinkNode":          roEnv.UnlinkNode("f.txt"),
		"RmNode":              roEnv.RmNode("f.txt", false, true),
		"RmNodeProtected":     roEnv.RmNode(".git", true, false),
		"RenameNode":          roEnv.RenameNode("f.txt", "g.txt"),
		"RenameNodeProtected": roEnv.RenameNode("f.txt", ".git/config"),
	} {
		var denied *sandbox.DeniedError
		if !errors.As(err, &denied) || denied.ReasonKind != sandbox.DenialWritesDisabled {
			t.Fatalf("%s under read-only policy err = %v, want DenialWritesDisabled", name, err)
		}
	}
	if got, _ := os.ReadFile(filepath.Join(roWorktree, "f.txt")); string(got) != "x" {
		t.Fatalf("f.txt = %q, want the read-only policy to leave it untouched", got)
	}
}

// TestSandboxRenameAndRmProtectDescendants pins that directory rename and
// recursive rm refuse any subtree containing MaskedPaths or Git.ProtectedPaths
// BEFORE mutating or unlinking anything.
func TestSandboxRenameAndRmProtectDescendants(t *testing.T) {
	t.Parallel()
	env, _, worktree := confinedWriteEnv(t, true)
	gitDir := filepath.Join(worktree, ".git")
	gitHooks := filepath.Join(gitDir, "hooks")
	gitConfig := filepath.Join(gitDir, "config")
	secretsDir := filepath.Join(worktree, "secrets")
	secretFile := filepath.Join(secretsDir, "prod.env")
	siblingFile := filepath.Join(secretsDir, "a_sibling.txt")
	for _, d := range []string{gitHooks, secretsDir} {
		mkdirAll(t, d)
	}
	writeTestFile(t, gitConfig, "[core]\n")
	if err := os.WriteFile(secretFile, []byte("SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, siblingFile, "keep")
	env.Sandbox.Git.ProtectedPaths = []string{gitConfig, gitHooks}
	env.Sandbox.MaskedPaths = []string{secretFile}

	var denied *sandbox.DeniedError
	if err := env.RenameNode(".git", "evil_git"); !errors.As(err, &denied) || denied.ReasonKind != sandbox.DenialGitProtected {
		t.Fatalf("RenameNode(.git, evil_git) err = %v, want DenialGitProtected", err)
	}
	if err := env.RenameNode("secrets", "exposed"); !errors.As(err, &denied) || denied.ReasonKind != sandbox.DenialMasked {
		t.Fatalf("RenameNode(secrets, exposed) err = %v, want DenialMasked", err)
	}
	if err := env.RmNode("secrets", true, false); !errors.As(err, &denied) || denied.ReasonKind != sandbox.DenialMasked {
		t.Fatalf("RmNode(secrets, recursive) err = %v, want DenialMasked", err)
	}
	if _, err := os.Stat(siblingFile); err != nil {
		t.Fatalf("a_sibling.txt was unlinked despite refused recursive RmNode: %v", err)
	}
	if err := env.RmNode(".git", true, false); !errors.As(err, &denied) || denied.ReasonKind != sandbox.DenialGitProtected {
		t.Fatalf("RmNode(.git, recursive) err = %v, want DenialGitProtected", err)
	}
}

// TestPlainArmExclusiveWriteAndAppend pins the plain (unrestricted) arm of the
// NodeFileMutator surface, including FIFO non-blocking refusal and strict parents.
func TestPlainArmExclusiveWriteAndAppend(t *testing.T) {
	t.Parallel()
	worktree := t.TempDir()
	env := NewLocalExecutionEnvironment(worktree)

	if err := env.WriteNodeFile("missing/f.txt", []byte("one"), 0o644, false, false); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("WriteNodeFile(missing parent) err = %v, want os.ErrNotExist", err)
	}
	if err := env.WriteNodeFile("f.txt", []byte("one"), 0o644, true, true); err != nil {
		t.Fatalf("WriteNodeFile(fresh, exclusive): %v", err)
	}
	if err := env.WriteNodeFile("f.txt", []byte("two"), 0o644, false, true); !errors.Is(err, os.ErrExist) {
		t.Fatalf("WriteNodeFile(existing, exclusive) err = %v, want os.ErrExist", err)
	}
	if err := env.AppendNodeFile("f.txt", []byte("+tail"), 0o644, false, false); err != nil {
		t.Fatalf("AppendNodeFile: %v", err)
	}
	got, _ := os.ReadFile(filepath.Join(worktree, "f.txt"))
	if string(got) != "one+tail" {
		t.Fatalf("f.txt = %q, want one+tail", got)
	}
	if err := env.AppendNodeFile("f.txt", []byte("x"), 0o644, false, true); !errors.Is(err, os.ErrExist) {
		t.Fatalf("exclusive AppendNodeFile(existing) err = %v, want os.ErrExist", err)
	}

	fifoPath := filepath.Join(worktree, "plain-pipe")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- env.AppendNodeFile("plain-pipe", []byte("x"), 0o644, false, false) }()
	if err := testwait.Receive(t, "plain AppendNodeFile(fifo) to return", done); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("plain AppendNodeFile(fifo) err = %v, want EINVAL", err)
	}

	if err := env.MkdirNode("a/b", 0o755, false, false); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("MkdirNode(a/b, non-recursive) err = %v, want os.ErrNotExist", err)
	}
	if err := env.MkdirNode("a/b", 0o755, false, true); err != nil {
		t.Fatalf("MkdirNode(a/b, recursive): %v", err)
	}
	if fi, err := os.Stat(filepath.Join(worktree, "a", "b")); err != nil || !fi.IsDir() {
		t.Fatalf("a/b = %v (err=%v), want a created directory", fi, err)
	}
	if err := env.RmNode("a", true, false); err != nil {
		t.Fatalf("plain RmNode(a, recursive): %v", err)
	}
	if _, err := os.Stat(filepath.Join(worktree, "a")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("plain RmNode(a, recursive) left directory behind")
	}

	// Recursive MkdirNode with an explicit mode must leave an already-existing
	// directory's permissions untouched while applying the mode to a newly
	// created directory.
	existingDir := filepath.Join(worktree, "existing_dir")
	if err := os.Mkdir(existingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(existingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := env.MkdirNode("existing_dir", 0o700, true, true); err != nil {
		t.Fatalf("plain MkdirNode(existing_dir, 0700, recursive): %v", err)
	}
	if fi, err := os.Stat(existingDir); err != nil {
		t.Fatalf("stat existing_dir: %v", err)
	} else if got := fi.Mode().Perm(); got != 0o755 {
		t.Fatalf("existing_dir mode = %04o, want 0755 preserved", got)
	}
	if err := env.MkdirNode("fresh_dir/leaf", 0o700, true, true); err != nil {
		t.Fatalf("plain MkdirNode(fresh_dir/leaf, 0700, recursive): %v", err)
	}
	if fi, err := os.Stat(filepath.Join(worktree, "fresh_dir", "leaf")); err != nil {
		t.Fatalf("stat fresh_dir/leaf: %v", err)
	} else if got := fi.Mode().Perm(); got != 0o700 {
		t.Fatalf("fresh_dir/leaf mode = %04o, want 0700", got)
	}
}

// TestSandboxEnsureDirsPreservesDefaultPermUnderZeroUmask pins that
// write_file creating missing parent directories preserves its 0755 default
// mode even under umask 000, while recursive MkdirNode with default 0777
// creates with 0777 (masked only by umask).
func TestSandboxEnsureDirsPreservesDefaultPermUnderZeroUmask(t *testing.T) {
	oldUmask := syscall.Umask(0)
	defer syscall.Umask(oldUmask)

	env, _, worktree := confinedWriteEnv(t, true)

	if _, err := env.WriteFile("newparent/file.txt", "hello"); err != nil {
		t.Fatalf("WriteFile(newparent/file.txt): %v", err)
	}
	if fi, err := os.Stat(filepath.Join(worktree, "newparent")); err != nil {
		t.Fatalf("stat newparent: %v", err)
	} else if got := fi.Mode().Perm(); got != 0o755 {
		t.Fatalf("newparent mode under umask 000 = %04o, want 0755", got)
	}

	if err := env.MkdirNode("sub/leaf", 0o777, false, true); err != nil {
		t.Fatalf("MkdirNode(sub/leaf, 0777, recursive): %v", err)
	}
	for _, rel := range []string{"sub", filepath.Join("sub", "leaf")} {
		if fi, err := os.Stat(filepath.Join(worktree, rel)); err != nil {
			t.Fatalf("stat %s: %v", rel, err)
		} else if got := fi.Mode().Perm(); got != 0o777 {
			t.Fatalf("%s mode under umask 000 = %04o, want 0777", rel, got)
		}
	}
}

// resolvedTempBase is a test temp dir with its symlinks resolved, so it compares
// equal to the scratch paths minted under it. The macOS symlink mechanics live
// in testfs.CanonicalTempDir's doc.
func resolvedTempBase(t *testing.T) string {
	t.Helper()
	return testfs.CanonicalTempDir(t)
}

// killDetachedAtCleanup kills a detached command when the test ends and waits
// for it to be reaped.
func killDetachedAtCleanup(t *testing.T, started DetachedProcess) {
	t.Helper()
	t.Cleanup(func() {
		_ = syscall.Kill(started.PID, syscall.SIGKILL)
		select {
		case <-started.Done:
		case <-time.After(5 * time.Second):
			t.Error("detached command did not exit after SIGKILL")
		}
	})
}

// A session that swaps onto a clone of its environment (a worktree enter, exit
// or re-entry on resume) before minting any scratch must still mint its own
// named scratch there, not a disposable one.
func TestAdoptSessionScratchCarriesTheScratchName(t *testing.T) {
	base := resolvedTempBase(t)
	original := NewLocalExecutionEnvironment(t.TempDir())
	original.sandboxTmpBase = base
	original.SetScratchIdentity("ROOTY", "ROOTY")
	clone := original.WithWorkingDirectory(t.TempDir())
	clone.AdoptSessionScratch(original)
	if _, err := clone.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = clone.EndSessionScratch() })
	if got, want := filepath.Clean(clone.SessionScratchDir()), sandbox.SessionScratchDirPath(base, "ROOTY", "ROOTY"); got != want {
		t.Errorf("scratch after the swap = %q, want the session's named %q", got, want)
	}
}

// A resume reopens the session's named scratch inside EnableSandbox. When the
// wrapper then cannot be built, the scratch still belongs to the session: it is
// released and kept, never removed.
func TestFailedEnableSandboxKeepsANamedScratch(t *testing.T) {
	base := resolvedTempBase(t)
	home, lane := t.TempDir(), t.TempDir()
	env := NewLocalExecutionEnvironment(lane)
	env.sandboxTmpBase = base
	env.SetScratchIdentity("ROOTZ", "ROOTZ")
	scratch := sandbox.SessionScratchDirPath(base, "ROOTZ", "ROOTZ")
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scratch, "notes.md"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	net := true
	noBinary := sandbox.HostFacts{OS: "linux", Home: home, BwrapCapable: true}
	rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite, Network: &net}, noBinary, lane)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if err := env.EnableSandbox(&rp); err == nil {
		t.Fatal("EnableSandbox with no backend binary must fail")
	}
	if _, err := os.Stat(filepath.Join(scratch, "notes.md")); err != nil {
		t.Errorf("the failed EnableSandbox removed the session's named scratch: %v", err)
	}
	reopened, err := sandbox.OpenSessionScratch(base, "ROOTZ", "ROOTZ")
	if err != nil {
		t.Fatalf("the failed EnableSandbox left the scratch's lease held: %v", err)
	}
	_ = reopened.Retain()
}

// sessionShapes are the ways a session's environment is provisioned: a nil
// policy leaves it unsandboxed.
var sessionShapes = []struct {
	name   string
	policy func(t *testing.T, home, lane string) *sandbox.ResolvedPolicy
}{
	{"unsandboxed", func(*testing.T, string, string) *sandbox.ResolvedPolicy { return nil }},
	{"write-blocked", func(*testing.T, string, string) *sandbox.ResolvedPolicy {
		return &sandbox.ResolvedPolicy{Mode: sandbox.ModeOff, WriteBlocked: true}
	}},
	{"sandboxed", func(t *testing.T, home, lane string) *sandbox.ResolvedPolicy {
		return resolvedAt(t, home, lane, sandbox.ModeWorkspaceWrite)
	}},
}

// namedSessionEnv builds an environment for session sessionID in rootID's tree,
// provisioned as policy says, with its scratch under base.
func namedSessionEnv(t *testing.T, base, lane, rootID, sessionID string, policy *sandbox.ResolvedPolicy) *LocalExecutionEnvironment {
	t.Helper()
	env := NewLocalExecutionEnvironment(lane)
	env.sandboxTmpBase = base
	env.SetScratchIdentity(rootID, sessionID)
	if policy != nil {
		if err := env.EnableSandbox(policy); err != nil {
			t.Fatalf("EnableSandbox: %v", err)
		}
	}
	// Building a command's environment is what provisions an unsandboxed session.
	_ = env.commandEnvironment(nil)
	return env
}

// Scratch is <base>/evener-<uid>/scratch/<root>/<session> and temp is
// <base>/evener-<uid>/tmp/<session>, sandboxed or not.
func TestSessionDirsMatchAcrossSandboxModes(t *testing.T) {
	requireSessionTmpPlatform(t)
	base := resolvedTempBase(t)
	world := canonicalWorldTemp(t)
	wantScratch := sandbox.SessionScratchDirPath(base, "ROOT", "S1")
	wantTmp := filepath.Join(sandbox.UserTempDir(world), "tmp", "S1")
	for _, shape := range sessionShapes {
		t.Run(shape.name, func(t *testing.T) {
			home, lane := t.TempDir(), t.TempDir()
			env := namedSessionEnv(t, base, lane, "ROOT", "S1", shape.policy(t, home, lane))
			t.Cleanup(func() { _ = env.DisposeSessionScratch() })

			var scratch, tmp string
			if env.Wrapper != nil {
				scratch, tmp = env.Wrapper.ScratchDir(), env.Wrapper.TmpDir()
			} else {
				vars := envToMap(env.commandEnvironment(nil))
				scratch, tmp = vars["EVENER_SCRATCH_DIR"], vars["TMPDIR"]
			}
			if scratch != wantScratch || env.SessionScratchDir() != wantScratch {
				t.Errorf("scratch = %q (reported %q), want %q", scratch, env.SessionScratchDir(), wantScratch)
			}
			if tmp != wantTmp {
				t.Errorf("temp = %q, want %q", tmp, wantTmp)
			}
		})
	}
}

// A session's named scratch outlives its end (it goes when the hub archives the
// session) and is reopened on resume; its temp directory, redirected tool caches
// and all, goes with the session.
func TestEndSessionScratchKeepsScratchDropsTemp(t *testing.T) {
	requireSessionTmpPlatform(t)
	for _, shape := range sessionShapes {
		t.Run(shape.name, func(t *testing.T) {
			base := resolvedTempBase(t)
			world := canonicalWorldTemp(t)
			home, lane := t.TempDir(), t.TempDir()
			env := namedSessionEnv(t, base, lane, "ROOTX", "ROOTX", shape.policy(t, home, lane))
			scratch := sandbox.SessionScratchDirPath(base, "ROOTX", "ROOTX")
			tmp := filepath.Join(sandbox.UserTempDir(world), "tmp", "ROOTX")
			cached := filepath.Join(tmp, ".evener-cache", "gocache", "x")
			if err := os.MkdirAll(filepath.Dir(cached), 0o700); err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{filepath.Join(scratch, "notes.md"), filepath.Join(tmp, "f"), cached} {
				if err := os.WriteFile(path, []byte("x"), 0o400); err != nil {
					t.Fatal(err)
				}
			}
			// The Go module cache is read-only, directories included.
			if err := os.Chmod(filepath.Dir(cached), 0o500); err != nil {
				t.Fatal(err)
			}

			if err := env.EndSessionScratch(); err != nil {
				t.Fatalf("EndSessionScratch: %v", err)
			}
			if _, err := os.Stat(filepath.Join(scratch, "notes.md")); err != nil {
				t.Errorf("the session end removed the named scratch's file: %v", err)
			}
			if _, err := os.Lstat(tmp); !os.IsNotExist(err) {
				t.Errorf("the session end kept the temp directory: %v", err)
			}

			next := namedSessionEnv(t, base, lane, "ROOTX", "ROOTX", shape.policy(t, home, lane))
			t.Cleanup(func() { _ = next.DisposeSessionScratch() })
			if got := next.SessionScratchDir(); got != scratch {
				t.Errorf("resumed scratch = %q, want the same %q", got, scratch)
			}
		})
	}
}

// A re-rooted clone of a sandboxed environment shares its directories and owns
// neither; a session that swaps onto it takes ownership of both with it.
func TestSandboxedTempFollowsTheSwap(t *testing.T) {
	requireSessionTmpPlatform(t)
	base := resolvedTempBase(t)
	canonicalWorldTemp(t)
	home, lane := t.TempDir(), t.TempDir()
	original := namedSessionEnv(t, base, lane, "ROOTW", "ROOTW", resolvedAt(t, home, lane, sandbox.ModeWorkspaceWrite))
	t.Cleanup(func() { _ = original.DisposeSessionScratch() })
	tmp := original.Wrapper.TmpDir()
	cloneAt := func() *LocalExecutionEnvironment {
		dir, err := os.MkdirTemp(lane, "clone")
		if err != nil {
			t.Fatal(err)
		}
		clone := original.WithWorkingDirectory(dir)
		if clone.Wrapper == nil || clone.Wrapper.TmpDir() != tmp {
			t.Fatalf("a re-rooted clone must share the temp directory %q", tmp)
		}
		return clone
	}

	bystander := cloneAt()
	if err := bystander.DisposeSessionScratch(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(tmp); err != nil {
		t.Fatalf("disposing a clone removed its parent's temp directory: %v", err)
	}

	clone := cloneAt()
	t.Cleanup(func() { _ = clone.DisposeSessionScratch() })
	clone.AdoptSessionScratch(original)
	if err := original.DisposeSessionScratch(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(tmp); err != nil {
		t.Fatalf("the original's disposal removed the directory it handed over: %v", err)
	}
	if err := clone.DisposeSessionScratch(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(tmp); !os.IsNotExist(err) {
		t.Errorf("the clone's disposal left the directory: %v", err)
	}
}

// An environment that could not make a temp directory exports the one it is
// handed later.
func TestAnAdoptedTempDirIsExportedAfterAFailure(t *testing.T) {
	requireSessionTmpPlatform(t)
	env := NewLocalExecutionEnvironment(t.TempDir())
	restore := sandbox.SetWorldTempBasesForTesting(nil)
	failed := env.ownedTmpDir()
	restore()
	if failed != "" {
		t.Fatalf("temp directory with no base to hold it = %q", failed)
	}
	worldTempForTest(t)
	other := NewLocalExecutionEnvironment(t.TempDir())
	want := other.ownedTmpDir()
	env.AdoptSessionScratch(other)
	t.Cleanup(func() { _ = env.DisposeSessionScratch() })
	if got := envToMap(env.commandEnvironment(nil))["TMPDIR"]; want == "" || got != want {
		t.Errorf("TMPDIR = %q, want the adopted directory %q", got, want)
	}
}

// An enforced sandbox needs both directories and keeps neither when it cannot
// have both. A write-blocked environment with no kernel wrapper takes whichever
// it can get.
func TestSandboxNeedsBothDirectories(t *testing.T) {
	requireSessionTmpPlatform(t)
	enforced := func(t *testing.T, env *LocalExecutionEnvironment) error {
		return env.EnableSandbox(resolvedAt(t, t.TempDir(), env.RootDir, sandbox.ModeWorkspaceWrite))
	}
	writeBlocked := &sandbox.ResolvedPolicy{Mode: sandbox.ModeOff, WriteBlocked: true}

	t.Run("no temp", func(t *testing.T) {
		t.Cleanup(sandbox.SetWorldTempBasesForTesting(nil))
		base := resolvedTempBase(t)
		env := NewLocalExecutionEnvironment(t.TempDir())
		env.sandboxTmpBase = base
		if err := enforced(t, env); err == nil {
			t.Fatal("an enforced sandbox with no temp directory must fail")
		}
		if env.Sandbox != nil || env.Wrapper != nil {
			t.Error("a failed EnableSandbox left the environment half sandboxed")
		}
		left, err := os.ReadDir(filepath.Join(sandbox.UserTempDir(base), "disposable"))
		if err != nil || len(left) != 0 {
			t.Errorf("a failed EnableSandbox left scratch behind: %v %v", left, err)
		}
		if err := env.EnableSandbox(writeBlocked); err != nil {
			t.Fatalf("write-blocked: %v", err)
		}
		t.Cleanup(func() { _ = env.DisposeSessionScratch() })
		if env.SessionScratchDir() == "" {
			t.Error("a write-blocked environment with no temp directory lost its scratch too")
		}
	})

	t.Run("no scratch", func(t *testing.T) {
		world := canonicalWorldTemp(t)
		env := NewLocalExecutionEnvironment(t.TempDir())
		env.sandboxTmpBase = world
		if err := os.Mkdir(sandbox.UserTempDir(world), 0o711); err != nil {
			t.Fatal(err)
		}
		for _, tree := range []string{"scratch", "disposable"} {
			if err := os.WriteFile(filepath.Join(sandbox.UserTempDir(world), tree), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := enforced(t, env); err == nil {
			t.Fatal("an enforced sandbox with no scratch must fail")
		}
		if left, _ := os.ReadDir(filepath.Join(sandbox.UserTempDir(world), "tmp")); len(left) != 0 {
			t.Errorf("a failed EnableSandbox left a temp directory behind: %v", left)
		}
		if err := env.EnableSandbox(writeBlocked); err != nil {
			t.Fatalf("write-blocked: %v", err)
		}
		t.Cleanup(func() { _ = env.DisposeSessionScratch() })
		tmp := envToMap(env.commandEnvironment(nil))["TMPDIR"]
		if !strings.HasPrefix(tmp, sandbox.UserTempDir(world)) {
			t.Errorf("a write-blocked environment with no scratch lost its temp directory too: TMPDIR = %q", tmp)
		}
	})
}

func TestEndSessionScratchRemovesADisposableScratch(t *testing.T) {
	env := NewLocalExecutionEnvironment(t.TempDir())
	if _, err := env.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatal(err)
	}
	scratch := env.SessionScratchDir()
	if err := env.EndSessionScratch(); err != nil {
		t.Fatalf("EndSessionScratch: %v", err)
	}
	if _, err := os.Lstat(scratch); !os.IsNotExist(err) {
		t.Errorf("a scratch with no session identity survived the end: %v", err)
	}
}

func TestDisposeSessionScratchRemovesScratchAndTmp(t *testing.T) {
	env := NewLocalExecutionEnvironment(t.TempDir())
	if _, err := env.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatal(err)
	}
	scratch, tmp := env.unsandboxedScratchDir(), env.ownedTmpDir()
	if scratch == "" || tmp == "" {
		t.Fatalf("no scratch/tmp minted: %q %q", scratch, tmp)
	}
	if err := env.DisposeSessionScratch(); err != nil {
		t.Fatalf("DisposeSessionScratch: %v", err)
	}
	for _, dir := range []string{scratch, tmp} {
		if _, err := os.Lstat(dir); !os.IsNotExist(err) {
			t.Errorf("%s still present: %v", dir, err)
		}
	}
}

func TestDisposeSessionScratchKeepsADetachedCommandsTmp(t *testing.T) {
	env := NewLocalExecutionEnvironment(t.TempDir())
	if !env.DetachSupported() {
		t.Skip("detach unsupported here")
	}
	started, err := env.DetachCommand(context.Background(), "sleep 30", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	killDetachedAtCleanup(t, started)
	scratch, tmp := env.unsandboxedScratchDir(), env.ownedTmpDir()
	if scratch == "" || tmp == "" {
		t.Fatalf("no scratch/tmp minted: %q %q", scratch, tmp)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	if err := env.DisposeSessionScratch(); err != nil {
		t.Fatalf("DisposeSessionScratch: %v", err)
	}
	if _, err := os.Stat(tmp); err != nil {
		t.Errorf("detached command's TMPDIR %s removed: %v", tmp, err)
	}
	if _, err := os.Lstat(scratch); !os.IsNotExist(err) {
		t.Errorf("session scratch %s kept: %v", scratch, err)
	}
}

// TestDetachedCommandFromAConfinedEnvKeepsItsTMPDIR: a detached command
// outlives the session, so the temp directory it was given must survive the
// disposal that takes the session's scratch.
func TestDetachedCommandFromAConfinedEnvKeepsItsTMPDIR(t *testing.T) {
	env := NewLocalExecutionEnvironment(t.TempDir())
	if err := env.EnableSandbox(&sandbox.ResolvedPolicy{Mode: sandbox.ModeOff, WriteBlocked: true}); err != nil {
		t.Fatalf("EnableSandbox: %v", err)
	}
	if !env.DetachSupported() {
		t.Skip("detach unsupported here")
	}
	out := filepath.Join(t.TempDir(), "tmpdir.txt")
	started, err := env.DetachCommand(context.Background(), `printf %s "$TMPDIR" > `+out+`.part && mv `+out+`.part `+out+` && sleep 30`, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	killDetachedAtCleanup(t, started)
	data := awaitFileContent(t, out)
	tmpdir := string(data)
	if tmpdir == "" {
		t.Fatal("the detached command ran with no TMPDIR")
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpdir) })
	if err := env.DisposeSessionScratch(); err != nil {
		t.Fatalf("DisposeSessionScratch: %v", err)
	}
	if _, err := os.Stat(tmpdir); err != nil {
		t.Errorf("the detached command's TMPDIR %s was removed with the session's scratch: %v", tmpdir, err)
	}
}

func TestDetachedCommandHasNoScratchDirVar(t *testing.T) {
	env := NewLocalExecutionEnvironment(t.TempDir())
	if !env.DetachSupported() {
		t.Skip("detach unsupported here")
	}
	out := filepath.Join(t.TempDir(), "env.txt")
	if _, err := env.DetachCommand(context.Background(), "env > "+out+".part && mv "+out+".part "+out, "", nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.DisposeSessionScratch() })
	data := awaitFileContent(t, out)
	if strings.Contains(string(data), "EVENER_SCRATCH_DIR=") {
		t.Error("a detached command's environment names EVENER_SCRATCH_DIR, which is deleted when the session ends")
	}
	if !strings.Contains(string(data), "TMPDIR=") {
		t.Error("a detached command's environment lost TMPDIR")
	}
}

// A session that swaps onto a clone keeps the TMPDIR its commands already use,
// so what they cached there stays warm and one directory serves the session. The
// clone owns it from then on: ending the original leaves it, ending the clone
// removes it.
func TestAdoptSessionScratchMovesTheTempDir(t *testing.T) {
	original := NewLocalExecutionEnvironment(t.TempDir())
	t.Cleanup(func() { _ = original.DisposeSessionScratch() })
	tmp := original.ownedTmpDir()
	if tmp == "" {
		t.Fatal("no TMPDIR directory minted")
	}
	clone := original.WithWorkingDirectory(t.TempDir())
	t.Cleanup(func() { _ = clone.DisposeSessionScratch() })

	clone.AdoptSessionScratch(original)

	if got := clone.ownedTmpDir(); got != tmp {
		t.Errorf("TMPDIR after the swap = %q, want the original's %q", got, tmp)
	}
	if err := original.DisposeSessionScratch(); err != nil {
		t.Fatalf("dispose the original: %v", err)
	}
	if _, err := os.Stat(tmp); err != nil {
		t.Errorf("the original's disposal removed the directory it handed over: %v", err)
	}
	if err := clone.DisposeSessionScratch(); err != nil {
		t.Fatalf("dispose the clone: %v", err)
	}
	if _, err := os.Lstat(tmp); !os.IsNotExist(err) {
		t.Errorf("the clone's disposal left the directory: %v", err)
	}
}

// A child sharing the launch environment mints a temp directory there while the
// session is away on a clone. Coming back must not change the child's TMPDIR or
// remove the one the session's own running commands use, repeated trips must not
// accumulate directories, and the environment's end removes both.
func TestAdoptSessionScratchKeepsBothTempDirsInUse(t *testing.T) {
	launch := NewLocalExecutionEnvironment(t.TempDir())
	t.Cleanup(func() { _ = launch.DisposeSessionScratch() })
	sessionTmp := launch.ownedTmpDir()
	var childTmp string
	for trip := range 3 {
		clone := launch.WithWorkingDirectory(t.TempDir())
		t.Cleanup(func() { _ = clone.DisposeSessionScratch() })
		clone.AdoptSessionScratch(launch)
		if got := clone.ownedTmpDir(); got != sessionTmp {
			t.Fatalf("trip %d: the session's TMPDIR = %q, want %q", trip, got, sessionTmp)
		}
		got := launch.ownedTmpDir()
		if trip == 0 {
			childTmp = got
			if childTmp == "" || childTmp == sessionTmp {
				t.Fatalf("the child's TMPDIR = %q, want one beside the session's %q", childTmp, sessionTmp)
			}
		}
		if got != childTmp {
			t.Fatalf("trip %d: the child's TMPDIR = %q, want %q", trip, got, childTmp)
		}
		launch.AdoptSessionScratch(clone)
		if got := launch.ownedTmpDir(); got != childTmp {
			t.Fatalf("trip %d: the return changed the child's TMPDIR to %q, want %q", trip, got, childTmp)
		}
		if err := clone.DisposeSessionScratch(); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(sessionTmp); err != nil {
			t.Fatalf("trip %d: the session's TMPDIR went with the clone: %v", trip, err)
		}
	}
	if err := launch.DisposeSessionScratch(); err != nil {
		t.Fatalf("DisposeSessionScratch: %v", err)
	}
	for _, dir := range []string{sessionTmp, childTmp} {
		if _, err := os.Lstat(dir); !os.IsNotExist(err) {
			t.Errorf("%s survived the session's end: %v", dir, err)
		}
	}
}

// A detached command keeps its TMPDIR however many times the session swaps
// environments before it ends.
func TestAdoptedTempDirKeepsADetachedCommandsTmp(t *testing.T) {
	original := NewLocalExecutionEnvironment(t.TempDir())
	if !original.DetachSupported() {
		t.Skip("detach unsupported here")
	}
	started, err := original.DetachCommand(context.Background(), "sleep 30", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	killDetachedAtCleanup(t, started)
	tmp := original.ownedTmpDir()
	if tmp == "" {
		t.Fatal("no TMPDIR directory minted")
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	clone := original.WithWorkingDirectory(t.TempDir())
	clone.AdoptSessionScratch(original)
	if got := clone.ownedTmpDir(); got != tmp {
		t.Errorf("TMPDIR after the swap = %q, want the original's %q", got, tmp)
	}
	for _, env := range []*LocalExecutionEnvironment{original, clone} {
		if err := env.DisposeSessionScratch(); err != nil {
			t.Fatalf("DisposeSessionScratch: %v", err)
		}
	}
	if _, err := os.Stat(tmp); err != nil {
		t.Errorf("detached command's TMPDIR %s removed: %v", tmp, err)
	}
}

// A temp dir inside a git checkout, for scratch, for temp, or because /tmp is
// itself in one, leaves the checkout's status as it was. The session still gets
// both directories there, and outside a checkout nothing is added.
func TestSessionDirsInACheckoutStayOutOfItsStatus(t *testing.T) {
	requireSessionTmpPlatform(t)
	shapes := map[string]func(t *testing.T, home, lane string) *sandbox.ResolvedPolicy{
		"unsandboxed": sessionShapes[0].policy,
		"sandboxed": func(t *testing.T, home, lane string) *sandbox.ResolvedPolicy {
			return resolvedAt(t, home, lane, sandbox.ModeReadOnly)
		},
	}
	for name, policy := range shapes {
		for _, inCheckout := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/checkout=%v", name, inCheckout), func(t *testing.T) {
				home, checkout := resolvedTempBase(t), resolvedTempBase(t)
				if inCheckout {
					gittest.Run(t, checkout, "init", "-q")
				}
				base := openTempBase(t, filepath.Join(checkout, "tmp"))
				t.Setenv("TMPDIR", base)
				t.Cleanup(sandbox.SetWorldTempBasesForTesting([]string{base}))
				env := namedSessionEnv(t, "", checkout, "ROOT", "S1", policy(t, home, checkout))
				t.Cleanup(func() { _ = env.DisposeSessionScratch() })
				scratch := env.SessionScratchDir()
				if scratch != sandbox.SessionScratchDirPath(base, "ROOT", "S1") {
					t.Fatalf("scratch = %q, want it in %q", scratch, base)
				}
				tmp := filepath.Join(sandbox.UserTempDir(base), "tmp", "S1")
				for _, dir := range []string{scratch, tmp} {
					if err := os.WriteFile(filepath.Join(dir, "notes"), nil, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if inCheckout {
					if status := gittest.Run(t, checkout, "status", "--porcelain", "--untracked-files=all"); status != "" {
						t.Errorf("the session changed the checkout's status:\n%s", status)
					}
				} else if _, err := os.Lstat(filepath.Join(sandbox.UserTempDir(base), ".gitignore")); err == nil {
					t.Error("an ignore file was written outside any checkout")
				}
			})
		}
	}
}

// A search in a session's own directories finds what is there, whichever
// checkout the temp directory lies in.
func TestSearchFindsFilesInSessionDirsInACheckout(t *testing.T) {
	requireSessionTmpPlatform(t)
	for _, engine := range []string{"rg", "native"} {
		t.Run(engine, func(t *testing.T) {
			checkout := resolvedTempBase(t)
			gittest.Run(t, checkout, "init", "-q")
			base := openTempBase(t, filepath.Join(checkout, "tmp"))
			t.Setenv("TMPDIR", base)
			t.Cleanup(sandbox.SetWorldTempBasesForTesting([]string{base}))
			env := namedSessionEnv(t, "", checkout, "ROOT", "S1", nil)
			t.Cleanup(func() { _ = env.DisposeSessionScratch() })
			scratch := env.SessionScratchDir()
			if engine == "native" {
				t.Setenv("PATH", t.TempDir())
			} else if _, err := env.findExecutable("rg"); err != nil {
				t.Skip("no ripgrep on this host")
			}
			for _, dir := range []string{scratch, filepath.Join(sandbox.UserTempDir(base), "tmp", "S1")} {
				if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("needle\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if out, err := env.Grep(context.Background(), "needle", dir, "", false, 10, "content"); err != nil || !strings.Contains(out, "needle") {
					t.Errorf("grep in %s: %q, %v", dir, out, err)
				}
				if found, err := env.Glob(context.Background(), "*.txt", dir); err != nil || len(found) != 1 {
					t.Errorf("glob in %s: %v, %v", dir, found, err)
				}
			}
		})
	}
}

// TestCleanupReleasesUnsandboxedScratchLease is the leak regression from the
// task-1 review: off/unsandboxed is the DEFAULT sandbox mode, and
// session_lifecycle.go calls Cleanup() on every session close, so if Cleanup
// never released the unsandboxedScratch lease, a long-running `evener serve`
// daemon would hold one open file descriptor (the lease flock) per session
// for the rest of the process's life — sweepCrashedSessionScratch can only
// reclaim a lease that is currently acquirable. Verified at the OS level: a
// fresh flock attempt on the SAME lease file must succeed immediately after
// Cleanup(), proving the held lock was actually released, not merely that no
// error was returned.
func TestCleanupReleasesUnsandboxedScratchLease(t *testing.T) {
	worktree := t.TempDir()
	env := NewLocalExecutionEnvironment(worktree)
	scratch := env.unsandboxedScratchDir()
	if scratch == "" {
		t.Fatal("unsandboxedScratchDir provisioning failed")
	}

	env.Cleanup()

	if scratchLeaseHeld(t, scratch) {
		t.Fatal("lease still held after Cleanup (leak)")
	}
}

// scratchLeaseHeld reports whether a live owner still holds dir's scratch lease
// by trying the real OS-level lock: there is no exported way to introspect
// lease state. ".evener-session.lock" mirrors sandbox.SessionScratch's lease
// filename convention (agent/sandbox/session_scratch.go).
func scratchLeaseHeld(t *testing.T, dir string) bool {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(dir, ".evener-session.lock"), os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("open scratch lease in %s: %v", dir, err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return true
		}
		t.Fatalf("probe scratch lease in %s: %v", dir, err)
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}

// A session's teardown hands its scratch to the human: the leases go, the
// directories stay. An env can hold two — the one EnableSandbox provisioned and
// the one an unsandboxed spawn minted — and a teardown that runs neither
// Cleanup (a child whose process table belongs to its parent) nor a disposal
// has to release both together, or the one it misses is held for the rest of
// the daemon's uptime.
func TestRetainSessionScratchReleasesBothLeasesAndKeepsBothDirs(t *testing.T) {
	env := NewLocalExecutionEnvironment(t.TempDir())
	t.Cleanup(func() { env.Cleanup(); env.DisposeSessionScratch() })

	_ = env.commandEnvironment(nil)
	unsandboxed := env.SessionScratchDir()
	if unsandboxed == "" {
		t.Fatal("an unsandboxed env minted no session scratch, so there is nothing to retain")
	}
	if err := env.EnableSandbox(&sandbox.ResolvedPolicy{Mode: sandbox.ModeOff, WriteBlocked: true}); err != nil {
		t.Fatalf("EnableSandbox: %v", err)
	}
	owned := env.SessionScratchDir()
	if owned == "" || owned == unsandboxed {
		t.Fatalf("owned scratch = %q, want one of its own beside the unsandboxed %q", owned, unsandboxed)
	}
	dirs := map[string]string{"unsandboxed": unsandboxed, "owned": owned}
	for name, dir := range dirs {
		if !scratchLeaseHeld(t, dir) {
			t.Fatalf("%s scratch %s lease is not held before the retain", name, dir)
		}
	}

	env.RetainSessionScratch()

	for name, dir := range dirs {
		if _, err := os.Stat(dir); err != nil {
			t.Errorf("%s scratch %s did not survive the retain: %v", name, dir, err)
		}
		if scratchLeaseHeld(t, dir) {
			t.Errorf("%s scratch %s lease is still held after the retain", name, dir)
		}
	}
}

// A session that swaps its environment for a re-rooted clone (a worktree
// re-entry on resume) keeps working in the scratch its original environment
// provisioned: the clone's re-rooted kernel wrapper carries the same session
// tmp, and an unsandboxed clone exports whatever it is handed. Ownership has to
// follow the swap — exactly one environment owns each scratch, and it must be
// the one the session's teardown reaches — or the original's leases are held
// for the rest of the daemon's uptime while the clone's teardown releases
// nothing.
func TestAdoptSessionScratchMovesBothKindsToTheClone(t *testing.T) {
	original := NewLocalExecutionEnvironment(t.TempDir())
	t.Cleanup(func() { original.Cleanup(); original.DisposeSessionScratch() })
	_ = original.commandEnvironment(nil)
	unsandboxed := original.SessionScratchDir()
	if unsandboxed == "" {
		t.Fatal("an unsandboxed env minted no session scratch, so there is nothing to adopt")
	}
	if err := original.EnableSandbox(&sandbox.ResolvedPolicy{Mode: sandbox.ModeOff, WriteBlocked: true}); err != nil {
		t.Fatalf("EnableSandbox: %v", err)
	}
	owned := original.SessionScratchDir()
	if owned == "" || owned == unsandboxed {
		t.Fatalf("owned scratch = %q, want one of its own beside the unsandboxed %q", owned, unsandboxed)
	}
	dirs := map[string]string{"unsandboxed": unsandboxed, "owned": owned}
	clone := original.WithWorkingDirectory(t.TempDir())
	t.Cleanup(func() { _ = clone.DisposeSessionScratch() })
	if got := clone.SessionScratchDir(); got != "" {
		t.Fatalf("a fresh clone reports scratch %q, want none of its own", got)
	}

	clone.AdoptSessionScratch(original)

	if got := clone.SessionScratchDir(); got != owned {
		t.Errorf("clone scratch = %q after the adoption, want the original's owned %q", got, owned)
	}
	// The original owns neither any more: disposing it drops nothing, and the
	// leases stay held (by the clone now).
	_ = original.DisposeSessionScratch()
	for name, dir := range dirs {
		if _, err := os.Stat(dir); err != nil {
			t.Errorf("%s scratch %s went with the original's disposal: %v", name, dir, err)
		}
		if !scratchLeaseHeld(t, dir) {
			t.Errorf("%s scratch %s lease was released by the original's disposal", name, dir)
		}
	}
	// The clone owns both: disposing it drops both, leases included.
	_ = clone.DisposeSessionScratch()
	for name, dir := range dirs {
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s scratch %s survived the clone's disposal: stat err = %v", name, dir, err)
		}
	}
}

// An environment that already owns a scratch of a kind keeps it: live commands
// on that environment may be using it (a child sharing the environment minted
// it while the session was away on a clone), so the target's path stays stable
// and the incoming one is retained instead — lease released, directory kept
// for the handoff. Both kinds follow the rule.
func TestAdoptSessionScratchKeepsWhatTheTargetOwnsAndRetainsTheIncoming(t *testing.T) {
	original := NewLocalExecutionEnvironment(t.TempDir())
	t.Cleanup(func() { original.Cleanup(); original.DisposeSessionScratch() })
	_ = original.commandEnvironment(nil)
	firstUnsandboxed := original.SessionScratchDir()
	if err := original.EnableSandbox(&sandbox.ResolvedPolicy{Mode: sandbox.ModeOff, WriteBlocked: true}); err != nil {
		t.Fatalf("EnableSandbox: %v", err)
	}
	firstOwned := original.SessionScratchDir()
	if firstUnsandboxed == "" || firstOwned == "" || firstUnsandboxed == firstOwned {
		t.Fatalf("original scratch = unsandboxed %q, owned %q, want two distinct dirs", firstUnsandboxed, firstOwned)
	}
	clone := original.WithWorkingDirectory(t.TempDir())
	t.Cleanup(func() { _ = clone.DisposeSessionScratch() })
	clone.AdoptSessionScratch(original)

	// The original mints both kinds afresh while the clone holds the first pair.
	_ = original.commandEnvironment(nil)
	secondUnsandboxed := original.SessionScratchDir()
	if err := original.EnableSandbox(&sandbox.ResolvedPolicy{Mode: sandbox.ModeOff, WriteBlocked: true}); err != nil {
		t.Fatalf("EnableSandbox again: %v", err)
	}
	secondOwned := original.SessionScratchDir()
	if secondUnsandboxed == "" || secondOwned == "" || secondUnsandboxed == firstUnsandboxed || secondOwned == firstOwned {
		t.Fatalf("original minted unsandboxed %q, owned %q after the move; want fresh dirs beside %q and %q", secondUnsandboxed, secondOwned, firstUnsandboxed, firstOwned)
	}

	original.AdoptSessionScratch(clone)

	if got := original.SessionScratchDir(); got != secondOwned {
		t.Errorf("original scratch after the move back = %q, want the one it already owned %q", got, secondOwned)
	}
	for name, dir := range map[string]string{"unsandboxed": firstUnsandboxed, "owned": firstOwned} {
		if _, err := os.Stat(dir); err != nil {
			t.Errorf("incoming %s scratch %s was not kept: %v", name, dir, err)
		}
		if scratchLeaseHeld(t, dir) {
			t.Errorf("incoming %s scratch %s lease is still held: it was neither adopted nor retained", name, dir)
		}
	}
	for name, dir := range map[string]string{"unsandboxed": secondUnsandboxed, "owned": secondOwned} {
		if !scratchLeaseHeld(t, dir) {
			t.Errorf("the original's own %s scratch %s lease was released by the move back", name, dir)
		}
	}
	// The clone owns nothing any more: disposing it drops neither pair.
	_ = clone.DisposeSessionScratch()
	for _, dir := range []string{firstUnsandboxed, firstOwned, secondUnsandboxed, secondOwned} {
		if _, err := os.Stat(dir); err != nil {
			t.Errorf("the clone's disposal after the move back removed %s: %v", dir, err)
		}
	}
	for _, dir := range []string{firstUnsandboxed, firstOwned} {
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
	}
}

// passThroughBwrap writes a stand-in bwrap that drops every flag up to the "--"
// before the command and runs the command, so a test can observe whether a
// sandboxed command was spawned without a host that can namespace.
func passThroughBwrap(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "bwrap")
	script := "#!/bin/sh\nwhile [ \"$#\" -gt 0 ] && [ \"$1\" != \"--\" ]; do shift; done\nshift\nexec \"$@\"\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// unconfirmedSandboxEnv is a workspace-write env on a Linux host whose bwrap
// user-namespace check answers from outcomes, one per recheck.
func unconfirmedSandboxEnv(t *testing.T, outcomes ...sandbox.CheckOutcome) *LocalExecutionEnvironment {
	t.Helper()
	worktree := t.TempDir()
	runs := 0
	recheck := sandbox.NewBackendRecheck(func() sandbox.CheckOutcome {
		outcome := outcomes[min(runs, len(outcomes)-1)]
		runs++
		return outcome
	})
	host := sandbox.HostFacts{OS: "linux", Home: t.TempDir(), BwrapPath: passThroughBwrap(t), BwrapRecheck: recheck}
	rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite}, host, worktree)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	env := NewLocalExecutionEnvironment(worktree)
	t.Cleanup(func() { env.Cleanup(); env.DisposeSandboxScratch() })
	if err := env.EnableSandbox(&rp); err != nil {
		t.Fatalf("EnableSandbox: %v", err)
	}
	return env
}

func refusalKind(t *testing.T, err error) sandbox.RefusalKind {
	t.Helper()
	var refusal *sandbox.RefusalError
	if !errors.As(err, &refusal) {
		t.Fatalf("want a sandbox refusal, got %v", err)
	}
	return refusal.Kind
}

func TestUnconfirmedSandboxRunsCommandsOnceTheCheckPasses(t *testing.T) {
	t.Parallel()
	env := unconfirmedSandboxEnv(t, sandbox.CheckInconclusive, sandbox.CheckPassed)
	marker := filepath.Join(env.WorkingDirectory(), "ran")
	command := "echo ran > " + marker

	_, err := env.ExecCommand(context.Background(), command, 10_000, "", nil)
	if refusalKind(t, err) != sandbox.RefusalUnconfirmed {
		t.Fatalf("an unanswered check must refuse the command as retryable, got %v", err)
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("a refused command must not run, marker stat: %v", statErr)
	}

	result, err := env.ExecCommand(context.Background(), command, 10_000, "", nil)
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("the retry after the check passed must run: exit=%d err=%v", result.ExitCode, err)
	}
	if _, statErr := os.Stat(marker); statErr != nil {
		t.Fatalf("the confirmed command did not run: %v", statErr)
	}
}

func TestUnconfirmedSandboxRefusesStreamsUntilConfirmed(t *testing.T) {
	t.Parallel()
	env := unconfirmedSandboxEnv(t, sandbox.CheckInconclusive)
	handle, err := env.StreamCommand(context.Background(), "true", "", nil, io.Discard)
	if handle != nil || refusalKind(t, err) != sandbox.RefusalUnconfirmed {
		t.Fatalf("an unconfirmed sandbox must refuse a stream before spawning: handle=%v err=%v", handle, err)
	}
}

func TestUnconfirmedSandboxKeepsADefinitiveNo(t *testing.T) {
	t.Parallel()
	env := unconfirmedSandboxEnv(t, sandbox.CheckFailed, sandbox.CheckPassed)
	for range 2 {
		_, err := env.ExecCommand(context.Background(), "true", 10_000, "", nil)
		if refusalKind(t, err) != sandbox.RefusalDefinitive {
			t.Fatalf("a recheck that answered no must refuse definitively every time, got %v", err)
		}
	}
}

func TestManagedWorktreeStartupRefusesCommandsAfterDefinitiveRecheckFailure(t *testing.T) {
	t.Parallel()
	lane, _, home := twoLanes(t)
	main := filepath.Join(filepath.Dir(lane), "main")
	recheck := sandbox.NewBackendRecheck(func() sandbox.CheckOutcome { return sandbox.CheckFailed })
	host := sandbox.HostFacts{OS: "linux", Home: home, BwrapPath: passThroughBwrap(t), BwrapRecheck: recheck}
	rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite}, host, lane)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	env := NewLocalExecutionEnvironment(lane)
	t.Cleanup(func() { env.Cleanup(); env.DisposeSandboxScratch() })
	if err := env.EnableSandbox(&rp); err != nil {
		t.Fatalf("EnableSandbox: %v", err)
	}

	// Session startup's git snapshot triggers the definitive recheck while the
	// environment is still rooted in the managed worktree.
	_, err = env.ExecArgv(context.Background(), "git", []string{"status", "--short"}, 10_000, "", nil)
	if refusalKind(t, err) != sandbox.RefusalDefinitive {
		t.Fatalf("the startup git command must be refused after a definitive check, got %v", err)
	}

	// The occupancy-lock path re-roots to the main checkout to run Git. A
	// failed re-root must not turn that control environment into an off env.
	control := env.WithWorkingDirectory(main)
	if refusalKind(t, control.SandboxReRootError()) != sandbox.RefusalDefinitive {
		t.Fatalf("the control re-root must retain the definitive refusal, got %v", control.SandboxReRootError())
	}
	marker := filepath.Join(t.TempDir(), "spawned")
	_, err = control.ExecArgv(context.Background(), "touch", []string{marker}, 10_000, "", nil)
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Errorf("refused command ran outside the worktree: marker stat = %v", statErr)
	}
	if refusalKind(t, err) != sandbox.RefusalDefinitive {
		t.Errorf("the control environment must refuse an unconfined spawn, got %v", err)
	}
}

// workspaceHoldingTheTempDir is a workspace with the process temp dir inside
// it, which is also the first world temp base; rest are the bases after it.
func workspaceHoldingTheTempDir(t *testing.T, workspace string, rest ...string) (tempDir string) {
	t.Helper()
	tempDir = openTempBase(t, filepath.Join(workspace, "tmp"))
	t.Setenv("TMPDIR", tempDir)
	t.Cleanup(sandbox.SetWorldTempBasesForTesting(append([]string{tempDir}, rest...)))
	return tempDir
}

func requireEmptyDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("%s holds %v, want nothing", dir, entries)
	}
}

// A sandboxed session's directories go in the first base outside its write
// roots, and nothing is left in a base that was skipped.
func TestEnableSandboxSkipsABaseInsideAWriteRoot(t *testing.T) {
	for _, session := range []string{"S1", ""} {
		t.Run("session "+session, func(t *testing.T) {
			workspace, outside := testfs.CanonicalTempDir(t), openTempBase(t, filepath.Join(testfs.CanonicalTempDir(t), "base"))
			tempDir := workspaceHoldingTheTempDir(t, workspace, outside)
			env := NewLocalExecutionEnvironment(workspace)
			env.SetScratchIdentity(session, session)
			if err := env.EnableSandbox(resolvedAt(t, t.TempDir(), workspace, sandbox.ModeWorkspaceWrite)); err != nil {
				t.Fatalf("EnableSandbox: %v", err)
			}
			t.Cleanup(func() { _ = env.DisposeSessionScratch() })
			for _, dir := range []string{env.Wrapper.ScratchDir(), env.Wrapper.TmpDir()} {
				if !identifier.PathUnder(dir, outside) {
					t.Errorf("session directory %s is not in %s", dir, outside)
				}
			}
			requireEmptyDir(t, tempDir)
		})
	}
}

// A temp directory minted before the sandbox was enabled is not handed to it
// when a write root contains that directory.
func TestEnableSandboxReplacesATempDirInsideAWriteRoot(t *testing.T) {
	workspace, outside := testfs.CanonicalTempDir(t), openTempBase(t, filepath.Join(testfs.CanonicalTempDir(t), "base"))
	workspaceHoldingTheTempDir(t, workspace, outside)
	env := NewLocalExecutionEnvironment(workspace)
	env.SetScratchIdentity("S1", "S1")
	t.Cleanup(func() { _ = env.DisposeSessionScratch() })
	earlier := env.ownedTmpDir()
	if !identifier.PathUnder(earlier, workspace) {
		t.Fatalf("unsandboxed temp directory = %q, want one in the workspace", earlier)
	}
	if err := env.EnableSandbox(resolvedAt(t, t.TempDir(), workspace, sandbox.ModeWorkspaceWrite)); err != nil {
		t.Fatalf("EnableSandbox: %v", err)
	}
	if got := env.Wrapper.TmpDir(); !identifier.PathUnder(got, outside) {
		t.Errorf("sandboxed temp directory = %s, want one in %s", got, outside)
	}
	if err := env.DisposeSessionScratch(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(earlier); !os.IsNotExist(err) {
		t.Errorf("the earlier temp directory outlived the session: %v", err)
	}
}

// With every base inside a write root the sandbox does not start, and leaves
// nothing behind.
func TestEnableSandboxRefusesWhenEveryBaseIsInsideAWriteRoot(t *testing.T) {
	workspace := testfs.CanonicalTempDir(t)
	tempDir := workspaceHoldingTheTempDir(t, workspace)
	env := NewLocalExecutionEnvironment(workspace)
	env.SetScratchIdentity("S1", "S1")
	if err := env.EnableSandbox(resolvedAt(t, t.TempDir(), workspace, sandbox.ModeWorkspaceWrite)); err == nil {
		_ = env.DisposeSessionScratch()
		t.Fatal("EnableSandbox accepted session directories inside a write root")
	}
	if env.Wrapper != nil || env.Sandbox != nil {
		t.Error("a refused sandbox was left attached")
	}
	requireEmptyDir(t, tempDir)
}

// scratchProvisions are the ways an env comes to its session's scratch. Each
// provisions env's and returns it.
var scratchProvisions = map[string]func(*testing.T, *LocalExecutionEnvironment) string{
	"sandboxed": func(t *testing.T, env *LocalExecutionEnvironment) string {
		if err := env.EnableSandbox(resolvedAt(t, t.TempDir(), env.RootDir, sandbox.ModeWorkspaceWrite)); err != nil {
			t.Fatalf("EnableSandbox: %v", err)
		}
		return env.SessionScratchDir()
	},
	"unsandboxed": func(_ *testing.T, env *LocalExecutionEnvironment) string {
		return env.unsandboxedScratchDir()
	},
	"uploads": func(t *testing.T, env *LocalExecutionEnvironment) string {
		dir, _, err := env.EnsureSessionScratch()
		if err != nil {
			t.Fatalf("EnsureSessionScratch: %v", err)
		}
		return dir
	},
}

// twoTempBases makes the process temp dir a base where this user's directory
// cannot be used, with a usable one after it. Removing blocker makes the first
// usable too.
func twoTempBases(t *testing.T) (usable, blocker string) {
	t.Helper()
	unusable := openTempBase(t, filepath.Join(testfs.CanonicalTempDir(t), "unusable"))
	usable = openTempBase(t, filepath.Join(testfs.CanonicalTempDir(t), "usable"))
	blocker = sandbox.UserTempDir(unusable)
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", unusable)
	t.Cleanup(sandbox.SetWorldTempBasesForTesting([]string{unusable, usable}))
	return usable, blocker
}

// A base where this user's directory cannot be used sends the scratch to the next
// one, as it does the temp directory.
func TestScratchSkipsABaseWhoseUserDirCannotBeUsed(t *testing.T) {
	for name, provision := range scratchProvisions {
		for _, session := range []string{"S1", ""} {
			t.Run(name+"/session "+session, func(t *testing.T) {
				usable, _ := twoTempBases(t)
				env := NewLocalExecutionEnvironment(testfs.CanonicalTempDir(t))
				env.SetScratchIdentity(session, session)
				t.Cleanup(func() { _ = env.DisposeSessionScratch() })
				if dir := provision(t, env); !identifier.PathUnder(dir, usable) {
					t.Errorf("scratch = %q, want one in %s", dir, usable)
				}
			})
		}
	}
}

// A session that starts again reopens the scratch that holds its files, also when
// a base ahead of that one has become usable since.
func TestAResumedSessionReopensTheScratchThatHoldsItsFiles(t *testing.T) {
	for name, provision := range scratchProvisions {
		t.Run(name, func(t *testing.T) {
			_, blocker := twoTempBases(t)
			workspace := testfs.CanonicalTempDir(t)
			life := func() string {
				env := NewLocalExecutionEnvironment(workspace)
				env.SetScratchIdentity("S1", "S1")
				dir := provision(t, env)
				if err := env.EndSessionScratch(); err != nil {
					t.Fatal(err)
				}
				return dir
			}
			earlier := life()
			if err := os.Remove(blocker); err != nil {
				t.Fatal(err)
			}
			if resumed := life(); resumed != earlier {
				t.Errorf("the resumed session's scratch is %s, its files are in %s", resumed, earlier)
			}
		})
	}
}

// A session whose scratch is in an older tree keeps working there, also when only
// its record says which base that is in.
func TestAResumedSessionReopensAnOlderScratch(t *testing.T) {
	for name, provision := range scratchProvisions {
		for _, recorded := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/recorded %v", name, recorded), func(t *testing.T) {
				base := openTempBase(t, filepath.Join(testfs.CanonicalTempDir(t), "base"))
				t.Setenv("TMPDIR", base)
				t.Cleanup(sandbox.SetWorldTempBasesForTesting([]string{base}))
				env := NewLocalExecutionEnvironment(testfs.CanonicalTempDir(t))
				env.SetScratchIdentity("ROOT", "S1")
				if recorded {
					base = testfs.CanonicalTempDir(t)
					env.SetRecordedScratchBase(base)
				}
				t.Cleanup(func() { _ = env.DisposeSessionScratch() })
				earlier := filepath.Join(base, "evener-scratch-ROOT", "S1")
				if err := os.MkdirAll(earlier, 0o700); err != nil {
					t.Fatal(err)
				}
				if dir := provision(t, env); dir != earlier {
					t.Errorf("the resumed session's scratch is %s, its files are in %s", dir, earlier)
				}
				if env.SessionScratchBase() != base || env.SessionScratchTreeRoot() != "ROOT" {
					t.Errorf("recorded base %s and root %s", env.SessionScratchBase(), env.SessionScratchTreeRoot())
				}
			})
		}
	}
}

// Scratch that a root the sandbox can write has come to contain is not reopened
// there, whatever it holds.
func TestASandboxedResumeLeavesAScratchInsideAWriteRoot(t *testing.T) {
	workspace, outside := testfs.CanonicalTempDir(t), openTempBase(t, filepath.Join(testfs.CanonicalTempDir(t), "base"))
	workspaceHoldingTheTempDir(t, workspace, outside)
	earlier := NewLocalExecutionEnvironment(workspace)
	earlier.SetScratchIdentity("S1", "S1")
	if dir := earlier.unsandboxedScratchDir(); !identifier.PathUnder(dir, workspace) {
		t.Fatalf("unsandboxed scratch = %q, want one in the workspace", dir)
	}
	if err := earlier.EndSessionScratch(); err != nil {
		t.Fatal(err)
	}
	env := NewLocalExecutionEnvironment(workspace)
	env.SetScratchIdentity("S1", "S1")
	t.Cleanup(func() { _ = env.DisposeSessionScratch() })
	if err := env.EnableSandbox(resolvedAt(t, t.TempDir(), workspace, sandbox.ModeWorkspaceWrite)); err != nil {
		t.Fatalf("EnableSandbox: %v", err)
	}
	if dir := env.SessionScratchDir(); !identifier.PathUnder(dir, outside) {
		t.Errorf("sandboxed scratch = %q, want one in %s", dir, outside)
	}
}

// A carve-out root replaced in place while an operation holds the layer keeps
// its old descriptor open and usable for that operation, and the final
// release closes it, neither early nor never.
func TestStaleCarveOutFdStaysOpenWhileHeldAndClosesOnFinalRelease(t *testing.T) {
	home := realTempDir(t)
	worktree := filepath.Join(home, "project")
	skills := filepath.Join(home, ".config", "evener", "skills")
	skill := filepath.Join(skills, "mine", "SKILL.md")
	writeSkill := func(content string) {
		t.Helper()
		mkdirAll(t, filepath.Dir(skill))
		writeTestFile(t, skill, content)
	}
	mkdirAll(t, worktree)
	writeSkill("old\n")
	host := sbTestHost(home)
	host.EvenerContentRoots = []string{skills}
	rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted}, host, worktree)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if len(rp.UnmaskedRoots) == 0 {
		t.Fatalf("fixture: no carve-out root: %v", rp.UnmaskedRoots)
	}
	env := NewLocalExecutionEnvironment(worktree)
	env.Sandbox = &rp
	t.Cleanup(env.Cleanup)

	sfs := env.sandbox() // an operation holding the layer across the replacement
	release := sync.OnceFunc(sfs.release)
	t.Cleanup(release)
	oldFd, err := sfs.rootFd(rp.UnmaskedRoots[0])
	if err != nil {
		t.Fatalf("rootFd: %v", err)
	}
	var before unix.Stat_t
	if err := unix.Fstat(oldFd, &before); err != nil {
		t.Fatal(err)
	}

	if err := os.Rename(skills, skills+".old"); err != nil {
		t.Fatal(err)
	}
	writeSkill("new\n")
	// A new read drops the replaced root's descriptor from the cache.
	if _, err := env.ReadFile(skill, nil, nil); err != nil {
		t.Fatalf("read after the replacement: %v", err)
	}

	fd, err := unix.Openat(oldFd, filepath.Join("mine", "SKILL.md"), unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("the held old descriptor must stay usable: %v", err)
	}
	f := os.NewFile(uintptr(fd), "old skill")
	got, err := io.ReadAll(f)
	_ = f.Close()
	if err != nil || !strings.Contains(string(got), "old") {
		t.Errorf("the held old descriptor must still reach the old tree, read %q (%v)", got, err)
	}

	release()
	var after unix.Stat_t
	if err := unix.Fstat(oldFd, &after); err == nil && after.Ino == before.Ino && after.Dev == before.Dev {
		t.Errorf("the old descriptor must be closed on the final release")
	}
}

// Every launcher puts the working directory's and the root's virtualenv bin
// directory on the command's PATH, and the argv launchers also resolve their
// executable through it. A tool that exists only in the project's .venv/bin
// must therefore run by bare name from each of ExecCommand, ExecArgv,
// StreamCommand and DetachCommand.
func TestLaunchersResolveBareNamesThroughTheProjectVenv(t *testing.T) {
	newEnv := func(t *testing.T) (env *LocalExecutionEnvironment, marker string) {
		root := realTempDir(t)
		bin := filepath.Join(root, ".venv", "bin")
		mkdirAll(t, bin)
		tool := "#!/bin/sh\nprintf ran > \"$1\"\n"
		if err := os.WriteFile(filepath.Join(bin, "venvtool"), []byte(tool), 0o755); err != nil {
			t.Fatal(err)
		}
		env = NewLocalExecutionEnvironment(root)
		t.Cleanup(env.Cleanup)
		return env, filepath.Join(root, "marker")
	}
	ran := func(t *testing.T, marker string) {
		t.Helper()
		got, err := os.ReadFile(marker)
		if err != nil || string(got) != "ran" {
			t.Fatalf("venv tool did not run: marker %q, err %v", got, err)
		}
	}
	ctx := context.Background()

	t.Run("ExecCommand", func(t *testing.T) {
		env, marker := newEnv(t)
		if _, err := env.ExecCommand(ctx, "venvtool "+ShellEscapeArgs(marker), 5000, "", nil); err != nil {
			t.Fatal(err)
		}
		ran(t, marker)
	})
	t.Run("ExecArgv", func(t *testing.T) {
		env, marker := newEnv(t)
		if _, err := env.ExecArgv(ctx, "venvtool", []string{marker}, 5000, "", nil); err != nil {
			t.Fatal(err)
		}
		ran(t, marker)
	})
	t.Run("StreamCommand", func(t *testing.T) {
		env, marker := newEnv(t)
		h, err := env.StreamCommand(ctx, "venvtool "+ShellEscapeArgs(marker), "", nil, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.Wait(); err != nil {
			t.Fatal(err)
		}
		ran(t, marker)
	})
	t.Run("DetachCommand", func(t *testing.T) {
		env, marker := newEnv(t)
		if !env.DetachSupported() {
			t.Skip("detached execution is unsupported on this platform")
		}
		p, err := env.DetachCommand(ctx, "venvtool "+ShellEscapeArgs(marker), "", nil)
		if err != nil {
			t.Fatal(err)
		}
		<-p.Done
		ran(t, marker)
	})
}

// A nested project's virtualenv applies to a command run in that project, ahead
// of the root's.
func TestLauncherUsesTheWorkingDirectorysVenv(t *testing.T) {
	root := realTempDir(t)
	nested := filepath.Join(root, "nested")
	for dir, name := range map[string]string{root: "root", nested: "nested"} {
		bin := filepath.Join(dir, ".venv", "bin")
		mkdirAll(t, bin)
		if err := os.WriteFile(filepath.Join(bin, "venvtool"), []byte("#!/bin/sh\nprintf "+name+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	env := NewLocalExecutionEnvironment(root)
	t.Cleanup(env.Cleanup)
	for dir, want := range map[string]string{"": "root", "nested": "nested"} {
		result, err := env.ExecArgv(context.Background(), "venvtool", nil, 0, dir, nil)
		if err != nil || result.Stdout != want {
			t.Errorf("in %q venvtool printed %q, %v, want %q", dir, result.Stdout, err, want)
		}
	}
}

type probeRun struct {
	out []byte
	err error
}

const loginShellPathFixtureTripwire = 30 * time.Second

var (
	errProbeFinishedBeforeFixture = errors.New("probe finished before the fixture established its orphan pipe")
	errFixtureStartupTimedOut     = errors.New("fixture startup timed out")
)

// awaitFixtureReadiness reports the fixture's start on the returned channel. A
// shell that fails to start (a fork failure under load, for example) leaves
// h.AwaitStarted blocking forever; cleanup closes the started FIFO when the test
// ends, so the goroutine does not outlive its test.
func awaitFixtureReadiness(h *orphanpipetest.Holder) <-chan struct{} {
	started := make(chan struct{})
	go func() {
		h.AwaitStarted()
		close(started)
	}()
	return started
}

// waitForProbeFixture waits for the orphan-pipe fixture and the probe at the
// same time. Observing probe completion and a bounded tripwire terminates the
// wait even when the shell never reaches its spawn.
//
// done must be buffered with room for its single result. When readiness and
// completion are both ready, the result is read to observe it and then
// returned, so the caller's later Await still receives it.
func waitForProbeFixture(started <-chan struct{}, done chan probeRun, tripwire time.Duration) error {
	trip := time.NewTimer(tripwire)
	defer trip.Stop()
	select {
	case <-started:
		return nil
	case got := <-done:
		// The probe may have finished just after the fixture established itself;
		// a ready started signal wins over declaring a startup failure.
		select {
		case <-started:
			done <- got
			return nil
		default:
		}
		return fmt.Errorf("%w (output %q)", errProbeFinishedBeforeFixture, got.out)
	case <-trip.C:
		return errFixtureStartupTimedOut
	}
}

func awaitFixtureStarted(t *testing.T, h *orphanpipetest.Holder, done chan probeRun) {
	t.Helper()
	if err := waitForProbeFixture(awaitFixtureReadiness(h), done, loginShellPathFixtureTripwire); err != nil {
		t.Fatal(err)
	}
}

// The login-shell probe's only bound is loginShellPATHTimeout, and it runs the
// user's rc chain, which may background anything (an agent, a daemon, a
// `something &` line). That job inherits the probe's stdout, and killing the
// shell when the timeout ends does not kill it, so without a WaitDelay the
// probe blocks session launch for as long as the job lives.
func TestLoginShellPATHProbeDeadlineDoesNotWaitForAnOrphanedPipeHolder(t *testing.T) {
	h := orphanpipetest.New(t)
	shell := h.WriteScript(t, "fake-shell", h.Spawn()+"\nwait\n")
	// Not parallel: the deadline seam is process-wide. The seam lets the test
	// fire the timeout only after h.AwaitStarted confirms the shell reached
	// h.Spawn(), so a loaded runner cannot kill the shell before the fixture
	// exists.
	armed := make(chan func(), 1)
	prevAfterFunc := loginShellPATHAfterFunc
	loginShellPATHAfterFunc = func(_ time.Duration, fire func()) func() bool {
		armed <- fire
		return func() bool { return true }
	}
	t.Cleanup(func() { loginShellPATHAfterFunc = prevAfterFunc })
	done := make(chan probeRun, 1)
	go func() {
		capture, err := loginShellPATHOutput(30*time.Second, shell, "-lc", "echo $PATH")
		done <- probeRun{capture.view, err}
	}()
	awaitFixtureStarted(t, h, done)
	fire := <-armed
	fire()
	if got := orphanpipetest.Await(t, h, done); got.err == nil {
		t.Fatalf("probe after its deadline ended = nil error, output %q", got.out)
	}
}

// TestLoginShellPATHProbePreservesAnswerWhenDeadlineFiresDuringDrain covers the
// successful side of the same bound: the shell prints PATH and exits 0 while a
// background job still holds stdout, so Wait spends WaitDelay draining the
// pipe. The timer fires in that window, but the process already answered; the
// probe must return the PATH rather than classify the drain as a timeout.
func TestLoginShellPATHProbePreservesAnswerWhenDeadlineFiresDuringDrain(t *testing.T) {
	h := orphanpipetest.New(t)
	pidFile := filepath.Join(t.TempDir(), "shell.pid")
	// The pid lands by rename, so readShellPID never reads the file between
	// the shell creating it and writing the pid.
	shell := h.WriteScript(t, "fake-shell", h.Spawn()+"\necho /from/login/shell\necho $$ > "+strconv.Quote(pidFile+".tmp")+" && mv "+strconv.Quote(pidFile+".tmp")+" "+strconv.Quote(pidFile)+"\n")
	armed := make(chan func(), 1)
	prevAfterFunc := loginShellPATHAfterFunc
	loginShellPATHAfterFunc = func(_ time.Duration, fire func()) func() bool {
		armed <- fire
		return func() bool { return true }
	}
	t.Cleanup(func() { loginShellPATHAfterFunc = prevAfterFunc })
	done := make(chan probeRun, 1)
	go func() {
		capture, err := loginShellPATHOutput(30*time.Second, shell, "-lc", "echo $PATH")
		done <- probeRun{capture.view, err}
	}()
	awaitFixtureStarted(t, h, done)
	waitForProcessExit(t, readShellPID(t, pidFile))
	fire := <-armed
	fire()
	got := orphanpipetest.Await(t, h, done)
	if got.err != nil {
		t.Fatalf("a shell that printed PATH and exited 0 was reported as failed: %v", got.err)
	}
	if string(got.out) != "/from/login/shell\n" {
		t.Fatalf("the probe's answer = %q, want the PATH the shell printed", got.out)
	}
}

// TestLoginShellPATHProbeFixtureStartupFailureEndsTheWait pins the failure side
// of fixture readiness: a shell that exits before spawning the pipe holder
// leaves h.AwaitStarted blocking, and only observing probe completion ends it.
func TestLoginShellPATHProbeFixtureStartupFailureEndsTheWait(t *testing.T) {
	h := orphanpipetest.New(t)
	shell := h.WriteScript(t, "fake-shell", "exit 0\n")
	capture, err := loginShellPATHOutput(5*time.Second, shell, "-lc", "echo $PATH")
	if err != nil {
		t.Fatalf("probe on a shell that exits without spawning: %v", err)
	}
	done := make(chan probeRun, 1)
	done <- probeRun{capture.view, nil}
	if err := waitForProbeFixture(awaitFixtureReadiness(h), done, 100*time.Millisecond); !errors.Is(err, errProbeFinishedBeforeFixture) {
		t.Fatalf("waitForProbeFixture on a probe that already finished = %v, want %v", err, errProbeFinishedBeforeFixture)
	}
}

// TestWaitForProbeFixturePreservesAProbeThatFinishesAsTheFixtureStarts pins the
// both-ready race: the probe's sole result and the fixture's readiness can be
// ready at the same instant. Observing the result must not consume it, because
// the caller still awaits that result and would otherwise block forever.
func TestWaitForProbeFixturePreservesAProbeThatFinishesAsTheFixtureStarts(t *testing.T) {
	// Each round presents a pre-closed readiness channel and a pre-filled
	// result, so both select cases are ready. Select may take either branch;
	// repeating the round makes the completion branch overwhelmingly likely to
	// occur, and that branch must leave the result for the caller.
	const rounds = 200
	for i := range rounds {
		started := make(chan struct{})
		close(started)
		done := make(chan probeRun, 1)
		want := probeRun{out: []byte("preserved")}
		done <- want
		if err := waitForProbeFixture(started, done, loginShellPathFixtureTripwire); err != nil {
			t.Fatalf("round %d: waitForProbeFixture on a ready fixture = %v", i, err)
		}
		select {
		case got := <-done:
			if !bytes.Equal(got.out, want.out) {
				t.Fatalf("round %d: preserved result = %q, want %q", i, got.out, want.out)
			}
		default:
			t.Fatalf("round %d: waitForProbeFixture consumed the probe's sole result while readiness was also ready", i)
		}
	}
}

func readShellPID(t *testing.T, path string) int {
	t.Helper()
	var pid int
	testwait.UntilSeen(t, "the shell to write its pid to "+path, func() (bool, string) {
		body, err := os.ReadFile(path)
		if err != nil {
			return false, err.Error()
		}
		got, convErr := strconv.Atoi(strings.TrimSpace(string(body)))
		if convErr != nil || got <= 0 {
			return false, fmt.Sprintf("%q: %v", body, convErr)
		}
		pid = got
		return true, ""
	})
	return pid
}

func waitForProcessExit(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		if err != nil {
			t.Fatalf("probe shell %d liveness: %v", pid, err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("probe shell %d did not exit", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The other side of the bound, and the everyday case: an rc file that starts a
// background job still lets the shell print PATH and exit 0, and that PATH is
// the probe's answer, not a failure.
//
// The probe's deadline is armed after the login shell exists (#4495), so
// process creation under load cannot kill it before it starts the grandchild
// this test's premise needs. The 30s bound leaves the grandchild time to
// announce itself; the bound this test proves is the probe's own WaitDelay.
func TestLoginShellPATHSurvivesAnOrphanedPipeHolder(t *testing.T) {
	t.Parallel()
	h := orphanpipetest.New(t)
	shell := h.WriteScript(t, "fake-shell", h.Spawn()+"\necho /from/login/shell\n")
	done := make(chan probeRun, 1)
	go func() {
		capture, err := loginShellPATHOutput(30*time.Second, shell, "-lc", "echo $PATH")
		done <- probeRun{capture.view, err}
	}()
	got := orphanpipetest.Await(t, h, done)
	if got.err != nil {
		t.Fatalf("the shell answered, but the probe returned %v", got.err)
	}
	if string(got.out) != "/from/login/shell\n" {
		t.Fatalf("the probe's answer = %q, want the PATH the shell printed", got.out)
	}
}
