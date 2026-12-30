package agent

import (
	"os"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/worktree"
)

// Commits made on a detached HEAD have no ref, so removing the lane folder
// leaves them unreferenced.
func TestWorktreeRemove_DetachedHeadCommitsNeedForce(t *testing.T) {
	t.Parallel()
	// onBranch keeps a second ref on the commit, so removal loses nothing.
	for _, tc := range []struct {
		name     string
		args     map[string]any
		onBranch bool
		removed  bool
	}{
		{name: "refused", args: map[string]any{}},
		{name: "refused with delete_branch", args: map[string]any{"delete_branch": true}},
		{name: "refused with force_dirty", args: map[string]any{"force_dirty": true}},
		{name: "force discards", args: map[string]any{"force": true}, removed: true},
		{name: "commit held by a branch", args: map[string]any{}, onBranch: true, removed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			lanePath, tip := r.commitDetachedLane(t)
			if tc.onBranch {
				wtGit(t, lanePath, "branch", "holder")
			}

			tc.args["name"] = "lane"
			_, err := r.removeOp(t, tc.args)

			if tc.removed {
				if err != nil || worktree.CheckoutPresent(lanePath) {
					t.Fatalf("remove: err=%v, lane present=%t, want removed", err, worktree.CheckoutPresent(lanePath))
				}
				return
			}
			if err == nil || !worktree.CheckoutPresent(lanePath) {
				t.Fatalf("remove: err=%v, lane present=%t, want a refusal", err, worktree.CheckoutPresent(lanePath))
			}
			if got := strings.TrimSpace(wtGit(t, lanePath, "rev-parse", "HEAD")); got != tip {
				t.Errorf("lane HEAD = %s, want %s", got, tip)
			}
			if !r.branchExists(t, "lane") {
				t.Error("refusal deleted the lane branch")
			}
		})
	}
}

// Forcing past detached-HEAD commits names the commit, so it can be recovered.
func TestWorktreeRemove_ForceReportsDiscardedDetachedHead(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	_, tip := r.commitDetachedLane(t)

	out, err := r.removeOp(t, map[string]any{"name": "lane", "force": true})
	if err != nil {
		t.Fatalf("remove: %v", err)
	}
	if warning, _ := out["warning"].(string); !strings.Contains(warning, tip) {
		t.Errorf("warning = %q, want the discarded HEAD %s", warning, tip)
	}
}

// A lane with nothing for HEAD to lose is removable without force.
func TestWorktreeRemove_NoHeadCommitToLose(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		args    map[string]any
		prepare func(t *testing.T, lanePath string)
	}{
		{name: "unborn HEAD", args: map[string]any{}, prepare: func(t *testing.T, lanePath string) {
			wtGit(t, lanePath, "switch", "--orphan", "empty")
		}},
		{name: "folder already gone", args: map[string]any{"force_dirty": true}, prepare: func(t *testing.T, lanePath string) {
			if err := os.RemoveAll(lanePath); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			lanePath := r.createExitedLane(t)
			tc.prepare(t, lanePath)
			tc.args["name"] = "lane"

			if _, err := r.removeOp(t, tc.args); err != nil {
				t.Fatalf("remove: %v", err)
			}
		})
	}
}

// createExitedLane creates the managed worktree "lane" and leaves it.
func (r *wtRepo) createExitedLane(t *testing.T) string {
	t.Helper()
	created, err := r.create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit: %v", err)
	}
	return created["path"].(string)
}

func (r *wtRepo) commitDetachedLane(t *testing.T) (path, tip string) {
	t.Helper()
	path = r.createExitedLane(t)
	wtGit(t, path, "checkout", "--detach")
	commitStableLaneChange(t, path)
	return path, strings.TrimSpace(wtGit(t, path, "rev-parse", "HEAD"))
}

// With the folder moved away, the worktree record is the only thing holding the
// commits, and removing the lane drops it.
func TestWorktreeRemove_MissingFolderDetachedCommitsNeedForce(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		force   bool
		removed bool
	}{
		{name: "refused"},
		{name: "force discards", force: true, removed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			lanePath, tip := r.commitDetachedLane(t)
			if err := os.Rename(lanePath, lanePath+".moved"); err != nil {
				t.Fatal(err)
			}

			out, err := r.removeOp(t, map[string]any{"name": "lane", "force_dirty": true, "force": tc.force})

			recorded := strings.Contains(wtGit(t, r.mainRoot, "worktree", "list", "--porcelain"), "HEAD "+tip)
			if tc.removed {
				if err != nil || recorded {
					t.Fatalf("remove: err=%v, record present=%t, want removed", err, recorded)
				}
				if warning, _ := out["warning"].(string); !strings.Contains(warning, tip) {
					t.Errorf("warning = %q, want the discarded HEAD %s", warning, tip)
				}
				return
			}
			if err == nil || !recorded {
				t.Fatalf("remove: err=%v, record present=%t, want a refusal", err, recorded)
			}
		})
	}
}

// The registry record is the only trace of a detached HEAD once the lane folder
// is deleted, so `git worktree prune` must not drop it while it holds commits.
func TestSweep_RegistrySweepKeepsOnlyRecordOfDetachedCommits(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		commit bool
	}{
		{name: "unreferenced commits", commit: true},
		{name: "nothing to lose"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			lanePath := r.createExitedLane(t)
			wtGit(t, lanePath, "checkout", "--detach")
			if tc.commit {
				commitStableLaneChange(t, lanePath)
			}
			if err := os.RemoveAll(lanePath); err != nil {
				t.Fatal(err)
			}

			out, err := r.sweepOp(t)
			if err != nil {
				t.Fatalf("sweep: %v", err)
			}

			if got := out["registry_pruned"]; got != !tc.commit {
				t.Errorf("registry_pruned = %v, want %t", got, !tc.commit)
			}
		})
	}
}
