package agent

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/agent/internal/tool"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/llm"
)

func TestTaskReminderFull(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := taskpkg.NewTaskStore(dir, "test")
	if _, err := store.Append([]taskpkg.TaskInput{
		{Type: taskpkg.TaskTypeResearch, Description: "A", Prompt: "a"},
		{Type: taskpkg.TaskTypeResearch, Description: "B", Prompt: "b", DependsOn: []int{1}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Update([]taskpkg.TaskUpdate{{ID: 1, Status: taskpkg.TaskDone}}); err != nil {
		t.Fatal(err)
	}

	msg := taskReminderFull(store)
	if msg == "" {
		t.Fatal("expected non-empty full reminder")
	}
	if !strings.HasPrefix(msg, "<SYSTEM-REMINDER>") {
		t.Fatalf("full reminder should start with <SYSTEM-REMINDER>: %s", msg)
	}
	if !strings.HasSuffix(strings.TrimRight(msg, "\n"), "</SYSTEM-REMINDER>") {
		t.Fatalf("full reminder should end with </SYSTEM-REMINDER>: %s", msg)
	}
	if !strings.Contains(msg, "done") || !strings.Contains(msg, "open") {
		t.Fatalf("full reminder should list all statuses: %s", msg)
	}
	if !strings.Contains(msg, "depends_on: [1]") {
		t.Fatalf("full reminder should show dependencies: %s", msg)
	}
}

func TestTaskReminderFull_Empty(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := taskpkg.NewTaskStore(dir, "test")
	msg := taskReminderFull(store)
	if msg != "" {
		t.Fatalf("expected empty reminder for empty store, got: %s", msg)
	}
}

func TestTaskReminderForInactivity_InProgressReFiresCurrentTaskSteering(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := taskpkg.NewTaskStore(dir, "test")
	if _, err := store.Append([]taskpkg.TaskInput{
		{Type: taskpkg.TaskTypeResearch, Description: "Task A", Prompt: "Prompt for A"},
		{Type: taskpkg.TaskTypeResearch, Description: "Task B", Prompt: "Prompt for B"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Update([]taskpkg.TaskUpdate{{ID: 2, Status: taskpkg.TaskInProgress}}); err != nil {
		t.Fatal(err)
	}

	msg := taskReminderForInactivity(store, true)
	if msg == "" {
		t.Fatal("expected non-empty reminder when a task is in_progress")
	}
	// The inactivity reminder must be the same content as sysmsg.FormatCurrentTaskSteering
	// for the currently in_progress task, so nothing new gets fabricated.
	current, ok := store.CurrentInProgress()
	if !ok {
		t.Fatal("expected an in_progress task in the fixture")
	}
	want := sysmsg.FormatCurrentTaskSteering(current, true)
	if msg != want {
		t.Fatalf("inactivity reminder should equal sysmsg.FormatCurrentTaskSteering(current, true)\nwant:\n%s\ngot:\n%s", want, msg)
	}
}

func TestTaskReminderForInactivity_NoInProgressReturnsEmpty(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := taskpkg.NewTaskStore(dir, "test")
	if _, err := store.Append([]taskpkg.TaskInput{
		{Type: taskpkg.TaskTypeResearch, Description: "Task A", Prompt: "a"},
	}); err != nil {
		t.Fatal(err)
	}
	// No task set to in_progress — reminder skipped.
	msg := taskReminderForInactivity(store, true)
	if msg != "" {
		t.Fatalf("expected empty reminder when no task is in_progress, got: %s", msg)
	}
}

func TestTaskReminderForInactivity_Empty(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := taskpkg.NewTaskStore(dir, "test")
	msg := taskReminderForInactivity(store, true)
	if msg != "" {
		t.Fatalf("expected empty reminder for empty store, got: %s", msg)
	}
}

func TestTaskReminderAllDone(t *testing.T) {
	t.Parallel()
	msg := taskReminderAllDone("communicate")
	if !strings.HasPrefix(msg, "<SYSTEM-REMINDER>") {
		t.Fatalf("should start with <SYSTEM-REMINDER>: %s", msg)
	}
	if !strings.HasSuffix(strings.TrimRight(msg, "\n"), "</SYSTEM-REMINDER>") {
		t.Fatalf("should end with </SYSTEM-REMINDER>: %s", msg)
	}
	done := taskReminderTerminalWhileDelegatesRun("communicate", nil, true)
	cancelled := taskReminderTerminalWhileDelegatesRun("communicate", nil, false)
	if !strings.HasPrefix(done, msg) || strings.HasPrefix(cancelled, msg) {
		t.Fatalf("all-done reminder must be specific to a completed list: done=%q cancelled=%q", done, cancelled)
	}
	if !strings.Contains(msg, "communicate") {
		t.Fatalf("should mention communicate tool: %s", msg)
	}
}

func newReminderSession(t *testing.T) *Session {
	t.Helper()
	return newSession(t, withProfile(NewOpenAIProfile("test")), withDir(t.TempDir()), withConfig(SessionConfig{}))
}

func executeTaskList(t *testing.T, sess *Session, id, args string) tool.ExecResult {
	t.Helper()
	res := sess.reg.ExecuteCall(t.Context(), sess.env, llm.ToolCallData{
		ID: id, Name: "task_list", Arguments: json.RawMessage(args),
	})
	if res.IsError {
		t.Fatalf("task_list(%s): %s", args, res.Output)
	}
	return res
}

func decodeTaskToolStarted(t *testing.T, res tool.ExecResult, id int) *bool {
	t.Helper()
	var state []TaskToolState
	if err := json.Unmarshal(res.ToolState, &state); err != nil {
		t.Fatalf("decode task tool state: %v; raw=%s", err, res.ToolState)
	}
	for _, entry := range state {
		if entry.ID == id {
			return entry.Started
		}
	}
	t.Fatalf("task state has no task %d: %+v", id, state)
	return nil
}

func assertTaskBSteering(t *testing.T, sess *Session, res tool.ExecResult) {
	t.Helper()
	started := decodeTaskToolStarted(t, res, 2)
	if started == nil || !*started {
		t.Fatalf("missing start marker for task 2: %s", res.ToolState)
	}
	if strings.Contains(res.Output, "Task B") {
		t.Fatalf("tool response leaked task description: %s", res.Output)
	}
	sess.mu.Lock()
	queue := sess.inbox.SteeringSnapshot()
	sess.mu.Unlock()
	if len(queue) != 1 {
		t.Fatalf("want one steering message for task 2, got %v", queue)
	}
	for _, field := range []string{"<SYSTEM-REMINDER>", `<CURRENT-TASK id="2">`, "Task B"} {
		if !strings.Contains(queue[0].Text, field) {
			t.Fatalf("steering missing %q: %s", field, queue[0].Text)
		}
	}
}

func TestTaskListTool_UpdateAutoAdvanceFiresSteeringNotOutput(t *testing.T) {
	t.Parallel()
	sess := newReminderSession(t)
	executeTaskList(t, sess, "c1", `{"add":[
		{"type":"research","description":"Task A","prompt":"Do A"},
		{"type":"research","description":"Task B","prompt":"Do B","depends_on":[1]}
	]}`)
	sess.mu.Lock()
	sess.inbox.ReplaceSteering(nil)
	sess.mu.Unlock()

	res := executeTaskList(t, sess, "c2", `{"update":[{"id":1,"status":"done"}]}`)
	assertTaskBSteering(t, sess, res)
	// Only the update ID and progress counts belong in the acknowledgment.
	numbers := regexp.MustCompile(`\d+`).FindAllString(res.Output, -1)
	if strings.Contains(res.Output, "\n") || !slices.Equal(numbers, []string{"1", "1", "0", "1", "2"}) {
		t.Fatalf("unexpected auto-advance output: %s", res.Output)
	}
}

func TestTaskListTool_ManualInProgressFiresSteering(t *testing.T) {
	t.Parallel()
	sess := newReminderSession(t)
	executeTaskList(t, sess, "c1", `{"add":[
		{"type":"research","description":"Task A","prompt":"Do A"},
		{"type":"research","description":"Task B","prompt":"Do B"}
	]}`)
	sess.mu.Lock()
	sess.inbox.ReplaceSteering(nil)
	sess.mu.Unlock()

	res := executeTaskList(t, sess, "c2", `{"update":[{"id":2,"status":"in_progress"}]}`)
	assertTaskBSteering(t, sess, res)
	res = executeTaskList(t, sess, "c3", `{"update":[{"id":2,"status":"in_progress","notes":"still working"}]}`)
	if started := decodeTaskToolStarted(t, res, 2); started == nil || *started {
		t.Fatalf("reasserting the current task should set started=false: %s", res.ToolState)
	}
}

// A session that never used task_list gets no reminder to start one, however
// long it runs; the system prompt already offers the task list.
func TestMaybeInjectTaskReminder_NoNudgeForASessionWithoutTasks(t *testing.T) {
	t.Parallel()
	sess := newReminderSession(t)

	for _, rounds := range []int{9, 10, 15, 100} {
		sess.totalRounds = rounds
		if msg, kind := sess.maybeInjectTaskReminder(); msg != "" || kind != "" {
			t.Fatalf("at %d rounds without tasks: reminder kind=%q msg=%q, want none", rounds, kind, msg)
		}
	}
}

func TestMaybeInjectTaskReminder_InactivityAfter25Rounds(t *testing.T) {
	t.Parallel()
	sess := newReminderSession(t)
	executeTaskList(t, sess, "add", `{"add":[{"type":"research","description":"A","prompt":"a"}]}`)
	executeTaskList(t, sess, "start", `{"update":[{"id":1,"status":"in_progress"}]}`)

	// At 24 rounds — no reminder.
	sess.totalRounds = 24
	if msg, _ := sess.maybeInjectTaskReminder(); msg != "" {
		t.Fatalf("expected no reminder at 24 rounds, got: %s", msg)
	}

	// At 25 rounds — reminder fires.
	sess.totalRounds = 25
	msg, kind := sess.maybeInjectTaskReminder()
	if msg == "" {
		t.Fatal("expected inactivity reminder at 25 rounds")
	}
	if kind != events.SteeringKindTaskInactive {
		t.Errorf("kind = %q, want %q", kind, events.SteeringKindTaskInactive)
	}
}

func TestMaybeInjectTaskReminder_NoNudgeIfEverUsed(t *testing.T) {
	t.Parallel()
	sess := newReminderSession(t)
	executeTaskList(t, sess, "view", `{}`)
	sess.totalRounds = 15

	// No tasks exist, tool was used before — no nudge, no inactivity reminder.
	if msg, _ := sess.maybeInjectTaskReminder(); msg != "" {
		t.Fatalf("expected no reminder when tool was used but no tasks: %s", msg)
	}
}

func TestS5Cov_TaskReminderFull(t *testing.T) {
	t.Parallel()
	store := taskpkg.NewTaskStore(t.TempDir(), "s")
	// Empty store yields no reminder.
	if got := taskReminderFull(store); got != "" {
		t.Errorf("empty store should yield no reminder, got %q", got)
	}
	added, err := store.Append([]taskpkg.TaskInput{
		{Description: "first", Prompt: "do first", ReasoningEffort: "high"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Append([]taskpkg.TaskInput{
		{Description: "second", Prompt: "do second", DependsOn: []int{added[0].ID}},
	}); err != nil {
		t.Fatal(err)
	}
	// Add a progress note to the first task.
	if _, err := store.Update([]taskpkg.TaskUpdate{{ID: added[0].ID, Status: taskpkg.TaskOpen, Notes: "started it"}}); err != nil {
		t.Fatal(err)
	}

	out := taskReminderFull(store)
	for _, want := range []string{"Task list:", "first", "[high]", "depends_on", "note: started it"} {
		if !strings.Contains(out, want) {
			t.Errorf("reminder missing %q:\n%s", want, out)
		}
	}
}

func TestS5Cov_FormatCurrentTaskSteering(t *testing.T) {
	t.Parallel()
	out := sysmsg.FormatCurrentTaskSteering(taskpkg.Task{ID: 7, Description: "title", Prompt: "  instructions  "}, true)
	for _, want := range []string{`id="7"`, "<TITLE>title</TITLE>", "<INSTRUCTIONS>", "instructions"} {
		if !strings.Contains(out, want) {
			t.Errorf("steering missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "task_list") {
		t.Errorf("steering should not instruct a task_list update:\n%s", out)
	}
}

func TestSummarizeTaskPromptKeepsRunesWhole(t *testing.T) {
	t.Parallel()
	got := summarizeTaskPrompt("a" + strings.Repeat("世", 100))
	if !utf8.ValidString(got) {
		t.Fatalf("summarizeTaskPrompt split a rune: %q", got)
	}
}
