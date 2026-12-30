package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"primeradiant.com/evener/agent/events"
	taskpkg "primeradiant.com/evener/agent/task"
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
	if _, err := h.store.Update([]taskpkg.TaskUpdate{{ID: 1, Status: taskpkg.TaskDone}}); err != nil {
		t.Fatalf("complete task: %v", err)
	}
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
	if _, err := h.store.Update([]taskpkg.TaskUpdate{{ID: 1, Status: taskpkg.TaskInProgress}}); err != nil {
		t.Fatalf("seed current task: %v", err)
	}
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
