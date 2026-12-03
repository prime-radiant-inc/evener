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
		meta, err = resolveMeta(matches[0].BucketDir, sessionID, false)
		if err != nil {
			return resumeResolution{}, fmt.Errorf("load session %s from located bucket %s: %w",
				sessionID, matches[0].BucketDir, err)
		}
		return resumeResolution{stateDir: matches[0].BucketDir, meta: meta, adopted: true}, nil
	default:
		buckets := make([]string, 0, len(matches))
		for _, match := range matches {
			buckets = append(buckets, match.BucketDir)
		}
		return resumeResolution{}, fmt.Errorf(
			"session %s is saved in %d project buckets: %s; pass --state-dir <bucket> to choose one",
			sessionID, len(matches), strings.Join(buckets, ", "))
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
			return "", identifier.Project{}, fmt.Errorf(
				"resumed session %s was saved in %s, which is no longer an existing directory; pass --dir <path> to choose one",
				resolution.meta.ID, homeDir)
		}
		wd = homeDir
	}
	// A relative home names no directory on its own, and ResolveProject would
	// resolve it against the caller's current directory — the unrelated project
	// this adoption exists to keep out of the resumed bucket.
	if filepath.IsAbs(homeDir) {
		project, _ = identifier.ResolveProject(homeDir)
	} else {
		project = identifier.Project{}
	}
	return wd, project, nil
}
