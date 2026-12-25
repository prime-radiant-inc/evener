package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/tool"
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
	h := &taskToolHarness{store: store, dir: dir}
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
			getOrCreateTaskStore: func() *taskpkg.TaskStore { return h.store },
			markUsed:             func() {},
			beforeAutoAdvance:    func() { h.autoAdvanceAttempts++ },
		},
	}
	h.reg = tool.NewRegistry()
	registerTaskTools(h.reg, deps)
	return h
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

// call executes a task_list call with the given raw arguments (nil = bare
// view call). It replaces the old action-shaped update helper: presence of
// the add/update arrays is the whole dispatch.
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

// laterSavesRefusedFs takes a task store's first save and refuses the others.
type laterSavesRefusedFs struct {
	afero.Fs
	saves int
}

func (fs *laterSavesRefusedFs) MkdirAll(path string, perm os.FileMode) error {
	fs.saves++
	if fs.saves > 1 {
		return fault.ErrInjected
	}
	return fs.Fs.MkdirAll(path, perm)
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

	// Every save starts with MkdirAll. Fail the second one so the explicit
	// terminal update commits but its follow-up auto-advance cannot be
	// persisted.
	store.SetFs(&laterSavesRefusedFs{Fs: base})

	h := newTaskToolHarness(t, nil)
	h.store = store
	result := h.update(t, map[string]any{"id": 1, "status": "done"})
	if result.Err != nil || result.IsError {
		t.Fatalf("auto-advance save failure result = err %v, isError=%v, output=%q; want committed mutation", result.Err, result.IsError, result.Output)
	}
	if !strings.Contains(result.Output, fault.ErrInjected.Error()) {
		t.Fatalf("auto-advance save failure output = %q, want injected cause", result.Output)
	}
	if len(h.steers) != 0 {
		t.Fatalf("failed auto-advance steered %d times: %q", len(h.steers), h.steers)
	}
	event := taskUpdatedEvent(t, h)
	if event.Total != 2 || event.Done != 1 || event.Remaining != 1 || event.Current != nil {
		t.Fatalf("failed auto-advance event = %+v, want task 1 done and no current task", event)
	}
	if len(result.ToolState) == 0 {
		t.Fatal("failed auto-advance returned no committed task state")
	}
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

func TestTaskTool_SteerFailureReportsCommittedMutation(t *testing.T) {
	t.Parallel()
	h := newTaskToolHarness(t, []taskpkg.TaskInput{{Description: "start me", Prompt: "begin work"}})
	h.steerErr = errors.New("steering unavailable")

	result := h.update(t, map[string]any{"id": 1, "status": "in_progress"})
	if result.Err != nil || result.IsError {
		t.Fatalf("steer failure result = err %v, isError=%v, output=%q; want committed mutation", result.Err, result.IsError, result.Output)
	}
	if !strings.Contains(result.Output, "steering unavailable") {
		t.Fatalf("steer failure output = %q, want injected cause", result.Output)
	}
	if len(h.emitted) != 1 {
		t.Fatalf("steer failure emitted %d task events, want committed snapshot", len(h.emitted))
	}
	event := taskUpdatedEvent(t, h)
	if event.Total != 1 || event.Done != 0 || event.Remaining != 1 || event.Current == nil || event.Current.ID != 1 {
		t.Fatalf("steer failure event = %+v, want final in-progress task 1", event)
	}
	state := decodeTaskToolState(t, result)
	if taskStateEntry(t, state, 1).Status != taskpkg.TaskInProgress {
		t.Fatalf("published state after steer failure = %#v", state)
	}
	view := h.store.View()
	if len(view) != 1 || view[0].Status != taskpkg.TaskInProgress {
		t.Fatalf("in-memory state after steer failure = %#v", view)
	}
	committed := h.store.View()
	reloaded := h.reopened(t)
	durable := reloaded.View()
	if len(durable) != 1 || durable[0].Status != taskpkg.TaskInProgress {
		t.Fatalf("durable state after steer failure = %#v", durable)
	}
	assertTasksPersisted(t, "durable state after steer failure", committed, durable)
}

func TestTaskTool_AutoAdvanceSteerFailureReportsCommittedMutation(t *testing.T) {
	t.Parallel()
	h := newTaskToolHarness(t, []taskpkg.TaskInput{
		{Description: "finish me", Prompt: "finish"},
		{Description: "advance me", Prompt: "advance"},
	})
	h.steerErr = errors.New("auto steering unavailable")

	result := h.update(t, map[string]any{"id": 1, "status": "done"})
	if result.Err != nil || result.IsError {
		t.Fatalf("auto steer failure result = err %v, isError=%v, output=%q; want committed mutation", result.Err, result.IsError, result.Output)
	}
	if !strings.Contains(result.Output, "auto steering unavailable") {
		t.Fatalf("auto steer failure output = %q, want injected cause", result.Output)
	}
	if len(h.emitted) != 1 {
		t.Fatalf("auto steer failure emitted %d task events, want one final snapshot", len(h.emitted))
	}
	event := taskUpdatedEvent(t, h)
	if event.Total != 2 || event.Done != 1 || event.Remaining != 1 || event.Current == nil || event.Current.ID != 2 {
		t.Fatalf("auto steer failure event = %+v, want task 1 done and task 2 current", event)
	}
	state := decodeTaskToolState(t, result)
	if taskStateEntry(t, state, 1).Status != taskpkg.TaskDone || taskStateEntry(t, state, 2).Status != taskpkg.TaskInProgress {
		t.Fatalf("published state after auto steer failure = %#v", state)
	}
	committed := h.store.View()
	if len(committed) != 2 || committed[0].Status != taskpkg.TaskDone || committed[1].Status != taskpkg.TaskInProgress {
		t.Fatalf("in-memory state after auto steer failure = %#v", committed)
	}
	reloaded := h.reopened(t)
	durable := reloaded.View()
	if len(durable) != 2 || durable[0].Status != taskpkg.TaskDone || durable[1].Status != taskpkg.TaskInProgress {
		t.Fatalf("durable state after auto steer failure = %#v", durable)
	}
	assertTasksPersisted(t, "durable state after auto steer failure", committed, durable)
}

func TestTaskTool_TaskCompletionSteerFailureReportsCommittedMutation(t *testing.T) {
	t.Parallel()
	h := newTaskToolHarness(t, []taskpkg.TaskInput{{Description: "finish me", Prompt: "finish"}})
	h.steerErr = errors.New("completion steering unavailable")

	result := h.update(t, map[string]any{"id": 1, "status": "done"})
	if result.Err != nil || result.IsError {
		t.Fatalf("completion steer failure result = err %v, isError=%v, output=%q; want committed mutation", result.Err, result.IsError, result.Output)
	}
	if !strings.Contains(result.Output, "completion steering unavailable") {
		t.Fatalf("completion steer failure output = %q, want injected cause", result.Output)
	}
	if len(h.emitted) != 1 {
		t.Fatalf("completion steer failure emitted %d task events, want one final snapshot", len(h.emitted))
	}
	event := taskUpdatedEvent(t, h)
	if event.Total != 1 || event.Done != 1 || event.Remaining != 0 || event.Current != nil {
		t.Fatalf("completion steer failure event = %+v, want final done task 1", event)
	}
	state := decodeTaskToolState(t, result)
	if taskStateEntry(t, state, 1).Status != taskpkg.TaskDone {
		t.Fatalf("published state after completion steer failure = %#v", state)
	}
	committed := h.store.View()
	if len(committed) != 1 || committed[0].Status != taskpkg.TaskDone {
		t.Fatalf("in-memory state after completion steer failure = %#v", committed)
	}
	reloaded := h.reopened(t)
	durable := reloaded.View()
	if len(durable) != 1 || durable[0].Status != taskpkg.TaskDone {
		t.Fatalf("durable state after completion steer failure = %#v", durable)
	}
	assertTasksPersisted(t, "durable state after completion steer failure", committed, durable)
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
	if _, err := h.store.Update([]taskpkg.TaskUpdate{{ID: 3, Status: taskpkg.TaskInProgress}}); err != nil {
		t.Fatalf("start current task: %v", err)
	}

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

// TestTaskTool_AutoAdvanceLeavesActiveTaskWhenCompletingAnother covers #4763:
// completing an unrelated task while another task is already the current one
// is a plain success. Auto-advance must not try to start a second in_progress
// task, which the store would refuse and the tool would report as a
// post-commit failure.
func TestTaskTool_AutoAdvanceLeavesActiveTaskWhenCompletingAnother(t *testing.T) {
	t.Parallel()
	h := newTaskToolHarness(t, []taskpkg.TaskInput{
		{Description: "finished", Prompt: "finished"},
		{Description: "next", Prompt: "next"},
		{Description: "active", Prompt: "active"},
	})
	if _, err := h.store.Update([]taskpkg.TaskUpdate{{ID: 3, Status: taskpkg.TaskInProgress}}); err != nil {
		t.Fatalf("start active task: %v", err)
	}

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

func TestTaskTool_UpdateNotesOnlyKeepsStatus(t *testing.T) {
	t.Parallel()
	h := newTaskToolHarness(t, []taskpkg.TaskInput{{Description: "note-me", Type: "implement", Prompt: "do it"}})

	res := h.update(t, map[string]any{"id": 1, "notes": "progress note"})
	if res.Err != nil {
		t.Fatalf("notes-only update: %v", res.Err)
	}
	state := decodeTaskToolState(t, res)
	entry := taskStateEntry(t, state, 1)
	if entry.Status != taskpkg.TaskOpen {
		t.Fatalf("notes-only update changed status to %q, want open", entry.Status)
	}
	// A follow-up status-bearing update on the same task still works — the
	// empty-status sentinel must not wedge the task.
	res = h.update(t, map[string]any{"id": 1, "status": "done"})
	if res.Err != nil {
		t.Fatalf("status update after notes-only: %v", res.Err)
	}
	state = decodeTaskToolState(t, res)
	entry = taskStateEntry(t, state, 1)
	if entry.Status != taskpkg.TaskDone {
		t.Fatalf("status update did not apply: %q", entry.Status)
	}
}

func TestTaskTool_UpdateClassifiesStartsFromPreState(t *testing.T) {
	t.Parallel()
	t.Run("notes-only reassertion is not a start", func(t *testing.T) {
		h := newTaskToolHarness(t, []taskpkg.TaskInput{{Description: "investigate", Prompt: "inspect"}})
		if _, err := h.store.Update([]taskpkg.TaskUpdate{{ID: 1, Status: taskpkg.TaskInProgress}}); err != nil {
			t.Fatalf("start task: %v", err)
		}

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
		if _, err := h.store.Update([]taskpkg.TaskUpdate{{ID: 1, Status: taskpkg.TaskInProgress}}); err != nil {
			t.Fatalf("start task: %v", err)
		}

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

func TestTaskTool_MixedAddAndNonTerminalUpdateCarriesProgress(t *testing.T) {
	t.Parallel()
	h := newTaskToolHarness(t, []taskpkg.TaskInput{{Description: "existing", Prompt: "existing"}})
	result := h.call(t, map[string]any{
		"add":    []map[string]any{{"description": "new task", "type": "implement", "prompt": "p"}},
		"update": []map[string]any{{"id": 1, "status": "open", "notes": "reopened with a note"}},
	})
	if result.IsError {
		t.Fatalf("mixed add+update failed: %s", result.Output)
	}
	// This call renders a card (its added rows), and the card's footer -
	// aggregate, meter, and the Open-list affordance - derives from the
	// Progress footer; every successful mutation output must carry it.
	if !strings.Contains(result.Output, "Progress:") {
		t.Fatalf("mixed add+non-terminal update output = %q, want a Progress footer", result.Output)
	}
}

func TestTaskTool_UpdateClassifiesSettlesFromPreState(t *testing.T) {
	t.Parallel()
	t.Run("terminal reassertion is not a settle", func(t *testing.T) {
		h := newTaskToolHarness(t, []taskpkg.TaskInput{{Description: "wrap up", Prompt: "wrap up"}})
		if _, err := h.store.Update([]taskpkg.TaskUpdate{{ID: 1, Status: taskpkg.TaskDone}}); err != nil {
			t.Fatalf("complete task: %v", err)
		}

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
		if _, err := h.store.Update([]taskpkg.TaskUpdate{{ID: 1, Status: taskpkg.TaskDone}}); err != nil {
			t.Fatalf("complete task: %v", err)
		}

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
		if _, err := h.store.Update([]taskpkg.TaskUpdate{{ID: 1, Status: taskpkg.TaskDone}}); err != nil {
			t.Fatalf("complete task: %v", err)
		}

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
		if _, err := h.store.Update([]taskpkg.TaskUpdate{{ID: 1, Status: taskpkg.TaskDone}}); err != nil {
			t.Fatalf("complete task: %v", err)
		}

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

func TestTaskTool_UpdateReopenEmitsTaskUpdated(t *testing.T) {
	t.Parallel()
	h := newTaskToolHarness(t, []taskpkg.TaskInput{{Description: "reopen", Prompt: "reopen"}})
	if _, err := h.store.Update([]taskpkg.TaskUpdate{{ID: 1, Status: taskpkg.TaskDone}}); err != nil {
		t.Fatalf("complete task: %v", err)
	}

	result := h.update(t, map[string]any{"id": 1, "status": "open"})
	if result.IsError {
		t.Fatalf("reopen update failed: %s", result.Output)
	}
	var found []events.TaskUpdatedData
	for _, data := range h.emitted {
		if taskUpdate, ok := data.data.(events.TaskUpdatedData); ok {
			found = append(found, taskUpdate)
		}
	}
	if len(found) != 1 {
		t.Fatalf("task-updated events = %+v, want one event for reopen", found)
	}
	if found[0].Total != 1 || found[0].Done != 0 {
		t.Fatalf("task-updated event = %+v, want total=1 done=0", found[0])
	}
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

func TestTaskTool_UpdateMarkerOnlyDescribesExplicitFinalInProgress(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		status string
	}{
		{name: "open", status: "open"},
		{name: "done", status: "done"},
		{name: "cancelled", status: "cancelled"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newTaskToolHarness(t, []taskpkg.TaskInput{{Description: tc.name, Prompt: tc.name}})
			if tc.status == "done" || tc.status == "cancelled" {
				if _, err := h.store.Update([]taskpkg.TaskUpdate{{ID: 1, Status: taskpkg.TaskInProgress}}); err != nil {
					t.Fatalf("start task: %v", err)
				}
			}
			result := h.update(t, map[string]any{"id": 1, "status": tc.status})
			if result.IsError {
				t.Fatalf("%s update failed: %s", tc.status, result.Output)
			}
			if got := taskStateEntry(t, decodeTaskToolState(t, result), 1); got.Started != nil {
				t.Fatalf("%s update marker = %v, want absent", tc.status, got.Started)
			}
		})
	}
}

func TestTaskTool_UpdateCompletionUsesLegacySteerFallback(t *testing.T) {
	t.Parallel()
	h := newTaskToolHarness(t, []taskpkg.TaskInput{{Description: "finish", Prompt: "finish"}})
	if _, err := h.store.Update([]taskpkg.TaskUpdate{{ID: 1, Status: taskpkg.TaskInProgress}}); err != nil {
		t.Fatalf("start task: %v", err)
	}

	result := h.update(t, map[string]any{"id": 1, "status": "done"})
	if result.IsError {
		t.Fatalf("done update failed: %s", result.Output)
	}
	if len(h.steers) != 1 {
		t.Fatalf("legacy completion steering count = %d, want 1", len(h.steers))
	}
	payload := parseTaskCompletionLLMPayload(t, llm.User(h.steers[0]))
	if payload.CompletionState != "ready_for_final_output" || len(payload.BlockingDelegateIDs) != 0 {
		t.Fatalf("legacy completion payload = %+v, want ready with no blocking delegates", payload)
	}
}

// TestTaskTool_CombinedAddUpdate: both arrays in one call apply atomically
// with one publication revision and one EventTaskUpdated. The update must
// target a PRE-EXISTING task — updates validate against the pre-add state
// (the model cannot know IDs this call's add would assign).
func TestTaskTool_CombinedAddUpdate(t *testing.T) {
	t.Parallel()
	h := newTaskToolHarness(t, []taskpkg.TaskInput{{Description: "existing", Prompt: "p0"}})
	res := h.call(t, map[string]any{
		"add": []any{map[string]any{
			"type": "implement", "description": "first", "prompt": "do one",
		}},
		"update": []any{map[string]any{
			"id": 1, "status": "in_progress",
		}},
	})
	if res.IsError {
		t.Fatalf("combined call: %s", res.FullOutput)
	}
	for _, token := range []string{"#2", "1→in_progress"} {
		if !strings.Contains(res.FullOutput, token) {
			t.Fatalf("output missing token %q: %q", token, res.FullOutput)
		}
	}
	view := h.store.View()
	if len(view) != 2 || view[0].Status != taskpkg.TaskInProgress || view[1].Status != taskpkg.TaskOpen {
		t.Fatalf("combined call should update existing and add new: %+v", view)
	}
}

// TestTaskTool_UpdateReferencesThisCallAddsRejected: the model cannot know
// IDs this call's add would assign, so updates must validate against the
// pre-add store state, and a failed combined call must apply nothing.
func TestTaskTool_UpdateReferencesThisCallAddsRejected(t *testing.T) {
	t.Parallel()
	h := newTaskToolHarness(t, nil)
	res := h.call(t, map[string]any{
		"add": []any{map[string]any{
			"type": "implement", "description": "first", "prompt": "do one",
		}},
		"update": []any{map[string]any{
			"id": 5, "status": "in_progress",
		}},
	})
	if !res.IsError {
		t.Fatal("update targeting an ID this call's add would create must be rejected")
	}
	if !strings.Contains(res.FullOutput, "unknown task ID 5") {
		t.Fatalf("error should name the unknown ID: %s", res.FullOutput)
	}
	if len(h.store.View()) != 0 {
		t.Fatal("failed combined call must not apply its adds either (atomicity)")
	}
}

// TestTaskTool_EmptyArraysAreNoOps: strict-mode models force-send both
// arrays; empty ones must be no-ops. With no mutation, the response is
// the view output (the list), same as a bare call.
func TestTaskTool_EmptyArraysAreNoOps(t *testing.T) {
	t.Parallel()
	h := newTaskToolHarness(t, []taskpkg.TaskInput{{Description: "d", Prompt: "p"}})
	res := h.call(t, map[string]any{"add": []any{}, "update": []any{}})
	if res.IsError {
		t.Fatalf("empty arrays must be no-ops: %s", res.FullOutput)
	}
	if !strings.Contains(res.FullOutput, "1. [open]") {
		t.Fatalf("response must still return the list: %q", res.FullOutput)
	}
}

// TestTaskTool_ViewIsBareCall: no arrays = view, returns the list.
func TestTaskTool_ViewIsBareCall(t *testing.T) {
	t.Parallel()
	h := newTaskToolHarness(t, []taskpkg.TaskInput{{Description: "d", Prompt: "p"}})
	res := h.call(t, map[string]any{})
	if res.IsError {
		t.Fatalf("bare call must be a view: %s", res.FullOutput)
	}
	if !strings.Contains(res.FullOutput, "1. [open]") {
		t.Fatalf("bare call must return the list: %q", res.FullOutput)
	}
}

// TestTaskTool_OldActionShapeRejectedHelpfully: back-compat — old
// action-shaped calls fail at validation. The call below deliberately
// sends the retired action key; do not "migrate" it.
func TestTaskTool_OldActionShapeRejectedHelpfully(t *testing.T) {
	t.Parallel()
	h := newTaskToolHarness(t, nil)
	res := h.call(t, map[string]any{"action": "view"})
	if !res.IsError {
		t.Fatal("old action-shaped call must be rejected")
	}
}

// TestTaskTool_NoOpUpdateEntryRejected: an update entry that changes
// nothing is a model mistake, not a no-op.
func TestTaskTool_NoOpUpdateEntryRejected(t *testing.T) {
	t.Parallel()
	h := newTaskToolHarness(t, []taskpkg.TaskInput{{Description: "d", Prompt: "p"}})
	res := h.call(t, map[string]any{
		"update": []any{map[string]any{"id": 1}},
	})
	if !res.IsError {
		t.Fatal("empty update entry must be rejected")
	}
	if !strings.Contains(res.FullOutput, "changes nothing") {
		t.Fatalf("error should say the entry changes nothing: %s", res.FullOutput)
	}
}

// TestTaskTool_AutoAdvanceCanPickSameCallAdd: completing a task in a call
// that also adds an eligible replacement auto-starts the new task in the
// same publication — "when you mark a task done, the next eligible task
// auto-starts" applies to same-call adds too.
func TestTaskTool_AutoAdvanceCanPickSameCallAdd(t *testing.T) {
	t.Parallel()
	h := newTaskToolHarness(t, []taskpkg.TaskInput{{Description: "first", Prompt: "p1"}})
	if _, err := h.store.Update([]taskpkg.TaskUpdate{{ID: 1, Status: taskpkg.TaskInProgress}}); err != nil {
		t.Fatalf("start: %v", err)
	}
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

// TestTaskTool_NotesOnlyUpdateWorks: the end-to-end bug fix from the review.
func TestTaskTool_NotesOnlyUpdateWorks(t *testing.T) {
	t.Parallel()
	h := newTaskToolHarness(t, []taskpkg.TaskInput{{Description: "d", Prompt: "p"}})
	if _, err := h.store.Update([]taskpkg.TaskUpdate{{ID: 1, Status: taskpkg.TaskInProgress}}); err != nil {
		t.Fatalf("start: %v", err)
	}
	res := h.call(t, map[string]any{
		"update": []any{map[string]any{"id": 1, "notes": "found the root cause"}},
	})
	if res.IsError {
		t.Fatalf("notes-only update must succeed (was: invalid status \"<nil>\"): %s", res.FullOutput)
	}
	if !strings.Contains(res.FullOutput, "Updated 1.") {
		t.Fatalf("ack: %q", res.FullOutput)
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
			want: []string{`unknown fields "alpha", "zeta"`},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newTaskToolHarness(t, []taskpkg.TaskInput{{Description: "existing", Prompt: "keep me"}})
			res := h.call(t, tc.args)
			if !res.IsError {
				t.Fatalf("nested unknown field must be rejected: %s", res.FullOutput)
			}
			for _, want := range tc.want {
				if !strings.Contains(res.FullOutput, want) {
					t.Errorf("diagnostic = %q, want %q", res.FullOutput, want)
				}
			}
			view := h.store.View()
			if len(view) != 1 || view[0].Status != taskpkg.TaskOpen || view[0].Description != "existing" {
				t.Fatalf("invalid batch mutated tasks: %+v", view)
			}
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
	state := taskStateData(summary)
	if state.Total != 3 || state.Done != 1 || state.Cancelled != 1 || state.Remaining != 1 {
		t.Fatalf("taskStateData() = %+v, want total=3 done=1 cancelled=1 remaining=1", state)
	}
	updated := taskUpdatedData(summary, "owner", 7, 9)
	if updated.Total != 3 || updated.Done != 1 || updated.Cancelled != 1 || updated.Remaining != 1 {
		t.Fatalf("taskUpdatedData() = %+v, want total=3 done=1 cancelled=1 remaining=1", updated)
	}
}

func TestTaskTool_CancelledTerminalListUsesOutcomeSummary(t *testing.T) {
	t.Parallel()
	h := newTaskToolHarness(t, []taskpkg.TaskInput{{Description: "stop", Prompt: "stop"}})
	res := h.update(t, map[string]any{"id": 1, "status": "cancelled"})
	if res.IsError {
		t.Fatalf("cancel task: %s", res.FullOutput)
	}
	for _, want := range []string{
		"No actionable tasks remain.",
		"0 done, 1 cancelled, 0 remaining (1 total)",
	} {
		if !strings.Contains(res.FullOutput, want) {
			t.Errorf("terminal response = %q, want %q", res.FullOutput, want)
		}
	}
	if strings.Contains(res.FullOutput, "All tasks complete") {
		t.Fatalf("cancelled terminal response must not say all tasks complete: %q", res.FullOutput)
	}
}

// TestTaskTool_UpdateDependsOnSameCallAddRejected: an update's depends_on
// may not reference an ID this call's add would assign — the model cannot
// know it, and allowing it invites ID-guessing (the same reason update
// targets validate against the pre-add state).
func TestTaskTool_UpdateDependsOnSameCallAddRejected(t *testing.T) {
	t.Parallel()
	h := newTaskToolHarness(t, []taskpkg.TaskInput{{Description: "existing", Prompt: "p"}})
	res := h.call(t, map[string]any{
		"add": []any{map[string]any{
			"type": "implement", "description": "new", "prompt": "p",
		}},
		"update": []any{map[string]any{
			"id": 1, "depends_on": []any{2},
		}},
	})
	if !res.IsError {
		t.Fatalf("update depending on same-call add must be rejected, got: %s", res.FullOutput)
	}
	if !strings.Contains(res.FullOutput, "depends on unknown task 2") {
		t.Fatalf("error should name the unknown dep: %s", res.FullOutput)
	}
	if len(h.store.View()) != 1 {
		t.Fatal("rejected combined call must apply nothing (atomicity)")
	}
}

// TestTaskTool_AddReturnsAssignedIDs pins issue #6189: task_list(add=[...])
// reports the newly assigned task IDs in its output, and newly added tasks
// start in open status.
func TestTaskTool_AddReturnsAssignedIDs(t *testing.T) {
	t.Parallel()
	h := newTaskToolHarness(t, []taskpkg.TaskInput{{Description: "existing", Prompt: "p0"}})
	res := h.call(t, map[string]any{
		"add": []any{
			map[string]any{"type": "research", "description": "second task", "prompt": "do research"},
			map[string]any{"type": "fix", "description": "third task", "prompt": "fix issue"},
		},
	})
	if res.IsError {
		t.Fatalf("add call failed: %s", res.FullOutput)
	}
	for _, idToken := range []string{"#2", "#3"} {
		if !strings.Contains(res.FullOutput, idToken) {
			t.Fatalf("output missing assigned ID token %q: %q", idToken, res.FullOutput)
		}
	}
	tasks := h.store.View()
	if len(tasks) != 3 {
		t.Fatalf("expected 3 tasks, got %d", len(tasks))
	}
	if tasks[1].Status != taskpkg.TaskOpen || tasks[2].Status != taskpkg.TaskOpen {
		t.Fatalf("newly added tasks must start in open status: %+v", tasks)
	}
}

// TestTaskTool_AddAcceptsTitleAliasAndDefaultType pins issue #6189: task_list.add
// accepts "title" as an alias for "description" and defaults "type" to "implement".
func TestTaskTool_AddAcceptsTitleAliasAndDefaultType(t *testing.T) {
	t.Parallel()
	h := newTaskToolHarness(t, nil)
	res := h.call(t, map[string]any{
		"add": []any{
			map[string]any{"title": "step one", "prompt": "first prompt"},
		},
	})
	if res.IsError {
		t.Fatalf("add with title and default type failed: %s", res.FullOutput)
	}
	if !strings.Contains(res.FullOutput, "#1") {
		t.Fatalf("output missing assigned ID token #1: %q", res.FullOutput)
	}
	tasks := h.store.View()
	if len(tasks) != 1 {
		t.Fatalf("expected 1 task, got %d", len(tasks))
	}
	if tasks[0].Description != "step one" {
		t.Fatalf("task description = %q, want %q", tasks[0].Description, "step one")
	}
	if tasks[0].Type != taskpkg.TaskTypeImplement {
		t.Fatalf("task type = %q, want %q", tasks[0].Type, taskpkg.TaskTypeImplement)
	}
	if tasks[0].Status != taskpkg.TaskOpen {
		t.Fatalf("task status = %q, want open", tasks[0].Status)
	}
}

func TestTaskTool_AddNullTitleRejected(t *testing.T) {
	t.Parallel()
	h := newTaskToolHarness(t, nil)
	res := h.call(t, map[string]any{
		"add": []any{
			map[string]any{"title": nil, "prompt": "p"},
		},
	})
	if !res.IsError {
		t.Fatalf("add with null title must be rejected: %s", res.FullOutput)
	}
}

func TestTaskTool_AddMixedDefaultAndExplicitTypesDoesNotDuplicate(t *testing.T) {
	t.Parallel()
	h := newTaskToolHarness(t, nil)
	res := h.call(t, map[string]any{
		"add": []any{
			map[string]any{"description": "task A", "prompt": "pA"},
			map[string]any{"type": "verify", "description": "task B", "prompt": "pB"},
		},
	})
	if res.IsError {
		t.Fatalf("add call failed: %s", res.FullOutput)
	}
	tasks := h.store.View()
	if len(tasks) != 2 {
		t.Fatalf("len(tasks) = %d, want 2: %+v", len(tasks), tasks)
	}
	if tasks[0].Description != "task A" || tasks[0].Type != taskpkg.TaskTypeImplement {
		t.Fatalf("task 0 = %+v, want description=task A type=implement", tasks[0])
	}
	if tasks[1].Description != "task B" || tasks[1].Type != taskpkg.TaskTypeVerify {
		t.Fatalf("task 1 = %+v, want description=task B type=verify", tasks[1])
	}
}
