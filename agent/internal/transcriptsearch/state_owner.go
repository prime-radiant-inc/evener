package transcriptsearch

import (
	"os"
	"path/filepath"
	"strings"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/identifier"
)

// stateWorktreeOwner classifies wd against the layouts an Evener state dir
// actually writes: <stateDir>/worktrees/<lane> for a managed worktree,
// <stateDir>/worktrees/<projectID>/<lane> for a managed one, and
// <stateDir>/sessions/<sid>/worktrees/<lane> for a delegate's. It returns the
// state dir wd sits in, the session whose metadata names the project, and the
// managed worktree's project segment. ok is false for every other path —
// including an ordinary directory that merely spells a "worktrees" segment.
//
// A path is only a state worktree when its directory is independently identified
// as a state bucket (isStateBucket). A workspace that merely spells the layout is
// not one, so wd keeps its own basename instead of being read as a state tree.
//
// The layouts are candidate interpretations, and each is validated on its own: a
// rejected reading must never consume the one that would have answered. A
// shared override such as --state-dir /srv/sessions/shared makes the path
// /srv/sessions/shared/worktrees/<projectID>/<lane> look session-owned, because
// "sessions" sits two components before "worktrees" and "shared" would be the
// owner. Validating that reading against /srv fails — and then the managed
// reading against the bucket the caller validated is still available.
func (r *projectNameResolver) stateWorktreeOwner(wd, bucketDir string) (stateDir, laneRoot, ownerSessionID, managedProjectID string, ok bool) {
	sep := string(filepath.Separator)
	clean := filepath.Clean(wd)
	parts := strings.Split(clean, sep)
	cleanBucket := filepath.Clean(bucketDir)
	for i := len(parts) - 1; i >= 1; i-- {
		// A lane must follow the worktrees segment: <lane>-less is not a worktree.
		if parts[i] != "worktrees" || i+1 >= len(parts) {
			continue
		}
		// A managed lane, <stateDir>/worktrees/<projectID>/<lane> or
		// <stateRoot>/worktrees/<projectID>/<lane>. This is tried first: it is
		// the shape that records a project, so reading it as session-owned
		// would discard the strongest evidence a lane carries.
		if i+2 < len(parts) && identifier.ValidateProjectID(parts[i+1]) == nil {
			candidate := strings.Join(parts[:i], sep)
			if r.isStateBucket(candidate, cleanBucket) {
				return candidate, strings.Join(parts[:i+3], sep), "", parts[i+1], true
			}
			// A lane under the state root belongs to its project's bucket.
			if r.isStateRoot(candidate, cleanBucket) {
				return filepath.Join(candidate, "projects", parts[i+1]), strings.Join(parts[:i+3], sep), "", parts[i+1], true
			}
		}
		// A delegate lane, <stateDir>/sessions/<sid>/worktrees/<lane>. Its own
		// candidate is the state dir above sessions/, and it is validated here
		// rather than assumed from the spelling.
		if i >= 2 && parts[i-2] == "sessions" {
			if candidate := strings.Join(parts[:i-2], sep); r.isStateBucket(candidate, cleanBucket) {
				return candidate, strings.Join(parts[:i+2], sep), parts[i-1], "", true
			}
		}
		// An ownerless lane, <stateDir>/worktrees/<lane>.
		if candidate := strings.Join(parts[:i], sep); r.isStateBucket(candidate, cleanBucket) {
			return candidate, strings.Join(parts[:i+2], sep), "", "", true
		}
	}
	return "", "", "", "", false
}

// isStateBucket reports whether candidate is independently identified as a state
// bucket: the bucket this row was discovered in, or a bucket whose state home —
// the one userdirs.StateHomeForBucketDir reads off the <stateHome>/evener/projects/<name> layout —
// is the home this process computes from its own configuration (stateRoots).
//
// Identification decides only whether a path is a state worktree at all. It does
// not grant a metadata read: worktreePathFallback reads from the row's own
// validated bucket and nowhere else.
func (r *projectNameResolver) isStateBucket(candidate, bucket string) bool {
	if candidate == "" || !filepath.IsAbs(candidate) {
		return false
	}
	if sameBucket(candidate, bucket) {
		return true
	}
	home := userdirs.StateHomeForBucketDir(candidate)
	if home == "" {
		return false
	}
	return r.isConfiguredStateHome(home)
}

// isStateRoot reports whether candidate is the state root that holds bucket, or
// that of a state home this process is configured with.
func (r *projectNameResolver) isStateRoot(candidate, bucket string) bool {
	if candidate == "" || !filepath.IsAbs(candidate) {
		return false
	}
	if userdirs.StateHomeForBucketDir(bucket) != "" && sameBucket(candidate, filepath.Dir(filepath.Dir(bucket))) {
		return true
	}
	home := userdirs.StateHomeForBucketDir(filepath.Join(candidate, "projects", "bucket"))
	return home != "" && r.isConfiguredStateHome(home)
}

// sameBucket reports whether two spellings name the same state directory.
//
// A historical record keeps the spelling the session used, and a symlinked
// $XDG_STATE_HOME is the ordinary way that differs from what discovery opens:
// startup writes buckets under the physical path while a session launched
// through the link records the link. Comparing the strings then says "different
// bucket" about one directory, which discards that bucket's owner and sibling
// evidence from a lane that lives in it.
//
// Only the prefixes that still exist are resolved. EvalSymlinks fails on a whole
// path once any component is gone, and a deleted lane is exactly the case this
// has to answer, so resolving the full path would answer "different" for the one
// input that matters most. Walking up to the nearest existing ancestor and
// resolving that gives the same directory when both spellings reach the same
// place on disk, and leaves two genuinely different buckets different.
func sameBucket(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	if a == "" || b == "" {
		return false
	}
	return identifier.ResolveClean(existingPrefix(a)) == identifier.ResolveClean(existingPrefix(b))
}

// existingPrefix returns path with every missing tail component kept, so the
// result names the same directory but reaches an ancestor that still exists.
// Resolving a whole path fails once any component is gone, and a deleted lane is
// the case sameBucket has to answer.
func existingPrefix(path string) string {
	clean := filepath.Clean(path)
	var missing []string
	for {
		if _, err := os.Lstat(clean); err == nil {
			return filepath.Join(append([]string{clean}, missing...)...)
		}
		parent := filepath.Dir(clean)
		if parent == clean {
			// Nothing along the path exists, not even the root. The cleaned form is
			// the whole answer and it matches nothing else.
			return filepath.Join(append([]string{clean}, missing...)...)
		}
		missing = append([]string{filepath.Base(clean)}, missing...)
		clean = parent
	}
}

// pathWithin reports whether path is root itself or sits beneath it, comparing
// whole path components. A string prefix comparison would call /a/rooted a
// child of /a/root; this does not.
func pathWithin(path, root string) bool {
	path = filepath.Clean(path)
	root = filepath.Clean(root)
	if path == root {
		return true
	}
	if root == "" || root == string(filepath.Separator) {
		return filepath.IsAbs(path)
	}
	return strings.HasPrefix(path, root+string(filepath.Separator))
}

// isConfiguredStateHome reports whether home is the state home this process
// computes from its own configuration. It is the one independent
// identification of the state tree, so a path that merely spells the layout
// under some other archive root is not part of it.
//
// Both spellings of that home are accepted: the configured one and its
// canonical form. When $XDG_STATE_HOME is itself a symlink, startup records
// buckets under the physical path while the configuration keeps the link's
// spelling, and comparing only one form would reject a genuine project bucket.
// Both sides still come from this process's own configuration, so accepting
// either spelling does not widen what counts as the state tree.
func (r *projectNameResolver) isConfiguredStateHome(home string) bool {
	configuredHome := filepath.Clean(home)
	canonicalHome := identifier.ResolveClean(configuredHome)
	for _, root := range r.stateRoots() {
		rootHome := filepath.Dir(root)
		if configuredHome == rootHome || canonicalHome == identifier.ResolveClean(rootHome) {
			return true
		}
	}
	return false
}

// stateRoots returns the Evener state roots this process is configured with:
// $XDG_STATE_HOME/evener, else ~/.local/state/evener. They are computed here
// rather than inferred from the path under test, which is what makes them an
// independent identification of the state tree.
func (r *projectNameResolver) stateRoots() []string {
	if r.stateRootCache != nil {
		return r.stateRootCache
	}
	r.stateRootCache = []string{}
	if root, err := userdirs.DefaultStateRoot(); err == nil && root != "" {
		r.stateRootCache = append(r.stateRootCache, filepath.Clean(root))
	}
	return r.stateRootCache
}

// loadOwnedSessionMeta reads a worktree owner's SessionMeta only when the meta
// path is proven safe to open: a regular file, not a symlink, under a bucket in
// the configured state root. A FIFO there must never be opened — LoadSessionMeta
// deliberately blocks on one — so the check is a non-blocking Lstat performed
// before the read, and a path that fails it is simply not consulted.
func (r *projectNameResolver) loadOwnedSessionMeta(stateDir, sessionID string) (schema.SessionMeta, bool) {
	if identifier.ValidateSessionID(sessionID) != nil {
		return schema.SessionMeta{}, false
	}
	metaPath := schema.SessionMetaPath(stateDir, sessionID)
	if !existsNonSymlink(metaPath, stateDir) {
		return schema.SessionMeta{}, false
	}
	meta, err := schema.LoadSessionMeta(stateDir, sessionID)
	if err != nil {
		return schema.SessionMeta{}, false
	}
	return meta, true
}
