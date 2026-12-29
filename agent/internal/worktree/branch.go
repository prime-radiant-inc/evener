package worktree

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// BranchTip resolves the branch a lane's removal deletes, whose commits the
// lane's HEAD need not reach: another commit or branch may be checked out.
// exists is false when there is no such branch to delete.
func BranchTip(run GitRunner, branch string) (tip string, exists bool, err error) {
	out, err := run("rev-parse", "--verify", "refs/heads/"+branch)
	if err != nil {
		if gone, probeErr := BranchGone(run, branch); probeErr == nil && gone {
			return "", false, nil
		}
		return "", false, fmt.Errorf("resolving branch %q: %w", branch, err)
	}
	return strings.TrimSpace(out), true, nil
}

// BranchExists reports whether refs/heads/<name> already exists.
func BranchExists(run GitRunner, name string) bool {
	_, err := run("show-ref", "--verify", "--quiet", "refs/heads/"+name)
	return err == nil
}

// BranchGone reports whether refs/heads/<name> is confirmed absent. It uses
// for-each-ref, which exits 0 when the pattern matches nothing, so a non-nil
// error means the probe itself could not answer and callers must treat it as
// doubt, not as absence: unlike BranchExists, this distinguishes the two.
func BranchGone(run GitRunner, name string) (bool, error) {
	out, err := run("for-each-ref", "--format=%(refname)", "refs/heads/"+name)
	if err != nil {
		return false, err
	}
	// for-each-ref also matches a literal pattern as a prefix up to a slash, so
	// refs/heads/foo matches refs/heads/foo/bar. Only an exact refname line means
	// the branch itself still exists; a descendant line means foo is gone.
	want := "refs/heads/" + name
	for line := range strings.SplitSeq(out, "\n") {
		if strings.TrimSpace(line) == want {
			return false, nil
		}
	}
	return true, nil
}

// AheadCount returns how many commits the lane holds past its recorded
// base: the larger of its HEAD's count and, when branch is named, that
// branch's, whose commits need not be checked out. No disposal is decided on it,
// so an unresolvable HEAD count reports ok=false rather than a bogus 0.
// branchCounted reports that n covers the named branch too, without which a zero
// says nothing about the branch.
func AheadCount(run GitRunner, lanePath, baseSHA, branch string) (n int, branchCounted, ok bool) {
	count := func(tip string) (int, error) {
		return revListCount(run, "-C", lanePath, "rev-list", "--count", baseSHA+".."+tip)
	}
	n, err := count("HEAD")
	if err != nil {
		return 0, false, false
	}
	if branch != "" {
		if held, err := count("refs/heads/" + branch); err == nil {
			n, branchCounted = max(n, held), true
		}
	}
	return n, branchCounted, true
}

// revListCount runs a `rev-list --count` command and parses the number it
// prints.
func revListCount(run GitRunner, args ...string) (int, error) {
	out, err := run(args...)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(out))
}

// RecordOnlyCommits counts the commits a worktree's record alone holds: those of
// a detached HEAD that no branch, tag or remote ref reaches.
func RecordOnlyCommits(run GitRunner, entry PorcelainEntry) (int, error) {
	if !entry.Detached {
		return 0, nil
	}
	return revListCount(run, "rev-list", "--count", entry.Head, "--not", "--branches", "--tags", "--remotes")
}

// ResolveBase resolves baseRef to an explicit commit SHA against
// activeRoot. An absent base defaults to HEAD.
// baseRef is trimmed and rejected for whitespace, control characters, or a
// leading '-' before git sees it, so an option-like value can never be
// interpreted as a flag.
func ResolveBase(run GitRunner, activeRoot, baseRef string) (string, error) {
	ref := strings.TrimSpace(baseRef)
	if ref == "" {
		ref = "HEAD"
	}
	if strings.HasPrefix(ref, "-") {
		return "", fmt.Errorf("manage_worktree create: base_ref %q must not start with %q", ref, "-")
	}
	if strings.ContainsFunc(ref, func(r rune) bool { return r <= ' ' }) {
		return "", fmt.Errorf("manage_worktree create: base_ref %q must not contain whitespace or control characters", ref)
	}
	out, err := run("-C", activeRoot, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	sha := strings.TrimSpace(out)
	if err == nil && sha == "" {
		err = errors.New("git named no commit")
	}
	if err != nil {
		return "", fmt.Errorf("manage_worktree create: base_ref %q cannot be resolved to a commit from %s: %w", ref, activeRoot, err)
	}
	return sha, nil
}

// BranchAtRoot returns the branch checked out at root, or "" when root is on a
// detached HEAD.
func BranchAtRoot(run GitRunner, root string) string {
	out, err := run("-C", root, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// CheckoutLocation finds which worktree currently has refs/heads/<branch>
// checked out, for reporting sweep pass 2's "checked out at <path>" skip
// (spec §5 sweep 2). ok is false when no worktree has the branch checked out.
func CheckoutLocation(run GitRunner, branch string) (path string, ok bool) {
	entries, err := ReadPorcelain(run)
	if err != nil {
		return "", false
	}
	full := "refs/heads/" + branch
	for _, e := range entries {
		if e.Branch == full {
			return e.Path, true
		}
	}
	return "", false
}
