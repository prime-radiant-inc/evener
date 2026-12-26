package doctor

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/identifier"
)

var globProjectBuckets = filepath.Glob

// bucket is a resolved project bucket directory. projectID is the directory key
// when the bucket lives under evener/projects/, and "" for an override / scratch
// root whose sessions/ sit directly under the state base.
type bucket struct {
	dir       string
	projectID string
}

// Locate resolves a session selector to its absolute on-disk paths within the
// given state base. It is the shared resolver the other subcommands reuse, so
// there is no second selector dialect.
//
// stateBase is the already-resolved state root (the cmd layer applies the
// --state-dir / EVENER_STATE_DIR / XDG precedence). Locate auto-detects the
// base's shape via resolveBuckets: an XDG state home, a project bucket
// directory, or a single override / scratch bucket (sessions/ directly
// under it). It resolves by globbing the on-disk layout — it never
// recomputes a project ID.
func Locate(stateBase, selector string) (Paths, error) {
	buckets, stateRoot, err := resolveBuckets(stateBase)
	if err != nil {
		return Paths{}, err
	}
	return locateInBuckets(buckets, stateRoot, selector)
}

// locateInBuckets resolves selector against an already-enumerated bucket set.
// One command enumerates buckets once and reuses the result for every
// selector it resolves.
func locateInBuckets(buckets []bucket, stateRoot, selector string) (Paths, error) {
	sel, err := parseSelector(selector)
	if err != nil {
		return Paths{}, err
	}
	if sel.projectID != "" {
		return locateInBucket(buckets, stateRoot, sel)
	}
	return locateAcrossBuckets(buckets, stateRoot, sel)
}

// LocateAll returns every project bucket directory that can restore the bare
// session ID, in bucket order. It shares Locate's enumeration and symlink
// policy, and matches the session metadata instead of the transcript: restore
// recreates a missing transcript, so metadata is the durable marker of a
// resumable session. A caller that must render its own ambiguity message uses
// it instead of parsing Locate's error, whose proj:<project-id>:<sid> hint does
// not fit a bare-ID caller.
func LocateAll(stateBase, sessionID string) ([]string, error) {
	buckets, _, err := resolveBuckets(stateBase)
	if err != nil {
		return nil, err
	}
	found := bucketsHolding(buckets, sessionID, sessionResumableInBucket)
	dirs := make([]string, 0, len(found))
	for _, b := range found {
		dirs = append(dirs, b.dir)
	}
	return dirs, nil
}

// locateInBucket resolves a proj:<project-id>:<sid> selector to its named
// bucket. A project id that names no enumerated bucket is an explicit
// not-found error carrying the state root and the scan breadth — never a
// silent empty result.
func locateInBucket(buckets []bucket, stateRoot string, sel selector) (Paths, error) {
	if b, ok := bucketByProjectID(buckets, sel.projectID); ok {
		if !sessionInBucket(b, sel.sid) {
			return Paths{}, fmt.Errorf("session %s not found in project %s under %s", sel.sid, sel.projectID, stateRoot)
		}
		return pathsFor(b, sel.sid), nil
	}
	return Paths{}, fmt.Errorf("project %s not found %s", sel.projectID, scannedUnder(stateRoot, len(buckets)))
}

// bucketByProjectID finds the one bucket a proj:<project-id> selector or a
// sessions bucket filter names.
func bucketByProjectID(buckets []bucket, projectID string) (bucket, bool) {
	for _, b := range buckets {
		if b.projectID == projectID {
			return b, true
		}
	}
	return bucket{}, false
}

// locateAcrossBuckets resolves a bare <sid> (or local:<sid>) by searching every
// bucket; a sid present in more than one bucket is reported as ambiguous.
func locateAcrossBuckets(buckets []bucket, stateRoot string, sel selector) (Paths, error) {
	found := bucketsHolding(buckets, sel.sid, sessionInBucket)
	switch len(found) {
	case 0:
		return Paths{}, fmt.Errorf("session %s not found %s", sel.sid, scannedUnder(stateRoot, len(buckets)))
	case 1:
		return pathsFor(found[0], sel.sid), nil
	default:
		projectIDs := make([]string, 0, len(found))
		for _, b := range found {
			projectIDs = append(projectIDs, b.projectID)
		}
		slices.Sort(projectIDs)
		return Paths{}, fmt.Errorf("session %s is ambiguous across %d buckets: %s (disambiguate with proj:<project-id>:%s)",
			sel.sid, len(found), strings.Join(projectIDs, ", "), sel.sid)
	}
}

// bucketsHolding returns the buckets whose session marker satisfies holds, in
// bucket order.
func bucketsHolding(buckets []bucket, sid string, holds func(bucket, string) bool) []bucket {
	var found []bucket
	for _, b := range buckets {
		if holds(b, sid) {
			found = append(found, b)
		}
	}
	return found
}

// resolveBuckets returns the project buckets a selector can resolve into, plus
// the state root they were enumerated under (the root not-found errors name).
// Three base shapes are auto-detected, keyed on the on-disk layout the runtime
// itself writes and never on bucket names:
//
//   - a state home (the doctor's default resolution chain): buckets are the
//     directories under <base>/evener/projects, root is the base itself;
//   - a project bucket directory (the daemon's per-session state dir — see
//     userdirs.StateHomeForBucketDir): the sweep up-walks to the state home
//     and enumerates the same sibling set, root is that state home;
//   - an override / scratch root (sessions/ directly under it): it is itself
//     the single bucket, root is the base.
func resolveBuckets(stateBase string) ([]bucket, string, error) {
	// A project-bucket base sweeps its state root's buckets; every other
	// base is enumerated as itself. The up-walk counts only when the base
	// itself is an existing directory and the walk lands on a real projects
	// dir, so a phantom bucket-dir spelling (<state>/evener/projects/missing)
	// stays the ordinary single-bucket miss instead of sweeping siblings a
	// nonexistent base cannot contain.
	stateRoot := stateBase
	if home := userdirs.StateHomeForBucketDir(stateBase); home != "" && isDir(stateBase) && isDir(filepath.Join(home, "evener", "projects")) {
		stateRoot = home
	}
	projects := filepath.Join(stateRoot, "evener", "projects")
	if isDir(projects) {
		buckets, err := globBuckets(projects)
		return buckets, stateRoot, err
	}
	// Override / scratch layout: stateBase is itself the single bucket.
	return []bucket{{dir: stateBase, projectID: ""}}, stateBase, nil
}

// ReadPaths lists every existing file the commands could open under stateBase
// (the files pathsFor names, for every session of every bucket), and each
// entry beside them. A caller whose reads are confined checks these first,
// since the commands follow symlinks (globBuckets).
func ReadPaths(stateBase string) ([]string, error) {
	buckets, stateRoot, err := resolveBuckets(stateBase)
	if err != nil {
		return nil, err
	}
	var paths []string
	projects := filepath.Join(stateRoot, "evener", "projects")
	if isDir(projects) {
		paths = append(paths, projects)
		if _, err := os.ReadDir(projects); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	for _, b := range buckets {
		paths = append(paths, b.dir)
		mutations := filepath.Join(b.dir, "mutations")
		paths = append(paths, mutations)
		stores, err := os.ReadDir(mutations)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		for _, store := range stores {
			paths = append(paths, filepath.Join(mutations, store.Name()))
		}
		sessionsDir := schema.SessionsDir(b.dir)
		paths = append(paths, sessionsDir)
		entries, err := os.ReadDir(sessionsDir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		for _, entry := range entries {
			entryPath := filepath.Join(sessionsDir, entry.Name())
			paths = append(paths, entryPath)
			if isDir(entryPath) {
				subEntries, err := os.ReadDir(entryPath)
				if err != nil && !errors.Is(err, os.ErrNotExist) {
					return nil, err
				}
				for _, sub := range subEntries {
					paths = append(paths, filepath.Join(entryPath, sub.Name()))
				}
			}
		}
	}
	return paths, nil
}

// globBuckets enumerates the bucket directories under a projects dir. Every
// directory is a bucket: bucket identity is the actual directory name, and
// filtering on identifier.ValidateProjectID would hide a legacy- or
// foreign-named bucket that holds real sessions — a forensic sweep must see
// what is on disk.
//
// Symlink policy: globBuckets follows symlinks deliberately via
// bucketref.EnumerateBuckets(…, WithSymlinkPolicy(FollowSymlinks)) — the
// shared enumeration re-Stats a symlinked bucket dir (matching the old isDir
// helper's os.Stat, which follows), so it is enumerated like any other. The
// doctor is a user-facing diagnostic tool and must see symlinked state layouts
// an operator has wired up; the agent's model-facing transcript read paths
// (agent/transcript_lookup.go's enumerateBuckets) call the same shared
// enumeration with RefuseSymlinks as a security boundary (#2205). That
// divergence is by owner ruling, recorded in issue #2275 ("this is a user
// tool. allow symlinked buckets.") — do not "harmonize" the two without the
// owner.
func globBuckets(projects string) ([]bucket, error) {
	shared, err := bucketref.EnumerateBuckets(projects,
		bucketref.WithGlob(globProjectBuckets),
		bucketref.WithSymlinkPolicy(bucketref.FollowSymlinks))
	if err != nil {
		return nil, err // already wrapped "glob project buckets: …" by the shared core
	}
	buckets := make([]bucket, 0, len(shared))
	for _, b := range shared {
		buckets = append(buckets, bucket{dir: b.Dir, projectID: b.ProjectID})
	}
	return buckets, nil
}

// pathsFor builds the resolved Paths for a session in a bucket. The jobs.jsonl
// path is the per-session SUBDIR form (sessions/<sid>/jobs.jsonl), never a
// suffix on the transcript path. The client-mutation store is a third shape
// again: a flat <sid>.json under a bucket-level mutations/ dir beside sessions/.
func pathsFor(b bucket, sid string) Paths {
	return Paths{
		SessionID:      sid,
		TranscriptRef:  refFor(b.projectID, sid),
		ProjectID:      b.projectID,
		BucketDir:      b.dir,
		TranscriptPath: schema.SessionTranscriptPath(b.dir, sid),
		APILogPath:     schema.SessionAPILogPath(b.dir, sid),
		MetaPath:       schema.SessionMetaPath(b.dir, sid),
		JobsPath:       filepath.Join(schema.SessionWorkDir(b.dir, sid), "jobs.jsonl"),
		DelegatesPath:  schema.SessionDelegateJournalPath(b.dir, sid),
		MutationsPath:  filepath.Join(b.dir, "mutations", sid+".json"),
	}
}

// refFor builds the transcript ref: proj:<project-id>:<sid> for a project bucket,
// or local:<sid> for an override / scratch root. A bucket whose directory
// name the shared agent ref grammar cannot consume gets NO ref —
// identifier.ValidateProjectID is exactly the token the agent-side
// transcript tools' parsers admit (agent/transcript_ref.go's validIDToken
// rules out the separators and dots ValidateProjectID's alphabet already
// excludes), so a ref emitted for any other name would hand the model a
// handle read_transcript and find_session_transcripts reject. Such sessions
// stay fully locatable (session id, bucket, paths) and remain addressable
// through the doctor's own selector grammar — a bare id sweeps to them, and
// an explicit proj:<name>:<sid> parses for every traversal-safe name. Delegates
// to bucketref.RefFor so the agent and the doctor share one ref-formatting
// implementation.
func refFor(projectID, sid string) string {
	return bucketref.RefFor(projectID, sid)
}

// projRef builds the proj:<projectID>:<sid> selector form. followSelector
// calls it after safeTokenForRepro accepts the name (a wider comma- and
// shell-safety check that also covers non-canonical legacy names like
// hex-style bucket directories); readSelector calls it after projectTokenOK
// accepts the name (the traversal-safety check internal reads use, wider
// than safeTokenForRepro because no shell is involved). refFor no longer
// calls it — it delegates to bucketref.RefFor. The grammar-safety check
// stays at each call site.
func projRef(projectID, sid string) string {
	return bucketref.ProjScheme + projectID + ":" + sid
}

// sessionInBucket reports whether the session's transcript file is present in b.
func sessionInBucket(b bucket, sid string) bool {
	if identifier.ValidateSessionID(sid) != nil {
		return false
	}
	return fileExists(schema.SessionTranscriptPath(b.dir, sid))
}

// sessionResumableInBucket reports whether the bucket holds the metadata a
// restore needs. A session whose transcript is gone still restores from this
// metadata into empty history, so a resume sweep must find it.
func sessionResumableInBucket(b bucket, sid string) bool {
	if identifier.ValidateSessionID(sid) != nil {
		return false
	}
	return fileExists(schema.SessionMetaPath(b.dir, sid))
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}
