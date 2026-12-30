//go:build linux || darwin

package sandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// createInDir runs createSurfaceBeneath for rel beneath a descriptor on dir.
func createInDir(t *testing.T, dir, rel string) error {
	t.Helper()
	fd, err := OpenNoSymlinks(dir, DirOpenFlags, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	content, isDir := GitLayout{}.inertContent(filepath.Join(dir, rel))
	return createSurfaceBeneath(fd, rel, content, isDir)
}

// TestCreateSurfaceBeneathWritesInertContent: a missing commondir is created
// holding the only content git accepts.
func TestCreateSurfaceBeneathWritesInertContent(t *testing.T) {
	dir := canonicalTempDir(t)
	if err := createInDir(t, dir, "commondir"); err != nil {
		t.Fatalf("createSurfaceBeneath: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "commondir"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != ".\n" {
		t.Fatalf("content = %q, want %q", got, ".\n")
	}
}

// TestCreateSurfaceBeneathLeavesAnExistingFile: an existing surface is never
// rewritten.
func TestCreateSurfaceBeneathLeavesAnExistingFile(t *testing.T) {
	dir := canonicalTempDir(t)
	path := filepath.Join(dir, "commondir")
	if err := os.WriteFile(path, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := createInDir(t, dir, "commondir"); err != nil {
		t.Fatalf("createSurfaceBeneath on an existing file: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "original" {
		t.Fatalf("content = %q, want original unchanged", got)
	}
}

// TestCreateSurfaceBeneathCreatesMissingParents: an include target whose
// parents are missing is created with them, beneath the descriptor.
func TestCreateSurfaceBeneathCreatesMissingParents(t *testing.T) {
	dir := canonicalTempDir(t)
	if err := createInDir(t, dir, filepath.Join("a", "b", "inc.cfg")); err != nil {
		t.Fatalf("createSurfaceBeneath: %v", err)
	}
	if fi, err := os.Lstat(filepath.Join(dir, "a", "b", "inc.cfg")); err != nil || !fi.Mode().IsRegular() || fi.Size() != 0 {
		t.Fatalf("include target = %v, %v; want an empty regular file", fi, err)
	}
}

// TestCreateSurfaceBeneathRefusesALinkedParent: a parent that is a link is not
// followed.
func TestCreateSurfaceBeneathRefusesALinkedParent(t *testing.T) {
	dir, outside := canonicalTempDir(t), t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "a")); err != nil {
		t.Fatal(err)
	}
	if err := createInDir(t, dir, filepath.Join("a", "inc.cfg")); err == nil {
		t.Fatal("createSurfaceBeneath followed a linked parent")
	}
	if _, err := os.Lstat(filepath.Join(outside, "inc.cfg")); err == nil {
		t.Fatal("a surface was created through a link")
	}
}

// A submodule whose git dir sits under a directory named worktrees keeps a
// working repository after its missing commondir is created.
func TestNewWrapperKeepsASubmoduleUnderWorktreesWorking(t *testing.T) {
	super, sub := submoduleAt(t, "worktrees/foo")
	rp := acceptFixturePolicy(t, ModeWorkspaceWrite, super)
	if _, err := NewWrapper(rp, "/usr/bin/bwrap", SessionDirs{}); err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	if out, err := exec.Command("git", "-C", sub, "rev-parse", "HEAD").CombinedOutput(); err != nil {
		t.Fatalf("the submodule no longer works: %v\n%s", err, out)
	}
}
