package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/tool"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/fuzz/fault"
	"primeradiant.com/evener/llm"
)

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
	state := taskStateData(summary)
	if state.Total != 3 || state.Done != 1 || state.Cancelled != 1 || state.Remaining != 1 {
		t.Fatalf("taskStateData() = %+v, want total=3 done=1 cancelled=1 remaining=1", state)
	}
	updated := taskUpdatedData(summary, "owner", 7, 9)
	if updated.Total != 3 || updated.Done != 1 || updated.Cancelled != 1 || updated.Remaining != 1 {
		t.Fatalf("taskUpdatedData() = %+v, want total=3 done=1 cancelled=1 remaining=1", updated)
	}
}

func TestTaskUpdatedDataUsesFirstInProgressTask(t *testing.T) {
	t.Parallel()
	data := taskUpdatedData(taskpkg.Summarize([]taskpkg.Task{
		{ID: 1, Status: taskpkg.TaskDone},
		{ID: 2, Status: taskpkg.TaskInProgress, Description: "first current task"},
		{ID: 3, Status: taskpkg.TaskInProgress, Description: "later current task"},
	}), "owner-session", 7, 9)
	if data.Total != 3 || data.Done != 1 || data.Current == nil || data.Current.ID != 2 || data.Current.Description != "first current task" {
		t.Fatalf("taskUpdatedData() = %+v", data)
	}
	if data.TaskStoreOwnerSessionID != "owner-session" {
		t.Fatalf("taskUpdatedData() owner = %q, want owner-session", data.TaskStoreOwnerSessionID)
	}
	if data.TaskPublicationRevision != 9 {
		t.Fatalf("taskUpdatedData() revision = %d, want 9", data.TaskPublicationRevision)
	}
	if data.TaskPublicationEpoch != 7 {
		t.Fatalf("taskUpdatedData() epoch = %d, want 7", data.TaskPublicationEpoch)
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
