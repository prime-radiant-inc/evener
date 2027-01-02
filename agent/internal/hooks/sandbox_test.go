package hooks

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
	"primeradiant.com/evener/internal/testfs"
)

// TestHookCommandEnvScrubsSecrets covers reconciliation #5: hook commands built
// their env straight from os.Environ(), so they saw evener's provider API key that
// every other spawned command already scrubs. The scrub now applies to hook env
// regardless of sandboxing.
func TestHookCommandEnvScrubsSecrets(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "sk-must-not-leak")
	t.Setenv("MY_SECRET", "nope")
	t.Setenv("GITHUB_TOKEN", "ghp-nope")
	t.Setenv("HARMLESS", "keep-me")

	hook := plugin.RegisteredHook{Type: "command", Command: "env", Timeout: 5}
	res, err := executeCommandHook(context.Background(), hook, Input{CWD: "/tmp", HookEventName: "X"}, newSystemCommandHookRuntime())
	if err != nil {
		t.Fatalf("executeCommandHook: %v", err)
	}
	for _, leaked := range []string{"sk-must-not-leak", "OPENAI_API_KEY", "MY_SECRET", "GITHUB_TOKEN"} {
		if strings.Contains(res.Stdout, leaked) {
			t.Errorf("hook env leaked %q:\n%s", leaked, res.Stdout)
		}
	}
	if !strings.Contains(res.Stdout, "HARMLESS=keep-me") {
		t.Errorf("hook env must keep non-secret vars:\n%s", res.Stdout)
	}
}

func realBwrapWrapper(t *testing.T, home, cwd, sessionTmp string) *sandbox.Wrapper {
	t.Helper()
	facts := sandboxtest.RealBwrap(t)
	facts.Home = home
	net := true
	rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite, Network: &net}, facts, cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	w, err := sandbox.NewWrapper(rp, facts.BwrapPath, sandbox.SessionDirs{Scratch: t.TempDir(), Tmp: sessionTmp})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	return w
}

func TestHookCommandConfined(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	const secret = "HOOK-LEAKED-SECRET"
	if err := os.WriteFile(filepath.Join(home, ".ssh", "id"), []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	cwd := sandboxtest.MaterializeWorkspace(t, sandbox.MainCheckout)
	w := realBwrapWrapper(t, home, cwd, t.TempDir())

	hook := plugin.RegisteredHook{
		Type:    "command",
		Command: "cat " + filepath.Join(home, ".ssh", "id") + " 2>&1 || true; echo comm=$(cat /proc/1/comm)",
		Timeout: 15,
	}
	res, err := executeCommandHook(context.Background(), hook, Input{CWD: cwd, HookEventName: "PreToolUse"}, newSystemCommandHookRuntime(), w)
	if err != nil {
		t.Fatalf("executeCommandHook: %v", err)
	}
	if strings.Contains(res.Stdout+res.Stderr, secret) {
		t.Errorf("a sandboxed hook leaked a masked credential:\n%s\n%s", res.Stdout, res.Stderr)
	}
	if !strings.Contains(res.Stdout, "comm=bwrap") {
		t.Errorf("a sandboxed hook must run under the kernel sandbox (PID 1 = bwrap):\n%s", res.Stdout)
	}
}

// A session started in a nested package runs its hooks at the Git worktree
// root, so the env floor must judge npm's project config there. A root .npmrc
// naming an unserved external cache has to fall back to the session temp
// (#4542 review).
func TestHookCommandFloorUsesTheConfinedWorktreeDir(t *testing.T) {
	worktree := sandboxtest.MaterializeWorkspace(t, sandbox.MainCheckout)
	packageDir := filepath.Join(worktree, "packages", "foo")
	packageCache := filepath.Join(t.TempDir(), "package-npm")
	rootCache := filepath.Join(t.TempDir(), "root-npm")
	for _, dir := range []string{packageDir, packageCache, rootCache} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(filepath.Join(packageDir, "package.json"), "{}\n")
	writeFile(filepath.Join(packageDir, ".npmrc"), "cache="+packageCache+"\n")
	writeFile(filepath.Join(worktree, ".npmrc"), "cache="+rootCache+"\n")

	home := t.TempDir()
	sessionTmp := testfs.CanonicalTempDir(t)
	net := true
	rp, err := sandbox.Resolve(
		sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite, Network: &net},
		sandbox.HostFacts{
			OS: "linux", Home: home, BwrapPath: "/usr/bin/bwrap", BwrapCapable: true,
			OverlaySupported: true,
		},
		packageDir)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if rp.CacheStrategy != sandbox.CacheOverlay {
		t.Fatalf("test premise: cache strategy = %v, want overlay", rp.CacheStrategy)
	}
	if rp.SessionDir != packageDir || rp.Git.WorktreeRoot != worktree {
		t.Fatalf("test premise: session dir = %q, worktree root = %q", rp.SessionDir, rp.Git.WorktreeRoot)
	}
	if !slices.Contains(rp.CacheRoots, packageCache) || slices.Contains(rp.CacheRoots, rootCache) {
		t.Fatalf("test premise: cache roots = %v, want the package cache only", rp.CacheRoots)
	}
	w, err := sandbox.NewWrapper(rp, "/usr/bin/bwrap", sandbox.SessionDirs{Scratch: t.TempDir(), Tmp: sessionTmp})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}

	got, workdir := "", ""
	runtime := systemCommandHookRuntime{run: func(_ context.Context, _ commandHookInvocation, cmd *exec.Cmd) error {
		for i := 0; i+1 < len(cmd.Args); i++ {
			if cmd.Args[i] == "--chdir" {
				workdir = cmd.Args[i+1]
				break
			}
		}
		got = sandboxtest.ConfinedChildEnv(t, cmd)["npm_config_cache"]
		return nil
	}}
	if _, err := runtime.Run(context.Background(), commandHookInvocation{
		Program: "scripted-hook", Timeout: time.Second,
		Env: []string{"HOME=" + home}, SandboxWrapper: w,
	}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if workdir != worktree {
		t.Fatalf("hook workdir = %q, want the worktree root %q", workdir, worktree)
	}
	if want := filepath.Join(sessionTmp, ".evener-cache", "npm"); got != want {
		t.Fatalf("npm_config_cache = %q, want the session temp %q", got, want)
	}
}

func TestSandboxedHookKeepsOnlyAbsolutePathEntries(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	worktree := sandboxtest.MaterializeWorkspace(t, sandbox.MainCheckout)
	rp, err := sandbox.Resolve(
		sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite},
		sandbox.HostFacts{OS: "linux", Home: home, BwrapPath: "/usr/bin/bwrap", BwrapCapable: true},
		worktree)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	w, err := sandbox.NewWrapper(rp, "/usr/bin/bwrap", sandbox.SessionDirs{Scratch: t.TempDir(), Tmp: t.TempDir()})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}

	gotPath := ""
	inspect := systemCommandHookRuntime{run: func(_ context.Context, _ commandHookInvocation, cmd *exec.Cmd) error {
		gotPath = sandboxtest.ConfinedChildEnv(t, cmd)["PATH"]
		return nil
	}}
	if _, err := inspect.Run(context.Background(), commandHookInvocation{
		Program: "sh", Timeout: time.Second,
		Env: []string{"PATH=:/usr/bin:.:./node_modules/.bin:/bin:", "HOME=" + home}, SandboxWrapper: w,
	}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if gotPath != "/usr/bin:/bin" {
		t.Fatalf("confined hook PATH = %q, want /usr/bin:/bin", gotPath)
	}

	var startErr error
	checkStart := systemCommandHookRuntime{run: func(_ context.Context, _ commandHookInvocation, cmd *exec.Cmd) error {
		startErr = cmd.Err
		return nil
	}}
	if _, err := checkStart.Run(context.Background(), commandHookInvocation{
		Program: "sh", Timeout: time.Second,
		Env: []string{"PATH=.:./node_modules/.bin", "HOME=" + home}, SandboxWrapper: w,
	}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !errors.Is(startErr, exec.ErrNotFound) {
		t.Fatalf("confined hook cmd.Err with relative-only PATH = %v, want exec.ErrNotFound", startErr)
	}
}

type recordingSandboxWrapperRuntime struct {
	invocations []commandHookInvocation
}

func (r *recordingSandboxWrapperRuntime) Environ() []string { return nil }

func (r *recordingSandboxWrapperRuntime) Run(_ context.Context, invocation commandHookInvocation) (hookResult, error) {
	r.invocations = append(r.invocations, invocation)
	return hookResult{}, nil
}

func TestSetSandboxWrapperControlsCommandHookInvocation(t *testing.T) {
	runner := NewRunner(nil, "gpt-5")
	runtime := &recordingSandboxWrapperRuntime{}
	runner.commandHookRuntime = runtime
	hook := plugin.RegisteredHook{Type: "command", Command: "echo hook", Timeout: 1}
	wrapper := &sandbox.Wrapper{}

	runner.SetSandboxWrapper(wrapper)
	runner.runHook(context.Background(), hook, plugin.HookNotification, Input{})
	if len(runtime.invocations) != 1 || runtime.invocations[0].SandboxWrapper != wrapper {
		t.Fatalf("sandboxed invocations = %+v, want 1 with wrapper %p", runtime.invocations, wrapper)
	}

	runner.SetSandboxWrapper(nil)
	runner.runHook(context.Background(), hook, plugin.HookNotification, Input{})
	if len(runtime.invocations) != 2 || runtime.invocations[1].SandboxWrapper != nil {
		t.Fatalf("unconfined invocations = %+v, want 2 with nil wrapper", runtime.invocations)
	}
}

func TestHookCommandWaitsForAnUnconfirmedSandbox(t *testing.T) {
	t.Parallel()
	outcomes := []sandbox.CheckOutcome{sandbox.CheckInconclusive, sandbox.CheckPassed}
	recheck := sandbox.NewBackendRecheck(func() sandbox.CheckOutcome {
		outcome := outcomes[0]
		outcomes = outcomes[1:]
		return outcome
	})
	host := sandbox.HostFacts{OS: "linux", Home: t.TempDir(), BwrapPath: "/usr/bin/bwrap", BwrapRecheck: recheck}
	rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite}, host, t.TempDir())
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	w, err := sandbox.NewWrapper(rp, host.BwrapPath, sandbox.SessionDirs{Scratch: t.TempDir()})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}

	var spawned []string
	runtime := systemCommandHookRuntime{run: func(_ context.Context, _ commandHookInvocation, cmd *exec.Cmd) error {
		spawned = append(spawned, cmd.Path)
		return nil
	}}
	invocation := commandHookInvocation{Program: "scripted-hook", Timeout: time.Second, SandboxWrapper: w}

	_, err = runtime.Run(context.Background(), invocation)
	var refusal *sandbox.RefusalError
	if !errors.As(err, &refusal) || refusal.Kind != sandbox.RefusalUnconfirmed || len(spawned) != 0 {
		t.Fatalf("an unconfirmed sandbox must refuse the hook before spawning: err=%v spawned=%v", err, spawned)
	}

	if _, err := runtime.Run(context.Background(), invocation); err != nil {
		t.Fatalf("the hook must run once the check passes: %v", err)
	}
	if len(spawned) != 1 || spawned[0] != host.BwrapPath {
		t.Fatalf("the confirmed hook must spawn confined under bwrap, spawned %v", spawned)
	}
}

// TestUnconfirmedSandboxDeniesTheToolAGuardHookCouldNotCheck: a PreToolUse
// hook that cannot run because its sandbox refused the spawn, whether the host
// check has not answered or answered no, refuses the tool call it guards, so
// the call never proceeds without the user's guard.
func TestUnconfirmedSandboxDeniesTheToolAGuardHookCouldNotCheck(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		outcome sandbox.CheckOutcome
	}{
		{"check has not answered", sandbox.CheckInconclusive},
		{"check answered no", sandbox.CheckFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			recheck := sandbox.NewBackendRecheck(func() sandbox.CheckOutcome { return tc.outcome })
			host := sandbox.HostFacts{OS: "linux", Home: t.TempDir(), BwrapPath: "/usr/bin/bwrap", BwrapRecheck: recheck}
			rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite}, host, t.TempDir())
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			w, err := sandbox.NewWrapper(rp, host.BwrapPath, sandbox.SessionDirs{Scratch: t.TempDir()})
			if err != nil {
				t.Fatalf("NewWrapper: %v", err)
			}
			spawned := 0
			runner := newRunner(nil, "")
			runner.commandHookRuntime = systemCommandHookRuntime{run: func(context.Context, commandHookInvocation, *exec.Cmd) error {
				spawned++
				return nil
			}}
			runner.SetSandboxWrapper(w)
			runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{Matcher: "*", Type: "command", Timeout: 30, Command: "guard"})

			for range 2 {
				result := runner.RunPreToolUse(context.Background(), Input{CWD: t.TempDir(), HookEventName: "PreToolUse", ToolName: "Bash"})
				if !result.Denied || result.DenyMessage == "" || spawned != 0 {
					t.Fatalf("a guard its sandbox refused must deny the tool with a reason and spawn nothing: denied=%v message=%q spawned=%d",
						result.Denied, result.DenyMessage, spawned)
				}
			}
		})
	}
}
