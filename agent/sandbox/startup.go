package sandbox

import (
	"fmt"
	"path/filepath"
)

// EnforcementLine returns the single startup line that states, loudly, exactly
// what a sandboxed session enforces on this host: the backend, the mode, the
// network decision, that credential/secret paths are masked, and how the language
// caches are served (shared-read/private-write vs a fully private redirect), in
// plain words rather than cache-implementation jargon. It names the MODE, not the
// --sandbox flag, so it reads truthfully for a per-delegate box too. An off /
// unenforced policy returns "" — there is no containment to announce. Printed from
// the RESOLVED policy so it can never overstate what the host actually enforces.
func EnforcementLine(rp ResolvedPolicy) string {
	if !rp.Enforced() {
		return ""
	}
	if rp.Unconfirmed() {
		return "sandbox: bwrap unconfirmed (check timed out); will recheck on first use"
	}
	net := "off"
	if rp.Network {
		net = "on"
	}
	line := fmt.Sprintf("sandbox: %s enforcing %s (network %s, secrets masked, cache %s)",
		rp.Backend, rp.Mode, net, cacheDescription(rp.CacheStrategy))
	if rp.Git.narrowedFrom != "" {
		line += "; " + rp.Git.narrowed()
	}
	if rp.Git.OutsideRefused {
		line += "; " + rp.Git.outsideRefusal()
	}
	return line
}

// narrowed says which folder of a repository is writable, and what git can do there
// (narrowedTo).
func (l GitLayout) narrowed() string {
	git := "git can commit files under it"
	if l.Kind == NonGit {
		git = "its git metadata is not granted"
	}
	return fmt.Sprintf("the writable workspace is %s, not its whole repository at %s, which holds evener's state; %s",
		l.WorktreeRoot, l.narrowedFrom, git)
}

// outsideRefusal says why the git dir of an OutsideRefused layout is not granted,
// and what the user can do to grant it.
func (l GitLayout) outsideRefusal() string {
	notGranted := fmt.Sprintf("git metadata at %s is not granted because ", l.GitDir)
	if l.pointerLinked() {
		return notGranted + fmt.Sprintf("the path in %s goes through a link (to grant it, make that file say: gitdir: %s)",
			filepath.Join(l.WorktreeRoot, ".git"), l.GitDir)
	}
	notGranted += "it does not point back to this workspace"
	switch l.Kind {
	case LinkedWorktree:
		notGranted += " (git worktree repair re-links a moved worktree)"
	case MainCheckout:
		notGranted += fmt.Sprintf(" (to grant it, link .git directly to it and run git config core.worktree %s)", l.WorktreeRoot)
	}
	return notGranted
}

// cacheDescription renders the cache strategy for the enforcement line in plain
// words: an overlay reads the real host caches and keeps writes private; a
// session-private strategy redirects the caches into a private per-session dir; a
// mode that never writes caches needs none.
func cacheDescription(c CacheStrategy) string {
	switch c {
	case CacheOverlay:
		return "shared-read/private-write"
	case CacheSessionPrivate:
		return "private"
	default:
		return "none"
	}
}
