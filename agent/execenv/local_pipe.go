package execenv

import (
	"context"
	"errors"
	"os/exec"
	"slices"
	"sync"
	"sync/atomic"

	"primeradiant.com/evener/execsupport/procgroup"
)

var _ PipeArgvExecutor = (*LocalExecutionEnvironment)(nil)

// SpawnPipeArgv starts name with args wired over stdio pipes using env as the
// exact child environment allowlist (never inheriting os.Environ()). On Unix the
// child runs in its own process group so Kill terminates the entire tree with
// SIGKILL.
func (e *LocalExecutionEnvironment) SpawnPipeArgv(ctx context.Context, name string, args []string, env []string) (*PipeHandle, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}

	cmd := exec.Command(name, args...) //nolint:noctx // lifecycle managed via process-group SIGKILL
	// Go's os/exec inherits os.Environ() when cmd.Env is nil, so an empty
	// allowlist must be represented as a non-nil empty slice.
	if len(env) == 0 {
		cmd.Env = []string{}
	} else {
		cmd.Env = slices.Clone(env)
	}
	cmd.SysProcAttr = procgroup.SysProcAttr()

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, err
	}

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = stderr.Close()
		return nil, err
	}

	pid := cmd.Process.Pid
	if e != nil && e.runningPIDs != nil {
		e.runningPIDs.Store(pid, struct{}{})
	}

	var reaped atomic.Bool
	kill := func() {
		if reaped.Load() {
			return
		}
		procgroup.Kill(pid)
	}

	var stopCancel func() bool
	if ctx != nil {
		stopCancel = context.AfterFunc(ctx, kill)
	}

	var (
		waitOnce sync.Once
		waitCode int
		waitErr  error
	)
	wait := func() (int, error) {
		waitOnce.Do(func() {
			err := cmd.Wait()
			reaped.Store(true)
			if stopCancel != nil {
				stopCancel()
			}
			procgroup.KillGroupAfterReap(pid)
			if e != nil && e.runningPIDs != nil {
				e.runningPIDs.Delete(pid)
			}
			if err == nil {
				waitCode = 0
				waitErr = nil
				return
			}
			if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
				waitCode = exitErr.ExitCode()
				waitErr = nil
				return
			}
			waitCode = -1
			waitErr = err
		})
		return waitCode, waitErr
	}

	return &PipeHandle{
		Stdin:  stdin,
		Stdout: stdout,
		Stderr: stderr,
		PID:    pid,
		Wait:   wait,
		Kill:   kill,
	}, nil
}
