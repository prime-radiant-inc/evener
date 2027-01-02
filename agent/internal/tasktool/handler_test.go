package tasktool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolexec"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/fuzz/fault"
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

type testTaskHost struct {
	h *taskToolHarness
}

func (th testTaskHost) Store() *taskpkg.TaskStore { return th.h.store }
func (th testTaskHost) MarkUsed()                 {}
func (th testTaskHost) Emit(data events.EventData) {
	th.h.emitted = append(th.h.emitted, taskToolEvent{kind: events.KindOf(data), data: data})
}
func (th testTaskHost) Steer(text, _ string) error {
	th.h.steers = append(th.h.steers, text)
	return th.h.steerErr
}
func (th testTaskHost) BlockingDelegateIDs() []string { return nil }
func (th testTaskHost) SendCompletionSteering(_ []string, _ bool) error {
	th.h.steers = append(th.h.steers, "tasks-done")
	return th.h.steerErr
}

func (h *taskToolHarness) register(t *testing.T, beforeView, afterFailedReload func()) {
	t.Helper()
	h.reg = tool.NewRegistry()
	hooks := handlerHooks{
		beforeAutoAdvance:     func() { h.autoAdvanceAttempts++ },
		beforeBareTaskView:    beforeView,
		afterFailedTaskReload: afterFailedReload,
	}
	if err := registerWithHooks(h.reg, nil, nil, testTaskHost{h: h}, hooks); err != nil {
		t.Fatal(err)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal JSON: %v", err)
	}
	return string(raw)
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

func newDependentTaskHarness(t *testing.T) *taskToolHarness {
	t.Helper()
	return newTaskToolHarness(t, []taskpkg.TaskInput{
		{Description: "first", Prompt: "p1"},
		{Description: "second", Prompt: "p2", DependsOn: []int{1}},
	})
}

func taskByID(t *testing.T, store *taskpkg.TaskStore, id int) taskpkg.Task {
	t.Helper()
	for _, task := range store.View() {
		if task.ID == id {
			return task
		}
	}
	t.Fatalf("task %d not found", id)
	return taskpkg.Task{}
}

func TestTaskTool_UpdateNullDependsOnPassesPreparation(t *testing.T) {
	t.Parallel()
	h := newDependentTaskHarness(t)
	registered := h.reg.Get("task_list")
	if registered == nil {
		t.Fatal("task_list not registered")
	}
	raw := json.RawMessage(`{"update":[{"id":2,"status":"cancelled","depends_on":null}]}`)
	prepared := toolexec.PrepareToolCall(llm.ToolCallData{ID: "c", Name: "task_list", Arguments: raw}, registered, []string{"task_list"}, "task_list", "communicate", "")
	if prepared.PrevalErr != "" {
		t.Fatalf("null depends_on rejected in preparation: %s", prepared.PrevalErr)
	}
}

// updatePlaceholderCases lists, per optional update field, values whose
// effect is identical to omitting the field.
var updatePlaceholderCases = []struct {
	field string
	value any
}{
	{"status", ""},
	{"status", nil},
	{"notes", ""},
	{"notes", "null"},
	{"notes", " NULL "},
	{"notes", nil},
	{"depends_on", []any{}},
	{"depends_on", nil},
	{"reasoning_effort", ""},
	{"reasoning_effort", "  "},
	{"reasoning_effort", "inherit"},
	{"reasoning_effort", " Inherit "},
	{"reasoning_effort", nil},
}

// fingerprintsAsOmitted reports whether an update setting field to value
// shares a failure fingerprint with the same update leaving field out. The
// base entry fails in the store (unknown task) and does not use field, so
// value is the only difference.
func fingerprintsAsOmitted(t *testing.T, reg *tool.Registry, field string, value any) bool {
	t.Helper()
	omitted := map[string]any{"id": 99, "notes": "real note"}
	if field == "notes" {
		omitted = map[string]any{"id": 99, "status": "done"}
	}
	with := maps.Clone(omitted)
	with[field] = value
	call := func(entry map[string]any) string { return mustJSON(t, map[string]any{"update": []any{entry}}) }
	return thirdCallParked(t, reg, "task_list", call(with), call(omitted))
}

func TestTaskTool_EveryUpdatePlaceholderFingerprintsAsOmitted(t *testing.T) {
	t.Parallel()
	for _, tc := range updatePlaceholderCases {
		t.Run(fmt.Sprintf("%s=%#v", tc.field, tc.value), func(t *testing.T) {
			t.Parallel()
			if !fingerprintsAsOmitted(t, newDependentTaskHarness(t).reg, tc.field, tc.value) {
				t.Errorf("%s: %#v should fingerprint as the omitted field", tc.field, tc.value)
			}
		})
	}
}

func TestTaskTool_EveryPlaceholderOnlyEntryLetsSiblingApply(t *testing.T) {
	t.Parallel()
	for _, tc := range updatePlaceholderCases {
		t.Run(fmt.Sprintf("%s=%#v", tc.field, tc.value), func(t *testing.T) {
			t.Parallel()
			h := newDependentTaskHarness(t)
			res := h.update(t,
				map[string]any{"id": 2, tc.field: tc.value},
				map[string]any{"id": 1, "status": "in_progress"},
			)
			if res.IsError {
				t.Fatalf("the sibling update should apply: %s", res.FullOutput)
			}
			if got := taskByID(t, h.store, 1).Status; got != taskpkg.TaskInProgress {
				t.Fatalf("task 1 status = %q, want in_progress", got)
			}
		})
	}
}

// A live session prepares a call (schema gate, argument repair) before
// dispatch. Placeholders the schema rejects, or that enum repair strips to a
// bare id, must still be skipped there, so the real sibling applies.
func TestTaskTool_PreparedPlaceholderOnlyEntriesLetSiblingApply(t *testing.T) {
	t.Parallel()
	for name, placeholders := range map[string][]any{
		"notes null":        {map[string]any{"id": 2, "notes": nil}},
		"status empty":      {map[string]any{"id": 2, "status": ""}},
		"status null":       {map[string]any{"id": 2, "status": nil}},
		"effort null":       {map[string]any{"id": 2, "reasoning_effort": nil}},
		"notes and status":  {map[string]any{"id": 2, "notes": nil, "status": ""}},
		"two placeholders":  {map[string]any{"id": 2, "notes": nil}, map[string]any{"id": 2, "status": ""}},
		"depends_on null":   {map[string]any{"id": 2, "depends_on": nil}},
		"effort whitespace": {map[string]any{"id": 2, "reasoning_effort": "  "}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newDependentTaskHarness(t)
			updates := append(slices.Clone(placeholders), map[string]any{"id": 1, "status": "in_progress"})
			registered := h.reg.Get("task_list")
			prepared := toolexec.PrepareToolCall(llm.ToolCallData{ID: "c", Name: "task_list", Arguments: json.RawMessage(mustJSON(t, map[string]any{"update": updates}))},
				registered, []string{"task_list"}, "task_list", "communicate", "")
			if prepared.PrevalErr != "" {
				t.Fatalf("preparation rejected the call: %s", prepared.PrevalErr)
			}
			res := h.reg.ExecutePreparedCall(context.Background(), nil, prepared.Call)
			if res.IsError {
				t.Fatalf("the sibling update should apply: %s", res.FullOutput)
			}
			if got := taskByID(t, h.store, 1).Status; got != taskpkg.TaskInProgress {
				t.Fatalf("task 1 status = %q, want in_progress", got)
			}
		})
	}
}

// Values that change something keep their own fingerprint and apply:
// reasoning_effort "none" and "null" both turn thinking off.
func TestTaskTool_MeaningfulEffortIsNotAPlaceholder(t *testing.T) {
	t.Parallel()
	for _, effort := range []string{"none", "null", "high"} {
		t.Run(effort, func(t *testing.T) {
			t.Parallel()
			h := newDependentTaskHarness(t)
			if fingerprintsAsOmitted(t, h.reg, "reasoning_effort", effort) {
				t.Errorf("reasoning_effort %q must keep its own fingerprint", effort)
			}
			if res := h.update(t, map[string]any{"id": 1, "reasoning_effort": effort}); res.IsError {
				t.Fatalf("update: %s", res.FullOutput)
			}
			want := effort
			if effort == "null" {
				want = "none"
			}
			if got := taskByID(t, h.store, 1).ReasoningEffort; got != want {
				t.Fatalf("reasoning_effort = %q, want %q", got, want)
			}
		})
	}
}

// thirdCallParked runs a, b, then a again through reg against missing task 99.
// The breaker parks the third call only when
// a and b share a failure fingerprint, so the result says whether they do.
func thirdCallParked(t *testing.T, reg *tool.Registry, name, a, b string) bool {
	t.Helper()
	exec := func(args string) tool.ExecResult {
		return reg.ExecuteCall(context.Background(), nil, llm.ToolCallData{ID: "c", Name: name, Arguments: json.RawMessage(args)})
	}
	for i, args := range []string{a, b} {
		res := exec(args)
		if !res.IsError || res.Rejected || !strings.Contains(res.FullOutput, "99") {
			t.Fatalf("call %d (%s) should fail in the executor for task 99: %s", i+1, args, res.FullOutput)
		}
	}
	return exec(a).BreakerParked
}

// An update made only of placeholders fails in the tool, so the breaker
// records it under the normalized fingerprint: repeating it with different
// placeholders still parks the third call.
func TestTaskTool_RepeatedPlaceholderOnlyUpdateIsParked(t *testing.T) {
	t.Parallel()
	h := newDependentTaskHarness(t)
	for i, entry := range []map[string]any{
		{"id": 2, "depends_on": []any{}},
		{"id": 2, "depends_on": nil},
	} {
		res := h.update(t, entry)
		if !res.IsError || res.BreakerParked || !strings.Contains(res.FullOutput, "[0]") {
			t.Fatalf("call %d should fail in the tool and explain [0]: %s", i+1, res.FullOutput)
		}
	}
	if res := h.update(t, map[string]any{"id": 2, "notes": ""}); !res.BreakerParked {
		t.Fatalf("third placeholder-only update should be parked: %s", res.FullOutput)
	}
}

// A present add of the wrong type is not treated as absent: its own type
// error surfaces.
func TestTaskTool_WrongTypedAddSurfacesBesidePlaceholderUpdate(t *testing.T) {
	t.Parallel()
	h := newDependentTaskHarness(t)
	res := h.call(t, map[string]any{
		"add":    "oops",
		"update": []any{map[string]any{"id": 2, "depends_on": []any{}}},
	})
	if !res.IsError || !strings.Contains(res.FullOutput, "/add") {
		t.Fatalf("the add type error should surface: %s", res.FullOutput)
	}
}

// Only placeholders fold. [0] clears, add entries have no placeholder
// contract, and a tool without task_list's normalizer folds nothing.
func TestTaskTool_NonPlaceholderFieldsKeepTheirFingerprint(t *testing.T) {
	t.Parallel()
	h := newDependentTaskHarness(t)
	if thirdCallParked(t, h.reg, "task_list",
		`{"update":[{"id":99,"status":"done","depends_on":[0]}]}`,
		`{"update":[{"id":99,"status":"done"}]}`) {
		t.Error("depends_on: [0] must not fingerprint as omitted")
	}
	if thirdCallParked(t, h.reg, "task_list",
		`{"add":[{"type":"fix","description":"a","prompt":"p","depends_on":[99]},{"type":"fix","description":"b","prompt":"p","depends_on":[]}]}`,
		`{"add":[{"type":"fix","description":"a","prompt":"p","depends_on":[99]},{"type":"fix","description":"b","prompt":"p"}]}`) {
		t.Error("an add entry's depends_on: [] must keep its own fingerprint")
	}
	other := *h.reg.Get("task_list")
	other.Definition.Name = "other_tool"
	other.NormalizeArgs = nil
	if err := h.reg.Register(other); err != nil {
		t.Fatalf("register: %v", err)
	}
	if thirdCallParked(t, h.reg, "other_tool",
		`{"update":[{"id":99,"depends_on":[]}]}`,
		`{"update":[{"id":99}]}`) {
		t.Error("another tool's depends_on: [] must not fold")
	}
}

func TestTaskTool_AppendEmitsTaskUpdated(t *testing.T) {
	t.Parallel()
	h := newTaskToolHarness(t, nil)
	res := h.call(t, map[string]any{
		"add": []map[string]any{{"type": "implement", "description": "a", "prompt": "p"}},
	})
	if res.IsError {
		t.Fatalf("append: %s", res.Output)
	}
	assertTaskAggregate(t, taskUpdatedEvent(t, h), 1, 0, 1, 0)
}

func TestTaskTool_UpdateToDoneEmitsTaskUpdated(t *testing.T) {
	t.Parallel()
	h := newTaskToolHarness(t, []taskpkg.TaskInput{{Type: taskpkg.TaskTypeImplement, Description: "a", Prompt: "p"}})
	if res := h.update(t, map[string]any{"id": 1, "status": "done"}); res.IsError {
		t.Fatalf("complete: %s", res.Output)
	}
	assertTaskAggregate(t, taskUpdatedEvent(t, h), 1, 1, 0, 0)
}

func TestTaskTool_UpdateToInProgressEmitsTaskUpdated(t *testing.T) {
	t.Parallel()
	h := newTaskToolHarness(t, []taskpkg.TaskInput{
		{Type: taskpkg.TaskTypeImplement, Description: "first task", Prompt: "p"},
		{Type: taskpkg.TaskTypeImplement, Description: "live current task", Prompt: "p"},
	})
	if res := h.update(t, map[string]any{"id": 2, "status": "in_progress"}); res.IsError {
		t.Fatalf("start: %s", res.Output)
	}
	data := taskUpdatedEvent(t, h)
	assertTaskAggregate(t, data, 2, 0, 2, 2)
	if data.Current.Description != "live current task" {
		t.Fatalf("current task: %+v", data.Current)
	}
}

func TestTaskTool_UpdateReopenEmitsTaskUpdated(t *testing.T) {
	t.Parallel()
	h := newTaskToolHarness(t, []taskpkg.TaskInput{{Description: "reopen", Prompt: "reopen"}})
	h.seedStatus(t, 1, taskpkg.TaskDone)
	if res := h.update(t, map[string]any{"id": 1, "status": "open"}); res.IsError {
		t.Fatalf("reopen: %s", res.Output)
	}
	assertTaskAggregate(t, taskUpdatedEvent(t, h), 1, 0, 1, 0)
}

func TestTaskTool_EventsPayloadShapeUnchanged(t *testing.T) {
	t.Parallel()
	h := newTaskToolHarness(t, nil)
	res := h.call(t, map[string]any{
		"add": []any{map[string]any{"type": "implement", "description": "x", "prompt": "p"}},
	})
	if res.IsError {
		t.Fatalf("append: %s", res.Output)
	}
	data := taskUpdatedEvent(t, h)
	assertTaskAggregate(t, data, 1, 0, 1, 0)
	if data.TaskPublicationRevision == 0 {
		t.Fatal("payload missing publication revision")
	}
}

func TestTaskTool_MixedAddFailingUpdateIsAtomic(t *testing.T) {
	t.Parallel()
	h := newTaskToolHarness(t, []taskpkg.TaskInput{
		{Type: taskpkg.TaskTypeImplement, Description: "current", Prompt: "p"},
		{Type: taskpkg.TaskTypeImplement, Description: "open", Prompt: "p"},
	})
	h.seedStatus(t, 1, taskpkg.TaskInProgress)
	before := h.store.View()
	wantPersisted, err := json.Marshal(before)
	if err != nil {
		t.Fatal(err)
	}

	// The valid add must not escape, consume an ID or publish if the update
	// would introduce a second current task, even on retry.
	args := json.RawMessage(`{"add":[{"type":"implement","description":"must not leak","prompt":"p"}],"update":[{"id":2,"status":"in_progress"}]}`)
	for _, callID := range []string{"failed", "retry-failed"} {
		res := h.reg.ExecuteCall(t.Context(), nil, llm.ToolCallData{ID: callID, Name: "task_list", Arguments: args})
		var conflict *taskpkg.TaskInProgressBlockerError
		if !res.IsError || !errors.As(res.Err, &conflict) || conflict.TaskID != 1 || conflict.TaskDescription != "current" {
			t.Fatalf("mixed call %s = %+v, want in_progress conflict", callID, res)
		}
		if got := h.store.View(); !reflect.DeepEqual(got, before) {
			t.Fatalf("in-memory tasks after %s = %#v, want %#v", callID, got, before)
		}
		persisted, err := json.Marshal(h.reopened(t).View())
		if err != nil {
			t.Fatalf("marshal persisted tasks after %s: %v", callID, err)
		}
		if !bytes.Equal(persisted, wantPersisted) {
			t.Fatalf("persisted tasks after %s = %s, want %s", callID, persisted, wantPersisted)
		}
	}
	if len(h.emitted) != 0 {
		t.Fatalf("failed mixed calls emitted task updates: %#v", h.emitted)
	}

	corrected := json.RawMessage(`{"add":[{"type":"implement","description":"must not leak","prompt":"p"}],"update":[{"id":1,"status":"done"}]}`)
	res := h.reg.ExecuteCall(t.Context(), nil, llm.ToolCallData{ID: "corrected", Name: "task_list", Arguments: corrected})
	if res.IsError {
		t.Fatalf("corrected mixed retry: %s", res.Output)
	}
	after := h.store.View()
	if len(after) != 3 || after[2].ID != 3 || after[2].Description != "must not leak" {
		t.Fatalf("corrected retry tasks = %#v, want exactly one new task with ID 3", after)
	}
	assertTaskAggregate(t, taskUpdatedEvent(t, h), 3, 1, 2, 2)
}

func taskUpdatedEvents(t *testing.T, h *taskToolHarness) []events.TaskUpdatedData {
	t.Helper()
	var result []events.TaskUpdatedData
	for _, event := range h.emitted {
		if event.kind != events.EventTaskUpdated {
			continue
		}
		data, ok := event.data.(events.TaskUpdatedData)
		if !ok {
			t.Fatalf("event data = %T, want events.TaskUpdatedData", event.data)
		}
		result = append(result, data)
	}
	return result
}

func assertTaskAggregate(t *testing.T, got events.TaskUpdatedData, total, done, remaining, currentID int) {
	t.Helper()
	if got.Total != total || got.Done != done || got.Remaining != remaining {
		t.Fatalf("task aggregate = %+v, want total=%d done=%d remaining=%d", got, total, done, remaining)
	}
	if currentID == 0 {
		if got.Current != nil {
			t.Fatalf("task aggregate current = %+v, want nil", got.Current)
		}
		return
	}
	if got.Current == nil || got.Current.ID != currentID {
		t.Fatalf("task aggregate current = %+v, want task %d", got.Current, currentID)
	}
}

// laterSavesRefusedFs takes a task store's first save and refuses the others.
// Every save publishes its file with one rename.
type laterSavesRefusedFs struct {
	afero.Fs
	saves int
	err   error
}

func (fs *laterSavesRefusedFs) Rename(oldname, newname string) error {
	fs.saves++
	if fs.saves > 1 {
		return fs.err
	}
	return fs.Fs.Rename(oldname, newname)
}

func TestTaskTool_AutoAdvanceSaveFailureReportsCommittedMutation(t *testing.T) {
	t.Parallel()
	base := afero.NewMemMapFs()
	store := taskpkg.NewTaskStore("/state", "task-tool").SetFs(base)
	if _, err := store.Append([]taskpkg.TaskInput{
		{Description: "first", Prompt: "finish first"},
		{Description: "second", Prompt: "start second"},
	}); err != nil {
		t.Fatalf("seed tasks: %v", err)
	}

	// The first save is the explicit terminal update, the second its follow-up
	// auto-advance.
	store.SetFs(&laterSavesRefusedFs{Fs: base, err: fmt.Errorf("%s: %w", t.Name(), fault.ErrInjected)})

	h := newTaskToolHarnessForStore(t, store, nil, nil)
	result := h.update(t, map[string]any{"id": 1, "status": "done"})
	if result.Err != nil || result.IsError {
		t.Fatalf("auto-advance save failure result = err %v, isError=%v, output=%q; want committed mutation", result.Err, result.IsError, result.Output)
	}
	if !strings.Contains(result.Output, t.Name()) {
		t.Fatalf("auto-advance save failure output = %q, want injected cause", result.Output)
	}
	if len(h.steers) != 0 {
		t.Fatalf("failed auto-advance steered %d times: %q", len(h.steers), h.steers)
	}
	assertTaskAggregate(t, taskUpdatedEvent(t, h), 2, 1, 1, 0)
	state := decodeTaskToolState(t, result)
	if taskStateEntry(t, state, 1).Status != taskpkg.TaskDone || taskStateEntry(t, state, 2).Status != taskpkg.TaskOpen {
		t.Fatalf("published state after failed auto-advance = %#v", state)
	}
	committed := store.View()
	if committed[0].Status != taskpkg.TaskDone || committed[1].Status != taskpkg.TaskOpen {
		t.Fatalf("in-memory state after failed auto-advance = %#v", committed)
	}

	reloaded := taskpkg.NewTaskStore("/state", "task-tool").SetFs(base)
	if err := reloaded.Load(); err != nil {
		t.Fatalf("reload committed terminal state: %v", err)
	}
	durable := reloaded.View()
	if durable[0].Status != taskpkg.TaskDone || durable[1].Status != taskpkg.TaskOpen {
		t.Fatalf("durable state after failed auto-advance = %#v", durable)
	}
	assertTasksPersisted(t, "durable state after failed auto-advance", committed, durable)
}

// A failed steer reports its injected cause alongside the successful mutation.
// The tool snapshot, live store and reopened store must agree.
func assertCommittedAfterSteerFailure(t *testing.T, h *taskToolHarness, result tool.ExecResult, want ...taskpkg.TaskStatus) {
	t.Helper()
	if result.Err != nil || result.IsError {
		t.Fatalf("steer failure result = err %v, isError=%v, output=%q; want committed mutation", result.Err, result.IsError, result.Output)
	}
	if len(h.steers) != 1 || !strings.Contains(result.Output, t.Name()) {
		t.Fatalf("steer failure output = %q, want injected cause", result.Output)
	}
	state := decodeTaskToolState(t, result)
	committed := h.store.View()
	if len(state) != len(want) || len(committed) != len(want) {
		t.Fatalf("published=%+v committed=%+v, want %d tasks", state, committed, len(want))
	}
	for i, status := range want {
		if state[i].ID != i+1 || state[i].Status != status || committed[i].ID != i+1 || committed[i].Status != status {
			t.Fatalf("task %d after steer failure: published=%+v committed=%+v, want %s", i+1, state[i], committed[i], status)
		}
	}
	assertTasksPersisted(t, "durable state after steer failure", committed, h.reopened(t).View())
}

func TestTaskTool_SteerFailureReportsCommittedMutation(t *testing.T) {
	t.Parallel()
	h := newTaskToolHarness(t, []taskpkg.TaskInput{{Description: "start me", Prompt: "begin work"}})
	h.steerErr = errors.New(t.Name())
	result := h.update(t, map[string]any{"id": 1, "status": "in_progress"})
	assertCommittedAfterSteerFailure(t, h, result, taskpkg.TaskInProgress)
	assertTaskAggregate(t, taskUpdatedEvent(t, h), 1, 0, 1, 1)
}

func TestTaskTool_AutoAdvanceSteerFailureReportsCommittedMutation(t *testing.T) {
	t.Parallel()
	h := newTaskToolHarness(t, []taskpkg.TaskInput{
		{Description: "finish me", Prompt: "finish"},
		{Description: "advance me", Prompt: "advance"},
	})
	h.steerErr = errors.New(t.Name())
	result := h.update(t, map[string]any{"id": 1, "status": "done"})
	assertCommittedAfterSteerFailure(t, h, result, taskpkg.TaskDone, taskpkg.TaskInProgress)
	assertTaskAggregate(t, taskUpdatedEvent(t, h), 2, 1, 1, 2)
}

func TestTaskTool_TaskCompletionSteerFailureReportsCommittedMutation(t *testing.T) {
	t.Parallel()
	h := newTaskToolHarness(t, []taskpkg.TaskInput{{Description: "finish me", Prompt: "finish"}})
	h.steerErr = errors.New(t.Name())
	result := h.update(t, map[string]any{"id": 1, "status": "done"})
	assertCommittedAfterSteerFailure(t, h, result, taskpkg.TaskDone)
	assertTaskAggregate(t, taskUpdatedEvent(t, h), 1, 1, 0, 0)
}

func taskStatusMap(tasks []taskpkg.Task) map[int]taskpkg.TaskStatus {
	status := make(map[int]taskpkg.TaskStatus, len(tasks))
	for _, task := range tasks {
		status[task.ID] = task.Status
	}
	return status
}

func tasksWithUTCTimestamps(tasks []taskpkg.Task) []taskpkg.Task {
	result := append([]taskpkg.Task(nil), tasks...)
	for i := range result {
		if result[i].CreatedAt != nil {
			created := result[i].CreatedAt.UTC()
			result[i].CreatedAt = &created
		}
		if result[i].UpdatedAt != nil {
			updated := result[i].UpdatedAt.UTC()
			result[i].UpdatedAt = &updated
		}
		if result[i].CompletedAt != nil {
			completed := result[i].CompletedAt.UTC()
			result[i].CompletedAt = &completed
		}
	}
	return result
}

func assertTasksPersisted(t *testing.T, checkpoint string, committed, durable []taskpkg.Task) {
	t.Helper()
	if !reflect.DeepEqual(tasksWithUTCTimestamps(committed), tasksWithUTCTimestamps(durable)) {
		t.Fatalf("%s differs from committed state = %#v, want %#v", checkpoint, durable, committed)
	}
}

func tasksWithoutUpdatedAt(tasks []taskpkg.Task) []taskpkg.Task {
	result := tasksWithUTCTimestamps(tasks)
	for i := range result {
		result[i].UpdatedAt = nil
	}
	return result
}

func assertTaskToolMarker(t *testing.T, state []taskToolStateEntry, id int, started, settled *bool) {
	t.Helper()
	entry := taskStateEntry(t, state, id)
	if started != nil && (entry.Started == nil || *entry.Started != *started) {
		t.Fatalf("task %d started marker = %v, want %v", id, entry.Started, *started)
	}
	if settled != nil && (entry.Settled == nil || *entry.Settled != *settled) {
		t.Fatalf("task %d settled marker = %v, want %v", id, entry.Settled, *settled)
	}
}

func TestTaskTool_SteerFailureReassertionPreservesCommittedState(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name            string
		inputs          []taskpkg.TaskInput
		first           map[string]any
		reassert        map[string]any
		wantState       map[int]taskpkg.TaskStatus
		wantTotal       int
		wantDone        int
		wantRemaining   int
		wantCurrentID   int
		firstStartedID  int
		firstSettledID  int
		secondStartedID int
		secondSettledID int
	}{
		{
			name:            "manual start",
			inputs:          []taskpkg.TaskInput{{Description: "start", Prompt: "start"}},
			first:           map[string]any{"id": 1, "status": "in_progress"},
			reassert:        map[string]any{"id": 1, "status": "in_progress"},
			wantState:       map[int]taskpkg.TaskStatus{1: taskpkg.TaskInProgress},
			wantTotal:       1,
			wantRemaining:   1,
			wantCurrentID:   1,
			firstStartedID:  1,
			secondStartedID: 1,
		},
		{
			name: "auto-advance",
			inputs: []taskpkg.TaskInput{
				{Description: "finish", Prompt: "finish"},
				{Description: "advance", Prompt: "advance"},
			},
			first:           map[string]any{"id": 1, "status": "done"},
			reassert:        map[string]any{"id": 2, "status": "in_progress"},
			wantState:       map[int]taskpkg.TaskStatus{1: taskpkg.TaskDone, 2: taskpkg.TaskInProgress},
			wantTotal:       2,
			wantDone:        1,
			wantRemaining:   1,
			wantCurrentID:   2,
			firstStartedID:  2,
			firstSettledID:  1,
			secondStartedID: 2,
			secondSettledID: 1,
		},
		{
			name:            "completion",
			inputs:          []taskpkg.TaskInput{{Description: "finish", Prompt: "finish"}},
			first:           map[string]any{"id": 1, "status": "done"},
			reassert:        map[string]any{"id": 1, "status": "done"},
			wantState:       map[int]taskpkg.TaskStatus{1: taskpkg.TaskDone},
			wantTotal:       1,
			wantDone:        1,
			firstSettledID:  1,
			secondSettledID: 1,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newTaskToolHarness(t, tc.inputs)
			h.steerErr = errors.New("steering unavailable")

			first := h.update(t, tc.first)
			if first.Err != nil || first.IsError {
				t.Fatalf("first mutation: err=%v isError=%v", first.Err, first.IsError)
			}
			firstState := h.store.View()
			if len(h.steers) != 1 {
				t.Fatalf("first steering attempts = %d, want one", len(h.steers))
			}
			firstEvents := taskUpdatedEvents(t, h)
			if len(firstEvents) != 1 {
				t.Fatalf("first task events = %d, want one", len(firstEvents))
			}
			assertTaskAggregate(t, firstEvents[0], tc.wantTotal, tc.wantDone, tc.wantRemaining, tc.wantCurrentID)
			firstToolState := decodeTaskToolState(t, first)
			for id, want := range tc.wantState {
				if got := taskStateEntry(t, firstToolState, id).Status; got != want {
					t.Fatalf("first published task %d status = %q, want %q", id, got, want)
				}
			}
			if tc.firstStartedID != 0 {
				want := true
				assertTaskToolMarker(t, firstToolState, tc.firstStartedID, &want, nil)
			}
			if tc.firstSettledID != 0 {
				want := true
				assertTaskToolMarker(t, firstToolState, tc.firstSettledID, nil, &want)
			}

			second := h.update(t, tc.reassert)
			if second.Err != nil || second.IsError {
				t.Fatalf("reassertion: err=%v isError=%v", second.Err, second.IsError)
			}
			secondState := h.store.View()
			if !reflect.DeepEqual(tasksWithoutUpdatedAt(firstState), tasksWithoutUpdatedAt(secondState)) {
				t.Fatalf("reassertion changed committed task state: first=%#v second=%#v", firstState, secondState)
			}
			if got := taskStatusMap(secondState); !reflect.DeepEqual(got, tc.wantState) {
				t.Fatalf("reassertion statuses = %#v, want %#v", got, tc.wantState)
			}
			secondEvents := taskUpdatedEvents(t, h)
			if len(h.steers) != 1 || len(secondEvents) != 2 {
				t.Fatalf("reassertion effects = steers:%d events:%d", len(h.steers), len(secondEvents))
			}
			assertTaskAggregate(t, secondEvents[0], tc.wantTotal, tc.wantDone, tc.wantRemaining, tc.wantCurrentID)
			assertTaskAggregate(t, secondEvents[1], tc.wantTotal, tc.wantDone, tc.wantRemaining, tc.wantCurrentID)
			secondToolState := decodeTaskToolState(t, second)
			for id, want := range tc.wantState {
				if got := taskStateEntry(t, secondToolState, id).Status; got != want {
					t.Fatalf("second published task %d status = %q, want %q", id, got, want)
				}
			}
			if tc.secondStartedID != 0 {
				want := false
				assertTaskToolMarker(t, secondToolState, tc.secondStartedID, &want, nil)
			}
			if tc.secondSettledID != 0 {
				want := false
				assertTaskToolMarker(t, secondToolState, tc.secondSettledID, nil, &want)
			}
			reassertedDurable := h.reopened(t).View()
			assertTasksPersisted(t, "reassertion durable state", secondState, reassertedDurable)
		})
	}
}

func TestTaskStateDataCarriesDistinctOutcomes(t *testing.T) {
	t.Parallel()
	summary := taskpkg.Summarize([]taskpkg.Task{
		{Status: taskpkg.TaskDone},
		{Status: taskpkg.TaskCancelled},
		{Status: taskpkg.TaskOpen},
	})
	state := StateData(summary)
	if state.Total != 3 || state.Done != 1 || state.Cancelled != 1 || state.Remaining != 1 {
		t.Fatalf("StateData() = %+v, want total=3 done=1 cancelled=1 remaining=1", state)
	}
	updated := UpdatedData(summary, "owner", 7, 9)
	if updated.Total != 3 || updated.Done != 1 || updated.Cancelled != 1 || updated.Remaining != 1 {
		t.Fatalf("UpdatedData() = %+v, want total=3 done=1 cancelled=1 remaining=1", updated)
	}
}

func TestTaskUpdatedDataUsesFirstInProgressTask(t *testing.T) {
	t.Parallel()
	data := UpdatedData(taskpkg.Summarize([]taskpkg.Task{
		{ID: 1, Status: taskpkg.TaskDone},
		{ID: 2, Status: taskpkg.TaskInProgress, Description: "first current task"},
		{ID: 3, Status: taskpkg.TaskInProgress, Description: "later current task"},
	}), "owner-session", 7, 9)
	if data.Total != 3 || data.Done != 1 || data.Current == nil || data.Current.ID != 2 || data.Current.Description != "first current task" {
		t.Fatalf("UpdatedData() = %+v", data)
	}
	if data.TaskStoreOwnerSessionID != "owner-session" {
		t.Fatalf("UpdatedData() owner = %q, want owner-session", data.TaskStoreOwnerSessionID)
	}
	if data.TaskPublicationRevision != 9 {
		t.Fatalf("UpdatedData() revision = %d, want 9", data.TaskPublicationRevision)
	}
	if data.TaskPublicationEpoch != 7 {
		t.Fatalf("UpdatedData() epoch = %d, want 7", data.TaskPublicationEpoch)
	}
}

func taskToolSchedulingHook(t *testing.T, name string) (hook, wait, release func()) {
	t.Helper()
	fired := make(chan struct{})
	released := make(chan struct{})
	var releaseOnce sync.Once
	release = func() { releaseOnce.Do(func() { close(released) }) }
	t.Cleanup(release)
	hook = func() {
		close(fired)
		<-released
	}
	wait = func() {
		t.Helper()
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		select {
		case <-fired:
		case <-timer.C:
			release()
			t.Fatalf("%s scheduling hook did not fire", name)
		}
	}
	return hook, wait, release
}

func seededTaskToolStore(t *testing.T, sessionID string) (afero.Fs, *taskpkg.TaskStore, []byte) {
	t.Helper()
	base := afero.NewMemMapFs()
	store := taskpkg.NewTaskStore("/state", sessionID).SetFs(base)
	if _, err := store.Append([]taskpkg.TaskInput{{Description: "durable", Prompt: "keep"}}); err != nil {
		t.Fatal(err)
	}
	original, err := afero.ReadFile(base, "/state/tasks/"+sessionID+".json")
	if err != nil {
		t.Fatal(err)
	}
	return base, store, original
}

func executeTaskToolAfterHook(t *testing.T, h *taskToolHarness, waitForHook func()) <-chan tool.ExecResult {
	t.Helper()
	done := make(chan tool.ExecResult, 1)
	go func() { done <- h.call(t, map[string]any{}) }()
	waitForHook()
	return done
}

func TestTaskTool_ViewRejectsConcurrentFailedReload(t *testing.T) {
	base, store, original := seededTaskToolStore(t, "view-race")
	beforeView, waitForHook, release := taskToolSchedulingHook(t, "bare-view")
	h := newTaskToolHarnessForStore(t, store, beforeView, nil)
	done := executeTaskToolAfterHook(t, h, waitForHook)
	store.SetFs(fault.FS(base, fault.FromBytes([]byte{0})))
	if err := store.Load(); err == nil {
		t.Fatal("competing failed Load unexpectedly succeeded")
	}
	view, viewErr := store.ViewWithError()
	if len(view) != 1 || view[0].Description != "durable" || !errors.Is(viewErr, taskpkg.ErrTaskStoreUnavailable) {
		t.Fatalf("post-failure store state = tasks=%#v err=%v", view, viewErr)
	}
	got, err := afero.ReadFile(base, "/state/tasks/view-race.json")
	if err != nil || !bytes.Equal(got, original) {
		t.Fatalf("failed competing Load changed bytes: got=%q err=%v want=%q", got, err, original)
	}
	release()
	result := <-done
	if !result.IsError || !errors.Is(result.Err, taskpkg.ErrTaskStoreUnavailable) {
		t.Fatalf("task_list result = error=%v err=%v output=%q; want unavailable error", result.IsError, result.Err, result.Output)
	}
}

func TestTaskTool_FailedReloadRetainsErrorAfterConcurrentRecovery(t *testing.T) {
	base, store, original := seededTaskToolStore(t, "reload-race")
	initialCause := fault.ErrInjected
	retryCause := io.ErrUnexpectedEOF
	failing := fault.FS(base, fault.FromBytes([]byte{0, 4}))
	store.SetFs(failing)
	initialErr := store.Load()
	if initialErr == nil || !errors.Is(initialErr, initialCause) || errors.Is(initialErr, retryCause) {
		t.Fatal("initial failed Load unexpectedly succeeded")
	}
	afterReload, waitForHook, release := taskToolSchedulingHook(t, "failed-reload")
	h := newTaskToolHarnessForStore(t, store, nil, afterReload)
	done := executeTaskToolAfterHook(t, h, waitForHook)
	store.SetFs(base)
	if err := store.Load(); err != nil {
		release()
		t.Fatal(err)
	}
	if err := store.LoadError(); err != nil {
		release()
		t.Fatalf("successful competing recovery left fence: %v", err)
	}
	release()
	result := <-done
	if !result.IsError || !errors.Is(result.Err, taskpkg.ErrTaskStoreUnavailable) || !errors.Is(result.Err, retryCause) || errors.Is(result.Err, initialCause) {
		t.Fatalf("task_list result = error=%v err=%v output=%q; want unavailable wrapping retry cause %v, not initial cause %v (initial=%v)", result.IsError, result.Err, result.Output, retryCause, initialCause, initialErr)
	}
	recoveredBytes, err := afero.ReadFile(base, "/state/tasks/reload-race.json")
	if err != nil || !bytes.Equal(recoveredBytes, original) {
		t.Fatalf("successful recovery changed durable bytes: got=%q err=%v want=%q", recoveredBytes, err, original)
	}
	healthy := h.call(t, map[string]any{})
	var wantTasks, gotTasks []taskpkg.Task
	if err := json.Unmarshal(original, &wantTasks); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(healthy.ToolState, &gotTasks); err != nil {
		t.Fatalf("decode recovered task state: %v; raw=%s", err, healthy.ToolState)
	}
	if healthy.IsError || healthy.Err != nil || !strings.Contains(healthy.Output, "durable") || !reflect.DeepEqual(gotTasks, wantTasks) {
		t.Fatalf("healthy task_list after recovery = error=%v err=%v output=%q state=%#v; want fixture tasks=%#v", healthy.IsError, healthy.Err, healthy.Output, gotTasks, wantTasks)
	}
}

func TestSession_TaskToolsRejectAfterFailedTaskLoad(t *testing.T) {
	t.Parallel()
	base := afero.NewMemMapFs()
	store := taskpkg.NewTaskStore("/state", "failed-session").SetFs(base)
	original := []byte("{malformed task json")
	if err := afero.WriteFile(base, storePathForTest(), original, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := store.Load(); err == nil {
		t.Fatal("Load unexpectedly accepted malformed JSON")
	}

	h := newTaskToolHarnessForStore(t, store, nil, nil)
	for name, args := range map[string]map[string]any{
		"view":   nil,
		"add":    {"add": []any{map[string]any{"type": "implement", "description": "overwrite", "prompt": "prompt"}}},
		"update": {"update": []any{map[string]any{"id": float64(1), "status": "done"}}},
	} {
		t.Run(name, func(t *testing.T) {
			result := h.call(t, args)
			if !result.IsError || !errors.Is(result.Err, taskpkg.ErrTaskStoreUnavailable) {
				t.Fatalf("task_list %s error = %v, output=%q; want unavailable fence", name, result.Err, result.Output)
			}
			got, err := afero.ReadFile(base, storePathForTest())
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, original) {
				t.Fatalf("task_list %s replaced failed-load bytes: got %q, want %q", name, got, original)
			}
		})
	}
}

func storePathForTest() string {
	return "/state/tasks/failed-session.json"
}
