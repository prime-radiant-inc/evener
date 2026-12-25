package sandbox

import (
	"path/filepath"
	"testing"

	"primeradiant.com/evener/execsupport/fsatomic/fsatomictest"
)

// A message can name a file in the scratch, so the folders that lead to it must
// outlive a power cut wherever the scratch base does.
func TestNewScratchFoldersSyncTheirNames(t *testing.T) {
	t.Parallel()
	base, workspace := canonicalTempDir(t), t.TempDir()
	open := func(sessionID string) {
		t.Helper()
		scratch, err := OpenSessionScratch(base, workspace, "root", sessionID)
		if err != nil {
			t.Fatal(err)
		}
		if err := scratch.Retain(); err != nil {
			t.Fatal(err)
		}
	}
	baseOpens := fsatomictest.DirOpens(t, base)
	open("root")
	if baseOpens() == 0 {
		t.Fatal("the name of the new tree was not synced")
	}
	treeOpens := fsatomictest.DirOpens(t, filepath.Join(base, sessionScratchTreePrefix+"root"))
	for _, wantSync := range []bool{true, false} {
		open("child")
		if n := treeOpens(); (n != 0) != wantSync {
			t.Fatalf("syncs of the tree = %d, want any: %t", n, wantSync)
		}
	}
	if n := baseOpens(); n != 0 {
		t.Fatalf("the name of the tree that was there was synced %d times", n)
	}
}
