//go:build linux || darwin

package execenv

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sys/unix"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/execsupport/procgroup"
	"primeradiant.com/evener/internal/e2ecap"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/internal/testwait"
)

func TestCommandEnvironmentSessionApps(t *testing.T) {
	e := cacheTestEnv(t)
	key := envvars.EVENERAppsDir.Name
	e.inheritedEnv = func() []string { return []string{key + "=inherited"} }
	for _, extra := range []map[string]string{nil, {key: "override"}} {
		if got := e.commandEnvironment(extra); countKey(got, key) != 0 {
			t.Fatalf("unbound command environment leaked %s", key)
		}
	}
	if err := e.BindAppsDir(t.TempDir(), "sessions/test/apps"); err != nil {
		t.Fatal(err)
	}
	defer e.CloseAppsDir()
	extra := map[string]string{key: "override"}
	for _, vars := range []map[string]string{nil, extra} {
		got := e.commandEnvironment(vars)
		if countKey(got, key) != 1 || envToMap(got)[key] != e.AppsDir() {
			t.Fatalf("app directory = %q", envToMap(got)[key])
		}
	}
	if extra[key] != "override" {
		t.Fatal("modified caller environment")
	}
}

func TestSessionApps(t *testing.T) {
	state := t.TempDir()
	root := testfs.CanonicalTempDir(t)
	for _, writable := range []bool{true, false} {
		e := NewLocalExecutionEnvironment(root)
		scope := sandbox.AccessScope{Read: sandbox.ReadWorktreeOnly, ReadRoots: []string{root}}
		if writable {
			scope.WriteRoots = []string{root}
		}
		e.Sandbox = &sandbox.ResolvedPolicy{Mode: sandbox.ModeRestricted, FileTool: scope, Spawned: scope, WriteBlocked: !writable}
		if err := e.BindAppsDir(state, "sessions/session/apps"); err != nil {
			t.Fatal(err)
		}
		dir := e.AppsDir()
		path := filepath.Join(dir, "counter.html")
		if e.EnsureCommandWorkingDirectory(dir) != nil || e.EnsureCommandWorkingDirectory(filepath.Dir(dir)) == nil {
			t.Fatal("cwd scope")
		}
		if !slices.Contains(e.commandEnvironment(nil), envvars.EVENERAppsDir.Assignment(dir)) {
			t.Fatal("missing export")
		}
		if _, err := e.WriteFile(path, "one"); (err == nil) != writable {
			t.Fatalf("write %t: %v", writable, err)
		}
		if writable {
			if _, err := e.EditFile(path, "one", "two", false); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("counter.html", filepath.Join(dir, "link.html")); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := e.ReadFile(path, nil, nil); err != nil {
			t.Fatal(err)
		}
		if entries, err := e.ListDirectory(dir, 1); err != nil || len(entries) == 0 {
			t.Fatalf("list %v %v", entries, err)
		}
		if found, err := e.Glob(context.Background(), "*.html", dir); err != nil || len(found) == 0 {
			t.Fatalf("glob %v %v", found, err)
		}
		if !slices.Contains(e.Sandbox.Spawned.ReadRoots, dir) || slices.Contains(e.Sandbox.Spawned.WriteRoots, dir) != writable {
			t.Fatal("spawn scope")
		}
		hits, err := e.Grep(context.Background(), "two", dir, "*.html", false, 10, "files_with_matches")
		if err != nil || !strings.Contains(hits, "counter.html") {
			t.Fatalf("grep: %q %v", hits, err)
		}
		p := *e.Sandbox
		p.Backend = sandbox.BackendBwrap
		w, err := sandbox.NewWrapper(p, "/usr/bin/bwrap", sandbox.SessionDirs{})
		if err != nil {
			t.Fatal(err)
		}
		e.Wrapper = w
		if got := envToMap(e.commandEnvironment(nil))[envvars.EVENERAppsDir.Name]; got != dir {
			t.Fatalf("sandboxed directory = %q", got)
		}
		args := w.Wrap([]string{"true"}, root)
		hasBind := func(flag string) bool {
			for i := 0; i+2 < len(args); i++ {
				if args[i] == flag && args[i+1] == dir && args[i+2] == dir {
					return true
				}
			}
			return false
		}
		// A writable directory is bound writable alone; a read-only one read-only.
		if hasBind("--ro-bind") == writable || hasBind("--bind") != writable {
			t.Fatalf("incorrect apps bind: %v", args)
		}
		_, params := sandbox.SeatbeltPolicy(p, sandbox.SessionDirs{}, func(s string) string { return s })
		read, write := false, false
		for _, p := range params {
			if p.Path == dir {
				read = read || strings.HasPrefix(p.Key, "READABLE_ROOT_")
				write = write || strings.HasPrefix(p.Key, "WRITABLE_ROOT_")
			}
		}
		if !read || write != writable {
			t.Fatalf("incorrect seatbelt params: %v", params)
		}
		f, err := e.OpenHTMLApp("counter.html")
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(f)
		f.Close()
		if err != nil || string(b) != "two" {
			t.Fatalf("display %q %v", b, err)
		}
		if f, err := e.OpenHTMLApp("link.html"); err == nil {
			f.Close()
			t.Fatal("symlink accepted")
		}
		e.Cleanup()
	}
}

// drainingCommandRuntime models the SAFE-06 hazard deterministically: Wait stays
// outstanding after cancellation (as it does when a writer outside the command's
// process group holds the output pipe open), while a copier keeps writing into
// the captured buffer until a drain/close stops and joins it. It records whether
// the drain ran so a regression can assert the buffers are never read before it.
type drainingCommandRuntime struct {
	inertCommandRuntime
	config commandRuntimeConfig

	pid            int
	startCalls     int
	waitCalls      int
	terminateCalls int
	killCalls      int
	drainCalls     int

	waitBlock  chan struct{}
	waitDone   chan struct{}
	drained    chan struct{}
	copierDone chan struct{}

	drainOnce  sync.Once
	waitOnce   sync.Once
	copierOnce sync.Once
}

func newDrainingCommandRuntime() *drainingCommandRuntime {
	return &drainingCommandRuntime{
		pid:        4242,
		waitBlock:  make(chan struct{}),
		waitDone:   make(chan struct{}),
		drained:    make(chan struct{}),
		copierDone: make(chan struct{}),
	}
}

func (c *drainingCommandRuntime) Configure(config commandRuntimeConfig) { c.config = config }

func (c *drainingCommandRuntime) Start() error {
	c.startCalls++
	if c.config.Stdout != nil {
		go func() {
			defer c.copierOnce.Do(func() { close(c.copierDone) })
			for {
				select {
				case <-c.drained:
					return
				default:
					_, _ = c.config.Stdout.Write([]byte("copier"))
				}
			}
		}()
	}
	return nil
}

func (c *drainingCommandRuntime) Wait() error {
	c.waitCalls++
	<-c.waitBlock
	c.waitOnce.Do(func() { close(c.waitDone) })
	return nil
}

func (c *drainingCommandRuntime) PID() int { return c.pid }

func (c *drainingCommandRuntime) Terminate() { c.terminateCalls++ }

func (c *drainingCommandRuntime) Kill() { c.killCalls++ }

// drainBufferedOutput mirrors the production runtime's bounded join: it stops
// the copier and waits for it to exit before returning, so any buffer access
// after the drain cannot race a live write.
func (c *drainingCommandRuntime) drainBufferedOutput() error {
	c.drainCalls++
	c.drainOnce.Do(func() { close(c.drained) })
	<-c.copierDone
	return nil
}

// The fake must satisfy the same optional capability production is asserted
// against; a signature drift here is what let an earlier revision pass while
// the production barrier silently failed to engage.
var _ bufferedOutputDrainer = (*drainingCommandRuntime)(nil)

type drainingCommandFactory struct{ runtime *drainingCommandRuntime }

func (f drainingCommandFactory) Shell(string) commandRuntime { return f.runtime }

func (f drainingCommandFactory) Argv(string, ...string) commandRuntime { return f.runtime }

// TestExecArgvDrainsBufferedOutputBeforeReadingWhenWaitOutstanding pins the
// completion barrier for SAFE-06: when cancellation leaves Wait outstanding
// after the bounded termination waits, execPreparedCommand must force-close and
// join the runtime's buffered output copier before reading the captured buffers
// (and before releasing PID ownership on return). Without the barrier the code
// reads the buffers while the copier is still writing them — an unsynchronized
// race — and the drain is never requested.
func TestExecArgvDrainsBufferedOutputBeforeReadingWhenWaitOutstanding(t *testing.T) {
	root := t.TempDir()
	command := newDrainingCommandRuntime()
	t.Cleanup(func() {
		// Release the deliberately-outstanding Wait and copier so nothing leaks
		// past the test; both are idempotent once the barrier already ran.
		command.drainOnce.Do(func() { close(command.drained) })
		close(command.waitBlock)
		<-command.copierDone
	})

	env := NewLocalExecutionEnvironment(root)
	env.EnvPolicy = EnvPolicyNone
	env.commandFactory = drainingCommandFactory{runtime: command}
	grace := 20 * time.Millisecond
	env.terminationGrace = &grace

	ctx, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()

	result, err := env.ExecArgv(ctx, "tool", nil, 10_000, "", nil)
	if err == nil {
		t.Fatal("ExecArgv err = nil, want the cancellation error")
	}
	if command.drainCalls != 1 {
		t.Fatalf("drain calls = %d, want 1: buffered output must be drained before the buffers are read", command.drainCalls)
	}
	select {
	case <-command.waitDone:
		t.Fatal("Wait returned; the test never exercised the abandoned-copier path")
	default:
	}
	if command.terminateCalls != 1 || command.killCalls != 1 {
		t.Fatalf("termination signals terminate=%d kill=%d, want 1/1", command.terminateCalls, command.killCalls)
	}
	// The drain joined the copier, so reading the buffers here is race-free and
	// the captured output is the copier's, not a torn read.
	if !strings.Contains(result.Stdout, "copier") {
		t.Fatalf("buffered stdout = %q, want the copier's drained output", result.Stdout)
	}
}

// TestExecCommandBufferedReturnsWhenChildHoldsOutputPipe exercises the owned
// buffered lifecycle end to end: a same-group child inherits stdout and outlives
// its leader for far longer than the command's grace. Before the owned-pipe
// change os/exec's own copier kept Wait blocked on the still-open pipe for the
// child's whole lifetime; now the runtime owns the pipe, terminates the group
// within the termination grace (mirroring streaming), reclaims the child, and
// still captures the leader's output.
func TestExecCommandBufferedReturnsWhenChildHoldsOutputPipe(t *testing.T) {
	env := NewLocalExecutionEnvironment(t.TempDir())
	grace := 200 * time.Millisecond
	env.terminationGrace = &grace

	done := make(chan ExecResult, 1)
	start := time.Now()
	go func() {
		res, _ := env.ExecCommand(context.Background(), `sleep 300 & echo CHILD=$!; printf 'LEADER\n'`, 30_000, "", nil)
		done <- res
	}()

	var childPID int
	select {
	case res := <-done:
		if !strings.Contains(res.Stdout, "LEADER") {
			t.Fatalf("buffered stdout = %q, want the leader's output", res.Stdout)
		}
		if rest, ok := strings.CutPrefix(res.Stdout, "CHILD="); ok {
			fields := strings.Fields(rest)
			if len(fields) > 0 {
				childPID, _ = strconv.Atoi(fields[0])
			}
		}
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Fatalf("buffered ExecCommand took %s; a child holding the pipe should be reclaimed within the grace, not run for its 300s lifetime", elapsed)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("buffered ExecCommand did not return while a same-group child held the output pipe")
	}

	if childPID <= 0 {
		t.Fatal("did not capture the backgrounded child pid")
	}
	t.Cleanup(func() { _ = syscall.Kill(childPID, syscall.SIGKILL) })
	testwait.UntilSeen(t, "the backgrounded child to be reclaimed after buffered Wait", func() (bool, string) {
		err := syscall.Kill(childPID, 0)
		if err == nil {
			return false, "still alive"
		}
		return err == syscall.ESRCH, err.Error()
	})
}

// TestCommandRuntimeFactoryDrivesExecArgvWithoutForking pins the narrow command
// boundary used by deterministic fuzz programs. It proves the real ExecArgv
// plumbing configures and consumes a scripted runtime rather than requiring a
// helper process or an ambient executable.
func TestCommandRuntimeFactoryDrivesExecArgvWithoutForking(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		command := &scriptedCommandRuntime{
			args:   []string{"tool", "--check"},
			stdout: "scripted stdout",
			stderr: "scripted stderr",
			pid:    4242,
		}
		env := NewLocalExecutionEnvironment(root)
		env.EnvPolicy = EnvPolicyNone
		env.commandFactory = scriptedCommandFactory{argv: command}

		result, err := env.ExecArgv(context.Background(), "tool", []string{"--check"}, 100, "", map[string]string{"VISIBLE": "yes"})
		if err != nil {
			t.Fatalf("ExecArgv: %v", err)
		}
		if result.Stdout != command.stdout || result.Stderr != command.stderr || result.ExitCode != 0 {
			t.Fatalf("ExecArgv result = %+v", result)
		}
		if command.config.Dir != root {
			t.Fatalf("runtime dir = %q, want %q", command.config.Dir, root)
		}
		if !strings.Contains(strings.Join(command.config.Env, "\n"), "VISIBLE=yes") {
			t.Fatalf("runtime env = %v, want explicit variable", command.config.Env)
		}
		if command.startCalls != 1 || command.waitCalls != 1 {
			t.Fatalf("runtime lifecycle start=%d wait=%d, want 1/1", command.startCalls, command.waitCalls)
		}
	})
}

// TestSystemCommandRuntimeConfigurationMatchesDirectCommandSetup locks the
// production adapter to the direct *exec.Cmd configuration it replaced. It does
// not start a command: argv, cwd, environment, stdin, process attributes, and fd
// hygiene are all inspectable before exec, which keeps this regression
// deterministic. The comparison target is exec.Command, not
// exec.CommandContext: Argv must not carry its own ctx-triggered kill (see
// Argv's doc comment) — this pins that exec.Command, not exec.CommandContext,
// is what actually gets built.
func TestSystemCommandRuntimeConfigurationMatchesDirectCommandSetup(t *testing.T) {
	root := t.TempDir()
	command := "printf runtime"
	configured := systemCommandRuntimeFactory{}.Argv("/fixture/shell", "-c", command).(*systemCommandRuntime)
	direct := exec.Command("/fixture/shell", "-c", command)
	stdin := strings.NewReader("runtime input")
	sysProcAttr := &syscall.SysProcAttr{Setsid: true}

	config := commandRuntimeConfig{
		Dir:            root,
		Env:            []string{"PATH=/fixture/bin", "VISIBLE=yes"},
		ExecutablePath: "/fixture/bin/sh",
		Stdin:          stdin,
		SysProcAttr:    sysProcAttr,
	}
	configured.Configure(config)

	direct.Dir = config.Dir
	direct.Stdin = config.Stdin
	direct.SysProcAttr = config.SysProcAttr
	direct.Env = config.Env
	direct.Path = config.ExecutablePath
	direct.Err = nil
	if err := wrapCommandForSandbox(direct, nil, config.Dir); err != nil {
		t.Fatal(err)
	}

	got := configured.cmd
	if got.Path != direct.Path || got.Dir != direct.Dir || !reflect.DeepEqual(got.Args, direct.Args) || !reflect.DeepEqual(got.Env, direct.Env) {
		t.Fatalf("runtime command differs from direct setup:\n got=%+v\nwant=%+v", got, direct)
	}
	if got.Stdin != direct.Stdin {
		t.Fatalf("runtime stdin = %v, want %v", got.Stdin, direct.Stdin)
	}
	if !reflect.DeepEqual(got.SysProcAttr, direct.SysProcAttr) {
		t.Fatalf("runtime SysProcAttr = %#v, want %#v", got.SysProcAttr, direct.SysProcAttr)
	}
	if got.ExtraFiles != nil || direct.ExtraFiles != nil {
		t.Fatalf("runtime fd hygiene got=%v want=%v", got.ExtraFiles, direct.ExtraFiles)
	}
}

func TestSystemCommandRuntimeConfigurationDefaultsToManagedProcessGroup(t *testing.T) {
	configured := systemCommandRuntimeFactory{}.Argv("/fixture/shell").(*systemCommandRuntime)
	configured.Configure(commandRuntimeConfig{})

	want := procgroup.SysProcAttr()
	if !reflect.DeepEqual(configured.cmd.SysProcAttr, want) {
		t.Fatalf("runtime default SysProcAttr = %#v, want %#v", configured.cmd.SysProcAttr, want)
	}
}

// TestStartRefusalAppliesOnlyToTheUnwrappedArgvRoute pins the two routes whose
// start failure must stay a plain error. The shell route is bash itself: a
// failed exec there never reached a status of bash's own, so borrowing 126 or
// 127 would invent an outcome. The sandbox-wrapped route execs bwrap (or
// sandbox-exec) in place of the program, so its errno describes the wrapper —
// reporting it as the program's refusal would name the wrong thing, which is the
// defect the mapping removes.
func TestStartRefusalAppliesOnlyToTheUnwrappedArgvRoute(t *testing.T) {
	t.Parallel()
	startErr := &fs.PathError{Op: "fork/exec", Path: "/fixture/tool", Err: syscall.EACCES}

	shell := systemCommandRuntimeFactory{}.Shell("/fixture/tool")
	shell.Configure(commandRuntimeConfig{})
	if refusal := refusedStart(shell, startErr); refusal != nil {
		t.Fatalf("shell route refusal = %+v, want the plain start error", refusal)
	}

	wrapped := systemCommandRuntimeFactory{}.Argv("/fixture/tool")
	facts := sandbox.HostFacts{OS: "linux", Home: "/home/fixture", BwrapPath: "/usr/bin/bwrap", BwrapCapable: true}
	policy, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite}, facts, "/work")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	wrapper, err := sandbox.NewWrapper(policy, "/usr/bin/bwrap", sandbox.SessionDirs{Scratch: "/session/tmp"})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	wrapped.Configure(commandRuntimeConfig{Dir: "/work", Wrapper: wrapper})
	if refusal := refusedStart(wrapped, startErr); refusal != nil {
		t.Fatalf("wrapped argv refusal = %+v, want the wrapper's own start error", refusal)
	}

	// The same runtime without a wrapper reports the refusal, so the exclusion
	// above is the wrapper and not something else about the route.
	plain := systemCommandRuntimeFactory{}.Argv("/fixture/tool")
	plain.Configure(commandRuntimeConfig{Dir: "/work"})
	refusal := refusedStart(plain, startErr)
	if refusal == nil || refusal.Status != shellStatusNoExec {
		t.Fatalf("plain argv refusal = %+v, want status %d", refusal, shellStatusNoExec)
	}
}

// TestCleanupUsesTrackedCommandRuntime ensures the runtime boundary remains the
// owner of process-group teardown after command execution became injectable. A
// zero PID makes the pre-fix raw syscall path a harmless no-op, while the
// scripted runtime records the behavior Cleanup is required to dispatch.
func TestCleanupUsesTrackedCommandRuntime(t *testing.T) {
	env := NewLocalExecutionEnvironment(t.TempDir())
	zeroGrace := time.Duration(0)
	env.terminationGrace = &zeroGrace
	command := &scriptedCommandRuntime{pid: 0}
	env.runningPIDs.Store(command.pid, command)

	env.Cleanup()

	if command.terminateCalls != 1 || command.killCalls != 1 {
		t.Fatalf("Cleanup runtime signals terminate=%d kill=%d, want 1/1", command.terminateCalls, command.killCalls)
	}
}

type scriptedCommandFactory struct {
	argv *scriptedCommandRuntime
}

func (f scriptedCommandFactory) Shell(string) commandRuntime { return f.argv }

func (f scriptedCommandFactory) Argv(string, ...string) commandRuntime {
	return f.argv
}

type scriptedCommandRuntime struct {
	inertCommandRuntime
	args           []string
	stdout         string
	stderr         string
	pid            int
	config         commandRuntimeConfig
	startCalls     int
	waitCalls      int
	terminateCalls int
	killCalls      int
}

func (c *scriptedCommandRuntime) Args() []string { return c.args }

func (c *scriptedCommandRuntime) Configure(config commandRuntimeConfig) {
	c.config = config
}

func (c *scriptedCommandRuntime) Start() error {
	c.startCalls++
	if c.config.Stdout != nil {
		_, _ = c.config.Stdout.Write([]byte(c.stdout))
	}
	if c.config.Stderr != nil {
		_, _ = c.config.Stderr.Write([]byte(c.stderr))
	}
	return nil
}

func (c *scriptedCommandRuntime) Wait() error {
	c.waitCalls++
	return nil
}

func (c *scriptedCommandRuntime) PID() int { return c.pid }

func (c *scriptedCommandRuntime) Terminate() { c.terminateCalls++ }

func (c *scriptedCommandRuntime) Kill() { c.killCalls++ }

func TestOversizedShellScriptPreservesStdin(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	t.Cleanup(env.Cleanup)

	const body = "stdin_data=$(cat)\nprintf 'STDIN_LEN=%d AFTER=ok\\n' \"${#stdin_data}\"\n"
	smallCmd := "# small\n" + body
	// Exceed Linux's 128 KiB MAX_ARG_STRLEN single-argv limit so this covers both
	// E2BIG avoidance and stdin preservation in one test.
	largeCmd := "# " + strings.Repeat("p", 140<<10) + "\n" + body

	smallRes, err := env.ExecCommand(context.Background(), smallCmd, 10_000, "", nil)
	if err != nil {
		t.Fatalf("small ExecCommand: %v (stderr=%q)", err, smallRes.Stderr)
	}
	largeRes, err := env.ExecCommand(context.Background(), largeCmd, 10_000, "", nil)
	if err != nil {
		t.Fatalf("large ExecCommand: %v (stderr=%q)", err, largeRes.Stderr)
	}
	if smallRes.Stdout != "STDIN_LEN=0 AFTER=ok\n" {
		t.Fatalf("small stdout = %q, want STDIN_LEN=0 AFTER=ok\\n", smallRes.Stdout)
	}
	if largeRes.Stdout != smallRes.Stdout {
		t.Fatalf("large stdout = %q, want exact parity with small stdout %q (cat consumed rest of script from stdin)", largeRes.Stdout, smallRes.Stdout)
	}

	// Relative EVENER_SCRATCH_DIR in child env must resolve against workingDir
	// (which differs from the test process cwd) so bash opens the exact file
	// Evener created and Wait cleans it up cleanly.
	relRes, err := env.ExecCommand(context.Background(), largeCmd, 10_000, dir, map[string]string{
		"EVENER_SCRATCH_DIR": "rel-scratch",
	})
	if err != nil {
		t.Fatalf("large ExecCommand with relative EVENER_SCRATCH_DIR: %v (stderr=%q)", err, relRes.Stderr)
	}
	if relRes.Stdout != smallRes.Stdout {
		t.Fatalf("relative scratch stdout = %q, want %q", relRes.Stdout, smallRes.Stdout)
	}
	entries, err := os.ReadDir(filepath.Join(dir, "rel-scratch"))
	if err != nil {
		t.Fatalf("ReadDir(rel-scratch): %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("leftover temp script files in rel-scratch: %v", entries)
	}
}

// TestExecCommandKeepsTheShellForANonRegularProgram pins that a non-regular
// program keeps the shell. An
// executable-mode FIFO passes a permission check and then blocks in os.Open,
// which runs before any timeout or cancellation exists to release it. bash
// refuses a FIFO as a command (126), so the fast path must refuse it too — and
// must refuse it without opening it.
func TestExecCommandKeepsTheShellForANonRegularProgram(t *testing.T) {
	t.Parallel()
	if runtimeGOOS == "windows" {
		t.Skip("POSIX file types do not apply on windows")
	}

	root := t.TempDir()
	pipe := filepath.Join(root, "pipe")
	if err := syscall.Mkfifo(pipe, 0o755); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	// A symlink to a regular, loadable program must still be followed: the check
	// refuses the file type, not the indirection.
	writeExecFixture(t, filepath.Join(root, "real"), "#!/bin/sh\nexit 0\n")
	linkToProgram := filepath.Join(root, "link-to-program")
	if err := os.Symlink(filepath.Join(root, "real"), linkToProgram); err != nil {
		t.Fatal(err)
	}

	if kernelLoadsProgram(pipe) {
		t.Fatal("kernelLoadsProgram accepted a FIFO")
	}
	if !kernelLoadsProgram(linkToProgram) {
		t.Fatal("kernelLoadsProgram refused a symlink to a regular executable")
	}

	// The runtime choice must return without blocking in an open, because that
	// open would happen before any timeout or cancellation exists to release it.
	// bash does not run a FIFO as a program either: with no writer it blocks too,
	// but its block is inside a child the timeout and cancellation can kill,
	// which is exactly what keeping the shell preserves. So the assertion is on
	// the choice, not on a run that would hang on both sides.
	env, factory := guardEnv(t, root, fixturePathEnv("/usr/local/bin", "/usr/bin", "/bin"))
	choice := make(chan struct{})
	go func() {
		defer close(choice)
		env.commandRuntimeForCommand("./pipe", root, env.launchEnv(root, nil))
	}()
	select {
	case <-choice:
	case <-time.After(30 * time.Second):
		t.Fatal("commandRuntimeForCommand(./pipe) did not return: the choice blocked on the FIFO")
	}
	if len(factory.argv) != 0 {
		t.Fatalf("a FIFO program ran as argv %q, want the shell", factory.argv)
	}

	// The symlink to a real program takes the fast path.
	factory.shell, factory.argv = nil, nil
	if _, err := env.ExecCommand(context.Background(), "./link-to-program", 5000, "", nil); err != nil {
		t.Fatalf("ExecCommand(./link-to-program): %v", err)
	}
	if len(factory.argv) != 1 || !slices.Equal(factory.argv[0], []string{"./link-to-program"}) {
		t.Fatalf("argv = %q, want the symlinked program on the fast path", factory.argv)
	}
}

// TestW2Conc_StreamCommandSignalEscalatesToSIGKILL pins the SIGTERM->SIGKILL
// escalation goroutine inside StreamCommand. The shell traps and ignores
// SIGTERM, so it can only be reaped by the SIGKILL escalation that fires after
// terminateGrace (shrunk to 200ms for tests). Wait returning therefore proves
// the escalation arm (the group-wide SIGKILL after timer.C) executed.
func TestStreamCommandSignalEscalatesToSIGKILL(t *testing.T) {
	env := &LocalExecutionEnvironment{RootDir: t.TempDir()}
	if err := env.Initialize(); err != nil {
		t.Fatal(err)
	}
	// The bash loop ignores SIGTERM and only ever spawns short-lived sleep
	// children, so a group SIGTERM cannot reap the loop itself: bash survives
	// (trap ignores TERM) and immediately respawns. Only the un-trappable
	// SIGKILL escalation after terminateGrace can end it. READY is printed only
	// after the trap is installed, so waiting for it avoids racing a SIGTERM in
	// before the handler is armed.
	out := newReadyWriter("READY")
	h, err := env.StreamCommand(context.Background(),
		"trap '' TERM; echo READY; while :; do sleep 0.05; done", "", nil,
		out)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}

	done := make(chan int, 1)
	go func() { c, _ := h.Wait(); done <- c }()

	select {
	case <-out.ready:
	case code := <-done:
		t.Fatalf("process exited (code %d) before READY reached the streamed output: %q", code, out.String())
	case <-time.After(5 * time.Second):
		t.Fatalf("READY did not reach the streamed output within 5s: %q", out.String())
	}

	// SIGTERM is trapped, so this alone would never stop the loop; only the
	// escalation to SIGKILL after terminateGrace reaps it.
	start := time.Now()
	h.Signal()

	select {
	case <-done:
		// Process reaped -> SIGKILL escalation arm ran.
	case <-time.After(5 * time.Second):
		t.Fatal("Signal did not escalate to SIGKILL within 5s")
	}
	if elapsed := time.Since(start); elapsed < terminateGrace {
		t.Fatalf("process died in %s, before the %s grace: SIGKILL escalation was not exercised",
			elapsed, terminateGrace)
	}

	if !w2conc_pidGone(h.Pid) {
		t.Fatalf("pid %d still alive after SIGKILL escalation", h.Pid)
	}
}

// TestW2Conc_StreamCommandCtxCancelSignals pins the ctx-watcher goroutine arm:
// cancelling the context must fire signal(), terminating the process group even
// though the caller never calls Signal itself.
func TestStreamCommandCtxCancelSignals(t *testing.T) {
	env := &LocalExecutionEnvironment{RootDir: t.TempDir()}
	if err := env.Initialize(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	h, err := env.StreamCommand(ctx, "sleep 30", "", nil, &bytes.Buffer{})
	if err != nil {
		cancel()
		t.Fatalf("stream: %v", err)
	}

	done := make(chan int, 1)
	go func() { c, _ := h.Wait(); done <- c }()

	cancel()

	select {
	case <-done:
		// ctx.Done arm fired signal() and the process exited.
	case <-time.After(5 * time.Second):
		t.Fatal("ctx cancel did not terminate the process within 5s")
	}
}

// TestW2Conc_StreamCommandCtxAlreadyDone pins the pre-start ctx-done select arm:
// a context cancelled before StreamCommand returns must yield ctx.Err() with no
// process launched.
func TestStreamCommandCtxAlreadyDone(t *testing.T) {
	env := &LocalExecutionEnvironment{RootDir: t.TempDir()}
	if err := env.Initialize(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	h, err := env.StreamCommand(ctx, "sleep 30", "", nil, &bytes.Buffer{})
	if err == nil {
		t.Fatalf("expected ctx error, got handle %+v", h)
	}
	if !errorsIsCanceled(err) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
}

func errorsIsCanceled(err error) bool {
	return errors.Is(err, context.Canceled)
}

// w2conc_pidGone reports whether pid no longer exists.
func w2conc_pidGone(pid int) bool {
	return syscall.Kill(pid, 0) == syscall.ESRCH
}

// The two tests below pin issue #5468: a background child that redirects its
// own output holds no inherited output pipe, so the pipe cannot be the
// teardown trigger, and a child that ignores SIGTERM cannot be ended by the
// group SIGTERM a stop sends first. Before the group reap at the streamed
// command's end, such a child survived both the job's stop and the job's
// natural completion — reparented to pid 1, still in the job's process group,
// holding whatever resources it had (an orphaned `go run` server held its
// listening port for hours).
//
// Not parallel: each test signals and reaps a real process group.

// redirectingHeartbeatScript backgrounds a child that appends a byte to
// heartbeat every 20ms and records its pid in heartbeat+".pid". The child
// redirects its own stdout and stderr (so it holds no inherited output pipe)
// and ignores SIGTERM (so only a group SIGKILL can end it): if it is alive
// after the job ended, no teardown reached it.
func redirectingHeartbeatScript(heartbeat string) string {
	return fmt.Sprintf(
		"(trap '' TERM; while true; do printf x >> %q; sleep 0.02; done) >/dev/null 2>&1 & echo $! > %q;",
		heartbeat, heartbeat+".pid")
}

func reapStreamTestEnv(t *testing.T, dir string) *LocalExecutionEnvironment {
	t.Helper()
	env := NewLocalExecutionEnvironment(dir)
	zeroGrace := 50 * time.Millisecond
	env.terminationGrace = &zeroGrace
	return env
}

// TestStreamCommandStopReapsRedirectingBackgroundChild stops a streamed job
// whose background child redirects its own output and ignores SIGTERM, then
// asserts the child does not survive the job's end. The stop signals the
// group with SIGTERM, which the leader dies from at once: before the fix the
// SIGKILL escalation was abandoned the moment the leader was reaped, the
// closed output pipe signaled nothing, and the child kept running.
func TestStreamCommandStopReapsRedirectingBackgroundChild(t *testing.T) {
	if _, err := execLookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	e2ecap.RequireProcessInspect(t)
	dir := t.TempDir()
	heartbeat := filepath.Join(dir, "heartbeat")
	script := redirectingHeartbeatScript(heartbeat) + " sleep 30"

	env := reapStreamTestEnv(t, dir)
	handle, err := env.StreamCommand(context.Background(), script, dir, nil, io.Discard)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-handle.Pid, syscall.SIGKILL) })

	awaitRecordedBackgroundChild(t, heartbeat)

	handle.Signal()

	waitDone := make(chan struct{})
	go func() {
		_, _ = handle.Wait()
		close(waitDone)
	}()
	select {
	case <-waitDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not return after Signal")
	}

	waitForBackgroundChildGone(t, heartbeat+".pid")
}

// TestStreamCommandWaitReapsRedirectingBackgroundChildAfterLeaderExit lets
// the job's leader exit on its own — the leader gates its exit on the child's
// first heartbeat byte, so the child is provably running when Wait returns —
// and asserts the child does not survive the job's end. Before the fix the
// closed output pipe signaled nothing on this path either, and the child kept
// running with the job completed.
func TestStreamCommandWaitReapsRedirectingBackgroundChildAfterLeaderExit(t *testing.T) {
	if _, err := execLookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	e2ecap.RequireProcessInspect(t)
	dir := t.TempDir()
	heartbeat := filepath.Join(dir, "heartbeat")
	script := redirectingHeartbeatScript(heartbeat) +
		fmt.Sprintf(" while [ ! -s %q ]; do sleep 0.01; done; exit 0", heartbeat)

	env := reapStreamTestEnv(t, dir)
	handle, err := env.StreamCommand(context.Background(), script, dir, nil, io.Discard)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-handle.Pid, syscall.SIGKILL) })

	waitDone := make(chan struct{})
	go func() {
		_, _ = handle.Wait()
		close(waitDone)
	}()
	select {
	case <-waitDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not return after the leader exited")
	}

	waitForBackgroundChildGone(t, heartbeat+".pid")
}

// TestStreamCommandWaitReturnsWithSetsidPipeHolder proves that a descendant
// calling setsid (escaping the command's process group, such as a service
// daemon like `mailman start` or `su`) while still holding inherited stdout/
// stderr pipes cannot deadlock StreamCommand.Wait. waitForStreamPipeClose must
// keep the pipe in non-blocking netpoller mode so forceCloseOutput's Close()
// immediately wakes the blocked io.Copy reader.
func TestStreamCommandWaitReturnsWithSetsidPipeHolder(t *testing.T) {
	if _, err := execLookPath("setsid"); err != nil {
		t.Skip("setsid not available")
	}
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "daemon.pid")
	script := fmt.Sprintf(
		"printf 'before-daemon\\n'; setsid sh -c 'echo $$ > %q; sleep 0.2; printf \"after-leader-exit\\n\"; exec sleep 60' & while [ ! -s %q ]; do sleep 0.01; done; exit 0",
		pidFile, pidFile,
	)

	var out bytes.Buffer
	env := reapStreamTestEnv(t, dir)
	handle, err := env.StreamCommand(context.Background(), script, dir, nil, &out)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-handle.Pid, syscall.SIGKILL)
		if raw, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 0 {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})

	type waitOutcome struct {
		code int
		err  error
	}
	waitDone := make(chan waitOutcome, 1)
	go func() {
		code, err := handle.Wait()
		waitDone <- waitOutcome{code: code, err: err}
	}()

	// The leader exits only once the descendant runs, and starting programs
	// takes as long as the host needs. The bound is for what Wait does after
	// the leader is reaped, when only the descendant holds the pipe.
	testwait.Until(t, "the leader to be reaped", func() bool {
		return syscall.Kill(handle.Pid, 0) == syscall.ESRCH
	})
	select {
	case res := <-waitDone:
		if res.err != nil {
			t.Fatalf("Wait returned error: %v", res.err)
		}
		if res.code != 0 {
			t.Fatalf("Wait exit code = %d, want 0", res.code)
		}
		if !strings.Contains(out.String(), "before-daemon") {
			t.Fatalf("captured output %q missing before-daemon", out.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Wait deadlocked with setsid descendant holding output pipe open")
	}
}

// A command that ignores SIGTERM is ended by the SIGKILL that follows the grace
// period, and not before it.
func TestExecCommand_SIGTERM_ThenSIGKILL_Escalation(t *testing.T) {
	root := t.TempDir()
	env := NewLocalExecutionEnvironment(root)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := env.ExecCommand(ctx, "trap '' TERM; echo $$ > trapped; sleep 300", 300_000, "", nil)
		done <- err
	}()
	var group int
	testwait.Until(t, "the command to ignore SIGTERM", func() bool {
		data, _ := os.ReadFile(filepath.Join(root, "trapped"))
		group, _ = strconv.Atoi(strings.TrimSpace(string(data)))
		return group > 0
	})
	t.Cleanup(func() { _ = syscall.Kill(-group, syscall.SIGKILL) })
	start := time.Now()
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled command reported success")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("SIGKILL never ended the command")
	}
	if elapsed := time.Since(start); elapsed < terminateGrace {
		t.Fatalf("command ended after %s, before the %s grace period", elapsed, terminateGrace)
	}
	// ExecCommand returns after a bounded wait even if the command survives.
	testwait.Until(t, "the command's process group to be gone", func() bool {
		return syscall.Kill(-group, 0) == syscall.ESRCH
	})
}

func TestWaitForStreamPipeCloseObservesWriterLifetime(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = reader.Close()
		_ = writer.Close()
	})

	closed, canSignal, err := waitForStreamPipeClose(reader, 0)
	if err != nil {
		t.Fatal(err)
	}
	if closed || !canSignal {
		t.Fatalf("open pipe = (closed %v, can signal %v), want (false, true)", closed, canSignal)
	}

	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	closed, canSignal, err = waitForStreamPipeClose(reader, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !closed || !canSignal {
		t.Fatalf("closed pipe = (closed %v, can signal %v), want (true, true)", closed, canSignal)
	}
}

func TestWaitForStreamPipeCloseRetriesInterruptedPoll(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = reader.Close()
		_ = writer.Close()
	})

	var timeouts []int
	poll := func(fds []unix.PollFd, timeout int) (int, error) {
		timeouts = append(timeouts, timeout)
		if len(timeouts) == 1 {
			return 0, unix.EINTR
		}
		fds[0].Revents = unix.POLLHUP
		return 1, nil
	}
	closed, canSignal, err := waitForStreamPipeCloseWithPoll(reader, 0, poll)
	if err != nil {
		t.Fatal(err)
	}
	if !closed || !canSignal {
		t.Fatalf("retried poll = (closed %v, can signal %v), want (true, true)", closed, canSignal)
	}
	if len(timeouts) != 2 || timeouts[0] != 0 || timeouts[1] != 0 {
		t.Fatalf("poll timeouts = %v, want two nonblocking observations", timeouts)
	}
}

var errStreamWrite = errors.New("stream write failed")

// Compile-time assertion that the local env implements the optional interface.
var _ StreamingExecutor = (*LocalExecutionEnvironment)(nil)

func TestStreamCommandCapturesOutputAndExit(t *testing.T) {
	env := &LocalExecutionEnvironment{RootDir: t.TempDir()}
	if err := env.Initialize(); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var buf bytes.Buffer
	h, err := env.StreamCommand(context.Background(), "printf 'stdout\n'; printf 'stderr\n' >&2", "", nil, &lockedWriter{&mu, &buf})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if !pidTracked(env, h.Pid) {
		t.Fatalf("pid %d was not tracked before Wait", h.Pid)
	}
	code, err := h.Wait()
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	if pidTracked(env, h.Pid) {
		t.Fatalf("pid %d still tracked after Wait", h.Pid)
	}
	mu.Lock()
	got := buf.String()
	mu.Unlock()
	if !strings.Contains(got, "stdout\n") || !strings.Contains(got, "stderr\n") {
		t.Errorf("streamed output = %q", got)
	}
}

func TestStreamCommandWaitStopsDescendantsAfterLeaderExit(t *testing.T) {
	for _, tc := range []struct {
		name     string
		exitCode int
		grace    time.Duration
	}{
		{name: "success", exitCode: 0, grace: 20 * time.Millisecond},
		{name: "failure", exitCode: 42, grace: 20 * time.Millisecond},
		{name: "immediate cleanup", exitCode: 0, grace: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := &LocalExecutionEnvironment{
				RootDir:          t.TempDir(),
				terminationGrace: &tc.grace,
			}
			if err := env.Initialize(); err != nil {
				t.Fatal(err)
			}

			out := newReadyWriter("READY")
			command := fmt.Sprintf("sleep 300 & printf 'CHILD=%%s READY\\n' $!; exit %d", tc.exitCode)
			h, err := env.StreamCommand(context.Background(), command, "", nil, out)
			if err != nil {
				t.Fatalf("stream: %v", err)
			}

			type waitResult struct {
				code int
				err  error
			}
			waitDone := make(chan waitResult, 1)
			go func() {
				code, waitErr := h.Wait()
				waitDone <- waitResult{code: code, err: waitErr}
			}()

			select {
			case <-out.ready:
			case <-time.After(5 * time.Second):
				h.Signal()
				<-waitDone
				t.Fatalf("child did not start; output: %q", out.String())
			}

			var childPID int
			if _, err := fmt.Sscanf(out.String(), "CHILD=%d READY", &childPID); err != nil || childPID <= 0 {
				h.Signal()
				<-waitDone
				t.Fatalf("child pid missing from output %q: %v", out.String(), err)
			}

			select {
			case result := <-waitDone:
				if result.err != nil || result.code != tc.exitCode {
					t.Fatalf("wait = (%d, %v), want leader exit %d", result.code, result.err, tc.exitCode)
				}
			case <-time.After(time.Second):
				h.Signal()
				<-waitDone
				t.Fatal("Wait remained blocked after the command leader exited")
			}

			deadline := time.Now().Add(time.Second)
			groupGone := func() bool { return syscall.Kill(-h.Pid, 0) == syscall.ESRCH }
			childGone := func() bool { return syscall.Kill(childPID, 0) == syscall.ESRCH }
			for (!groupGone() || !childGone()) && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			if !groupGone() || !childGone() {
				t.Fatalf("processes remain alive after Wait: group %d gone=%v, child %d gone=%v",
					h.Pid, groupGone(), childPID, childGone())
			}
		})
	}
}

// TestStreamCommandWaitDeliversLeaderOutputThroughForcedCleanup pins that
// output the leader wrote before exiting reaches the stream writer even when
// Wait's descendant cleanup escalates to SIGKILL (zero grace) before the
// output copier has read the pipe. A CI run on 2026-08-17 lost the leader's
// READY line exactly this way: the copier goroutine had not been scheduled
// when the kill path closed the reader, silently truncating buffered output.
// The hook holds the copier until the process group is provably dead, so the
// copier reads only after forced cleanup already ran.
func TestStreamCommandWaitDeliversLeaderOutputThroughForcedCleanup(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseCopier := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseCopier)
	orig := streamOutputCopyStart
	streamOutputCopyStart = func() { <-release }
	t.Cleanup(func() { streamOutputCopyStart = orig })

	grace := time.Duration(0)
	env := &LocalExecutionEnvironment{RootDir: t.TempDir(), terminationGrace: &grace}
	if err := env.Initialize(); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var buf bytes.Buffer
	// The background child ignores SIGTERM and keeps respawning, so the output
	// pipe provably stays open until the SIGKILL escalation tears the group
	// down. That forces Wait through the forced-cleanup path every run.
	command := `sh -c 'trap "" TERM; while :; do sleep 1; done' & printf 'MARKER\n'; exit 0`
	h, err := env.StreamCommand(context.Background(), command, "", nil, &lockedWriter{&mu, &buf})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}

	type waitResult struct {
		code int
		err  error
	}
	waitDone := make(chan waitResult, 1)
	go func() {
		code, waitErr := h.Wait()
		waitDone <- waitResult{code: code, err: waitErr}
	}()

	// Group death proves Wait already ran Terminate and Kill; only then may the
	// copier run, recreating the starved-copier schedule deterministically.
	deadline := time.Now().Add(5 * time.Second)
	for syscall.Kill(-h.Pid, 0) != syscall.ESRCH {
		if time.Now().After(deadline) {
			releaseCopier()
			h.Signal()
			<-waitDone
			t.Fatalf("process group %d survived forced cleanup", h.Pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
	releaseCopier()

	select {
	case result := <-waitDone:
		if result.err != nil || result.code != 0 {
			t.Fatalf("wait = (%d, %v), want (0, nil)", result.code, result.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not return after the copier was released")
	}

	mu.Lock()
	got := buf.String()
	mu.Unlock()
	if !strings.Contains(got, "MARKER") {
		t.Fatalf("leader output truncated by forced cleanup: %q", got)
	}
}

func TestStreamCommandSignalStops(t *testing.T) {
	env := &LocalExecutionEnvironment{RootDir: t.TempDir()}
	_ = env.Initialize()
	h, err := env.StreamCommand(context.Background(), "sleep 30", "", nil, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	done := make(chan int, 1)
	go func() { c, _ := h.Wait(); done <- c }()
	h.Signal()
	h.Signal()
	h.Signal()
	select {
	case <-done: // process group killed; Wait returned
	case <-time.After(5 * time.Second):
		t.Fatal("Signal did not stop the process within 5s")
	}
}

// Signal asks the command to stop before it is killed, so the command can finish
// its own cleanup.
func TestStreamCommandSignalLetsTheCommandCleanUp(t *testing.T) {
	grace := testwait.Budget(t)
	env := &LocalExecutionEnvironment{RootDir: t.TempDir(), terminationGrace: &grace}
	if err := env.Initialize(); err != nil {
		t.Fatal(err)
	}
	out := newReadyWriter("READY")
	h, err := env.StreamCommand(context.Background(),
		"trap 'echo CLEANED; exit 7' TERM; echo READY; while :; do sleep 0.05; done", "", nil, out)
	if err != nil {
		t.Fatal(err)
	}
	// Once Wait returns, the process id may belong to another process.
	waited := false
	t.Cleanup(func() {
		if !waited {
			_ = syscall.Kill(-h.Pid, syscall.SIGKILL)
			_, _ = h.Wait()
		}
	})
	testwait.Receive(t, "the command to install its handler", out.ready)

	h.Signal()

	code, err := h.Wait()
	waited = true
	if err != nil || code != 7 {
		t.Fatalf("Wait = (%d, %v), want the command's own exit code 7", code, err)
	}
	if !strings.Contains(out.String(), "CLEANED") {
		t.Fatalf("output = %q, want the cleanup output", out.String())
	}
}

// A finished command's process id may belong to another process, so a late
// Signal does nothing.
func TestStreamCommandSignalAfterWaitDoesNothing(t *testing.T) {
	command := &scriptedCommandRuntime{pid: 4242}
	env := NewLocalExecutionEnvironment(t.TempDir())
	t.Cleanup(env.Cleanup)
	env.commandFactory = scriptedCommandFactory{argv: command}
	h, err := env.StreamCommand(context.Background(), "command", "", nil, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if code, err := h.Wait(); err != nil || code != 0 {
		t.Fatalf("Wait = (%d, %v), want (0, nil)", code, err)
	}

	h.Signal()

	if command.terminateCalls != 0 || command.killCalls != 0 {
		t.Fatalf("a finished command was signalled: terminate=%d kill=%d", command.terminateCalls, command.killCalls)
	}
}

type detachableContext struct {
	context.Context
	detached bool
}

func (c *detachableContext) DetachAfterStart() { c.detached = true }

// A shell job's context covers only the start; the environment releases it once
// the command runs, so ending the turn doesn't stop the job.
func TestStreamCommandReleasesAStartOnlyContext(t *testing.T) {
	env := NewLocalExecutionEnvironment(t.TempDir())
	t.Cleanup(env.Cleanup)
	ctx := &detachableContext{Context: context.Background()}
	h, err := env.StreamCommand(ctx, "true", "", nil, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !ctx.detached {
		t.Error("the context was not released after the start")
	}
	if code, err := h.Wait(); err != nil || code != 0 {
		t.Errorf("Wait = (%d, %v), want (0, nil)", code, err)
	}
}

// A directory that is gone stops a command from starting, however it is run.
func TestCommandInAMissingDirectoryReportsTheFailedStart(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing")
	env := NewLocalExecutionEnvironment(dir)
	t.Cleanup(env.Cleanup)

	h, err := env.StreamCommand(context.Background(), "exit 0", missing, nil, io.Discard)
	if err == nil || h != nil {
		t.Errorf("StreamCommand = (%v, %v), want no handle and an error", h, err)
	}
	result, err := env.ExecCommand(context.Background(), "exit 0", 0, missing, nil)
	if err == nil || result.ExitCode != 127 {
		t.Errorf("ExecCommand = (exit %d, %v), want exit 127 and an error", result.ExitCode, err)
	}
}

// TestStreamCommandSignalKillsWholeProcessGroup pins that Signal terminates
// every process-group member by actual liveness (kill(pid,0) → ESRCH), not
// just by Wait returning: both the exec'd-replacement shape from the runaway
// e2e card (sh -c '...; exec sleep N') and a forked background child. A live
// run on 2026-06-12 suspected an orphaned exec'd sleep after run_timeout; the
// evidence was a pgrep -f self-match, but nothing pinned real group death.
func TestStreamCommandSignalKillsWholeProcessGroup(t *testing.T) {
	env := &LocalExecutionEnvironment{RootDir: t.TempDir()}
	if err := env.Initialize(); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var buf bytes.Buffer
	h, err := env.StreamCommand(context.Background(),
		"sh -c 'sleep 300 & echo CHILD=$!; echo READY; exec sleep 300'",
		"", nil, &lockedWriter{&mu, &buf})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	var childPID int
	for time.Now().Before(deadline) {
		mu.Lock()
		out := buf.String()
		mu.Unlock()
		if strings.Contains(out, "READY") {
			for line := range strings.SplitSeq(out, "\n") {
				if rest, ok := strings.CutPrefix(line, "CHILD="); ok {
					childPID, _ = strconv.Atoi(strings.TrimSpace(rest))
				}
			}
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if childPID <= 0 {
		t.Fatalf("never parsed forked child pid; output: %q", buf.String())
	}

	// READY prints before the exec, so signaling now could kill the shell
	// pre-exec and never exercise the exec'd-replacement case. Wait until the
	// handle's pid has actually become the sleep before signaling.
	execDeadline := time.Now().Add(5 * time.Second)
	for {
		cmdline, err := processCommandName(h.Pid)
		if err == nil && strings.HasPrefix(cmdline, "sleep") {
			break
		}
		if time.Now().After(execDeadline) {
			t.Fatalf("pid %d never became the exec'd sleep; cmdline=%q err=%v", h.Pid, cmdline, err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	h.Signal()

	waitDone := make(chan struct{})
	go func() { _, _ = h.Wait(); close(waitDone) }()
	select {
	case <-waitDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not return after Signal")
	}

	gone := func(pid int) bool { return syscall.Kill(pid, 0) == syscall.ESRCH }
	deadline = time.Now().Add(4 * time.Second) // SIGTERM immediate, SIGKILL escalation at 2s
	for time.Now().Before(deadline) {
		if gone(h.Pid) && gone(childPID) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("process group member survived Signal: exec'd pid %d gone=%v, forked child pid %d gone=%v",
		h.Pid, gone(h.Pid), childPID, gone(childPID))
}

func processCommandName(pid int) (string, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err == nil {
		return strings.TrimRight(string(data), "\x00"), nil
	}
	psOut, psErr := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "comm=").Output()
	if psErr != nil {
		return "", fmt.Errorf("%w; ps: %w", err, psErr)
	}
	return strings.TrimSpace(string(psOut)), nil
}

func TestStreamCommandSignalAfterWaitNoops(t *testing.T) {
	env := &LocalExecutionEnvironment{RootDir: t.TempDir()}
	if err := env.Initialize(); err != nil {
		t.Fatal(err)
	}
	h, err := env.StreamCommand(context.Background(), "true", "", nil, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	code, err := h.Wait()
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}

	called := make(chan struct{})
	go func() {
		h.Signal()
		h.Signal()
		close(called)
	}()
	testwait.Receive(t, "Signal after Wait to return", called)
}

func TestStreamCommandWaitReturnsStreamErrors(t *testing.T) {
	env := &LocalExecutionEnvironment{RootDir: t.TempDir()}
	if err := env.Initialize(); err != nil {
		t.Fatal(err)
	}
	h, err := env.StreamCommand(context.Background(), "printf 'output\n'", "", nil, failingWriter{})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	code, err := h.Wait()
	if !errors.Is(err, errStreamWrite) {
		t.Fatalf("wait error = %v, want %v", err, errStreamWrite)
	}
	if code != 127 {
		t.Errorf("exit code = %d, want 127", code)
	}
	if pidTracked(env, h.Pid) {
		t.Fatalf("pid %d still tracked after Wait", h.Pid)
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	b  *bytes.Buffer
}

type readyWriter struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	marker string
	ready  chan struct{}
	once   sync.Once
}

func newReadyWriter(marker string) *readyWriter {
	return &readyWriter{marker: marker, ready: make(chan struct{})}
}

func (w *readyWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	n, err := w.buf.Write(p)
	ready := strings.Contains(w.buf.String(), w.marker)
	w.mu.Unlock()
	if ready {
		w.once.Do(func() { close(w.ready) })
	}
	return n, err
}

func (w *readyWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func pidTracked(env *LocalExecutionEnvironment, pid int) bool {
	_, ok := env.runningPIDs.Load(pid)
	return ok
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, errStreamWrite
}
