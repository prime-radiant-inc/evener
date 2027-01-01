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
