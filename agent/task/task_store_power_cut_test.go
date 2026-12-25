package task

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/spf13/afero"
)

// The directory sync is the last step of a durable write, after the synced
// contents are renamed into place. A failure there leaves the new list live, so
// the save stands and memory agrees with the file.
func TestTaskStoreSaveSyncsPublishedList(t *testing.T) {
	for name, syncErr := range map[string]error{"synced": nil, "directory sync fails": syscall.EIO} {
		t.Run(name, func(t *testing.T) {
			store := NewTaskStore(t.TempDir(), "durable")
			var synced []string
			store.syncDir = func(dir string) error {
				synced = append(synced, dir)
				if info, err := os.Stat(store.path); err != nil || info.Size() == 0 {
					t.Errorf("directory synced before the list was published: %v, %v", info, err)
				}
				return syncErr
			}
			if _, err := store.Append([]TaskInput{{Description: "keep", Prompt: "p"}}); err != nil {
				t.Fatal(err)
			}
			if len(synced) != 1 || synced[0] != filepath.Dir(store.path) {
				t.Fatalf("synced directories = %q, want one sync of the task directory", synced)
			}
			assertReloadedTasks(t, store.fs, store.path, store.View())
		})
	}
}

// An empty file carries no list to preserve, so it loads like a missing one
// and the store keeps accepting tasks.
func TestTaskStoreLoadsEmptyFileAsMissing(t *testing.T) {
	fs := afero.NewMemMapFs()
	store := NewTaskStore("/state", "emptied").SetFs(fs)
	if err := afero.WriteFile(fs, store.path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := store.Load(); err != nil {
		t.Fatalf("Load of an empty file: %v", err)
	}
	if _, err := store.Append([]TaskInput{{Description: "next", Prompt: "p"}}); err != nil {
		t.Fatalf("Append after loading an empty file: %v", err)
	}
	assertReloadedTasks(t, fs, store.path, store.View())
}
