package tasktool_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/task"
)

func sessionWithTask(t *testing.T) *agent.Session {
	t.Helper()
	s := newTaskSession(t, nil)
	taskList(t, s, `{"add":[{"type":"implement","description":"existing","prompt":"keep me"}]}`)
	return s
}

func TestTaskTool_ViewIsBareCall(t *testing.T) {
	t.Parallel()
	s := sessionWithTask(t)
	if res := taskList(t, s, `{}`); !strings.Contains(res.FullOutput, "1. [open]") {
		t.Fatalf("bare call must return the list: %q", res.FullOutput)
	}
}

func TestTaskTool_EmptyArraysAreNoOps(t *testing.T) {
	t.Parallel()
	s := sessionWithTask(t)
	res := taskList(t, s, `{"add":[],"update":[]}`)
	if !strings.Contains(res.FullOutput, "1. [open]") || res.FullOutput != taskList(t, s, `{}`).FullOutput {
		t.Fatalf("empty arrays must return the same list as a bare call: %q", res.FullOutput)
	}
}

func TestTaskTool_AddAcceptsTitleAliasAndDefaultType(t *testing.T) {
	t.Parallel()
	s := newTaskSession(t, nil)
	res := taskList(t, s, `{"add":[{"title":"step one","prompt":"first prompt"}]}`)
	if !strings.Contains(res.FullOutput, "#1") {
		t.Fatalf("output missing assigned ID token #1: %q", res.FullOutput)
	}
	tasks := s.Tasks()
	if len(tasks) != 1 || tasks[0].Description != "step one" || tasks[0].Type != task.TaskTypeImplement || tasks[0].Status != task.TaskOpen {
		t.Fatalf("task after title-only add: %+v", tasks)
	}
}

func TestTaskTool_AddNullTitleRejected(t *testing.T) {
	t.Parallel()
	rejectTaskList(t, newTaskSession(t, nil), `{"add":[{"title":null,"prompt":"p"}]}`)
}

func TestTaskTool_AddMixedDefaultAndExplicitTypesDoesNotDuplicate(t *testing.T) {
	t.Parallel()
	s := newTaskSession(t, nil)
	taskList(t, s, `{"add":[
		{"description":"task A","prompt":"pA"},
		{"type":"verify","description":"task B","prompt":"pB"}
	]}`)
	tasks := s.Tasks()
	if len(tasks) != 2 || tasks[0].Description != "task A" || tasks[0].Type != task.TaskTypeImplement ||
		tasks[1].Description != "task B" || tasks[1].Type != task.TaskTypeVerify {
		t.Fatalf("tasks after mixed add: %+v", tasks)
	}
}

func TestTaskTool_AddReturnsAssignedIDs(t *testing.T) {
	t.Parallel()
	s := sessionWithTask(t)
	res := taskList(t, s, `{"add":[
		{"type":"research","description":"second task","prompt":"do research"},
		{"type":"fix","description":"third task","prompt":"fix issue"}
	]}`)
	checkAck(t, res.FullOutput, ackProgress{remaining: 3, total: 3}, "2", "#2", "#3")
	tasks := s.Tasks()
	if len(tasks) != 3 || tasks[1].Status != task.TaskOpen || tasks[2].Status != task.TaskOpen {
		t.Fatalf("new tasks should start open: %+v", tasks)
	}
}

func TestTaskTool_CombinedAddUpdate(t *testing.T) {
	t.Parallel()
	s := sessionWithTask(t)
	res := taskList(t, s, `{
		"add":[{"type":"implement","description":"first","prompt":"do one"}],
		"update":[{"id":1,"status":"in_progress"}]
	}`)
	if !strings.Contains(res.FullOutput, "#2") || !strings.Contains(res.FullOutput, "1→in_progress") {
		t.Fatalf("combined acknowledgment: %q", res.FullOutput)
	}
	if tasks := s.Tasks(); len(tasks) != 2 || tasks[0].Status != task.TaskInProgress || tasks[1].Status != task.TaskOpen {
		t.Fatalf("combined call must update existing and add new: %+v", tasks)
	}
}

func TestTaskTool_MixedAddAndNonTerminalUpdateCarriesProgress(t *testing.T) {
	t.Parallel()
	s := sessionWithTask(t)
	res := taskList(t, s, `{
		"add":[{"description":"new task","type":"implement","prompt":"p"}],
		"update":[{"id":1,"status":"open","notes":"reopened with a note"}]
	}`)
	checkAck(t, res.Output, ackProgress{remaining: 2, total: 2}, "1", "#2", "1")
}

func TestTaskTool_UpdateReferencesThisCallAddsRejected(t *testing.T) {
	t.Parallel()
	s := newTaskSession(t, nil)
	res := rejectTaskList(t, s, `{
		"add":[{"type":"implement","description":"first","prompt":"do one"}],
		"update":[{"id":5,"status":"in_progress"}]
	}`)
	if !strings.Contains(res.FullOutput, "5") {
		t.Fatalf("error missing unknown ID: %s", res.FullOutput)
	}
	// A guessed ID is invalid even when the add would assign it.
	rejectTaskList(t, s, `{"add":[{"type":"implement","description":"first","prompt":"do one"}],"update":[{"id":1,"status":"in_progress"}]}`)
}

func TestTaskTool_UpdateDependsOnSameCallAddRejected(t *testing.T) {
	t.Parallel()
	s := sessionWithTask(t)
	res := rejectTaskList(t, s, `{
		"add":[{"type":"implement","description":"new","prompt":"p"}],
		"update":[{"id":1,"depends_on":[2]}]
	}`)
	if !strings.Contains(res.FullOutput, "2") {
		t.Fatalf("error missing unknown dependency: %s", res.FullOutput)
	}
}

func TestTaskTool_SameBatchAddDepsAllowed(t *testing.T) {
	t.Parallel()
	s := newTaskSession(t, nil)
	taskList(t, s, `{"add":[
		{"type":"implement","description":"first","prompt":"p"},
		{"type":"verify","description":"second","prompt":"p","depends_on":[1]}
	]}`)
	if tasks := s.Tasks(); len(tasks) != 2 || !slices.Equal(tasks[1].DependsOn, []int{1}) {
		t.Fatalf("same-batch dependency missing: %+v", tasks)
	}
}

func TestTaskTool_AddDepOnUnknownRejected(t *testing.T) {
	t.Parallel()
	rejectTaskList(t, newTaskSession(t, nil), `{"add":[{"type":"implement","description":"x","prompt":"p","depends_on":[99]}]}`)
}

func TestTaskTool_SingleInProgressUnderCombinedBatch(t *testing.T) {
	t.Parallel()
	s := newTaskSession(t, nil)
	taskList(t, s, `{"add":[{"description":"a","prompt":"p"},{"description":"b","prompt":"p"}]}`)
	rejectTaskList(t, s, `{"update":[{"id":1,"status":"in_progress"},{"id":2,"status":"in_progress"}]}`)
}

func TestTaskTool_OldActionShapeRejectedHelpfully(t *testing.T) {
	t.Parallel()
	rejectTaskList(t, newTaskSession(t, nil), `{"action":"view"}`)
}

func TestTaskTool_NoOpUpdateEntryRejected(t *testing.T) {
	t.Parallel()
	res := rejectTaskList(t, sessionWithTask(t), `{"update":[{"id":1}]}`)
	if !strings.Contains(res.FullOutput, "1") {
		t.Fatalf("diagnostic missing id-only entry: %q", res.FullOutput)
	}
}

func TestTaskTool_RejectsUnknownNestedFieldsAtomically(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args map[string]any
		want []string
	}{
		{
			name: "add brief instead of description",
			args: map[string]any{"add": []any{map[string]any{
				"type": "implement", "brief": "wrong field", "prompt": "do it",
			}}},
			want: []string{"brief", "description", "type", "prompt"},
		},
		{
			name: "add missing description",
			args: map[string]any{"add": []any{map[string]any{
				"type": "implement", "prompt": "do it",
			}}},
			want: []string{"description", "type", "prompt"},
		},
		{
			name: "add unknown field alongside valid mutation",
			args: map[string]any{"add": []any{
				map[string]any{"type": "implement", "description": "valid", "prompt": "do it"},
				map[string]any{"type": "verify", "description": "invalid", "prompt": "check it", "unknown": true},
			}},
			want: []string{"unknown"},
		},
		{
			name: "malformed update alongside valid mutation",
			args: map[string]any{"update": []any{
				map[string]any{"id": 1, "status": "done"},
				map[string]any{"id": 1, "brief": "invalid"},
			}},
			want: []string{"brief", "id", "status", "notes"},
		},
		{
			name: "unknown fields report in sorted order",
			args: map[string]any{"update": []any{
				map[string]any{"id": 1, "zeta": true, "alpha": true},
			}},
			want: []string{`"alpha", "zeta"`},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			args, err := json.Marshal(tc.args)
			if err != nil {
				t.Fatal(err)
			}
			res := rejectTaskList(t, sessionWithTask(t), string(args))
			for _, want := range tc.want {
				if !strings.Contains(res.FullOutput, want) {
					t.Errorf("diagnostic = %q, want %q", res.FullOutput, want)
				}
			}
		})
	}
}
