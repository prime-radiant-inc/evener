package userdirs

import (
	"path/filepath"
	"testing"

	"primeradiant.com/evener/execsupport/fsatomic/fsatomictest"
)

// A power cut must not take a new project's state directory and every session
// in it, so its name is synced when it is created, and only then.
func TestPrepareStateDirSyncsTheNamesItCreates(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	base := t.TempDir()
	dir := filepath.Join(base, "projects", "one")
	opens := fsatomictest.DirOpens(t, base)
	PrepareStateDir(dir)
	if opens() == 0 {
		t.Fatal("the new directory's name was not synced")
	}
	PrepareStateDir(dir)
	if n := opens(); n != 0 {
		t.Fatalf("a directory that was there was synced %d times", n)
	}
}
