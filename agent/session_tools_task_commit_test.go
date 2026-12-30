package agent

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/internal/tool"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/fuzz/fault"
)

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

	h := &taskToolHarness{store: store}
	h.register(t, nil, nil)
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

// Completing an unrelated task must leave the current task active. The store
// would refuse a second start and the tool would report a post-commit failure.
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
