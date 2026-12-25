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

// The copy kept of a damaged file can be read by whoever could read the file.
func TestAKeptDamagedFileHasTheModeItHad(t *testing.T) {
	defer syscall.Umask(syscall.Umask(0o027))
	dir := t.TempDir()
	path := SessionMetaPath(dir, powerLossSessionID)
	if err := os.MkdirAll(SessionsDir(dir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o604); err != nil {
		t.Fatal(err)
	}
	if err := SaveSessionMeta(dir, SessionMeta{ID: powerLossSessionID}); err != nil {
		t.Fatal(err)
	}
	if got := fileMode(t, path+damagedFileSuffix); got != 0o604 {
		t.Errorf("the kept file has mode %04o, want 0604", got)
	}
	if got := fileMode(t, path); got != 0o640 {
		t.Errorf("the new file has mode %04o, want 0640", got)
	}
}
