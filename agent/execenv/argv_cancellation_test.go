//go:build !windows

package execenv

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/internal/e2ecap"
)

// TestExecArgvCancellationTerminatesEntireProcessGroupNotJustLeader is the
// coverage a roborev review asked for after flagging that Argv previously
// built its *exec.Cmd via exec.CommandContext. CommandContext installs its
// own ctx-triggered kill (a single-process Process.Kill, no grace period),
// which races execPreparedCommand's own process-group SIGTERM->SIGKILL
// escalation for the very same ctx.Done() event: if CommandContext's
// internal kill closes the leader's Wait() first, execPreparedCommand's
// select picks the `done` branch instead of `ctx.Done()` and never calls
// Terminate()/Kill() on the group at all — leaving a leader-spawned child
// (a git hook, in production) running with nothing left to reap it. RunGit's
// direct-exec git calls (agent/execenv/rungit.go) go through this exact
// Argv/execPreparedCommand path, so this is the right level to pin the fix.
//
// The leader here is a shell script that backgrounds a heartbeat child (a
// loop appending a byte to heartbeatPath every 20ms via a plain `&` job, so
// it inherits the leader's process group rather than being setsid'd away)
// and then blocks. The test cancels the context once the heartbeat is
// confirmed running, then asserts the heartbeat child is gone — it died
// alongside the leader because the whole group was signaled, not just the
// leader.
func TestExecArgvCancellationTerminatesEntireProcessGroupNotJustLeader(t *testing.T) {
	if _, err := execLookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	e2ecap.RequireProcessInspect(t)
	dir := t.TempDir()
	heartbeat := filepath.Join(dir, "heartbeat")
	pidPath := filepath.Join(dir, "heartbeat.pid")
	script := fmt.Sprintf(`(while true; do printf x >> %q; sleep 0.02; done) & echo $! > %q; sleep 300`, heartbeat, pidPath)

	env := NewLocalExecutionEnvironment(dir)
	zeroGrace := 50 * time.Millisecond
	env.terminationGrace = &zeroGrace

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	var execErr error
	go func() {
		defer close(done)
		_, execErr = env.ExecArgv(ctx, "sh", []string{"-c", script}, 10_000, dir, nil)
	}()

	// Wait until the heartbeat child is writing and the leader has recorded
	// its pid before canceling: the pid write is the leader's next command
	// after the `&`, so the child's first byte can beat it under load, and a
	// cancel that wins that race would leave no pid to wait on.
	awaitRecordedBackgroundChild(t, heartbeat)

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("ExecArgv did not return after cancellation")
	}
	if !errors.Is(execErr, context.Canceled) {
		t.Fatalf("ExecArgv after cancellation = %v, want context.Canceled", execErr)
	}

	waitForBackgroundChildGone(t, pidPath)
}
