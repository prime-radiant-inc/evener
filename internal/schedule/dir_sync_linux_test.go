package schedule

import (
	"path/filepath"
	"testing"

	"primeradiant.com/evener/execsupport/fsatomic/fsatomictest"
)

// A power cut must not take a person's first schedule and its state along with
// the directory that was new, so the name of that directory is synced when it is
// created, and only then.
func TestAFirstScheduleSyncsTheNamesOfItsDirectories(t *testing.T) {
	base := t.TempDir()
	opens := fsatomictest.DirOpens(t, base)
	definition := filepath.Join(base, "schedules", "job.toml")
	state := NewStore(filepath.Join(base, "state", "schedule.json"))
	for name, write := range map[string]func() error{
		"definition": func() error { return writeDefinitionFile(definition, Definition{ID: "job"}) },
		"state":      func() error { return state.Save(State{}) },
	} {
		if err := write(); err != nil {
			t.Fatalf("write the %s: %v", name, err)
		}
		if opens() == 0 {
			t.Fatalf("the name of the new directory of the %s was not synced", name)
		}
		if err := write(); err != nil {
			t.Fatalf("write the %s again: %v", name, err)
		}
		if n := opens(); n != 0 {
			t.Fatalf("the directory of the %s was synced %d times though it was there", name, n)
		}
	}
}
