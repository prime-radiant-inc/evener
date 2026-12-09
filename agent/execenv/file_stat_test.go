package execenv

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestFileStaterStatLstatRealpath pins the confined stat/lstat/realpath
// surface the run_code fs module rides on: facts follow read-class admission
// (relative paths resolve against the root), lstat reports symlinks while
// stat follows them, and realpath resolves to the cleaned absolute path.
func TestFileStaterStatLstatRealpath(t *testing.T) {
	t.Parallel()
	worktree := t.TempDir()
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
}
