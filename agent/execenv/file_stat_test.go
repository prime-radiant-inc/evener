package execenv

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/sandbox"
)

// TestFileStaterStatLstatRealpath pins the confined stat/lstat/realpath
// surface the run_code fs module rides on: facts follow read-class admission
// (relative paths resolve against the root), lstat reports symlinks while
// stat follows them, and realpath resolves to the cleaned absolute path.
func TestFileStaterStatLstatRealpath(t *testing.T) {
	t.Parallel()
	worktree := realTempDir(t)
	if err := os.WriteFile(filepath.Join(worktree, "f.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	env := NewLocalExecutionEnvironment(worktree)

	st, err := env.StatPath("f.txt")
	if err != nil {
		t.Fatalf("StatPath: %v", err)
	}
	if !st.IsRegular || st.IsDir || st.IsSymlink || st.Size != 5 {
		t.Fatalf("StatPath(f.txt) = %+v, want a 5-byte regular file", st)
	}

	if _, err := env.StatPath("missing.txt"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("StatPath(missing) err = %v, want os.ErrNotExist", err)
	}

	if err := os.Symlink("f.txt", filepath.Join(worktree, "link.txt")); err != nil {
		t.Fatal(err)
	}
	lst, err := env.LstatPath("link.txt")
	if err != nil {
		t.Fatalf("LstatPath: %v", err)
	}
	if !lst.IsSymlink || lst.IsRegular {
		t.Fatalf("LstatPath(link) = %+v, want a symlink", lst)
	}
	fst, err := env.StatPath("link.txt")
	if err != nil || !fst.IsRegular {
		t.Fatalf("StatPath(link) = %+v err=%v, want the followed regular target", fst, err)
	}

	rp, err := env.RealpathPath("f.txt")
	if err != nil {
		t.Fatalf("RealpathPath: %v", err)
	}
	if want := filepath.Join(worktree, "f.txt"); rp != want {
		t.Fatalf("RealpathPath = %q, want %q", rp, want)
	}
	if _, err := env.RealpathPath("missing.txt"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("RealpathPath(missing) err = %v, want os.ErrNotExist", err)
	}

	// File tools trim accidental surrounding whitespace while FileStater preserves literal bytes.
	if _, err := env.WriteFile("trim.go ", "package trim\n"); err != nil {
		t.Fatalf("WriteFile(trim.go ): %v", err)
	}
	if _, err := os.Stat(filepath.Join(worktree, "trim.go")); err != nil {
		t.Fatalf("WriteFile(\"trim.go \") must write trimmed trim.go: %v", err)
	}
	if _, err := os.Stat(filepath.Join(worktree, "trim.go ")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("WriteFile(\"trim.go \") must not create literal trailing-space file, stat err = %v", err)
	}
	if !env.FileExists("trim.go ") {
		t.Fatal("FileExists(\"trim.go \") = false, want true for trimmed file-tool path")
	}
}

// symlinkedAncestorEnv builds a restricted sandbox whose granted root is
// reachable through both a canonical spelling and a symlinked ancestor, with
func symlinkedAncestorEnv(t *testing.T, rootDirViaLink bool) (*LocalExecutionEnvironment, string, string) {
	t.Helper()
	base := realTempDir(t)
	realParent := filepath.Join(base, "real")
	wtReal := filepath.Join(realParent, "project")
	if err := os.MkdirAll(wtReal, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtReal, "f.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wtReal, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtReal, "a", "f.txt"), []byte("deep"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(realParent, link); err != nil {
		t.Fatal(err)
	}
	wtViaLink := filepath.Join(link, "project")

	roots := []string{wtReal}
	rootDir := wtViaLink
	if rootDirViaLink {
		roots = []string{wtViaLink}
		rootDir = wtReal
	}
	env := NewLocalExecutionEnvironment(rootDir)
	env.Sandbox = &sandbox.ResolvedPolicy{
		Mode:    sandbox.ModeRestricted,
		Backend: sandbox.BackendBwrap,
		FileTool: sandbox.AccessScope{
			Read:       sandbox.ReadWorktreeOnly,
			ReadRoots:  roots,
			WriteRoots: roots,
		},
	}
	t.Cleanup(env.Cleanup)
	return env, wtReal, wtViaLink
}

// TestFileStaterRecognizesGrantedRootBehindSymlinkedAncestor pins that the
// root itself answers stat/lstat/exists/realpath when the environment's
// RootDir and the policy roots spell the same directory through different
// ancestors: containment is judged with the same ancestor tolerance the read
// and write paths already use, so the root is not mistaken for an out-of-root
// target whose parent cannot be admitted.
func TestFileStaterRecognizesGrantedRootBehindSymlinkedAncestor(t *testing.T) {
	for _, viaLink := range []bool{false, true} {
		env, wtReal, wtViaLink := symlinkedAncestorEnv(t, viaLink)

		st, err := env.StatPath(".")
		if err != nil {
			t.Fatalf("StatPath(.): %v", err)
		}
		if !st.IsDir {
			t.Fatalf("StatPath(.) = %+v, want the granted root directory", st)
		}
		lst, err := env.LstatPath(".")
		if err != nil || !lst.IsDir {
			t.Fatalf("LstatPath(.) = %+v err=%v, want the granted root directory", lst, err)
		}
		if !env.FileExists(".") {
			t.Fatal("FileExists(.) = false, want true for the granted root")
		}
		rp, err := env.RealpathPath(".")
		if err != nil {
			t.Fatalf("RealpathPath(.): %v", err)
		}
		if rp != wtReal {
			t.Fatalf("RealpathPath(.) = %q, want the canonical spelling %q", rp, wtReal)
		}
		// An in-root file through the OTHER spelling stays reachable too.
		var viaOther string
		if viaLink {
			viaOther = filepath.Join(wtViaLink, "f.txt")
		} else {
			viaOther = filepath.Join(wtReal, "f.txt")
		}
		if _, err := env.StatPath(viaOther); err != nil {
			t.Fatalf("StatPath(%s): %v", viaOther, err)
		}
		// Descendant realpath through the symlinked spelling must still return the canonical path.
		for _, target := range []string{"a/f.txt", filepath.Join(wtViaLink, "a", "f.txt")} {
			got, err := env.RealpathPath(target)
			if err != nil {
				t.Fatalf("RealpathPath(%q) (viaLink=%v): %v", target, viaLink, err)
			}
			if want := filepath.Join(wtReal, "a", "f.txt"); got != want {
				t.Fatalf("RealpathPath(%q) (viaLink=%v) = %q, want canonical %q", target, viaLink, got, want)
			}
		}
	}
}

// TestFileStaterRealpathSandboxArmReturnsCleanedPath pins that a sandboxed
// realpath answers a cleaned path: the sandbox arm admits through root fds
// and never re-resolves the spelled text, so an absolute spelling carrying
// ".." or "." segments must be cleaned before admission and returned without
// them.
func TestFileStaterRealpathSandboxArmReturnsCleanedPath(t *testing.T) {
	env, wtReal, _ := symlinkedAncestorEnv(t, false)

	uncleaned := wtReal + "/a/../a/./f.txt"
	rp, err := env.RealpathPath(uncleaned)
	if err != nil {
		t.Fatalf("RealpathPath(uncleaned): %v", err)
	}
	if want := filepath.Join(wtReal, "a", "f.txt"); rp != want {
		t.Fatalf("RealpathPath(uncleaned) = %q, want %q", rp, want)
	}
}

// TestFileStaterRealpathPlainArmFailureIsNotANoentReport pins that a
// plain-arm realpath failure that is NOT a missing target (a symlink loop)
// never reports the target as absent: a loop means the entry exists, so a
// missing-target answer would misdirect the caller.
func TestFileStaterRealpathPlainArmFailureIsNotANoentReport(t *testing.T) {
	t.Parallel()
	worktree := t.TempDir()
	loop := filepath.Join(worktree, "loop")
	if err := os.Symlink("loop", loop); err != nil {
		t.Fatal(err)
	}
	env := NewLocalExecutionEnvironment(worktree)

	_, err := env.RealpathPath("loop")
	if err == nil {
		t.Fatal("RealpathPath(loop) succeeded, want the resolution failure")
	}
	if errors.Is(err, os.ErrNotExist) {
		t.Fatalf("RealpathPath(loop) err = %v, want a resolution failure that is not a missing-target report", err)
	}
}
