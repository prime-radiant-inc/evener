package tasktool_test

import (
	"bytes"
	"testing"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/fuzz/fault"
)

func TestSession_TasksWithErrorClearsInitialLoadErrorAfterStoreRepair(t *testing.T) {
	t.Parallel()
	// TasksWithError's contract treats nil plus an empty slice as authoritative
	// state; a non-nil error means the aggregate is unavailable to envelopes.
	base := afero.NewMemMapFs()
	store := task.NewTaskStore("/state", "repaired-session").SetFs(base)
	if err := afero.WriteFile(base, "/state/tasks/repaired-session.json", []byte("{malformed"), 0o644); err != nil {
		t.Fatal(err)
	}
	initialErr := store.Load()
	if initialErr == nil {
		t.Fatal("initial malformed Load unexpectedly succeeded")
	}
	if err := afero.WriteFile(base, "/state/tasks/repaired-session.json", []byte("[]"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := newTaskSession(t, store)
	taskList(t, s, `{}`)
	tasks, err := s.TasksWithError()
	if len(tasks) != 0 || err != nil {
		t.Fatalf("TasksWithError after successful existing reload = tasks=%v err=%v; want authoritative empty snapshot with nil error", tasks, err)
	}
}

func TestSession_TaskListRecoversAfterTransientLoadFailure(t *testing.T) {
	t.Parallel()
	base := afero.NewMemMapFs()
	path := "/state/tasks/transient-session.json"
	seed := task.NewTaskStore("/state", "transient-session").SetFs(base)
	if _, err := seed.Append([]task.TaskInput{{Description: "survives recovery", Prompt: "keep me"}}); err != nil {
		t.Fatal(err)
	}
	original, err := afero.ReadFile(base, path)
	if err != nil {
		t.Fatal(err)
	}
	store := task.NewTaskStore("/state", "transient-session").SetFs(base)

	store.SetFs(fault.FS(base, fault.FromBytes([]byte{0})))
	if err := store.Load(); err == nil {
		t.Fatal("transient initial Load unexpectedly succeeded")
	}
	if got, err := afero.ReadFile(base, path); err != nil || !bytes.Equal(got, original) {
		t.Fatalf("failed initial Load changed original bytes: got %q, err=%v", got, err)
	}
	store.SetFs(base) // external repair: the file is readable again.

	s := newTaskSession(t, store)
	if _, err := s.TasksWithError(); err == nil {
		t.Fatal("session lost the store load failure before task_list")
	}
	taskList(t, s, `{}`)
	if err := store.LoadError(); err != nil {
		t.Fatalf("store.LoadError after recovered task_list = %v, want nil", err)
	}
	tasks, err := s.TasksWithError()
	if err != nil || len(tasks) != 1 || tasks[0].Description != "survives recovery" {
		t.Fatalf("TasksWithError after recovered task_list = tasks=%v err=%v; want recovered authoritative task snapshot", tasks, err)
	}
	if got, err := afero.ReadFile(base, path); err != nil || !bytes.Equal(got, original) {
		t.Fatalf("recovered task_list changed original bytes: got %q, err=%v", got, err)
	}
}

func TestSession_SharedTaskListRecoveryClearsOwnerLoadError(t *testing.T) {
	t.Parallel()
	base := afero.NewMemMapFs()
	seed := task.NewTaskStore("/state", "shared-recovery").SetFs(base)
	if _, err := seed.Append([]task.TaskInput{{Description: "shared task", Prompt: "survives child repair"}}); err != nil {
		t.Fatal(err)
	}
	store := task.NewTaskStore("/state", "shared-recovery").SetFs(base)
	store.SetFs(fault.FS(base, fault.FromBytes([]byte{0})))
	initialErr := store.Load()
	if initialErr == nil {
		t.Fatal("initial transient Load unexpectedly succeeded")
	}
	store.SetFs(base)

	owner := newTaskSession(t, store)
	child := newTaskSession(t, store)
	if _, err := owner.TasksWithError(); err == nil {
		t.Fatal("owner lost the shared load failure before child recovery")
	}
	taskList(t, child, `{}`)
	if tasks, err := owner.TasksWithError(); len(tasks) != 1 || tasks[0].Description != "shared task" || err != nil {
		t.Fatalf("owner TasksWithError immediately after child recovery = tasks=%v err=%v; want recovered authoritative task snapshot", tasks, err)
	}

	taskList(t, owner, `{}`)
	if tasks, err := owner.TasksWithError(); len(tasks) != 1 || tasks[0].Description != "shared task" || err != nil {
		t.Fatalf("owner TasksWithError after owner task_list = tasks=%v err=%v; want recovered authoritative task snapshot", tasks, err)
	}
}
