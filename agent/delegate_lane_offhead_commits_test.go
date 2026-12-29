package agent

import (
	"context"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/worktree"
)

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
			var delegateID, lanePath, baseSHA string
			if tc.foreign {
				delegateID, lanePath, baseSHA = r.seedForeignUnlockedLaneOnBranch(t, canaryLaneBranch)
			} else {
				delegateID, lanePath, baseSHA = r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
			}
			commitStableLaneChange(t, lanePath)
			tip := strings.TrimSpace(wtGit(t, lanePath, "rev-parse", "HEAD"))
			wtGit(t, lanePath, "checkout", "--detach", baseSHA)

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
