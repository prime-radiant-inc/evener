package transcriptsearch

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testfs"
)

const (
	cleanBreakProjectID = "Users-jesse-evener-0123456789"
	cleanBreakSessionID = "02wMz5TxvEMoJEDTDGOTil"
)

// bucketDirForProject returns the state directory the runtime derives for a
// resolved project under stateHome. It mirrors the root package's
// RuntimeDirForProjectWithStateHome so tests can place a bucket where the
// search finds it without importing the root package.
func bucketDirForProject(stateHome string, project identifier.Project) (string, error) {
	root, err := userdirs.StateRoot(stateHome, userdirs.HomeDir)
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "projects", project.ID), nil
}

// findHost carries what a stored search needs from its caller: the state
// directory holding the buckets, the live session's ID ("" when no live
// session is in play) and the live session's in-memory metadata.
type findHost struct {
	stateDir    string
	sessionID   string
	currentMeta func() schema.SessionMeta
}

func (h findHost) find(ctx context.Context, req Request) (Envelope, error) {
	return Find(ctx, h.stateDir, h.sessionID, h.currentMeta, req)
}

// tempDirUnder makes a uniquely named directory under a canonical temp root,
// so paths a test records exist behind no host symlink.
func tempDirUnder(t testing.TB, pattern string) string {
	t.Helper()
	dir, err := os.MkdirTemp(testfs.CanonicalTempDir(t), pattern)
	if err != nil {
		t.Fatalf("MkdirTemp %s: %v", pattern, err)
	}
	return dir
}
