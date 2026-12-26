package hooks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/internal/cappedoutput"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/execsupport/orphanpipe"
	"primeradiant.com/evener/execsupport/procgroup"
)

// commandHookWaitDelay bounds how long a hook's output pipes may stay open
// after the hook exits or its timeout ends. A hook that backgrounds a job hands
// the job those pipes, and killing the hook on timeout does not kill the job,
// so without this bound the timeout would not bound the hook (see orphanpipe).
//
// The hook's whole process tree is owned, not just its direct command: the hook
// runs in its own process group and that group is reaped when the invocation
// ends, so a descendant the hook backgrounded cannot outlive the hook (see
// procgroup.KillGroupAfterReap).
const commandHookWaitDelay = time.Second

// maxHookOutputBytes bounds the stdout and the stderr one command hook
// captures per stream (#4561). A hook is a user's shell command, so one that
// emits a firehose (or backgrounds one) would otherwise fill memory at pipe
// speed until its timeout, which a container memory cap turns into a SIGKILL
// of the whole session. Hook output is a decision or a few lines of context, so
// 1 MiB leaves every real hook its exact output.
const maxHookOutputBytes = 1 << 20

// commandHookInvocation is the fully prepared external command boundary. Its
// fields make the launch contract explicit without exposing an exec.Cmd to the
// runner: command form, marshaled stdin, scrubbed hook environment (including
// CLAUDE_PROJECT_DIR), timeout, and optional sandbox wrapper.
type commandHookInvocation struct {
	Program string
	Args    []string
	// Dir is the session's working directory, where the hook runs.
	Dir            string
	InputJSON      []byte
	Env            []string
	Timeout        time.Duration
	SandboxWrapper *sandbox.Wrapper
}

// commandHookRuntime owns the two ambient/external effects of a command hook:
// capturing the inherited environment and launching its process. Runner carries
// one runtime per instance so deterministic tests can inject a recording fake
// without changing process-wide state.
type commandHookRuntime interface {
	Environ() []string
	Run(context.Context, commandHookInvocation) (hookResult, error)
}

// commandHookProcess is the final process-launch boundary. Keeping it inside
// a systemCommandHookRuntime instance lets deterministic callers exercise the
// real command setup and error classification without starting a process.
type commandHookProcess func(context.Context, commandHookInvocation, *exec.Cmd) error

// commandHookExitCoder captures the process-exit contract used by exec.ExitError
// without coupling deterministic process implementations to os.ProcessState.
type commandHookExitCoder interface {
	error
	ExitCode() int
}

var _ commandHookExitCoder = (*exec.ExitError)(nil)

// systemCommandHookRuntime preserves the historical command-hook behavior for
// production callers. Each Runner gets its own value, whose optional effects
// can be replaced independently in deterministic tests.
type systemCommandHookRuntime struct {
	environ func() []string
	run     commandHookProcess
	// outputCapBytes overrides maxHookOutputBytes when positive, so tests can
	// trip the cap without streaming a megabyte.
	outputCapBytes int
}

func newSystemCommandHookRuntime() systemCommandHookRuntime {
	return systemCommandHookRuntime{
		environ: os.Environ,
		run:     runSystemCommandHookProcess,
	}
}

func (r systemCommandHookRuntime) Environ() []string {
	if r.environ != nil {
		return r.environ()
	}
	return os.Environ()
}

// outputCaptureCapBytes is the per-stream capture bound: the override when a
// test sets one, else maxHookOutputBytes.
func (r systemCommandHookRuntime) outputCaptureCapBytes() int {
	if r.outputCapBytes > 0 {
		return r.outputCapBytes
	}
	return maxHookOutputBytes
}

// runSystemCommandHookProcess runs the hook, admitting a sandboxed one
// (sandbox.Admit) before it can run anything.
func runSystemCommandHookProcess(ctx context.Context, _ commandHookInvocation, cmd *exec.Cmd) error {
	startErr := cmd.Start()
	if err := sandbox.Admit(ctx, cmd); err != nil && startErr == nil {
		_ = cmd.Wait()
		return err
	}
	if startErr != nil {
		return startErr
	}
	return cmd.Wait()
}

func (r systemCommandHookRuntime) Run(ctx context.Context, invocation commandHookInvocation) (hookResult, error) {
	ctx, cancel := context.WithTimeout(ctx, invocation.Timeout)
	defer cancel()
	// A sandbox whose host check has not answered runs no hook (Confirm).
	if err := invocation.SandboxWrapper.Confirm(ctx); err != nil {
		return hookResult{}, err
	}

	cmd := exec.CommandContext(ctx, invocation.Program, invocation.Args...)
	cmd.Stdin = bytes.NewReader(invocation.InputJSON)
	cmd.Dir = invocation.Dir
	cmd.Env = invocation.Env
	// Own the hook's whole process tree, not just the direct command. A hook is a
	// user's shell command, so one that backgrounds a job leaves a descendant that
	// CommandContext's default single-process kill would not reach; placing the
	// hook in its own process group lets cancellation signal the whole group. It is
	// set before Confine, which may adjust it for the sandbox launcher.
	cmd.SysProcAttr = procgroup.SysProcAttr()

	// In a sandboxed session, kernel-confine the hook and its descendants to the
	// session policy and raise the sandbox env floor on top of the secret scrub.
	// The hook inherits no evener fds beyond stdio: the only extra fds are
	// Confine's private ones, which Admit releases once the hook starts.
	if sbx := invocation.SandboxWrapper; sbx != nil {
		// The floor must judge npm's project config from the directory the hook
		// is confined to, not the session's launch dir.
		workingDir := sbx.Policy().Git.WorktreeRoot
		cmd.Env = sandbox.ApplyEnvFloor(cmd.Env, sbx.Policy(), sbx.SessionDirs(), workingDir)
		// Confine wraps the argv and, for Seatbelt, sets cmd.Dir to the worktree
		// (sandbox-exec has no chdir flag, unlike bwrap's --chdir).
		if err := sbx.Confine(cmd, workingDir); err != nil {
			return hookResult{}, err
		}
		// A run that never started the hook still releases Confine's fds;
		// after a run that admitted it, this does nothing.
		defer func() { _ = sandbox.Admit(ctx, cmd) }()
	}

	// Capped captures drain the whole stream, so a flooding hook still runs to
	// its own exit code; only the retained bytes are bounded (head and tail).
	stdout := cappedoutput.New(r.outputCaptureCapBytes())
	stderr := cappedoutput.New(r.outputCaptureCapBytes())
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.WaitDelay = commandHookWaitDelay

	// os/exec calls Cancel at the context deadline from the goroutine Start
	// spawns, so Process is set then; the nil check keeps the kill safe without
	// depending on that stdlib contract.
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			procgroup.Kill(cmd.Process.Pid)
		}
		return nil
	}

	run := r.run
	if run == nil {
		run = runSystemCommandHookProcess
	}
	err := orphanpipe.ChildErr(cmd, run(ctx, invocation, cmd))
	// Reap the hook's process group after the invocation ends. os/exec runs
	// Cancel only when the context ends, so a hook that exited 0 while a
	// backgrounded descendant held its pipes is reaped here. On platforms without
	// process groups this is a no-op, matching the command-runtime fallback.
	if cmd.Process != nil {
		procgroup.KillGroupAfterReap(cmd.Process.Pid)
	}
	result := hookResult{
		Stdout: stdout.String(),
		Stderr: stderr.String(),
	}
	if err == nil {
		return result, nil
	}

	// Check if context timed out or was canceled — report as infrastructure error.
	if ctx.Err() != nil {
		return result, fmt.Errorf("hook command killed: %w", ctx.Err())
	}
	if exitErr, ok := errors.AsType[commandHookExitCoder](err); ok {
		result.ExitCode = exitErr.ExitCode()
		return result, nil
	}
	return result, fmt.Errorf("running hook command: %w", err)
}

// executeCommandHook runs a command hook with the given input piped as JSON to
// stdin. runtime is the external boundary the hook runs through; Runner supplies
// its per-instance one.
func executeCommandHook(ctx context.Context, hook plugin.RegisteredHook, input Input, runtime commandHookRuntime, wrapper ...*sandbox.Wrapper) (hookResult, error) {
	if runtime == nil {
		runtime = newSystemCommandHookRuntime()
	}
	var sbx *sandbox.Wrapper
	if len(wrapper) > 0 {
		sbx = wrapper[0]
	}

	invocation, err := prepareCommandHookInvocation(hook, input, runtime.Environ(), sbx)
	if err != nil {
		return hookResult{}, err
	}
	return runtime.Run(ctx, invocation)
}

// prepareCommandHookInvocation validates the hook's command form and prepares
// its deterministic launch inputs. It is deliberately separate from process
// creation so callers can test dispatch and policy wiring without spawning a
// shell or reading an ambient environment.
func prepareCommandHookInvocation(hook plugin.RegisteredHook, input Input, inheritedEnv []string, sbx *sandbox.Wrapper) (commandHookInvocation, error) {
	inputJSON, err := json.Marshal(input)
	if err != nil {
		return commandHookInvocation{}, fmt.Errorf("marshaling hook input: %w", err)
	}

	invocation := commandHookInvocation{
		Dir:            input.CWD,
		InputJSON:      inputJSON,
		Timeout:        time.Duration(hook.Timeout) * time.Second,
		SandboxWrapper: sbx,
	}
	if len(hook.Args) > 0 {
		// Exec form: direct spawn, no shell interpretation.
		invocation.Program = hook.Command
		invocation.Args = slices.Clone(hook.Args)
	} else {
		// Shell form: select shell.
		switch hook.Shell {
		case "", "bash":
			invocation.Program = "bash"
			invocation.Args = []string{"-c", hook.Command}
		case "powershell":
			return commandHookInvocation{}, errors.New("powershell shell not supported on this platform")
		default:
			return commandHookInvocation{}, fmt.Errorf("unsupported shell %q: only \"bash\" is supported", hook.Shell)
		}
	}

	// Hook commands get the same credential-name scrub as every other spawned
	// command (sandbox.IsSecretEnvName), so a hook never sees evener's provider
	// API key, sandboxed or not.
	env := sandbox.ScrubSecretEnv(inheritedEnv)
	env = append(env,
		"CLAUDE_PLUGIN_ROOT="+hook.PluginDir,
		"PLUGIN_ROOT="+hook.PluginDir,
		"CLAUDE_PROJECT_DIR="+input.CWD,
	)
	// CLAUDE_EFFORT: set only when the session has a configured effort level.
	// The inherited value is stripped either way — when evener itself runs under
	// an agent that exports CLAUDE_EFFORT, the parent's level must not leak into
	// hooks as this session's.
	// CLAUDE_CODE_REMOTE is intentionally not set here: evener has no remote/serve
	// signal reachable at the hook exec site; fabricating a value is forbidden by
	// the diagnostics spec (07 §"Common environment variables for command hooks").
	invocation.Env = slices.DeleteFunc(env, func(kv string) bool {
		return strings.HasPrefix(kv, "CLAUDE_EFFORT=")
	})
	if input.Effort != nil && input.Effort.Level != "" {
		invocation.Env = append(invocation.Env, "CLAUDE_EFFORT="+input.Effort.Level)
	}
	return invocation, nil
}
