package execenv

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"primeradiant.com/evener/agent/internal/cappedoutput"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/envvars"
)

// ExecCommand runs command in its own process group, rooted at workingDir,
// defaulting to RootDir, as argv when the line is a bare word list and through
// the platform shell otherwise (see commandRuntimeForCommand). Confined policies
// require cwd under RootDir; unrestricted off sessions may point elsewhere.
// The environment is built from EnvPolicy plus envVars, with any local
// virtualenv bin directory prepended to PATH. The command is terminated if ctx
// is cancelled or timeoutMS elapses (default 10000ms), escalating from SIGTERM
// to SIGKILL. It returns an ExecResult capturing stdout, stderr, exit code,
// timeout status, and duration.
func (e *LocalExecutionEnvironment) ExecCommand(ctx context.Context, command string, timeoutMS int, workingDir string, envVars map[string]string) (ExecResult, error) {
	return e.runCommandStdout(ctx, func(dir string, env []string) (commandRuntime, []string) {
		return e.commandRuntimeForCommand(command, dir, env)
	}, timeoutMS, workingDir, envVars, nil)
}

// commandRuntimeForCommand is ExecCommand's runtime choice for one command
// string, together with the environment that runtime must run with: the program
// and its arguments directly when the line is a bare word list the child
// environment resolves exactly as the shell would, and the shell otherwise. Both
// runtimes then go through runCommandStdout's one lifecycle — configure, start,
// cancel, terminate, reap, map the exit code — so the choice only removes a fork
// from a shell tool call: the `bash -o pipefail -c` wrapper (#6447). StreamCommand
// makes the same choice, through this same function, so the shell tool's ordinary
// path is not left paying the wrapper.
//
// Five resolution differences between bash and os/exec each turn a case back
// into a shell command rather than a changed exit status:
//   - bash resolves a bare name only through the CHILD environment's PATH,
//     while os/exec falls back to this process's own PATH when the child's does
//     not name the program. That could run a binary the shell would not find,
//     or run one where the shell would have reported it missing.
//   - a relative or empty PATH component is relative to the child's working
//     directory, which bash reaches by chdir and lookPathInEnv skips. A child
//     PATH holding one keeps the shell rather than passing over the program
//     bash would run.
//   - bash reports a command it cannot execute as 126 (a directory, a
//     non-executable file), while an exec failure reaches the caller as 127.
//   - bash runs a file the kernel refuses as a shell script (a shebang-less
//     text file) where exec fails, and it blocks reading a FIFO where exec
//     reports an error.
//   - bash reconciles $PWD with its actual directory; a child inherits this
//     process's own PWD unless the fast path reconciles it (reconcilePWDEnv).
//
// Two shell features can intervene before the program runs. A non-interactive
// bash sources $BASH_ENV, and it imports an exported function from a
// BASH_FUNC_<name>%% environment entry; either can shadow the program. A child
// environment carrying one that names the program keeps the shell (see
// bashEnvSet and exportedFunctionShadows).
func (e *LocalExecutionEnvironment) commandRuntimeForCommand(command, dir string, env []string) (commandRuntime, []string) {
	shell := func() (commandRuntime, []string) { return e.commands().Shell(command), env }
	if bashEnvSet(env) {
		return shell()
	}
	name, args, ok := argvFromCommandString(command)
	if !ok {
		return shell()
	}
	if strings.Contains(name, "/") {
		// A program named by path needs no PATH lookup, and no function can
		// shadow a word with a separator, but the kernel must be able to run it
		// for the two paths to agree.
		path := name
		if !filepath.IsAbs(path) {
			path = filepath.Join(dir, path)
		}
		if kernelLoadsProgram(path) {
			return e.commands().Argv(name, args...), reconcilePWDEnv(env, dir)
		}
		return shell()
	}
	// A bare name goes through the child environment's PATH, the one bash
	// resolves against, and only where that PATH can be resolved without a
	// working directory this process does not occupy. A name with a separator
	// never reaches here.
	if !pathEntriesAreAbsolute(env) {
		return shell()
	}
	resolved, found := lookPathInEnv(name, env)
	if !found || !kernelLoadsProgram(resolved) || exportedFunctionShadows(name, env) {
		return shell()
	}
	return e.commands().Argv(name, args...), reconcilePWDEnv(env, dir)
}

// bashEnvSet reports whether env would give bash a $BASH_ENV startup file.
func bashEnvSet(env []string) bool {
	for _, kv := range env {
		if value, ok := strings.CutPrefix(kv, "BASH_ENV="); ok && value != "" {
			return true
		}
	}
	return false
}

// exportedFunctionShadows reports whether env carries a bash exported function
// definition for name. bash imports an environment entry named
// `BASH_FUNC_<name>%%` as a shell function, which then runs in place of the PATH
// program of the same name. A non-interactive shell has no other kind of
// function, so nothing else here can shadow the program.
func exportedFunctionShadows(name string, env []string) bool {
	prefix := "BASH_FUNC_" + name + "%%="
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			return true
		}
	}
	return false
}

// pathEntriesAreAbsolute reports whether every component of the child
// environment's PATH is an absolute directory. bash resolves a relative or empty
// component against the directory the command runs in; lookPathInEnv skips it,
// so a PATH holding one keeps the shell instead of passing over a program bash
// would run. A PATH that is
// absent or empty reports false: bash then searches its own built-in default
// PATH, which this process cannot see.
func pathEntriesAreAbsolute(env []string) bool {
	pathPrefix := envvars.Path.Name + "="
	for _, kv := range slices.Backward(env) {
		value, ok := strings.CutPrefix(kv, pathPrefix)
		if !ok {
			continue
		}
		if value == "" {
			return false
		}
		for _, dir := range filepath.SplitList(value) {
			if dir == "" || !filepath.IsAbs(dir) {
				return false
			}
		}
		return true
	}
	return false
}

// reconcilePWDEnv returns env with PWD naming dir, the way bash leaves it, so a
// child that reads PWD — as many tools do to find their project root — sees the
// directory the command runs in rather than the one evener itself runs in.
//
// bash keeps an inherited PWD that still names the same directory, preserving a
// logical spelling reached through a symlink, and otherwise replaces it with the
// physical path. So does this: an inherited PWD naming dir is left alone, and
// anything else is replaced by dir's physical path.
func reconcilePWDEnv(env []string, dir string) []string {
	pwdPrefix := pwdEnvPrefix
	inherited, havePWD := "", false
	for _, kv := range slices.Backward(env) {
		if rest, ok := strings.CutPrefix(kv, pwdPrefix); ok {
			inherited, havePWD = rest, true
			break
		}
	}
	if havePWD && sameDirectory(inherited, dir) {
		return env
	}
	physical := dir
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		physical = resolved
	}
	out := slices.DeleteFunc(slices.Clone(env), func(kv string) bool {
		return strings.HasPrefix(kv, pwdPrefix)
	})
	return append(out, pwdEnvPrefix+physical)
}

// pwdEnvPrefix is the environment entry bash reconciles with its own directory.
// It is a shell-set variable rather than a Evener setting, so it is not in the
// envvars registry.
const pwdEnvPrefix = "PWD="

// sameDirectory reports whether the two paths name the same existing directory.
func sameDirectory(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	first, err := os.Stat(a)
	if err != nil {
		return false
	}
	second, err := os.Stat(b)
	if err != nil {
		return false
	}
	return os.SameFile(first, second)
}

// kernelLoadsProgram reports whether execve on path would actually run it, so
// an argv runtime lands where bash does. Where the two disagree, ExecCommand
// keeps the shell instead of changing what the caller sees:
//   - the file is missing, a directory, or not executable: bash reports 126,
//     where a failed Start reaches the caller as 127;
//   - the file is not a regular file (a FIFO, a socket, a device): bash reaches
//     it as a script and blocks reading it, where this check would block in the
//     open below — before any timeout or cancellation exists to release it;
//   - the file is not a format the kernel loads (ENOEXEC): bash falls back to
//     running it as a shell script, while argv fails with "exec format error"
//     — which is 127, not bash's 126.
//
// The accepted formats are the ones execve itself recognizes here: a `#!` line,
// ELF, and Mach-O (thin or fat). Anything else, including an empty file and a
// text file with no shebang, keeps the command on the shell.
// os.Stat follows symlinks, so a link to a regular program is checked as that
// program.
func kernelLoadsProgram(path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	var header [4]byte
	n, err := io.ReadFull(f, header[:])
	if err != nil && n < 2 {
		return false
	}
	magic := header[:n]
	if n >= 2 && magic[0] == '#' && magic[1] == '!' {
		return true
	}
	if n < 4 {
		return false
	}
	switch {
	case string(magic) == "\x7fELF",
		// Mach-O: 32/64-bit, either byte order, and a universal ("fat") header.
		string(magic) == "\xfe\xed\xfa\xce",
		string(magic) == "\xce\xfa\xed\xfe",
		string(magic) == "\xfe\xed\xfa\xcf",
		string(magic) == "\xcf\xfa\xed\xfe",
		string(magic) == "\xca\xfe\xba\xbe":
		return true
	}
	return false
}

// ExecArgv runs a command directly, without a shell, while preserving the same
// working-directory, environment, process-group, timeout, and result semantics
// as ExecCommand. Use it when the caller already has structured argv.
func (e *LocalExecutionEnvironment) ExecArgv(ctx context.Context, name string, args []string, timeoutMS int, workingDir string, envVars map[string]string) (ExecResult, error) {
	cmd := e.commands().Argv(name, args...)
	return e.execPreparedCommand(ctx, cmd, timeoutMS, workingDir, envVars)
}

func (e *LocalExecutionEnvironment) resolveCommandWorkingDir(workingDir string) (string, error) {
	if e.sandboxReRootErr != nil {
		return "", e.sandboxReRootErr
	}
	dir := strings.TrimSpace(workingDir)
	if dir == "" {
		dir = e.RootDir
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(e.RootDir, dir)
	}
	if err := e.EnsureCommandWorkingDirectory(dir); err != nil {
		return "", fmt.Errorf("working directory %w", err)
	}
	return dir, nil
}

func (e *LocalExecutionEnvironment) execPreparedCommand(ctx context.Context, cmd commandRuntime, timeoutMS int, workingDir string, envVars map[string]string) (ExecResult, error) {
	return e.execPreparedCommandStdout(ctx, cmd, timeoutMS, workingDir, envVars, nil)
}

// execPreparedCommandStdout is execPreparedCommand with stdout, when sink is
// not nil, streamed to sink as it arrives instead of captured: a caller that
// only counts or scans the stream lets any volume flow through without any
// of it being retained. The same lifecycle owns the run — cancellation, the
// timeout, process-group termination, the drain barrier, exit-code mapping —
// and Stdout stays empty on the result, since the buffer nothing streamed
// into is never read.
func (e *LocalExecutionEnvironment) execPreparedCommandStdout(ctx context.Context, cmd commandRuntime, timeoutMS int, workingDir string, envVars map[string]string, sink io.Writer) (ExecResult, error) {
	return e.runCommandStdout(ctx, func(_ string, env []string) (commandRuntime, []string) { return cmd, env },
		timeoutMS, workingDir, envVars, sink)
}

// prepareCommandRun settles everything a command run needs before a runtime is
// chosen: the validated working directory, the sandbox confirmation, and the
// child environment. It builds them once so ExecCommand's runtime choice (a PATH
// lookup) costs no second environment build on the shell tool's critical path.
func (e *LocalExecutionEnvironment) prepareCommandRun(ctx context.Context, workingDir string, envVars map[string]string) (string, []string, error) {
	dir, err := e.resolveCommandWorkingDir(workingDir)
	if err != nil {
		return "", nil, err
	}
	if err := e.confirmSandbox(ctx); err != nil {
		return "", nil, err
	}
	return dir, e.launchEnv(dir, envVars), nil
}

// confirmSandbox confirms the sandbox before a spawn (Wrapper.Confirm). When ctx
// ends while the host check has not answered, the error is ctx's as well.
func (e *LocalExecutionEnvironment) confirmSandbox(ctx context.Context) error {
	err := e.Wrapper.Confirm(ctx)
	if refusal, ok := errors.AsType[*sandbox.RefusalError](err); ok && refusal.Kind == sandbox.RefusalUnconfirmed && ctx.Err() != nil {
		return fmt.Errorf("%w: %w", ctx.Err(), err)
	}
	return err
}

// unstartedResult is the result of a command that did not start because of err.
// A context that ends before the command runs is reported as one that ends while
// it does.
func unstartedResult(start time.Time, err error) ExecResult {
	result := ExecResult{ExitCode: 127, DurationMS: time.Since(start).Milliseconds()}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		result.ExitCode, result.TimedOut = 124, true
	case errors.Is(err, context.Canceled):
		result.ExitCode = 130
	}
	return result
}

// runCommandStdout prepares a run and runs the runtime choose picks for its
// directory and child environment, with the environment choose returns,
// capturing stdout and stderr (or streaming stdout to sink).
func (e *LocalExecutionEnvironment) runCommandStdout(ctx context.Context, choose func(dir string, env []string) (commandRuntime, []string), timeoutMS int, workingDir string, envVars map[string]string, sink io.Writer) (ExecResult, error) {
	if timeoutMS <= 0 {
		timeoutMS = 10_000
	}
	start := time.Now()
	// The command's time covers its sandbox's confirmation and its start, which
	// waits for the sandbox.
	ctx, cancel := context.WithDeadline(ctx, start.Add(time.Duration(timeoutMS)*time.Millisecond))
	defer cancel()
	dir, env, err := e.prepareCommandRun(ctx, workingDir, envVars)
	if err != nil {
		return unstartedResult(start, err), err
	}
	cmd, env := choose(dir, env)
	stdout := cappedoutput.New(e.outputCaptureCapBytes())
	stderr := cappedoutput.New(e.outputCaptureCapBytes())
	config := commandRuntimeConfig{
		Dir:              dir,
		Env:              env,
		Stdout:           stdout,
		Stderr:           stderr,
		Wrapper:          e.Wrapper,
		TerminationGrace: e.terminationGraceDuration(),
		Context:          ctx,
	}
	if sink != nil {
		config.Stdout = sink
	}
	config.ExecutablePath = launchExecutable(cmd, env)
	cmd.Configure(config)

	if err := cmd.Start(); err != nil {
		if refusal := refusedStart(cmd, err); refusal != nil {
			// bash writes its own explanation of the refusal to stderr, and a
			// caller that only sees a status has nothing to act on: the start
			// error names the file the kernel refused and why.
			_, _ = io.WriteString(stderr, refusal.Error()+"\n")
			return ExecResult{ExitCode: refusal.Status, Stderr: stderr.String()}, refusal
		}
		return unstartedResult(start, err), err
	}
	pid := cmd.PID()
	e.runningPIDs.Store(pid, cmd)
	defer e.runningPIDs.Delete(pid)

	// exitErr is written before done closes, so it is readable after any
	// receive from done.
	var exitErr error
	done := make(chan struct{})
	go func() {
		exitErr = cmd.Wait()
		close(done)
	}()

	timedOut := false
	interrupted := false
	var waitErr error
	select {
	case <-ctx.Done():
		interrupted = true
		waitErr = ctx.Err()
		timedOut = errors.Is(waitErr, context.DeadlineExceeded)
	case <-done:
		waitErr = exitErr
	}

	// waitErr already records why the command was interrupted, so exitErr from
	// the signalled process is not consulted.
	if interrupted {
		cmd.Terminate()
		select {
		case <-done:
			// exited on SIGTERM
		case <-time.After(e.terminationGraceDuration()):
			cmd.Kill()
			// Best-effort: wait a bit for Wait() to return so we don't leak the goroutine.
			select {
			case <-done:
			case <-time.After(e.terminationGraceDuration()):
			}
		}
	}

	// Completion barrier: reading the buffers is only safe once Wait has
	// returned, because Wait is what joins os/exec's own copier (or the runtime's
	// owned one). When Wait is still outstanding after the bounded termination
	// waits — a writer outside the process group can hold the output pipe open —
	// force-close and join the runtime's owned copier first, so the read below
	// neither races a live copier nor releases PID ownership before the command's
	// output has drained.
	select {
	case <-done:
	default:
		if drainer, ok := cmd.(bufferedOutputDrainer); ok {
			_ = drainer.drainBufferedOutput()
		}
	}

	exitCode := 0
	exitStatusKnown := waitErr == nil
	if waitErr != nil {
		if code, ok := cmd.ExitCode(waitErr); ok {
			exitCode = code
			exitStatusKnown = true
		} else if timedOut {
			exitCode = 124
		} else if errors.Is(waitErr, context.Canceled) {
			exitCode = 130
		} else {
			exitCode = 1
		}
	}

	return ExecResult{
		Stdout:          stdout.String(),
		Stderr:          stderr.String(),
		ExitCode:        exitCode,
		TimedOut:        timedOut,
		DurationMS:      time.Since(start).Milliseconds(),
		StdoutTruncated: stdout.Truncated(),
		StderrTruncated: stderr.Truncated(),
		exitStatusKnown: exitStatusKnown,
	}, waitErr
}

// StreamCommand runs command in its own process group, streaming combined
// stdout/stderr to out and returning immediately with a handle for waiting on or
// signalling the command. It is the shell tool's ordinary path
// (registerShellTools → runShell), so it makes the same runtime choice
// ExecCommand does, through the same commandRuntimeForCommand: a bare word list
// runs as argv, everything else through the platform shell.
func (e *LocalExecutionEnvironment) StreamCommand(ctx context.Context, command, workingDir string, envVars map[string]string, out io.Writer) (*StreamHandle, error) {
	dir, env, err := e.prepareStreamCommand(ctx, workingDir, envVars)
	if err != nil {
		return nil, err
	}
	cmd, env := e.commandRuntimeForCommand(command, dir, env)
	return e.startStreamCommand(ctx, cmd, dir, env, out)
}

// prepareStreamCommand settles everything a streaming run needs before a runtime
// is chosen — the validated working directory, the cancellation check, and the
// sandbox confirmation — so the runtime choice costs no second environment build.
func (e *LocalExecutionEnvironment) prepareStreamCommand(ctx context.Context, workingDir string, envVars map[string]string) (string, []string, error) {
	if e.runningPIDs == nil {
		e.runningPIDs = &sync.Map{}
	}
	dir, err := e.resolveCommandWorkingDir(workingDir)
	if err != nil {
		return "", nil, err
	}

	if ctx != nil {
		select {
		case <-ctx.Done():
			return "", nil, ctx.Err()
		default:
		}
	}
	confirmCtx := ctx
	if confirmCtx == nil {
		confirmCtx = context.Background()
	}
	if err := e.confirmSandbox(confirmCtx); err != nil {
		return "", nil, err
	}
	return dir, e.launchEnv(dir, envVars), nil
}

// startStreamCommand runs an already-chosen runtime with a prepared directory
// and child environment, streaming combined stdout/stderr to out and returning
// the handle the caller waits on or signals.
func (e *LocalExecutionEnvironment) startStreamCommand(ctx context.Context, cmd commandRuntime, dir string, env []string, out io.Writer) (*StreamHandle, error) {
	combinedOutput := out
	if combinedOutput == nil {
		combinedOutput = io.Discard
	}
	cmd.Configure(commandRuntimeConfig{
		Dir:              dir,
		Env:              env,
		ExecutablePath:   launchExecutable(cmd, env),
		Stdout:           out,
		Stderr:           out,
		CombinedOutput:   combinedOutput,
		Wrapper:          e.Wrapper,
		TerminationGrace: e.terminationGraceDuration(),
		Context:          ctx,
	})

	if err := cmd.Start(); err != nil {
		if refusal := refusedStart(cmd, err); refusal != nil {
			// Same diagnostic bash would print: the stream is the caller's only
			// record of what happened, and the status alone does not say which
			// file was refused or why.
			_, _ = io.WriteString(combinedOutput, refusal.Error()+"\n")
			return refusedStreamHandle(refusal), nil
		}
		return nil, err
	}
	pid := cmd.PID()
	e.runningPIDs.Store(pid, cmd)
	detachedStart := false
	if d, ok := ctx.(interface{ DetachAfterStart() }); ok {
		d.DetachAfterStart()
		detachedStart = true
	}

	done := make(chan struct{})
	var doneOnce sync.Once
	var signalOnce sync.Once
	signal := func() {
		select {
		case <-done:
			return
		default:
		}
		streamBeforeSignalOnce(func() { doneOnce.Do(func() { close(done) }) })
		signalOnce.Do(func() {
			select {
			case <-done:
				return
			default:
			}
			cmd.Terminate()
			go func() {
				timer := time.NewTimer(e.terminationGraceDuration())
				defer timer.Stop()
				select {
				case <-done:
					return
				case <-timer.C:
					streamAfterTimer(func() { doneOnce.Do(func() { close(done) }) })
					select {
					case <-done:
						return
					default:
						cmd.Kill()
					}
				}
			}()
		})
	}

	if ctx != nil && !detachedStart {
		go func() {
			select {
			case <-ctx.Done():
				signal()
			case <-done:
			}
		}()
	}

	wait := func() (int, error) {
		defer doneOnce.Do(func() { close(done) })
		defer e.runningPIDs.Delete(pid)
		if err := cmd.Wait(); err != nil {
			if code, ok := cmd.ExitCode(err); ok {
				return code, nil
			}
			return 127, err
		}
		return 0, nil
	}

	return &StreamHandle{
		Pid:        pid,
		Wait:       wait,
		Signal:     signal,
		SignalName: func() string { return cmdSignalName(cmd) },
	}, nil
}

// DetachSupported reports whether DetachCommand can disown a process here: the
// platform must supply detached-process attributes AND no sandbox wrapper may be
// provisioned, because a command that runs through a wrapper cannot be disowned
// from it. DetachCommand refuses on exactly this predicate, so the advertised
// capability and the actual refusal cannot drift.
func (e *LocalExecutionEnvironment) DetachSupported() bool {
	_, ok := detachedProcessSysProcAttr()
	return ok && e.Wrapper == nil
}

// DetachCommand starts command outside the environment's managed process set
// with its standard streams disconnected from the launching session.
func (e *LocalExecutionEnvironment) DetachCommand(ctx context.Context, command, workingDir string, envVars map[string]string) (DetachedProcess, error) {
	dir, err := e.resolveCommandWorkingDir(workingDir)
	if err != nil {
		return DetachedProcess{}, err
	}
	if ctx != nil {
		select {
		case <-ctx.Done():
			return DetachedProcess{}, ctx.Err()
		default:
		}
	}

	sysProcAttr, _ := detachedProcessSysProcAttr()
	if !e.DetachSupported() {
		return DetachedProcess{}, ErrDetachUnsupported
	}

	nullDevice, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return DetachedProcess{}, err
	}
	cmd := e.commands().Shell(command)
	env := e.launchEnv(dir, envVars)
	// A detached process outlives the session, and the session's scratch is
	// deleted when the session is archived, so the process must not be told
	// about the scratch. Its TMPDIR is the session temp directory, which the
	// session's end keeps for it; with none, it keeps the inherited TMPDIR.
	tmp := e.ownedTmp()
	env = slices.DeleteFunc(env, func(kv string) bool {
		return strings.HasPrefix(kv, envvars.EVENERScratchDir.Name+"=") ||
			(tmp != nil && strings.HasPrefix(kv, envvars.TmpDir.Name+"="))
	})
	if tmp != nil {
		env = append(env, envvars.TmpDir.Assignment(tmp.Dir))
	}
	config := commandRuntimeConfig{
		Dir:         dir,
		Env:         env,
		Stdin:       nullDevice,
		Stdout:      nullDevice,
		Stderr:      nullDevice,
		SysProcAttr: sysProcAttr,
		Context:     ctx,
	}
	config.ExecutablePath = launchExecutable(cmd, env)
	cmd.Configure(config)

	if err := cmd.Start(); err != nil {
		_ = nullDevice.Close()
		return DetachedProcess{}, err
	}
	pid := cmd.PID()
	_ = nullDevice.Close()
	if tmp != nil {
		tmp.usedByDetached.Store(true)
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()

	return DetachedProcess{PID: pid, Done: done}, nil
}

// launchEnv is the environment a launched command receives: the session's
// command environment with the virtualenv bin directories of the working
// directory and of the root placed on PATH.
func (e *LocalExecutionEnvironment) launchEnv(dir string, envVars map[string]string) []string {
	return injectLocalVenvPath(e.commandEnvironment(envVars), []string{dir, e.RootDir})
}

// launchExecutable is the path cmd's first argument resolves to on env's PATH,
// or "" when it is empty, names a path, or is in none of PATH's absolute
// entries, leaving the runtime to resolve it itself. os/exec has by then searched
// this process's own PATH, and refuses a match in a relative entry there with
// exec.ErrDot.
func launchExecutable(cmd commandRuntime, env []string) string {
	args := cmd.Args()
	if len(args) == 0 {
		return ""
	}
	resolved, _ := lookPathInEnv(args[0], env)
	return resolved
}

func lookPathInEnv(name string, env []string) (string, bool) {
	if name == "" || strings.ContainsAny(name, `/\\`) {
		return "", false
	}

	pathPrefix := envvars.Path.Name + "="
	pathValue := ""
	for _, e := range slices.Backward(env) {
		if rest, ok := strings.CutPrefix(e, pathPrefix); ok {
			pathValue = rest
			break
		}
	}
	return LookPathInPathValue(name, pathValue)
}

// LookPathInPathValue resolves a bare command name against a PATH variable
// value using the same rules launchExecutable applies. Only absolute entries
// are searched: an empty or relative one names a different directory depending
// on where the process runs, so it is skipped and the search carries on.
func LookPathInPathValue(name, pathValue string) (string, bool) {
	if name == "" || strings.ContainsAny(name, `/\\`) || pathValue == "" {
		return "", false
	}
	for _, dir := range filepath.SplitList(pathValue) {
		if !filepath.IsAbs(dir) {
			continue
		}
		candidate := filepath.Join(dir, name)
		info, err := os.Stat(candidate)
		if err != nil || info.IsDir() {
			continue
		}
		if runtime.GOOS == "windows" || info.Mode().Perm()&0o111 != 0 {
			return candidate, true
		}
	}
	return "", false
}

func injectLocalVenvPath(env []string, roots []string) []string {
	if len(env) == 0 || len(roots) == 0 {
		return env
	}

	seenRoots := map[string]struct{}{}
	var uniqueRoots []string
	for _, r := range roots {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		r = filepath.Clean(r)
		if _, ok := seenRoots[r]; ok {
			continue
		}
		seenRoots[r] = struct{}{}
		uniqueRoots = append(uniqueRoots, r)
	}
	if len(uniqueRoots) == 0 {
		return env
	}

	binDir := "bin"
	if runtimeGOOS == "windows" {
		binDir = "Scripts"
	}

	seenDirs := map[string]struct{}{}
	var prefixDirs []string
	for _, root := range uniqueRoots {
		candidates := venvCandidateDirs(root, binDir)
		for _, cand := range candidates {
			info, err := os.Stat(cand)
			if err != nil || !info.IsDir() {
				continue
			}
			if _, ok := seenDirs[cand]; ok {
				continue
			}
			seenDirs[cand] = struct{}{}
			prefixDirs = append(prefixDirs, cand)
		}
	}
	if len(prefixDirs) == 0 {
		return env
	}

	sep := string(os.PathListSeparator)
	pathPrefix := envvars.Path.Name + "="
	findPath := func(env []string) (int, string) {
		for i, kv := range env {
			if rest, ok := strings.CutPrefix(kv, pathPrefix); ok {
				return i, rest
			}
		}
		return -1, ""
	}

	idx, existing := findPath(env)
	if existing != "" {
		parts := strings.Split(existing, sep)
		existingSet := map[string]struct{}{}
		for _, p := range parts {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			existingSet[p] = struct{}{}
		}
		var filteredPrefix []string
		for _, d := range prefixDirs {
			if _, ok := existingSet[d]; ok {
				continue
			}
			filteredPrefix = append(filteredPrefix, d)
		}
		prefixDirs = filteredPrefix
	}
	if len(prefixDirs) == 0 {
		return env
	}

	prefix := strings.Join(prefixDirs, sep)
	var newPath string
	if existing == "" {
		newPath = prefix
	} else {
		newPath = prefix + sep + existing
	}

	if idx >= 0 {
		env[idx] = envvars.Path.Assignment(newPath)
		return env
	}
	return append(env, envvars.Path.Assignment(newPath))
}

// shellCommand returns an *exec.Cmd that runs the given command string through
// the platform shell. POSIX invocations use Bash explicitly because pipefail
// is part of the shell contract; falling back to /bin/sh would silently make
// the command invalid on shells such as dash. If /bin/bash is unavailable,
// resolve Bash through the caller's effective PATH and otherwise leave the
// explicit /bin/bash path in place so command start fails instead of running
// with different pipeline semantics. The command's lifecycle (cancellation,
// timeout) is managed by the caller (ExecCommand) via its own process-group
// SIGTERM->SIGKILL escalation, so CommandContext is deliberately not used here.
func shellCommand(command string) *exec.Cmd {
	if runtimeGOOS == "windows" {
		return exec.Command("cmd.exe", "/c", command) //nolint:noctx // lifecycle managed by ExecCommand's process-group kill
	}
	shell := "/bin/bash"
	if _, err := shellStat(shell); err != nil {
		if resolved, err := execLookPath("bash"); err == nil {
			shell = resolved
		}
	}
	return exec.Command(shell, "-o", "pipefail", "-c", command) //nolint:noctx // lifecycle managed by ExecCommand's process-group kill
}
