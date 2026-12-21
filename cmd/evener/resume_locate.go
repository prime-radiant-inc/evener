package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"primeradiant.com/evener/agent/doctor"
	"primeradiant.com/evener/agent/schema"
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
// continues in its saved runtime working directory when that exists, falling
// back to its project home; an active worktree resumes at its restore root so
// worktree re-entry keeps its lock and validation rules. An explicit --dir
// stays the working directory, but its project identity is never stamped onto
// the foreign bucket: the adopted session's own home decides the project.
func adoptResumedWorkingDir(resolution resumeResolution, explicitDir, wd string, project identifier.Project) (string, identifier.Project, error) {
	if !resolution.adopted {
		if explicitDir == "" {
			homeDir := strings.TrimSpace(resolution.meta.HomeDir())
			if homeDir != "" && filepath.IsAbs(homeDir) {
				if runtimeDir := resolution.meta.ResumeWorkingDir(); runtimeDir != homeDir && filepath.IsAbs(runtimeDir) &&
					identifier.ExistingDirectory(runtimeDir) == nil {
					if resolved, err := identifier.ResolveProject(homeDir); err == nil && resolved.ID == bucketProjectID(resolution.stateDir) {
						return runtimeDir, resolved, nil
					}
					if identifier.ExistingDirectory(homeDir) != nil {
						if id, ok := stateDirProjectID(resolution.stateDir); ok {
							return runtimeDir, identifier.Project{ID: id}, nil
						}
					}
				}
			}
		}
		return wd, project, nil
	}
	homeDir := resolution.meta.HomeDir()
	if explicitDir == "" {
		if resolution.meta.WorktreePath != "" {
			homeDir = resolution.meta.ResumeWorkingDir()
		} else if strings.TrimSpace(resolution.meta.ProjectDir) != "" {
			if runtimeDir := resolution.meta.ResumeWorkingDir(); runtimeDir != homeDir && filepath.IsAbs(homeDir) {
				if identifier.ExistingDirectory(homeDir) != nil && identifier.ExistingDirectory(runtimeDir) == nil {
					if id, ok := stateDirProjectID(resolution.stateDir); ok {
						return runtimeDir, identifier.Project{ID: id}, nil
					}
				}
				_, resolved, err := adoptedHomeProject(resolution, homeDir)
				if err != nil {
					return "", identifier.Project{}, err
				}
				return runtimeDir, resolved, nil
			}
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
		if identifier.ExistingDirectory(homeDir) != nil {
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
	if path == "" || !filepath.IsAbs(path) || identifier.ExistingDirectory(path) != nil {
		return identifier.Project{}, nil //nolint:nilerr // a missing worktree is the empty fallback, not an error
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
	return filepath.IsAbs(path) && identifier.ExistingDirectory(path) != nil
}

// bucketProjectID names the project a bucket directory holds.
func bucketProjectID(stateDir string) string {
	return filepath.Base(filepath.Clean(stateDir))
}

func stateDirProjectID(stateDir string) (string, bool) {
	id := bucketProjectID(stateDir)
	if identifier.ValidateProjectID(id) != nil {
		return "", false
	}
	return id, true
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
