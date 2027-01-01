package agent

import (
	"bytes"
	"encoding/json"
	"errors"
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
	h := &taskToolHarness{store: store}
	h.register(t, beforeView, nil)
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
	h := &taskToolHarness{store: store}
	h.register(t, nil, afterReload)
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

	h := &taskToolHarness{store: store}
	h.register(t, nil, nil)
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
