package task

import (
	"testing"
)

// TestTaskStoreConcurrentWritersBothPersist pins the store-file contract that
// every writer of one task file joins a single serialized mutation: when two
// TaskStore instances over the same stateDir/sessionID mutate, both mutations
// survive, in either serialization order.
//
// Two store instances are exactly what two concurrent surface calls create, so
// per-instance locking alone is not enough. A writer that staged its mutation
// from a load that predates another writer's save must not rename that stale
// snapshot over the file; the store-file-level seam every writer joins refreshes
// it first. The window is forced here by loading both stores before either
// saves, so the stale-load interleave is an enforced order rather than a
// scheduler race.
//
// The seam is a lock spanning the whole load-modify-save cycle, so a fixture
// that parks one writer inside its save would also park the other writer on
// that lock; sequencing the two loads is the deterministic equivalent.
func TestTaskStoreConcurrentWritersBothPersist(t *testing.T) {
	const sessionID = "concurrent-writers"
	dir := t.TempDir()

	first := NewTaskStore(dir, sessionID)
	if err := first.Load(); err != nil {
		t.Fatalf("load the first store: %v", err)
	}
	second := NewTaskStore(dir, sessionID)
	if err := second.Load(); err != nil {
		t.Fatalf("load the second store: %v", err)
	}

	if _, err := first.Append([]TaskInput{{
		Type:        TaskTypeImplement,
		Description: "first writer task",
		Prompt:      "do the first writer's work",
	}}); err != nil {
		t.Fatalf("first writer append: %v", err)
	}
	if _, err := second.Append([]TaskInput{{
		Type:        TaskTypeVerify,
		Description: "second writer task",
		Prompt:      "do the second writer's work",
	}}); err != nil {
		t.Fatalf("second writer append: %v", err)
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
