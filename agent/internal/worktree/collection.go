package worktree

import (
	"fmt"
	"strings"
)

// Collection selects the evidence needed to discard commits. Only an explicit
// request can accept patch equivalence or a remote-tracking ref as proof.
type Collection uint8

const (
	Automatic Collection = iota
	Explicit
)

// CheckLane judges the checked-out HEAD and the branch that removal would
// delete. They need not point to the same commit. A sweep reads the checkout
// through its lane grant and the branch through the repository's control root.
func (c Collection) CheckLane(laneRun, branchRun GitRunner, path string, sc Sidecar) (bool, string, error) {
	ok, head, reason, err := c.checkHead(laneRun, path, sc)
	if err != nil || !ok {
		return ok, reason, err
	}
	if ok, why, err := c.checkBranch(branchRun, head, sc); err != nil || !ok {
		return ok, why, err
	}
	return true, reason, nil
}

func (c Collection) checkHead(run GitRunner, path string, sc Sidecar) (bool, string, string, error) {
	if c != Explicit {
		head, ok, err := laneHeadAutoCollectible(run, path, sc.BaseSHA, sc.MergeTarget)
		ok, reason, err := autoCollectibleVerdict(ok, err)
		return ok, head, reason, err
	}
	clean, offending, err := CleanTree(run, path)
	if err != nil {
		return false, "", "status check failed: " + err.Error(), err
	}
	if !clean {
		return false, "", "dirty: " + strings.Join(offending, ", "), nil
	}
	out, err := run("-C", path, "rev-parse", "HEAD")
	if err != nil {
		return false, "", "rev-parse HEAD failed: " + err.Error(), err
	}
	head := strings.TrimSpace(out)
	ok, reason, err := c.CheckTip(run, head, sc)
	return ok, head, reason, err
}

// A branch confirmed absent, or still at the already checked HEAD, needs no
// further proof. A failed lookup alone never proves absence.
func (c Collection) checkBranch(run GitRunner, head string, sc Sidecar) (bool, string, error) {
	tip, exists, err := BranchTip(run, sc.BranchOrName())
	if err != nil {
		return false, "branch check failed: " + err.Error(), err
	}
	if !exists || tip == head {
		return true, "", nil
	}
	return c.CheckTip(run, tip, sc)
}

// CheckTip judges a resolved commit, including a branch left without a checkout.
func (c Collection) CheckTip(run GitRunner, tip string, sc Sidecar) (bool, string, error) {
	if c != Explicit {
		return autoCollectibleVerdict(laneAutoCollectibleBranch(run, tip, sc.BaseSHA, sc.MergeTarget))
	}
	ok, reason, err := disposableReason(run, tip, sc.BaseSHA, sc.MergeTarget)
	if err != nil {
		return false, "merge check failed: " + err.Error(), err
	}
	return ok, reason, nil
}

// disposableReason checks the recorded merge target, never the current HEAD.
// An unchanged tip needs no merge evidence, even if the target is gone.
func disposableReason(run GitRunner, tip, baseSHA, mergeTarget string) (disposable bool, reason string, err error) {
	if tip == baseSHA {
		return true, "unchanged", nil
	}
	mr, err := Merged(run, tip, mergeTarget, baseSHA)
	if err != nil {
		return false, "", err
	}
	switch {
	case mr.Merged:
		return true, fmt.Sprintf("merged (%s)", mr.Arm), nil
	case mr.TargetUnknown:
		return false, "merge target unknown", nil
	default:
		return false, "unmerged", nil
	}
}

// autoCollectibleVerdict attaches the sweep's skip reason to an automatic check.
func autoCollectibleVerdict(ok bool, err error) (bool, string, error) {
	if err != nil {
		return false, "auto-collectible check failed: " + err.Error(), err
	}
	if !ok {
		return false, "not auto-collectible", nil
	}
	return true, "auto-collectible", nil
}

// A branch can hold work even if its checkout is gone or points elsewhere.
// Automatic collection requires an unchanged tip or local ancestry.
func laneAutoCollectibleBranch(run GitRunner, tip, baseSHA, mergeTarget string) (bool, error) {
	if strings.TrimSpace(tip) == baseSHA {
		return true, nil
	}
	m, err := MergedAncestryLocal(run, strings.TrimSpace(tip), mergeTarget)
	if err != nil {
		return false, err
	}
	return m.Merged, nil
}

// Automatic collection also requires a clean checkout. Return the checked HEAD
// so the caller can tell whether the branch needs a separate ancestry check.
func laneHeadAutoCollectible(run GitRunner, lanePath, baseSHA, mergeTarget string) (headSHA string, collectible bool, err error) {
	unchanged, err := Unchanged(run, lanePath, baseSHA)
	if err != nil {
		return "", false, err
	}
	if unchanged {
		return baseSHA, true, nil
	}
	clean, _, err := CleanTree(run, lanePath)
	if err != nil {
		return "", false, err
	}
	if !clean {
		return "", false, nil // a dirty lane is never auto-collectible
	}
	tip, err := run("-C", lanePath, "rev-parse", "HEAD")
	if err != nil {
		return "", false, err
	}
	head := strings.TrimSpace(tip)
	m, err := MergedAncestryLocal(run, head, mergeTarget)
	if err != nil {
		return "", false, err
	}
	return head, m.Merged, nil
}
