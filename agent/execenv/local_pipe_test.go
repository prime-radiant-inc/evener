package execenv

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"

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
}

func TestSpawnPipeArgv_KillTerminatesProcessGroup(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX process-group test")
	}
	local := NewLocalExecutionEnvironment(t.TempDir())
	var executor PipeArgvExecutor = local

	// Spawn a leader shell that starts a detached-stdio background grandchild in
	// the same process group, prints the grandchild PID, and waits. Killing only
	// the direct child would leave the grandchild alive; killing -PID reaps both.
	handle, err := executor.SpawnPipeArgv(
		context.Background(),
		"/bin/sh",
		[]string{"-c", `sleep 300 </dev/null >/dev/null 2>&1 & child=$!; printf '%d\n' "$child"; wait`},
		[]string{"PATH=/usr/bin:/bin"},
	)
	if err != nil {
		t.Fatalf("SpawnPipeArgv: %v", err)
	}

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

	// Confirm grandchild is running before Kill().
	if err := exec.Command("/bin/sh", "-c", "kill -0 "+childPIDStr).Run(); err != nil {
		handle.Kill()
		_, _ = handle.Wait()
		t.Fatalf("expected grandchild %d to be alive before Kill: %v", childPID, err)
	}

	handle.Kill()
	_, _ = io.Copy(io.Discard, reader)
	_, _ = io.Copy(io.Discard, handle.Stderr)
	code, err := handle.Wait()
	if err != nil {
		t.Fatalf("Wait after Kill: unexpected error %v", err)
	}
	if code == 0 {
		t.Errorf("expected non-zero exit code after Kill, got 0")
	}

	testwait.Until(t, "grandchild process in group to be terminated by SIGKILL", func() bool {
		return exec.Command("/bin/sh", "-c", "kill -0 "+childPIDStr).Run() != nil
	})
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
		local := NewLocalExecutionEnvironment(t.TempDir())
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		handle, err := local.SpawnPipeArgv(
			ctx,
			"/bin/sh",
			[]string{"-c", `sleep 300 </dev/null >/dev/null 2>&1 & child=$!; printf '%d\n' "$child"; wait`},
			[]string{"PATH=/usr/bin:/bin"},
		)
		if err != nil {
			t.Fatalf("SpawnPipeArgv: %v", err)
		}
		reader := bufio.NewReader(handle.Stdout)
		line, err := reader.ReadString('\n')
		if err != nil {
			handle.Kill()
			_, _ = handle.Wait()
			t.Fatalf("read grandchild pid: %v", err)
		}
		childPIDStr := strings.TrimSpace(line)
		t.Cleanup(func() {
			_ = exec.Command("/bin/sh", "-c", "kill -9 "+childPIDStr+" 2>/dev/null || true").Run()
		})

		cancel()
		_, _ = io.Copy(io.Discard, reader)
		_, _ = io.Copy(io.Discard, handle.Stderr)
		code, err := handle.Wait()
		if err != nil {
			t.Fatalf("Wait after cancel: unexpected error %v", err)
		}
		if code == 0 {
			t.Errorf("expected non-zero exit code after ctx cancel, got 0")
		}
		testwait.Until(t, "grandchild process to exit after context cancellation", func() bool {
			return exec.Command("/bin/sh", "-c", "kill -0 "+childPIDStr).Run() != nil
		})
	})
}
