//go:build linux || darwin

package execenv

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"primeradiant.com/evener/internal/e2ecap"
	"primeradiant.com/evener/internal/testwait"
)

// The two tests below pin issue #5468: a background child that redirects its
// own output holds no inherited output pipe, so the pipe cannot be the
// teardown trigger, and a child that ignores SIGTERM cannot be ended by the
// group SIGTERM a stop sends first. Before the group reap at the streamed
// command's end, such a child survived both the job's stop and the job's
// natural completion — reparented to pid 1, still in the job's process group,
// holding whatever resources it had (an orphaned `go run` server held its
// listening port for hours).
//
// Not parallel: each test signals and reaps a real process group.

// redirectingHeartbeatScript backgrounds a child that appends a byte to
// heartbeat every 20ms and records its pid in heartbeat+".pid". The child
// redirects its own stdout and stderr (so it holds no inherited output pipe)
// and ignores SIGTERM (so only a group SIGKILL can end it): if it is alive
// after the job ended, no teardown reached it.
func redirectingHeartbeatScript(heartbeat string) string {
	return fmt.Sprintf(
		"(trap '' TERM; while true; do printf x >> %q; sleep 0.02; done) >/dev/null 2>&1 & echo $! > %q;",
		heartbeat, heartbeat+".pid")
}

func reapStreamTestEnv(t *testing.T, dir string) *LocalExecutionEnvironment {
	t.Helper()
	env := NewLocalExecutionEnvironment(dir)
	zeroGrace := 50 * time.Millisecond
	env.terminationGrace = &zeroGrace
	return env
}

// TestStreamCommandStopReapsRedirectingBackgroundChild stops a streamed job
// whose background child redirects its own output and ignores SIGTERM, then
// asserts the child does not survive the job's end. The stop signals the
// group with SIGTERM, which the leader dies from at once: before the fix the
// SIGKILL escalation was abandoned the moment the leader was reaped, the
// closed output pipe signaled nothing, and the child kept running.
func TestStreamCommandStopReapsRedirectingBackgroundChild(t *testing.T) {
	if _, err := execLookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	e2ecap.RequireProcessInspect(t)
	dir := t.TempDir()
	heartbeat := filepath.Join(dir, "heartbeat")
	script := redirectingHeartbeatScript(heartbeat) + " sleep 30"

	env := reapStreamTestEnv(t, dir)
	handle, err := env.StreamCommand(context.Background(), script, dir, nil, io.Discard)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-handle.Pid, syscall.SIGKILL) })

	awaitRecordedBackgroundChild(t, heartbeat)

	handle.Signal()

	waitDone := make(chan struct{})
	go func() {
		_, _ = handle.Wait()
		close(waitDone)
	}()
	select {
	case <-waitDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not return after Signal")
	}

	waitForBackgroundChildGone(t, heartbeat+".pid")
}

// TestStreamCommandWaitReapsRedirectingBackgroundChildAfterLeaderExit lets
// the job's leader exit on its own — the leader gates its exit on the child's
// first heartbeat byte, so the child is provably running when Wait returns —
// and asserts the child does not survive the job's end. Before the fix the
// closed output pipe signaled nothing on this path either, and the child kept
// running with the job completed.
func TestStreamCommandWaitReapsRedirectingBackgroundChildAfterLeaderExit(t *testing.T) {
	if _, err := execLookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	e2ecap.RequireProcessInspect(t)
	dir := t.TempDir()
	heartbeat := filepath.Join(dir, "heartbeat")
	script := redirectingHeartbeatScript(heartbeat) +
		fmt.Sprintf(" while [ ! -s %q ]; do sleep 0.01; done; exit 0", heartbeat)

	env := reapStreamTestEnv(t, dir)
	handle, err := env.StreamCommand(context.Background(), script, dir, nil, io.Discard)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-handle.Pid, syscall.SIGKILL) })

	waitDone := make(chan struct{})
	go func() {
		_, _ = handle.Wait()
		close(waitDone)
	}()
	select {
	case <-waitDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not return after the leader exited")
	}

	waitForBackgroundChildGone(t, heartbeat+".pid")
}

// TestStreamCommandWaitReturnsWithSetsidPipeHolder proves that a descendant
// calling setsid (escaping the command's process group, such as a service
// daemon like `mailman start` or `su`) while still holding inherited stdout/
// stderr pipes cannot deadlock StreamCommand.Wait. waitForStreamPipeClose must
// keep the pipe in non-blocking netpoller mode so forceCloseOutput's Close()
// immediately wakes the blocked io.Copy reader.
func TestStreamCommandWaitReturnsWithSetsidPipeHolder(t *testing.T) {
	if _, err := execLookPath("setsid"); err != nil {
		t.Skip("setsid not available")
	}
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "daemon.pid")
	script := fmt.Sprintf(
		"printf 'before-daemon\\n'; setsid sh -c 'echo $$ > %q; sleep 0.2; printf \"after-leader-exit\\n\"; exec sleep 60' & while [ ! -s %q ]; do sleep 0.01; done; exit 0",
		pidFile, pidFile,
	)

	var out bytes.Buffer
	env := reapStreamTestEnv(t, dir)
	handle, err := env.StreamCommand(context.Background(), script, dir, nil, &out)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-handle.Pid, syscall.SIGKILL)
		if raw, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 0 {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})

	type waitOutcome struct {
		code int
		err  error
	}
	waitDone := make(chan waitOutcome, 1)
	go func() {
		code, err := handle.Wait()
		waitDone <- waitOutcome{code: code, err: err}
	}()

	// The leader exits only once the descendant runs, and starting programs
	// takes as long as the host needs. The bound is for what Wait does after
	// the leader is reaped, when only the descendant holds the pipe.
	testwait.Until(t, "the leader to be reaped", func() bool {
		return syscall.Kill(handle.Pid, 0) == syscall.ESRCH
	})
	select {
	case res := <-waitDone:
		if res.err != nil {
			t.Fatalf("Wait returned error: %v", res.err)
		}
		if res.code != 0 {
			t.Fatalf("Wait exit code = %d, want 0", res.code)
		}
		if !strings.Contains(out.String(), "before-daemon") {
			t.Fatalf("captured output %q missing before-daemon", out.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Wait deadlocked with setsid descendant holding output pipe open")
	}
}

// A command that ignores SIGTERM is ended by the SIGKILL that follows the grace
// period, and not before it.
func TestExecCommand_SIGTERM_ThenSIGKILL_Escalation(t *testing.T) {
	root := t.TempDir()
	env := NewLocalExecutionEnvironment(root)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := env.ExecCommand(ctx, "trap '' TERM; echo $$ > trapped; sleep 300", 300_000, "", nil)
		done <- err
	}()
	var group int
	testwait.Until(t, "the command to ignore SIGTERM", func() bool {
		data, _ := os.ReadFile(filepath.Join(root, "trapped"))
		group, _ = strconv.Atoi(strings.TrimSpace(string(data)))
		return group > 0
	})
	t.Cleanup(func() { _ = syscall.Kill(-group, syscall.SIGKILL) })
	start := time.Now()
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled command reported success")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("SIGKILL never ended the command")
	}
	if elapsed := time.Since(start); elapsed < terminateGrace {
		t.Fatalf("command ended after %s, before the %s grace period", elapsed, terminateGrace)
	}
	// ExecCommand returns after a bounded wait even if the command survives.
	testwait.Until(t, "the command's process group to be gone", func() bool {
		return syscall.Kill(-group, 0) == syscall.ESRCH
	})
}

func TestWaitForStreamPipeCloseObservesWriterLifetime(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = reader.Close()
		_ = writer.Close()
	})

	closed, canSignal, err := waitForStreamPipeClose(reader, 0)
	if err != nil {
		t.Fatal(err)
	}
	if closed || !canSignal {
		t.Fatalf("open pipe = (closed %v, can signal %v), want (false, true)", closed, canSignal)
	}

	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	closed, canSignal, err = waitForStreamPipeClose(reader, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !closed || !canSignal {
		t.Fatalf("closed pipe = (closed %v, can signal %v), want (true, true)", closed, canSignal)
	}
}

func TestWaitForStreamPipeCloseRetriesInterruptedPoll(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = reader.Close()
		_ = writer.Close()
	})

	var timeouts []int
	poll := func(fds []unix.PollFd, timeout int) (int, error) {
		timeouts = append(timeouts, timeout)
		if len(timeouts) == 1 {
			return 0, unix.EINTR
		}
		fds[0].Revents = unix.POLLHUP
		return 1, nil
	}
	closed, canSignal, err := waitForStreamPipeCloseWithPoll(reader, 0, poll)
	if err != nil {
		t.Fatal(err)
	}
	if !closed || !canSignal {
		t.Fatalf("retried poll = (closed %v, can signal %v), want (true, true)", closed, canSignal)
	}
	if len(timeouts) != 2 || timeouts[0] != 0 || timeouts[1] != 0 {
		t.Fatalf("poll timeouts = %v, want two nonblocking observations", timeouts)
	}
}
