package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"primeradiant.com/evener/agent/doctor"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/identifier"
)

// resumeResolution is a resolved --resume target: the bucket holding the
// session, its metadata, and whether that bucket is a sibling of the bucket
// derived from the caller's working directory.
type resumeResolution struct {
	stateDir string
	meta     schema.SessionMeta
	adopted  bool
}

// resolveResumeBucketAndMeta resolves the session a --resume names. An explicit
// bare id with neither --state-dir nor EVENER_STATE_DIR set expands to sibling
// project buckets under the state home when the caller's own bucket does not
// hold the session; every other resume stays in the caller's bucket.
//
// Expansion runs only on os.ErrNotExist: a permission or parse error is the
// caller's real answer, not a reason to search elsewhere. --resume-last and
// --resume-with never expand, so they cannot silently pick or write into a
// foreign project bucket.
func resolveResumeBucketAndMeta(
	resolveMeta func(string, string, bool) (schema.SessionMeta, error),
	stateDir, sessionID string,
	resumeLast, crossBucket bool,
) (resumeResolution, error) {
	meta, err := resolveMeta(stateDir, sessionID, resumeLast)
	if err == nil {
		return resumeResolution{stateDir: stateDir, meta: meta}, nil
	}
	if !crossBucket || !errors.Is(err, os.ErrNotExist) {
		return resumeResolution{}, err
	}
	stateHome := userdirs.StateHomeForBucketDir(stateDir)
	if stateHome == "" {
		return resumeResolution{}, err
	}
	matches, locateErr := doctor.LocateAll(stateHome, sessionID)
	if locateErr != nil {
		return resumeResolution{}, fmt.Errorf("resolve session %s across project buckets: %w", sessionID, locateErr)
	}
	switch len(matches) {
	case 0:
		return resumeResolution{}, fmt.Errorf(
			"session %s not found in %s or any project bucket under %s; pass --state-dir <bucket> to name the project bucket that holds it: %w",
			sessionID, stateDir, stateHome, err)
	case 1:
		meta, err = resolveMeta(matches[0], sessionID, false)
		if err != nil {
			return resumeResolution{}, fmt.Errorf("load session %s from located bucket %s: %w",
				sessionID, matches[0], err)
		}
		return resumeResolution{stateDir: matches[0], meta: meta, adopted: true}, nil
	default:
		return resumeResolution{}, fmt.Errorf(
			"session %s is saved in %d project buckets: %s; pass --state-dir <bucket> to choose one",
			sessionID, len(matches), strings.Join(matches, ", "))
	}
}

// adoptResumedWorkingDir finalizes the working directory and project identity
// for a session resolved from a sibling bucket. Without --dir the session
// continues in its own home directory (HomeDir, matching the hub's
// EffectiveWorkingDir), so a worktree session returns to its pre-worktree root
// and an unrelated caller cwd never runs its tools. An explicit --dir stays the
// working directory, but its project identity is never stamped onto the
// foreign bucket: the adopted session's own home decides the project.
func adoptResumedWorkingDir(resolution resumeResolution, explicitDir, wd string, project identifier.Project) (string, identifier.Project, error) {
	if !resolution.adopted {
		return wd, project, nil
	}
	homeDir := resolution.meta.HomeDir()
	if explicitDir == "" {
		if canonical, project, ok, err := adoptedForkWorkingDir(resolution, homeDir); err != nil {
			return "", identifier.Project{}, err
		} else if ok {
			return canonical, project, nil
		}
		if homeDir == "" {
			return "", identifier.Project{}, fmt.Errorf(
				"resumed session %s records no working directory; pass --dir <path> to choose one", resolution.meta.ID)
		}
		if !filepath.IsAbs(homeDir) {
			return "", identifier.Project{}, fmt.Errorf(
				"resumed session %s records the relative working directory %q; pass --dir <path> to choose one",
				resolution.meta.ID, homeDir)
		}
		if info, err := os.Stat(homeDir); err != nil || !info.IsDir() {
			// The pre-worktree root is gone, but a worktree that still exists names
			// the checkout the session belongs to; restore re-enters it and runs
			// its own registration and lock checks from there. The worktree must
			// prove it belongs to this bucket, so a repointed path cannot walk the
			// session out of its own project.
			checkout, err := verifiedWorktreeCheckout(resolution)
			if err != nil {
				return "", identifier.Project{}, err
			}
			if checkout.ID != "" {
				return checkout.CanonicalPath, checkout, nil
			}
			// A worktree that moved with the checkout leaves no saved directory
			// that exists. Restore keeps the caller's launch directory as its
			// only usable one, and the foreign bucket keeps its own project
			// identity rather than the launch directory's.
			if recordedWorktreeGone(resolution) {
				return wd, identifier.Project{}, nil
			}
			return "", identifier.Project{}, fmt.Errorf(
				"resumed session %s was saved in %s, which is no longer an existing directory; pass --dir <path> to choose one",
				resolution.meta.ID, homeDir)
		}
		canonical, resolved, err := adoptedHomeProject(resolution, homeDir)
		if err != nil {
			return "", identifier.Project{}, err
		}
		return canonical, resolved, nil
	}
	// A relative home names no directory on its own, and ResolveProject would
	// resolve it against the caller's current directory — the unrelated project
	// this adoption exists to keep out of the resumed bucket.
	if filepath.IsAbs(homeDir) {
		project, _ = identifier.ResolveProject(homeDir)
		if project.ID == "" {
			if checkout, ok := worktreeCheckoutProject(resolution.meta); ok {
				project = checkout
			}
		}
	} else {
		project = identifier.Project{}
	}
	return wd, project, nil
}

// forkInheritedWorkingDir returns the runtime directory a fork child inherited
// from its parent when the fork has no worktree re-entry record of its own.
// New headers carry the fork-time directory in fork_working_dir so a later
// one-off --dir resume cannot replace it in the saved meta; headers without
// that field use the saved runtime directory instead.
func forkInheritedWorkingDir(stateDir string, meta schema.SessionMeta) string {
	if !meta.InheritsWorktreeWorkingDir() || stateDir == "" || meta.ID == "" {
		return ""
	}
	header, err := transcript.ReadHeaderFile(schema.SessionTranscriptPath(stateDir, meta.ID))
	if err != nil {
		return ""
	}
	path := ""
	if header.ForkWorkingDir != nil {
		path = strings.TrimSpace(*header.ForkWorkingDir)
	} else {
		// Legacy headers recorded the parent's launch directory; a later
		// autosave can move EnvInfo.WorkingDir to a one-off --dir, while
		// HomeDir keeps the inherited checkout from ProjectDir or the saved
		// record before that.
		path = strings.TrimSpace(meta.HomeDir())
	}
	if path == "" || !filepath.IsAbs(path) {
		return ""
	}
	return path
}

// adoptedForkWorkingDir uses the inherited runtime directory for a bare
// cross-bucket resume of a fork child, matching the hub's resume launch dir.
// The inherited directory must still resolve into the bucket holding the
// session; when it does not (a one-off --dir in another project, a repointed
// path, or a missing directory), the recorded home remains the resume target.
func adoptedForkWorkingDir(resolution resumeResolution, homeDir string) (string, identifier.Project, bool, error) {
	inherited := forkInheritedWorkingDir(resolution.stateDir, resolution.meta)
	if inherited == "" {
		return "", identifier.Project{}, false, nil
	}
	canonical, inheritedProject, err := adoptedHomeProject(resolution, inherited)
	if err == nil {
		project := inheritedProject
		if homeDir != "" && filepath.IsAbs(homeDir) {
			if _, homeProject, homeErr := adoptedHomeProject(resolution, homeDir); homeErr == nil {
				project = homeProject
			}
		}
		return canonical, project, true, nil
	}
	return "", identifier.Project{}, false, nil
}

// adoptedHomeProject canonicalizes the directory a resumed record saved and
// proves it still resolves into the bucket holding the session. A saved path
// replaced by a symlink to another project would otherwise hand the session's
// sandbox a workspace it never had; --dir is the only way to authorize that.
func adoptedHomeProject(resolution resumeResolution, homeDir string) (string, identifier.Project, error) {
	canonical, err := filepath.EvalSymlinks(homeDir)
	if err == nil {
		if resolved, resolveErr := identifier.ResolveProject(canonical); resolveErr == nil &&
			resolved.ID == bucketProjectID(resolution.stateDir) {
			return canonical, resolved, nil
		}
	}
	return "", identifier.Project{}, fmt.Errorf(
		"resumed session %s was saved in %s, which no longer resolves to the project bucket holding it; pass --dir <path> to authorize a different workspace",
		resolution.meta.ID, homeDir)
}

// verifiedWorktreeCheckout resolves the worktree a resumed record names and
// proves it still belongs to the bucket holding the session. An empty project
// and nil error mean the record names no worktree that exists on disk.
func verifiedWorktreeCheckout(resolution resumeResolution) (identifier.Project, error) {
	path := strings.TrimSpace(resolution.meta.WorktreePath)
	if path == "" || !filepath.IsAbs(path) || !existingDirectory(path) {
		return identifier.Project{}, nil
	}
	checkout, ok := worktreeCheckoutProject(resolution.meta)
	if !ok || checkout.ID != bucketProjectID(resolution.stateDir) {
		return identifier.Project{}, fmt.Errorf(
			"resumed session %s names worktree %s, which no longer belongs to the project bucket holding it; pass --dir <path> to authorize a different workspace",
			resolution.meta.ID, path)
	}
	return checkout, nil
}

// recordedWorktreeGone reports whether the record names a worktree that moved
// with its checkout, so both of the session's saved paths are gone.
func recordedWorktreeGone(resolution resumeResolution) bool {
	path := strings.TrimSpace(resolution.meta.WorktreePath)
	return filepath.IsAbs(path) && !existingDirectory(path)
}

// bucketProjectID names the project a bucket directory holds.
func bucketProjectID(stateDir string) string {
	return filepath.Base(filepath.Clean(stateDir))
}

func existingDirectory(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// worktreeCheckoutProject resolves the checkout a resumed session's persisted
// worktree belongs to. It is the fallback for a record whose pre-worktree home
// no longer exists: the worktree names a live checkout the session can
// continue from, and restore decides whether it may re-enter that worktree.
func worktreeCheckoutProject(meta schema.SessionMeta) (identifier.Project, bool) {
	path := strings.TrimSpace(meta.WorktreePath)
	if !filepath.IsAbs(path) {
		return identifier.Project{}, false
	}
	project, err := identifier.ResolveProject(path)
	if err != nil || project.CanonicalPath == "" {
		return identifier.Project{}, false
	}
	return project, true
}
