package worktree

import (
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testfs"
)

func TestRemovedRecordClaimsBranchButNotReplacementCheckout(t *testing.T) {
	root, base := initRepo(t)
	project := identifier.Project{ID: "project", CanonicalPath: root}
	state := testfs.CanonicalTempDir(t)
	records := filepath.Join(state, "worktrees")
	meta := MetaDir(filepath.Join(records, project.ID))
	if err := os.MkdirAll(meta, 0o755); err != nil {
		t.Fatal(err)
	}
	sc := Sidecar{Name: "lane", Path: filepath.Join(root, "lane"), OriginalRoot: root, Branch: "kept", WorktreeRemoved: true}
	if err := WriteSidecarExcl(meta, sc.Name, sc); err != nil {
		t.Fatal(err)
	}
	if dir, got, err := LaneRecord(state, sc.Name, sc.Path); err != nil || dir != meta || got != sc {
		t.Fatalf("remaining branch: %q, %+v, %v", dir, got, err)
	}
	addWorktree(t, root, sc.Name, base)
	if _, _, err := LaneRecord(state, sc.Name, sc.Path); !os.IsNotExist(err) {
		t.Fatalf("replacement record: %v", err)
	}
	idx := ReadIndex(makeGitRunner(t, root), records, project, "")
	if path, record := idx.ByName(sc.Name); path != filepath.Join(idx.CreateDir, sc.Name) || record != nil || idx.Records(sc.Path) {
		t.Fatalf("replacement claimed: %q, %+v", path, record)
	}
}

func TestMetaDirForProject(t *testing.T) {
	t.Parallel()
	result := MetaDir("/project/dir")
	if result != filepath.Join("/project/dir", ".meta") { //nolint:gocritic // test needs absolute path
		t.Fatalf("metaDir = %q", result)
	}
}

func TestRelPathUnderManagedDir(t *testing.T) {
	t.Parallel()
	t.Run("under", func(t *testing.T) {
		dir := t.TempDir()
		sub := filepath.Join(dir, "subdir")
		if err := os.MkdirAll(sub, 0755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		rel, ok := relPathUnderManagedDir(CanonicalOrClean(sub), dir)
		if !ok || rel != "subdir" {
			t.Fatalf("rel=%q ok=%v", rel, ok)
		}
	})
	t.Run("equal (not ok)", func(t *testing.T) {
		dir := t.TempDir()
		_, ok := relPathUnderManagedDir(dir, dir)
		if ok {
			t.Fatalf("expected ok=false for equal paths")
		}
	})
	t.Run("not under", func(t *testing.T) {
		dir1 := t.TempDir()
		dir2 := t.TempDir()
		_, ok := relPathUnderManagedDir(dir1, dir2)
		if ok {
			t.Fatalf("expected ok=false for unrelated paths")
		}
	})
}

func TestIsUnderManagedDir(t *testing.T) {
	t.Parallel()
	t.Run("under", func(t *testing.T) {
		dir := t.TempDir()
		sub := filepath.Join(dir, "sub")
		if err := os.MkdirAll(sub, 0755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if !UnderManagedDir(CanonicalOrClean(sub), dir) {
			t.Fatalf("expected true for path under dir")
		}
	})
	t.Run("not under", func(t *testing.T) {
		dir1 := t.TempDir()
		dir2 := t.TempDir()
		if UnderManagedDir(dir1, dir2) {
			t.Fatalf("expected false for unrelated paths")
		}
	})
	t.Run("equal", func(t *testing.T) {
		dir := t.TempDir()
		if UnderManagedDir(dir, dir) {
			t.Fatalf("expected false for equal paths")
		}
	})
}

// TestRelPathUnderManagedDir_RelErrorReturnsFalse covers
// relPathUnderManagedDir's own filepath.Rel error branch: mismatched
// absolute/relative arguments (Rel refuses to relate a relative path to an
// absolute one) must report ok=false rather than propagate the error or
// panic. Every real production caller always passes two absolute,
// already-canonicalized paths, so this is only reachable via a direct call
// with deliberately mismatched inputs, exactly as exercised here.
func TestRelPathUnderManagedDir_RelErrorReturnsFalse(t *testing.T) {
	t.Parallel()
	_, ok := relPathUnderManagedDir("relative/path", "/absolute/dir")
	if ok {
		t.Fatalf("relPathUnderManagedDir with mismatched absolute/relative args: ok=true, want false")
	}
}

// TestCovProjectIsGitCheckout covers ProjectIsGitCheckout.
func TestCovProjectIsGitCheckout(t *testing.T) {
	t.Parallel()
	// Empty canonical path — false.
	if ProjectIsGitCheckout(identifier.Project{}) {
		t.Fatal("empty project should return false")
	}

	// Non-git directory — false.
	dir := t.TempDir()
	if ProjectIsGitCheckout(identifier.Project{CanonicalPath: dir}) {
		t.Fatal("non-git dir should return false")
	}

	// Git directory — true.
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !ProjectIsGitCheckout(identifier.Project{CanonicalPath: dir}) {
		t.Fatal("git dir should return true")
	}
}

// TestCovProjectIsGitCheckout_NoPath covers ProjectIsGitCheckout with empty path.
func TestCovProjectIsGitCheckout_NoPath(t *testing.T) {
	t.Parallel()
	if ProjectIsGitCheckout(identifier.Project{}) {
		t.Fatal("empty project should return false")
	}
}
