package agent

import (
	"testing"

	"primeradiant.com/evener/execsupport/fsatomic/fsatomictest"
)

// A message can name a file in uploads/, so the call that creates the folder
// syncs its name. Every call opens the scratch once to confine itself to it.
func TestANewUploadsFolderSyncsItsName(t *testing.T) {
	t.Parallel()
	scratch := t.TempDir()
	opens := fsatomictest.DirOpens(t, scratch)
	for _, wantSync := range []bool{true, false} {
		root, err := openPrivateUploadsRoot(scratch)
		if err != nil {
			t.Fatal(err)
		}
		if err := root.Close(); err != nil {
			t.Fatal(err)
		}
		if syncs := opens() - 1; (syncs != 0) != wantSync {
			t.Fatalf("syncs of the scratch = %d, want any: %t", syncs, wantSync)
		}
	}
}
