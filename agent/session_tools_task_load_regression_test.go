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
	"primeradiant.com/evener/agent/internal/tool"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/fuzz/fault"
)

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
