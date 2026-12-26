package execenv

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"testing"

	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/internal/testwait"
)

func TestLocalExecutionEnvironmentImplementsDetachedExecutor(t *testing.T) {
	var _ DetachedExecutor = (*LocalExecutionEnvironment)(nil)
	var _ DetachSupportReporter = (*LocalExecutionEnvironment)(nil)
}

// TestDetachSupportedMatchesDetachCommandsRefusal pins the capability a caller
// reads BEFORE launching anything — the answer a model is given about whether
// mode:"detached" is worth trying — against the refusal DetachCommand actually
// makes. A sandbox wrapper is the case that matters: it is present on every
// --sandbox run, and advertising detach there sends the model at a call that
// only ever returns ErrDetachUnsupported.
func TestDetachSupportedMatchesDetachCommandsRefusal(t *testing.T) {
	platformSupports := runtime.GOOS == "linux" || runtime.GOOS == "darwin"

	plain := NewLocalExecutionEnvironment(t.TempDir())
	if got := plain.DetachSupported(); got != platformSupports {
		t.Fatalf("DetachSupported() = %v on an unwrapped environment, want %v", got, platformSupports)
	}

	wrapped := NewLocalExecutionEnvironment(t.TempDir())
	wrapped.Wrapper = &sandbox.Wrapper{}
	if wrapped.DetachSupported() {
		t.Fatal("DetachSupported() = true with a sandbox wrapper provisioned, but DetachCommand refuses there")
	}
	if _, err := wrapped.DetachCommand(context.Background(), "true", "", nil); !errors.Is(err, ErrDetachUnsupported) {
		t.Fatalf("DetachCommand under a wrapper = %v, want ErrDetachUnsupported; the reported capability and the refusal have drifted", err)
	}
}

func TestDetachCommandRejectsCancelledContextBeforeStart(t *testing.T) {
	env := NewLocalExecutionEnvironment(t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got, err := env.DetachCommand(ctx, "true", "", nil)
	if !errors.Is(err, context.Canceled) || got.PID != 0 {
		t.Fatalf("DetachCommand = (%+v, %v), want zero/context.Canceled", got, err)
	}
}

func TestDetachedProcessSysProcAttrReportsPlatformSupport(t *testing.T) {
	attr, ok := detachedProcessSysProcAttr()
	wantOK := runtime.GOOS == "linux" || runtime.GOOS == "darwin"
	if ok != wantOK {
		t.Fatalf("detachedProcessSysProcAttr support = %v, want %v", ok, wantOK)
	}
	if ok && attr == nil {
		t.Fatal("detachedProcessSysProcAttr reported support with nil attributes")
	}
	if !ok && attr != nil {
		t.Fatalf("detachedProcessSysProcAttr = %#v on unsupported platform, want nil", attr)
	}
}

func TestDetachCommandRejectsSandboxWrapperBeforeStart(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("detached execution is unsupported on this platform")
	}

	root := t.TempDir()
	markerPath := filepath.Join(root, "started")
	env := NewLocalExecutionEnvironment(root)
	env.Wrapper = &sandbox.Wrapper{}
	command := "printf started > " + strconv.Quote(markerPath)

	got, err := env.DetachCommand(context.Background(), command, "", nil)
	if !errors.Is(err, ErrDetachUnsupported) || got.PID != 0 {
		t.Fatalf("DetachCommand = (%+v, %v), want zero/ErrDetachUnsupported", got, err)
	}
	if _, statErr := os.Stat(markerPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("detached command started before wrapper refusal: %v", statErr)
	}
}

func TestDetachCommandConfiguresDisownedProcess(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("detached execution is unsupported on this platform")
	}

	root := t.TempDir()
	workingDir := filepath.Join(root, "work")
	if err := os.Mkdir(workingDir, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	binDir := filepath.Join(root, "bin")
	if err := os.Mkdir(binDir, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	shellPath := filepath.Join(binDir, "fixture-shell")
	if err := os.WriteFile(shellPath, []byte("fixture"), 0o755); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	waitCalled := make(chan struct{}, 1)
	command := &detachedRecordingCommand{
		args:       []string{"fixture-shell", "-c", "serve"},
		pid:        4242,
		waitCalled: waitCalled,
	}
	env := NewLocalExecutionEnvironment(root)
	env.commandFactory = detachedRecordingCommandFactory{command: command}

	got, err := env.DetachCommand(context.Background(), "serve", "work", map[string]string{"PATH": binDir})
	if err != nil {
		t.Fatalf("DetachCommand: %v", err)
	}
	if got.PID != command.pid || command.startCalls != 1 {
		t.Fatalf("DetachCommand = %+v, start calls = %d, want PID %d and one start", got, command.startCalls, command.pid)
	}
	if command.config.Dir != workingDir {
		t.Fatalf("runtime dir = %q, want %q", command.config.Dir, workingDir)
	}
	if command.config.ExecutablePath != shellPath {
		t.Fatalf("runtime executable = %q, want %q", command.config.ExecutablePath, shellPath)
	}
	if command.config.Wrapper != nil {
		t.Fatalf("runtime wrapper = %v, want nil", command.config.Wrapper)
	}
	wantSysProcAttr, _ := detachedProcessSysProcAttr()
	if !reflect.DeepEqual(command.config.SysProcAttr, wantSysProcAttr) {
		t.Fatalf("runtime SysProcAttr = %#v, want %#v", command.config.SysProcAttr, wantSysProcAttr)
	}
	nullDevice, ok := command.config.Stdout.(*os.File)
	if !ok || nullDevice.Name() != os.DevNull {
		t.Fatalf("runtime stdout = %#v, want %s file", command.config.Stdout, os.DevNull)
	}
	if command.config.Stdin != nullDevice || command.config.Stderr != nullDevice {
		t.Fatalf("runtime streams stdin=%v stdout=%v stderr=%v, want one null-device file", command.config.Stdin, command.config.Stdout, command.config.Stderr)
	}
	if _, err := nullDevice.Stat(); err == nil {
		t.Fatal("parent null-device descriptor remains open after detached launch")
	}
	if _, tracked := env.runningPIDs.Load(got.PID); tracked {
		t.Fatalf("detached PID %d was enrolled in cleanup tracking", got.PID)
	}
	testwait.Receive(t, "the detached command to be reaped asynchronously", waitCalled)
}

func TestDetachCommandStartFailureReturnsZeroAndClosesStreams(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("detached execution is unsupported on this platform")
	}

	startErr := errors.New("start failed")
	command := &detachedRecordingCommand{
		args:       []string{"/fixture/shell", "-c", "serve"},
		startErr:   startErr,
		waitCalled: make(chan struct{}, 1),
	}
	env := NewLocalExecutionEnvironment(t.TempDir())
	env.commandFactory = detachedRecordingCommandFactory{command: command}

	got, err := env.DetachCommand(context.Background(), "serve", "", nil)
	if !errors.Is(err, startErr) || got.PID != 0 {
		t.Fatalf("DetachCommand = (%+v, %v), want zero/start error", got, err)
	}
	nullDevice, ok := command.config.Stdout.(*os.File)
	if !ok {
		t.Fatalf("runtime stdout = %#v, want null-device file", command.config.Stdout)
	}
	if _, err := nullDevice.Stat(); err == nil {
		t.Fatal("parent null-device descriptor remains open after start failure")
	}
	select {
	case <-command.waitCalled:
		t.Fatal("Wait called after command failed to start")
	default:
	}
}

// Not parallel: worldTempForTest and SetWorldTempBasesForTesting replace the
// process-wide provisioning candidates. The launcher fake records the real
// DetachCommand environment without starting a long-lived process.
func TestDetachCommandTmpDirFallback(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("detached execution is unsupported on this platform")
	}
	requireSessionTmpPlatform(t)
	for _, tc := range []struct {
		name      string
		temp      bool
		confined  bool
		inherited bool
		callerTmp bool
	}{
		{name: "temp", temp: true, inherited: true},
		{name: "temp_when_confined", temp: true, confined: true, inherited: true},
		{name: "inherited", inherited: true},
		{name: "confined_inherited", confined: true, inherited: true},
		{name: "absent"},
		{name: "caller_tmpdir", inherited: true, callerTmp: true},
		{name: "confined_caller_tmpdir", confined: true, inherited: true, callerTmp: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.temp {
				worldTempForTest(t)
			} else {
				t.Cleanup(sandbox.SetWorldTempBasesForTesting(nil))
			}
			root := t.TempDir()
			venvBin := filepath.Join(root, ".venv", "bin")
			if err := os.MkdirAll(venvBin, 0o755); err != nil {
				t.Fatal(err)
			}
			inheritedTmp := t.TempDir()
			inherited := []string{"PATH=/inherited/bin", "KEEP=unchanged", "OVERRIDE=parent", "API_KEY=filtered", "EVENER_SCRATCH_DIR=/parent/scratch"}
			if tc.inherited {
				inherited = append(inherited, "TMPDIR="+inheritedTmp)
			}
			env := NewLocalExecutionEnvironment(root)
			t.Cleanup(env.Cleanup)
			env.inheritedEnv = func() []string { return inherited }
			env.LoginPATH = "/login/bin"
			if tc.confined {
				env.Sandbox = &sandbox.ResolvedPolicy{Mode: sandbox.ModeOff, WriteBlocked: true}
			}
			command := &detachedRecordingCommand{args: []string{"/fixture/shell"}, pid: 4242}
			env.commandFactory = detachedRecordingCommandFactory{command: command}
			extra := map[string]string{"PATH": "/caller/bin", "OVERRIDE": "caller"}
			if tc.callerTmp {
				extra["TMPDIR"] = t.TempDir()
			}
			receipt, err := env.DetachCommand(context.Background(), "serve", "", extra)
			if err != nil {
				t.Fatal(err)
			}
			// A tripwire only; Done owns completion.
			testwait.Receive(t, "the detached command to be reaped", receipt.Done)
			if receipt.PID != 4242 || command.startCalls != 1 {
				t.Fatalf("receipt = %+v, starts = %d", receipt, command.startCalls)
			}
			want := map[string]string{"PATH": venvBin + string(os.PathListSeparator) + "/caller/bin", "KEEP": "unchanged", "OVERRIDE": "caller"}
			if tc.temp {
				if len(env.tmps) == 0 {
					t.Fatal("temp directory was not provisioned")
				}
				want["TMPDIR"] = env.tmps[0].Dir
			} else {
				if !env.tmpFailed || len(env.tmps) != 0 {
					t.Fatal("fixture did not force actual temp provisioning failure")
				}
				if tc.callerTmp {
					want["TMPDIR"] = extra["TMPDIR"]
				} else if tc.inherited {
					want["TMPDIR"] = inheritedTmp
				}
			}
			if env.SessionScratchDir() == "" {
				t.Fatal("fixture must provision scratch to exercise its removal")
			}
			got := envToMap(command.config.Env)
			if !reflect.DeepEqual(got, want) || len(command.config.Env) != len(want) {
				t.Fatalf("detached env = %v (%d entries), want %v (%d entries)", got, len(command.config.Env), want, len(want))
			}
		})
	}
}

func TestDetachCommandSurvivesCleanup(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("detached execution is unsupported on this platform")
	}

	root := t.TempDir()
	pidPath := filepath.Join(root, "pid")
	releasePath := filepath.Join(root, "release")
	donePath := filepath.Join(root, "done")
	command := fmt.Sprintf(
		"printf detached-stdout; printf detached-stderr >&2; printf '%%s' $$ > %s; while test ! -e %s; do sleep 0.01; done; printf done > %s",
		strconv.Quote(pidPath), strconv.Quote(releasePath), strconv.Quote(donePath),
	)
	env := NewLocalExecutionEnvironment(root)

	got, err := env.DetachCommand(context.Background(), command, "", nil)
	if err != nil {
		t.Fatalf("DetachCommand: %v", err)
	}
	released := false
	t.Cleanup(func() {
		if released || !t.Failed() || got.PID <= 0 {
			return
		}
		if process, findErr := os.FindProcess(got.PID); findErr == nil {
			_ = process.Kill()
		}
	})

	pidData := awaitFileContent(t, pidPath)
	launchedPID, err := strconv.Atoi(string(pidData))
	if err != nil {
		t.Fatalf("parse launched PID %q: %v", pidData, err)
	}
	if got.PID <= 0 || got.PID != launchedPID {
		t.Fatalf("DetachCommand PID = %d, launched shell PID = %d", got.PID, launchedPID)
	}
	if _, tracked := env.runningPIDs.Load(got.PID); tracked {
		t.Fatalf("detached PID %d was enrolled in cleanup tracking", got.PID)
	}

	env.Cleanup()
	if _, tracked := env.runningPIDs.Load(got.PID); tracked {
		t.Fatalf("detached PID %d entered cleanup tracking", got.PID)
	}
	if err := os.WriteFile(releasePath, nil, 0o600); err != nil {
		t.Fatalf("release detached command: %v", err)
	}
	released = true
	doneData := awaitFileContent(t, donePath)
	if string(doneData) != "done" {
		t.Fatalf("completion file = %q, want done", doneData)
	}
}

// A detached command keeps its temp directory after its session ends, and the
// resumed session takes one of its own, so ending that one leaves the first.
func TestResumeKeepsDetachedTemp(t *testing.T) {
	requireSessionTmpPlatform(t)
	world := worldTempForTest(t)
	base, root := t.TempDir(), t.TempDir()
	session := func() *LocalExecutionEnvironment {
		env := NewLocalExecutionEnvironment(root)
		env.sandboxTmpBase = base
		env.SetScratchIdentity("ROOT", "ROOT")
		return env
	}
	first := session()
	if !first.DetachSupported() {
		t.Skip("detach unsupported here")
	}
	// The command writes into its temp directory, then waits to be released.
	out, release := filepath.Join(t.TempDir(), "tmpdir"), filepath.Join(t.TempDir(), "release")
	started, err := first.DetachCommand(context.Background(), fmt.Sprintf(
		`: > "$TMPDIR/kept" && printf %%s "$TMPDIR" > %[1]s.part && mv %[1]s.part %[1]s; n=0; while test ! -e %[2]s && test $n -lt 3000; do sleep 0.01; n=$((n+1)); done`,
		strconv.Quote(out), strconv.Quote(release)), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.WriteFile(release, nil, 0o600)
		testwait.Receive(t, "the detached command to exit", started.Done)
	})
	detached := string(awaitFileContent(t, out))
	if err := first.EndSessionScratch(); err != nil {
		t.Fatalf("EndSessionScratch: %v", err)
	}

	resumed := session()
	t.Cleanup(func() { _ = resumed.DisposeSessionScratch() })
	if _, err := resumed.ExecCommand(context.Background(), `: > "$TMPDIR/own"`, 10000, "", nil); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(world)
	if err != nil {
		t.Fatal(err)
	}
	own := filepath.Join(sandbox.UserTempDir(resolved), "tmp", "ROOT-2")
	if _, err := os.Stat(filepath.Join(own, "own")); err != nil {
		t.Errorf("the resumed session did not get a temp directory of its own: %v", err)
	}
	if err := resumed.EndSessionScratch(); err != nil {
		t.Fatalf("EndSessionScratch: %v", err)
	}
	if _, err := os.Lstat(own); !os.IsNotExist(err) {
		t.Errorf("the resumed session's temp directory survived its end: %v", err)
	}
	if _, err := os.Stat(filepath.Join(detached, "kept")); err != nil {
		t.Errorf("the detached command's temp directory is gone: %v", err)
	}
}

// awaitFileContent waits until path holds a value and returns it. An empty file
// is not one yet: the shells these tests start truncate before they write.
func awaitFileContent(t *testing.T, path string) []byte {
	t.Helper()
	var data []byte
	testwait.Until(t, "content in "+filepath.Base(path), func() bool {
		data, _ = os.ReadFile(path)
		return len(data) > 0
	})
	return data
}

type detachedRecordingCommandFactory struct {
	command *detachedRecordingCommand
}

func (f detachedRecordingCommandFactory) Shell(string) commandRuntime { return f.command }

func (f detachedRecordingCommandFactory) Argv(string, ...string) commandRuntime { return f.command }

type detachedRecordingCommand struct {
	args       []string
	pid        int
	startErr   error
	waitCalled chan struct{}
	config     commandRuntimeConfig
	startCalls int
}

func (c *detachedRecordingCommand) Args() []string { return c.args }

func (c *detachedRecordingCommand) Configure(config commandRuntimeConfig) { c.config = config }

func (c *detachedRecordingCommand) Start() error {
	c.startCalls++
	return c.startErr
}

func (c *detachedRecordingCommand) Wait() error {
	if c.waitCalled != nil {
		select {
		case c.waitCalled <- struct{}{}:
		default:
		}
	}
	return nil
}

func (c *detachedRecordingCommand) PID() int { return c.pid }

func (c *detachedRecordingCommand) ExitCode(error) (int, bool) { return 0, false }

func (c *detachedRecordingCommand) Terminate() {}

func (c *detachedRecordingCommand) Kill() {}
