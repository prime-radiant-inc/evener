package task

import (
	"bytes"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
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
	fs := fault.NewPowerLossFs()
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

func TestReplacingADamagedTaskListKeepsTheDamagedFile(t *testing.T) {
	for name, damaged := range map[string][]byte{
		"empty":     {},
		"cut short": []byte(`[{"id":1,"descr`),
		"zeroed":    make([]byte, 32),
	} {
		t.Run(name, func(t *testing.T) {
			fs := afero.NewMemMapFs()
			path := filepath.Join("/state", "tasks", "session.json")
			if err := afero.WriteFile(fs, path, damaged, 0o644); err != nil {
				t.Fatal(err)
			}
			store := NewTaskStore("/state", "session").SetFs(fs)
			if err := store.Load(); !errors.Is(err, ErrTaskListDamaged) {
				t.Fatalf("load error = %v, want a damaged list", err)
			}
			known := []Task{{ID: 4, Type: TaskTypeFix, Description: "known", Prompt: "do it", Status: TaskInProgress}}
			if err := store.ReplaceDamaged(known); err != nil {
				t.Fatal(err)
			}
			if err := store.LoadError(); err != nil || !reflect.DeepEqual(store.View(), known) {
				t.Fatalf("store holds %+v, %v, want the known list", store.View(), err)
			}
			if added, err := store.Append([]TaskInput{{Description: "next", Prompt: "do it"}}); err != nil || added[0].ID != 5 {
				t.Fatalf("next task = %+v, %v, want the number after the known ones", added, err)
			}
			kept := 0
			entries, err := afero.ReadDir(fs, filepath.Dir(path))
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				if entry.Name() == filepath.Base(path) || !strings.HasPrefix(entry.Name(), filepath.Base(path)) {
					continue
				}
				kept++
				if data, err := afero.ReadFile(fs, filepath.Join(filepath.Dir(path), entry.Name())); err != nil || !bytes.Equal(data, damaged) {
					t.Fatalf("%s holds %q, %v, want the damaged bytes", entry.Name(), data, err)
				}
			}
			if kept != 1 {
				t.Fatalf("%d files kept beside the list, want the damaged one", kept)
			}
		})
	}
}

func TestAnIntactTaskListIsNeverReplaced(t *testing.T) {
	for name, saved := range map[string]string{
		"a list":                    `[{"id":1,"type":"fix","description":"saved","prompt":"p","status":"open"}]`,
		"a document of another age": `{"tasks":[]}`,
	} {
		t.Run(name, func(t *testing.T) {
			fs := afero.NewMemMapFs()
			path := filepath.Join("/state", "tasks", "session.json")
			if err := afero.WriteFile(fs, path, []byte(saved), 0o644); err != nil {
				t.Fatal(err)
			}
			store := NewTaskStore("/state", "session").SetFs(fs)
			loadErr := store.Load()
			if err := store.ReplaceDamaged([]Task{{ID: 9, Description: "other"}}); (err == nil) != (loadErr == nil) || errors.Is(err, ErrTaskListDamaged) {
				t.Fatalf("replacing gives %v, loading gave %v", err, loadErr)
			}
			if data, err := afero.ReadFile(fs, path); err != nil || string(data) != saved {
				t.Fatalf("file holds %q, %v, want what was saved", data, err)
			}
		})
	}
}
