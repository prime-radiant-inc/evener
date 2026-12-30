package transcriptsearch

import (
	"os"
	"path/filepath"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/identifier"
)

func (r *projectNameResolver) resolveMainRoot(dir string) string {
	// Delegated, not duplicated: this wrapper exists for callers that only want
	// the display name, and it must not get its own cache or its own walk. The
	// resolver's memo is the one cache, so refusal survives in one place.
	root, _ := r.mainRootOutcome(dir)
	return root
}

// resolveFullyClean resolves path through its symlinks, including the spelling
// identifier.ResolveClean falls back to when the whole path cannot be resolved.
// That fallback is a plain Clean, and it can still name a symlink itself: a
// recorded path ending in a removed component followed by ".." cleans to the
// link, and a walk started there climbs the link's lexical parents instead of
// the checkout the link points into. A path that resolves on the first attempt
// is returned unchanged.
func resolveFullyClean(path string) string {
	for {
		clean, resolved := identifier.ResolveCleanOK(path)
		if resolved || clean == path {
			return clean
		}
		path = clean
	}
}

// mainRootOutcome answers dir's main checkout, resolving the spelling fully
// first so a caller may pass the recorded path as it was written.
func (r *projectNameResolver) mainRootOutcome(dir string) (root string, refused bool) {
	return r.mainRootOutcomeClean(resolveFullyClean(dir))
}

// mainRootOutcomeClean answers a fully resolved directory's main checkout through
// this search's per-directory reuse, walking from clean upward on a miss. clean
// must be resolveFullyClean output: a spelling that only resolved lexically can
// still name a link. The key is the resolved spelling, so two spellings of one
// directory share one entry.
//
// The walk resolves the main checkout from the .git layout alone, never by
// running Git. Transcript search is read-only and its inputs are
// workspace-controlled: a recorded restore root can sit inside a repository the
// user checked out, and the command runner prepends workspace directories to
// PATH, so any `git` invocation here would run a repository-supplied executable
// with the daemon's permissions. None of that is acceptable for a label, so
// there is no fall-through to a second resolver: this answers, or it reports a
// refusal, or it reports absence. Every ".git" shape has one row in mainRootAt.
//
//   - .git directory, or a symlink whose target is a directory: the checkout's
//     own Git directory, so the directory is its own main root.
//   - regular pointer file, or a symlink to one: a linked-worktree pointer
//     names the main checkout, a submodule pointer names this checkout. Both
//     are validated against the layout before either answer is used.
//   - symlink that does not resolve, FIFO, socket, device: refused.
//   - pointer larger than any pointer, or unreadable: refused.
//   - no .git in this directory or any ancestor: absent.
//
// An entry that was read and refused is terminal: it never collapses into "no
// repository here", because only absence licenses treating the directory as a
// project of its own. Refusal is stored beside the root, never folded into it.
func (r *projectNameResolver) mainRootOutcomeClean(clean string) (root string, refused bool) {
	if outcome, ok := r.mainRoots[clean]; ok {
		return outcome.root, outcome.refused
	}
	dir := clean
	for {
		if resolved, found := mainRootAt(dir); found {
			root, refused = resolved, resolved == ""
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	r.mainRootLookups++
	r.mainRoots[clean] = mainRootResult{root: root, refused: refused}
	return root, refused
}

// resolveMainRootWithin is mainRootOutcomeClean's walk confined to root: it asks
// root and the directories beneath it and never climbs past root. A
// state-managed lane stops here, because the lane's identity is recorded in the
// state directory, not in whichever repository happens to enclose it: once the
// lane's checkout is deleted it has no .git to stop an unbounded walk, and the
// walk would climb past the lane root and answer with the enclosing checkout.
//
// A live lane still resolves, because its own .git pointer names the main
// checkout and that pointer is read here.
func resolveMainRootWithin(dir, root string) string {
	// Resolved here as well as at the callers, because a boundary computed from an
	// unresolved path describes the link rather than the lane: the walk would
	// compare an alias against a lane root it does not lexically contain, climb
	// past the boundary, and leave the lane's identity to whatever encloses it.
	//
	// Each side is resolved through its EXISTING components only. Full path
	// resolution fails once any component is missing, and a recorded directory
	// that names a DELETED subdirectory of a surviving lane is exactly that: the
	// missing tail keeps its original spelling while the lane root resolves to its
	// physical one, the two stop comparing equal, and the walk climbs straight
	// past the boundary into the checkout enclosing the state dir.
	//
	// Resolving the nearest existing ancestor and re-appending the missing
	// components puts both sides in the same spelling. Doing it by passing the
	// joined path to EvalSymlinks would not: that call fails for the whole path,
	// so even the ancestor would come back unresolved.
	clean := worktree.CanonicalOrClean(dir)
	root = worktree.CanonicalOrClean(root)
	if !pathWithin(clean, root) {
		// Containment is the boundary's whole guarantee, so it is checked before
		// the first step rather than trusted from the comparison above. A recorded
		// path that does not sit at or under its lane root is not that lane's
		// directory, and walking it would answer with whatever encloses it.
		return ""
	}
	for {
		if resolved, found := mainRootAt(clean); found {
			return resolved
		}
		if clean == root {
			return ""
		}
		parent := filepath.Dir(clean)
		if parent == clean {
			return ""
		}
		clean = parent
	}
}

// mainRootAt answers for one directory from its own .git entry. found is false
// only when that entry is absent: an entry that exists and is refused answers
// with the empty root and found true, so no caller climbs past a checkout whose
// shape has already been decided. Absence is os.IsNotExist, never any other
// error, because a read that failed did not establish that nothing is there.
func mainRootAt(dir string) (root string, found bool) {
	gitPath := filepath.Join(dir, ".git")
	info, err := os.Lstat(gitPath)
	switch {
	case err != nil:
		return "", !os.IsNotExist(err)
	case info.IsDir():
		return identifier.ResolveClean(dir), true
	case info.Mode()&os.ModeSymlink != 0:
		// A symlink is followed once, here, so the two shapes a legitimate link
		// can hold are decided explicitly: a directory (a relocated .git
		// directory) and a regular pointer file. Anything else it resolves to —
		// or a link that resolves to nothing — is refused.
		target, evalErr := filepath.EvalSymlinks(gitPath)
		if evalErr != nil {
			return "", true
		}
		targetInfo, statErr := os.Stat(target)
		if statErr != nil {
			return "", true
		}
		if targetInfo.IsDir() {
			return identifier.ResolveClean(dir), true
		}
		if !targetInfo.Mode().IsRegular() {
			return "", true
		}
		return mainRootFromPointerFile(dir, gitPath), true
	default:
		return mainRootFromPointerFile(dir, gitPath), true
	}
}

// mainRootFromPointerFile answers for a regular ".git" pointer file: a
// linked-worktree pointer names the main checkout, a submodule pointer names
// this checkout, and anything else is "". The read is bounded and nonblocking
// and never runs a process; a refusal is final here and is never passed to a
// second resolver.
func mainRootFromPointerFile(dir, gitPath string) string {
	content, readErr := execenv.ReadGitPointerFile(gitPath)
	if readErr != nil {
		return ""
	}
	pointer := string(content)
	if root, ok := identifier.MainRootFromGitdirPointer(pointer, dir); ok {
		if identifier.ValidateLinkedWorktreePointer(pointer, dir, root) == nil {
			return identifier.ResolveClean(root)
		}
		return ""
	}
	if _, ok := identifier.ParseGitdirPointer(pointer); ok {
		if identifier.ValidateSubmodulePointer(pointer, dir) != nil {
			return ""
		}
		return identifier.ResolveClean(dir)
	}
	return ""
}

// repoBasename returns the final path segment of a git origin URL, stripping a
// trailing ".git". It handles both scp-style ("git@host:owner/repo.git") and URL
// forms by splitting on both "/" and ":".
func repoBasename(origin string) string {
	origin = strings.TrimSuffix(origin, "/")
	origin = strings.TrimSuffix(origin, ".git")
	if i := strings.LastIndexAny(origin, "/:"); i >= 0 {
		origin = origin[i+1:]
	}
	return origin
}
