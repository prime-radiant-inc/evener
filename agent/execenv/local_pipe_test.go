package execenv

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/internal/e2ecap"
	"primeradiant.com/evener/internal/testwait"
)

// Not parallel: sets ANTHROPIC_API_KEY via t.Setenv to verify host secrets are stripped.
func TestSpawnPipeArgv_EnvAllowlistStripsHostSecrets(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX env binary test")
	}
	envBin, err := exec.LookPath("env")
	if err != nil {
		t.Fatalf("LookPath(env): %v", err)
	}
	const secretSentinel = "sk-ant-pipe-argv-secret-sentinel"
	t.Setenv("ANTHROPIC_API_KEY", secretSentinel)

	local := NewLocalExecutionEnvironment(t.TempDir())
	var executor PipeArgvExecutor = local

	cases := []struct {
		name        string
		env         []string
		wantContain string
	}{
		{"nil-allowlist", nil, ""},
		{"empty-allowlist", []string{}, ""},
		{"explicit-allowlist", []string{"CODE_MODE_TOKEN=allowlisted-value"}, "CODE_MODE_TOKEN=allowlisted-value"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			handle, err := executor.SpawnPipeArgv(context.Background(), envBin, nil, tc.env)
			if err != nil {
				t.Fatalf("SpawnPipeArgv: %v", err)
			}
			defer func() {
				_ = handle.Stdout.Close()
				_ = handle.Stderr.Close()
			}()
			_ = handle.Stdin.Close()
			out, err := io.ReadAll(handle.Stdout)
			if err != nil {
				t.Fatalf("read stdout: %v", err)
			}
			_, _ = io.Copy(io.Discard, handle.Stderr)
			code, err := handle.Wait()
			if err != nil || code != 0 {
				t.Fatalf("Wait() = (%d, %v), want (0, nil)", code, err)
			}
			text := string(out)
			if strings.Contains(text, "ANTHROPIC_API_KEY") || strings.Contains(text, secretSentinel) {
				t.Fatalf("host secret leaked into child env:\n%s", text)
			}
			if tc.wantContain == "" {
				if strings.TrimSpace(text) != "" {
					t.Fatalf("expected empty child env for %s, got:\n%s", tc.name, text)
				}
			} else if !strings.Contains(text, tc.wantContain) {
				t.Fatalf("expected %q in child env, got:\n%s", tc.wantContain, text)
			}
		})
	}
}

func TestSpawnPipeArgv_StdinStdoutStderrAndExitCode(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh test")
	}
	local := NewLocalExecutionEnvironment(t.TempDir())
	var executor PipeArgvExecutor = local

	handle, err := executor.SpawnPipeArgv(
		context.Background(),
		"/bin/sh",
		[]string{"-c", `read line; printf 'out:%s\n' "$line"; printf 'err:%s\n' "$line" >&2`},
		[]string{"PATH=/usr/bin:/bin"},
	)
	if err != nil {
		t.Fatalf("SpawnPipeArgv: %v", err)
	}
	defer func() {
		_ = handle.Stdout.Close()
		_ = handle.Stderr.Close()
	}()
	if handle.PID <= 0 {
		t.Fatalf("PID = %d, want > 0", handle.PID)
	}

	if _, err := io.WriteString(handle.Stdin, "echo-payload\n"); err != nil {
		t.Fatalf("write stdin: %v", err)
	}
	if err := handle.Stdin.Close(); err != nil {
		t.Fatalf("close stdin: %v", err)
	}

	stdoutBytes, err := io.ReadAll(handle.Stdout)
	if err != nil {
		t.Fatalf("read stdout: %v", err)
	}
	stderrBytes, err := io.ReadAll(handle.Stderr)
	if err != nil {
		t.Fatalf("read stderr: %v", err)
	}
	code, err := handle.Wait()
	if err != nil || code != 0 {
		t.Fatalf("Wait() = (%d, %v), want (0, nil)", code, err)
	}
	if string(stdoutBytes) != "out:echo-payload\n" {
		t.Errorf("stdout = %q, want %q", string(stdoutBytes), "out:echo-payload\n")
	}
	if string(stderrBytes) != "err:echo-payload\n" {
		t.Errorf("stderr = %q, want %q", string(stderrBytes), "err:echo-payload\n")
	}

	// Wait is idempotent when called a second time.
	code2, err2 := handle.Wait()
	if err2 != nil || code2 != 0 {
		t.Fatalf("second Wait() = (%d, %v), want (0, nil)", code2, err2)
	}
	// Kill after Wait must be a safe no-op (never signaling a potentially reused PID).
	handle.Kill()
	handle.Kill()

	// Non-zero exit code is surfaced cleanly.
	nzHandle, err := executor.SpawnPipeArgv(
		context.Background(),
		"/bin/sh",
		[]string{"-c", "exit 42"},
		[]string{"PATH=/usr/bin:/bin"},
	)
	if err != nil {
		t.Fatalf("SpawnPipeArgv(exit 42): %v", err)
	}
	_ = nzHandle.Stdin.Close()
	_, _ = io.Copy(io.Discard, nzHandle.Stdout)
	_, _ = io.Copy(io.Discard, nzHandle.Stderr)
	nzCode, nzErr := nzHandle.Wait()
	if nzErr != nil || nzCode != 42 {
		t.Fatalf("Wait(exit 42) = (%d, %v), want (42, nil)", nzCode, nzErr)
	}
	_ = nzHandle.Stdout.Close()
	_ = nzHandle.Stderr.Close()

	// Wait before draining stdout/stderr must leave buffered child output readable.
	t.Run("output remains readable after Wait returns", func(t *testing.T) {
		afterWait, err := executor.SpawnPipeArgv(
			context.Background(),
			"/bin/sh",
			[]string{"-c", `printf 'final-stdout\n'; printf 'final-stderr\n' >&2`},
			[]string{"PATH=/usr/bin:/bin"},
		)
		if err != nil {
			t.Fatalf("SpawnPipeArgv: %v", err)
		}
		defer func() {
			_ = afterWait.Stdout.Close()
			_ = afterWait.Stderr.Close()
		}()
		_ = afterWait.Stdin.Close()
		code, err := afterWait.Wait()
		if err != nil || code != 0 {
			t.Fatalf("Wait() = (%d, %v), want (0, nil)", code, err)
		}
		gotOut, err := io.ReadAll(afterWait.Stdout)
		if err != nil {
			t.Fatalf("read stdout after Wait: %v", err)
		}
		gotErr, err := io.ReadAll(afterWait.Stderr)
		if err != nil {
			t.Fatalf("read stderr after Wait: %v", err)
		}
		if string(gotOut) != "final-stdout\n" {
			t.Errorf("stdout after Wait = %q, want %q", string(gotOut), "final-stdout\n")
		}
		if string(gotErr) != "final-stderr\n" {
			t.Errorf("stderr after Wait = %q, want %q", string(gotErr), "final-stderr\n")
		}
	})
}

func spawnGrandchildSleep(ctx context.Context, t *testing.T, executor PipeArgvExecutor) (*PipeHandle, *bufio.Reader, int, string) {
	t.Helper()
	// Spawn a leader shell that starts a detached-stdio background grandchild in
	// the same process group, prints the grandchild PID, and waits. Killing only
	// the direct child would leave the grandchild alive; killing -PID reaps both.
	handle, err := executor.SpawnPipeArgv(
		ctx,
		"/bin/sh",
		[]string{"-c", `sleep 300 </dev/null >/dev/null 2>&1 & child=$!; printf '%d\n' "$child"; wait`},
		[]string{"PATH=/usr/bin:/bin"},
	)
	if err != nil {
		t.Fatalf("SpawnPipeArgv: %v", err)
	}
	t.Cleanup(func() {
		_ = handle.Stdout.Close()
		_ = handle.Stderr.Close()
	})

	reader := bufio.NewReader(handle.Stdout)
	line, err := reader.ReadString('\n')
	if err != nil {
		handle.Kill()
		_, _ = handle.Wait()
		t.Fatalf("read grandchild pid: %v", err)
	}
	childPIDStr := strings.TrimSpace(line)
	childPID, err := strconv.Atoi(childPIDStr)
	if err != nil || childPID <= 0 {
		handle.Kill()
		_, _ = handle.Wait()
		t.Fatalf("invalid grandchild pid %q: %v", childPIDStr, err)
	}
	t.Cleanup(func() {
		_ = exec.Command("/bin/sh", "-c", "kill -9 "+childPIDStr+" 2>/dev/null || true").Run()
	})
	return handle, reader, childPID, childPIDStr
}

// pipeChildRunning reports whether pid is still running. A killed grandchild
// reparented to an unreaping container PID 1 may remain a zombie, for which
// `kill -0` still succeeds; treat missing processes and zombies as terminated.
// pipeChildState reports whether ps can see the pid as a live non-zombie
// process. ps exits nonzero when its pid filter matches nothing, so that is
// a confirmed absence; any other failure (ps missing, a sandbox refusing
// inspection) is an inspection error the caller must not read as absence.
func pipeChildState(pid int) (bool, error) {
	out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		if _, ok := errors.AsType[*exec.ExitError](err); ok {
			return false, nil
		}
		return false, err
	}
	stat := strings.TrimSpace(string(out))
	return stat != "" && !strings.HasPrefix(stat, "Z"), nil
}

// pipeChildRunning reports whether the pid looks live; an inspection failure
// reads as not running.
func pipeChildRunning(pid int) bool {
	running, err := pipeChildState(pid)
	return err == nil && running
}

// waitForBackgroundChildGone polls the pid file a fixture's background
// command wrote until that process is gone (a zombie cannot write either), so
// a test asserting a background writer stopped waits for the writer's actual
// death rather than sleeping a fixed settle window.
func waitForBackgroundChildGone(t *testing.T, pidPath string) {
	t.Helper()
	var pid int
	testwait.UntilSeen(t, "background child to be gone", func() (bool, string) {
		if pid == 0 {
			raw, err := os.ReadFile(pidPath)
			if err != nil {
				return false, err.Error()
			}
			parsed, err := strconv.Atoi(strings.TrimSpace(string(raw)))
			if err != nil || parsed <= 0 {
				return false, "pid " + strconv.Quote(string(raw))
			}
			pid = parsed
		}
		running, inspectErr := pipeChildState(pid)
		if inspectErr != nil {
			return false, "ps inspection: " + inspectErr.Error()
		}
		if running {
			return false, "pid " + strconv.Itoa(pid) + " still running"
		}
		return true, ""
	})
}

// awaitRecordedBackgroundChild waits until the fixture's background child is
// writing its heartbeat and the leader has recorded the child's pid. The pid
// write is the leader's next command after the `&`, so under load the
// child's first heartbeat byte can appear before the leader has recorded
// anything; stopping or cancelling at that point would kill the leader
// before the pid file exists and leave waitForBackgroundChildGone nothing to
// wait on.
func awaitRecordedBackgroundChild(t *testing.T, heartbeat string) {
	t.Helper()
	testwait.Until(t, "the background child to be writing and recorded", func() bool {
		info, statErr := os.Stat(heartbeat)
		if statErr != nil || info.Size() == 0 {
			return false
		}
		raw, readErr := os.ReadFile(heartbeat + ".pid")
		if readErr != nil {
			return false
		}
		pid, parseErr := strconv.Atoi(strings.TrimSpace(string(raw)))
		return parseErr == nil && pid > 0
	})
}

func assertGrandchildReaped(t *testing.T, handle *PipeHandle, reader *bufio.Reader, childPID int, reason string) {
	t.Helper()
	_, _ = io.Copy(io.Discard, reader)
	_, _ = io.Copy(io.Discard, handle.Stderr)
	code, err := handle.Wait()
	if err != nil {
		t.Fatalf("Wait after %s: unexpected error %v", reason, err)
	}
	if code == 0 {
		t.Errorf("expected non-zero exit code after %s, got 0", reason)
	}
	testwait.Until(t, "grandchild process to exit after "+reason, func() bool {
		return !pipeChildRunning(childPID)
	})
}

func TestSpawnPipeArgv_KillTerminatesProcessGroup(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX process-group test")
	}
	e2ecap.RequireProcessInspect(t)

	local := NewLocalExecutionEnvironment(t.TempDir())
	var executor PipeArgvExecutor = local
	handle, reader, childPID, _ := spawnGrandchildSleep(context.Background(), t, executor)

	// Confirm grandchild is running before Kill().
	if !pipeChildRunning(childPID) {
		handle.Kill()
		_, _ = handle.Wait()
		t.Fatalf("expected grandchild %d to be alive before Kill", childPID)
	}

	handle.Kill()
	assertGrandchildReaped(t, handle, reader, childPID, "Kill")
}

func TestCleanupStopsAPipedProcess(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh test")
	}
	local := NewLocalExecutionEnvironment(t.TempDir())
	grace := time.Duration(0)
	local.terminationGrace = &grace
	handle, err := local.SpawnPipeArgv(context.Background(), "/bin/sh", []string{"-c", "trap '' TERM; echo READY; read line"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		handle.Kill()
		_, _ = handle.Wait()
		_ = handle.Stdin.Close()
		_ = handle.Stdout.Close()
		_ = handle.Stderr.Close()
	})
	if _, err := bufio.NewReader(handle.Stdout).ReadString('\n'); err != nil {
		t.Fatalf("read the ready line: %v", err)
	}

	local.Cleanup()

	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		_, _ = handle.Wait()
	}()
	testwait.Receive(t, "the piped process to stop", stopped)
}

// Cleanup asks a piped process to stop, and kills it only once the grace ends.
// Cleanup runs on a fake clock, which stands still while the test reads from the
// child: however slow the child is, the grace can't end before it has answered.
func TestCleanupLetsAPipedProcessStopItself(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh test")
	}
	local := NewLocalExecutionEnvironment(t.TempDir())
	// The stop request goes to cat too, but the shell can swallow it while it is
	// still starting cat, which then runs on until the kill. So cat holds no stdout,
	// whose end tells the test that the shell is done.
	handle, err := local.SpawnPipeArgv(context.Background(), "/bin/sh",
		[]string{"-c", "exec 3<&0; trap 'echo STOPPED; exit 7' TERM; cat <&3 >/dev/null & echo READY; wait"},
		[]string{"PATH=" + os.Getenv("PATH")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		handle.Kill()
		_, _ = handle.Wait()
		_ = handle.Stdin.Close()
		_ = handle.Stdout.Close()
		_ = handle.Stderr.Close()
	})
	// A child that is never asked would block the read below for good.
	giveUp := time.AfterFunc(testwait.Budget(t), handle.Kill)
	defer giveUp.Stop()
	stdout := bufio.NewReader(handle.Stdout)
	if line, err := stdout.ReadString('\n'); err != nil || line != "READY\n" {
		t.Fatalf("first output = %q, %v, want the ready line", line, err)
	}

	synctest.Test(t, func(t *testing.T) {
		cleaned := make(chan struct{})
		go func() {
			defer close(cleaned)
			local.Cleanup()
		}()
		rest, err := io.ReadAll(stdout)
		if err != nil || string(rest) != "STOPPED\n" {
			t.Errorf("output after Cleanup = %q, %v, want the child's answer to the stop request", rest, err)
		}
		<-cleaned
	})

	// Waited for only now, so the child's process id is still its own when
	// Cleanup sends the kill.
	if code, err := handle.Wait(); err != nil || code != 7 {
		t.Errorf("Wait = (%d, %v), want the child's own exit code 7", code, err)
	}
}

func TestSpawnPipeArgv_CancelledContext(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh test")
	}

	t.Run("pre-cancelled", func(t *testing.T) {
		t.Parallel()
		local := NewLocalExecutionEnvironment(t.TempDir())
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		handle, err := local.SpawnPipeArgv(ctx, "/bin/sh", []string{"-c", "echo should-not-run"}, nil)
		if !errors.Is(err, context.Canceled) {
			if handle != nil {
				handle.Kill()
				_, _ = handle.Wait()
			}
			t.Fatalf("SpawnPipeArgv(canceled) = (%v, %v), want context.Canceled", handle, err)
		}
	})

	t.Run("cancelled-while-running", func(t *testing.T) {
		t.Parallel()
		e2ecap.RequireProcessInspect(t)
		local := NewLocalExecutionEnvironment(t.TempDir())
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		handle, reader, childPID, _ := spawnGrandchildSleep(ctx, t, local)
		cancel()
		assertGrandchildReaped(t, handle, reader, childPID, "context cancellation")
	})
}

func TestSpawnPipeArgv_WaitReapsSurvivingProcessGroupMembers(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX process-group test")
	}
	e2ecap.RequireProcessInspect(t)

	local := NewLocalExecutionEnvironment(t.TempDir())
	// Launcher backgrounds a detached-stdio grandchild and exits 0 cleanly.
	// Wait() must reap the surviving process-group member while preserving exit code 0.
	handle, err := local.SpawnPipeArgv(
		context.Background(),
		"/bin/sh",
		[]string{"-c", `sleep 300 </dev/null >/dev/null 2>&1 & printf '%d\n' "$!"`},
		[]string{"PATH=/usr/bin:/bin"},
	)
	if err != nil {
		t.Fatalf("SpawnPipeArgv: %v", err)
	}
	defer func() {
		_ = handle.Stdout.Close()
		_ = handle.Stderr.Close()
	}()
	stdoutBytes, err := io.ReadAll(handle.Stdout)
	if err != nil {
		handle.Kill()
		_, _ = handle.Wait()
		t.Fatalf("read stdout: %v", err)
	}
	_, _ = io.Copy(io.Discard, handle.Stderr)
	childPIDStr := strings.TrimSpace(string(stdoutBytes))
	childPID, err := strconv.Atoi(childPIDStr)
	if err != nil || childPID <= 0 {
		handle.Kill()
		_, _ = handle.Wait()
		t.Fatalf("invalid grandchild pid %q: %v", childPIDStr, err)
	}
	t.Cleanup(func() {
		_ = exec.Command("/bin/sh", "-c", "kill -9 "+childPIDStr+" 2>/dev/null || true").Run()
	})

	code, err := handle.Wait()
	if err != nil || code != 0 {
		t.Fatalf("Wait() = (%d, %v), want (0, nil)", code, err)
	}
	// Calling Kill() after Wait() must remain harmless.
	handle.Kill()

	testwait.Until(t, "surviving grandchild in process group to be reaped by Wait()", func() bool {
		return !pipeChildRunning(childPID)
	})
}
