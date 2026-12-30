//go:build unix

package schema

import (
	"os"
	"syscall"
	"testing"
)

func fileMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}

// Whoever the umask lets read a session's records can read them after every
// save, not only the first.
func TestSavedRecordsLeaveTheirModeToTheUmask(t *testing.T) {
	defer syscall.Umask(syscall.Umask(0o027))
	dir := t.TempDir()
	for save := range 2 {
		if err := SaveSessionMeta(dir, SessionMeta{ID: powerLossSessionID}); err != nil {
			t.Fatal(err)
		}
		if _, err := NextBootGeneration(dir, powerLossSessionID, 0); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{SessionMetaPath(dir, powerLossSessionID), BootGenerationPath(dir, powerLossSessionID)} {
			if got := fileMode(t, path); got != 0o640 {
				t.Errorf("save %d: %s has mode %04o, want 0640", save+1, path, got)
			}
		}
	}
}
