//go:build unix

package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"primeradiant.com/evener/internal/testwait"
)

// The serve root writes its session's task store through the same
// load-modify-save seam the native session uses. A hub-process steering writer
// (evener/tasks/list add/update) is a different process over the same file, so
// the store's OS advisory lock must interlock both: a serve-root task_list
// mutation has to wait on a lock another process holds on the store's lock
// file.
//
// The lock file convention is the sidecar <stateDir>/tasks/<sessionID>.json.lock
// (see agent/task's cross-process lock tests). This test takes that lock
// exclusively from the test process, issues an add through the worker's MCP
// surface, and requires the call to stay unanswered while the lock is held,
// then to answer and persist once it is released. Today the serve writes do
// not join any cross-process lock, so the call answers while the lock is held.
const serveTaskStoreLockObservation = 500 * time.Millisecond

func TestServeACPMCPTaskMutationHonorsStoreLock(t *testing.T) {
	f, client, entry, session := bootMCPSurface(t, "mcp-task-surface")
	hold := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, hold.Turn)

	lockPath := filepath.Join(f.state, "tasks", entry.SessionID+".json.lock")
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		t.Fatalf("create the tasks directory: %v", err)
	}
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatalf("open the store lock file: %v", err)
	}
	if err := lockStoreFile(lockFile); err != nil {
		_ = lockFile.Close()
		t.Fatalf("take the store lock: %v", err)
	}
	held := true
	release := func() {
		if !held {
			return
		}
		held = false
		_ = unix.Flock(int(lockFile.Fd()), unix.LOCK_UN)
		_ = lockFile.Close()
	}
	t.Cleanup(release)

	type toolReply struct {
		raw   json.RawMessage
		class mcpReplyClass
		code  int
	}
	replies := make(chan toolReply, 1)
	go func() {
		raw, class, code := session.call(11, "tools/call", map[string]any{
			"name": "task_list",
			"arguments": map[string]any{
				"add": []any{map[string]any{
					"type":        "implement",
					"description": "wait for the store lock",
					"prompt":      "wait for the lock",
				}},
			},
		}, mcpHelperCallWait)
		replies <- toolReply{raw: raw, class: class, code: code}
	}()

	select {
	case reply := <-replies:
		t.Fatalf("a serve-root task_list mutation answered (class %q, code %d) while %s was held exclusively; the serve root's write must block on the store lock", reply.class, reply.code, lockPath)
	case <-time.After(serveTaskStoreLockObservation):
	}

	release()
	select {
	case reply := <-replies:
		if reply.class != mcpReplyResult {
			t.Fatalf("task_list after the store lock was released: class %q code %d, want a tool result", reply.class, reply.code)
		}
		var result mcpNotesToolResult
		if err := json.Unmarshal(reply.raw, &result); err != nil {
			t.Fatalf("task_list after release is not an MCP tool result: %v", err)
		}
		if result.IsError {
			t.Fatalf("task_list after release answered a tool error")
		}
		lines := decodeTaskState(t, result)
		if len(lines) != 1 || lines[0].Description != "wait for the store lock" {
			t.Fatalf("task_list after release lists %d task(s) %v, want the added task", len(lines), lines)
		}
	case <-time.After(testwait.Budget(t)):
		t.Fatalf("task_list did not complete after the store lock was released")
	}

	oracle := loadTaskStore(t, f.state, entry.SessionID)
	if len(oracle) != 1 || oracle[0].Description != "wait for the store lock" {
		t.Fatalf("durable task store holds %d task(s) %v, want the serve-root add", len(oracle), oracle)
	}
}

// lockStoreFile takes the store lock, waiting through EINTR.
func lockStoreFile(f *os.File) error {
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}
