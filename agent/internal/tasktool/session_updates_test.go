package tasktool_test

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/task"
)

func TestTaskTool_UpdateNotesOnlyKeepsStatus(t *testing.T) {
	t.Parallel()
	s := newTaskSession(t, nil)
	taskList(t, s, `{"add":[{"description":"note-me","type":"implement","prompt":"do it"}]}`)
	for _, step := range []struct {
		args   string
		status task.TaskStatus
	}{
		{`{"update":[{"id":1,"notes":"progress note"}]}`, task.TaskOpen},
		{`{"update":[{"id":1,"status":"done"}]}`, task.TaskDone},
	} {
		res := taskList(t, s, step.args)
		state := taskState(t, res)
		if len(state) != 1 || state[0].ID != 1 || state[0].Status != step.status {
			t.Fatalf("tool state after %s: %s", step.args, res.ToolState)
		}
	}
}

func TestTaskTool_UpdateMarkerOnlyDescribesExplicitFinalInProgress(t *testing.T) {
	t.Parallel()
	for _, status := range []task.TaskStatus{task.TaskOpen, task.TaskDone, task.TaskCancelled} {
		t.Run(string(status), func(t *testing.T) {
			s := sessionWithTask(t)
			if status != task.TaskOpen {
				taskList(t, s, `{"update":[{"id":1,"status":"in_progress"}]}`)
			}
			res := taskList(t, s, fmt.Sprintf(`{"update":[{"id":1,"status":%q}]}`, status))
			state := taskState(t, res)
			if len(state) != 1 || state[0].ID != 1 || state[0].Status != status || state[0].Started != nil {
				t.Fatalf("%s update should omit the started marker: %s", status, res.ToolState)
			}
		})
	}
}

func TestTaskTool_NotesOnlyUpdateWorks(t *testing.T) {
	t.Parallel()
	s := sessionWithTask(t)
	taskList(t, s, `{"update":[{"id":1,"status":"in_progress"}]}`)
	res := taskList(t, s, `{"update":[{"id":1,"notes":"found the root cause"}]}`)
	checkAck(t, res.FullOutput, "1", "0", "0", "1", "1")
	if strings.Contains(res.FullOutput, "→") || s.Tasks()[0].Status != task.TaskInProgress {
		t.Fatalf("notes-only update reported a status change: %s", res.FullOutput)
	}
}

func TestTaskTool_CancelledTerminalListUsesOutcomeSummary(t *testing.T) {
	t.Parallel()
	s := newTaskSession(t, nil)
	taskList(t, s, `{"add":[{"description":"stop","prompt":"stop"}]}`)
	cancelled := taskList(t, s, `{"update":[{"id":1,"status":"cancelled"}]}`)
	summary := task.Summarize(s.Tasks())
	if !summary.NoActionableTasks() || summary.AllDone() || summary.Cancelled != 1 {
		t.Fatalf("cancelled list summary: %+v", summary)
	}
	// A cancelled terminal list needs its own outcome between the acknowledgment
	// and progress, distinct from the successful completion outcome.
	done := taskList(t, sessionWithTask(t), `{"update":[{"id":1,"status":"done"}]}`)
	cancelParts := strings.Split(cancelled.FullOutput, ". ")
	doneParts := strings.Split(done.FullOutput, ". ")
	if len(cancelParts) != 3 || len(doneParts) != 3 || cancelParts[1] == "" || cancelParts[1] == doneParts[1] {
		t.Fatalf("terminal outcomes: cancelled=%q done=%q", cancelled.FullOutput, done.FullOutput)
	}
	checkAck(t, cancelParts[0]+". "+cancelParts[2], "1", "0", "1", "0", "1")
}

func sessionWithDependency(t *testing.T) *agent.Session {
	t.Helper()
	s := newTaskSession(t, nil)
	taskList(t, s, addDependentTasks)
	return s
}

func TestTaskTool_UpdateInheritKeepsExistingEffort(t *testing.T) {
	t.Parallel()
	s := sessionWithDependency(t)
	for _, args := range []string{
		`{"update":[{"id":1,"reasoning_effort":"high"}]}`,
		`{"update":[{"id":1,"notes":"still high","reasoning_effort":"inherit"}]}`,
	} {
		taskList(t, s, args)
		if got := s.Tasks()[0].ReasoningEffort; got != "high" {
			t.Fatalf("effort after %s = %q, want high", args, got)
		}
	}
}

func TestTaskTool_UpdatePlaceholderDependsOnKeepsDependencies(t *testing.T) {
	t.Parallel()
	for name, deps := range map[string]string{"empty": "[]", "null": "null"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := sessionWithDependency(t)
			taskList(t, s, fmt.Sprintf(`{"update":[{"id":2,"notes":"decided to keep the order","depends_on":%s}]}`, deps))
			if got := s.Tasks()[1].DependsOn; !slices.Equal(got, []int{1}) {
				t.Fatalf("depends_on = %v, want [1] kept", got)
			}
		})
	}
}

func TestTaskTool_UpdateZeroDependsOnClearsDependencies(t *testing.T) {
	t.Parallel()
	s := sessionWithDependency(t)
	taskList(t, s, `{"update":[{"id":2,"depends_on":[0]}]}`)
	if got := s.Tasks()[1].DependsOn; len(got) != 0 {
		t.Fatalf("depends_on = %v, want cleared", got)
	}
}

func TestTaskTool_ZeroDependsOnMixedOrOnAddRejected(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ args, token string }{
		"update mixed": {`{"update":[{"id":2,"depends_on":[0,1]}]}`, "[0]"},
		"add":          {`{"add":[{"type":"implement","description":"third","prompt":"p3","depends_on":[0]}]}`, "depends_on"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := sessionWithDependency(t)
			res := rejectTaskList(t, s, tc.args)
			if !strings.Contains(res.FullOutput, tc.token) {
				t.Fatalf("diagnostic missing %q: %s", tc.token, res.FullOutput)
			}
			if tasks := s.Tasks(); len(tasks) != 2 || !slices.Equal(tasks[1].DependsOn, []int{1}) {
				t.Fatalf("rejected call changed dependencies: %+v", tasks)
			}
		})
	}
}

func TestTaskTool_UpdatePlaceholderNotesNotAppended(t *testing.T) {
	t.Parallel()
	for _, notes := range []string{"", "null", " NULL ", "Null"} {
		t.Run(notes, func(t *testing.T) {
			t.Parallel()
			s := sessionWithDependency(t)
			taskList(t, s, fmt.Sprintf(`{"update":[{"id":1,"status":"in_progress","notes":%q}]}`, notes))
			if got := s.Tasks()[0].Notes; len(got) != 0 {
				t.Fatalf("notes = %q, want none appended", got)
			}
		})
	}
}

func TestTaskTool_UpdateRealNotesAppended(t *testing.T) {
	t.Parallel()
	s := sessionWithDependency(t)
	taskList(t, s, `{"update":[{"id":1,"notes":"null pointer in the parser was the cause"}]}`)
	if got := s.Tasks()[0].Notes; !slices.Equal(got, []string{"null pointer in the parser was the cause"}) {
		t.Fatalf("notes = %q", got)
	}
}

func TestTaskTool_PlaceholderOnlyEntrySkipped(t *testing.T) {
	t.Parallel()
	s := sessionWithDependency(t)
	taskList(t, s, `{
		"update":[{"id":2,"depends_on":[]},{"id":1,"status":"in_progress"}],
		"add":[{"type":"verify","description":"third","prompt":"p3"}]
	}`)
	items := s.Tasks()
	if len(items) != 3 || items[0].Status != task.TaskInProgress || !slices.Equal(items[1].DependsOn, []int{1}) || items[2].Description != "third" {
		t.Fatalf("placeholder must preserve dependencies and let both siblings apply: %+v", items)
	}
}

func TestTaskTool_AllPlaceholderUpdateRejectedWithExplanation(t *testing.T) {
	t.Parallel()
	res := rejectTaskList(t, sessionWithDependency(t), `{"update":[{"id":2,"depends_on":[]},{"id":1,"notes":"null"}]}`)
	if !strings.Contains(res.FullOutput, "depends_on") || !strings.Contains(res.FullOutput, "[0]") {
		t.Fatalf("missing dependency clear sentinel: %s", res.FullOutput)
	}
}

func TestTaskTool_PlaceholderEntryWithBadIDRejectsTheCall(t *testing.T) {
	t.Parallel()
	for name, id := range map[string]any{"string": "bad", "zero": 0, "negative": -1, "beyond int": 1e20, "fraction": 1.5, "max int64": int64(math.MaxInt64)} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			raw, err := json.Marshal(id)
			if err != nil {
				t.Fatal(err)
			}
			rejectTaskList(t, sessionWithDependency(t), fmt.Sprintf(`{
				"add":[{"type":"verify","description":"third","prompt":"p3"}],
				"update":[{"id":%s,"notes":""}]
			}`, raw))
		})
	}
}
