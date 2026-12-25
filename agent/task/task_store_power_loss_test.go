package task

import (
	"slices"
	"testing"

	"github.com/spf13/afero"
	"primeradiant.com/evener/fuzz/fault"
)

func descriptions(tasks []Task) []string {
	names := []string{}
	for _, task := range tasks {
		names = append(names, task.Description)
	}
	return names
}

func TestSavedTasksOutliveAPowerCut(t *testing.T) {
	fs, err := fault.NewPowerLossFs("/state")
	if err != nil {
		t.Fatal(err)
	}
	store := NewTaskStore("/state", "session").SetFs(fs)
	if err := store.Load(); err != nil {
		t.Fatal(err)
	}
	want := []string{}
	for _, name := range []string{"first", "second", "third"} {
		if _, err := store.Append([]TaskInput{{Description: name, Prompt: "do it"}}); err != nil {
			t.Fatal(err)
		}
		want = append(want, name)
		namesKept, namesLost, err := fs.AfterPowerLoss()
		if err != nil {
			t.Fatal(err)
		}
		for cut, after := range map[string]afero.Fs{"names kept": namesKept, "names lost": namesLost} {
			restored := NewTaskStore("/state", "session").SetFs(after)
			if err := restored.Load(); err != nil {
				t.Fatalf("after the %s task, %s: %v", name, cut, err)
			}
			if got := descriptions(restored.View()); !slices.Equal(got, want) {
				t.Fatalf("after the %s task, %s: tasks = %q, want %q", name, cut, got, want)
			}
		}
	}
}
