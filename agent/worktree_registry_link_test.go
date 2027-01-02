package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/identifier"
)

// strandedLaneFixture makes a lane locked with this session's own marker while
// the session stands in another lane, and returns the lane and its registry
// entry name.
func strandedLaneFixture(t *testing.T) (r *wtRepo, lane, entry string) {
	t.Helper()
	r = newWorktreeRepo(t)
	first, err := r.create(t, map[string]any{"name": "stranded"})
	if err != nil {
		t.Fatalf("create stranded lane: %v", err)
	}
	lane = first["path"].(string)
	if _, err := r.create(t, map[string]any{"name": "current"}); err != nil {
		t.Fatalf("create current lane: %v", err)
	}
	wtGit(t, r.mainRoot, "worktree", "lock", "--reason", worktree.FormatSessionMarker(r.s.id), lane)
	pointer, err := identifier.ReadGitPointerFile(filepath.Join(lane, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	gitdir, _ := identifier.ParseGitdirPointer(string(pointer))
	return r, lane, filepath.Base(gitdir)
}

// replaceRegistryWithLink replaces the registry with a link to a copy of it and
// returns the copy. Each copied entry names the real common dir, so git keeps
// working through the link.
func replaceRegistryWithLink(t *testing.T, mainRoot string) string {
	t.Helper()
	registry := filepath.Join(mainRoot, ".git", "worktrees")
	elsewhere := filepath.Join(t.TempDir(), "worktrees")
	if err := os.CopyFS(elsewhere, os.DirFS(registry)); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(elsewhere)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if err := os.WriteFile(filepath.Join(elsewhere, e.Name(), "commondir"), []byte(filepath.Join(mainRoot, ".git")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Rename(registry, registry+"-real"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, registry); err != nil {
		t.Fatal(err)
	}
	return elsewhere
}

func requireLockUntouched(t *testing.T, lockFile, marker string) {
	t.Helper()
	got, err := os.ReadFile(lockFile)
	if err != nil || string(got) != marker+"\n" {
		t.Fatalf("a lock behind the link was edited: %q, %v", got, err)
	}
}

// A lock edit stays in the registry entry it started on.
func TestWorktreeLockEditStaysInTheRegistryEntryItOpened(t *testing.T) {
	t.Parallel()
	r, lane, entry := strandedLaneFixture(t)
	_, control, done, err := r.s.worktreeControlRun(context.Background(), r.mainRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	var elsewhere string
	r.s.worktree.Seams.BeforeStrandedMarkerRelease = func(string) { elsewhere = replaceRegistryWithLink(t, r.mainRoot) }

	if _, err := r.s.releaseStrandedOwnMarker(control, lane); err != nil {
		t.Logf("release refused: %v", err)
	}
	requireLockUntouched(t, filepath.Join(elsewhere, entry, "locked"), worktree.FormatSessionMarker(r.s.id))
}

// Prune refuses to edit a lock through a registry that is a link, and leaves
// the lock behind it in place.
func TestWorktreeSweepRefusesALinkedRegistry(t *testing.T) {
	t.Parallel()
	r, lane, entry := strandedLaneFixture(t)
	elsewhere := replaceRegistryWithLink(t, r.mainRoot)

	out, err := r.sweepOp(t)
	if err == nil && findSweepEntry(t, sweepEntries(t, out, "removed"), "stranded") != nil {
		t.Error("prune collected a lane through a linked registry")
	}
	requireLockUntouched(t, filepath.Join(elsewhere, entry, "locked"), worktree.FormatSessionMarker(r.s.id))
	if _, statErr := os.Stat(lane); statErr != nil {
		t.Errorf("the lane was removed: %v", statErr)
	}
}

// A lane lock transfer stays in the registry entry it started on.
func TestWorktreeLaneTransferStaysInTheRegistryEntryItOpened(t *testing.T) {
	r := newWorktreeRepo(t)
	lane := filepath.Join(t.TempDir(), "adopted-lane")
	wtGit(t, r.mainRoot, "worktree", "add", "-q", lane, "-b", "adopted-lane")
	if err := r.s.enterWorktree(lane, true); err != nil {
		t.Fatalf("enter the lane: %v", err)
	}
	oldMarker := worktree.FormatSessionMarker(r.s.ID())
	wtGit(t, r.mainRoot, "worktree", "lock", "--reason", oldMarker, lane)
	var elsewhere string
	installWorktreeSeams(t, r.s, worktreeTestSeams{
		beforeLaneLockRewrite: func(string) { elsewhere = replaceRegistryWithLink(t, r.mainRoot) },
	})
	newID, err := identifier.NewSessionID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.TransferWorktreeLaneTo(newID); err != nil {
		t.Logf("transfer refused: %v", err)
	}
	requireLockUntouched(t, filepath.Join(elsewhere, "adopted-lane", "locked"), oldMarker)
}
