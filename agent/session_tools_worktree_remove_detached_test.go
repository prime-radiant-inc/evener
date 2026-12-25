package agent

import (
	"strings"
	"testing"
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
			created, err := r.removeOp(t, map[string]any{"operation": "create", "name": "lane"})
			if err != nil {
				t.Fatalf("create: %v", err)
			}
			lanePath := created["path"].(string)
			if _, err := r.removeOp(t, map[string]any{"operation": "exit"}); err != nil {
				t.Fatalf("exit: %v", err)
			}
			wtGit(t, lanePath, "checkout", "--detach")
			commitStableLaneChange(t, lanePath)
			tip := strings.TrimSpace(wtGit(t, lanePath, "rev-parse", "HEAD"))
			if tc.onBranch {
				wtGit(t, lanePath, "branch", "holder")
			}

			tc.args["name"] = "lane"
			_, err = r.removeOp(t, tc.args)

			if tc.removed {
				if err != nil || laneWorktreePresent(lanePath) {
					t.Fatalf("remove: err=%v, lane present=%t, want removed", err, laneWorktreePresent(lanePath))
				}
				return
			}
			if err == nil || !laneWorktreePresent(lanePath) {
				t.Fatalf("remove: err=%v, lane present=%t, want a refusal", err, laneWorktreePresent(lanePath))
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
