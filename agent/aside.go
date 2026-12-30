package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/htmlapps"
	"primeradiant.com/evener/agent/schema"
)

// AsideSession creates a new session branched from a parent session at its
// tip: the child's transcript is a complete copy of the parent's, with no
// divergent edit. The child inherits the parent's profile, model, and config
// (sandbox mode, tool allowances — everything persisted in the session meta),
// records the parent in its lineage, and gets its own fresh session ID, so it
// runs as a side thread of the main session. The parent's transcript and meta
// are left untouched.
//
// Use case: asking a distracting question about the main session without
// derailing it — the user asks in the aside thread while the parent continues.
func AsideSession(stateDir, parentID string, opts ...ForkOption) (string, error) {
	return asideSessionFSWithConfig(afero.NewOsFs(), stateDir, parentID, nil, opts...)
}

// AsideSessionWithConfig creates a full-tip child with config already selected
// for that child. The final snapshot is supplied to the child writer before its
// transcript and metadata are published, so a restart cannot observe a stale
// source selection. Options configure the child ID and model like other forks.
func AsideSessionWithConfig(stateDir, parentID string, config schema.ConfigSnapshot, opts ...ForkOption) (string, error) {
	// Snapshot inheritance requires an absolute state root, so a relative --state-dir resolves here.
	stateDir = canonicalStateDir(stateDir)
	return asideSessionFSWithConfig(afero.NewOsFs(), stateDir, parentID, &config, opts...)
}

func asideSessionFSWithConfig(fs afero.Fs, stateDir, parentID string, config *schema.ConfigSnapshot, opts ...ForkOption) (string, error) {
	resolvedOpts, err := resolveForkOptions(opts)
	if err != nil {
		return "", err
	}
	deps := defaultForkDeps()
	parentHeader, allEntries, err := readForkParent(fs, stateDir, parentID, deps.maxScanToken)
	if err != nil {
		return "", err
	}

	// Load parent meta — required for copying fields to the child.
	parentMeta, err := schema.LoadSessionMetaWithFS(fs, stateDir, parentID)
	if err != nil {
		return "", fmt.Errorf("load parent session meta: %w", err)
	}

	// The child shares the parent's full transcript, so the first turn unique
	// to this branch is one past the parent's tip.
	return writeForkChildWithConfig(fs, stateDir, parentID, parentHeader, parentMeta, allEntries, len(allEntries)+1, nil, config, resolvedOpts, deps)
}

// RemoveSessionArtifacts removes the artifacts belonging to a newly-created
// session. The ID is validated before it is joined to any path; callers use this
// only to roll back a child that has not completed launch.
func RemoveSessionArtifacts(stateDir, sessionID string) error {
	if stateDir == "" {
		return errors.New("state directory is empty")
	}
	// Release the child's display pins through the same absolute root its fork used.
	stateDir = canonicalStateDir(stateDir)
	if err := schema.ValidateSessionID(sessionID); err != nil {
		return err
	}
	base := schema.SessionsDir(stateDir)
	// .meta.json.lock is included: SaveSessionMeta creates it, and a rolled-back
	// child (which never launched, so no writer can hold it) would otherwise
	// leave a permanent empty lock file in the sessions directory.
	for _, suffix := range schema.SessionArtifactSuffixes {
		if err := os.Remove(filepath.Join(base, sessionID+suffix)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if err := os.RemoveAll(filepath.Join(base, sessionID)); err != nil {
		return err
	}
	return htmlapps.ReleaseSession(context.Background(), stateDir, sessionID)
}
