package transcriptsearch

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/filecheck"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/identifier"
)

var transcriptBucketGlob = filepath.Glob

// errSymlinkedLayoutPrefix is returned by enumerateBuckets when the evener/ or
// evener/projects/ layout prefix is a symlink. Callers distinguish this from a
// simply-absent prefix (which returns nil, nil) so find can surface the
// security refusal instead of silently degrading to an empty result.
var errSymlinkedLayoutPrefix = errors.New("symlinked layout prefix")

// Resolve turns a model-supplied selector into a concrete file path
// and its opaque ref.
//
// selector:
//   - "" or "current"  → the current session (currentStateDir/sessions/currentSessionID.transcript.jsonl)
//   - "local:<id>"     → the session in the current bucket
//   - "proj:<project-id>:<id>" → the session in the named sibling bucket
//   - bare session ID  → search current bucket first, then sibling buckets;
//     ambiguous (found in >1 bucket) → error listing the buckets it was found in
func Resolve(selector, currentStateDir, currentSessionID string) (path, ref string, err error) {
	// Empty or "current" → current session.
	// Intentionally no os.Stat: the current session's transcript file may not
	// yet exist (writing is in-progress). Callers must handle a missing file
	// gracefully. (spec §"Lookup and Storage", current-session freshness)
	// SymlinkErrorDeep returns nil for missing paths, so the freshness
	// guarantee is preserved — the guard only fires on an actual symlink.
	if selector == "" || selector == "current" {
		if err := identifier.ValidateSessionID(currentSessionID); err != nil {
			return "", "", fmt.Errorf("invalid current session ID: %w", err)
		}
		if err := ValidateLayoutPrefix(currentStateDir); err != nil {
			return "", "", fmt.Errorf("session %q: %w", selector, err)
		}
		p := schema.SessionTranscriptPath(currentStateDir, currentSessionID)
		if err := filecheck.SymlinkErrorDeep(p, currentStateDir); err != nil {
			return "", "", fmt.Errorf("session %q: %w", selector, err)
		}
		return p, bucketref.RefFor("", currentSessionID), nil
	}

	// Try explicit ref (local: or proj:).
	if strings.HasPrefix(selector, bucketref.LocalScheme) || strings.HasPrefix(selector, bucketref.ProjScheme) {
		projectID, sessionID, decErr := DecodeRef(selector)
		if decErr != nil {
			return "", "", decErr
		}
		if err := identifier.ValidateSessionID(sessionID); err != nil {
			return "", "", fmt.Errorf("transcript ref %q: %w", selector, err)
		}
		if projectID != "" {
			if err := identifier.ValidateProjectID(projectID); err != nil {
				return "", "", fmt.Errorf("transcript ref %q: %w", selector, err)
			}
		}
		var bucketDir string
		if projectID == "" {
			// local: — use current bucket. Validate the layout prefix: the
			// bucket dir is used directly, and SymlinkErrorDeep below is rooted
			// at the bucket dir, so ancestors above it (evener/,
			// evener/projects/) are not checked.
			if err := ValidateLayoutPrefix(currentStateDir); err != nil {
				return "", "", fmt.Errorf("transcript ref %q: %w", selector, err)
			}
			bucketDir = currentStateDir
		} else {
			// proj: — resolve sibling bucket. Lstat the joined path and reject
			// symlinks before any Stat/content access: a symlink with a
			// grammar-valid name bypasses enumerateBuckets' symlink skip
			// (enumerateBuckets is not consulted here) and could point outside
			// the state root.
			sh := userdirs.StateHomeForBucketDir(currentStateDir)
			if sh == "" {
				return "", "", fmt.Errorf("transcript ref %q: no project root (flat state dir)", selector)
			}
			bucketDir = filepath.Join(sh, "evener", "projects", projectID)
			if err := filecheck.SymlinkErrorDeep(bucketDir, sh); err != nil {
				return "", "", fmt.Errorf("transcript ref %q: %w", selector, err)
			}
		}
		p := schema.SessionTranscriptPath(bucketDir, sessionID)
		// Reject symlinked transcript files (and any symlinked path component,
		// e.g. sessions/) on the read path — a symlink could point outside
		// the state root.
		if err := filecheck.SymlinkErrorDeep(p, bucketDir); err != nil {
			return "", "", fmt.Errorf("transcript ref %q: %w", selector, err)
		}
		if _, statErr := os.Stat(p); statErr != nil {
			return "", "", fmt.Errorf("transcript ref %q: transcript not found: %w", selector, statErr)
		}
		return p, bucketref.RefFor(projectID, sessionID), nil
	}

	// Reject anything with path separators (traversal guard) that wasn't a valid ref.
	if strings.ContainsAny(selector, "/\\") {
		return "", "", fmt.Errorf("invalid session selector %q: contains path separators", selector)
	}

	// Bare session ID — validate as an ID token.
	if err := identifier.ValidateSessionID(selector); err != nil {
		return "", "", fmt.Errorf("invalid session selector: %w", err)
	}

	// Search current bucket and sibling buckets via the shared helper.
	sh := userdirs.StateHomeForBucketDir(currentStateDir)
	currentFound, otherMatches, err := findBareIDBuckets(selector, currentStateDir, sh)
	if err != nil {
		return "", "", err
	}

	totalMatches := len(otherMatches)
	if currentFound {
		totalMatches++
	}

	switch {
	case totalMatches == 0:
		return "", "", fmt.Errorf("unknown session %q", selector)
	case totalMatches > 1:
		// List every match as context so the caller can see where the
		// session lives. When bucketref.RefFor returns a usable ref (valid bucket
		// name), include it — the model can pass it back. When bucketref.RefFor
		// returns "" (grammar-incompatible bucket name), include the
		// bucket directory name as context only — a proj: ref for such
		// a name is rejected by the explicit-ref branch, so it is not a
		// usable selector. The bare id alone is ambiguous across these
		// buckets and cannot be resolved to one without changing which
		// bucket is current.
		candidates := ambiguityCandidates(selector, currentFound, otherMatches)
		return "", "", fmt.Errorf("session %q is ambiguous; found in: %s",
			selector, strings.Join(candidates, ", "))
	case currentFound:
		if err := ValidateLayoutPrefix(currentStateDir); err != nil {
			return "", "", fmt.Errorf("session %q: %w", selector, err)
		}
		currentPath := schema.SessionTranscriptPath(currentStateDir, selector)
		if err := filecheck.SymlinkErrorDeep(currentPath, currentStateDir); err != nil {
			return "", "", fmt.Errorf("session %q: %w", selector, err)
		}
		return currentPath, bucketref.RefFor("", selector), nil
	default:
		// Exactly one match in a sibling bucket.
		bucket := otherMatches[0]
		projectID := filepath.Base(bucket)
		p := schema.SessionTranscriptPath(bucket, selector)
		if err := filecheck.SymlinkErrorDeep(p, sh); err != nil {
			return "", "", fmt.Errorf("session %q: %w", selector, err)
		}
		return p, bucketref.RefFor(projectID, selector), nil
	}
}

// enumerateBuckets returns the state-root dirs under <stateHome>/evener/projects/*.
// It returns bucket roots, not their sessions subdirectories.
//
// Every directory under projects/ is a bucket: bucket identity is the actual
// directory name, and filtering on identifier.ValidateProjectID would hide a
// legacy- or foreign-named bucket that holds real sessions — the agent-side
// read paths must see what is on disk, like the doctor's globBuckets
// (PR #2163). Refs for grammar-incompatible bucket names are suppressed at
// emission time by bucketref.RefFor, not here.
//
// Symlink policy: enumerateBuckets skips symlinked bucket dirs via
// bucketref.EnumerateBuckets(…, WithSymlinkPolicy(RefuseSymlinks)) — a
// deliberate agent-side divergence from the doctor's globBuckets, which calls
// the same shared enumeration with FollowSymlinks. The doctor is an operator
// forensic tool that must see everything on disk; the agent's model-facing
// read paths hold the higher bar — a symlink under projects/ could point
// outside the state root and expose transcripts from elsewhere (#2205), so
// the agent never follows them. The doctor intentionally still follows
// symlinks per #2275 ("this is a user tool. allow symlinked buckets.") — do
// not "harmonize" the two sides without the owner.
func enumerateBuckets(stateHome string) ([]string, error) {
	// Validate the glob pattern for well-formedness BEFORE the prefix
	// not-exists shortcut below. A stateHome containing unmatched glob
	// metacharacters (e.g. an unterminated "[" character class) makes
	// filepath.Glob return ErrBadPattern. Without this check the prefix
	// Lstat would treat the malformed root as a plain not-exists and return
	// (nil, nil), silently accepting a root that previously surfaced the
	// Glob error. filepath.Match uses the same pattern syntax as Glob, so
	// it detects the same ErrBadPattern without touching the filesystem
	// (it cannot follow a symlinked prefix the way Glob would).
	pattern := filepath.Join(stateHome, "evener", "projects", "*")
	projects := filepath.Join(stateHome, "evener", "projects")
	if _, err := filepath.Match(pattern, ""); err != nil {
		return nil, fmt.Errorf("glob project buckets: %w", err)
	}
	// Validate the fixed layout prefix BEFORE globbing: filepath.Glob
	// follows symlinked path components, so a symlinked evener/ or
	// evener/projects/ ancestor (a plausible state-dir relocation) would
	// let glob return buckets whose refs read_transcript then REJECTS with
	// "traverses a symlink". Lstat both prefix dirs and refuse to enumerate
	// when either is a symlink — find must not return refs read rejects.
	// Checking before Glob also avoids calling Glob through a symlinked
	// prefix at all.
	for _, prefix := range []string{
		filepath.Join(stateHome, "evener"),
		projects,
	} {
		info, lerr := os.Lstat(prefix)
		if lerr != nil {
			// Absent only on ErrNotExist: a permission or I/O error means
			// the prefix may exist but is unreadable, which must propagate
			// rather than be silently degraded to "no buckets" — matching
			// the retained-error discipline (finding 1/4).
			if errors.Is(lerr, os.ErrNotExist) {
				return nil, nil // prefix does not exist → no buckets
			}
			return nil, fmt.Errorf("glob project buckets: stat prefix %q: %w", prefix, lerr)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, errSymlinkedLayoutPrefix // symlinked prefix → refuse to enumerate
		}
	}
	// Delegate the glob+filter core to the shared enumeration, passing the
	// package-level glob variable at call time so test overrides of
	// transcriptBucketGlob keep working. RefuseSymlinks preserves the
	// Lstat+skip filter that lived here: the shared core Lstats each match,
	// skips symlinks, skips non-dirs, and skips per-entry stat errors (which
	// this loop also did). The prefix guards and sentinel above stay here.
	buckets, err := bucketref.EnumerateBuckets(projects,
		bucketref.WithGlob(transcriptBucketGlob),
		bucketref.WithSymlinkPolicy(bucketref.RefuseSymlinks))
	if err != nil {
		return nil, err // already wrapped "glob project buckets: …" by the shared core
	}
	dirs := make([]string, 0, len(buckets))
	for _, b := range buckets {
		dirs = append(dirs, b.Dir)
	}
	return dirs, nil
}

// findBareIDBuckets stats the current bucket and all sibling buckets (via
// enumerateBuckets) for a bare session ID, returning which buckets contain the
// transcript. Existence is checked via SymlinkErrorDeep + os.Lstat (not
// os.Stat) so symlinked transcript files AND symlinked sessions/ dirs are
// skipped entirely — they never enter the match set. This prevents a
// symlinked sessions/ dir or a symlinked file in one bucket from producing a
// spurious "ambiguous" error when a real file exists in another bucket. When
// stateHome is empty (flat layout), no sibling search is performed and
// otherMatches is nil. Callers apply their own policy for the zero-match case
// (Resolve returns "unknown session"; parentBucketAndID falls back
// to the current bucket).
func findBareIDBuckets(selector, currentStateDir, stateHome string) (currentFound bool, otherMatches []string, err error) {
	if existsNonSymlink(schema.SessionTranscriptPath(currentStateDir, selector), currentStateDir) {
		currentFound = true
	}
	if stateHome == "" {
		return currentFound, nil, nil
	}
	buckets, globErr := enumerateBuckets(stateHome)
	if globErr != nil {
		return false, nil, fmt.Errorf("enumerating project buckets: %w", globErr)
	}
	currentAbs, _ := filepath.Abs(currentStateDir)
	for _, bucket := range buckets {
		bucketAbs, _ := filepath.Abs(bucket)
		if bucketAbs == currentAbs {
			continue // already checked above
		}
		if existsNonSymlink(schema.SessionTranscriptPath(bucket, selector), bucket) {
			otherMatches = append(otherMatches, bucket)
		}
	}
	return currentFound, otherMatches, nil
}

// existsNonSymlink returns true if the transcript file exists, is not a
// symlink, and no intermediate component (sessions/) is a symlink. Uses
// SymlinkErrorDeep with the bucket dir as root so the sessions/ dir and the
// file itself are both checked. A symlinked sessions/ dir containing a real
// file must not count as a match — it points outside the state root.
func existsNonSymlink(path, bucketDir string) bool {
	// Reject if the bucket dir itself is a symlink — SymlinkErrorDeep
	// rooted at bucketDir does not Lstat it (it is the root).
	if info, _ := os.Lstat(bucketDir); info != nil && info.Mode()&os.ModeSymlink != 0 {
		return false
	}
	if err := filecheck.SymlinkErrorDeep(path, bucketDir); err != nil {
		return false
	}
	info, err := os.Lstat(path)
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular()
}

// ambiguityCandidates builds the context list for a bare-ID ambiguity error.
// When bucketref.RefFor returns a usable ref (valid bucket name), include it — the
// model can pass it back. When bucketref.RefFor returns "" (grammar-incompatible bucket
// name), include the bucket directory name as context only — a proj: ref for
// such a name is rejected by the explicit-ref branch, so it is not a usable
// selector. Shared by Resolve and parentBucketAndID so the two
// cannot drift apart.
func ambiguityCandidates(selector string, currentFound bool, otherMatches []string) []string {
	var candidates []string
	if currentFound {
		candidates = append(candidates, bucketref.RefFor("", selector))
	}
	for _, bucket := range otherMatches {
		if r := bucketref.RefFor(filepath.Base(bucket), selector); r != "" {
			candidates = append(candidates, r)
		} else {
			candidates = append(candidates, filepath.Base(bucket))
		}
	}
	return candidates
}

// ValidateLayoutPrefix Lstats the stateHome/evener and stateHome/evener/projects
// ancestors of an in-layout bucket dir, returning an error if either is a
// symlink. This mirrors enumerateBuckets' prefix guard: SymlinkErrorDeep rooted
// at the bucket dir does not check ancestors above the bucket, so a symlinked
// evener/ (a plausible state-dir relocation where ~/.local/state/evener itself
// is a symlink within the state root) would let current-bucket reads resolve
// through it while sibling reads and explicit proj: refs are rejected — an
// inconsistency. For flat layouts (no state home), ValidateLayoutPrefix is a
// no-op: there are no layout ancestors to check.
func ValidateLayoutPrefix(stateDir string) error {
	// Lstat the bucket dir itself — SymlinkErrorDeep rooted at the bucket
	// dir does not check it (it is the root), and the prefix loop below
	// checks only ancestors above the bucket dir. A symlinked bucket dir
	// could point outside the state root and expose transcripts from
	// elsewhere, so the current-bucket path must validate the bucket dir.
	if info, _ := os.Lstat(stateDir); info != nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("state dir %q is a symlink: symlinks are not allowed on the transcript read path", stateDir)
	}
	sh := userdirs.StateHomeForBucketDir(stateDir)
	if sh == "" {
		return nil // flat layout — no layout prefix to validate
	}
	for _, prefix := range []string{
		filepath.Join(sh, "evener"),
		filepath.Join(sh, "evener", "projects"),
	} {
		info, lerr := os.Lstat(prefix)
		if lerr != nil {
			// Absent only on ErrNotExist: a permission or I/O error means
			// the prefix may exist but is unreadable, which must propagate
			// rather than be silently degraded to "prefix OK" — matching
			// the retained-error discipline (finding 1/4).
			if errors.Is(lerr, os.ErrNotExist) {
				return nil // prefix does not exist — not our concern
			}
			return fmt.Errorf("state dir %q: stat layout prefix %q: %w", stateDir, prefix, lerr)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("state dir %q: layout prefix %q is a symlink: symlinks are not allowed on the transcript read path", stateDir, prefix)
		}
	}
	return nil
}

// parentBucketAndID resolves a ref (or bare ID) to the bucket directory and
// session ID of the parent session, without requiring the parent's transcript
// to exist. This is used by findChildren: the parent's bucket and ID are
// resolved from the ref when a proj: ref is given, or by statting candidate
// buckets for a bare ID (via the shared findBareIDBuckets helper, the same
// search Resolve uses). When the parent transcript is not found in
// any bucket (never-flushed live session), parentBucketAndID falls back to
// the current bucket so children can still be found.
//
// Returns the resolved bucket dir, the parent session ID, the scope that
// applies (current_project or all_projects), and any parse error.
func parentBucketAndID(selector, currentStateDir, currentSessionID string) (bucketDir, parentID, scopeApplied string, err error) {
	if selector == "" || selector == "current" {
		if err := identifier.ValidateSessionID(currentSessionID); err != nil {
			return "", "", "", fmt.Errorf("invalid current session ID: %w", err)
		}
		// Validate the layout prefix for the current bucket, consistent
		// with Resolve's current-session path. Without this,
		// collectCandidates' currentPrefixOK guard silently drops the
		// bucket, so children_of:"current" on a symlinked layout reports
		// "No matching sessions" instead of surfacing the refusal.
		if err := ValidateLayoutPrefix(currentStateDir); err != nil {
			return "", "", "", fmt.Errorf("session %q: %w", selector, err)
		}
		return currentStateDir, currentSessionID, scopeCurrentProject, nil
	}
	if strings.HasPrefix(selector, bucketref.LocalScheme) || strings.HasPrefix(selector, bucketref.ProjScheme) {
		projectID, id, decErr := DecodeRef(selector)
		if decErr != nil {
			return "", "", "", decErr
		}
		if err := identifier.ValidateSessionID(id); err != nil {
			return "", "", "", fmt.Errorf("invalid session selector: %w", err)
		}
		if projectID != "" {
			if err := identifier.ValidateProjectID(projectID); err != nil {
				return "", "", "", fmt.Errorf("invalid project selector: %w", err)
			}
		}
		if projectID == "" {
			// Validate the layout prefix for the current bucket, matching
			// Resolve's local: path. Without this,
			// collectCandidates silently drops the bucket, so
			// children_of:"local:<id>" on a symlinked layout reports
			// "No matching sessions".
			if err := ValidateLayoutPrefix(currentStateDir); err != nil {
				return "", "", "", fmt.Errorf("transcript ref %q: %w", selector, err)
			}
			return currentStateDir, id, scopeCurrentProject, nil
		}
		sh := userdirs.StateHomeForBucketDir(currentStateDir)
		if sh == "" {
			return "", "", "", fmt.Errorf("transcript ref %q: no project root (flat state dir)", selector)
		}
		bucket := filepath.Join(sh, "evener", "projects", projectID)
		// Reject symlinked buckets on the explicit proj: path, matching
		// Resolve's guard. parentBucketAndID does not stat the
		// transcript, but the bucket dir it returns is used to search for
		// children — a symlinked bucket would expose children outside the
		// state root.
		if err := filecheck.SymlinkErrorDeep(bucket, sh); err != nil {
			return "", "", "", fmt.Errorf("transcript ref %q: %w", selector, err)
		}
		return bucket, id, scopeAllProjects, nil
	}
	if err := identifier.ValidateSessionID(selector); err != nil {
		return "", "", "", fmt.Errorf("invalid session selector: %w", err)
	}
	// Bare session ID: resolve cross-bucket via the shared helper, mirroring
	// Resolve's read path. When the parent transcript is not found
	// in any bucket (never-flushed live session), fall back to the current
	// bucket so children_of:"<bare-id>" still works.
	sh := userdirs.StateHomeForBucketDir(currentStateDir)
	if sh == "" {
		// Validate the layout prefix for the flat layout: the bucket dir
		// itself may be a symlink. Without this, collectCandidates silently
		// drops the bucket, so children_of:"<bare-id>" on a symlinked flat
		// layout reports "No matching sessions".
		if err := ValidateLayoutPrefix(currentStateDir); err != nil {
			return "", "", "", fmt.Errorf("session %q: %w", selector, err)
		}
		return currentStateDir, selector, scopeCurrentProject, nil
	}
	currentFound, otherMatches, err := findBareIDBuckets(selector, currentStateDir, sh)
	if err != nil {
		return "", "", "", err
	}
	totalMatches := len(otherMatches)
	if currentFound {
		totalMatches++
	}
	switch {
	case totalMatches == 0:
		// Parent transcript not found in any bucket. The parent may be the
		// live session (transcript not yet flushed) or a parent whose
		// transcript was pruned. Fall back to the current bucket so
		// children_of:"" / children_of:"current" still works, and
		// children_of:<bare-id> for a never-flushed parent still searches
		// the current bucket. Validate the layout prefix so a symlinked
		// current bucket is refused, not silently dropped by
		// collectCandidates' currentPrefixOK guard.
		if err := ValidateLayoutPrefix(currentStateDir); err != nil {
			return "", "", "", fmt.Errorf("session %q: %w", selector, err)
		}
		return currentStateDir, selector, scopeCurrentProject, nil
	case totalMatches > 1:
		// Ambiguous: the bare ID exists in multiple buckets. Mirror
		// Resolve's ambiguity error with bucket names as context.
		candidates := ambiguityCandidates(selector, currentFound, otherMatches)
		return "", "", "", fmt.Errorf("session %q is ambiguous; found in: %s",
			selector, strings.Join(candidates, ", "))
	case currentFound:
		// Validate the layout prefix, matching Resolve's
		// bare-ID currentFound path.
		if err := ValidateLayoutPrefix(currentStateDir); err != nil {
			return "", "", "", fmt.Errorf("session %q: %w", selector, err)
		}
		return currentStateDir, selector, scopeCurrentProject, nil
	default:
		// Exactly one match in a sibling bucket.
		return otherMatches[0], selector, scopeAllProjects, nil
	}
}
