package branch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/htmlapps"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
)

// PrepareAsideLaunch publishes a new aside under the caller's reserved child ID.
// Keep the reservation through launch or rollback. Rollback only removes this
// fork's unchanged output.
func PrepareAsideLaunch(stateDir, parentID, childID string, config schema.ConfigSnapshot) (func() error, error) {
	if err := schema.ValidateSessionID(childID); err != nil {
		return nil, err
	}
	stateDir = schema.CanonicalStateDir(stateDir)
	var output forkOutput
	id, err := Aside(afero.NewOsFs(), stateDir, parentID, &config, Options{ChildID: childID, freshLaunch: true, output: &output})
	if err != nil {
		return nil, err
	}
	return func() error { return removeSessionArtifacts(stateDir, id, &output) }, nil
}

// RemoveArtifacts removes a session's artifacts unless a writer owns
// the transcript. Failed launches use the narrower PrepareAsideLaunch rollback.
func RemoveArtifacts(stateDir, sessionID string) error {
	return removeSessionArtifacts(stateDir, sessionID, nil)
}

type forkOutput struct {
	created       os.FileInfo
	entryBytes    int64
	publishedMeta os.FileInfo
}

func removeSessionArtifacts(stateDir, sessionID string, fork *forkOutput) error {
	if stateDir == "" {
		return errors.New("state directory is empty")
	}
	// Release the child's display pins through the same absolute root its fork used.
	stateDir = schema.CanonicalStateDir(stateDir)
	if err := schema.ValidateSessionID(sessionID); err != nil {
		return err
	}
	if fork == nil {
		return sweepSessionArtifacts(stateDir, sessionID, fork)
	}
	if fork.publishedMeta == nil {
		return schema.WithUnpublishedFork(stateDir, sessionID, func() error {
			return sweepSessionArtifacts(stateDir, sessionID, fork)
		})
	}
	locked, err := schema.TryWithSessionMetaWriteLock(stateDir, sessionID, func() error {
		// A second save can win even before the launch observes the metadata
		// inode. Only the first publication belongs to the launch.
		meta, err := schema.LoadSessionMeta(stateDir, sessionID)
		if err != nil {
			return err
		}
		if meta.ID != sessionID || meta.Revision != 1 {
			return fmt.Errorf("session %s publication changed", sessionID)
		}
		return sweepSessionArtifacts(stateDir, sessionID, fork)
	})
	if err == nil && !locked {
		return fmt.Errorf("session %s metadata is busy", sessionID)
	}
	return err
}

func sweepSessionArtifacts(stateDir, sessionID string, fork *forkOutput) error {
	base := schema.SessionsDir(stateDir)
	path := schema.SessionTranscriptPath(stateDir, sessionID)
	release, err := transcript.GuardRemoval(path)
	if errors.Is(err, os.ErrNotExist) {
		if fork != nil {
			return nil
		}
		return htmlapps.ReleaseSession(context.Background(), stateDir, sessionID)
	}
	if err != nil {
		return err
	}
	defer release()
	if fork != nil {
		// An owner can publish metadata or append and close before we get
		// the exclusive claim. Recheck both receipts inside it.
		meta, err := os.Lstat(schema.SessionMetaPath(stateDir, sessionID))
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if (meta != nil || fork.publishedMeta != nil) && !os.SameFile(meta, fork.publishedMeta) {
			return fmt.Errorf("session %s publication changed", sessionID)
		}
		info, err := os.Lstat(path)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if !os.SameFile(info, fork.created) {
			return fmt.Errorf("child transcript %s was replaced", sessionID)
		}
		if err := transcript.CheckForkOutput(path, sessionID, fork.entryBytes); err != nil {
			return fmt.Errorf("cannot verify fork %s: %w", sessionID, err)
		}
	}
	for _, suffix := range schema.SessionArtifactSuffixes {
		// An unpublished copy has no claim on another writer's sidecars.
		if fork != nil && fork.publishedMeta == nil && suffix != schema.SessionTranscriptSuffix {
			continue
		}
		if err := os.Remove(filepath.Join(base, sessionID+suffix)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if err := os.RemoveAll(filepath.Join(base, sessionID)); err != nil {
		return err
	}
	return htmlapps.ReleaseSession(context.Background(), stateDir, sessionID)
}
