package agent

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/worktree"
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
	_, ok := porcelainEntryAt(porcelain, lanePath)
	return ok
}

func TestDisposeKeepBranch_DeletedFolderReleasesTheBranch(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
	commitStableLaneChange(t, lanePath)
	deleteLaneFolder(t, lanePath)

	if _, err := r.s.worktreeDispose(context.Background(), id, disposeOptions{keepBranch: true}); err != nil {
		t.Fatalf("dispose keep_branch: %v", err)
	}
	if hasWorktreeRecord(t, r, lanePath) {
		t.Fatal("git still records the dead worktree")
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

	if _, err := r.s.worktreeDispose(context.Background(), id, disposeOptions{keepBranch: true}); err != nil {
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

	res, err := r.s.worktreeDispose(context.Background(), id, disposeOptions{keepBranch: true})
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

	_, err := s.disposeStableHalfRemoved(run, lane, metaDir)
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
