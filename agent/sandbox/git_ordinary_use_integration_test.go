//go:build linux

package sandbox

import "testing"

func TestBwrapOrdinaryGitWorkSucceedsInEveryWorkspaceShape(t *testing.T) {
	checkOrdinaryGitWork(t, requireRealBwrap(t), "main checkout", "linked worktree", "submodule")
}
