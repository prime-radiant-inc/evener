package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/sandbox"
)

// keep_branch on a lane whose folder is already gone.

// deleteLaneFolder removes the folder by hand, leaving git's locked record.
func deleteLaneFolder(t *testing.T, lanePath string) {
	t.Helper()
	if err := os.RemoveAll(lanePath); err != nil {
		t.Fatal(err)
	}
}

func hasWorktreeRecord(t *testing.T, r *wtRepo, lanePath string) bool {
	t.Helper()
	porcelain := worktree.ParsePorcelain(wtGit(t, r.mainRoot, "worktree", "list", "--porcelain"))
	_, ok := worktree.EntryAt(porcelain, lanePath)
	return ok
}

func TestDisposeKeepBranch_DeletedFolderReleasesTheBranch(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
	commitStableLaneChange(t, lanePath)
	deleteLaneFolder(t, lanePath)

	var childID string
	for _, snap := range r.s.delegateController.ownedStableWorktreeSnapshots(r.s) {
		if snap.delegateID == id {
			childID = snap.descriptor.ChildSessionID
			break
		}
	}
	if childID == "" {
		t.Fatal("seeded lane did not record a child session ID")
	}
	parentScratch, err := sandbox.OpenSessionScratch("", r.s.scratchTreeRootID(), r.s.ID())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parentScratch.Dir, "keep.txt"), []byte("parent"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = parentScratch.Retain()
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(parentScratch.Dir)) })
	childScratch, err := sandbox.OpenSessionScratch("", r.s.scratchTreeRootID(), childID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(childScratch.Dir, "work.txt"), []byte("child"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = childScratch.Retain()

	if _, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{KeepBranch: true}); err != nil {
		t.Fatalf("dispose keep_branch: %v", err)
	}
	if hasWorktreeRecord(t, r, lanePath) {
		t.Fatal("git still records the dead worktree")
	}
	if _, err := os.Lstat(childScratch.Dir); !os.IsNotExist(err) {
		t.Errorf("deleted-checkout keep_branch left child scratch %s: %v", childScratch.Dir, err)
	}
	if _, err := os.Stat(filepath.Join(parentScratch.Dir, "keep.txt")); err != nil {
		t.Errorf("deleted-checkout keep_branch removed parent scratch: %v", err)
	}
	wtGit(t, r.mainRoot, "checkout", canaryLaneBranch)
}

func TestDisposeKeepBranch_DeletedFolderKeepsAForeignLock(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
	wtGit(t, r.mainRoot, "worktree", "unlock", lanePath)
	wtGit(t, r.mainRoot, "worktree", "lock", "--reason", "someone else's", lanePath)
	deleteLaneFolder(t, lanePath)

	if _, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{KeepBranch: true}); err != nil {
		t.Fatalf("dispose keep_branch: %v", err)
	}
	if !hasWorktreeRecord(t, r, lanePath) || !r.branchExists(t, canaryLaneBranch) {
		t.Error("want the foreign-locked record and the branch left alone")
	}
}

// A retry after a disposal that died before writing its removal record.
func TestDisposeKeepBranch_AlreadyDisposedWithoutRecordKeepsTheBranch(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	// No commits: the branch is merged, which plain disposal deletes.
	id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
	halfRemoveLane(t, r, lanePath)
	if _, _, _, err := r.s.delegateController.closeStableWorktreeResumability(r.s, id, stableWorktreeDisposalReason, false); err != nil {
		t.Fatal(err)
	}

	res, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{KeepBranch: true})
	if err != nil {
		t.Fatalf("dispose keep_branch: %v", err)
	}
	if !res.BranchKept || !r.branchExists(t, canaryLaneBranch) {
		t.Errorf("result = %+v, want the branch kept", res)
	}
}

// When git cannot confirm the branch, keep_branch reports that and deletes
// nothing.
func TestDisposeKeepBranch_HalfRemovedBranchCheckFailureDeletesNothing(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	failure := errors.New("git broke")
	var deleted bool
	run := worktree.GitRunner(func(args ...string) (string, error) {
		deleted = deleted || slices.Contains(args, "-D")
		if slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "refs/heads/") }) {
			return "", failure
		}
		return "", nil
	})
	metaDir := t.TempDir()
	lane := isolationLane{delegateID: "dlg_x", path: "/gone", branch: "work", keepBranch: true}
	if err := worktree.WriteSidecarExcl(metaDir, "dlg_x", worktree.Sidecar{Name: "dlg_x"}); err != nil {
		t.Fatal(err)
	}

	_, err := s.keepHalfRemovedBranch(run, execenv.NewLocalExecutionEnvironment(t.TempDir()), lane, metaDir)
	if !errors.Is(err, failure) {
		t.Errorf("err = %v, want the git failure", err)
	}
	if deleted {
		t.Error("keep_branch deleted the branch")
	}
	if _, err := worktree.ReadSidecar(metaDir, "dlg_x"); err != nil {
		t.Errorf("the lane's record is gone: %v", err)
	}
}

// A disposal can die after it closed the delegate and before it released the
// lock. Disposing again still clears git's record of the deleted folder.
func TestDispose_AlreadyDisposedClearsItsOwnLock(t *testing.T) {
	t.Parallel()
	for _, keepBranch := range []bool{false, true} {
		t.Run(fmt.Sprintf("keep_branch=%t", keepBranch), func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
			if _, _, _, err := r.s.delegateController.closeStableWorktreeResumability(r.s, id, stableWorktreeDisposalReason, false); err != nil {
				t.Fatal(err)
			}
			deleteLaneFolder(t, lanePath)

			if _, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{KeepBranch: keepBranch}); err != nil {
				t.Fatalf("dispose: %v", err)
			}
			if hasWorktreeRecord(t, r, lanePath) {
				t.Error("git still records the dead worktree")
			}
			if r.branchExists(t, canaryLaneBranch) != keepBranch {
				t.Errorf("branch kept = %t, want %t", !keepBranch, keepBranch)
			}
		})
	}
}

// A worktree someone adds for the kept branch, where the lane was, is theirs.
func TestDispose_AgainKeepsAWorktreeAddedForTheKeptBranch(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
	if _, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{KeepBranch: true}); err != nil {
		t.Fatalf("dispose keep_branch: %v", err)
	}
	wtGit(t, r.mainRoot, "worktree", "add", lanePath, canaryLaneBranch)

	for _, opts := range []worktree.DisposeOptions{{}, {KeepBranch: true}, {Force: true, ForceDirty: true}} {
		_, _ = r.s.worktreeDispose(context.Background(), id, opts)
		if !worktree.CheckoutPresent(lanePath) || !hasWorktreeRecord(t, r, lanePath) || !r.branchExists(t, canaryLaneBranch) {
			t.Fatalf("dispose %+v took a worktree that is not the delegate's", opts)
		}
	}
}
