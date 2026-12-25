package sandbox

import (
	"path/filepath"
	"testing"

	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/execsupport/fsatomic/fsatomictest"
)

// The credential directories made for the masks can be the first thing under a
// new state root, whose name must outlive a power cut with all it holds later.
func TestPrecreatedCredentialDirectoriesSyncTheStateRootsName(t *testing.T) {
	t.Parallel()
	home := canonicalTempDir(t)
	host := HostFacts{EvenerSecretPaths: userdirs.StateCredentialPaths(filepath.Join(home, "evener"))}
	opens := fsatomictest.DirOpens(t, home)
	for _, wantSync := range []bool{true, false} {
		withEvenerSecretMasks(nil, host, t.TempDir(), true)
		if n := opens(); (n != 0) != wantSync {
			t.Fatalf("syncs of the home directory = %d, want any: %t", n, wantSync)
		}
	}
}
