package agent

import (
	"context"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/worktree"
)

// The branch keeps its commit even though the clean checkout is back at base.
func (r *wtRepo) seedOffHeadLane(t *testing.T, foreign bool) (delegateID, lanePath, tip string) {
	t.Helper()
	var baseSHA string
	if foreign {
		delegateID, lanePath, baseSHA = r.seedForeignUnlockedLaneOnBranch(t, canaryLaneBranch)
	} else {
		delegateID, lanePath, baseSHA = r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
	}
	commitStableLaneChange(t, lanePath)
	tip = strings.TrimSpace(wtGit(t, lanePath, "rev-parse", "HEAD"))
	wtGit(t, lanePath, "checkout", "--detach", baseSHA)
	return delegateID, lanePath, tip
}

// A lane kept for its branch's commits must report them, though its HEAD is at
// the base.
func TestLaneAheadCountIncludesBranchCommitsNotCheckedOut(t *testing.T) {
	t.Parallel()
	t.Run("list", func(t *testing.T) {
		r := newWorktreeRepo(t)
		delegateID, _, _ := r.seedOffHeadLane(t, false)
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
		r := newWorktreeRepo(t)
		_, lanePath, _ := r.seedOffHeadLane(t, false)
		report := r.s.delegateWorktreeReport("worktree", lanePath)
		if report == nil || report.Ahead != 1 {
			t.Errorf("report = %+v, want Ahead 1", report)
		}
	})
}

// A delegate that commits on its lane branch and then checks out the base
// leaves a clean lane whose HEAD has nothing new. Every collector deletes the
// lane branch, so each must judge the branch's commits too.
func TestLaneBranchCommitsSurviveCollectorsWhenHeadIsAtBase(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		foreign bool
		collect func(t *testing.T, r *wtRepo, delegateID, lanePath string)
	}{
		{name: "dispose", collect: func(t *testing.T, r *wtRepo, delegateID, _ string) {
			if _, err := r.s.worktreeDispose(context.Background(), delegateID, worktree.DisposeOptions{}); err == nil {
				t.Error("dispose accepted a lane whose branch holds unmerged commits")
			}
		}},
		{name: "session close", collect: func(_ *testing.T, r *wtRepo, _, _ string) {
			r.s.disposeDelegateLanesAtClose(context.Background())
		}},
		{name: "residue sweep", foreign: true, collect: func(t *testing.T, r *wtRepo, delegateID, _ string) {
			r.ageBeyondGrace(t, delegateID)
			r.s.runLaneResidueSweep(context.Background())
		}},
		{name: "sweep", foreign: true, collect: func(t *testing.T, r *wtRepo, _, _ string) {
			if _, err := r.sweepOp(t); err != nil {
				t.Fatalf("sweep: %v", err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			delegateID, lanePath, tip := r.seedOffHeadLane(t, tc.foreign)

			tc.collect(t, r, delegateID, lanePath)

			if !r.branchExists(t, canaryLaneBranch) {
				t.Fatal("the branch holding unmerged commits was deleted")
			}
			if got := strings.TrimSpace(wtGit(t, r.mainRoot, "rev-parse", canaryLaneBranch)); got != tip {
				t.Errorf("branch tip = %s, want %s", got, tip)
			}
			if !worktree.CheckoutPresent(lanePath) {
				t.Error("the lane was removed")
			}
		})
	}
}
