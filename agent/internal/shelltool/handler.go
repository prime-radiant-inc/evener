package shelltool

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
)

// Host is the lock-free capability surface the shell tool handler needs from
// its owning session. Implementations own their own synchronization.
type Host interface {
	RefuseSleepOnly(command string) error
	RecordDetached(started execenv.DetachedProcess)
	CommandTimeouts() (def, maxTimeout int)
	RunStreaming(ctx context.Context, se execenv.StreamingExecutor, req Request) (Result, error)
	Notice() Notice
}

// Register installs the shell tool in reg using register.
func Register(reg *tool.Registry, register func(*tool.Registry, tool.RegisteredTool) error, outerCallID func(context.Context) string, host Host) error {
	if register == nil {
		register = func(r *tool.Registry, t tool.RegisteredTool) error { return r.Register(t) }
	}
	return register(reg, tool.RegisteredTool{
		Definition: tool.DefShell(),
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			shellArgs, err := Parse(ctx, args)
			if err != nil {
				return "", err
			}
			if outerCallID != nil {
				shellArgs.NotifyOnKeptSync = outerCallID(ctx) != ""
			}
			if err := host.RefuseSleepOnly(shellArgs.Command); err != nil {
				return "", err
			}
			// Resolve shellArgs.WorkingDir (the raw, possibly-relative model-supplied
			// cwd, or "" if omitted) against env now, once, for both the streaming and
			// buffered dispatch paths below. Recorded on the job (see
			// shellArgs.WorkingDir doc) for the manage_worktree remove/sweep live-work
			// guard (liveWorkUnder) regardless of whether the model chose it.
			resolvedWorkingDir, err := ResolveWorkingDir(env, shellArgs.WorkingDir)
			if err != nil {
				return "", err
			}
			shellArgs.WorkingDir = resolvedWorkingDir
			if shellArgs.Mode == Detached {
				return RunDetached(ctx, env, shellArgs, host.RecordDetached)
			}
			if se, ok := env.(execenv.StreamingExecutor); ok {
				shellArgs = ApplyTimeoutPolicy(shellArgs, host.CommandTimeouts)
				result, err := host.RunStreaming(ctx, se, shellArgs)
				if err != nil {
					return "", err
				}
				return Render(result, MaxChars(reg), MaxLines(reg), host.Notice()), nil
			}
			return RunBuffered(ctx, env, shellArgs, host.CommandTimeouts)
		},
	})
}

var (
	// ErrCwdNotFound: cwd names no existing directory.
	ErrCwdNotFound = errors.New("cwd directory not found")
	// ErrCwdIsCommand: cwd holds shell syntax that did not resolve to a
	// directory. The model meant to put it in command.
	ErrCwdIsCommand = errors.New("cwd takes one directory path; put cd, redirections and pipelines in command")
)

// ResolveWorkingDir defaults an omitted cwd to the working directory,
// resolves relative paths against it, and checks explicit paths against the
// environment's command boundary and the filesystem before spawning. Off
// sessions permit cwd outside the workspace; confined policies keep their scope.
// Errors name the resolved path so the caller can correct the actual target.
func ResolveWorkingDir(env execenv.ExecutionEnvironment, raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return env.WorkingDirectory(), nil
	}
	abs := raw
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(env.WorkingDirectory(), abs)
	}
	abs = filepath.Clean(abs)
	if rb, ok := env.(execenv.CommandWorkingDirectoryBoundary); ok {
		if err := rb.EnsureCommandWorkingDirectory(abs); err != nil {
			return "", fmt.Errorf("cwd %q resolves to %s, which escapes the sandbox: %w; run the command with `cd %s && <command>` instead", raw, abs, err, SingleQuote(abs))
		}
	}
	if info, err := os.Stat(abs); err != nil || !info.IsDir() {
		if looksLikeShellFragment(raw) {
			return "", fmt.Errorf("cwd %q is not a directory: %w", raw, ErrCwdIsCommand)
		}
		return "", fmt.Errorf("cwd %q resolves to %s, which does not exist or is not a directory: %w", raw, abs, ErrCwdNotFound)
	}
	return abs, nil
}

// looksLikeShellFragment reports whether a cwd value that failed path
// validation reads as shell syntax: an operator, or whitespace-separated
// words led by a common command name. The command list stays short so a
// missing directory with spaces in its name keeps the ordinary error.
func looksLikeShellFragment(raw string) bool {
	if strings.ContainsAny(raw, "|&;<>`") || strings.Contains(raw, "$(") {
		return true
	}
	fields := strings.Fields(raw)
	return len(fields) > 1 && shellCommandWords[fields[0]]
}

var shellCommandWords = map[string]bool{
	"cd": true, "ls": true, "git": true, "sed": true, "grep": true, "cat": true,
	"find": true, "echo": true, "head": true, "tail": true, "awk": true,
	"mkdir": true, "rm": true, "cp": true, "mv": true, "make": true,
	"go": true, "npm": true, "test": true, "pwd": true,
}

// SingleQuote returns s as one literal word for a POSIX shell. The suggested
// cwd comes from the model, so its bytes must never run as shell syntax when
// the caller follows the suggestion.
func SingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// RunDetached starts a disowned process on env and records it through record
// when non-nil.
func RunDetached(ctx context.Context, env execenv.ExecutionEnvironment, args Request, record func(execenv.DetachedProcess)) (tool.StateResult, error) {
	detacher, ok := env.(execenv.DetachedExecutor)
	if !ok {
		return tool.StateResult{}, execenv.ErrDetachUnsupported
	}
	started, err := detacher.DetachCommand(ctx, args.Command, args.WorkingDir, nil)
	if err != nil {
		return tool.StateResult{}, err
	}
	result, err := DetachedResult(started.PID)
	if err != nil {
		return tool.StateResult{}, err
	}
	if record != nil {
		record(started)
	}
	return result, nil
}

// DetachSupported reports whether env can disown a command, through the
// optional execenv.DetachSupportReporter capability. An environment that does
// not report is treated as unable: the shell schema must not advertise a mode
// DetachCommand will refuse.
func DetachSupported(env execenv.ExecutionEnvironment) bool {
	reporter, ok := env.(execenv.DetachSupportReporter)
	return ok && reporter.DetachSupported()
}

// NarrowToolForDiagnostics returns the shell tool whose repair and schema-error
// prose preparation renders. Validation still uses the registry's compiled
// schema, so a mode:"detached" call passes preparation and reaches
// DetachCommand's refusal; this copy only replaces the mode property those
// diagnostics describe, because they must not list a mode this environment
// refuses (issue #4422). It preserves the registry's intent parameter, and
// returns every other tool and every capable environment unchanged.
func NarrowToolForDiagnostics(t *tool.RegisteredTool, env execenv.ExecutionEnvironment) *tool.RegisteredTool {
	if t == nil || t.Definition.Name != "shell" || DetachSupported(env) {
		return t
	}
	mode := tool.ShellModeProperty(false)
	// Two shallow maps are enough: preparation only reads the nested schema
	// values, and replacing the mode property is the sole difference.
	properties := make(map[string]any, len(t.Definition.Parameters["properties"].(map[string]any)))
	maps.Copy(properties, t.Definition.Parameters["properties"].(map[string]any))
	properties["mode"] = mode
	params := make(map[string]any, len(t.Definition.Parameters))
	maps.Copy(params, t.Definition.Parameters)
	params["properties"] = properties
	narrowed := *t
	narrowed.Definition.Parameters = params
	return &narrowed
}

// ApplyTimeoutPolicy applies the timeout pair returned by timeouts to args when
// timeouts is non-nil.
func ApplyTimeoutPolicy(args Request, timeouts func() (def, maxTimeout int)) Request {
	if timeouts == nil {
		return args
	}
	return args.WithTimeouts(timeouts())
}

// RunBuffered executes args on a non-streaming environment using timeouts.
func RunBuffered(ctx context.Context, env execenv.ExecutionEnvironment, args Request, timeouts func() (int, int)) (tool.StructuredResult, error) {
	if err := args.ValidateBuffered(); err != nil {
		return tool.StructuredResult{}, err
	}
	timeout := ApplyTimeoutPolicy(args, timeouts).BufferedTimeout()
	res, err := env.ExecCommand(ctx, args.Command, timeout, args.WorkingDir, nil)
	return BufferedResult(res, err, timeout)
}
