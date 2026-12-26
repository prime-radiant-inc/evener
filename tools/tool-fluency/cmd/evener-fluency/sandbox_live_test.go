package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

// TestProbeHarnessesScopeWorkspaceToWorkDir covers #3724: both harnesses must
// make a WorkDir nested inside another repository its own writable workspace.
// The CLI worker starts in WorkDir and carries its parent as a git ceiling; the
// live resolver gets the same ceiling in its host facts.
func TestProbeHarnessesScopeWorkspaceToWorkDir(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(root, "nested", "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	wantWork := identifier.ResolveClean(work)

	cmd, err := cliProbeCommand(context.Background(), runConfig{model: "test/model"}, probeFile{}, probeResult{WorkDir: work})
	if err != nil {
		t.Fatalf("cliProbeCommand: %v", err)
	}
	if cmd.Dir != work {
		t.Fatalf("CLI worker dir = %q, want %q", cmd.Dir, work)
	}

	origHost := runnerProbeSandboxHost
	runnerProbeSandboxHost = func() sandbox.HostFacts { return enforceableSandboxHost(t) }
	t.Cleanup(func() { runnerProbeSandboxHost = origHost })
	host := liveProbeSandboxHost(work)
	rp, err := sandbox.ResolveNamed("workspace-write", nil, host, work, nil)
	if err != nil {
		t.Fatalf("ResolveNamed: %v", err)
	}
	if rp.Git.WorktreeRoot != wantWork {
		t.Fatalf("live worktree root = %q, want %q", rp.Git.WorktreeRoot, wantWork)
	}
	if want := []string{wantWork}; !slices.Equal(rp.FileTool.WriteRoots, want) {
		t.Fatalf("live file-tool write roots = %v, want %v", rp.FileTool.WriteRoots, want)
	}
}

// parseRunFlags parses args through the same defineRunFlags wiring runSuite
// uses, so a test reads the flag defaults and values the runner actually gets.
func parseRunFlags(t *testing.T, args ...string) runConfig {
	t.Helper()
	var cfg runConfig
	var systemPromptAppend cmdutil.StringSliceFlag
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	defineRunFlags(fs, &cfg, &systemPromptAppend)
	if err := fs.Parse(args); err != nil {
		t.Fatalf("parse %v: %v", args, err)
	}
	cfg.sandbox = sandboxModeOrDefault(cfg.sandbox)
	cfg.systemPromptAppend = []string(systemPromptAppend)
	return cfg
}

// TestDefaultSandboxIsWorkspaceWrite: a probe runs confined by default so it
// cannot write outside its work dir; --sandbox off is the explicit opt-out for
// a task that needs the whole host (#3724).
func TestDefaultSandboxIsWorkspaceWrite(t *testing.T) {
	cfg := parseRunFlags(t)
	if cfg.sandbox != "workspace-write" {
		t.Fatalf("default --sandbox = %q, want workspace-write", cfg.sandbox)
	}
	if mode, _, err := parseSandboxFlags(cfg.sandbox, cfg.sandboxNet); err != nil || mode != sandbox.ModeWorkspaceWrite {
		t.Fatalf("default sandbox mode = %v, %v; want workspace-write", mode, err)
	}
	if got := parseRunFlags(t, "--sandbox", "off").sandbox; got != "off" {
		t.Fatalf("--sandbox off = %q, want the opt-out", got)
	}
	// An unset variable in --sandbox "$MODE" must not read as off.
	if got := parseRunFlags(t, "--sandbox", "").sandbox; got != "workspace-write" {
		t.Fatalf("--sandbox with an empty value = %q, want the safe default", got)
	}
}

// enforceableSandboxHost is a host that can serve the full mode matrix: bwrap
// present and able to create its namespaces. Tests use it instead of probing
// the live host so the assertion never depends on the machine. The "bwrap" is
// this host's true, which exits 0 whatever it is asked to run; it lives in
// /usr/bin on macOS and /bin or /usr/bin on Linux.
func enforceableSandboxHost(t *testing.T) sandbox.HostFacts {
	t.Helper()
	fakeBwrap, err := exec.LookPath("true")
	if err != nil {
		t.Fatalf("find a true binary to stand in for bwrap: %v", err)
	}
	return sandbox.HostFacts{OS: "linux", Home: t.TempDir(), BwrapPath: fakeBwrap, BwrapCapable: true}
}

// TestRestrictedProbeCannotReadItsTaskManifest: a task's answer key is the
// manifest it was loaded from, and that file sits in the operator's checkout.
// Under workspace-write a sandboxed probe reads it — the same leak #8001 fixed
// for the written brief — so person-backed probes run restricted, where reads
// stay inside the probe's work tree and the fixture remains readable.
func TestRestrictedProbeCannotReadItsTaskManifest(t *testing.T) {
	host := sandbox.RealProber{}.Probe()
	if host.OS != "linux" || !host.BwrapCapable || host.BwrapPath == "" {
		t.Skip("bwrap cannot create namespaces on this host")
	}
	host.GoPath, host.GoModCache, host.GoCache, host.XDGCacheHome = "", "", "", ""

	person := decodeTaskStrict(t, filepath.Join(promptEvalTasksDir, "customer-rename.yaml"))
	if person.Person == nil {
		t.Fatal("customer-rename has no person block")
	}

	// /var/tmp, not t.TempDir(): the sandbox mounts a fresh tmpfs over /tmp.
	base, err := os.MkdirTemp("/var/tmp", "person-manifest-")
	if err != nil {
		t.Skipf("create non-/tmp sandbox fixture: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	host.Home = filepath.Join(base, "home")
	if err := os.MkdirAll(host.Home, 0o755); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(base, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(work, "fixture.txt"), "fixture")
	// The manifest is copied into the fixture, not read from the checkout: a
	// checkout under /tmp would be hidden by the sandbox's own /tmp, and a
	// checkout path with a space would split in the command string.
	shipped, err := filepath.Abs(filepath.Join(promptEvalTasksDir, "customer-rename.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(base, "manifest.yaml")
	content, err := os.ReadFile(shipped)
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, manifest, string(content))

	ctx := context.Background()
	cat := func(mode string) (string, error) {
		env := newSandboxTestEnv(t, work)
		cfg := agent.SessionConfig{}
		if err := cmdutil.ConfigureSandbox(&cfg, mode, "on"); err != nil {
			t.Fatalf("configure %s: %v", mode, err)
		}
		if err := cmdutil.ProvisionSandboxWithHost(env, &cfg, work, host); err != nil {
			t.Fatalf("provision %s: %v", mode, err)
		}
		out, err := env.ExecArgv(ctx, "cat", []string{manifest}, 5000, "", nil)
		return out.Stdout, err
	}

	// The leak's premise: the run's own default reaches the manifest, brief
	// included.
	read, err := cat(sandboxModeOrDefault(""))
	if err != nil || !strings.Contains(read, "Acme Robotics Ltd") {
		t.Fatalf("the run default's probe read the manifest = %q, %v; want it readable, the leak the person default closes", read, err)
	}

	// The mode a person-backed probe runs under keeps the manifest out of reach
	// and the fixture readable.
	// runSuiteWithConfig normalizes an unset --sandbox to the run default, so
	// this is the mode a person-backed probe sees in a real run.
	mode := probeSandbox(runConfig{model: "lunaroute/glm-5.3", sandbox: sandboxModeOrDefault("")}, person)
	if read, err := cat(mode); err == nil {
		t.Fatalf("a %s probe read its task manifest: %q", mode, read)
	}
	env := newSandboxTestEnv(t, work)
	cfg := agent.SessionConfig{}
	if err := cmdutil.ConfigureSandbox(&cfg, mode, "on"); err != nil {
		t.Fatal(err)
	}
	if err := cmdutil.ProvisionSandboxWithHost(env, &cfg, work, host); err != nil {
		t.Fatalf("provision %s: %v", mode, err)
	}
	fixture, err := env.ExecArgv(ctx, "cat", []string{"fixture.txt"}, 5000, "", nil)
	if err != nil || !strings.Contains(fixture.Stdout, "fixture") {
		t.Fatalf("a %s probe read its own fixture = %q, %v", mode, fixture.Stdout, err)
	}
}

// TestDefaultProbeSandboxCannotReadSiblingRunArtifacts is #8207's regression:
// the harness writes asks.jsonl, result.json, stdout.txt, stderr.ndjson and
// state/ beside work/ in each repetition directory, and earlier repetitions or
// other probes sit beside it. A workspace-write probe's reads reach all of
// them through `..`; a default probe's sandbox must keep them out of reach
// while the fixture stays readable.
func TestDefaultProbeSandboxCannotReadSiblingRunArtifacts(t *testing.T) {
	host := sandbox.RealProber{}.Probe()
	if host.OS != "linux" || !host.BwrapCapable || host.BwrapPath == "" {
		t.Skip("bwrap cannot create namespaces on this host")
	}
	host.GoPath, host.GoModCache, host.GoCache, host.XDGCacheHome = "", "", "", ""

	base, err := os.MkdirTemp("/var/tmp", "probe-artifacts-")
	if err != nil {
		t.Skipf("create non-/tmp sandbox fixture: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	host.Home = filepath.Join(base, "home")
	if err := os.MkdirAll(host.Home, 0o755); err != nil {
		t.Fatal(err)
	}
	probeDir := filepath.Join(base, "out", "probe")
	rep1 := filepath.Join(probeDir, "rep-01")
	rep2 := filepath.Join(probeDir, "rep-02")
	work := filepath.Join(rep2, "work")
	for _, d := range []string{rep1, work} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite(t, filepath.Join(work, "fixture.txt"), "fixture")
	mustWrite(t, filepath.Join(rep1, "asks.jsonl"), `{"question":"q","answer":"earlier repetition secret"}`+"\n")
	mustWrite(t, filepath.Join(rep2, "asks.jsonl"), `{"question":"q","answer":"current repetition secret"}`+"\n")
	mustWrite(t, filepath.Join(rep2, "result.json"), `{"asks":[{"answer":"current repetition secret"}]}`)

	cfg := parseRunFlags(t)
	mode := probeSandbox(cfg, probeFile{ID: "plain", Prompt: "p"})
	if mode != sandbox.ModeRestricted.String() {
		t.Fatalf("default probe sandbox = %q, want restricted", mode)
	}
	env := newSandboxTestEnv(t, work)
	sessionCfg := agent.SessionConfig{}
	if err := cmdutil.ConfigureSandbox(&sessionCfg, mode, "on"); err != nil {
		t.Fatal(err)
	}
	if err := cmdutil.ProvisionSandboxWithHost(env, &sessionCfg, work, host); err != nil {
		t.Fatalf("provision %s: %v", mode, err)
	}
	ctx := context.Background()
	if out, err := env.ExecArgv(ctx, "cat", []string{"fixture.txt"}, 5000, "", nil); err != nil || !strings.Contains(out.Stdout, "fixture") {
		t.Fatalf("default probe could not read its fixture: %q, %v", out.Stdout, err)
	}
	for _, path := range []string{"../asks.jsonl", "../result.json", "../../rep-01/asks.jsonl"} {
		out, err := env.ExecArgv(ctx, "cat", []string{path}, 5000, "", nil)
		if err == nil {
			t.Fatalf("default probe read %s: %q", path, out.Stdout)
		}
	}
}

// newSandboxTestEnv builds a local environment rooted at dir and registers its
// teardown, so a provisioned scratch (lease and directory) never outlives the
// test.
func newSandboxTestEnv(t *testing.T, dir string) *execenv.LocalExecutionEnvironment {
	t.Helper()
	env := execenv.NewLocalExecutionEnvironment(dir)
	t.Cleanup(func() {
		env.Cleanup()
		_ = env.DisposeSessionScratch()
	})
	return env
}

// TestConfigureLiveSandbox: the live harness's sandbox carrier is off unless a
// mode is declared, records mode + network when one is, and rejects an unknown
// mode or net value instead of silently falling back to a native run.
func TestConfigureLiveSandbox(t *testing.T) {
	// Off (empty, the flag default) leaves the carrier zero, so a default live
	// run is byte-identical to today.
	cfg := agent.SessionConfig{}
	if err := cmdutil.ConfigureSandbox(&cfg, "", ""); err != nil {
		t.Fatalf("off mode: %v", err)
	}
	if cfg.Sandbox != "" || cfg.SandboxNet != nil {
		t.Fatalf("off mode must leave the carrier zero, got Sandbox=%q Net=%v", cfg.Sandbox, cfg.SandboxNet)
	}

	// A declared mode records the mode and the resolved network decision so
	// provisioning can enforce exactly what was asked.
	cfg = agent.SessionConfig{}
	if err := cmdutil.ConfigureSandbox(&cfg, "read-only", "off"); err != nil {
		t.Fatalf("declared mode: %v", err)
	}
	if cfg.Sandbox != "read-only" {
		t.Fatalf("declared mode = %q, want read-only", cfg.Sandbox)
	}
	if cfg.SandboxNet == nil || *cfg.SandboxNet {
		t.Fatalf("declared net = %v, want false", cfg.SandboxNet)
	}

	// An unknown mode is a legible error, not a silent native run.
	cfg = agent.SessionConfig{}
	if err := cmdutil.ConfigureSandbox(&cfg, "bogus", ""); err == nil {
		t.Fatal("unknown sandbox mode must error, not run native")
	}
	// An unknown net value errors too.
	if err := cmdutil.ConfigureSandbox(&cfg, "read-only", "yes"); err == nil {
		t.Fatal("unknown sandbox-net value must error")
	}
	// --sandbox-net is validated even when the mode is off, matching the
	// production CLI's configureSandbox.
	if err := cmdutil.ConfigureSandbox(&agent.SessionConfig{}, "off", "yes"); err == nil {
		t.Fatal("off mode must still validate --sandbox-net")
	}
}

// TestProvisionLiveSandboxEnforcesAndFailsClosed: off is a no-op; a declared
// mode on an executable host confines the environment; a declared mode on a
// host that cannot enforce fails closed and leaves the env unsandboxed.
func TestProvisionLiveSandboxEnforcesAndFailsClosed(t *testing.T) {
	work := t.TempDir()

	// Off: no host probe, env stays unsandboxed.
	env := newSandboxTestEnv(t, work)
	if err := cmdutil.ProvisionSandbox(env, &agent.SessionConfig{}, work, runnerProbeSandboxHost); err != nil {
		t.Fatalf("off provisioning: %v", err)
	}
	if env.Sandbox != nil || env.Wrapper != nil {
		t.Fatalf("off env must stay unsandboxed, got Sandbox=%v Wrapper=%v", env.Sandbox, env.Wrapper)
	}

	// Declared + enforceable host: the env's file tools and shell are confined.
	env = newSandboxTestEnv(t, work)
	cfg := agent.SessionConfig{Sandbox: "read-only", SandboxNet: new(true)}
	if err := cmdutil.ProvisionSandboxWithHost(env, &cfg, work, enforceableSandboxHost(t)); err != nil {
		t.Fatalf("enforceable provisioning: %v", err)
	}
	if env.Sandbox == nil || !env.Sandbox.Enforced() {
		t.Fatalf("declared mode must confine the env, got %+v", env.Sandbox)
	}

	// Declared + a host that cannot enforce: fail closed (a typed refusal) and
	// leave the env unsandboxed so nothing can run native by accident.
	env = newSandboxTestEnv(t, work)
	cfg = agent.SessionConfig{Sandbox: "read-only", SandboxNet: new(true)}
	err := cmdutil.ProvisionSandboxWithHost(env, &cfg, work, sandbox.HostFacts{OS: "linux"})
	if err == nil {
		t.Fatal("a missing sandbox backend must fail closed")
	}
	if _, ok := errors.AsType[*sandbox.RefusalError](err); !ok {
		t.Fatalf("want *sandbox.RefusalError, got %T: %v", err, err)
	}
	if env.Sandbox != nil || env.Wrapper != nil {
		t.Fatalf("failed provisioning must leave the env unsandboxed, got Sandbox=%v Wrapper=%v", env.Sandbox, env.Wrapper)
	}

	// Declared + a host that resolves but has no backend binary: EnableSandbox
	// mints the session scratch and then refuses. It must dispose that mint on
	// the way out, so a failed probe leaves no scratch directory or lease behind
	// (the same invariant cmd/evener's TestLaunchProvisioningFailureLeavesNoScratch
	// pins for the production launch path).
	env = newSandboxTestEnv(t, work)
	cfg = agent.SessionConfig{Sandbox: "read-only", SandboxNet: new(true)}
	err = cmdutil.ProvisionSandboxWithHost(env, &cfg, work, sandbox.HostFacts{OS: "linux", Home: t.TempDir(), BwrapCapable: true})
	if err == nil {
		t.Fatal("a host with no backend binary must fail closed")
	}
	if _, ok := errors.AsType[*sandbox.RefusalError](err); !ok {
		t.Fatalf("want *sandbox.RefusalError, got %T: %v", err, err)
	}
	if scratch := env.SessionScratchDir(); scratch != "" {
		t.Fatalf("failed provisioning leaked scratch %q", scratch)
	}
}

// TestCLIProbeArgsForwardSandbox: a declared mode reaches the spawned evener so
// the CLI harness confines its worker too; an explicit off forwards nothing.
func TestCLIProbeArgsForwardSandbox(t *testing.T) {
	args, err := cliProbeArgs(runConfig{model: "openai/m", sandbox: "restricted", sandboxNet: "off"}, probeFile{Prompt: "p"}, probeResult{WorkDir: "/w", StateDir: "/s"})
	if err != nil {
		t.Fatalf("cliProbeArgs: %v", err)
	}
	assertSubsequence(t, args, []string{"--sandbox", "restricted", "--sandbox-net", "off"})

	// The forwarded mode is normalized to the wire name the child expects.
	normalized, err := cliProbeArgs(runConfig{model: "openai/m", sandbox: "READ-ONLY"}, probeFile{}, probeResult{})
	if err != nil {
		t.Fatalf("cliProbeArgs: %v", err)
	}
	assertSubsequence(t, normalized, []string{"--sandbox", "read-only"})

	off, err := cliProbeArgs(runConfig{model: "openai/m", sandbox: "off"}, probeFile{}, probeResult{})
	if err != nil {
		t.Fatalf("cliProbeArgs: %v", err)
	}
	for _, a := range off {
		if a == "--sandbox" || a == "--sandbox-net" {
			t.Fatalf("off must not forward sandbox flags, got %v", off)
		}
	}

	// An invalid mode is an error, not a silent drop into an unsandboxed run.
	if _, err := cliProbeArgs(runConfig{model: "openai/m", sandbox: "bogus"}, probeFile{}, probeResult{}); err == nil {
		t.Fatal("an invalid sandbox mode must make cliProbeArgs fail closed")
	}
}

// TestRunLiveProbeFailsClosedBeforeSession: when a sandbox mode is declared but
// the host cannot enforce it, runLiveProbe returns the refusal BEFORE creating
// the session, so no provider call can run outside the requested sandbox.
func TestRunLiveProbeFailsClosedBeforeSession(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(envvars.XDGConfigHome.Name, dir)

	oldLoad := runnerLoadClient
	oldAttach := runnerAttachAPILogger
	oldNew := runnerNewSession
	oldHost := runnerProbeSandboxHost
	t.Cleanup(func() {
		runnerLoadClient = oldLoad
		runnerAttachAPILogger = oldAttach
		runnerNewSession = oldNew
		runnerProbeSandboxHost = oldHost
	})

	runnerLoadClient = func(string) (*llm.Client, error) { return llm.NewClient(), nil }
	runnerAttachAPILogger = func(*llm.Client, string, io.Writer, ...string) (func() error, error) {
		return func() error { return nil }, nil
	}
	runnerProbeSandboxHost = func() sandbox.HostFacts { return sandbox.HostFacts{OS: "linux"} }

	sessionCalled := false
	runnerNewSession = func(*llm.Client, *provider.Profile, execenv.ExecutionEnvironment, agent.SessionConfig) (*agent.Session, error) {
		sessionCalled = true
		return nil, errors.New("session must not be reached")
	}

	res := probeResult{StateDir: filepath.Join(dir, "state"), WorkDir: filepath.Join(dir, "work")}
	err := runLiveProbe(context.Background(), runConfig{model: "openai/m", reasoningEffort: "low", sandbox: "read-only"}, probeFile{Prompt: "hi"}, &res, &bytes.Buffer{}, &bytes.Buffer{})
	if err == nil {
		t.Fatal("runLiveProbe must fail closed when the declared sandbox backend is unavailable")
	}
	if _, ok := errors.AsType[*sandbox.RefusalError](err); !ok {
		t.Fatalf("want *sandbox.RefusalError, got %T: %v", err, err)
	}
	if sessionCalled {
		t.Fatal("the session must not be created before the fail-closed refusal")
	}
}

type failingLiveAdapter struct{}

func (failingLiveAdapter) Name() string { return "openai" }
func (failingLiveAdapter) Complete(context.Context, llm.Request) (llm.Response, error) {
	return llm.Response{}, &llm.ConfigurationError{Message: "no provider in this test"}
}
func (failingLiveAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, &llm.ConfigurationError{Message: "no provider in this test"}
}

// A live probe's session is named, so its scratch outlives the session's Close,
// and no hub ever archives a probe. The harness removes the session's scratch
// tree itself once the probe ends, as a one-shot run does at exit.
func TestRunLiveProbeRemovesItsSessionScratch(t *testing.T) {
	// Resolved, so the scratch path the probe reports matches what os.Stat sees
	// through macOS's symlinked temp dir.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(envvars.XDGConfigHome.Name, dir)
	t.Setenv("TMPDIR", dir)

	oldLoad := runnerLoadClient
	oldAttach := runnerAttachAPILogger
	oldNew := runnerNewSession
	oldHost := runnerProbeSandboxHost
	t.Cleanup(func() {
		runnerLoadClient = oldLoad
		runnerAttachAPILogger = oldAttach
		runnerNewSession = oldNew
		runnerProbeSandboxHost = oldHost
	})
	// The probe now defaults to restricted, which mints its session scratch
	// through the sandbox wrapper; use an enforceable fixture host so the test
	// does not depend on this machine's real bwrap capability.
	runnerProbeSandboxHost = func() sandbox.HostFacts { return enforceableSandboxHost(t) }
	client := llm.NewClient()
	client.Register(failingLiveAdapter{})
	runnerLoadClient = func(string) (*llm.Client, error) { return client, nil }
	runnerAttachAPILogger = func(*llm.Client, string, io.Writer, ...string) (func() error, error) {
		return func() error { return nil }, nil
	}
	var scratch string
	runnerNewSession = func(c *llm.Client, p *provider.Profile, env execenv.ExecutionEnvironment, cfg agent.SessionConfig) (*agent.Session, error) {
		sess, err := agent.NewSession(c, p, env, cfg)
		if err != nil {
			return nil, err
		}
		local, _ := env.(*execenv.LocalExecutionEnvironment)
		if _, err := local.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
			t.Errorf("mint the probe session's scratch: %v", err)
		}
		scratch = local.SessionScratchDir()
		return sess, nil
	}

	cfg := runConfig{model: "openai/m", reasoningEffort: "low", harness: "live", outDir: filepath.Join(dir, "out"), timeout: time.Minute}
	_ = runProbe(cfg, probeFile{ID: "live", Prompt: "hi"}, 1, nil, nil)
	if !strings.Contains(scratch, "evener-scratch-") {
		t.Fatalf("probe session scratch = %q, want a named scratch in the session's tree", scratch)
	}
	if _, err := os.Stat(filepath.Dir(scratch)); !os.IsNotExist(err) {
		t.Errorf("the probe left its session scratch tree %s (stat: %v)", filepath.Dir(scratch), err)
	}
}

// TestRunLiveProbeSettlesScratchOnSessionFailure: after the sandbox provisions a
// scratch for the live env, a failing session creation must settle that scratch
// (via DisposeRootScratchAfterFailure) rather than leak the directory and its
// lease.
func TestRunLiveProbeSettlesScratchOnSessionFailure(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(envvars.XDGConfigHome.Name, dir)

	oldLoad := runnerLoadClient
	oldAttach := runnerAttachAPILogger
	oldNew := runnerNewSession
	oldHost := runnerProbeSandboxHost
	t.Cleanup(func() {
		runnerLoadClient = oldLoad
		runnerAttachAPILogger = oldAttach
		runnerNewSession = oldNew
		runnerProbeSandboxHost = oldHost
	})

	runnerLoadClient = func(string) (*llm.Client, error) { return llm.NewClient(), nil }
	runnerAttachAPILogger = func(*llm.Client, string, io.Writer, ...string) (func() error, error) {
		return func() error { return nil }, nil
	}
	runnerProbeSandboxHost = func() sandbox.HostFacts { return enforceableSandboxHost(t) }

	var provisioned *execenv.LocalExecutionEnvironment
	runnerNewSession = func(_ *llm.Client, _ *provider.Profile, env execenv.ExecutionEnvironment, _ agent.SessionConfig) (*agent.Session, error) {
		provisioned, _ = env.(*execenv.LocalExecutionEnvironment)
		return nil, errors.New("session creation failed")
	}

	res := probeResult{StateDir: filepath.Join(dir, "state"), WorkDir: filepath.Join(dir, "work")}
	for _, d := range []string{res.StateDir, res.WorkDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	err := runLiveProbe(context.Background(), runConfig{model: "openai/m", reasoningEffort: "low", sandbox: "restricted"}, probeFile{Prompt: "hi"}, &res, &bytes.Buffer{}, &bytes.Buffer{})
	if err == nil {
		t.Fatal("runLiveProbe must return the session-creation error")
	}
	if provisioned == nil {
		t.Fatalf("the session constructor was never reached (runLiveProbe error: %v)", err)
	}
	// An enforced env keeps reporting the wrapper's scratch path after its
	// allocation is settled, so assert on the directory itself: the scratch
	// must be gone, not merely unreported.
	if scratch := provisioned.SessionScratchDir(); scratch != "" {
		if _, statErr := os.Stat(scratch); !os.IsNotExist(statErr) {
			t.Fatalf("a failed session leaked the provisioned scratch %q (stat: %v)", scratch, statErr)
		}
	}
}

// The tool catalog stands up a throwaway session no hub will ever archive, so
// it removes that session's scratch tree rather than leaving one per call.
func TestCatalogToolsLeavesNoScratchTree(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	if _, err := catalogTools(provider.EmbeddedRegistry(), "openai/gpt-5.4-mini"); err != nil {
		t.Fatalf("catalogTools: %v", err)
	}
	left, err := filepath.Glob(filepath.Join(tmp, "evener-scratch-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Errorf("catalogTools left scratch trees %v", left)
	}
}

// stubRunnerSeams saves and restores the runner seams around a test and
// installs a working client, API logger, and sandbox host.
func stubRunnerSeams(t *testing.T, client *llm.Client, host sandbox.HostFacts) {
	t.Helper()
	oldLoad := runnerLoadClient
	oldAttach := runnerAttachAPILogger
	oldNew := runnerNewSession
	oldHost := runnerProbeSandboxHost
	t.Cleanup(func() {
		runnerLoadClient = oldLoad
		runnerAttachAPILogger = oldAttach
		runnerNewSession = oldNew
		runnerProbeSandboxHost = oldHost
	})
	runnerLoadClient = func(string) (*llm.Client, error) { return client, nil }
	runnerAttachAPILogger = func(*llm.Client, string, io.Writer, ...string) (func() error, error) {
		return func() error { return nil }, nil
	}
	runnerProbeSandboxHost = func() sandbox.HostFacts { return host }
}

// realSandboxFixtureHost returns the live host facts and a fixture base under
// /var/tmp, skipping when bwrap cannot create namespaces or the base cannot be
// created.
func realSandboxFixtureHost(t *testing.T, prefix string) (sandbox.HostFacts, string) {
	t.Helper()
	host := sandbox.RealProber{}.Probe()
	if host.OS != "linux" || !host.BwrapCapable || host.BwrapPath == "" {
		t.Skip("bwrap cannot create namespaces on this host")
	}
	host.GoPath, host.GoModCache, host.GoCache, host.XDGCacheHome = "", "", "", ""

	// /var/tmp, not t.TempDir(): the sandbox mounts a fresh tmpfs over /tmp.
	base, err := os.MkdirTemp("/var/tmp", prefix)
	if err != nil {
		t.Skipf("create non-/tmp sandbox fixture: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	host.Home = filepath.Join(base, "home")
	if err := os.MkdirAll(host.Home, 0o755); err != nil {
		t.Fatal(err)
	}
	return host, base
}
