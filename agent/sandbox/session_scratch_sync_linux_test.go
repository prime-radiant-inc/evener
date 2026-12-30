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
	base := canonicalTempDir(t)
	open := func(rootID, sessionID string) {
		t.Helper()
		scratch, err := OpenSessionScratch(base, rootID, sessionID)
		if err != nil {
			t.Fatal(err)
		}
		if err := scratch.Retain(); err != nil {
			t.Fatal(err)
		}
	}
	baseOpens := fsatomictest.DirOpens(t, base)
	open("root", "root")
	if baseOpens() == 0 {
		t.Fatal("the name of the new per-user directory was not synced")
	}
	trees := filepath.Join(UserTempDir(base), scratchTreeName)
	treesOpens := fsatomictest.DirOpens(t, trees)
	treeOpens := fsatomictest.DirOpens(t, filepath.Join(trees, "root"))
	for _, wantSync := range []bool{true, false} {
		open("root", "child")
		if n := treeOpens(); (n != 0) != wantSync {
			t.Fatalf("syncs of the tree = %d, want any: %t", n, wantSync)
		}
		open("other", "other")
		if n := treesOpens(); (n != 0) != wantSync {
			t.Fatalf("syncs of the directory of trees = %d, want any: %t", n, wantSync)
		}
	}
	if n := baseOpens(); n != 0 {
		t.Fatalf("the name of the per-user directory that was there was synced %d times", n)
	}
}
