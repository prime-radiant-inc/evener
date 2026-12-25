package llm

import (
	"path/filepath"
	"testing"

	"primeradiant.com/evener/execsupport/fsatomic/fsatomictest"
)

// The API log is attached before the session's own stores open, so on a new
// project it creates the directories they all share. It syncs their names, or
// a power cut would take every store in them.
func TestAPILogDirectoryNamesAreSyncedByTheirCreator(t *testing.T) {
	for name, open := range map[string]func(stateDir string) (*APILogger, error){
		"session log":       NewSessionAPILogger,
		"session ownership": NewSessionOwnershipAPILogger,
		"one file": func(stateDir string) (*APILogger, error) {
			return NewAPILogger(filepath.Join(stateDir, "logs", "api.jsonl"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			opens := fsatomictest.DirOpens(t, base)
			for _, wantSync := range []bool{true, false} {
				logger, err := open(filepath.Join(base, "project"))
				if err != nil {
					t.Fatal(err)
				}
				if err := logger.Close(); err != nil {
					t.Fatal(err)
				}
				if n := opens(); (n != 0) != wantSync {
					t.Fatalf("syncs of the base directory = %d, want any: %t", n, wantSync)
				}
			}
		})
	}
}
