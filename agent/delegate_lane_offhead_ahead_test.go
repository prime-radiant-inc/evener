package agent

import (
	"context"
	"testing"
)

// A lane kept for its branch's commits must report them, though its HEAD is at
// the base.
func TestLaneAheadCountIncludesBranchCommitsNotCheckedOut(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	delegateID, lanePath, baseSHA := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
	commitStableLaneChange(t, lanePath)
	wtGit(t, lanePath, "checkout", "--detach", baseSHA)

	t.Run("list", func(t *testing.T) {
		res, err := r.s.worktreeList(context.Background())
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		for _, e := range res.Entries {
			if e.DelegateID == delegateID {
				if e.AheadCommits != 1 {
					t.Errorf("AheadCommits = %d, want 1", e.AheadCommits)
				}
				return
			}
		}
		t.Fatalf("lane %s not listed", delegateID)
	})
	t.Run("delegate result", func(t *testing.T) {
		report := r.s.delegateWorktreeReport("worktree", lanePath)
		if report == nil || report.Ahead != 1 {
			t.Errorf("report = %+v, want Ahead 1", report)
		}
	})
}
