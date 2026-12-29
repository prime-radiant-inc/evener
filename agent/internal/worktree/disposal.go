package worktree

import (
	"fmt"
	"strings"
)

// DisposeOptions specifies what a disposal may give up or keep. By default
// disposal refuses lost work and deletes the branch only if safe.
type DisposeOptions struct {
	Force      bool // discard unmerged commits
	ForceDirty bool // discard uncommitted changes
	KeepBranch bool // remove the folder and keep the branch
}

// CheckCheckout applies the dirty-tree and ancestry checks before a
// stable delegate lane is removed.
func (opts DisposeOptions) CheckCheckout(run GitRunner, id, lanePath string, sc Sidecar) error {
	clean, _, cErr := CleanTree(run, lanePath)
	if cErr != nil {
		return fmt.Errorf("manage_worktree dispose: %s clean-tree check: %w", id, cErr)
	}
	if !clean && !opts.ForceDirty {
		return fmt.Errorf("manage_worktree dispose: %s has uncommitted changes; pass force_dirty to discard them", id)
	}

	if opts.KeepBranch {
		if branch := sc.BranchOrName(); !BranchExists(run, branch) {
			return fmt.Errorf("manage_worktree dispose: %s has no branch %s to keep", id, branch)
		}
		return nil
	}
	tipOut, tErr := run("-C", lanePath, "rev-parse", "HEAD")
	if tErr != nil {
		return fmt.Errorf("manage_worktree dispose: %s tip resolution: %w", id, tErr)
	}
	tip := strings.TrimSpace(tipOut)
	disposable, reason, dErr := disposableReason(run, tip, sc.BaseSHA, sc.MergeTarget)
	if dErr != nil {
		return fmt.Errorf("manage_worktree dispose: %s merge evaluation: %w", id, dErr)
	}
	if !disposable && !opts.Force {
		aheadDesc := "unmerged commit(s) unknown"
		if ahead, _, ok := AheadCount(run, lanePath, sc.BaseSHA, ""); ok {
			aheadDesc = fmt.Sprintf("%d unmerged commit(s)", ahead)
		}
		return fmt.Errorf("manage_worktree dispose: %s has %s (%s); merge them first or pass force to discard them", id, aheadDesc, reason)
	}
	if opts.Force {
		return nil
	}
	branch := sc.BranchOrName()
	ok, reason, bErr := Explicit.checkBranch(run, tip, sc)
	if bErr != nil {
		return fmt.Errorf("manage_worktree dispose: %s: %w", id, bErr)
	}
	if !ok {
		return fmt.Errorf("manage_worktree dispose: %s branch %s holds commits that are not checked out in the lane (%s); merge them first, keep them with keep_branch, or pass force to discard them", id, branch, reason)
	}
	return nil
}

// CheckRemainingBranch uses the control root when the checkout is gone but
// branch deletion is still pending. Keeping the branch needs no merge proof.
func (opts DisposeOptions) CheckRemainingBranch(run GitRunner, id string, sc Sidecar) error {
	if opts.KeepBranch {
		return nil
	}
	laneBranch := sc.BranchOrName()
	tipOut, tErr := run("rev-parse", "refs/heads/"+laneBranch)
	if tErr != nil {
		return fmt.Errorf("manage_worktree dispose: %s lane is gone and its branch tip could not be resolved: %w", id, tErr)
	}
	tip := strings.TrimSpace(tipOut)
	disposable, reason, dErr := disposableReason(run, tip, sc.BaseSHA, sc.MergeTarget)
	if dErr != nil {
		return fmt.Errorf("manage_worktree dispose: %s branch evaluation: %w", id, dErr)
	}
	if !disposable && !opts.Force {
		return fmt.Errorf("manage_worktree dispose: %s lane is half-removed (worktree gone, branch %s remains, %s); merge it or pass force to delete the branch", id, laneBranch, reason)
	}
	return nil
}

// CheckRecordOnlyCommits refuses op on a lane whose worktree record alone
// holds commits, whether or not its folder still exists. force goes ahead and
// gets a warning naming the HEAD to recover them from.
func CheckRecordOnlyCommits(run GitRunner, op string, porcelain []PorcelainEntry, target string, force bool) (warning string, err error) {
	entry, ok := EntryAt(porcelain, target)
	if !ok {
		return "", nil
	}
	n, err := RecordOnlyCommits(run, entry)
	if err != nil {
		if force {
			return "", nil //nolint:nilerr // force discards whether or not they can be counted
		}
		return "", fmt.Errorf("manage_worktree %s: checking for commits held only by HEAD: %w", op, err)
	}
	if n == 0 {
		return "", nil
	}
	if !force {
		return "", fmt.Errorf("manage_worktree %s: %s has %d commit(s) checked out that no branch holds; put them on a branch or pass force to discard them", op, target, n)
	}
	return fmt.Sprintf("Discarded %d commit(s) that no branch holds; recover them from %s.", n, entry.Head), nil
}
