package transcriptsearch

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
)

// recordedProject answers what project a session's own recorded path names. It
// is the one predicate for "evidence is the path, not the checkout", because a
// recognized managed path is evidence even when what it points at is gone. Both
// the row's own bounds and a sibling's are decided by it, so the two can never
// disagree about what a recorded path proves.
//
// A lane whose checkout is gone must not be walked past: the walk answers with
// whichever repository encloses the state directory, which would both invent an
// affiliation the lane never had and reject its surviving record — the saved
// origin — as conflicting. Confined to the lane root, a deleted lane still
// names the project its path records.
func (r *projectNameResolver) recordedProject(m schema.SessionMeta, bucketDir string) (checkout, projectID string, ok, isLane bool) {
	return r.projectRecord(m, bucketDir)
}

// recordPaths lists the paths a session record carries, strongest first. A record
// is not one path: a session that entered a worktree keeps the root it entered
// from, the lane it entered, and the directory it runs in, and any of them can be
// the one that still says which project it belongs to. The restore root leads
// because it is the preferred display source, and the working directory trails
// because it is the loosest claim — but a field that establishes nothing is
// skipped rather than allowed to mask the ones after it.
func recordPaths(m schema.SessionMeta) []string {
	var paths []string
	for _, candidate := range []string{m.WorktreeRestoreRoot, m.WorktreePath, m.EnvInfo.WorkingDir} {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" {
			continue
		}
		if !slices.Contains(paths, candidate) {
			paths = append(paths, candidate)
		}
	}
	return paths
}

// recordedOrdinaryProject names the project an ORDINARY recorded path belonged
// to after the path itself is gone. Nothing on disk can answer then, so the
// recording does: an absolute path hashes to the same project ID a managed lane
// for it would have been created under, so offering that ID is a claim the row
// can check rather than a bare name it must trust.
//
// The hash is taken over the path with its SURVIVING PREFIX RESOLVED, because
// that is the form the ID was computed from when the lane was created. A
// checkout recorded through an existing symlinked ancestor — every macOS
// /var/... path, and any explicit link elsewhere — hashes to two different IDs
// depending on whether the link is followed: the canonical one while the
// checkout exists, and the lexical one once it is gone if the resolution falls
// back to the whole path. Resolving the prefix keeps the recovered ID equal to
// the ID the lane's own path stores, so the two can still be compared.
//
// It answers only for a path that is gone, and only for one that is not a state
// lane. A lane's leaf is a lane name, not a repository, and hashing a pruned
// lane's path would hand the row the lane name as a project label — a claim no
// evidence supports, and one a session-owned child has no project ID to refuse.
// The classification therefore comes from the structural lookup, like every
// other lane test in this file, rather than from the path's spelling.
//
// An existing directory's project comes from its Git ancestry, which is
// projectAt's answer and stays there: reading a surviving checkout here would
// give a second, weaker way to name the same thing, and the two could disagree.
func (r *projectNameResolver) recordedOrdinaryProject(m schema.SessionMeta, bucketDir string) (gone, projectID string) {
	for _, recorded := range recordPaths(m) {
		if !filepath.IsAbs(recorded) {
			continue
		}
		// The surviving prefix is resolved BEFORE the identity is hashed, so a
		// recorded path keeps the canonical spelling it had while it existed.
		clean := worktree.CanonicalOrClean(recorded)
		if isDirectory(clean) {
			return "", ""
		}
		if _, _, _, _, isLane := r.stateWorktreeOwner(clean, bucketDir); isLane {
			continue
		}
		return clean, identifier.ProjectFromCanonicalPath(clean).ID
	}
	return "", ""
}

// projectRecord answers what a session's record names, trying each recorded path
// in strength order. The first path that names a project answers. A path that
// establishes nothing — relative to a directory nobody recorded, gone, refused,
// or a lane whose project its path does not carry — is no evidence about the
// record's project, and it does not veto the fields after it.
//
// This is the one place that decides it, for the row itself, for its parent and
// for a sibling: a record consulted through a single preferred field answers
// differently depending on which field a display preference picked.
func (r *projectNameResolver) projectRecord(m schema.SessionMeta, bucketDir string) (checkout, projectID string, ok, isLane bool) {
	recordIsLane := false
	for _, recorded := range recordPaths(m) {
		checkout, projectID, ok, lane, _ := r.projectAt(recorded, bucketDir)
		r.pathResolutions++
		if ok {
			return checkout, projectID, true, lane
		}
		if lane {
			// Still remembered when nothing answers: the record names a state lane
			// in at least one field, so its leaf is a lane name and never a
			// repository, whatever the other fields say.
			recordIsLane = true
		}
	}
	return "", "", false, recordIsLane
}

// projectAt is recordedProject's rule, applied to a path. checkout is the
// project's root, empty when the path names no directory that still exists.
// projectID is the project the recording itself declares, and is never empty
// when ok is true: a managed lane keeps <stateDir>/worktrees/<projectID>/<lane>
// after its checkout is deleted, so the ID a lane belonged to survives the
// deletion even though nothing is left on disk to resolve. ok distinguishes
// "this path identifies a project" from "it identifies none". An ordinary
// directory identifies its own project; a state lane whose checkout is gone
// identifies the project its path records, which is why deleting a worktree does
// not erase which one it served.
//
// isLane reports that the recording names a state-managed lane rather than an
// ordinary directory, decided once by the structural lookup that reads it. Every
// caller that has to tell those two apart takes the answer from here: an alias to
// a lane is still a lane, and re-deriving the classification from the recorded
// path would call the alias an ordinary directory and offer its leaf as a
// project.
//
// hasGitRoot reports that a Git layout, not the bare directory, supplied
// checkout. It is the difference between "this directory belongs to a repository
// that named it" and "this directory is all that is left" — two answers that
// share a checkout value but not a display name, because only the first has a
// repository name to show. A caller deciding a LABEL asks; a caller deciding an
// ID does not, since the canonical directory is the identity either way.
func (r *projectNameResolver) projectAt(recorded, bucketDir string) (checkout, projectID string, ok, isLane, hasGitRoot bool) {
	recorded = strings.TrimSpace(recorded)
	if recorded == "" {
		return "", "", false, false, false
	}
	// A relative record names no checkout. Project identity is a hash of an
	// absolute canonical path, so hashing a relative one invents an identity that
	// belongs to no repository — and the answer would depend on this process's
	// working directory, which is not the directory the session ran in. Records are
	// written absolute now; a record from before that is no evidence, not a
	// conflicting one, so the parent or a sibling can still answer.
	if !filepath.IsAbs(recorded) {
		return "", "", false, false, false
	}
	// Resolve the alias before anything walks this path. A recorded working
	// directory can be a symlink into a checkout, and a Git walk over the
	// symlink's own lexical parents misses the repository's .git entirely; the
	// surviving directory is then canonicalized as if it were a project of its
	// own. Walking where the path really points keeps a sibling's saved origin from
	// being rejected as conflicting evidence.
	//
	// A path that cannot be resolved as a whole falls back to its lexical Clean,
	// which can still name a link; resolveFullyClean resolves that spelling too.
	clean := resolveFullyClean(recorded)
	if _, laneRoot, _, managedProjectID, isLane := r.stateWorktreeOwner(clean, bucketDir); isLane {
		if root := resolveMainRootWithin(clean, laneRoot); root != "" {
			return root, identifier.ProjectFromCanonicalPath(identifier.ResolveClean(root)).ID, true, true, true
		}
		if managedProjectID != "" {
			return "", managedProjectID, true, true, false
		}
		return "", "", false, true, false
	}
	// Outside a recognized state lane, a Git ancestor only describes this path if
	// the path is still there. A recorded checkout that has since been removed
	// leaves nothing behind, and the walk then finds whichever repository happens
	// to enclose the empty space — an affiliation the deleted directory never had.
	// Absence of a path proves nothing about its project, so it is no evidence:
	// not a root, and not a conflict that would veto a sibling's saved origin.
	//
	// A lane keeps its recorded project ID across deletion and is handled above,
	// which is why this check is confined to the ordinary-directory branch.
	exists, statErr := os.Stat(clean)
	if statErr != nil || !exists.IsDir() {
		return "", "", false, false, false
	}
	root, refused := r.mainRootOutcomeClean(clean)
	if root != "" {
		return root, identifier.ProjectFromCanonicalPath(identifier.ResolveClean(root)).ID, true, false, true
	}
	if refused {
		// The walk reached a directory whose .git entry exists and was refused — a
		// dangling symlink, a FIFO, an oversized or malformed pointer. That is not
		// "no repository here": it is a checkout whose identity could not be read.
		// Treating the surviving directory as a project of its own would invent an
		// identity for it, and then contradict a sibling's saved origin that names
		// the repository this checkout actually belongs to. So this path proves
		// nothing either way, and the origin stays eligible.
		return "", "", false, false, false
	}
	// No .git anywhere above it, but the directory is really there — the stat above
	// established that: it is its own project, and that project is what its
	// canonical path names.
	canonical := identifier.ResolveClean(clean)
	return canonical, identifier.ProjectFromCanonicalPath(canonical).ID, true, false, false
}
