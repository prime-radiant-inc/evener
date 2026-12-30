package schema

import (
	"testing"

	"primeradiant.com/evener/execsupport/fsatomic/fsatomictest"
)

// Whichever of these creates a project's sessions directory syncs its name: the
// stores that come later find the directory there and do not.
func TestSessionsDirectoryNameIsSyncedByItsCreator(t *testing.T) {
	for name, use := range map[string]func(dir string) error{
		"boot generation": func(dir string) error {
			_, err := NextBootGeneration(dir, powerLossSessionID, 0)
			return err
		},
		"livelock": func(dir string) error {
			release, _, err := AcquireSessionLivelock(dir, powerLossSessionID)
			if err == nil {
				release()
			}
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			opens := fsatomictest.DirOpens(t, dir)
			for _, wantSync := range []bool{true, false} {
				if err := use(dir); err != nil {
					t.Fatal(err)
				}
				if n := opens(); (n != 0) != wantSync {
					t.Fatalf("syncs of the state directory = %d, want any: %t", n, wantSync)
				}
			}
		})
	}
}
