package tasktool_test

import (
	"encoding/json"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/sessiontest"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/task"
)

func TestMain(m *testing.M) { sessiontest.Main(m) }

func newTaskSession(t *testing.T, store *task.TaskStore) *agent.Session {
	t.Helper()
	client, _ := agenttest.OpenAIClient()
	s, err := agent.NewSession(client, provider.NewOpenAIProfile("test"), execenv.NewLocalExecutionEnvironment(t.TempDir()), agent.SessionConfig{
		ToolsOnly: true, StateDir: t.TempDir(), ExternalTaskStore: store,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func taskList(t *testing.T, s *agent.Session, args string) agent.ExternalToolResult {
	t.Helper()
	res, err := s.InvokeExternalTool(t.Context(), "", "task_list", json.RawMessage(args))
	if err != nil || res.IsError {
		t.Fatalf("task_list(%s): %v: %s", args, err, res.Output)
	}
	return res
}

func taskState(t *testing.T, res agent.ExternalToolResult) []agent.TaskToolState {
	t.Helper()
	var state []agent.TaskToolState
	if err := json.Unmarshal(res.ToolState, &state); err != nil {
		t.Fatalf("decode task state: %v; raw=%s", err, res.ToolState)
	}
	return state
}

func rejectTaskList(t *testing.T, s *agent.Session, args string) agent.ExternalToolResult {
	t.Helper()
	before, err := s.TasksWithError()
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.InvokeExternalTool(t.Context(), "", "task_list", json.RawMessage(args))
	if err != nil || !res.IsError {
		t.Fatalf("task_list(%s) should reject the call: %v, %+v", args, err, res)
	}
	if after, err := s.TasksWithError(); err != nil || !reflect.DeepEqual(after, before) {
		t.Fatalf("rejected call changed tasks: before=%+v after=%+v err=%v", before, after, err)
	}
	return res
}

type ackProgress struct {
	done, cancelled, remaining, total int
}

// The task card's parseProgress in taskCard.tsx reads these fields from the
// acknowledgment. The preceding wording is free to change.
var progressFooter = regexp.MustCompile(`\bProgress:\s*(\d+)\s+done,\s*(\d+)\s+cancelled,\s*(\d+)\s+remaining\s*\((\d+)\s+total\)\.$`)

func checkAck(t *testing.T, output string, want ackProgress, numbers ...string) {
	t.Helper()
	fields := progressFooter.FindStringSubmatch(output)
	if fields == nil {
		t.Fatalf("missing task-card progress footer: %q", output)
	}
	count := func(s string) int {
		n, err := strconv.Atoi(s)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	got := ackProgress{done: count(fields[1]), cancelled: count(fields[2]), remaining: count(fields[3]), total: count(fields[4])}
	if got != want {
		t.Fatalf("task-card progress = %+v, want %+v: %q", got, want, output)
	}
	prefix := strings.TrimSuffix(output, fields[0])
	tokens := regexp.MustCompile(`#?\d+`).FindAllString(prefix, -1)
	if !slices.Equal(tokens, numbers) || strings.ContainsAny(output, "\r\n") || strings.Count(output, ".") != 2 {
		t.Fatalf("want a short acknowledgment with %v, got %q", numbers, output)
	}
}

func TestTaskListTool_UpdateWithNotes(t *testing.T) {
	t.Parallel()
	s := newTaskSession(t, nil)
	taskList(t, s, `{"add":[{"type":"research","description":"Build project","prompt":"Run make"}]}`)
	taskList(t, s, `{"update":[{"id":1,"status":"in_progress","notes":"make failed with missing libfoo"}]}`)
	if view := taskList(t, s, `{}`); !strings.Contains(view.Output, "make failed with missing libfoo") {
		t.Fatalf("view missing task note: %s", view.Output)
	}
}

func TestTaskListTool_UpdateReasoningEffort(t *testing.T) {
	t.Parallel()
	s := newTaskSession(t, nil)
	taskList(t, s, `{"add":[{"type":"implement","description":"Do the work","prompt":"Build it"}]}`)
	taskList(t, s, `{"update":[{"id":1,"status":"in_progress","reasoning_effort":"high"}]}`)
	if view := taskList(t, s, `{}`); !strings.Contains(view.Output, "high") {
		t.Fatalf("view missing selected effort: %s", view.Output)
	}
	taskList(t, s, `{"update":[{"id":1,"status":"in_progress","reasoning_effort":"xhigh"}]}`)
	if tasks := s.Tasks(); len(tasks) != 1 || tasks[0].ReasoningEffort != "xhigh" {
		t.Fatalf("effort after escalation: %+v", tasks)
	}
}

func TestTaskListTool_AppendPreservesReasoningEffortAndType(t *testing.T) {
	t.Parallel()
	s := newTaskSession(t, nil)
	taskList(t, s, `{"add":[{"type":"fix","description":"Repair flaky test","prompt":"Stabilize the test after the regression","reasoning_effort":"xhigh"}]}`)
	if tasks := s.Tasks(); len(tasks) != 1 || tasks[0].Type != task.TaskTypeFix || tasks[0].ReasoningEffort != "xhigh" {
		t.Fatalf("task after add: %+v", tasks)
	}
}

func TestTaskListTool_AppendViewUpdate(t *testing.T) {
	t.Parallel()
	s := newTaskSession(t, nil)
	add := taskList(t, s, `{"add":[
		{"type":"research","description":"Read auth code","prompt":"Read the auth module"},
		{"type":"research","description":"Write tests","prompt":"Write tests for auth"}
	]}`)
	checkAck(t, add.Output, ackProgress{remaining: 2, total: 2}, "2", "#1", "#2")
	if view := taskList(t, s, `{}`); strings.Count(view.Output, "[open]") != 2 {
		t.Fatalf("view after add: %s", view.Output)
	}
	update := taskList(t, s, `{"update":[{"id":1,"status":"done"}]}`)
	checkAck(t, update.Output, ackProgress{done: 1, remaining: 1, total: 2}, "1")
	if view := taskList(t, s, `{}`); !strings.Contains(view.Output, "1. [done]") {
		t.Fatalf("view after update: %s", view.Output)
	}
}

const addDependentTasks = `{"add":[
	{"type":"research","description":"Task A","prompt":"Do A"},
	{"type":"research","description":"Task B","prompt":"Do B","depends_on":[1]}
]}`

func TestTaskListTool_AppendWithDependsOn(t *testing.T) {
	t.Parallel()
	s := newTaskSession(t, nil)
	taskList(t, s, addDependentTasks)
	view := taskList(t, s, `{}`)
	// Look for the prerequisite ID on the dependent's line, not on its own.
	lines := strings.Split(view.Output, "\n")
	if len(lines) < 2 || !strings.Contains(lines[1], "Task B") || !strings.Contains(lines[1], "1") {
		t.Fatalf("view missing dependency: %s", view.Output)
	}
	if tasks := s.Tasks(); len(tasks) != 2 || !slices.Equal(tasks[1].DependsOn, []int{1}) {
		t.Fatalf("tasks after add: %+v", tasks)
	}
}

func TestTaskListTool_AppendResponseIsMinimal(t *testing.T) {
	t.Parallel()
	s := newTaskSession(t, nil)
	add := taskList(t, s, addDependentTasks)
	checkAck(t, add.Output, ackProgress{remaining: 2, total: 2}, "2", "#1", "#2")
	for _, detail := range []string{"Task A", "Task B", "Do A", "Do B", "in_progress"} {
		if strings.Contains(add.Output, detail) {
			t.Fatalf("acknowledgment contains %q: %s", detail, add.Output)
		}
	}
}

func TestTaskListTool_UpdateStaysMinimalWhenBlocked(t *testing.T) {
	t.Parallel()
	s := newTaskSession(t, nil)
	taskList(t, s, `{"add":[
		{"type":"research","description":"Task A","prompt":"Do A"},
		{"type":"research","description":"Task B","prompt":"Do B","depends_on":[1]},
		{"type":"research","description":"Task C","prompt":"Do C","depends_on":[2]}
	]}`)
	taskList(t, s, `{"update":[{"id":1,"status":"in_progress"}]}`)
	res := taskList(t, s, `{"update":[{"id":3,"status":"cancelled"}]}`)
	checkAck(t, res.Output, ackProgress{cancelled: 1, remaining: 2, total: 3}, "3")
	for _, item := range s.Tasks() {
		if strings.Contains(res.Output, item.Description) {
			t.Fatalf("acknowledgment leaked task %d: %s", item.ID, res.Output)
		}
	}
}

func TestTaskListTool_UpdateNonCurrentLeavesExistingCurrentMarkerFalse(t *testing.T) {
	t.Parallel()
	s := newTaskSession(t, nil)
	taskList(t, s, `{"add":[
		{"type":"implement","description":"first","prompt":"first"},
		{"type":"implement","description":"current","prompt":"current"},
		{"type":"implement","description":"non-current","prompt":"non-current"}
	]}`)
	// Task 2 was auto-advanced by the previous call, not started by this one.
	taskList(t, s, `{"update":[{"id":1,"status":"done"}]}`)
	res := taskList(t, s, `{"update":[{"id":3,"status":"done"}]}`)
	state := taskState(t, res)
	if len(state) != 3 || state[1].ID != 2 || state[1].Started == nil || *state[1].Started {
		t.Fatalf("existing current task should report started=false: %s", res.ToolState)
	}
}

func TestTaskListTool_UpdateRejectsMultipleInProgress(t *testing.T) {
	t.Parallel()
	s := newTaskSession(t, nil)
	taskList(t, s, `{"add":[
		{"type":"research","description":"Task A","prompt":"Do A"},
		{"type":"research","description":"Task B","prompt":"Do B"}
	]}`)
	res := rejectTaskList(t, s, `{"update":[{"id":1,"status":"in_progress"},{"id":2,"status":"in_progress"}]}`)
	if !strings.Contains(res.Output, "in_progress") {
		t.Fatalf("error missing rejected status: %s", res.Output)
	}
}
