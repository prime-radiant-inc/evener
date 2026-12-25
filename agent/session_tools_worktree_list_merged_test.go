package agent

import (
	"context"
	"strings"
	"testing"
)

// Merged speaks for the same commits AheadCommits counts: HEAD's and the lane
// branch's.
func TestWorktreeList_MergedJudgesBranchAndHead(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// branchMovesOn adds an unmerged commit after the merged one.
		branchMovesOn bool
		headAtBase    bool
		merged        bool
		ahead         int
	}{
		{name: "merged HEAD, unmerged branch", branchMovesOn: true, ahead: 2},
		{name: "HEAD at base, merged branch", headAtBase: true, merged: true, ahead: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			delegateID, lanePath, baseSHA := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
			commitStableLaneChange(t, lanePath)
			wtGit(t, r.mainRoot, "merge", "--ff-only", canaryLaneBranch)
			head := strings.TrimSpace(wtGit(t, lanePath, "rev-parse", "HEAD"))
			if tc.branchMovesOn {
				wtGit(t, lanePath, "commit", "--allow-empty", "-m", "unmerged")
			}
			if tc.headAtBase {
				head = baseSHA
			}
			wtGit(t, lanePath, "checkout", "--detach", head)

			res, err := r.s.worktreeList(context.Background())
			if err != nil {
				t.Fatalf("list: %v", err)
			}
			for _, e := range res.Entries {
				if e.DelegateID == delegateID {
					if e.Merged != tc.merged || e.AheadCommits != tc.ahead {
						t.Errorf("Merged = %t, AheadCommits = %d; want %t, %d", e.Merged, e.AheadCommits, tc.merged, tc.ahead)
					}
					return
				}
			}
			t.Fatalf("lane %s not listed", delegateID)
		})
	}
}
