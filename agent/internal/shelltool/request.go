// Package shelltool decodes shell requests and projects command results for tools.
package shelltool

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/tool"
)

const minShellMaxRuntimeMS = 1000

type Mode string

const (
	Foreground Mode = "foreground"
	Background Mode = "background"
	Detached   Mode = "detached"
)

type Request struct {
	Command     string
	Description string
	// Intent is the tool call's `intent` argument (see tool.IntentFromContext):
	// why the model says it is running the command. Stamped onto the job
	// record so job surfaces can show it with the command.
	Intent                 string
	Mode                   Mode
	Background             bool
	BlockTimeoutMS         int
	MaxRuntimeMS           int
	WaitForRuntimeDeadline bool
	// NotifyOnKeptSync arms the normal owner terminal notification for a
	// retained foreground shell job (used by nested run_code calls whose outer
	// cell output may omit the job_id, letting outer-round settlement consume
	// the notification only when surfaced). Direct shell calls leave this false
	// so finalizeKeptSync avoids duplicate inline notifications.
	NotifyOnKeptSync bool
	// WorkingDir is the resolved, validated absolute directory the command
	// runs in: env.WorkingDirectory() by default, or the shell tool's
	// optional model-supplied `cwd` argument once resolved and checked against
	// the active command policy (resolveShellWorkingDir). It rides onto the
	// job record so manage_worktree remove/sweep's live-work guard can see
	// which worktree, if any, a background shell job is running under (spec
	// §5 remove step 4, §7 liveWorkUnder).
	WorkingDir string
}

var errDetachedShellTimeout = errors.New(`invalid_request: timeout_ms cannot be combined with mode "detached" because detached processes outlive the session without a runtime timer; use mode "background" for a timed background command or omit timeout_ms to launch detached`)

func Parse(ctx context.Context, args map[string]any) (Request, error) {
	mode, err := parseShellMode(args)
	if err != nil {
		return Request{}, err
	}
	parsed := Request{
		Command:     fmt.Sprint(args["command"]),
		Description: tool.StringArg(args, "description"),
		// The registry stripped intent from args before dispatch; recover it
		// from the exec context (see tool.IntentFromContext).
		Intent:     tool.IntentFromContext(ctx),
		Mode:       mode,
		Background: mode == Background,
		// WorkingDir is the raw model-supplied cwd, if any; "" means omitted. It is
		// resolved (relative paths joined against env.WorkingDirectory(), validated
		// against the active command policy) by resolveShellWorkingDir before
		// dispatch, which also supplies the env.WorkingDirectory() fallback.
		WorkingDir: tool.StringArg(args, "cwd"),
	}
	if strings.IndexByte(parsed.Command, 0) >= 0 {
		return Request{}, errors.New("shell command contains an embedded NUL byte (0x00); in JavaScript template literals \\x00 and \\0 evaluate to literal NUL bytes, so use String.raw`...`, escape as \\\\x00/\\\\0, or write scripts via write_file")
	}
	var ok bool
	if parsed.MaxRuntimeMS, ok = tool.IntArg(args, "max_runtime_ms"); !ok {
		parsed.MaxRuntimeMS = 0
	}
	if parsed.MaxRuntimeMS < 0 {
		return Request{}, errors.New("max_runtime_ms must be non-negative")
	}
	if parsed.MaxRuntimeMS > 0 && parsed.MaxRuntimeMS < minShellMaxRuntimeMS {
		parsed.MaxRuntimeMS = minShellMaxRuntimeMS
	}
	// Nested run_code tools.shell({ timeout_ms }) supplies an explicit per-command
	// deadline via context so direct DefShell schema stays untouched. Give the
	// foreground block window a small grace margin above MaxRuntimeMS so the
	// explicit deadline kills and reports timed_out: true instead of auto-backgrounding.
	if nestedMS, ok := nestedShellTimeoutMSFromContext(ctx); ok && nestedMS > 0 {
		if parsed.Mode == Detached {
			return Request{}, errDetachedShellTimeout
		}
		if parsed.MaxRuntimeMS == 0 || nestedMS < parsed.MaxRuntimeMS {
			parsed.MaxRuntimeMS = nestedMS
		}
		if parsed.Mode == Foreground {
			parsed.WaitForRuntimeDeadline = true
			parsed.BlockTimeoutMS = min(parsed.MaxRuntimeMS+5000, job.MaxBlockTimeoutMS)
		}
	}
	return parsed, nil
}

func parseShellMode(args map[string]any) (Mode, error) {
	raw, exists := args["mode"]
	if !exists {
		return Foreground, nil
	}
	value, ok := raw.(string)
	if !ok {
		return "", errors.New(`mode must be one of "foreground", "background", or "detached"`)
	}
	switch Mode(value) {
	case Foreground, Background, Detached:
		return Mode(value), nil
	default:
		return "", errors.New(`mode must be one of "foreground", "background", or "detached"`)
	}
}

func (args Request) WithTimeouts(defTimeout, maxTimeout int) Request {
	timeout := defTimeout
	if args.BlockTimeoutMS > 0 {
		timeout = args.BlockTimeoutMS
	}
	if maxTimeout > 0 && timeout > maxTimeout {
		timeout = maxTimeout
	}
	args.BlockTimeoutMS = timeout
	return args
}
