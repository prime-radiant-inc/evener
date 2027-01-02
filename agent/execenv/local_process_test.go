package execenv

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent/sandbox"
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

func TestLocalExecutionEnvironmentImplementsDetachedExecutor(t *testing.T) {
	var _ DetachedExecutor = (*LocalExecutionEnvironment)(nil)
	var _ DetachSupportReporter = (*LocalExecutionEnvironment)(nil)
}

// TestDetachSupportedMatchesDetachCommandsRefusal pins the capability a caller
// reads BEFORE launching anything — the answer a model is given about whether
// mode:"detached" is worth trying — against the refusal DetachCommand actually
// makes. A sandbox wrapper is the case that matters: it is present on every
// --sandbox run, and advertising detach there sends the model at a call that
// only ever returns ErrDetachUnsupported.
func TestDetachSupportedMatchesDetachCommandsRefusal(t *testing.T) {
	platformSupports := runtime.GOOS == "linux" || runtime.GOOS == "darwin"

	plain := NewLocalExecutionEnvironment(t.TempDir())
	if got := plain.DetachSupported(); got != platformSupports {
		t.Fatalf("DetachSupported() = %v on an unwrapped environment, want %v", got, platformSupports)
	}

	wrapped := NewLocalExecutionEnvironment(t.TempDir())
	wrapped.Wrapper = &sandbox.Wrapper{}
	if wrapped.DetachSupported() {
		t.Fatal("DetachSupported() = true with a sandbox wrapper provisioned, but DetachCommand refuses there")
	}
	if _, err := wrapped.DetachCommand(context.Background(), "true", "", nil); !errors.Is(err, ErrDetachUnsupported) {
		t.Fatalf("DetachCommand under a wrapper = %v, want ErrDetachUnsupported; the reported capability and the refusal have drifted", err)
	}
}

func TestDetachCommandRejectsCancelledContextBeforeStart(t *testing.T) {
	env := NewLocalExecutionEnvironment(t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got, err := env.DetachCommand(ctx, "true", "", nil)
	if !errors.Is(err, context.Canceled) || got.PID != 0 {
		t.Fatalf("DetachCommand = (%+v, %v), want zero/context.Canceled", got, err)
	}
}

func TestDetachedProcessSysProcAttrReportsPlatformSupport(t *testing.T) {
	attr, ok := detachedProcessSysProcAttr()
	wantOK := runtime.GOOS == "linux" || runtime.GOOS == "darwin"
	if ok != wantOK {
		t.Fatalf("detachedProcessSysProcAttr support = %v, want %v", ok, wantOK)
	}
	if ok && attr == nil {
		t.Fatal("detachedProcessSysProcAttr reported support with nil attributes")
	}
	if !ok && attr != nil {
		t.Fatalf("detachedProcessSysProcAttr = %#v on unsupported platform, want nil", attr)
	}
}

func TestDetachCommandRejectsSandboxWrapperBeforeStart(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("detached execution is unsupported on this platform")
	}

	root := t.TempDir()
	markerPath := filepath.Join(root, "started")
	env := NewLocalExecutionEnvironment(root)
	env.Wrapper = &sandbox.Wrapper{}
	command := "printf started > " + strconv.Quote(markerPath)

	got, err := env.DetachCommand(context.Background(), command, "", nil)
	if !errors.Is(err, ErrDetachUnsupported) || got.PID != 0 {
		t.Fatalf("DetachCommand = (%+v, %v), want zero/ErrDetachUnsupported", got, err)
	}
	if _, statErr := os.Stat(markerPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("detached command started before wrapper refusal: %v", statErr)
	}
}

func TestDetachCommandConfiguresDisownedProcess(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("detached execution is unsupported on this platform")
	}

	root := t.TempDir()
	workingDir := filepath.Join(root, "work")
	if err := os.Mkdir(workingDir, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	binDir := filepath.Join(root, "bin")
	if err := os.Mkdir(binDir, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	shellPath := filepath.Join(binDir, "fixture-shell")
	if err := os.WriteFile(shellPath, []byte("fixture"), 0o755); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	waitCalled := make(chan struct{}, 1)
	command := &detachedRecordingCommand{
		args:       []string{"fixture-shell", "-c", "serve"},
		pid:        4242,
		waitCalled: waitCalled,
	}
	env := NewLocalExecutionEnvironment(root)
	env.commandFactory = detachedRecordingCommandFactory{command: command}

	got, err := env.DetachCommand(context.Background(), "serve", "work", map[string]string{"PATH": binDir})
	if err != nil {
		t.Fatalf("DetachCommand: %v", err)
	}
	if got.PID != command.pid || command.startCalls != 1 {
		t.Fatalf("DetachCommand = %+v, start calls = %d, want PID %d and one start", got, command.startCalls, command.pid)
	}
	if command.config.Dir != workingDir {
		t.Fatalf("runtime dir = %q, want %q", command.config.Dir, workingDir)
	}
	if command.config.ExecutablePath != shellPath {
		t.Fatalf("runtime executable = %q, want %q", command.config.ExecutablePath, shellPath)
	}
	if command.config.Wrapper != nil {
		t.Fatalf("runtime wrapper = %v, want nil", command.config.Wrapper)
	}
	wantSysProcAttr, _ := detachedProcessSysProcAttr()
	if !reflect.DeepEqual(command.config.SysProcAttr, wantSysProcAttr) {
		t.Fatalf("runtime SysProcAttr = %#v, want %#v", command.config.SysProcAttr, wantSysProcAttr)
	}
	nullDevice, ok := command.config.Stdout.(*os.File)
	if !ok || nullDevice.Name() != os.DevNull {
		t.Fatalf("runtime stdout = %#v, want %s file", command.config.Stdout, os.DevNull)
	}
	if command.config.Stdin != nullDevice || command.config.Stderr != nullDevice {
		t.Fatalf("runtime streams stdin=%v stdout=%v stderr=%v, want one null-device file", command.config.Stdin, command.config.Stdout, command.config.Stderr)
	}
	if _, err := nullDevice.Stat(); err == nil {
		t.Fatal("parent null-device descriptor remains open after detached launch")
	}
	if _, tracked := env.runningPIDs.Load(got.PID); tracked {
		t.Fatalf("detached PID %d was enrolled in cleanup tracking", got.PID)
	}
	testwait.Receive(t, "the detached command to be reaped asynchronously", waitCalled)
}

func TestDetachCommandStartFailureReturnsZeroAndClosesStreams(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("detached execution is unsupported on this platform")
	}

	startErr := errors.New("start failed")
	command := &detachedRecordingCommand{
		args:       []string{"/fixture/shell", "-c", "serve"},
		startErr:   startErr,
		waitCalled: make(chan struct{}, 1),
	}
	env := NewLocalExecutionEnvironment(t.TempDir())
	env.commandFactory = detachedRecordingCommandFactory{command: command}

	got, err := env.DetachCommand(context.Background(), "serve", "", nil)
	if !errors.Is(err, startErr) || got.PID != 0 {
		t.Fatalf("DetachCommand = (%+v, %v), want zero/start error", got, err)
	}
	nullDevice, ok := command.config.Stdout.(*os.File)
	if !ok {
		t.Fatalf("runtime stdout = %#v, want null-device file", command.config.Stdout)
	}
	if _, err := nullDevice.Stat(); err == nil {
		t.Fatal("parent null-device descriptor remains open after start failure")
	}
	select {
	case <-command.waitCalled:
		t.Fatal("Wait called after command failed to start")
	default:
	}
}

// Not parallel: worldTempForTest and SetWorldTempBasesForTesting replace the
// process-wide provisioning candidates. The launcher fake records the real
// DetachCommand environment without starting a long-lived process.
func TestDetachCommandTmpDirFallback(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("detached execution is unsupported on this platform")
	}
	requireSessionTmpPlatform(t)
	for _, tc := range []struct {
		name      string
		temp      bool
		confined  bool
		inherited bool
		callerTmp bool
	}{
		{name: "temp", temp: true, inherited: true},
		{name: "temp_when_confined", temp: true, confined: true, inherited: true},
		{name: "inherited", inherited: true},
		{name: "confined_inherited", confined: true, inherited: true},
		{name: "absent"},
		{name: "caller_tmpdir", inherited: true, callerTmp: true},
		{name: "confined_caller_tmpdir", confined: true, inherited: true, callerTmp: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.temp {
				worldTempForTest(t)
			} else {
				t.Cleanup(sandbox.SetWorldTempBasesForTesting(nil))
			}
			root := t.TempDir()
			venvBin := filepath.Join(root, ".venv", "bin")
			mkdirAll(t, venvBin)
			inheritedTmp := t.TempDir()
			inherited := []string{"PATH=/inherited/bin", "KEEP=unchanged", "OVERRIDE=parent", "API_KEY=filtered", "EVENER_SCRATCH_DIR=/parent/scratch"}
			if tc.inherited {
				inherited = append(inherited, "TMPDIR="+inheritedTmp)
			}
			env := NewLocalExecutionEnvironment(root)
			t.Cleanup(env.Cleanup)
			env.inheritedEnv = func() []string { return inherited }
			env.LoginPATH = "/login/bin"
			if tc.confined {
				env.Sandbox = &sandbox.ResolvedPolicy{Mode: sandbox.ModeOff, WriteBlocked: true}
			}
			command := &detachedRecordingCommand{args: []string{"/fixture/shell"}, pid: 4242}
			env.commandFactory = detachedRecordingCommandFactory{command: command}
			extra := map[string]string{"PATH": "/caller/bin", "OVERRIDE": "caller"}
			if tc.callerTmp {
				extra["TMPDIR"] = t.TempDir()
			}
			receipt, err := env.DetachCommand(context.Background(), "serve", "", extra)
			if err != nil {
				t.Fatal(err)
			}
			// A tripwire only; Done owns completion.
			testwait.Receive(t, "the detached command to be reaped", receipt.Done)
			if receipt.PID != 4242 || command.startCalls != 1 {
				t.Fatalf("receipt = %+v, starts = %d", receipt, command.startCalls)
			}
			want := map[string]string{"PATH": venvBin + string(os.PathListSeparator) + "/caller/bin", "KEEP": "unchanged", "OVERRIDE": "caller"}
			if tc.temp {
				if len(env.tmps) == 0 {
					t.Fatal("temp directory was not provisioned")
				}
				want["TMPDIR"] = env.tmps[0].Dir
			} else {
				if !env.tmpFailed || len(env.tmps) != 0 {
					t.Fatal("fixture did not force actual temp provisioning failure")
				}
				if tc.callerTmp {
					want["TMPDIR"] = extra["TMPDIR"]
				} else if tc.inherited {
					want["TMPDIR"] = inheritedTmp
				}
			}
			if env.SessionScratchDir() == "" {
				t.Fatal("fixture must provision scratch to exercise its removal")
			}
			got := envToMap(command.config.Env)
			if !reflect.DeepEqual(got, want) || len(command.config.Env) != len(want) {
				t.Fatalf("detached env = %v (%d entries), want %v (%d entries)", got, len(command.config.Env), want, len(want))
			}
		})
	}
}

func TestDetachCommandSurvivesCleanup(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("detached execution is unsupported on this platform")
	}

	root := t.TempDir()
	pidPath := filepath.Join(root, "pid")
	releasePath := filepath.Join(root, "release")
	donePath := filepath.Join(root, "done")
	command := fmt.Sprintf(
		"printf detached-stdout; printf detached-stderr >&2; printf '%%s' $$ > %s; while test ! -e %s; do sleep 0.01; done; printf done > %s",
		strconv.Quote(pidPath), strconv.Quote(releasePath), strconv.Quote(donePath),
	)
	env := NewLocalExecutionEnvironment(root)

	got, err := env.DetachCommand(context.Background(), command, "", nil)
	if err != nil {
		t.Fatalf("DetachCommand: %v", err)
	}
	released := false
	t.Cleanup(func() {
		if released || !t.Failed() || got.PID <= 0 {
			return
		}
		if process, findErr := os.FindProcess(got.PID); findErr == nil {
			_ = process.Kill()
		}
	})

	pidData := awaitFileContent(t, pidPath)
	launchedPID, err := strconv.Atoi(string(pidData))
	if err != nil {
		t.Fatalf("parse launched PID %q: %v", pidData, err)
	}
	if got.PID <= 0 || got.PID != launchedPID {
		t.Fatalf("DetachCommand PID = %d, launched shell PID = %d", got.PID, launchedPID)
	}
	if _, tracked := env.runningPIDs.Load(got.PID); tracked {
		t.Fatalf("detached PID %d was enrolled in cleanup tracking", got.PID)
	}

	env.Cleanup()
	if _, tracked := env.runningPIDs.Load(got.PID); tracked {
		t.Fatalf("detached PID %d entered cleanup tracking", got.PID)
	}
	if err := os.WriteFile(releasePath, nil, 0o600); err != nil {
		t.Fatalf("release detached command: %v", err)
	}
	released = true
	doneData := awaitFileContent(t, donePath)
	if string(doneData) != "done" {
		t.Fatalf("completion file = %q, want done", doneData)
	}
}

// A detached command keeps its temp directory after its session ends, and the
// resumed session takes one of its own, so ending that one leaves the first.
func TestResumeKeepsDetachedTemp(t *testing.T) {
	requireSessionTmpPlatform(t)
	world := worldTempForTest(t)
	base, root := t.TempDir(), t.TempDir()
	session := func() *LocalExecutionEnvironment {
		env := NewLocalExecutionEnvironment(root)
		env.sandboxTmpBase = base
		env.SetScratchIdentity("ROOT", "ROOT")
		return env
	}
	first := session()
	if !first.DetachSupported() {
		t.Skip("detach unsupported here")
	}
	// The command writes into its temp directory, then waits to be released.
	out, release := filepath.Join(t.TempDir(), "tmpdir"), filepath.Join(t.TempDir(), "release")
	started, err := first.DetachCommand(context.Background(), fmt.Sprintf(
		`: > "$TMPDIR/kept" && printf %%s "$TMPDIR" > %[1]s.part && mv %[1]s.part %[1]s; n=0; while test ! -e %[2]s && test $n -lt 3000; do sleep 0.01; n=$((n+1)); done`,
		strconv.Quote(out), strconv.Quote(release)), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.WriteFile(release, nil, 0o600)
		testwait.Receive(t, "the detached command to exit", started.Done)
	})
	detached := string(awaitFileContent(t, out))
	if err := first.EndSessionScratch(); err != nil {
		t.Fatalf("EndSessionScratch: %v", err)
	}

	resumed := session()
	t.Cleanup(func() { _ = resumed.DisposeSessionScratch() })
	if _, err := resumed.ExecCommand(context.Background(), `: > "$TMPDIR/own"`, 10000, "", nil); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(world)
	if err != nil {
		t.Fatal(err)
	}
	own := filepath.Join(sandbox.UserTempDir(resolved), "tmp", "ROOT-2")
	if _, err := os.Stat(filepath.Join(own, "own")); err != nil {
		t.Errorf("the resumed session did not get a temp directory of its own: %v", err)
	}
	if err := resumed.EndSessionScratch(); err != nil {
		t.Fatalf("EndSessionScratch: %v", err)
	}
	if _, err := os.Lstat(own); !os.IsNotExist(err) {
		t.Errorf("the resumed session's temp directory survived its end: %v", err)
	}
	if _, err := os.Stat(filepath.Join(detached, "kept")); err != nil {
		t.Errorf("the detached command's temp directory is gone: %v", err)
	}
}

// awaitFileContent waits until path holds a value and returns it. An empty file
// is not one yet: the shells these tests start truncate before they write.
func awaitFileContent(t *testing.T, path string) []byte {
	t.Helper()
	var data []byte
	testwait.Until(t, "content in "+filepath.Base(path), func() bool {
		data, _ = os.ReadFile(path)
		return len(data) > 0
	})
	return data
}

type detachedRecordingCommandFactory struct {
	command *detachedRecordingCommand
}

func (f detachedRecordingCommandFactory) Shell(string) commandRuntime { return f.command }

func (f detachedRecordingCommandFactory) Argv(string, ...string) commandRuntime { return f.command }

type detachedRecordingCommand struct {
	inertCommandRuntime
	args       []string
	pid        int
	startErr   error
	waitCalled chan struct{}
	config     commandRuntimeConfig
	startCalls int
}

func (c *detachedRecordingCommand) Args() []string { return c.args }

func (c *detachedRecordingCommand) Configure(config commandRuntimeConfig) { c.config = config }

func (c *detachedRecordingCommand) Start() error {
	c.startCalls++
	return c.startErr
}

func (c *detachedRecordingCommand) Wait() error {
	if c.waitCalled != nil {
		select {
		case c.waitCalled <- struct{}{}:
		default:
		}
	}
	return nil
}

func (c *detachedRecordingCommand) PID() int { return c.pid }

func TestOutputCaptureCapRidesSandboxInvocationGrant(t *testing.T) {
	t.Parallel()
	small := 4096
	env := &LocalExecutionEnvironment{
		RootDir:          t.TempDir(),
		Sandbox:          &sandbox.ResolvedPolicy{Mode: sandbox.ModeWorkspaceWrite},
		outputCaptureCap: &small,
	}
	granted, ok := env.WithSandboxInvocationGrant("/granted/path", "/granted/path").(*LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("WithSandboxInvocationGrant returned %T, want *LocalExecutionEnvironment", granted)
	}
	if got := granted.outputCaptureCapBytes(); got != small {
		t.Fatalf("granted clone capture cap = %d, want the parent's %d", got, small)
	}
}

// cappedTestEnv returns an environment whose buffered-command capture cap is
// capBytes, the injectable seam production code reads per command.
func cappedTestEnv(t *testing.T, root string, capBytes int) *LocalExecutionEnvironment {
	t.Helper()
	env := NewLocalExecutionEnvironment(root)
	env.outputCaptureCap = &capBytes
	return env
}

// TestOutputCaptureCapSeamDefaultsAndRidesWorkingDirectory pins the seam
// contract and its WithWorkingDirectory propagation, which main landed (via
// #4621) without a test: the production default is 8MiB, a set seam overrides
// it, a non-positive seam falls back, and the re-rooting clone carries it.
func TestOutputCaptureCapSeamDefaultsAndRidesWorkingDirectory(t *testing.T) {
	t.Parallel()
	env := NewLocalExecutionEnvironment(t.TempDir())
	if got := env.outputCaptureCapBytes(); got != maxCapturedOutputBytes {
		t.Fatalf("default capture cap = %d, want the %d-byte production default", got, maxCapturedOutputBytes)
	}
	small := 4096
	env.outputCaptureCap = &small
	if got := env.outputCaptureCapBytes(); got != small {
		t.Fatalf("capture cap = %d, want the seam's %d", got, small)
	}
	for _, invalid := range []int{0, -1} {
		env.outputCaptureCap = &invalid
		if got := env.outputCaptureCapBytes(); got != maxCapturedOutputBytes {
			t.Fatalf("capture cap for seam %d = %d, want the production default", invalid, got)
		}
	}
	env.outputCaptureCap = &small
	child := env.WithWorkingDirectory(t.TempDir())
	if got := child.outputCaptureCapBytes(); got != small {
		t.Fatalf("re-rooted child capture cap = %d, want the parent's %d", got, small)
	}
}

// endlessWriterRuntime is the scripted stand-in for a firehose command that
// never exits on its own: Start floods the captured stdout with more than the
// cap in one deterministic in-process write — no dependence on how fast a real
// writer fills the pipe, the flake `yes` brought to loaded runners — and Wait
// blocks until the runtime is signalled, the way a real endless writer runs
// until the timeout kills it.
type endlessWriterRuntime struct {
	inertCommandRuntime
	config     commandRuntimeConfig
	terminated chan struct{}
	stop       sync.Once
}

func newEndlessWriterRuntime() *endlessWriterRuntime {
	return &endlessWriterRuntime{terminated: make(chan struct{})}
}

func (c *endlessWriterRuntime) Args() []string                        { return []string{"endless-writer"} }
func (c *endlessWriterRuntime) Configure(config commandRuntimeConfig) { c.config = config }
func (c *endlessWriterRuntime) Start() error {
	_, _ = c.config.Stdout.Write(bytes.Repeat([]byte("ENDLESS-WRITE-"), 200_000)) // ~2.8MiB, far past any test cap
	return nil
}
func (c *endlessWriterRuntime) Wait() error {
	<-c.terminated
	return nil
}
func (c *endlessWriterRuntime) Terminate() {
	c.stop.Do(func() { close(c.terminated) })
}
func (c *endlessWriterRuntime) Kill() { c.Terminate() }

// endlessWriterFactory routes both command shapes to the endless writer.
type endlessWriterFactory struct{}

func (endlessWriterFactory) Shell(string) commandRuntime { return newEndlessWriterRuntime() }
func (endlessWriterFactory) Argv(string, ...string) commandRuntime {
	return newEndlessWriterRuntime()
}

// TestExecArgv_InfiniteOutputStaysBoundedUntilTheTimeoutKillsIt is the scripted
// replacement for the parked branch's real-`yes` version: it proves the capture
// stays bounded and flagged while an endless writer runs past the 100ms timeout,
// with no dependence on writer speed. Main has no timeout-with-cap test.
func TestExecArgv_InfiniteOutputStaysBoundedUntilTheTimeoutKillsIt(t *testing.T) {
	const capBytes = 64 * 1024
	env := cappedTestEnv(t, t.TempDir(), capBytes)
	env.commandFactory = endlessWriterFactory{}

	start := time.Now()
	res, err := env.ExecArgv(context.Background(), "endless-writer", nil, 100, "", nil)
	dur := time.Since(start)

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
	if !res.TimedOut || res.ExitCode != 124 {
		t.Fatalf("res = %+v, want the timeout kill (timed_out, exit 124)", res)
	}
	if dur > 3*time.Second {
		t.Fatalf("timeout handling took %s, want the 100ms timeout plus teardown", dur)
	}
	if !res.StdoutTruncated {
		t.Fatalf("stdout capture is %d bytes without the truncated flag, want the cap to have tripped", len(res.Stdout))
	}
	if len(res.Stdout) > capBytes+64 {
		t.Fatalf("stdout capture is %d bytes, want at most the %d-byte cap plus the marker", len(res.Stdout), capBytes)
	}
	if !strings.HasPrefix(res.Stdout, "ENDLESS-WRITE-") {
		t.Fatalf("stdout capture lost the head of the stream; starts with %q", res.Stdout[:min(len(res.Stdout), 16)])
	}
}

// TestExecCommand_CapsStderrIndependentlyOfStdout pins the per-stream bound main
// does not test: a stdout-only command keeps an exact stdout while a stderr
// firehose is capped and flagged on its own.
func TestExecCommand_CapsStderrIndependentlyOfStdout(t *testing.T) {
	if _, err := execLookPath("head"); err != nil {
		t.Skip("head not available")
	}
	const capBytes = 64 * 1024
	const firehose = 67108864 // 64MiB, far past the cap
	env := cappedTestEnv(t, t.TempDir(), capBytes)

	res, err := env.ExecCommand(context.Background(),
		"printf %s 'OUT-ONLY'; head -c "+strconv.Itoa(firehose)+" /dev/zero 1>&2",
		10_000, "", nil)
	if err != nil {
		t.Fatalf("ExecCommand: %v (res=%+v)", err, res)
	}
	if res.Stdout != "OUT-ONLY" {
		t.Fatalf("stdout = %q, want the untouched %d-byte stream", res.Stdout, len("OUT-ONLY"))
	}
	if res.StdoutTruncated {
		t.Fatal("stdout was reported truncated, want the untouched stream")
	}
	if !res.StderrTruncated {
		t.Fatalf("stderr capture of a %d-byte stream reports untruncated", firehose)
	}
	if len(res.Stderr) <= capBytes || len(res.Stderr) > capBytes+64 {
		t.Fatalf("stderr capture is %d bytes, want the %d-byte cap plus a bounded marker between the windows", len(res.Stderr), capBytes)
	}
}

// TestExecCommand_UnderCapPassesThroughWhole pins the end-to-end under-cap path
// main does not test: a command whose output fits the cap reaches the caller
// byte for byte and reports untruncated.
func TestExecCommand_UnderCapPassesThroughWhole(t *testing.T) {
	if _, err := execLookPath("head"); err != nil {
		t.Skip("head not available")
	}
	const capBytes = 256 * 1024
	const headMark = "U-HEAD-9k"
	const tailMark = "-U-TAIL4z"
	nullLen := 200_000
	env := cappedTestEnv(t, t.TempDir(), capBytes)

	res, err := env.ExecCommand(context.Background(),
		"printf %s '"+headMark+"'; head -c "+strconv.Itoa(nullLen)+" /dev/zero; printf %s '"+tailMark+"'",
		10_000, "", nil)
	if err != nil {
		t.Fatalf("ExecCommand: %v (res=%+v)", err, res)
	}
	want := headMark + strings.Repeat("\x00", nullLen) + tailMark
	if res.Stdout != want {
		t.Fatalf("under-cap capture is %d bytes, want the exact %d-byte stream byte for byte", len(res.Stdout), len(want))
	}
	if res.StdoutTruncated {
		t.Fatalf("under-cap capture of %d bytes at cap %d reports truncated", len(want), capBytes)
	}
	if res.TimedOut || res.ExitCode != 0 {
		t.Fatalf("command did not complete on its own: %+v", res)
	}
}

// TestBufferedCommandCaptureIsBounded pins the exec-side half of the single
// capture sink: a buffered command whose stdout runs past the cap keeps its
// head and tail around an omission marker and reports StdoutTruncated, so an
// output firehose cannot grow the capture with the stream (#4557). The rg arm
// consumes exactly this flag to discard a corrupted capture.
func TestBufferedCommandCaptureIsBounded(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	content := strings.Repeat("A", 20000-19) + "\nTAIL-MARKER-12345\n"
	flood := filepath.Join(dir, "flood.bin")
	writeTestFile(t, flood, content)
	script := filepath.Join(dir, "flood")
	writeExecFixture(t, script, "#!/bin/sh\nexec cat "+shellQuotePath(flood)+"\n")

	capBytes := 4096
	env := NewLocalExecutionEnvironment(dir)
	defer env.Cleanup()
	env.outputCaptureCap = &capBytes
	res, err := env.ExecArgv(context.Background(), script, nil, 10_000, dir, nil)
	if err != nil {
		t.Fatalf("ExecArgv: %v", err)
	}
	if !res.StdoutTruncated {
		t.Fatalf("stdout of %d bytes under a %d-byte cap reported untruncated", len(content), capBytes)
	}
	if len(res.Stdout) > capBytes+len(fmt.Sprintf(outputOmissionMarker, 0))+16 {
		t.Fatalf("capped stdout = %d bytes, want at most the %d-byte cap plus the marker", len(res.Stdout), capBytes)
	}
	if !strings.Contains(res.Stdout, "bytes omitted") {
		t.Fatalf("capped stdout = %q, want an omission marker", res.Stdout)
	}
	if !strings.HasSuffix(res.Stdout, "TAIL-MARKER-12345\n") {
		t.Fatalf("capped stdout lost the tail; ends with %q", lastChars(res.Stdout, 32))
	}
	if res.StderrTruncated {
		t.Fatal("stderr reported truncated on an empty stream")
	}
}

// lastChars is a bounded tail for failure messages.
func lastChars(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

// probeOutputFixture writes an executable standing in for a login shell or an
// uname that floods probeOutputCaptureCap's worth of output and then prints
// the short line the probe exists to extract. The flood is bounded (well under
// a MiB), not the 512MiB a hostile rc file could emit: enough to trip the probe
// cap the fix installs, cheap enough for the default suite. It is line-oriented
// — whole lines, like a real rc-chain banner — so the line the probe extracts
// is a line of its own rather than glued to a mid-line cut.
func probeOutputFixture(t *testing.T, path, finalLine string, floodLines int) {
	t.Helper()
	script := "#!/bin/sh\n"
	if floodLines > 0 {
		script += "yes 'FLOOD-FILLER-LINE-0000000000000000000000' | head -n " + strconv.Itoa(floodLines) + "\n"
	}
	script += "printf '%s\\n' '" + finalLine + "'\n"
	writeExecFixture(t, path, script)
}

// resolveLoginShellPATH is the string-only form these capture tests use. The
// production API is LoginShellPATHProbe, which keeps a failed probe distinct
// from an empty answer; this wrapper stays in tests because production has no
// caller that wants the error discarded.
func resolveLoginShellPATH() string {
	answer, _ := resolveLoginShellPATHProbe()
	return answer
}

func probeOutputFixtureGuards(t *testing.T) {
	t.Helper()
	for _, tool := range []string{"sh", "yes", "head"} {
		if _, err := execLookPath(tool); err != nil {
			t.Skip(tool + " not available")
		}
	}
}

// TestLoginShellPATHOutputCapturesBounded reproduces #4557's class on the
// login-shell probe: cmd.Output() captured the rc chain's emissions unbounded
// (a 512MiB rc emission measured 2576MiB peak RSS while returning 13 bytes),
// and the probe's 2s timeout bounds time, not memory — at session launch, on
// the user's real login shell. The capture must stay bounded while the probe
// still extracts the short PATH line it exists for.
func TestLoginShellPATHOutputCapturesBounded(t *testing.T) {
	probeOutputFixtureGuards(t)
	const pathLine = "/probe-cap/bin:/usr/local/bin:/usr/bin:/bin"
	const floodLines = 4000 // 4000 × 41-byte lines ≈ 160KiB, far past the 64KiB probe cap
	fixture := filepath.Join(t.TempDir(), "flood-shell")
	probeOutputFixture(t, fixture, pathLine, floodLines)

	capture, err := loginShellPATHOutput(5*time.Second, fixture, "-lc", "echo $PATH")
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if !capture.truncated {
		t.Fatalf("a %d-line flood did not report truncation", floodLines)
	}
	if len(capture.view) > probeOutputCaptureCap+64 {
		t.Fatalf("probe captured %d bytes of a %d-line flood, want at most the %d-byte probe cap plus the marker", len(capture.view), floodLines, probeOutputCaptureCap)
	}
	if !strings.Contains(string(capture.view), "bytes omitted") {
		t.Fatalf("probe capture of a %d-line flood lacks the omission marker", floodLines)
	}
	if !strings.HasSuffix(string(capture.view), pathLine+"\n") {
		t.Fatalf("probe capture lost the PATH line; ends with %q", probeTailForPrint(capture.view))
	}

	t.Setenv("SHELL", fixture)
	if got := resolveLoginShellPATH(); got != pathLine {
		t.Fatalf("resolveLoginShellPATH() = %q, want the PATH line %q to survive the flood", got, pathLine)
	}
}

// TestOSVersionOutputCapturesBounded pins the same bound on the OS probe: its
// output is one short line, but the capture was the same unbounded
// cmd.Output() shape, and the cap must not change what the probe returns for
// the short emission it actually expects.
func TestOSVersionOutputCapturesBounded(t *testing.T) {
	probeOutputFixtureGuards(t)
	const versionLine = "FakeOS 9.9-probe #1 SMP PREEMPT"
	const floodLines = 4000
	dir := t.TempDir()
	floodFixture := filepath.Join(dir, "flood-uname")
	probeOutputFixture(t, floodFixture, versionLine, floodLines)
	shortFixture := filepath.Join(dir, "short-uname")
	probeOutputFixture(t, shortFixture, versionLine, 0)

	capture, err := osVersionOutput(context.Background(), floodFixture, "-rs")
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if !capture.truncated {
		t.Fatalf("a %d-line flood did not report truncation", floodLines)
	}
	if len(capture.view) > probeOutputCaptureCap+64 {
		t.Fatalf("probe captured %d bytes of a %d-line flood, want at most the %d-byte probe cap plus the marker", len(capture.view), floodLines, probeOutputCaptureCap)
	}
	if !strings.Contains(string(capture.view), "bytes omitted") {
		t.Fatalf("probe capture of a %d-line flood lacks the omission marker", floodLines)
	}
	if !strings.HasSuffix(string(capture.view), versionLine+"\n") {
		t.Fatalf("probe capture lost the version line; ends with %q", probeTailForPrint(capture.view))
	}

	capture, err = osVersionOutput(context.Background(), shortFixture, "-rs")
	if err != nil {
		t.Fatalf("short probe: %v", err)
	}
	if capture.truncated {
		t.Fatalf("short probe reported truncation on a %d-byte emission", len(capture.view))
	}
	if string(capture.view) != versionLine+"\n" {
		t.Fatalf("short probe capture = %q, want the exact %d-byte emission", string(capture.view), len(versionLine)+1)
	}
}

// probeTailForPrint returns the last few bytes of a capture for a failure
// message.
func probeTailForPrint(out []byte) string {
	return string(out[max(0, len(out)-40):])
}

// TestLoginShellPATHRefusesCutFragment pins the round-2 finding: when the
// capture truncated and the real PATH line is longer than the retained tail
// window, lastNonEmptyLine sees only the line's suffix with no newline before
// it. The resolver must refuse that fragment rather than cache a truncated
// PATH (directories silently vanish; the first entry can even become relative).
// The refusal reuses the existing empty-return path, which means "fall back to
// the inherited PATH".
func TestLoginShellPATHRefusesCutFragment(t *testing.T) {
	probeLongTailGuards(t)
	const floodLines = 4000
	fixture := filepath.Join(t.TempDir(), "flood-longtail-shell")
	probeLongTailFixture(t, fixture, floodLines)
	t.Setenv("SHELL", fixture)
	if got := resolveLoginShellPATH(); got != "" {
		t.Fatalf("resolveLoginShellPATH() = %q (%d bytes), want the cut fragment refused as \"\"", probeTailForPrint([]byte(got)), len(got))
	}
}

// probeLongTailFixture floods past the probe cap and then emits one line longer
// than the retained tail window, so the window holds only that line's suffix
// with no newline before it — the cut-fragment shape both probes must refuse.
func probeLongTailFixture(t *testing.T, path string, floodLines int) {
	t.Helper()
	script := "#!/bin/sh\n" +
		"yes 'FLOOD-FILLER-LINE-0000000000000000000000' | head -n " + strconv.Itoa(floodLines) + "\n" +
		"printf '%s\\n' \"$(head -c " + strconv.Itoa(probeOutputCaptureCap) + " /dev/zero | tr '\\0' 'x')\"\n"
	writeExecFixture(t, path, script)
}

// TestLoginShellPATHUnderCapIsByteExact keeps the under-cap path unchanged: a
// short answer is not truncated, reaches the resolver whole, and is returned
// byte for byte.
func TestLoginShellPATHUnderCapIsByteExact(t *testing.T) {
	probeOutputFixtureGuards(t)
	const pathLine = "/probe-cap/bin:/usr/local/bin:/usr/bin:/bin"
	fixture := filepath.Join(t.TempDir(), "short-shell")
	probeOutputFixture(t, fixture, pathLine, 0)

	capture, err := loginShellPATHOutput(5*time.Second, fixture, "-lc", "echo $PATH")
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if capture.truncated {
		t.Fatalf("short probe reported truncation on a %d-byte emission", len(capture.view))
	}
	if string(capture.view) != pathLine+"\n" {
		t.Fatalf("short probe capture = %q, want the exact %d-byte emission", string(capture.view), len(pathLine)+1)
	}
	t.Setenv("SHELL", fixture)
	if got := resolveLoginShellPATH(); got != pathLine {
		t.Fatalf("resolveLoginShellPATH() = %q, want the exact PATH line %q", got, pathLine)
	}
}

// TestOSVersionRefusesCutFragment applies the same guard to the OS probe's
// consumer: a banner line longer than the retained tail window reaches the
// consumer as a fragment and must be refused (the caller then falls back to the
// GOOS/GOARCH default) rather than returned as the version.
func TestOSVersionRefusesCutFragment(t *testing.T) {
	probeLongTailGuards(t)
	fixture := filepath.Join(t.TempDir(), "flood-longtail-uname")
	probeLongTailFixture(t, fixture, 4000)

	capture, err := osVersionOutput(context.Background(), fixture, "-rs")
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if !capture.truncated {
		t.Fatalf("a long-tail flood did not report truncation")
	}
	if version, ok := probeTrustedAnswer(capture); ok {
		t.Fatalf("cut fragment of %d bytes trusted as version %q, want it refused", len(capture.tail), probeTailForPrint([]byte(version)))
	}
}

// TestOSVersionTruncatedButCompleteStillAccepted pins the other half: when the
// truncation did not cut the answer's start — the normal version line is a
// later line of the retained tail window — the answer is trusted exactly as
// before, for both a truncated and an untruncated capture.
func TestOSVersionTruncatedButCompleteStillAccepted(t *testing.T) {
	probeOutputFixtureGuards(t)
	const versionLine = "FakeOS 9.9-probe #1 SMP PREEMPT"
	dir := t.TempDir()
	floodFixture := filepath.Join(dir, "flood-uname")
	probeOutputFixture(t, floodFixture, versionLine, 4000)
	shortFixture := filepath.Join(dir, "short-uname")
	probeOutputFixture(t, shortFixture, versionLine, 0)

	capture, err := osVersionOutput(context.Background(), floodFixture, "-rs")
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	version, ok := probeTrustedAnswer(capture)
	if !ok || version != versionLine {
		t.Fatalf("truncated-but-complete answer = %q (ok=%v), want %q", version, ok, versionLine)
	}

	capture, err = osVersionOutput(context.Background(), shortFixture, "-rs")
	if err != nil {
		t.Fatalf("short probe: %v", err)
	}
	version, ok = probeTrustedAnswer(capture)
	if !ok || version != versionLine {
		t.Fatalf("under-cap answer = %q (ok=%v), want %q", version, ok, versionLine)
	}
}

// probeLongTailGuards skips when the long-tail fixture's tools are unavailable.
func probeLongTailGuards(t *testing.T) {
	t.Helper()
	for _, tool := range []string{"sh", "yes", "head", "tr"} {
		if _, err := execLookPath(tool); err != nil {
			t.Skip(tool + " not available")
		}
	}
}

// TestProbeTrustedAnswerTailShapes pins the trust decision structurally, on the
// authoritative windows rather than any rendered text: an answer that is the
// retained tail's first line (its start may be cut) is refused even when a later
// blank line contributes a newline, while a line preceded by a retained
// newline is trusted. The view carries
// marker-shaped text that must never be consulted.
func TestProbeTrustedAnswerTailShapes(t *testing.T) {
	t.Parallel()
	const fakeMarker = "head\n[... 5 bytes omitted ...]\n"
	cases := []struct {
		name      string
		tail      []byte
		truncated bool
		view      []byte
		want      string
		wantOK    bool
	}{
		{"cut suffix then blank line", []byte("suffix\n \n"), true, []byte(fakeMarker + "suffix\n \n"), "", false},
		{"cut suffix then crlf blank", []byte("suffix\r\n \r\n"), true, []byte(fakeMarker + "suffix\r\n \r\n"), "", false},
		{"cut suffix no newline", []byte("suffix"), true, []byte(fakeMarker + "suffix"), "", false},
		{"answer after a retained newline", []byte("\nanswer\n"), true, []byte(fakeMarker + "\nanswer\n"), "answer", true},
		{"answer not the tail's first line", []byte("frag\nanswer\n"), true, []byte(fakeMarker + "frag\nanswer\n"), "answer", true},
		{"blank tail proves nothing", []byte("\n \n"), true, []byte("banner\nANSWER\n[... 5 bytes omitted ...]\n\n \n"), "", false},
		{"empty tail proves nothing", []byte(""), true, []byte("banner\nANSWER\n[... 5 bytes omitted ...]"), "", false},
		{"answer omitted between head and blank tail", []byte("\n"), true, []byte("banner\n[... 5 bytes omitted ...]\n"), "", false},
		{"head ends midway through a line", []byte(""), true, []byte("banner\nhalf-an[... 5 bytes omitted ...]"), "", false},
		{"marker-shaped view text does not rescue a cut suffix", []byte("suffix\n"), true, []byte("[... 123 bytes omitted ...]\n[... 5 bytes omitted ...]\nsuffix\n"), "", false},
		{"under cap uses the view", nil, false, []byte("only\nANSWER\n"), "ANSWER", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := probeTrustedAnswer(probeCapture{view: tc.view, tail: tc.tail, truncated: tc.truncated})
			if ok != tc.wantOK || got != tc.want {
				t.Fatalf("probeTrustedAnswer = (%q, %v), want (%q, %v)", got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

// TestLoginShellPATHRefusesCutFragmentWithTrailingBlankLine pins round 3's
// first finding: the guard must ask whether a newline precedes the SELECTED
// answer's start, not whether the tail contains a newline anywhere. A cut PATH
// suffix followed by a whitespace-only line must still be refused.
func TestLoginShellPATHRefusesCutFragmentWithTrailingBlankLine(t *testing.T) {
	probeLongTailGuards(t)
	for _, tc := range []struct{ name, trailing string }{
		{"newline blank", "\\n \\n"},
		{"crlf blank", "\\r\\n \\r\\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := filepath.Join(t.TempDir(), "flood-cut-then-blank")
			script := "#!/bin/sh\n" +
				"yes 'FLOOD-FILLER-LINE-0000000000000000000000' | head -n 4000\n" +
				// The cut PATH suffix, with NO newline of its own...
				"printf '%s' \"$(head -c " + strconv.Itoa(probeOutputCaptureCap) + " /dev/zero | tr '\\0' 'x')\"\n" +
				// ... then a whitespace-only line, the newline the old guard saw.
				"printf '" + tc.trailing + "'\n"
			writeExecFixture(t, fixture, script)
			t.Setenv("SHELL", fixture)
			if got := resolveLoginShellPATH(); got != "" {
				t.Fatalf("resolveLoginShellPATH() = %q (%d bytes), want the cut fragment refused as \"\" despite the trailing blank line", probeTailForPrint([]byte(got)), len(got))
			}
		})
	}
}

// TestLoginShellPATHRefusesCutFragmentAfterMarkerShapedRCText pins round 3's
// second finding: marker-shaped text in the rc output must not move the guard's
// reference point. The old view-parsing cut at the rc's own "[... 123 bytes
// omitted ...]" and mis-located the tail, trusting the cut answer.
func TestLoginShellPATHRefusesCutFragmentAfterMarkerShapedRCText(t *testing.T) {
	probeLongTailGuards(t)
	fixture := filepath.Join(t.TempDir(), "marker-shaped-rc")
	script := "#!/bin/sh\n" +
		"printf '%s\\n' 'RC-BANNER'\n" +
		"printf '%s\\n' '[... 123 bytes omitted ...]'\n" +
		"yes 'FLOOD-FILLER-LINE-0000000000000000000000' | head -n 4000\n" +
		"printf '%s' \"$(head -c " + strconv.Itoa(probeOutputCaptureCap) + " /dev/zero | tr '\\0' 'x')\"\n"
	writeExecFixture(t, fixture, script)
	t.Setenv("SHELL", fixture)
	if got := resolveLoginShellPATH(); got != "" {
		t.Fatalf("resolveLoginShellPATH() = %q (%d bytes), want the cut fragment refused as \"\" despite the marker-shaped rc text", probeTailForPrint([]byte(got)), len(got))
	}
}

// TestLoginShellPATHMarkerShapedTextUnderCapAccepted is the other half of the
// marker-shaped case: without truncation the fake marker is ordinary text and
// the probe's answer is returned normally.
func TestLoginShellPATHMarkerShapedTextUnderCapAccepted(t *testing.T) {
	probeOutputFixtureGuards(t)
	const pathLine = "/probe-cap/bin:/usr/local/bin:/usr/bin:/bin"
	fixture := filepath.Join(t.TempDir(), "marker-shaped-under-cap")
	script := "#!/bin/sh\n" +
		"printf '%s\\n' '[... 123 bytes omitted ...]'\n" +
		"printf '%s\\n' '" + pathLine + "'\n"
	writeExecFixture(t, fixture, script)
	t.Setenv("SHELL", fixture)
	if got := resolveLoginShellPATH(); got != pathLine {
		t.Fatalf("resolveLoginShellPATH() = %q, want the PATH line %q under the cap", got, pathLine)
	}
}

// TestLoginShellPATHRefusesWhenTheTailHoldsNoAnswer pins that a blank retained
// tail proves nothing: the emission's real last line may sit in the omitted
// middle (banner lines flood the head, trailing newlines fill the tail), and
// the guard cannot see the omitted region. The head's last line — a banner
// fragment here, or a line the head cut midway — must not be served as the
// PATH; the resolver falls back to the inherited PATH instead.
func TestLoginShellPATHRefusesWhenTheTailHoldsNoAnswer(t *testing.T) {
	probeOutputFixtureGuards(t)
	const pathLine = "/probe-cap/bin:/usr/local/bin:/usr/bin:/bin"
	fixture := filepath.Join(t.TempDir(), "answer-in-omitted-middle")
	script := "#!/bin/sh\n" +
		// ~76KiB of banner lines: the byte-exact head holds only banner, and
		// the PATH line lands in the omitted middle.
		"yes 'FLOOD-FILLER-LINE-0000000000000000000000' | head -n 2000\n" +
		"printf '%s\\n' '" + pathLine + "'\n" +
		// 70000 newlines: the last 32KiB tail window holds no non-empty line.
		"yes '' | head -n 70000\n"
	writeExecFixture(t, fixture, script)
	t.Setenv("SHELL", fixture)
	if got := resolveLoginShellPATH(); got != "" {
		t.Fatalf("resolveLoginShellPATH() = %q (%d bytes), want the banner-fragment answer refused as \"\" — the real PATH fell in the omitted middle", probeTailForPrint([]byte(got)), len(got))
	}
}

type errClosingWriter struct{ err error }

func (w errClosingWriter) Write([]byte) (int, error) { return 0, w.err }

func TestCommandRuntimeHelpers(t *testing.T) {
	// Obtain the wrapped error through commandOutputWriter.Write so a regression
	// returning the destination error directly fails here instead of letting
	// forcedCloseOutputError swallow a destination's os.ErrClosed.
	w := commandOutputWriter{destination: errClosingWriter{err: os.ErrClosed}}
	_, err := w.Write([]byte("hello"))
	writeErr, ok := errors.AsType[*commandOutputWriteError](err)
	if !ok {
		t.Fatalf("commandOutputWriter.Write err = %T (%v), want *commandOutputWriteError", err, err)
	}
	if writeErr.Error() != os.ErrClosed.Error() || !errors.Is(writeErr, os.ErrClosed) {
		t.Fatalf("commandOutputWriteError = %q (unwrap=%v)", writeErr.Error(), errors.Is(writeErr, os.ErrClosed))
	}

	procErr, outErr, lifeErr := errors.New("proc"), errors.New("out"), errors.New("life")
	for _, tc := range []struct {
		out, life, want error
	}{
		{outErr, lifeErr, outErr},
		{nil, lifeErr, lifeErr},
		{nil, nil, procErr},
	} {
		if got := commandWaitError(procErr, tc.out, tc.life); !errors.Is(got, tc.want) {
			t.Fatalf("commandWaitError = %v, want %v", got, tc.want)
		}
	}

	c := &systemCommandRuntime{cmd: exec.Command("true")}
	if got := c.forcedCloseOutputError(writeErr); !errors.Is(got, writeErr) {
		t.Fatalf("forcedCloseOutputError swallowed wrapped destination error: %v", got)
	}
	if got := c.forcedCloseOutputError(os.ErrClosed); got != nil {
		t.Fatalf("forcedCloseOutputError(ErrClosed) = %v, want nil", got)
	}
	otherErr := errors.New("other")
	if !errors.Is(c.forcedCloseOutputError(otherErr), otherErr) {
		t.Fatal("forcedCloseOutputError dropped other error")
	}
	if got := c.PID(); got != 0 {
		t.Fatalf("PID() = %d, want 0 before Start", got)
	}
}
