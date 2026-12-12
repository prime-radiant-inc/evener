//go:build unix

package execenv

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/agent/sandbox"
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
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatal(err)
	}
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
	if err := os.WriteFile(filepath.Join(worktree, "existing.txt"), []byte("orig"), 0o644); err != nil {
		t.Fatal(err)
	}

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
	select {
	case err := <-done:
		if !errors.Is(err, syscall.EINVAL) {
			t.Fatalf("AppendNodeFile(fifo) err = %v, want EINVAL", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("AppendNodeFile(fifo) blocked on readerless FIFO")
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
	if err := os.WriteFile(filepath.Join(worktree, "plain.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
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
	if err := os.WriteFile(filepath.Join(roWorktree, "f.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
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
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(gitConfig, []byte("[core]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secretFile, []byte("SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(siblingFile, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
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
	select {
	case err := <-done:
		if !errors.Is(err, syscall.EINVAL) {
			t.Fatalf("plain AppendNodeFile(fifo) err = %v, want EINVAL", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("plain AppendNodeFile(fifo) blocked on readerless FIFO")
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
