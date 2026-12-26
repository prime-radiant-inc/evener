package execenv

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/execsupport/procgroup"
)

// commandRuntime is the narrow boundary between local command preparation and
// os/exec. The default implementation wraps a real *exec.Cmd; deterministic
// tests can supply a scripted implementation that exercises the same command
// plumbing without launching a helper process.
type commandRuntime interface {
	Args() []string
	Configure(commandRuntimeConfig)
	Start() error
	Wait() error
	PID() int
	ExitCode(error) (int, bool)
	Terminate()
	Kill()
}

type commandRuntimeConfig struct {
	Dir              string
	Env              []string
	ExecutablePath   string
	Stdin            io.Reader
	Stdout           io.Writer
	Stderr           io.Writer
	CombinedOutput   io.Writer
	SysProcAttr      *syscall.SysProcAttr
	Wrapper          *sandbox.Wrapper
	TerminationGrace time.Duration
	// Context is the spawn's context: a sandboxed start stops waiting for its
	// sandbox when it ends. Nil waits for the sandbox.
	Context context.Context
}

type commandRuntimeFactory interface {
	Shell(command string) commandRuntime
	Argv(name string, args ...string) commandRuntime
}

type systemCommandRuntimeFactory struct{}

// shellStdinThresholdBytes switches POSIX shell scripts approaching Linux's
// 128 KiB MAX_ARG_STRLEN limit from `bash -o pipefail -c <script>` to a
// temporary script file in the sandbox-visible scratch directory so stdin
// stays untouched while preventing fork/exec E2BIG errors on large scripts.
const shellStdinThresholdBytes = 120 << 10

func (systemCommandRuntimeFactory) Shell(command string) commandRuntime {
	rt := &systemCommandRuntime{cmd: shellCommand(command)}
	if runtimeGOOS != "windows" && len(command) >= shellStdinThresholdBytes {
		rt.oversizedScript = command
	}
	return rt
}

// Argv deliberately builds with plain exec.Command, not exec.CommandContext:
// CommandContext installs its own ctx-triggered kill (a single-process
// os.Process.Kill, not a process-group signal) that would race
// execPreparedCommand's SIGTERM->SIGKILL process-group escalation on the same
// ctx.Done(). Two independent killers on one process tree is how a git hook
// or helper child survives cancellation — execPreparedCommand must be the
// sole owner of cancellation and termination, exactly like shellCommand's
// existing (and already-documented) rationale for the shell path.
func (systemCommandRuntimeFactory) Argv(name string, args ...string) commandRuntime {
	return &systemCommandRuntime{cmd: execCommand(name, args...), argv: true} //nolint:noctx // lifecycle managed by execPreparedCommand's process-group kill
}

type systemCommandRuntime struct {
	cmd      *exec.Cmd
	admitCtx context.Context // Configure's Context: bounds the wait for a sandbox
	// argv marks a runtime that runs a program directly rather than through a
	// shell. A start failure on this route is a refusal a shell would have
	// reported as an exit status (see CommandStartError); on the shell route it
	// stays a launch failure, because bash never reached the point of reporting
	// a status of its own.
	argv bool
	// wrapped marks a runtime whose program a sandbox wrapper replaced, so
	// Start execs the wrapper. A failure there is the sandbox's, not the
	// program's refusal, and it keeps its plain start error.
	wrapped          bool
	oversizedScript  string
	scriptFile       string
	scriptErr        error
	confineErr       error
	combinedOutput   io.Writer
	outputReader     *os.File
	outputDone       chan error
	terminationGrace time.Duration
	signalName       string
	// ownsProcessGroup reports whether Configure placed the command in a
	// process group this runtime owns (Setpgid): that group is the runtime's to
	// tear down when the command ends. A caller-supplied SysProcAttr
	// (DetachCommand's Setsid) places the command outside that contract.
	ownsProcessGroup bool

	// Buffered mode owns its stdout/stderr pipes the same way streaming owns the
	// combined pipe: os/exec installs no copier of its own, a holder surviving
	// the leader is reclaimed like waitCombined does, and a copier still blocked
	// on a held-open pipe is force-closed and joined before the captured
	// buffers are read.
	bufferedStdout   io.Writer
	bufferedStderr   io.Writer
	bufferedOutputs  []*bufferedOutputPipe
	bufferedCopiers  sync.WaitGroup
	bufferedDrain    sync.Once
	bufferedDrainErr error
}

// runsArgv reports that this runtime is the argv fast path, so a start refusal
// it reports is the shell's exit status rather than a launch failure.
func (c *systemCommandRuntime) runsArgv() bool { return c.argv && !c.wrapped }

// bufferedOutputPipe is one owned stdout/stderr capture: the child writes to
// writer (an *os.File it inherits directly, so os/exec installs no copier of
// its own) and a goroutine copies reader into destination. finished closes once
// that copier has run, and done carries its error.
type bufferedOutputPipe struct {
	destination io.Writer
	reader      *os.File
	writer      *os.File
	finished    chan struct{}
	done        chan error
}

// bufferedOutputDrainer is the optional commandRuntime capability
// execPreparedCommand invokes as a completion barrier when Wait is still
// outstanding: it force-closes and joins the owned buffered copiers so the
// captured buffers are safe to read.
type bufferedOutputDrainer interface {
	drainBufferedOutput() error
}

var _ bufferedOutputDrainer = (*systemCommandRuntime)(nil)

type commandOutputWriteError struct {
	err error
}

func (e *commandOutputWriteError) Error() string { return e.err.Error() }

func (e *commandOutputWriteError) Unwrap() error { return e.err }

type commandOutputWriter struct {
	destination io.Writer
}

func (w commandOutputWriter) Write(p []byte) (int, error) {
	n, err := w.destination.Write(p)
	if err != nil {
		return n, &commandOutputWriteError{err: err}
	}
	return n, nil
}

var processExitCode = (*exec.ExitError).ExitCode

func (c *systemCommandRuntime) Args() []string { return c.cmd.Args }

func (c *systemCommandRuntime) Configure(config commandRuntimeConfig) {
	c.cmd.Dir = config.Dir
	c.cmd.Stdin = config.Stdin
	if c.oversizedScript != "" && len(c.cmd.Args) >= 4 && c.cmd.Args[len(c.cmd.Args)-2] == "-c" {
		scriptPath, err := writeOversizedScriptFile(oversizedScriptDir(config), c.oversizedScript)
		c.oversizedScript = ""
		if err != nil {
			c.scriptErr = err
		} else {
			c.scriptFile = scriptPath
			args := append([]string(nil), c.cmd.Args[:len(c.cmd.Args)-2]...)
			args = append(args, "--", scriptPath)
			c.cmd.Args = args
		}
	}
	if config.SysProcAttr != nil {
		c.cmd.SysProcAttr = config.SysProcAttr
		c.ownsProcessGroup = false
	} else {
		c.cmd.SysProcAttr = procgroup.SysProcAttr()
		c.ownsProcessGroup = true
	}
	c.cmd.Env = config.Env
	if config.ExecutablePath != "" {
		c.cmd.Path = config.ExecutablePath
		c.cmd.Err = nil
	}
	if c.argv && config.Wrapper != nil && !strings.Contains(c.cmd.Args[0], "/") {
		c.keepAbsolutePathEntries()
	}
	c.confineErr = wrapCommandForSandbox(c.cmd, config.Wrapper, config.Dir)
	c.admitCtx = config.Context
	if c.admitCtx == nil {
		c.admitCtx = context.Background()
	}
	c.wrapped = config.Wrapper != nil
	c.terminationGrace = config.TerminationGrace
	if config.CombinedOutput == nil {
		c.cmd.Stdout = config.Stdout
		c.cmd.Stderr = config.Stderr
		c.bufferedStdout = config.Stdout
		c.bufferedStderr = config.Stderr
	} else {
		c.combinedOutput = config.CombinedOutput
	}
}

// keepAbsolutePathEntries drops the empty and relative entries from the PATH of a
// directly run bare name. A sandbox launcher searches that PATH for it itself,
// with the sandbox's own view of the files, so the name can't be resolved for it
// here. With no entry left the program can't be found, and it doesn't start: the
// launcher would read an empty PATH as the working directory.
func (c *systemCommandRuntime) keepAbsolutePathEntries() {
	if pathEntriesAreAbsolute(c.cmd.Env) {
		return
	}
	pathPrefix := envvars.Path.Name + "="
	env := slices.Clone(c.cmd.Env)
	for i, kv := range slices.Backward(env) {
		value, ok := strings.CutPrefix(kv, pathPrefix)
		if !ok {
			continue
		}
		dirs := slices.DeleteFunc(filepath.SplitList(value), func(dir string) bool { return !filepath.IsAbs(dir) })
		env[i] = pathPrefix + strings.Join(dirs, string(os.PathListSeparator))
		if len(dirs) == 0 && c.cmd.Err == nil {
			c.cmd.Err = &exec.Error{Name: c.cmd.Args[0], Err: exec.ErrNotFound}
		}
		break
	}
	c.cmd.Env = env
}

// Start starts the command and, when it is sandboxed, admits it (Admit). A
// refused sandbox was killed before it ran anything; Start reaps it and returns
// the refusal.
func (c *systemCommandRuntime) Start() error {
	err := c.start()
	if admitErr := sandbox.Admit(c.admitCtx, c.cmd); admitErr != nil && err == nil {
		_ = c.Wait()
		return admitErr
	}
	return err
}

func (c *systemCommandRuntime) start() error {
	if c.scriptErr != nil {
		return c.scriptErr
	}
	if c.confineErr != nil {
		c.removeScriptFile()
		return c.confineErr
	}
	var err error
	if c.combinedOutput != nil {
		err = c.startCombined()
	} else if !bufferedCaptureNeedsPipe(c.bufferedStdout) && !bufferedCaptureNeedsPipe(c.bufferedStderr) {
		err = c.cmd.Start()
	} else {
		err = c.startBuffered()
	}
	if err != nil {
		c.removeScriptFile()
	}
	return err
}

func (c *systemCommandRuntime) removeScriptFile() {
	if c.scriptFile != "" {
		_ = os.Remove(c.scriptFile)
		c.scriptFile = ""
	}
}

func resolveScriptDir(dir, base string) string {
	if dir == "" {
		return ""
	}
	if !filepath.IsAbs(dir) {
		if base != "" {
			dir = filepath.Join(base, dir)
		}
		if abs, err := filepath.Abs(dir); err == nil {
			return abs
		}
	}
	return filepath.Clean(dir)
}

func oversizedScriptDir(config commandRuntimeConfig) string {
	if config.Wrapper != nil {
		if dir := strings.TrimSpace(config.Wrapper.ScratchDir()); dir != "" {
			return resolveScriptDir(dir, "")
		}
	}
	for _, key := range []string{"EVENER_SCRATCH_DIR=", "TMPDIR="} {
		for _, kv := range config.Env {
			if val, ok := strings.CutPrefix(kv, key); ok {
				if dir := strings.TrimSpace(val); dir != "" {
					return resolveScriptDir(dir, config.Dir)
				}
			}
		}
	}
	return resolveScriptDir(os.TempDir(), "")
}

func writeOversizedScriptFile(dir, script string) (string, error) {
	if dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", fmt.Errorf("prepare script dir %q: %w", dir, err)
		}
	}
	f, err := os.CreateTemp(dir, ".evener-cmd-*.sh")
	if err != nil {
		return "", fmt.Errorf("create oversized script file: %w", err)
	}
	path := f.Name()
	if _, err := f.WriteString(script); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", fmt.Errorf("write oversized script file: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", fmt.Errorf("close oversized script file: %w", err)
	}
	return path, nil
}

// bufferedCaptureNeedsPipe reports whether a buffered destination requires an
// owned pipe. An *os.File (the detached-command /dev/null stdio) is passed
// straight to the child by os/exec with no copier, so it stays untouched; any
// other writer (the bytes.Buffer capture) needs a copier we can close and join.
func bufferedCaptureNeedsPipe(destination io.Writer) bool {
	if destination == nil {
		return false
	}
	_, isFile := destination.(*os.File)
	return !isFile
}

func (c *systemCommandRuntime) startCombined() error {
	reader, writer, err := os.Pipe()
	if err != nil {
		return err
	}
	c.cmd.Stdout = writer
	c.cmd.Stderr = writer
	if err := c.cmd.Start(); err != nil {
		_ = reader.Close()
		_ = writer.Close()
		return err
	}
	_ = writer.Close()

	c.outputReader = reader
	c.outputDone = make(chan error, 1)
	go func() {
		streamOutputCopyStart()
		_, copyErr := io.Copy(commandOutputWriter{destination: c.combinedOutput}, reader)
		c.outputDone <- copyErr
	}()
	return nil
}

// startBuffered installs owned stdout/stderr pipes before Start and starts one
// copier per non-nil destination once the child holds the only write end. An
// inherited *os.File makes os/exec pass the fd straight through, so Wait
// returns on process exit instead of blocking on a copier, and the copier is
// ours to close and join.
func (c *systemCommandRuntime) startBuffered() error {
	for _, target := range []struct {
		destination io.Writer
		fd          *io.Writer
	}{
		{c.bufferedStdout, &c.cmd.Stdout},
		{c.bufferedStderr, &c.cmd.Stderr},
	} {
		if !bufferedCaptureNeedsPipe(target.destination) {
			continue
		}
		reader, writer, err := os.Pipe()
		if err != nil {
			c.closeUnstartedBufferedPipes()
			c.bufferedOutputs = nil
			return err
		}
		*target.fd = writer
		c.bufferedOutputs = append(c.bufferedOutputs, &bufferedOutputPipe{
			destination: target.destination,
			reader:      reader,
			writer:      writer,
			finished:    make(chan struct{}),
			done:        make(chan error, 1),
		})
	}
	if err := c.cmd.Start(); err != nil {
		c.closeUnstartedBufferedPipes()
		c.bufferedOutputs = nil
		return err
	}
	for _, pipe := range c.bufferedOutputs {
		_ = pipe.writer.Close()
		pipe.writer = nil
		c.bufferedCopiers.Add(1)
		go func(p *bufferedOutputPipe) {
			defer c.bufferedCopiers.Done()
			defer close(p.finished)
			_, copyErr := io.Copy(commandOutputWriter{destination: p.destination}, p.reader)
			p.done <- copyErr
		}(pipe)
	}
	return nil
}

func (c *systemCommandRuntime) closeUnstartedBufferedPipes() {
	for _, pipe := range c.bufferedOutputs {
		_ = pipe.reader.Close()
		if pipe.writer != nil {
			_ = pipe.writer.Close()
		}
	}
}

// drainBufferedOutput is the execPreparedCommand completion barrier: Wait is
// still outstanding, so the process group has already been signaled. Join the
// owned copiers with the force-close fallback but do not signal again.
func (c *systemCommandRuntime) drainBufferedOutput() error {
	return c.joinBufferedOutput(false)
}

// waitBuffered is the Wait-side join: the leader was reaped, so a buffered pipe
// still open means a descendant inherited it. Like waitCombined, background
// commands stay owned by Evener, so terminate the group before force-closing.
func (c *systemCommandRuntime) waitBuffered(processErr error) error {
	return commandWaitError(processErr, c.joinBufferedOutput(true), nil)
}

// joinBufferedOutput joins the owned buffered copiers so the captured buffers
// are stable, running once no matter which caller arrives first. It gives the
// copiers terminationGrace to reach EOF; when escalate is set and a pipe stays
// open, a live holder remains after the leader was reaped, so it mirrors
// waitCombined's SIGTERM/SIGKILL group escalation before the final force-close.
// The first genuine copy error wins; forcedCloseOutputError suppresses the
// close-induced read error.
func (c *systemCommandRuntime) joinBufferedOutput(escalate bool) error {
	c.bufferedDrain.Do(func() {
		if !c.awaitBufferedCopiers(c.terminationGrace) && escalate {
			c.Terminate()
			if !c.awaitBufferedCopiers(c.terminationGrace) {
				c.Kill()
				c.awaitBufferedCopiers(killedWriterDrainWindow)
			}
		}
		c.bufferedDrainErr = c.collectBufferedOutput()
	})
	return c.bufferedDrainErr
}

// awaitBufferedCopiers reports whether every owned copier finished within
// timeout. It waits on the copier WaitGroup rather than polling the pipes.
func (c *systemCommandRuntime) awaitBufferedCopiers(timeout time.Duration) bool {
	finished := make(chan struct{})
	go func() {
		c.bufferedCopiers.Wait()
		close(finished)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-finished:
		return true
	case <-timer.C:
		return false
	}
}

// collectBufferedOutput force-closes the readers to end any copier still
// blocked on a held-open pipe, then joins them all and returns the first
// genuine copy error.
func (c *systemCommandRuntime) collectBufferedOutput() error {
	var copyErr error
	for _, pipe := range c.bufferedOutputs {
		_ = pipe.reader.Close()
		<-pipe.finished
		err := <-pipe.done
		if copyErr == nil {
			copyErr = c.forcedCloseOutputError(err)
		}
	}
	return copyErr
}

func (c *systemCommandRuntime) Wait() error {
	defer c.removeScriptFile()
	processErr := c.cmd.Wait()
	c.signalName = processSignalName(c.cmd.ProcessState)
	// The leader is reaped: any process still in its group is a descendant
	// teardown owes, whether or not it holds an inherited output pipe.
	defer c.reapProcessGroup()
	if c.outputDone != nil {
		return c.waitCombined(processErr)
	}
	if len(c.bufferedOutputs) > 0 {
		return c.waitBuffered(processErr)
	}
	return processErr
}

func (c *systemCommandRuntime) waitCombined(processErr error) error {
	outputDone, outputErr := c.outputResult()
	if outputDone && outputErr == nil {
		_ = c.outputReader.Close()
		return processErr
	}

	pipeClosed, canSignalGroup, pipeErr := waitForStreamPipeClose(c.outputReader, 0)
	if pipeErr != nil || pipeClosed {
		return c.drainClosedPipe(processErr, outputDone, outputErr, pipeErr)
	}
	if !canSignalGroup {
		return c.forceCloseOutput(processErr, outputDone, outputErr)
	}

	// Background commands remain owned by Evener. A live pipe writer after the
	// leader exits is a managed descendant; only DetachCommand disowns one.
	c.Terminate()
	pipeClosed, _, pipeErr = waitForStreamPipeClose(c.outputReader, c.terminationGrace)
	if pipeErr != nil || pipeClosed {
		return c.drainClosedPipe(processErr, outputDone, outputErr, pipeErr)
	}
	c.Kill()
	// A SIGKILL'd group releases the pipe as the kernel reaps it, which runs
	// the copier to EOF; wait for it so output the leader wrote before exiting
	// is delivered. Closing the reader first would truncate whatever the copier
	// had not read yet. The window is bounded so an unkillable writer cannot
	// hang Wait.
	if !outputDone {
		drainTimer := time.NewTimer(killedWriterDrainWindow)
		defer drainTimer.Stop()
		select {
		case outputErr = <-c.outputDone:
			outputDone = true
		case <-drainTimer.C:
		}
	}
	if outputDone {
		_ = c.outputReader.Close()
		return commandWaitError(processErr, outputErr, nil)
	}
	return c.forceCloseOutput(processErr, outputDone, outputErr)
}

// killedWriterDrainWindow bounds how long Wait allows a SIGKILL'd process group
// to release the output pipe before force-closing the reader. Kernel teardown
// normally closes the pipe within milliseconds; the bound only matters for a
// writer stuck beyond SIGKILL (for example uninterruptible sleep).
const killedWriterDrainWindow = 2 * time.Second

// drainClosedPipe finishes Wait once the output pipe closed (or polling it
// failed): join the copier before closing the reader so buffered output is
// delivered, except after a poll failure, where closing first unblocks the
// copier.
func (c *systemCommandRuntime) drainClosedPipe(processErr error, outputDone bool, outputErr, pipeErr error) error {
	if pipeErr != nil {
		_ = c.outputReader.Close()
		if !outputDone {
			outputErr = <-c.outputDone
		}
		return commandWaitError(processErr, outputErr, pipeErr)
	}
	if !outputDone {
		outputErr = <-c.outputDone
	}
	_ = c.outputReader.Close()
	return commandWaitError(processErr, outputErr, nil)
}

// forceCloseOutput abandons a still-open pipe writer: close the reader to end
// the copier, then suppress the local-close error it reports.
func (c *systemCommandRuntime) forceCloseOutput(processErr error, outputDone bool, outputErr error) error {
	_ = c.outputReader.Close()
	if !outputDone {
		outputErr = <-c.outputDone
	}
	return commandWaitError(processErr, c.forcedCloseOutputError(outputErr), nil)
}

func (c *systemCommandRuntime) outputResult() (bool, error) {
	select {
	case err := <-c.outputDone:
		return true, err
	default:
		return false, nil
	}
}

func (c *systemCommandRuntime) forcedCloseOutputError(err error) error {
	if _, ok := errors.AsType[*commandOutputWriteError](err); ok {
		return err
	}
	if errors.Is(err, os.ErrClosed) {
		return nil
	}
	return err
}

func commandWaitError(processErr, outputErr, lifecycleErr error) error {
	if outputErr != nil {
		return outputErr
	}
	if lifecycleErr != nil {
		return lifecycleErr
	}
	return processErr
}

func (c *systemCommandRuntime) PID() int {
	if c.cmd.Process == nil {
		return 0
	}
	return c.cmd.Process.Pid
}

func (c *systemCommandRuntime) ExitCode(err error) (int, bool) {
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return processExitCode(exitErr), true
	}
	return 0, false
}

// SignalName reports the signal recorded in the child's wait status. It is an
// optional command-runtime capability so scripted and non-local runtimes keep
// the existing commandRuntime contract. Wait must have returned first.
func (c *systemCommandRuntime) SignalName() string { return c.signalName }

func cmdSignalName(cmd commandRuntime) string {
	reporter, ok := cmd.(interface{ SignalName() string })
	if !ok {
		return ""
	}
	return reporter.SignalName()
}

func (c *systemCommandRuntime) Terminate() { procgroup.Terminate(c.PID()) }

func (c *systemCommandRuntime) Kill() { procgroup.Kill(c.PID()) }

// reapProcessGroup finishes teardown once the leader is reaped. Descendants
// are owned by Evener until the command ends, and Wait's drain arms have only
// one trigger for signaling the group: an inherited output pipe still held
// open. A descendant that redirects its own output (go run server >log 2>&1
// &, #5468) closes every inherited write end, so no drain arm signals it and
// it survives the command — reparented to pid 1, still holding its port or
// other resources. Killing the group after the reap reaches exactly the
// members teardown owes. A pipe writer outside the group is not a member and
// stays untouched (the force-close paths own it), and a detached command runs
// in its own session, outside this group.
func (c *systemCommandRuntime) reapProcessGroup() {
	if !c.ownsProcessGroup {
		return
	}
	procgroup.KillGroupAfterReap(c.PID())
}

// wrapCommandForSandbox empties ExtraFiles so a spawned process inherits no
// evener fds beyond stdio, and in a sandboxed session raises the env floor and
// confines cmd. Confinement attaches private fds, which Start's Admit closes.
func wrapCommandForSandbox(cmd *exec.Cmd, wrapper *sandbox.Wrapper, dir string) error {
	cmd.ExtraFiles = nil
	if wrapper == nil {
		return nil
	}
	cmd.Env = sandbox.ApplyEnvFloor(cmd.Env, wrapper.Policy(), wrapper.SessionDirs(), dir)
	return wrapper.Confine(cmd, dir)
}
