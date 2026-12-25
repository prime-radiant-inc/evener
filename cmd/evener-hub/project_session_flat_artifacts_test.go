package hub

import (
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
)

func newFlatArtifactsSessionID(t *testing.T) string {
	t.Helper()
	sessionID, err := identifier.NewSessionID()
	if err != nil {
		t.Fatal(err)
	}
	return sessionID
}

func writeFlatArtifact(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func requireFlatArtifactExists(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("%s should be preserved: %v", filepath.Base(path), err)
	}
}

func requireFlatArtifactGone(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("%s after the sweep: %v, want it removed", filepath.Base(path), err)
	}
}

// Deleting a session does not unlink its cross-process meta lock or its
// deletion tombstone: a writer (the daemon) may still hold the lock inode, and
// unlinking it lets that writer recreate the meta through the old inode while
// a new writer locks a fresh one. The tombstone is what stops a writer from
// recreating the meta afterwards.
func TestRemoveFlatProjectSessionArtifactsKeepsMetaLockAndTombstone(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sessionID := newFlatArtifactsSessionID(t)
	metaFile := filepath.Join(dir, sessionID+".meta.json")
	lockFile := filepath.Join(dir, sessionID+schema.SessionMetaLockSuffix)
	tombstoneFile := filepath.Join(dir, sessionID+schema.SessionMetaTombstoneSuffix)
	for _, path := range []string{metaFile, lockFile, tombstoneFile} {
		writeFlatArtifact(t, path)
	}

	if err := removeFlatProjectSessionArtifacts(dir, sessionID); err != nil {
		t.Fatal(err)
	}

	requireFlatArtifactGone(t, metaFile)
	requireFlatArtifactExists(t, lockFile)
	requireFlatArtifactExists(t, tombstoneFile)
}

// The sweep removes files only: a directory whose name starts with the
// session id's prefix is left with its contents.
func TestRemoveFlatProjectSessionArtifactsKeepsPrefixedDirectories(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sessionID := newFlatArtifactsSessionID(t)
	subDir := filepath.Join(dir, sessionID+".something")
	if err := os.Mkdir(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	inner := filepath.Join(subDir, "inner.txt")
	writeFlatArtifact(t, inner)
	transcript := filepath.Join(dir, sessionID+schema.SessionTranscriptSuffix)
	writeFlatArtifact(t, transcript)

	if err := removeFlatProjectSessionArtifacts(dir, sessionID); err != nil {
		t.Fatal(err)
	}

	requireFlatArtifactGone(t, transcript)
	requireFlatArtifactExists(t, subDir)
	requireFlatArtifactExists(t, inner)
}

// A malformed session id is refused before anything is listed, so a file
// whose name merely starts with it is left alone.
func TestRemoveFlatProjectSessionArtifactsRejectsMalformedSessionIDs(t *testing.T) {
	t.Parallel()
	for _, badID := range []string{"invalid", "invalid session id with spaces", ""} {
		t.Run(badID, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			artifact := filepath.Join(dir, badID+".transcript.jsonl")
			writeFlatArtifact(t, artifact)

			if err := removeFlatProjectSessionArtifacts(dir, badID); err == nil {
				t.Fatalf("session id %q was accepted", badID)
			}
			requireFlatArtifactExists(t, artifact)
		})
	}
}

// An attention checkpoint written while its session is being deleted goes with
// the session: it repeats messages from the transcript. It swaps the removal
// hook for the whole process, so it does not run in parallel.
func TestRemoveFlatProjectSessionArtifactsRemovesACheckpointWrittenMeanwhile(t *testing.T) {
	dir := t.TempDir()
	sessionID := newFlatArtifactsSessionID(t)
	transcript := filepath.Join(dir, sessionID+schema.SessionTranscriptSuffix)
	checkpoint := transcript + schema.SessionAttentionCheckpointSuffix
	writeFlatArtifact(t, transcript)
	remove := removeProjectSessionFile
	t.Cleanup(func() { removeProjectSessionFile = remove })
	removeProjectSessionFile = func(path string) error {
		if path == transcript {
			writeFlatArtifact(t, checkpoint)
		}
		return remove(path)
	}

	if err := removeFlatProjectSessionArtifacts(dir, sessionID); err != nil {
		t.Fatal(err)
	}

	requireFlatArtifactGone(t, transcript)
	requireFlatArtifactGone(t, checkpoint)
}

// Only the deleted session's own dotted artifacts go: another session's
// files, and files that merely share its characters, stay.
func TestRemoveFlatProjectSessionArtifactsKeepsFilesOfOtherNames(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sessionID := newFlatArtifactsSessionID(t)
	otherSession := filepath.Join(dir, newFlatArtifactsSessionID(t)+schema.SessionTranscriptSuffix)
	sharedPrefix := filepath.Join(dir, sessionID+"-notes.txt")
	unrelated := filepath.Join(dir, "operator-notes.txt")
	transcript := filepath.Join(dir, sessionID+schema.SessionTranscriptSuffix)
	for _, path := range []string{otherSession, sharedPrefix, unrelated, transcript} {
		writeFlatArtifact(t, path)
	}

	if err := removeFlatProjectSessionArtifacts(dir, sessionID); err != nil {
		t.Fatal(err)
	}

	requireFlatArtifactGone(t, transcript)
	requireFlatArtifactExists(t, otherSession)
	requireFlatArtifactExists(t, sharedPrefix)
	requireFlatArtifactExists(t, unrelated)
}
