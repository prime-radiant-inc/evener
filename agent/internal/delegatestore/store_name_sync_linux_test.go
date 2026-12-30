package delegatestore

import (
	"path/filepath"
	"testing"

	"primeradiant.com/evener/execsupport/fsatomic/fsatomictest"
)

// A power cut must not take a new log with every delegate in it: opening one
// that is new syncs its name and those of the directories made for it. A log
// that is there needs neither.
func TestOpenSyncsTheNameOfANewLog(t *testing.T) {
	for name, below := range map[string]string{
		"new directory":      filepath.Join("sessions", "one"),
		"existing directory": "",
	} {
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			path := filepath.Join(base, below, "delegates.jsonl")
			opens := fsatomictest.DirOpens(t, base)
			for _, wantSync := range []bool{true, false} {
				store, err := Open(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := store.Close(); err != nil {
					t.Fatal(err)
				}
				if n := opens(); (n != 0) != wantSync {
					t.Fatalf("syncs of %s = %d, want any: %t", base, n, wantSync)
				}
			}
		})
	}
}
