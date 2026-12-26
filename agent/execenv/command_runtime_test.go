//go:build linux || darwin

package execenv

import (
	"context"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/execsupport/procgroup"
)

// TestCommandRuntimeFactoryDrivesExecArgvWithoutForking pins the narrow command
// boundary used by deterministic fuzz programs. It proves the real ExecArgv
// plumbing configures and consumes a scripted runtime rather than requiring a
// helper process or an ambient executable.
func TestCommandRuntimeFactoryDrivesExecArgvWithoutForking(t *testing.T) {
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

func (c *scriptedCommandRuntime) ExitCode(error) (int, bool) { return 0, false }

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
