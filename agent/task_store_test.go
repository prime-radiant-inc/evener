package agent

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/provider"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/llm"
)

func TestTaskListSchema_ReasoningEffortEnumPerProvider(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		profile *provider.Profile
	}{
		{"openai", NewOpenAIProfile("gpt-5.2")},
		{"anthropic", newAnthropicProfile("claude-opus-4-6")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := tc.profile.ReasoningEffortLevels()
			if len(want) == 0 {
				t.Fatalf("%s/%s advertises no effort ladder", tc.profile.ID(), tc.profile.Model())
			}
			// The schema enum additionally carries the "inherit" sentinel so
			// strict-mode providers (which force-require the property) let the
			// model decline to override the session's effort.
			wantEnum := append(append([]string(nil), want...), "inherit")
			// The enum should surface in the task_list update schema.
			var td *llm.ToolDefinition
			for i := range tc.profile.ToolDefinitions() {
				d := tc.profile.ToolDefinitions()[i]
				if d.Name == "task_list" {
					td = &d
					break
				}
			}
			if td == nil {
				t.Fatal("task_list tool definition not found in profile")
			}
			props := td.Parameters["properties"].(map[string]any)

			tasks := props["add"].(map[string]any)
			taskItems := tasks["items"].(map[string]any)
			taskProps := taskItems["properties"].(map[string]any)
			appendEffort := taskProps["reasoning_effort"].(map[string]any)
			appendEnum, ok := appendEffort["enum"].([]string)
			if !ok {
				t.Fatalf("append enum missing from reasoning_effort schema: %v", appendEffort)
			}
			if !reflect.DeepEqual(appendEnum, wantEnum) {
				t.Fatalf("append schema enum: got %v, want %v", appendEnum, wantEnum)
			}
			gotTypes, ok := taskProps["type"].(map[string]any)["enum"].([]string)
			if !ok {
				t.Fatalf("task type enum missing from append schema: %v", taskProps["type"])
			}
			if !reflect.DeepEqual(gotTypes, []string{"research", "implement", "verify", "fix"}) {
				t.Fatalf("append task type enum: got %v", gotTypes)
			}

			updates := props["update"].(map[string]any)
			items := updates["items"].(map[string]any)
			updProps := items["properties"].(map[string]any)
			effort := updProps["reasoning_effort"].(map[string]any)
			gotEnum, ok := effort["enum"].([]string)
			if !ok {
				t.Fatalf("enum missing from reasoning_effort schema: %v", effort)
			}
			if !reflect.DeepEqual(gotEnum, wantEnum) {
				t.Fatalf("schema enum: got %v, want %v", gotEnum, wantEnum)
			}
		})
	}
}

func TestTaskListTool_UpdateWithNotes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	ctx := context.Background()
	env := sess.env

	// Append a task.
	sess.reg.ExecuteCall(ctx, env, llm.ToolCallData{
		ID:   "c1",
		Name: "task_list",
		Arguments: json.RawMessage(`{
			"add": [{"type": "research", "description": "Build project", "prompt": "Run make"}]
		}`),
	})

	// Update with notes.
	updateRes := sess.reg.ExecuteCall(ctx, env, llm.ToolCallData{
		ID:        "c2",
		Name:      "task_list",
		Arguments: json.RawMessage(`{"update":[{"id": 1, "status": "in_progress", "notes": "make failed with missing libfoo"}]}`),
	})
	if updateRes.IsError {
		t.Fatalf("update with notes error: %s", updateRes.Output)
	}

	// View should show notes.
	viewRes := sess.reg.ExecuteCall(ctx, env, llm.ToolCallData{
		ID:        "c3",
		Name:      "task_list",
		Arguments: json.RawMessage(`{}`),
	})
	if !strings.Contains(viewRes.Output, "make failed with missing libfoo") {
		t.Fatalf("view should contain notes: %s", viewRes.Output)
	}
}

func TestTaskListTool_UpdateReasoningEffort(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	ctx := context.Background()
	env := sess.env

	sess.reg.ExecuteCall(ctx, env, llm.ToolCallData{
		ID:   "c1",
		Name: "task_list",
		Arguments: json.RawMessage(`{
			"add": [{"type": "implement", "description": "Do the work", "prompt": "Build it"}]
		}`),
	})

	// Escalate via tool call.
	updateRes := sess.reg.ExecuteCall(ctx, env, llm.ToolCallData{
		ID:        "c2",
		Name:      "task_list",
		Arguments: json.RawMessage(`{"update":[{"id": 1, "status": "in_progress", "reasoning_effort": "high"}]}`),
	})
	if updateRes.IsError {
		t.Fatalf("update with reasoning_effort error: %s", updateRes.Output)
	}

	viewRes := sess.reg.ExecuteCall(ctx, env, llm.ToolCallData{
		ID:        "c3",
		Name:      "task_list",
		Arguments: json.RawMessage(`{}`),
	})
	if !strings.Contains(viewRes.Output, "high") {
		t.Fatalf("view should report reasoning_effort high: %s", viewRes.Output)
	}

	// OpenAI profile accepts xhigh via the tool schema enum.
	xhigh := sess.reg.ExecuteCall(ctx, env, llm.ToolCallData{
		ID:        "c4",
		Name:      "task_list",
		Arguments: json.RawMessage(`{"update":[{"id": 1, "status": "in_progress", "reasoning_effort": "xhigh"}]}`),
	})
	if xhigh.IsError {
		t.Fatalf("xhigh should be accepted by OpenAI profile: %s", xhigh.Output)
	}
}

func TestTaskListTool_AppendPreservesReasoningEffortAndType(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	appendRes := sess.reg.ExecuteCall(context.Background(), sess.env, llm.ToolCallData{
		ID:   "c1",
		Name: "task_list",
		Arguments: json.RawMessage(`{
			"add": [{"type": "fix", "description": "Repair flaky test", "prompt": "Stabilize the test after the regression", "reasoning_effort": "xhigh"}]
		}`),
	})
	if appendRes.IsError {
		t.Fatalf("append error: %s", appendRes.Output)
	}

	tasks := sess.Tasks()
	if len(tasks) != 1 {
		t.Fatalf("expected 1 task, got %d", len(tasks))
	}
	if tasks[0].Type != taskpkg.TaskTypeFix {
		t.Fatalf("task type: got %q want %q", tasks[0].Type, taskpkg.TaskTypeFix)
	}
	if tasks[0].ReasoningEffort != "xhigh" {
		t.Fatalf("reasoning_effort: got %q want %q", tasks[0].ReasoningEffort, "xhigh")
	}
}

func TestTaskListTool_AppendViewUpdate(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	ctx := context.Background()
	env := sess.env

	// Append tasks.
	appendRes := sess.reg.ExecuteCall(ctx, env, llm.ToolCallData{
		ID:   "c1",
		Name: "task_list",
		Arguments: json.RawMessage(`{
			"add": [
				{"type": "research", "description": "Read auth code", "prompt": "Read the auth module"},
				{"type": "research", "description": "Write tests", "prompt": "Write tests for auth"}
			]
		}`),
	})
	if appendRes.IsError {
		t.Fatalf("append error: %s", appendRes.Output)
	}
	// Append acknowledges the change minimally — it no longer echoes task
	// descriptions back. Current-task details are delivered via steering.
	if !strings.Contains(appendRes.Output, "Added 2 task(s)") {
		t.Fatalf("append output missing acknowledgment: %s", appendRes.Output)
	}
	if !strings.Contains(appendRes.Output, "Progress: 0 done, 0 cancelled, 2 remaining (2 total)") {
		t.Fatalf("append output missing progress: %s", appendRes.Output)
	}

	// View tasks.
	viewRes := sess.reg.ExecuteCall(ctx, env, llm.ToolCallData{
		ID:        "c2",
		Name:      "task_list",
		Arguments: json.RawMessage(`{}`),
	})
	if viewRes.IsError {
		t.Fatalf("view error: %s", viewRes.Output)
	}
	if !strings.Contains(viewRes.Output, "open") {
		t.Fatalf("view output missing status: %s", viewRes.Output)
	}

	// Update task status.
	updateRes := sess.reg.ExecuteCall(ctx, env, llm.ToolCallData{
		ID:        "c3",
		Name:      "task_list",
		Arguments: json.RawMessage(`{"update":[{"id": 1, "status": "done"}]}`),
	})
	if updateRes.IsError {
		t.Fatalf("update error: %s", updateRes.Output)
	}

	// Verify via view.
	viewRes2 := sess.reg.ExecuteCall(ctx, env, llm.ToolCallData{
		ID:        "c4",
		Name:      "task_list",
		Arguments: json.RawMessage(`{}`),
	})
	if !strings.Contains(viewRes2.Output, "[done]") {
		t.Fatalf("view after update missing done status: %s", viewRes2.Output)
	}
}

func TestTaskListTool_AppendWithDependsOn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	ctx := context.Background()
	env := sess.env

	// Append a base task and a dependent task via the tool.
	appendRes := sess.reg.ExecuteCall(ctx, env, llm.ToolCallData{
		ID:   "c1",
		Name: "task_list",
		Arguments: json.RawMessage(`{
			"add": [
				{"type": "research", "description": "Task A", "prompt": "Do A"},
				{"type": "research", "description": "Task B", "prompt": "Do B", "depends_on": [1]}
			]
		}`),
	})
	if appendRes.IsError {
		t.Fatalf("append error: %s", appendRes.Output)
	}

	// View should show depends_on for task 2.
	viewRes := sess.reg.ExecuteCall(ctx, env, llm.ToolCallData{
		ID:        "c2",
		Name:      "task_list",
		Arguments: json.RawMessage(`{}`),
	})
	if viewRes.IsError {
		t.Fatalf("view error: %s", viewRes.Output)
	}
	// Verify the view renders the dependency. The "depends on:" prefix is
	// specific to tasks that carry DependsOn, so it distinguishes a real
	// dependency render from a bare task ID like "1" (which task A always
	// prints regardless of whether dependencies are shown).
	if !strings.Contains(viewRes.Output, "depends on: 1") {
		t.Fatalf("view output missing depends_on rendering: %s", viewRes.Output)
	}

	// Verify store state directly.
	store := sess.getOrCreateTaskStore()
	all := store.View()
	if len(all) != 2 {
		t.Fatalf("expected 2 tasks, got %d", len(all))
	}
	if len(all[1].DependsOn) != 1 || all[1].DependsOn[0] != 1 {
		t.Fatalf("task 2 DependsOn: got %v", all[1].DependsOn)
	}
}

func TestTaskListTool_UpdateAutoAdvanceFiresSteeringNotOutput(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	ctx := context.Background()
	env := sess.env

	// Append A and B with explicit research tasks.
	sess.reg.ExecuteCall(ctx, env, llm.ToolCallData{
		ID:   "c1",
		Name: "task_list",
		Arguments: json.RawMessage(`{
			"add": [
				{"type": "research", "description": "Task A", "prompt": "Do A"},
				{"type": "research", "description": "Task B", "prompt": "Do B", "depends_on": [1]}
			]
		}`),
	})

	// Drop any steering already queued from the append.
	sess.mu.Lock()
	sess.inbox.ReplaceSteering(nil)
	sess.mu.Unlock()

	// Mark A done — auto-advance should start B via steering, not via tool output.
	updateRes := sess.reg.ExecuteCall(ctx, env, llm.ToolCallData{
		ID:        "c2",
		Name:      "task_list",
		Arguments: json.RawMessage(`{"update":[{"id": 1, "status": "done"}]}`),
	})
	if updateRes.IsError {
		t.Fatalf("update error: %s", updateRes.Output)
	}

	// Tool response must stay minimal — no task descriptions, no "Started task".
	if strings.Contains(updateRes.Output, "Task B") {
		t.Fatalf("tool response should not leak next task description; got: %s", updateRes.Output)
	}
	if strings.Contains(updateRes.Output, "Started task") {
		t.Fatalf("tool response should not include 'Started task' line; got: %s", updateRes.Output)
	}
	if strings.Contains(updateRes.Output, "Next open task") {
		t.Fatalf("tool response should not include 'Next open task' summary; got: %s", updateRes.Output)
	}
	if !strings.Contains(updateRes.Output, "Progress") {
		t.Fatalf("tool response should include Progress: %s", updateRes.Output)
	}
	var updateState []TaskToolState
	if err := json.Unmarshal(updateRes.ToolState, &updateState); err != nil {
		t.Fatalf("decode update ToolState: %v; raw=%s", err, updateRes.ToolState)
	}
	for _, state := range updateState {
		if state.ID == 2 {
			if state.Started == nil || !*state.Started {
				t.Fatalf("auto-advanced task ToolState marker = %v, want true", state.Started)
			}
			break
		}
	}

	// Steering queue should carry the current-task SYSTEM-REMINDER for task 2.
	sess.mu.Lock()
	queue := make([]string, 0, len(sess.inbox.SteeringSnapshot()))
	for _, m := range sess.inbox.SteeringSnapshot() {
		queue = append(queue, m.Text)
	}
	sess.mu.Unlock()
	if len(queue) != 1 {
		t.Fatalf("expected 1 steering message after auto-advance, got %d: %v", len(queue), queue)
	}
	if !strings.Contains(queue[0], "<SYSTEM-REMINDER>") {
		t.Fatalf("auto-advance steering should be a SYSTEM-REMINDER: %s", queue[0])
	}
	if !strings.Contains(queue[0], `<CURRENT-TASK id="2">`) {
		t.Fatalf("auto-advance steering should target task 2: %s", queue[0])
	}
	if !strings.Contains(queue[0], "Task B") {
		t.Fatalf("auto-advance steering should include task B title: %s", queue[0])
	}
}

func TestTaskListTool_UpdateNonCurrentLeavesExistingCurrentMarkerFalse(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	ctx := context.Background()
	env := sess.env
	sess.reg.ExecuteCall(ctx, env, llm.ToolCallData{
		ID:   "add",
		Name: "task_list",
		Arguments: json.RawMessage(`{"add":[
			{"type":"implement","description":"first","prompt":"first"},
			{"type":"implement","description":"current","prompt":"current"},
			{"type":"implement","description":"non-current","prompt":"non-current"}
		]}`),
	})
	// Completing task 1 auto-advances task 2, making it the existing current
	// task before this call completes the unrelated task 3.
	sess.reg.ExecuteCall(ctx, env, llm.ToolCallData{
		ID:        "advance",
		Name:      "task_list",
		Arguments: json.RawMessage(`{"update":[{"id":1,"status":"done"}]}`),
	})
	res := sess.reg.ExecuteCall(ctx, env, llm.ToolCallData{
		ID:        "complete-non-current",
		Name:      "task_list",
		Arguments: json.RawMessage(`{"update":[{"id":3,"status":"done"}]}`),
	})
	if res.IsError {
		t.Fatalf("complete non-current: %s", res.Output)
	}
	var state []TaskToolState
	if err := json.Unmarshal(res.ToolState, &state); err != nil {
		t.Fatalf("decode ToolState: %v; raw=%s", err, res.ToolState)
	}
	for _, task := range state {
		if task.ID == 2 {
			if task.Started == nil || *task.Started {
				t.Fatalf("existing current ToolState marker = %v, want false", task.Started)
			}
			return
		}
	}
	t.Fatal("ToolState missing existing current task")
}

func TestTaskListTool_ManualInProgressFiresSteering(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	ctx := context.Background()
	env := sess.env

	sess.reg.ExecuteCall(ctx, env, llm.ToolCallData{
		ID:   "c1",
		Name: "task_list",
		Arguments: json.RawMessage(`{
			"add": [
				{"type": "research", "description": "Task A", "prompt": "Do A"},
				{"type": "research", "description": "Task B", "prompt": "Do B"}
			]
		}`),
	})

	sess.mu.Lock()
	sess.inbox.ReplaceSteering(nil)
	sess.mu.Unlock()

	// Agent manually marks task 2 in_progress.
	updateRes := sess.reg.ExecuteCall(ctx, env, llm.ToolCallData{
		ID:        "c2",
		Name:      "task_list",
		Arguments: json.RawMessage(`{"update":[{"id": 2, "status": "in_progress"}]}`),
	})
	if updateRes.IsError {
		t.Fatalf("update error: %s", updateRes.Output)
	}
	assertStartedMarker := func(toolState []byte, want bool) {
		t.Helper()
		var state []TaskToolState
		if err := json.Unmarshal(toolState, &state); err != nil {
			t.Fatalf("decode ToolState: %v; raw=%s", err, toolState)
		}
		for _, task := range state {
			if task.ID == 2 {
				if task.Started == nil || *task.Started != want {
					t.Fatalf("task 2 ToolState marker = %v, want %t", task.Started, want)
				}
				return
			}
		}
		t.Fatal("ToolState missing task 2")
	}
	assertStartedMarker(updateRes.ToolState, true)

	// Tool response stays minimal.
	if strings.Contains(updateRes.Output, "Task B") {
		t.Fatalf("tool response should not include task description; got: %s", updateRes.Output)
	}

	// Steering should include the current-task reminder for task 2.
	sess.mu.Lock()
	queue := make([]string, 0, len(sess.inbox.SteeringSnapshot()))
	for _, m := range sess.inbox.SteeringSnapshot() {
		queue = append(queue, m.Text)
	}
	sess.mu.Unlock()
	if len(queue) != 1 {
		t.Fatalf("expected 1 steering message after manual in_progress, got %d: %v", len(queue), queue)
	}
	if !strings.Contains(queue[0], "<SYSTEM-REMINDER>") {
		t.Fatalf("manual in_progress steering should be a SYSTEM-REMINDER: %s", queue[0])
	}
	if !strings.Contains(queue[0], `<CURRENT-TASK id="2">`) {
		t.Fatalf("manual in_progress steering should target task 2: %s", queue[0])
	}

	// Reasserting the current status is not another transition.
	reassertRes := sess.reg.ExecuteCall(ctx, env, llm.ToolCallData{
		ID:        "c3",
		Name:      "task_list",
		Arguments: json.RawMessage(`{"update":[{"id": 2, "status": "in_progress", "notes": "still working"}]}`),
	})
	if reassertRes.IsError {
		t.Fatalf("reassert error: %s", reassertRes.Output)
	}
	assertStartedMarker(reassertRes.ToolState, false)
}

func TestTaskListTool_UpdateRejectsMultipleInProgress(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	ctx := context.Background()
	env := sess.env

	sess.reg.ExecuteCall(ctx, env, llm.ToolCallData{
		ID:   "c1",
		Name: "task_list",
		Arguments: json.RawMessage(`{
			"add": [
				{"type": "research", "description": "Task A", "prompt": "Do A"},
				{"type": "research", "description": "Task B", "prompt": "Do B"}
			]
		}`),
	})

	updateRes := sess.reg.ExecuteCall(ctx, env, llm.ToolCallData{
		ID:        "c2",
		Name:      "task_list",
		Arguments: json.RawMessage(`{"update":[{"id": 1, "status": "in_progress"}, {"id": 2, "status": "in_progress"}]}`),
	})
	if !updateRes.IsError {
		t.Fatalf("expected tool error for two in_progress in one update; got output: %s", updateRes.Output)
	}
	if !strings.Contains(updateRes.Output, "in_progress") {
		t.Fatalf("error should reference in_progress: %s", updateRes.Output)
	}
}

func TestTaskListTool_UpdateShowsAllComplete(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	ctx := context.Background()
	env := sess.env

	// Single research task.
	sess.reg.ExecuteCall(ctx, env, llm.ToolCallData{
		ID:   "c1",
		Name: "task_list",
		Arguments: json.RawMessage(`{
			"add": [{"type": "research", "description": "Only task", "prompt": "Do it"}]
		}`),
	})

	// Mark it done.
	updateRes := sess.reg.ExecuteCall(ctx, env, llm.ToolCallData{
		ID:        "c2",
		Name:      "task_list",
		Arguments: json.RawMessage(`{"update":[{"id": 1, "status": "done"}]}`),
	})
	if updateRes.IsError {
		t.Fatalf("update error: %s", updateRes.Output)
	}
	assertTaskListDone(t, sess)
	completion := singleTaskCompletionLLMPayload(t, sess)
	if completion.CompletionState != "ready_for_final_output" {
		t.Fatalf("completion state = %q, want ready_for_final_output", completion.CompletionState)
	}
	if len(completion.BlockingDelegateIDs) != 0 {
		t.Fatalf("blocking delegate IDs = %v, want none", completion.BlockingDelegateIDs)
	}
}

func TestTaskListTool_UpdateNamesBlockingDelegateDependency(t *testing.T) {
	root, fixture, entered, release := newBlockingColdDelegateRuntime(t)

	outcomes := make(chan delegateSendOutcome, 1)
	go func() {
		outcomes <- (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "resolve the open question", 60_000)
	}()
	<-entered

	ctx := context.Background()
	root.reg.ExecuteCall(ctx, root.env, llm.ToolCallData{
		ID:   "task-append",
		Name: "task_list",
		Arguments: json.RawMessage(`{
			"add": [{"type": "research", "description": "Finish the answer", "prompt": "Finish it"}]
		}`),
	})
	updateRes := root.reg.ExecuteCall(ctx, root.env, llm.ToolCallData{
		ID:        "task-done",
		Name:      "task_list",
		Arguments: json.RawMessage(`{"update":[{"id": 1, "status": "done"}]}`),
	})
	if updateRes.IsError {
		t.Fatalf("update error: %s", updateRes.Output)
	}
	assertTaskListDone(t, root)
	if got := root.delegateController.blockingDelegateIDs(root.delegateRootSessionID, root.owningDelegateID); !reflect.DeepEqual(got, []string{fixture.delegateID}) {
		t.Fatalf("live blocking delegate IDs = %v, want [%s]", got, fixture.delegateID)
	}
	completion := singleTaskCompletionLLMPayload(t, root)
	if completion.CompletionState != "waiting_for_blocking_delegates" {
		t.Fatalf("completion state = %q, want waiting_for_blocking_delegates", completion.CompletionState)
	}
	if !reflect.DeepEqual(completion.BlockingDelegateIDs, []string{fixture.delegateID}) {
		t.Fatalf("model completion payload = %+v, want blocking delegate %s", completion, fixture.delegateID)
	}

	close(release)
	outcome := <-outcomes
	if outcome.result.Err != nil || outcome.result.Status != "completed" || outcome.commit == nil {
		t.Fatalf("blocking delegate outcome = %#v", outcome.result)
	}
	abortUnpersistedDelegateOutcome(t, outcome)
}

func TestTaskListTool_UpdateLeavesBackgroundDelegateOutOfDependencyReminder(t *testing.T) {
	root, fixture, entered, release := newBlockingColdDelegateRuntime(t)

	outcomes := make(chan delegateSendOutcome, 1)
	go func() {
		outcomes <- (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "resolve in background", 0)
	}()
	<-entered

	ctx := context.Background()
	root.reg.ExecuteCall(ctx, root.env, llm.ToolCallData{
		ID:   "task-append",
		Name: "task_list",
		Arguments: json.RawMessage(`{
			"add": [{"type": "research", "description": "Finish the answer", "prompt": "Finish it"}]
		}`),
	})
	updateRes := root.reg.ExecuteCall(ctx, root.env, llm.ToolCallData{
		ID:        "task-done",
		Name:      "task_list",
		Arguments: json.RawMessage(`{"update":[{"id": 1, "status": "done"}]}`),
	})
	if updateRes.IsError {
		t.Fatalf("update error: %s", updateRes.Output)
	}
	assertTaskListDone(t, root)
	if got := root.delegateController.blockingDelegateIDs(root.delegateRootSessionID, root.owningDelegateID); len(got) != 0 {
		t.Fatalf("live blocking delegate IDs = %v, want none", got)
	}
	completion := singleTaskCompletionLLMPayload(t, root)
	if completion.CompletionState != "ready_for_final_output" || len(completion.BlockingDelegateIDs) != 0 {
		t.Fatalf("model completion payload = %+v, want ready with no blocking delegates", completion)
	}

	close(release)
	outcome := <-outcomes
	if outcome.result.Err != nil || outcome.result.Action != "started" {
		t.Fatalf("background delegate outcome = %#v", outcome.result)
	}
}

func TestTaskListTool_UpdateIgnoresTerminalDelegates(t *testing.T) {
	for _, tc := range []struct {
		name   string
		failed bool
	}{
		{name: "completed"},
		{name: "failed", failed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newColdDelegateFixture(t, "")
			if tc.failed {
				fixture.client.Register(newFakeErrAdapter("openai", []func(llm.Request) (llm.Response, error){
					func(llm.Request) (llm.Response, error) {
						return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 403, "scripted delegate failure", nil, nil)
					},
				}))
			} else {
				fixture.adapter.setSteps([]func(llm.Request) llm.Response{
					func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "done") },
				})
			}
			root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
			if err != nil {
				t.Fatalf("restore root: %v", err)
			}
			defer root.Close()

			outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "resolve terminally", 60_000)
			if outcome.result.Err != nil {
				t.Fatalf("terminal delegate error: %v", outcome.result.Err)
			}
			wantStatus := "completed"
			if tc.failed {
				wantStatus = "failed"
			}
			if got := string(outcome.result.Status); got != wantStatus {
				t.Fatalf("terminal delegate status = %q, want %q", got, wantStatus)
			}
			abortUnpersistedDelegateOutcome(t, outcome)

			ctx := context.Background()
			root.reg.ExecuteCall(ctx, root.env, llm.ToolCallData{
				ID:   "task-append",
				Name: "task_list",
				Arguments: json.RawMessage(`{
					"add": [{"type": "research", "description": "Finish the answer", "prompt": "Finish it"}]
				}`),
			})
			updateRes := root.reg.ExecuteCall(ctx, root.env, llm.ToolCallData{
				ID:        "task-done",
				Name:      "task_list",
				Arguments: json.RawMessage(`{"update":[{"id": 1, "status": "done"}]}`),
			})
			if updateRes.IsError {
				t.Fatalf("update error: %s", updateRes.Output)
			}
			assertTaskListDone(t, root)
			if got := root.delegateController.blockingDelegateIDs(root.delegateRootSessionID, root.owningDelegateID); len(got) != 0 {
				t.Fatalf("live blocking delegate IDs = %v, want none", got)
			}
			completion := singleTaskCompletionLLMPayload(t, root)
			if completion.CompletionState != "ready_for_final_output" || len(completion.BlockingDelegateIDs) != 0 {
				t.Fatalf("model completion payload = %+v, want ready with no blocking delegates", completion)
			}
		})
	}
}

func assertTaskListDone(t *testing.T, sess *Session) {
	t.Helper()
	tasks := sess.getOrCreateTaskStore().View()
	if len(tasks) != 1 || tasks[0].Status != taskpkg.TaskDone {
		t.Fatalf("task list = %v, want one done task", tasks)
	}
}

type taskCompletionLLMPayload struct {
	CompletionState     string   `json:"completion_state"`
	BlockingDelegateIDs []string `json:"blocking_delegate_ids"`
}

func singleTaskCompletionLLMPayload(t *testing.T, sess *Session) taskCompletionLLMPayload {
	t.Helper()
	sess.mu.Lock()
	var matches []steeringMessage
	for _, message := range sess.inbox.SteeringSnapshot() {
		if message.Kind == events.SteeringKindTasksDone {
			matches = append(matches, message)
		}
	}
	sess.mu.Unlock()
	if len(matches) != 1 {
		t.Fatalf("tasks-done steering count = %d, want 1", len(matches))
	}
	return parseTaskCompletionLLMPayload(t, sess.steeringMessageToLLM(matches[0]))
}

func parseTaskCompletionLLMPayload(t *testing.T, message llm.Message) taskCompletionLLMPayload {
	t.Helper()
	const (
		start = "<evener-task-completion>"
		end   = "</evener-task-completion>"
	)
	text := message.Text()
	if strings.Count(text, start) != 1 || strings.Count(text, end) != 1 {
		t.Fatalf("model-consumed tasks-done message has no unique machine payload")
	}
	jsonStart := strings.Index(text, start) + len(start)
	jsonEnd := strings.Index(text[jsonStart:], end)
	if jsonEnd < 0 {
		t.Fatal("model-consumed tasks-done message has an unterminated machine payload")
	}
	raw := text[jsonStart : jsonStart+jsonEnd]
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &fields); err != nil {
		t.Fatalf("decode model-consumed task completion payload: %v", err)
	}
	for _, field := range []string{"completion_state", "blocking_delegate_ids"} {
		if _, ok := fields[field]; !ok {
			t.Fatalf("model-consumed task completion payload missing machine field %q", field)
		}
	}
	var payload taskCompletionLLMPayload
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatalf("decode typed model-consumed task completion payload: %v", err)
	}
	return payload
}

func TestTaskListTool_UpdateStaysMinimalWhenBlocked(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	ctx := context.Background()
	env := sess.env

	// A, B→A, C→B (chain A←B←C).
	sess.reg.ExecuteCall(ctx, env, llm.ToolCallData{
		ID:   "c1",
		Name: "task_list",
		Arguments: json.RawMessage(`{
			"add": [
				{"type": "research", "description": "Task A", "prompt": "Do A"},
				{"type": "research", "description": "Task B", "prompt": "Do B", "depends_on": [1]},
				{"type": "research", "description": "Task C", "prompt": "Do C", "depends_on": [2]}
			]
		}`),
	})

	// Mark A in_progress, then cancel C. Nothing else should be auto-advanced.
	sess.reg.ExecuteCall(ctx, env, llm.ToolCallData{
		ID:        "c2",
		Name:      "task_list",
		Arguments: json.RawMessage(`{"update":[{"id": 1, "status": "in_progress"}]}`),
	})

	updateRes := sess.reg.ExecuteCall(ctx, env, llm.ToolCallData{
		ID:        "c3",
		Name:      "task_list",
		Arguments: json.RawMessage(`{"update":[{"id": 3, "status": "cancelled"}]}`),
	})
	if updateRes.IsError {
		t.Fatalf("update error: %s", updateRes.Output)
	}
	// Tool response must not leak task list state (no descriptions, no "ready" summaries).
	for _, substr := range []string{"Task A", "Task B", "Task C", "No tasks are currently ready", "Next open task"} {
		if strings.Contains(updateRes.Output, substr) {
			t.Fatalf("tool response should not contain %q; got: %s", substr, updateRes.Output)
		}
	}
}

func TestSharedTaskStore_ChildUsesParentStore(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	// Create parent session and populate its task store.
	parentSess, err := NewSession(c, NewOpenAIProfile("test"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession (parent): %v", err)
	}
	defer parentSess.Close()

	parentStore := parentSess.getOrCreateTaskStore()
	parentStore.Append([]taskpkg.TaskInput{
		{Type: taskpkg.TaskTypeResearch, Description: "Shared task", Prompt: "Do shared work"},
	})

	// Create child session with a shared task store pointing to parent's store.
	childSess, err := NewSession(c, NewOpenAIProfile("test"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		spawn: spawnConfig{sharedTaskStore: parentStore},
	})
	if err != nil {
		t.Fatalf("NewSession (child): %v", err)
	}
	defer childSess.Close()

	childStore := childSess.getOrCreateTaskStore()

	// Child should see parent's tasks.
	childTasks := childStore.View()
	if len(childTasks) != 1 {
		t.Fatalf("child expected 1 task from parent, got %d", len(childTasks))
	}
	if childTasks[0].Description != "Shared task" {
		t.Fatalf("child task description: got %q, want %q", childTasks[0].Description, "Shared task")
	}

	// Child adds a task — parent should see it too.
	childStore.Append([]taskpkg.TaskInput{
		{Type: taskpkg.TaskTypeResearch, Description: "Child task", Prompt: "Child work"},
	})

	parentTasks := parentStore.View()
	if len(parentTasks) != 2 {
		t.Fatalf("parent expected 2 tasks after child append, got %d", len(parentTasks))
	}
}

func TestSharedTaskStore_ShareTasksWithChildrenConfig(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	// Parent with ShareTasksWithChildren enabled.
	parentSess, err := NewSession(c, NewOpenAIProfile("test"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		ShareTasksWithChildren: true,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(parentSess.Close)

	// Populate parent task store.
	parentStore := parentSess.getOrCreateTaskStore()
	parentStore.Append([]taskpkg.TaskInput{
		{Type: taskpkg.TaskTypeResearch, Description: "Shared via config", Prompt: "Work"},
	})

	// Exercise the actual propagation path of the stable create. A
	// re-implementation of the if-statement here would not catch a condition
	// inversion in the SUT.
	prepared := prepareStableChild(t, parentSess, delegateArgs{Task: "child task"})

	// The child's spawn config must carry the parent's store — not a copy, not nil.
	// This assertion fails if the sharing condition is ever inverted.
	if got := prepared.sub.sess.cfg.spawn.sharedTaskStore; got != parentStore {
		t.Fatalf("child cfg.spawn.sharedTaskStore = %v, want parent's store (%v)", got, parentStore)
	}

	// Cross-check via behaviour: the child's task-store view must contain the shared task.
	childTasks := prepared.sub.sess.getOrCreateTaskStore().View()
	if len(childTasks) != 1 || childTasks[0].Description != "Shared via config" {
		t.Fatalf("child should see parent task via ShareTasksWithChildren, got: %v", childTasks)
	}
}

func TestSharedTaskStore_IsolatedByDefault(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	// Parent with tasks.
	parentSess, err := NewSession(c, NewOpenAIProfile("test"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession (parent): %v", err)
	}
	defer parentSess.Close()

	parentStore := parentSess.getOrCreateTaskStore()
	parentStore.Append([]taskpkg.TaskInput{
		{Type: taskpkg.TaskTypeResearch, Description: "Parent task", Prompt: "Parent work"},
	})

	// Child WITHOUT SharedTaskStore — should have its own empty store.
	childSess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test")), withDir(dir), withConfig(SessionConfig{}))
	defer childSess.Close()

	childStore := childSess.getOrCreateTaskStore()
	childTasks := childStore.View()
	if len(childTasks) != 0 {
		t.Fatalf("child expected 0 tasks (isolated), got %d", len(childTasks))
	}
}

func TestTaskListTool_AppendResponseIsMinimal(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	ctx := context.Background()
	env := sess.env

	appendRes := sess.reg.ExecuteCall(ctx, env, llm.ToolCallData{
		ID:   "c1",
		Name: "task_list",
		Arguments: json.RawMessage(`{
			"add": [
				{"type": "research", "description": "Task A", "prompt": "Do A"},
				{"type": "research", "description": "Task B", "prompt": "Do B", "depends_on": [1]}
			]
		}`),
	})
	if appendRes.IsError {
		t.Fatalf("append error: %s", appendRes.Output)
	}

	// Append response is a terse acknowledgement: count added + progress.
	if !strings.Contains(appendRes.Output, "Added") {
		t.Fatalf("append response should acknowledge the added tasks: %s", appendRes.Output)
	}
	if !strings.Contains(appendRes.Output, "Progress") {
		t.Fatalf("append response should include Progress: %s", appendRes.Output)
	}
	// It MUST NOT leak the task list (descriptions, instructions, or start suggestions).
	for _, substr := range []string{"Task A", "Task B", "Next open task", "in_progress", "Instructions:"} {
		if strings.Contains(appendRes.Output, substr) {
			t.Fatalf("append response should not contain %q; got: %s", substr, appendRes.Output)
		}
	}
}
