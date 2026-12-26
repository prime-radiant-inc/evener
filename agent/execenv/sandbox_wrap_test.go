package execenv

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
	"primeradiant.com/evener/internal/testfs"
)

// kernelWrappedEnv resolves mode against bwrap facts anchored at home and attaches a
// live kernel wrapper (rooted at cwd) to a fresh execution environment.
func kernelWrappedEnv(t *testing.T, bwrapPath, home, cwd, sessionTmp string, mode sandbox.Mode, netOn bool) *LocalExecutionEnvironment {
	t.Helper()
	net := netOn
	facts := sandbox.HostFacts{OS: "linux", Home: home, BwrapPath: bwrapPath, BwrapCapable: true}
	rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: mode, Network: &net}, facts, cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	w, err := sandbox.NewWrapper(rp, bwrapPath, sandbox.SessionDirs{Scratch: sessionTmp, Tmp: t.TempDir()})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	env := NewLocalExecutionEnvironment(cwd)
	env.Sandbox = &rp
	env.Wrapper = w
	return env
}

// realBwrapPath skips under -short or when the host cannot run bwrap, returning
// the resolved bwrap path for tests that actually spawn confined commands.
func realBwrapPath(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("real-bwrap integration test skipped under -short")
	}
	facts := sandbox.RealProber{}.Probe()
	if facts.OS != "linux" || !facts.BwrapCapable || facts.BwrapPath == "" {
		t.Skip("bwrap not capable on this host")
	}
	return facts.BwrapPath
}

func TestNoSandboxByteIdentical(t *testing.T) {
	t.Parallel()
	env := NewLocalExecutionEnvironment("/work") // Wrapper nil
	cmd := exec.Command("/bin/echo", "hi")       //nolint:noctx // test seam
	cmd.Path = "/bin/echo"
	before := slices.Clone(cmd.Args)

	if err := wrapCommandForSandbox(cmd, env.Wrapper, "/work"); err != nil {
		t.Fatalf("wrapCommandForSandbox: %v", err)
	}

	if !slices.Equal(cmd.Args, before) {
		t.Errorf("unsandboxed env must not rewrite argv: got %v want %v", cmd.Args, before)
	}
	if cmd.Path != "/bin/echo" {
		t.Errorf("unsandboxed env must not rewrite cmd.Path: got %q", cmd.Path)
	}
}

// The sandbox launcher searches the child's PATH itself for a bare name, so a
// directly run program gets a PATH holding only absolute entries, and doesn't
// start when there are none. A shell keeps PATH as it is, and so does a command
// line naming its program by path, which may be a script using those entries.
func TestWrapForSandboxKeepsAbsolutePathEntriesForDirectPrograms(t *testing.T) {
	t.Parallel()
	cwd := sandboxtest.MaterializeWorkspace(t, sandbox.MainCheckout)
	env := kernelWrappedEnv(t, "/usr/bin/bwrap", t.TempDir(), cwd, t.TempDir(), sandbox.ModeWorkspaceWrite, true)
	configure := func(t *testing.T, rt *systemCommandRuntime, path string) {
		t.Helper()
		childEnv := []string{"PATH=" + path}
		rt.Configure(commandRuntimeConfig{Dir: cwd, Env: childEnv, ExecutablePath: launchExecutable(rt, childEnv), Wrapper: env.Wrapper})
		t.Cleanup(func() { _ = sandbox.Admit(context.Background(), rt.cmd) })
		if rt.confineErr != nil {
			t.Fatal(rt.confineErr)
		}
	}
	const mixed = ":/usr/bin:.:bin:/bin:"

	direct := systemCommandRuntimeFactory{}.Argv("sh", "argument").(*systemCommandRuntime)
	configure(t, direct, mixed)
	if got := direct.cmd.Args[len(direct.cmd.Args)-2:]; !slices.Equal(got, []string{"sh", "argument"}) {
		t.Errorf("wrapped program = %q, want the name left for the launcher to find", got)
	}
	if got := sandboxtest.ConfinedChildEnv(t, direct.cmd)["PATH"]; got != "/usr/bin:/bin" {
		t.Errorf("direct program PATH = %q, want its absolute entries", got)
	}

	if err := os.WriteFile(filepath.Join(cwd, "build.sh"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"./build.sh", "./build.sh; true"} {
		routed, _ := env.commandRuntimeForCommand(line, cwd, []string{"PATH=" + mixed})
		rt := routed.(*systemCommandRuntime)
		if direct := line == "./build.sh"; rt.argv != direct {
			t.Fatalf("%q runs directly = %t, want %t", line, rt.argv, direct)
		}
		configure(t, rt, mixed)
		if got := sandboxtest.ConfinedChildEnv(t, rt.cmd)["PATH"]; got != mixed {
			t.Errorf("%q PATH = %q, want %q", line, got, mixed)
		}
	}

	// The sandbox adds the developer toolchain to PATH, where it may be the only
	// absolute entry.
	policy := *env.Sandbox
	policy.ToolchainBinDir = t.TempDir()
	withToolchain, err := sandbox.NewWrapper(policy, "/usr/bin/bwrap", sandbox.SessionDirs{Scratch: t.TempDir(), Tmp: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	toolchain := systemCommandRuntimeFactory{}.Argv("sh", "argument").(*systemCommandRuntime)
	toolchain.Configure(commandRuntimeConfig{Dir: cwd, Env: []string{"PATH=bin"}, Wrapper: withToolchain})
	t.Cleanup(func() { _ = sandbox.Admit(context.Background(), toolchain.cmd) })
	if got := sandboxtest.ConfinedChildEnv(t, toolchain.cmd)["PATH"]; got != policy.ToolchainBinDir || toolchain.cmd.Err != nil || toolchain.confineErr != nil {
		t.Errorf("PATH = %q, start error %v, %v, want the toolchain directory %q and none", got, toolchain.cmd.Err, toolchain.confineErr, policy.ToolchainBinDir)
	}

	// This process's own PATH finds sh; the child's doesn't.
	for _, path := range []string{"", ".", ":bin"} {
		rt := systemCommandRuntimeFactory{}.Argv("sh", "argument").(*systemCommandRuntime)
		configure(t, rt, path)
		if err := rt.Start(); !errors.Is(err, exec.ErrNotFound) {
			t.Errorf("start with PATH %q = %v, want exec.ErrNotFound", path, err)
		}
	}

	// An explicit child environment with no PATH entry at all also has no
	// absolute entry for the sandbox launcher to search.
	noPath := systemCommandRuntimeFactory{}.Argv("sh", "argument").(*systemCommandRuntime)
	noPath.Configure(commandRuntimeConfig{Dir: cwd, Env: []string{"HOME=/tmp"}, Wrapper: env.Wrapper})
	t.Cleanup(func() { _ = sandbox.Admit(context.Background(), noPath.cmd) })
	if err := noPath.Start(); !errors.Is(err, exec.ErrNotFound) {
		t.Errorf("sandboxed start without PATH = %v, want exec.ErrNotFound", err)
	}

	// Unsandboxed direct execution honors an explicit child environment that
	// excludes the program rather than running the match os/exec found on this
	// process's own PATH.
	for _, childEnv := range [][]string{{"PATH="}, {"PATH=."}, {"HOME=/tmp"}} {
		plain := systemCommandRuntimeFactory{}.Argv("sh", "-c", "true").(*systemCommandRuntime)
		plain.Configure(commandRuntimeConfig{Dir: cwd, Env: childEnv, ExecutablePath: launchExecutable(plain, childEnv)})
		if err := plain.Start(); !errors.Is(err, exec.ErrNotFound) {
			t.Errorf("unsandboxed start with env %v = %v, want exec.ErrNotFound", childEnv, err)
		}
	}
}

func TestWrapForSandboxRewritesArgvAndRaisesEnvFloor(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	cwd := sandboxtest.MaterializeWorkspace(t, sandbox.MainCheckout)
	sessionTmp := testfs.CanonicalTempDir(t)
	env := kernelWrappedEnv(t, "/usr/bin/bwrap", home, cwd, sessionTmp, sandbox.ModeWorkspaceWrite, true)

	cmd := exec.Command("/bin/bash", "-c", "echo hi") //nolint:noctx // test seam
	cmd.Env = []string{"SSH_AUTH_SOCK=/run/agent.sock", "PATH=/usr/bin", "AWS_SECRET_ACCESS_KEY=x"}

	if err := wrapCommandForSandbox(cmd, env.Wrapper, cwd); err != nil {
		t.Fatalf("wrapCommandForSandbox: %v", err)
	}
	t.Cleanup(func() { _ = sandbox.Admit(context.Background(), cmd) })

	if cmd.Args[0] != "/usr/bin/bwrap" || cmd.Path != "/usr/bin/bwrap" {
		t.Errorf("sandboxed spawn must exec bwrap: args[0]=%q path=%q", cmd.Args[0], cmd.Path)
	}
	if !slices.Contains(cmd.Args, "--unshare-pid") {
		t.Errorf("wrapped argv missing confinement flags: %v", cmd.Args)
	}
	// Env floor: ssh-agent + cloud creds dropped, the two session variables name
	// the wrapper's directories, as the confined child observes it.
	child := sandboxtest.ConfinedChildEnv(t, cmd)
	if _, ok := child["SSH_AUTH_SOCK"]; ok {
		t.Errorf("env floor must drop SSH_AUTH_SOCK: %v", child)
	}
	if _, ok := child["AWS_SECRET_ACCESS_KEY"]; ok {
		t.Errorf("env floor must drop AWS_* creds: %v", child)
	}
	if child["EVENER_SCRATCH_DIR"] != sessionTmp || child["TMPDIR"] != env.Wrapper.TmpDir() {
		t.Errorf("env floor must name the wrapper's scratch and temp: %v", child)
	}
}

func TestNoInheritedFDs(t *testing.T) {
	t.Parallel()
	env := kernelWrappedEnv(t, "/usr/bin/bwrap", t.TempDir(), sandboxtest.MaterializeWorkspace(t, sandbox.MainCheckout), t.TempDir(), sandbox.ModeWorkspaceWrite, true)

	f, err := os.CreateTemp(t.TempDir(), "leak")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()                  //nolint:errcheck
	cmd := exec.Command("/bin/true") //nolint:noctx // test seam
	cmd.ExtraFiles = []*os.File{f}   // deliberately try to leak a high fd

	if err := wrapCommandForSandbox(cmd, env.Wrapper, env.RootDir); err != nil {
		t.Fatalf("wrapCommandForSandbox: %v", err)
	}
	t.Cleanup(func() { _ = sandbox.Admit(context.Background(), cmd) })

	// The only extra fds are the sandbox's own: its child-env channel and its
	// admission handshake.
	if len(cmd.ExtraFiles) == 0 || slices.Contains(cmd.ExtraFiles, f) {
		t.Errorf("fd hygiene: a sandboxed spawn must inherit no evener fds, got %d extra files", len(cmd.ExtraFiles))
	}
}

func TestExecWrappedConfinesSecret(t *testing.T) {
	bwrapPath := realBwrapPath(t)
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	const secret = "LEAKED-EXEC-SECRET"
	if err := os.WriteFile(filepath.Join(home, ".ssh", "id"), []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	cwd := sandboxtest.MaterializeWorkspace(t, sandbox.MainCheckout)
	env := kernelWrappedEnv(t, bwrapPath, home, cwd, t.TempDir(), sandbox.ModeWorkspaceWrite, true)

	res, err := env.ExecCommand(context.Background(), "cat "+filepath.Join(home, ".ssh", "id")+" 2>&1 || true", 15000, cwd, nil)
	if err != nil {
		t.Fatalf("ExecCommand: %v (%s)", err, res.Stderr)
	}
	if strings.Contains(res.Stdout+res.Stderr, secret) {
		t.Errorf("credential leaked through a sandboxed ExecCommand:\n%s\n%s", res.Stdout, res.Stderr)
	}
}

func TestStreamWrappedConfinesSecret(t *testing.T) {
	bwrapPath := realBwrapPath(t)
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	const secret = "LEAKED-STREAM-SECRET"
	if err := os.WriteFile(filepath.Join(home, ".ssh", "id"), []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	cwd := sandboxtest.MaterializeWorkspace(t, sandbox.MainCheckout)
	env := kernelWrappedEnv(t, bwrapPath, home, cwd, t.TempDir(), sandbox.ModeWorkspaceWrite, true)

	var buf strings.Builder
	h, err := env.StreamCommand(context.Background(), "cat "+filepath.Join(home, ".ssh", "id")+" 2>&1 || true", cwd, nil, &buf)
	if err != nil {
		t.Fatalf("StreamCommand: %v", err)
	}
	_, _ = h.Wait()
	if strings.Contains(buf.String(), secret) {
		t.Errorf("credential leaked through a sandboxed StreamCommand:\n%s", buf.String())
	}
}

func TestStreamWrappedOversizedScriptRunsAndCleansTempFile(t *testing.T) {
	bwrapPath := realBwrapPath(t)
	home := t.TempDir()
	cwd := sandboxtest.MaterializeWorkspace(t, sandbox.MainCheckout)
	sessionTmp := t.TempDir()
	env := kernelWrappedEnv(t, bwrapPath, home, cwd, sessionTmp, sandbox.ModeWorkspaceWrite, true)

	const body = "stdin_data=$(cat)\nprintf 'SANDBOX_STDIN=%d AFTER=ok\\n' \"${#stdin_data}\"\n"
	largeCmd := "# " + strings.Repeat("p", 140<<10) + "\n" + body

	var buf strings.Builder
	h, err := env.StreamCommand(context.Background(), largeCmd, cwd, nil, &buf)
	if err != nil {
		t.Fatalf("sandboxed StreamCommand (>128 KiB): %v", err)
	}
	exitCode, waitErr := h.Wait()
	if waitErr != nil || exitCode != 0 {
		t.Fatalf("sandboxed StreamCommand wait = (exit:%d err:%v) out=%q", exitCode, waitErr, buf.String())
	}
	if buf.String() != "SANDBOX_STDIN=0 AFTER=ok\n" {
		t.Fatalf("sandboxed oversized output = %q, want %q", buf.String(), "SANDBOX_STDIN=0 AFTER=ok\n")
	}
	entries, err := os.ReadDir(sessionTmp)
	if err != nil {
		t.Fatalf("ReadDir(sessionTmp): %v", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".evener-cmd-") {
			t.Fatalf("leftover oversized script file in sandbox sessionTmp: %s", e.Name())
		}
	}
}

// TestStartReleasesTheChildEnvChannelWhenTheScriptCannotBeWritten: a
// sandboxed spawn that fails before exec still closes the private child-env fd
// its confinement opened.
func TestStartReleasesTheChildEnvChannelWhenTheScriptCannotBeWritten(t *testing.T) {
	t.Parallel()
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cwd := sandboxtest.MaterializeWorkspace(t, sandbox.MainCheckout)
	env := kernelWrappedEnv(t, "/usr/bin/bwrap", t.TempDir(), cwd, filepath.Join(blocker, "tmp"), sandbox.ModeWorkspaceWrite, true)

	rt := systemCommandRuntimeFactory{}.Shell(strings.Repeat("#", shellStdinThresholdBytes)).(*systemCommandRuntime)
	rt.Configure(commandRuntimeConfig{Dir: cwd, Env: []string{"PATH=/usr/bin:/bin", "HOME=/home/u"}, Wrapper: env.Wrapper})
	channel := slices.Clone(rt.cmd.ExtraFiles)
	if len(channel) == 0 {
		t.Fatal("confined command carries no child-env channel")
	}
	if err := rt.Start(); err == nil {
		t.Fatal("Start succeeded although the oversized script could not be written")
	}
	for _, f := range channel {
		if _, err := f.Stat(); !errors.Is(err, os.ErrClosed) {
			t.Errorf("child-env channel still open after a failed Start (stat: %v)", err)
		}
	}
}
