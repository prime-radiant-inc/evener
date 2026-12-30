package branch

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"primeradiant.com/evener/agent/htmlapps"
	"primeradiant.com/evener/agent/schema"
)

// RemoveArtifacts removes the artifacts belonging to a newly-created
// session. The ID is validated before it is joined to any path; callers use this
// only to roll back a child that has not completed launch. An empty state
// directory is refused; a relative one is anchored and resolved, so the
// display pins release through the same absolute root the fork used.
func RemoveArtifacts(stateDir, sessionID string) error {
	if stateDir == "" {
		return errors.New("state directory is empty")
	}
	stateDir = schema.CanonicalStateDir(stateDir)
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
