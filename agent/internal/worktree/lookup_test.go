package worktree

import (
	"os"
	"path/filepath"
	"testing"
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
