package selfupdate

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestInstallLockAcquiresReadOnlyLockFile(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, ".install.lock")
	if err := os.WriteFile(lockPath, nil, 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(lockPath, 0o444); err != nil {
		t.Fatal(err)
	}
	release, err := AcquireInstallLockForVerify(context.Background(), dir)
	if err != nil {
		t.Fatalf("AcquireInstallLockForVerify: %v", err)
	}
	release()
}

// TestSwapSymlinkReplacesTheTarget proves the swap leaves the new target and no
// temp link. TestInstallRollsBackWhenTheEntrypointSwapFails covers the rename
// that keeps the old link until the new one is in place.
func TestSwapSymlinkReplacesTheTarget(t *testing.T) {
	dir := t.TempDir()
	oldTarget := filepath.Join(dir, "old")
	newTarget := filepath.Join(dir, "new")
	for _, p := range []string{oldTarget, newTarget} {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(oldTarget, link); err != nil {
		t.Fatal(err)
	}
	if err := swapSymlink(newTarget, link); err != nil {
		t.Fatalf("swapSymlink: %v", err)
	}
	got, err := os.Readlink(link)
	if err != nil {
		t.Fatalf("readlink: %v", err)
	}
	if got != newTarget {
		t.Fatalf("link -> %q, want %q", got, newTarget)
	}
	leftovers, err := filepath.Glob(filepath.Join(dir, "link.*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(leftovers) != 0 {
		t.Fatalf("temp links left behind: %v", leftovers)
	}
}
