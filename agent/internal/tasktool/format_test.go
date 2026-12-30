package tasktool

import (
	"strings"
	"testing"

	taskpkg "primeradiant.com/evener/agent/task"
)

func TestFormatTaskList(t *testing.T) {
	t.Parallel()
	tasks := []taskpkg.Task{
		{ID: 1, Type: taskpkg.TaskTypeImplement, Description: "Set up parser", Status: taskpkg.TaskDone},
		{ID: 2, Type: taskpkg.TaskTypeImplement, Description: "Wire the lexer", Status: taskpkg.TaskInProgress, DependsOn: []int{1}, ReasoningEffort: "high"},
		{ID: 3, Type: taskpkg.TaskTypeVerify, Description: "Check output", Status: taskpkg.TaskOpen, Notes: []string{"deferred until parser lands"}},
	}

	out := FormatList(tasks)
	if strings.Contains(out, "{") || strings.Contains(out, `"id"`) || strings.Contains(out, `"status"`) {
		t.Fatalf("task list must be plain text, not JSON:\n%s", out)
	}
	for _, want := range []string{"1.", "Set up parser", "done", "in_progress", "Wire the lexer", "depends on: 1", "effort: high", "deferred until parser lands", "1 done, 0 cancelled, 2 remaining (3 total)"} {
		if !strings.Contains(out, want) {
			t.Fatalf("task list missing %q:\n%s", want, out)
		}
	}

	if got := FormatList(nil); got != "No tasks." {
		t.Fatalf("empty task list = %q, want %q", got, "No tasks.")
	}
}

func TestFormatTaskUpdatesNamesTheIDOfAnUpdateWithoutAStatus(t *testing.T) {
	if got := formatTaskUpdates([]taskpkg.TaskUpdate{{ID: 7}}); got != "7" {
		t.Fatalf("statusless update = %q, want its id", got)
	}
}
