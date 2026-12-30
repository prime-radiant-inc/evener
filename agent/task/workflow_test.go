package task

import (
	"reflect"
	"testing"
)

func TestPopulateFromTemplates(t *testing.T) {
	s := newTestStore(t)
	err := s.PopulateFromTemplates([]TaskTemplate{
		{Title: "first", Prompt: "p1"},
		{Title: "second", Prompt: "p2", Type: "verify"},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	tasks := s.View()
	if len(tasks) != 2 {
		t.Fatalf("tasks = %d, want 2", len(tasks))
	}
	if tasks[0].Status != TaskInProgress {
		t.Errorf("first task = %q, want auto-started in_progress", tasks[0].Status)
	}
	if tasks[1].Type != TaskTypeVerify {
		t.Errorf("second Type = %q, want verify", tasks[1].Type)
	}

	// Idempotent: a second populate on a non-empty store is a no-op.
	if err := s.PopulateFromTemplates([]TaskTemplate{{Title: "ignored"}}, nil); err != nil {
		t.Fatal(err)
	}
	if len(s.View()) != 2 {
		t.Errorf("tasks = %d after re-populate, want unchanged 2", len(s.View()))
	}
}

func TestPopulateFromTemplates_ParentTasksInsertExpands(t *testing.T) {
	s := newTestStore(t)
	err := s.PopulateFromTemplates(
		[]TaskTemplate{
			{Title: "lead", Prompt: "p"},
			{Insert: "parent_tasks"}, // replaced by the parent tasks
		},
		[]TaskTemplate{{Title: "from-parent-1"}, {Title: "from-parent-2"}},
	)
	if err != nil {
		t.Fatal(err)
	}
	got := s.View()
	if len(got) != 3 {
		t.Fatalf("tasks = %d, want 3 (lead + 2 parent)", len(got))
	}
	if got[1].Description != "from-parent-1" || got[2].Description != "from-parent-2" {
		t.Errorf("parent_tasks not expanded: %q,%q", got[1].Description, got[2].Description)
	}
}

func TestPopulateFromTemplates_ParentTasksAppendWithoutPlaceholder(t *testing.T) {
	s := newTestStore(t)
	err := s.PopulateFromTemplates(
		[]TaskTemplate{{Title: "role-default", Prompt: "p"}},
		[]TaskTemplate{{Title: "from-parent", Prompt: "a", Type: "verify"}},
	)
	if err != nil {
		t.Fatal(err)
	}
	got := s.View()
	if len(got) != 2 {
		t.Fatalf("tasks = %d, want 2 (role default + parent)", len(got))
	}
	if got[1].Description != "from-parent" || got[1].Type != TaskTypeVerify {
		t.Errorf("parent task not appended: %+v", got[1])
	}
}

func TestPopulateFromTemplates_PersistsEffortAndInsert(t *testing.T) {
	dir := t.TempDir()
	s := newSessionStore(dir, "s")
	err := s.PopulateFromTemplates([]TaskTemplate{
		{Title: "inventory", Prompt: "list files", ReasoningEffort: "low"},
		{Title: "work", Prompt: "implement", Insert: "parent_tasks", ReasoningEffort: "xhigh"},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := s.View()
	if got[0].ReasoningEffort != "low" || got[1].ReasoningEffort != "xhigh" || got[1].Insert != "parent_tasks" {
		t.Fatalf("populated tasks lost template fields: %+v", got)
	}
	if reloaded := reloadStore(t, dir, "s").View(); !reflect.DeepEqual(reloaded, got) {
		t.Fatalf("reloaded tasks differ from populated tasks\n got: %+v\nwant: %+v", reloaded, got)
	}
}

func TestTaskWorkflow_PopulateAndAutoStart(t *testing.T) {
	t.Parallel()
	store := reloadStore(t, t.TempDir(), "workflow-test")

	templates := []TaskTemplate{
		{Title: "Inventory", Prompt: "List files", ReasoningEffort: "low"},
		{Title: "Plan", Prompt: "Analyze task", ReasoningEffort: "xhigh"},
		{Title: "Delegate", Prompt: "Spawn implementer", ReasoningEffort: "low"},
	}

	if err := store.PopulateFromTemplates(templates, nil); err != nil {
		t.Fatal(err)
	}

	// First task should be auto-started.
	current, ok := store.CurrentInProgress()
	if !ok {
		t.Fatal("expected a task in progress")
	}
	if current.Description != "Inventory" {
		t.Errorf("current task = %q, want Inventory", current.Description)
	}
	if current.ReasoningEffort != "low" {
		t.Errorf("effort = %q, want low", current.ReasoningEffort)
	}
}

func TestTaskWorkflow_AdvanceSequence(t *testing.T) {
	t.Parallel()
	store := reloadStore(t, t.TempDir(), "advance-test")

	if err := store.PopulateFromTemplates([]TaskTemplate{
		{Title: "Step 1", Prompt: "First", ReasoningEffort: "low"},
		{Title: "Step 2", Prompt: "Second", ReasoningEffort: "xhigh"},
		{Title: "Step 3", Prompt: "Third", ReasoningEffort: "low"},
	}, nil); err != nil {
		t.Fatal(err)
	}

	// Complete step 1, check next eligible is step 2.
	if _, err := store.Update([]TaskUpdate{{ID: 1, Status: TaskDone}}); err != nil {
		t.Fatal(err)
	}
	eligible := store.NextEligible()
	if len(eligible) == 0 || eligible[0].Description != "Step 2" {
		t.Fatalf("expected Step 2 eligible, got %+v", eligible)
	}
	if eligible[0].ReasoningEffort != "xhigh" {
		t.Errorf("step 2 effort = %q, want xhigh", eligible[0].ReasoningEffort)
	}

	// Start step 2, complete it.
	if _, err := store.Update([]TaskUpdate{{ID: 2, Status: TaskInProgress}}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Update([]TaskUpdate{{ID: 2, Status: TaskDone}}); err != nil {
		t.Fatal(err)
	}
	eligible = store.NextEligible()
	if len(eligible) == 0 || eligible[0].Description != "Step 3" {
		t.Fatalf("expected Step 3 eligible, got %+v", eligible)
	}
}

func TestTaskWorkflow_ParentTaskInsertion(t *testing.T) {
	t.Parallel()
	store := reloadStore(t, t.TempDir(), "parent-test")

	templates := []TaskTemplate{
		{Title: "Understand", Prompt: "Read spec"},
		{Title: "Do work", Prompt: "Implement", Insert: "parent_tasks"},
		{Title: "Verify", Prompt: "Check"},
		{Title: "Clean up", Prompt: "Remove scratch"},
	}
	parentTasks := []TaskTemplate{
		{Title: "Fix solver", Prompt: "Use LAPACK", ReasoningEffort: "low"},
		{Title: "Benchmark", Prompt: "Beat numpy", ReasoningEffort: "low"},
		{Title: "Profile", Prompt: "Check perf", ReasoningEffort: "low"},
	}

	if err := store.PopulateFromTemplates(templates, parentTasks); err != nil {
		t.Fatal(err)
	}
	tasks := store.View()

	// Expected: Understand, Fix solver, Benchmark, Profile, Verify, Clean up
	expected := []string{"Understand", "Fix solver", "Benchmark", "Profile", "Verify", "Clean up"}
	if len(tasks) != len(expected) {
		t.Fatalf("expected %d tasks, got %d: %+v", len(expected), len(tasks), tasks)
	}
	for i, name := range expected {
		if tasks[i].Description != name {
			t.Errorf("task %d: got %q, want %q", i, tasks[i].Description, name)
		}
	}
}

func TestTaskWorkflow_AllTasksComplete(t *testing.T) {
	t.Parallel()
	store := reloadStore(t, t.TempDir(), "complete-test")

	if err := store.PopulateFromTemplates([]TaskTemplate{
		{Title: "Only task", Prompt: "Do it"},
	}, nil); err != nil {
		t.Fatal(err)
	}

	// Complete the only task.
	if _, err := store.Update([]TaskUpdate{{ID: 1, Status: TaskDone}}); err != nil {
		t.Fatal(err)
	}
	eligible := store.NextEligible()
	if len(eligible) != 0 {
		t.Errorf("expected no eligible tasks, got %+v", eligible)
	}

	// All done.
	tasks := store.View()
	for _, task := range tasks {
		if task.Status != TaskDone {
			t.Errorf("task %d status = %q, want done", task.ID, task.Status)
		}
	}
}
