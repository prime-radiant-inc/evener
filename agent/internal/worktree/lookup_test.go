package worktree

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/internal/testfs"
)

func TestLockStateFromPorcelain(t *testing.T) {
	t.Parallel()
	if entry, ok := EntryAt(nil, "/path"); ok || entry.Locked || entry.LockReason != "" {
		t.Fatalf("empty listing: entry=%+v found=%v", entry, ok)
	}
	root, base := initRepo(t)
	path := addWorktree(t, root, "topic", base)
	alias := filepath.Join(t.TempDir(), "linked")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	run := makeGitRunner(t, root)
	reason := FormatSessionMarker("s")
	runGit(t, root, "worktree", "lock", "--reason", reason, path)
	entry, err := ReadEntry(run, filepath.Join(alias, "topic"))
	if err != nil || !entry.Locked || entry.LockReason != reason {
		t.Fatalf("aliased checkout: entry=%+v err=%v", entry, err)
	}
	missing := filepath.Join(root, "missing", "nested")
	if CanonicalOrClean(filepath.Join(alias, "missing", "nested")) != CanonicalOrClean(missing) {
		t.Fatal("lost alias for missing checkout")
	}
	if entry, err := ReadEntry(run, missing); err != nil || entry.Path != "" || entry.Locked {
		t.Fatalf("unregistered path: entry=%+v err=%v", entry, err)
	}
	if _, err := ReadEntry(makeGitRunner(t, missing), path); err == nil {
		t.Fatal("treated a failed listing as an unregistered checkout")
	}
}

func TestCanonicalOrCleanNonExistent(t *testing.T) {
	t.Parallel()
	result := CanonicalOrClean("/nonexistent/path")
	if result != filepath.Clean("/nonexistent/path") {
		t.Fatalf("expected cleaned path, got %q", result)
	}
}

// What is gone, or a link to nowhere, keeps its name; what is above it resolves.
func TestCanonicalOrCleanResolvesTheParentsOfWhatIsMissing(t *testing.T) {
	t.Parallel()
	target := testfs.CanonicalTempDir(t)
	link := filepath.Join(testfs.CanonicalTempDir(t), "link")
	if err := errors.Join(os.Symlink(target, link), os.Symlink("nowhere", filepath.Join(target, "dangling"))); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	for _, rest := range []string{"gone", "gone/deeper", "dangling", "dangling/deeper"} {
		if got, want := CanonicalOrClean(filepath.Join(link, rest)), filepath.Join(target, rest); got != want {
			t.Errorf("CanonicalOrClean(link/%s) = %s, want %s", rest, got, want)
		}
	}
}

func TestCanonicalOrCleanExisting(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	result := CanonicalOrClean(dir)
	if result == "" {
		t.Fatalf("expected non-empty result")
	}
}

func TestLaneWorktreePresent(t *testing.T) {
	t.Parallel()
	t.Run("present", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: /somewhere"), 0644); err != nil {
			t.Fatalf("write .git: %v", err)
		}
		if !CheckoutPresent(dir) {
			t.Fatalf("expected lane to be present")
		}
	})
	t.Run("absent", func(t *testing.T) {
		dir := t.TempDir()
		if CheckoutPresent(dir) {
			t.Fatalf("expected lane to be absent")
		}
	})
	t.Run("nonexistent dir", func(t *testing.T) {
		if CheckoutPresent(filepath.Join(t.TempDir(), "missing")) {
			t.Fatalf("expected false for nonexistent path")
		}
	})
}
