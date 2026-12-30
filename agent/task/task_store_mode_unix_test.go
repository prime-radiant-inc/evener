//go:build unix

package task

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Whoever the umask lets read a task list can read it after every save, not
// only the first.
func TestSavedTasksLeaveTheirModeToTheUmask(t *testing.T) {
	defer syscall.Umask(syscall.Umask(0o027))
	dir := t.TempDir()
	store := NewTaskStore(dir, "session")
	for _, name := range []string{"first", "second"} {
		if _, err := store.Append([]TaskInput{{Description: name, Prompt: "do it"}}); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(filepath.Join(dir, "tasks", "session.json"))
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o640 {
			t.Errorf("after the %s task the list has mode %04o, want 0640", name, got)
		}
	}
}
