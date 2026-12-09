//go:build unix

package task

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"primeradiant.com/evener/internal/testwait"
)

// The store's in-process writer seam (taskFileWriters) cannot serialize a
// writer in another process: the hub's evener/tasks/list steering writer and a
// serve root's task writes are separate processes over the same file. The
// contract these tests pin is one OS advisory lock per task file, taken
// exclusively for the whole load-modify-save cycle so those cycles interlock.
//
// The convention is a sidecar beside the task store:
// <stateDir>/tasks/<sessionID>.json.lock. The data file keeps its atomic
// rename save; the sidecar carries only the flock.
//
// The blocking leg uses a real second process (the test binary re-executed as
// a helper). The parent holds the lock and watches the helper, which signals
// it is about to load the store: a completed write while the lock is held is
// the failure, and a writer still running at the end of the bound is the
// contract holding.

const (
	taskStoreLockHelperDirEnv     = "EVENER_TEST_TASK_STORE_LOCK_DIR"
	taskStoreLockHelperSessionEnv = "EVENER_TEST_TASK_STORE_LOCK_SESSION"
	taskStoreLockHelperReadyEnv   = "EVENER_TEST_TASK_STORE_LOCK_READY"
)

// storeLockObservation is how long the parent watches a write that must not
// finish while it holds the lock. The helper's own append is milliseconds of
// work, so a writer that finishes during this bound finished without honoring
// the lock.
const storeLockObservation = 500 * time.Millisecond

// taskStoreLockPath is the lock file every process writer of one session's
// task store must join.
func taskStoreLockPath(stateDir, sessionID string) string {
	return filepath.Join(stateDir, "tasks", sessionID+".json.lock")
}

// TestTaskStoreLockHelperWriter is the second process in the two tests below.
// It is a no-op in an ordinary test run.
func TestTaskStoreLockHelperWriter(t *testing.T) {
	dir := os.Getenv(taskStoreLockHelperDirEnv)
	if dir == "" {
		t.Skip("helper process only")
	}
	sessionID := os.Getenv(taskStoreLockHelperSessionEnv)
	readyPath := os.Getenv(taskStoreLockHelperReadyEnv)
	if sessionID == "" || readyPath == "" {
		t.Fatal("task store lock helper is missing its session or ready marker")
	}
	if err := os.WriteFile(readyPath, []byte("ready"), 0o644); err != nil {
		t.Fatalf("write the helper ready marker: %v", err)
	}
	store := NewTaskStore(dir, sessionID)
	if err := store.Load(); err != nil {
		t.Fatalf("helper load the task store: %v", err)
	}
	if _, err := store.Append([]TaskInput{{
		Type:        TaskTypeImplement,
		Description: "cross-process writer task",
		Prompt:      "write from another process",
	}}); err != nil {
		t.Fatalf("helper append the task: %v", err)
	}
}

// TestTaskStoreCrossProcessWriterHonorsStoreLock pins the cross-process
// interlock: a writer in another process must not finish a task-store mutation
// while this process holds the store's lock file exclusively. It must block,
// then finish once the lock is released, and its task must be durable.
func TestTaskStoreCrossProcessWriterHonorsStoreLock(t *testing.T) {
	dir := t.TempDir()
	const sessionID = "cross-process-lock"
	lockPath := taskStoreLockPath(dir, sessionID)
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		t.Fatalf("create the tasks directory: %v", err)
	}
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatalf("open the store lock file: %v", err)
	}
	if err := lockExclusive(lockFile); err != nil {
		_ = lockFile.Close()
		t.Fatalf("take the store lock: %v", err)
	}
	release := sync.OnceFunc(func() {
		_ = unix.Flock(int(lockFile.Fd()), unix.LOCK_UN)
		_ = lockFile.Close()
	})
	t.Cleanup(release)

	helper := startTaskStoreLockHelper(t, dir, sessionID)
	testwait.Until(t, "the second-process writer to reach its store mutation", func() bool {
		_, err := os.Stat(helper.readyPath)
		return err == nil
	})

	select {
	case <-helper.done:
		t.Fatalf("a task-store writer in another process completed (exit %v) while %s was held exclusively; the writer must block on the store lock", helper.err(), lockPath)
	case <-time.After(storeLockObservation):
	}

	release()
	select {
	case <-helper.done:
		if err := helper.err(); err != nil {
			t.Fatalf("the second-process writer failed after the store lock was released: %v\n%s", err, helper.output())
		}
	case <-time.After(testwait.Budget(t)):
		t.Fatalf("the second-process writer did not complete after the store lock was released")
	}

	oracle := NewTaskStore(dir, sessionID)
	if err := oracle.Load(); err != nil {
		t.Fatalf("load the durable task store: %v", err)
	}
	tasks := oracle.View()
	if len(tasks) != 1 || tasks[0].Description != "cross-process writer task" {
		t.Fatalf("durable task store holds %d task(s) %v, want the second-process writer's task", len(tasks), tasks)
	}
}

// TestTaskStoreMutationKeepsCrossProcessSave pins the freshness half of the
// cross-process contract: a writer in another process saves through its own
// store instance, so this process's writer generation cannot see that save.
// A store that has already loaded must refresh under the file lock before it
// stages its own mutation, or its save silently drops the other process's
// task.
func TestTaskStoreMutationKeepsCrossProcessSave(t *testing.T) {
	dir := t.TempDir()
	const sessionID = "cross-process-freshness"
	parent := NewTaskStore(dir, sessionID)
	if err := parent.Load(); err != nil {
		t.Fatalf("parent load the task store: %v", err)
	}
	if _, err := parent.Append([]TaskInput{{
		Type:        TaskTypeImplement,
		Description: "parent task",
		Prompt:      "write from the parent",
	}}); err != nil {
		t.Fatalf("parent append its task: %v", err)
	}

	helper := startTaskStoreLockHelper(t, dir, sessionID)
	select {
	case <-helper.done:
		if err := helper.err(); err != nil {
			t.Fatalf("second-process writer failed: %v\n%s", err, helper.output())
		}
	case <-time.After(testwait.Budget(t)):
		t.Fatalf("second-process writer did not complete")
	}

	if _, err := parent.Append([]TaskInput{{
		Type:        TaskTypeVerify,
		Description: "parent second task",
		Prompt:      "write from the parent again",
	}}); err != nil {
		t.Fatalf("parent append after the second-process save: %v", err)
	}

	oracle := NewTaskStore(dir, sessionID)
	if err := oracle.Load(); err != nil {
		t.Fatalf("load the durable task store: %v", err)
	}
	var wantParent, wantHelper int
	for _, task := range oracle.View() {
		switch task.Description {
		case "parent task", "parent second task":
			wantParent++
		case "cross-process writer task":
			wantHelper++
		}
	}
	if wantParent != 2 || wantHelper != 1 {
		t.Fatalf("durable task store holds parent=%d helper=%d task(s), want parent=2 helper=1: %v", wantParent, wantHelper, oracle.View())
	}
}

// TestTaskStoreStampSurvivesMaskedRewrite pins the stamp's inode dimension: a
// same-length rewrite that restores the file's modification time moves neither
// the size nor the mtime the stamp tracks, so only the new inode tells a
// loaded store to refresh before it stages — without it, the store silently
// stages over the rewrite.
func TestTaskStoreStampSurvivesMaskedRewrite(t *testing.T) {
	dir := t.TempDir()
	const sessionID = "stamp-masked-rewrite"
	store := NewTaskStore(dir, sessionID)
	if err := store.Load(); err != nil {
		t.Fatalf("load the task store: %v", err)
	}
	if _, err := store.Append([]TaskInput{{Type: TaskTypeImplement, Description: "masked AAAA rewrite", Prompt: "p"}}); err != nil {
		t.Fatalf("seed the task: %v", err)
	}
	path := filepath.Join(dir, "tasks", sessionID+".json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	// A second writer saves a same-length rewrite and restores the recorded
	// modification time, leaving every dimension but the inode unchanged.
	masked := bytes.ReplaceAll(before, []byte("AAAA"), []byte("BBBB"))
	if len(masked) != len(before) || bytes.Equal(masked, before) {
		t.Fatalf("the masked rewrite must be same-length and different")
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, masked, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}

	if _, err := store.Append([]TaskInput{{Type: TaskTypeVerify, Description: "after the rewrite", Prompt: "p"}}); err != nil {
		t.Fatalf("append after the masked rewrite: %v", err)
	}

	oracle := NewTaskStore(dir, sessionID)
	if err := oracle.Load(); err != nil {
		t.Fatal(err)
	}
	var maskedSeen, appended int
	for _, task := range oracle.View() {
		switch task.Description {
		case "masked BBBB rewrite":
			maskedSeen++
		case "after the rewrite":
			appended++
		}
	}
	if maskedSeen != 1 || appended != 1 {
		t.Fatalf("durable store = masked=%d appended=%d, want both: %v", maskedSeen, appended, oracle.View())
	}
}

// TestTaskStoreWriterCreatesStoreLockFile pins the lock-file convention the
// cross-process contract implies: an uncontended writer still creates the
// store's sidecar lock file, and today's behavior is otherwise unchanged (the
// append completes immediately and persists).
func TestTaskStoreWriterCreatesStoreLockFile(t *testing.T) {
	dir := t.TempDir()
	const sessionID = "lock-file-convention"
	store := NewTaskStore(dir, sessionID)
	if err := store.Load(); err != nil {
		t.Fatalf("load the task store: %v", err)
	}
	if _, err := store.Append([]TaskInput{{
		Type:        TaskTypeImplement,
		Description: "uncontended writer task",
		Prompt:      "write without contention",
	}}); err != nil {
		t.Fatalf("uncontended append: %v", err)
	}
	lockPath := taskStoreLockPath(dir, sessionID)
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("the task-store writer did not create its lock file %s: %v; every process writer must serialize on it", lockPath, err)
	}
	oracle := NewTaskStore(dir, sessionID)
	if err := oracle.Load(); err != nil {
		t.Fatalf("load the durable task store: %v", err)
	}
	if tasks := oracle.View(); len(tasks) != 1 || tasks[0].Description != "uncontended writer task" {
		t.Fatalf("durable task store holds %v, want the uncontended writer's task", tasks)
	}
}

// TestTaskStoreCrossProcessWriterWithoutContentionCompletes is the control for
// the interlock: with no one holding the lock, a writer in another process
// completes promptly and persists. Today's uncontended behavior is unchanged;
// this pin must keep passing once the lock exists.
func TestTaskStoreCrossProcessWriterWithoutContentionCompletes(t *testing.T) {
	dir := t.TempDir()
	const sessionID = "uncontended-cross-process"
	helper := startTaskStoreLockHelper(t, dir, sessionID)
	testwait.Until(t, "the second-process writer to reach its store mutation", func() bool {
		_, err := os.Stat(helper.readyPath)
		return err == nil
	})
	select {
	case <-helper.done:
		if err := helper.err(); err != nil {
			t.Fatalf("uncontended second-process writer failed: %v\n%s", err, helper.output())
		}
	case <-time.After(testwait.Budget(t)):
		t.Fatalf("uncontended second-process writer did not complete")
	}
	oracle := NewTaskStore(dir, sessionID)
	if err := oracle.Load(); err != nil {
		t.Fatalf("load the durable task store: %v", err)
	}
	if tasks := oracle.View(); len(tasks) != 1 || tasks[0].Description != "cross-process writer task" {
		t.Fatalf("durable task store holds %v, want the uncontended writer's task", tasks)
	}
}

// lockExclusive takes the store lock, waiting through EINTR.
func lockExclusive(f *os.File) error {
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}

// taskStoreLockHelper is one re-executed test binary writing a task from a
// second process.
type taskStoreLockHelper struct {
	cmd       *exec.Cmd
	readyPath string
	out       bytes.Buffer
	done      chan struct{}
	waitOnce  sync.Once
	waitErr   error
}

func startTaskStoreLockHelper(t *testing.T, dir, sessionID string) *taskStoreLockHelper {
	t.Helper()
	readyPath := filepath.Join(t.TempDir(), "ready")
	cmd := exec.Command(os.Args[0], "-test.run=^TestTaskStoreLockHelperWriter$")
	cmd.Env = append(os.Environ(),
		taskStoreLockHelperDirEnv+"="+dir,
		taskStoreLockHelperSessionEnv+"="+sessionID,
		taskStoreLockHelperReadyEnv+"="+readyPath,
	)
	helper := &taskStoreLockHelper{
		cmd:       cmd,
		readyPath: readyPath,
		done:      make(chan struct{}),
	}
	cmd.Stdout = &helper.out
	cmd.Stderr = &helper.out
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the second-process writer: %v", err)
	}
	go func() {
		helper.waitOnce.Do(func() { helper.waitErr = cmd.Wait() })
		close(helper.done)
	}()
	t.Cleanup(func() {
		select {
		case <-helper.done:
		default:
			_ = cmd.Process.Kill()
			<-helper.done
		}
	})
	return helper
}

func (h *taskStoreLockHelper) err() error {
	<-h.done // the channel is closed by the waiter; reading it is a barrier
	return h.waitErr
}

func (h *taskStoreLockHelper) output() string { return h.out.String() }
