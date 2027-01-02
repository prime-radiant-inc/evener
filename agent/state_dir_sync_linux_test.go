package agent

import (
	"primeradiant.com/evener/agent/internal/supervision/jobmgr"
	"testing"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/execsupport/fsatomic/fsatomictest"
)

// Whichever of these creates the first directory of its kind in a new state
// directory syncs its name, so a power cut cannot take what is stored in it.
func TestStateSubdirectoryNamesAreSyncedByTheirCreator(t *testing.T) {
	t.Parallel()
	const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
	for name, use := range map[string]func(dir string) error{
		"steering queue": func(dir string) error {
			return saveQueues(dir, sessionID, []steeringMessage{{Text: "steer"}})
		},
		"job journal": func(dir string) error {
			jm, err := jobmgr.New(dir, sessionID, func(delivery.JobNotification) {})
			if err != nil {
				return err
			}
			return jm.CloseStoreOnly()
		},
		"delegate artifacts": func(dir string) error {
			_, err := delegatestore.EnsureArtifactsDir(dir, sessionID)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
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
