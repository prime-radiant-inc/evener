package agent

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/tool"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/llm"
)

type taskToolStateEntry struct {
	ID      int                `json:"id"`
	Status  taskpkg.TaskStatus `json:"status"`
	Started *bool              `json:"started,omitempty"`
	Settled *bool              `json:"settled,omitempty"`
}

type taskToolHarness struct {
	store               *taskpkg.TaskStore
	dir                 string
	steers              []string
	steerErr            error
	emitted             []taskToolEvent
	reg                 *tool.Registry
	autoAdvanceAttempts int
}

type taskToolEvent struct {
	kind events.EventKind
	data events.EventData
}

func newTaskToolHarness(t *testing.T, inputs []taskpkg.TaskInput) *taskToolHarness {
	t.Helper()
	dir := t.TempDir()
	store := taskpkg.NewTaskStore(dir, "task-tool")
	if _, err := store.Append(inputs); err != nil {
		t.Fatalf("append tasks: %v", err)
	}
	h := newTaskToolHarnessForStore(t, store, nil, nil)
	h.dir = dir
	return h
}

func newTaskToolHarnessForStore(t *testing.T, store *taskpkg.TaskStore, beforeView, afterFailedReload func()) *taskToolHarness {
	t.Helper()
	h := &taskToolHarness{store: store}
	h.register(t, beforeView, afterFailedReload)
	return h
}

func (h *taskToolHarness) seedStatus(t *testing.T, id int, status taskpkg.TaskStatus) {
	t.Helper()
	if _, err := h.store.Update([]taskpkg.TaskUpdate{{ID: id, Status: status}}); err != nil {
		t.Fatalf("seed task %d %s: %v", id, status, err)
	}
}

func (h *taskToolHarness) register(t *testing.T, beforeView, afterFailedReload func()) {
	t.Helper()
	deps := &toolDeps{
		emit: func(data events.EventData) {
			h.emitted = append(h.emitted, taskToolEvent{kind: events.KindOf(data), data: data})
		},
		steer: func(text, _ string) error {
			h.steers = append(h.steers, text)
			return h.steerErr
		},
		resultToolName: func() string { return "communicate" },
		taskGuard: taskGuard{
			getOrCreateTaskStore:  func() *taskpkg.TaskStore { return h.store },
			markUsed:              func() {},
			beforeAutoAdvance:     func() { h.autoAdvanceAttempts++ },
			beforeBareTaskView:    beforeView,
			afterFailedTaskReload: afterFailedReload,
		},
	}
	h.reg = tool.NewRegistry()
	if err := registerTaskTools(h.reg, deps); err != nil {
		t.Fatal(err)
	}
}

func (h *taskToolHarness) reopened(t *testing.T) *taskpkg.TaskStore {
	t.Helper()
	reloaded := taskpkg.NewTaskStore(h.dir, "task-tool")
	if err := reloaded.Load(); err != nil {
		t.Fatalf("reload committed task state: %v", err)
	}
	return reloaded
}

func taskUpdatedEvent(t *testing.T, h *taskToolHarness) events.TaskUpdatedData {
	t.Helper()
	if len(h.emitted) != 1 {
		t.Fatalf("emitted %d task events, want one final snapshot", len(h.emitted))
	}
	event := h.emitted[0]
	if event.kind != events.EventTaskUpdated {
		t.Fatalf("event kind = %q, want %q", event.kind, events.EventTaskUpdated)
	}
	data, ok := event.data.(events.TaskUpdatedData)
	if !ok {
		t.Fatalf("event data = %T, want events.TaskUpdatedData", event.data)
	}
	return data
}

// Presence of the add and update arrays determines dispatch.
func (h *taskToolHarness) call(t *testing.T, args map[string]any) tool.ExecResult {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal task_list args: %v", err)
	}
	return h.reg.ExecuteCall(context.Background(), nil, llm.ToolCallData{
		ID: "task-call", Name: "task_list", Arguments: raw,
	})
}

// update is a convenience for update-only calls.
func (h *taskToolHarness) update(t *testing.T, updates ...map[string]any) tool.ExecResult {
	t.Helper()
	return h.call(t, map[string]any{"update": updates})
}

func decodeTaskToolState(t *testing.T, result tool.ExecResult) []taskToolStateEntry {
	t.Helper()
	if len(result.ToolState) == 0 {
		t.Fatal("task update returned no tool state")
	}
	var state []taskToolStateEntry
	if err := json.Unmarshal(result.ToolState, &state); err != nil {
		t.Fatalf("decode task tool state: %v; raw=%s", err, result.ToolState)
	}
	return state
}

func taskStateEntry(t *testing.T, state []taskToolStateEntry, id int) taskToolStateEntry {
	t.Helper()
	for _, entry := range state {
		if entry.ID == id {
			return entry
		}
	}
	t.Fatalf("task state has no task %d: %+v", id, state)
	return taskToolStateEntry{}
}

func TestTaskTool_UpdateClassifiesStartsFromPreState(t *testing.T) {
	t.Parallel()
	t.Run("notes-only reassertion is not a start", func(t *testing.T) {
		h := newTaskToolHarness(t, []taskpkg.TaskInput{{Description: "investigate", Prompt: "inspect"}})
		h.seedStatus(t, 1, taskpkg.TaskInProgress)

		result := h.update(t, map[string]any{
			"id": 1, "status": "in_progress", "notes": "found the root cause",
		})
		if result.IsError {
			t.Fatalf("notes-only update failed: %s", result.Output)
		}
		if len(h.steers) != 0 {
			t.Fatalf("notes-only reassertion steered %d times: %q", len(h.steers), h.steers)
		}
		entry := taskStateEntry(t, decodeTaskToolState(t, result), 1)
		if entry.Started == nil || *entry.Started {
			t.Fatalf("reassertion marker = %v, want explicit false", entry.Started)
		}
	})

	t.Run("status transition into in_progress is a start", func(t *testing.T) {
		h := newTaskToolHarness(t, []taskpkg.TaskInput{{Description: "implement", Prompt: "build"}})
		result := h.update(t, map[string]any{"id": 1, "status": "in_progress"})
		if result.IsError {
			t.Fatalf("start update failed: %s", result.Output)
		}
		if len(h.steers) != 1 || !strings.Contains(h.steers[0], "implement") {
			t.Fatalf("steering = %q, want one current-task message", h.steers)
		}
		entry := taskStateEntry(t, decodeTaskToolState(t, result), 1)
		if entry.Started == nil || !*entry.Started {
			t.Fatalf("transition marker = %v, want explicit true", entry.Started)
		}
	})

	t.Run("mixed completion and start classifies only the transition", func(t *testing.T) {
		h := newTaskToolHarness(t, []taskpkg.TaskInput{
			{Description: "finish", Prompt: "finish"},
			{Description: "continue", Prompt: "continue"},
		})
		h.seedStatus(t, 1, taskpkg.TaskInProgress)

		result := h.update(t,
			map[string]any{"id": 1, "status": "done"},
			map[string]any{"id": 2, "status": "in_progress"},
		)
		if result.IsError {
			t.Fatalf("mixed update failed: %s", result.Output)
		}
		if len(h.steers) != 1 || !strings.Contains(h.steers[0], "continue") {
			t.Fatalf("steering = %q, want one steering for task 2", h.steers)
		}
		state := decodeTaskToolState(t, result)
		if started := taskStateEntry(t, state, 2).Started; started == nil || !*started {
			t.Fatalf("task 2 marker = %v, want true", started)
		}
		if started := taskStateEntry(t, state, 1).Started; started != nil {
			t.Fatalf("task 1 marker = %v, want absent for final done status", started)
		}
	})
}

func TestTaskTool_UpdateClassifiesSettlesFromPreState(t *testing.T) {
	t.Parallel()
	t.Run("terminal reassertion is not a settle", func(t *testing.T) {
		h := newTaskToolHarness(t, []taskpkg.TaskInput{{Description: "wrap up", Prompt: "wrap up"}})
		h.seedStatus(t, 1, taskpkg.TaskDone)

		result := h.update(t, map[string]any{
			"id": 1, "status": "done", "notes": "still done",
		})
		if result.IsError {
			t.Fatalf("terminal reassertion failed: %s", result.Output)
		}
		entry := taskStateEntry(t, decodeTaskToolState(t, result), 1)
		if entry.Settled == nil || *entry.Settled {
			t.Fatalf("reassertion marker = %v, want explicit false", entry.Settled)
		}
	})

	t.Run("status transition into done is a settle", func(t *testing.T) {
		h := newTaskToolHarness(t, []taskpkg.TaskInput{{Description: "finish", Prompt: "finish"}})
		result := h.update(t, map[string]any{"id": 1, "status": "done"})
		if result.IsError {
			t.Fatalf("done update failed: %s", result.Output)
		}
		entry := taskStateEntry(t, decodeTaskToolState(t, result), 1)
		if entry.Settled == nil || !*entry.Settled {
			t.Fatalf("transition marker = %v, want explicit true", entry.Settled)
		}
	})

	t.Run("cancelled swap of a done task is a new settle", func(t *testing.T) {
		h := newTaskToolHarness(t, []taskpkg.TaskInput{{Description: "swap", Prompt: "swap"}})
		h.seedStatus(t, 1, taskpkg.TaskDone)

		result := h.update(t, map[string]any{"id": 1, "status": "cancelled"})
		if result.IsError {
			t.Fatalf("cancel update failed: %s", result.Output)
		}
		entry := taskStateEntry(t, decodeTaskToolState(t, result), 1)
		if entry.Settled == nil || !*entry.Settled {
			t.Fatalf("terminal-swap marker = %v, want explicit true", entry.Settled)
		}
	})

	t.Run("round-trip batch re-settles like the store's stamp", func(t *testing.T) {
		h := newTaskToolHarness(t, []taskpkg.TaskInput{{Description: "bounce", Prompt: "bounce"}})
		h.seedStatus(t, 1, taskpkg.TaskDone)

		result := h.update(t,
			map[string]any{"id": 1, "status": "open"},
			map[string]any{"id": 1, "status": "done"},
		)
		if result.IsError {
			t.Fatalf("round-trip update failed: %s", result.Output)
		}
		// The store restamps the settle (open cleared the stamp, done minted
		// a fresh one), so the marker must read as a real transition - a
		// settled:false here would make the card suppress genuine news.
		entry := taskStateEntry(t, decodeTaskToolState(t, result), 1)
		if entry.Settled == nil || !*entry.Settled {
			t.Fatalf("round-trip marker = %v, want explicit true", entry.Settled)
		}
	})

	t.Run("terminal reassertion neither settles nor steers", func(t *testing.T) {
		h := newTaskToolHarness(t, []taskpkg.TaskInput{
			{Description: "wrapped", Prompt: "wrapped"},
			{Description: "waiting", Prompt: "waiting"},
		})
		h.seedStatus(t, 1, taskpkg.TaskDone)

		result := h.update(t, map[string]any{"id": 1, "status": "done", "notes": "still done"})
		if result.IsError {
			t.Fatalf("terminal reassertion failed: %s", result.Output)
		}
		entry := taskStateEntry(t, decodeTaskToolState(t, result), 1)
		if entry.Settled == nil || *entry.Settled {
			t.Fatalf("reassertion marker = %v, want explicit false", entry.Settled)
		}
		// Nothing actually settled, so the annotation must not auto-start
		// task 2 or emit completion steering as if work had finished.
		if len(h.steers) != 0 {
			t.Fatalf("reassertion steered %d times: %q, want none", len(h.steers), h.steers)
		}
		if next := taskStateEntry(t, decodeTaskToolState(t, result), 2); next.Status != taskpkg.TaskOpen {
			t.Fatalf("task 2 status = %q, want still open (no auto-start on an annotation)", next.Status)
		}
	})

	t.Run("settle-then-reopen in one batch neither settles nor advances", func(t *testing.T) {
		h := newTaskToolHarness(t, []taskpkg.TaskInput{{Description: "bounce", Prompt: "bounce"}})
		result := h.update(t,
			map[string]any{"id": 1, "status": "done"},
			map[string]any{"id": 1, "status": "open"},
		)
		if result.IsError {
			t.Fatalf("settle-reopen update failed: %s", result.Output)
		}
		// The batch nets to no change, so nothing may auto-advance - not
		// even flipping the reopened task itself back to in_progress.
		entry := taskStateEntry(t, decodeTaskToolState(t, result), 1)
		if entry.Status != taskpkg.TaskOpen {
			t.Fatalf("task 1 status = %q, want still open (auto-advance must not flip it back)", entry.Status)
		}
		if len(h.steers) != 0 {
			t.Fatalf("net no-op steered %d times: %q, want none", len(h.steers), h.steers)
		}
	})
}

func TestTaskTool_UpdateClassifiesDuplicateIDsFromFinalBatchState(t *testing.T) {
	t.Parallel()
	h := newTaskToolHarness(t, []taskpkg.TaskInput{
		{Description: "finish", Prompt: "finish"},
		{Description: "continue", Prompt: "continue"},
	})

	result := h.update(t,
		map[string]any{"id": 1, "status": "in_progress"},
		map[string]any{"id": 1, "status": "done"},
	)
	if result.IsError {
		t.Fatalf("duplicate-ID update failed: %s", result.Output)
	}
	if len(h.steers) != 1 || !strings.Contains(h.steers[0], "continue") {
		t.Fatalf("steering = %q, want auto-start for task 2 only", h.steers)
	}
	state := decodeTaskToolState(t, result)
	if got := taskStateEntry(t, state, 1); got.Status != taskpkg.TaskDone || got.Started != nil {
		t.Fatalf("task 1 state = %+v, want done without a start marker", got)
	}
	if got := taskStateEntry(t, state, 2); got.Status != taskpkg.TaskInProgress {
		t.Fatalf("task 2 state = %+v, want auto-started in_progress", got)
	}
}

// TestTaskTool_AutoAdvanceCanPickSameCallAdd: completing a task in a call
// that also adds an eligible replacement auto-starts the new task in the
// same publication — "when you mark a task done, the next eligible task
// auto-starts" applies to same-call adds too.
func TestTaskTool_AutoAdvanceCanPickSameCallAdd(t *testing.T) {
	t.Parallel()
	h := newTaskToolHarness(t, []taskpkg.TaskInput{{Description: "first", Prompt: "p1"}})
	h.seedStatus(t, 1, taskpkg.TaskInProgress)
	res := h.call(t, map[string]any{
		"update": []any{map[string]any{"id": 1, "status": "done"}},
		"add":    []any{map[string]any{"type": "implement", "description": "second", "prompt": "p2"}},
	})
	if res.IsError {
		t.Fatalf("combined completion+add: %s", res.FullOutput)
	}
	view := h.store.View()
	if len(view) != 2 || view[1].Status != taskpkg.TaskInProgress {
		t.Fatalf("auto-advance should start the same-call add: %+v", view)
	}
	if len(h.steers) == 0 {
		t.Fatal("auto-advance steering should fire for the new task")
	}
}

func TestTaskTool_AutoAdvanceFiresOnceWithSteering(t *testing.T) {
	t.Parallel()
	h := newTaskToolHarness(t, []taskpkg.TaskInput{{Description: "a", Prompt: "p"}, {Description: "b", Prompt: "p"}})
	h.seedStatus(t, 1, taskpkg.TaskInProgress)
	steersBefore := len(h.steers)
	res := h.call(t, map[string]any{
		"update": []any{map[string]any{"id": 1, "status": "done"}},
	})
	if res.IsError {
		t.Fatalf("completion failed: %s", res.FullOutput)
	}
	// Auto-advance starts task 2: exactly one current-task steer.
	if got := len(h.steers) - steersBefore; got != 1 {
		t.Fatalf("auto-advance steering fired %d times, want 1", got)
	}
	if h.store.View()[1].Status != taskpkg.TaskInProgress {
		t.Fatal("auto-advance did not start task 2")
	}
	if h.autoAdvanceAttempts != 1 {
		t.Fatalf("auto-advance update attempts = %d, want 1", h.autoAdvanceAttempts)
	}
}

func TestTaskTool_CompletingAnotherTaskKeepsActiveCurrentTaskAndRecovers(t *testing.T) {
	t.Parallel()
	wantBlockedState := map[int]taskpkg.TaskStatus{
		1: taskpkg.TaskDone, 2: taskpkg.TaskOpen, 3: taskpkg.TaskInProgress,
	}
	h := newTaskToolHarness(t, []taskpkg.TaskInput{
		{Description: "finish", Prompt: "finish"},
		{Description: "next", Prompt: "next"},
		{Description: "current", Prompt: "current"},
	})
	h.seedStatus(t, 3, taskpkg.TaskInProgress)

	result := h.update(t, map[string]any{"id": 1, "status": "done"})
	if result.Err != nil || result.IsError {
		t.Fatalf("terminal update with an active task: err=%v isError=%v", result.Err, result.IsError)
	}
	event := taskUpdatedEvent(t, h)
	if event.Total != 3 || event.Done != 1 || event.Remaining != 2 || event.Current == nil || event.Current.ID != 3 {
		t.Fatalf("terminal update event = %+v, want total=3 done=1 remaining=2 current=3", event)
	}
	state := decodeTaskToolState(t, result)
	for id, want := range wantBlockedState {
		if got := taskStateEntry(t, state, id).Status; got != want {
			t.Fatalf("published task %d status = %q, want %q", id, got, want)
		}
	}
	blockedState := h.store.View()
	if got := taskStatusMap(blockedState); !reflect.DeepEqual(got, wantBlockedState) {
		t.Fatalf("state after terminal update = %#v", got)
	}
	if len(h.steers) != 0 || len(h.emitted) != 1 {
		t.Fatalf("terminal update effects = steers:%d events:%d", len(h.steers), len(h.emitted))
	}
	blockedReopened := h.reopened(t).View()
	if got := taskStatusMap(blockedReopened); !reflect.DeepEqual(got, wantBlockedState) {
		t.Fatalf("durable state after terminal update = %#v", got)
	}
	assertTasksPersisted(t, "durable blocked state", blockedState, blockedReopened)

	// The first explicit recovery attempt is rejected while task 3 remains the
	// current task; it must not create a phantom transition or publication.
	preRejected := h.store.View()
	rejected := h.update(t, map[string]any{"id": 2, "status": "in_progress"})
	if !rejected.IsError || len(h.emitted) != 1 || len(h.steers) != 0 {
		t.Fatalf("invalid recovery attempt = err:%v isError:%v events:%d steers:%d", rejected.Err, rejected.IsError, len(h.emitted), len(h.steers))
	}
	if got := h.store.View(); !reflect.DeepEqual(got, preRejected) {
		t.Fatalf("in-memory state changed after rejected recovery = %#v, want %#v", got, preRejected)
	}
	rejectedDurable := h.reopened(t).View()
	assertTasksPersisted(t, "durable state after rejected recovery", preRejected, rejectedDurable)

	// Defer the real current task through the same tool API, then start the
	// intended next task.
	if result = h.update(t, map[string]any{"id": 3, "status": "open"}); result.Err != nil || result.IsError {
		t.Fatalf("defer current task: err=%v isError=%v", result.Err, result.IsError)
	}
	if result = h.update(t, map[string]any{"id": 2, "status": "in_progress"}); result.Err != nil || result.IsError {
		t.Fatalf("start recovered task: err=%v isError=%v", result.Err, result.IsError)
	}
	if len(h.steers) != 1 {
		t.Fatalf("recovery steering count = %d, want one", len(h.steers))
	}
	recoveredState := h.store.View()
	gotRecovered := h.reopened(t).View()
	if got := taskStatusMap(gotRecovered); !reflect.DeepEqual(got, map[int]taskpkg.TaskStatus{
		1: taskpkg.TaskDone, 2: taskpkg.TaskInProgress, 3: taskpkg.TaskOpen,
	}) {
		t.Fatalf("durable recovered state = %#v", got)
	}
	assertTasksPersisted(t, "durable recovered state", recoveredState, gotRecovered)
}

// Completing an unrelated task must leave the current task active. The store
// would refuse a second start and the tool would report a post-commit failure.
func TestTaskTool_AutoAdvanceLeavesActiveTaskWhenCompletingAnother(t *testing.T) {
	t.Parallel()
	h := newTaskToolHarness(t, []taskpkg.TaskInput{
		{Description: "finished", Prompt: "finished"},
		{Description: "next", Prompt: "next"},
		{Description: "active", Prompt: "active"},
	})
	h.seedStatus(t, 3, taskpkg.TaskInProgress)

	result := h.update(t, map[string]any{"id": 1, "status": "done"})
	if result.Err != nil || result.IsError {
		t.Fatalf("complete while another task is active: err=%v isError=%v", result.Err, result.IsError)
	}
	if h.autoAdvanceAttempts != 0 {
		t.Fatalf("auto-advance attempted %d times, want none while task 3 is active", h.autoAdvanceAttempts)
	}
	want := map[int]taskpkg.TaskStatus{
		1: taskpkg.TaskDone, 2: taskpkg.TaskOpen, 3: taskpkg.TaskInProgress,
	}
	if got := taskStatusMap(h.store.View()); !reflect.DeepEqual(got, want) {
		t.Fatalf("state after completion = %#v, want %#v", got, want)
	}
	if len(h.steers) != 0 {
		t.Fatalf("auto-advance steered %d times: %q", len(h.steers), h.steers)
	}
	event := taskUpdatedEvent(t, h)
	if event.Current == nil || event.Current.ID != 3 {
		t.Fatalf("event current = %+v, want task 3", event.Current)
	}
	durable := h.reopened(t).View()
	if got := taskStatusMap(durable); !reflect.DeepEqual(got, want) {
		t.Fatalf("durable state = %#v, want %#v", got, want)
	}
	assertTasksPersisted(t, "state after completion", h.store.View(), durable)
}
