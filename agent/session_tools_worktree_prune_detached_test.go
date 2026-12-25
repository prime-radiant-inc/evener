package agent

import (
	"os"
	"testing"
)

// The registry record is the only trace of a detached HEAD once the lane folder
// is deleted, so `git worktree prune` must not drop it while it holds commits.
func TestPrune_RegistrySweepKeepsOnlyRecordOfDetachedCommits(t *testing.T) {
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

			out, err := r.pruneOp(t)
			if err != nil {
				t.Fatalf("prune: %v", err)
			}

			if got := out["registry_pruned"]; got != !tc.commit {
				t.Errorf("registry_pruned = %v, want %t", got, !tc.commit)
			}
		})
	}
}
