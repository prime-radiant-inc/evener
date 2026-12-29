package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/worktree"
)

// keep_branch disposal against real git: the checkout goes, the branch stays.

func laneTip(t *testing.T, r *wtRepo, ref string) string {
	t.Helper()
	return strings.TrimSpace(wtGit(t, r.mainRoot, "rev-parse", ref))
}

func TestDisposeKeepBranch_UnmergedLaneKeepsItsCommits(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
	commitStableLaneChange(t, lanePath)
	tip := laneTip(t, r, canaryLaneBranch)

	res, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{KeepBranch: true})
	if err != nil {
		t.Fatalf("dispose keep_branch: %v", err)
	}
	if !res.BranchKept || res.Branch != canaryLaneBranch {
		t.Errorf("result = %+v, want kept branch %s", res, canaryLaneBranch)
	}
	if laneWorktreePresent(lanePath) {
		t.Error("lane folder survived")
	}
	if got := laneTip(t, r, canaryLaneBranch); got != tip {
		t.Errorf("branch tip = %s, want %s", got, tip)
	}
	assertStableWorktreeResumable(t, r.s.delegateController, id, false)

	// Disposing again, after the branch has merged, leaves the kept branch alone.
	wtGit(t, r.mainRoot, "merge", "--ff-only", canaryLaneBranch)
	again, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{})
	if err != nil {
		t.Fatalf("second dispose: %v", err)
	}
	if !again.AlreadyDisposed || !again.BranchKept || !r.branchExists(t, canaryLaneBranch) {
		t.Errorf("second dispose = %+v, want already disposed with the branch kept", again)
	}
}

func TestDisposeKeepBranch_UncommittedChangesNeedForceDirty(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLane(t)
	if err := os.WriteFile(filepath.Join(lanePath, "dirty"), []byte("preserve"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{Force: true, KeepBranch: true}); err == nil {
		t.Fatal("dirty lane disposed without force_dirty")
	}
	if _, err := os.Stat(filepath.Join(lanePath, "dirty")); err != nil {
		t.Fatalf("refusal removed the uncommitted file: %v", err)
	}
	assertStableWorktreeResumable(t, r.s.delegateController, id, true)

	res, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{ForceDirty: true, KeepBranch: true})
	if err != nil {
		t.Fatalf("force_dirty: %v", err)
	}
	if laneWorktreePresent(lanePath) || !r.branchExists(t, res.Branch) {
		t.Errorf("want folder gone and branch %s kept", res.Branch)
	}
}

// Commits reachable only from the lane's HEAD go away with the folder, so
// keeping the branch is not enough to keep the work.
func TestDisposeKeepBranch_RefusesCommitsTheBranchDoesNotHold(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLane(t)
	wtGit(t, lanePath, "checkout", "--detach")
	commitStableLaneChange(t, lanePath)

	// force_dirty discards uncommitted files, never commits.
	for _, forceDirty := range []bool{false, true} {
		if _, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{ForceDirty: forceDirty, KeepBranch: true}); err == nil {
			t.Fatalf("force_dirty=%t disposed a lane whose HEAD commits are not on its branch", forceDirty)
		}
	}
	if !laneWorktreePresent(lanePath) {
		t.Fatal("refusal removed the lane")
	}
	assertStableWorktreeResumable(t, r.s.delegateController, id, true)
}

// keep_branch keeps the branch's commits whether or not the lane has them
// checked out.
func TestDisposeKeepBranch_BranchCommitsWithHeadAtBase(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, baseSHA := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
	commitStableLaneChange(t, lanePath)
	tip := laneTip(t, r, canaryLaneBranch)
	wtGit(t, lanePath, "checkout", "--detach", baseSHA)

	res, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{KeepBranch: true})
	if err != nil {
		t.Fatalf("dispose keep_branch: %v", err)
	}
	if !res.BranchKept || laneWorktreePresent(lanePath) || laneTip(t, r, canaryLaneBranch) != tip {
		t.Errorf("result = %+v, want the folder gone and the branch kept at %s", res, tip)
	}
}

// Commits another branch or a tag holds outlive the folder, so they do not
// block disposal.
func TestDisposeKeepBranch_CommitsAnotherRefHolds(t *testing.T) {
	t.Parallel()
	for _, ref := range []string{"branch", "tag"} {
		t.Run(ref, func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
			wtGit(t, lanePath, "checkout", "--detach")
			commitStableLaneChange(t, lanePath)
			wtGit(t, lanePath, ref, "holds-head")

			if _, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{KeepBranch: true}); err != nil {
				t.Fatalf("dispose keep_branch: %v", err)
			}
			if laneWorktreePresent(lanePath) || !r.branchExists(t, canaryLaneBranch) {
				t.Error("want the folder gone and the branch kept")
			}
		})
	}
}

// force drops commits only the lane's HEAD holds, and the result names that
// HEAD so they can be recovered.
func TestDisposeForce_NamesDiscardedHead(t *testing.T) {
	t.Parallel()
	for _, keepBranch := range []bool{false, true} {
		t.Run(fmt.Sprintf("keep_branch=%t", keepBranch), func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
			wtGit(t, lanePath, "checkout", "--detach")
			commitStableLaneChange(t, lanePath)
			head := laneTip(t, &wtRepo{mainRoot: lanePath}, "HEAD")

			out, err := r.removeOp(t, map[string]any{"operation": "dispose", "id": id, "force": true, "keep_branch": keepBranch})
			if err != nil {
				t.Fatalf("dispose force: %v", err)
			}
			if warning, _ := out["warning"].(string); !strings.Contains(warning, head) {
				t.Errorf("warning %q does not name %s", warning, head)
			}
			if laneWorktreePresent(lanePath) {
				t.Error("lane folder survived")
			}
		})
	}
}

// With the folder deleted, git's worktree record is all that holds a detached
// HEAD: keep_branch refuses without force, as remove does.
func TestDisposeKeepBranch_DeletedFolderWithDetachedCommits(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
	wtGit(t, lanePath, "checkout", "--detach")
	commitStableLaneChange(t, lanePath)
	head := strings.TrimSpace(wtGit(t, lanePath, "rev-parse", "HEAD"))
	wtGit(t, r.mainRoot, "worktree", "unlock", lanePath)
	if err := os.RemoveAll(lanePath); err != nil {
		t.Fatal(err)
	}

	if _, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{KeepBranch: true}); err == nil {
		t.Fatal("disposed a lane whose record alone holds commits")
	}
	assertStableWorktreeResumable(t, r.s.delegateController, id, true)

	res, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{Force: true, KeepBranch: true})
	if err != nil {
		t.Fatalf("dispose force: %v", err)
	}
	if !strings.Contains(res.Warning, head) {
		t.Errorf("warning %q does not name %s", res.Warning, head)
	}
}

// A git failure while counting is reported as that failure.
func TestGuardUnreferencedCommits_GitFailureIsReported(t *testing.T) {
	t.Parallel()
	failure := errors.New("git broke")
	run := worktree.GitRunner(func(...string) (string, error) { return "", failure })
	porcelain := []worktree.PorcelainEntry{{Path: "/lane", Head: "abc", Detached: true}}

	if _, err := guardUnreferencedCommits(run, "dispose", porcelain, "/lane", false); !errors.Is(err, failure) {
		t.Errorf("err = %v, want the git failure", err)
	}
}

func TestDisposeKeepBranch_HalfRemovedUnmergedLane(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
	commitStableLaneChange(t, lanePath)
	tip := laneTip(t, r, canaryLaneBranch)
	halfRemoveLane(t, r, lanePath)

	res, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{KeepBranch: true})
	if err != nil {
		t.Fatalf("dispose keep_branch: %v", err)
	}
	if !res.BranchKept || laneTip(t, r, canaryLaneBranch) != tip {
		t.Errorf("result = %+v, want the branch kept at %s", res, tip)
	}
	sc, err := worktree.ReadSidecar(r.metaDir(t, r.canonicalMain(t)), id)
	if err != nil || !sc.WorktreeRemoved || sc.TipSHAAtRemoval != tip {
		t.Errorf("sidecar = %+v err=%v, want a removal record at %s", sc, err, tip)
	}
}

func TestDisposeKeepBranch_ToolArgumentAndResult(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
	commitStableLaneChange(t, lanePath)

	// removeOp runs any manage_worktree operation; the argument overrides it.
	out, err := r.removeOp(t, map[string]any{"operation": "dispose", "id": id, "keep_branch": true})
	if err != nil {
		t.Fatalf("dispose keep_branch: %v", err)
	}
	if out["branch"] != canaryLaneBranch || out["branch_kept"] != true {
		t.Errorf("tool result = %v, want branch %s kept", out, canaryLaneBranch)
	}
	if laneWorktreePresent(lanePath) || !r.branchExists(t, canaryLaneBranch) {
		t.Error("want the folder gone and the branch kept")
	}
}
