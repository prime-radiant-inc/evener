package task

import (
	"slices"
	"testing"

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
	// The project is new: only the state root was there before.
	const dir = "/state/projects/one"
	fs, err := fault.NewPowerLossFs("/state")
	if err != nil {
		t.Fatal(err)
	}
	store := NewTaskStore(dir, "session").SetFs(fs)
	if err := store.Load(); err != nil {
		t.Fatal(err)
	}
	want := []string{}
	for _, name := range []string{"first", "second", "third"} {
		if _, err := store.Append([]TaskInput{{Description: name, Prompt: "do it"}}); err != nil {
			t.Fatal(err)
		}
		want = append(want, name)
		for cut, after := range fs.AfterPowerLoss() {
			restored := NewTaskStore(dir, "session").SetFs(after)
			if err := restored.Load(); err != nil {
				t.Fatalf("after the %s task, %s: %v", name, cut, err)
			}
			if got := descriptions(restored.View()); !slices.Equal(got, want) {
				t.Fatalf("after the %s task, %s: tasks = %q, want %q", name, cut, got, want)
			}
		}
	}
}
