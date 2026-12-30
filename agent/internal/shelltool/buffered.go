package shelltool

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/tool"
)

func (args Request) ValidateBuffered() error {
	if args.Mode == Detached {
		return errors.New("invalid_request: detached execution is not yet available")
	}
	// A non-streaming environment has no job manager, so it cannot background a
	// command; making that explicit beats silently running it in the foreground.
	if args.Background {
		return errors.New("invalid_request: background requires a streaming execution environment")
	}
	return nil
}

func (args Request) BufferedTimeout() int {
	timeout := args.BlockTimeoutMS
	if args.MaxRuntimeMS > 0 && (timeout == 0 || args.MaxRuntimeMS < timeout) {
		timeout = args.MaxRuntimeMS
	}
	return timeout
}

func BufferedResult(res execenv.ExecResult, err error, timeout int) (tool.StructuredResult, error) {
	timeoutParam := "max_runtime_ms"
	// Return a line-oriented tool output so line truncation works as intended for shell output.
	var b strings.Builder
	if strings.TrimSpace(res.Stdout) != "" {
		b.WriteString(res.Stdout)
		if !strings.HasSuffix(res.Stdout, "\n") {
			b.WriteString("\n")
		}
	}
	if strings.TrimSpace(res.Stderr) != "" {
		b.WriteString(res.Stderr)
		if !strings.HasSuffix(res.Stderr, "\n") {
			b.WriteString("\n")
		}
	}
	if errors.Is(err, context.Canceled) && !res.TimedOut {
		b.WriteString("[ERROR: Command was canceled before completion. Partial output is shown above.]\n")
	} else if res.TimedOut {
		fmt.Fprintf(&b, "[ERROR: Command timed out after %dms. Partial output is shown above.\nYou can retry with a longer timeout by setting the %s parameter.]\n", timeout, timeoutParam)
	}
	fmt.Fprintf(&b, "exit_code=%d duration_ms=%d timed_out=%t\n", res.ExitCode, res.DurationMS, res.TimedOut)

	var stopStatus jobstore.Status
	if errors.Is(err, context.Canceled) && !res.TimedOut {
		stopStatus = jobstore.StatusCancelled
	}
	var waitErr error
	if err != nil && !errors.Is(err, execenv.ErrOutputTruncated) {
		_, isExitErr := errors.AsType[*exec.ExitError](err)
		_, isStartRefusal := errors.AsType[*execenv.CommandStartError](err)
		if !isExitErr && !isStartRefusal {
			waitErr = err
		}
	}
	status, _ := job.TerminalDecision(stopStatus, "", res.ExitCode, "", res.TimedOut, waitErr)

	var combined string
	switch {
	case res.Stdout == "":
		combined = res.Stderr
	case res.Stderr == "":
		combined = res.Stdout
	case strings.HasSuffix(res.Stdout, "\n"):
		combined = res.Stdout + res.Stderr
	default:
		combined = res.Stdout + "\n" + res.Stderr
	}
	captureTruncated := res.StdoutTruncated || res.StderrTruncated || errors.Is(err, execenv.ErrOutputTruncated)
	sv := map[string]any{
		"output":    boundShellStructuredOutput(combined, maxShellStructuredBytes),
		"stdout":    boundShellStructuredOutput(res.Stdout, maxShellStructuredBytes),
		"stderr":    boundShellStructuredOutput(res.Stderr, maxShellStructuredBytes),
		"status":    string(status),
		"mode":      string(Foreground),
		"exit_code": res.ExitCode,
		"truncated": len(combined) > maxShellStructuredBytes || captureTruncated,
		"timed_out": res.TimedOut,
	}
	if !captureTruncated {
		sv["total_bytes"] = int64(len(res.Stdout) + len(res.Stderr))
	}
	return tool.StructuredResult{
		Output: b.String(),
		Value:  sv,
	}, err
}
