package task

import (
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/afero"
)

// delayedSaveFs holds the first save-file write at OpenFile until the test
// releases it. The test releases it only after a second TaskStore sharing the
// same path has loaded and saved, which makes the two-writer interleave an
// enforced order rather than a scheduler race.
type delayedSaveFs struct {
	afero.Fs
	armed   bool
	once    sync.Once
	reached chan struct{}
	release chan struct{}
}

// OpenFile is the seam afero.WriteFile uses for the store's temporary save
// file, so blocking here blocks the first writer before it writes any bytes.
func (f *delayedSaveFs) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	if f.armed && strings.HasSuffix(name, ".tmp") {
		f.once.Do(func() {
			close(f.reached)
			<-f.release
		})
	}
	return f.Fs.OpenFile(name, flag, perm)
}

// TestTaskStoreConcurrentWritersBothPersist pins the store-file contract that
// every writer of one task file joins a single serialized mutation: when two
// TaskStore instances over the same stateDir/sessionID mutate concurrently,
// both mutations survive, in either serialization order.
//
// Two store instances are exactly what two concurrent surface calls create, so
// per-instance locking alone is not enough. Today each writer stages its
// mutation from its own load and then renames its whole snapshot over the
// file, so the last rename wins and the other writer's task is lost. The
// green shape is a store-file-level lock all writers of that file join (the
// surface handler now, the hub's evener/tasks/list steering handler later),
// not a lock local to one caller.
func TestTaskStoreConcurrentWritersBothPersist(t *testing.T) {
	const sessionID = "concurrent-writers"
	dir := t.TempDir()
	base := afero.NewOsFs()

	firstGate := &delayedSaveFs{
		Fs:      base,
		reached: make(chan struct{}),
		release: make(chan struct{}),
	}
	first := NewTaskStore(dir, sessionID).SetFs(firstGate)
	second := NewTaskStore(dir, sessionID).SetFs(base)

	if err := first.Load(); err != nil {
		t.Fatalf("load the first store: %v", err)
	}
	if err := second.Load(); err != nil {
		t.Fatalf("load the second store: %v", err)
	}

	var (
		wg       sync.WaitGroup
		firstErr error
	)
	firstGate.armed = true
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, firstErr = first.Append([]TaskInput{{
			Type:        TaskTypeImplement,
			Description: "first writer task",
			Prompt:      "do the first writer's work",
		}})
	}()

	// Wait until the first writer is staged and blocked at its save-file write,
	// then let the second writer complete its own load-modify-save.
	select {
	case <-firstGate.reached:
	case <-time.After(30 * time.Second):
		close(firstGate.release)
		wg.Wait()
		t.Fatal("the first writer never reached its save-file write")
	}
	if _, err := second.Append([]TaskInput{{
		Type:        TaskTypeVerify,
		Description: "second writer task",
		Prompt:      "do the second writer's work",
	}}); err != nil {
		close(firstGate.release)
		wg.Wait()
		t.Fatalf("second writer append: %v", err)
	}
	close(firstGate.release)
	wg.Wait()
	if firstErr != nil {
		t.Fatalf("first writer append: %v", firstErr)
	}

	oracle := NewTaskStore(dir, sessionID)
	if err := oracle.Load(); err != nil {
		t.Fatalf("load the durable task store: %v", err)
	}
	tasks := oracle.View()
	descriptions := make(map[string]int, len(tasks))
	ids := make(map[int]bool, len(tasks))
	for _, task := range tasks {
		descriptions[task.Description]++
		if ids[task.ID] {
			t.Fatalf("durable task ids collide: %d appears twice", task.ID)
		}
		ids[task.ID] = true
	}
	if len(tasks) != 2 || descriptions["first writer task"] != 1 || descriptions["second writer task"] != 1 {
		t.Fatalf("concurrent writers persisted %d task(s) with descriptions %v, want both writers' tasks", len(tasks), descriptions)
	}
}
