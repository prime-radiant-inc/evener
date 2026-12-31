package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/llm"
)

// TestConfigureSandboxOffIsNoop: --sandbox off (the default) leaves the config's
// carrier fields untouched, so a default session is byte-identical to today.
func TestConfigureSandboxOffIsNoop(t *testing.T) {
	cfg := agent.SessionConfig{}
	if err := cmdutil.ConfigureSandbox(&cfg, "off", "on"); err != nil {
		t.Fatalf("off must not error: %v", err)
	}
	if cfg.Sandbox != "" || cfg.SandboxNet != nil {
		t.Errorf("off must leave the carrier fields zero (byte-identical no-op), got Sandbox=%q SandboxNet=%v", cfg.Sandbox, cfg.SandboxNet)
	}

	// An unset mode ("" — internal callers that skip the flag layer) is also off,
	// not an "unknown mode" error.
	empty := agent.SessionConfig{}
	if err := cmdutil.ConfigureSandbox(&empty, "", ""); err != nil {
		t.Fatalf("empty mode must default to off, got error: %v", err)
	}
	if empty.Sandbox != "" || empty.SandboxNet != nil {
		t.Errorf("empty mode must leave carrier fields zero, got Sandbox=%q SandboxNet=%v", empty.Sandbox, empty.SandboxNet)
	}
}

// TestConfigureSandboxNonOffCarriesInert: with the M5 flag-live flip, a non-off
// mode NO LONGER errors at the flag boundary (the M1 feature gate is gone) — it
// parses the mode + network decision into the carrier fields so the resolved policy
// round-trips into the persisted meta. Enforcement is engaged separately by
// provisionSandbox at env construction; configureSandbox stays a pure parse.
func TestConfigureSandboxNonOffCarriesInert(t *testing.T) {
	for _, mode := range []string{"read-only", "workspace-write", "restricted"} {
		cfg := agent.SessionConfig{}
		if err := cmdutil.ConfigureSandbox(&cfg, mode, "off"); err != nil {
			t.Fatalf("mode %q must no longer error at the flag boundary (gate removed): %v", mode, err)
		}
		if cfg.Sandbox != mode {
			t.Errorf("mode %q must parse into cfg.Sandbox, got %q", mode, cfg.Sandbox)
		}
		if cfg.SandboxNet == nil || *cfg.SandboxNet {
			t.Errorf("mode %q: --sandbox-net off must parse into cfg.SandboxNet=false, got %v", mode, cfg.SandboxNet)
		}
	}
}

// TestConfigureSandboxBadValues: an unknown mode or net value is a clear error.
func TestConfigureSandboxBadValues(t *testing.T) {
	cfg := agent.SessionConfig{}
	if err := cmdutil.ConfigureSandbox(&cfg, "bogus", "on"); err == nil {
		t.Error("an unknown --sandbox mode must error")
	}
	if err := cmdutil.ConfigureSandbox(&cfg, "off", "maybe"); err == nil {
		t.Error("an invalid --sandbox-net value must error")
	}
}

// TestSandboxFlagOffIsInert proves the live-flip is a byte-identical no-op for off:
// provisionSandbox leaves the env unsandboxed (nil policy, nil wrapper) and there is
// no enforcement line. It uses the PRODUCTION provisionSandbox, which short-circuits
// off BEFORE probing the host, so the default path never forks the capability probes.
func TestSandboxFlagOffIsInert(t *testing.T) {
	worktree := t.TempDir()
	cfg := agent.SessionConfig{}
	if err := cmdutil.ConfigureSandbox(&cfg, "off", "on"); err != nil {
		t.Fatalf("cmdutil.ConfigureSandbox(off): %v", err)
	}
	env := execenv.NewLocalExecutionEnvironment(worktree)
	t.Cleanup(env.Cleanup)
	if err := provisionSandbox(env, &cfg, worktree); err != nil {
		t.Fatalf("off provisioning must not error: %v", err)
	}
	if env.Sandbox != nil || env.Wrapper != nil {
		t.Errorf("off must leave the env unsandboxed, got Sandbox=%v Wrapper=%v", env.Sandbox, env.Wrapper)
	}
	if line := sandboxEnforcementLine(env); line != "" {
		t.Errorf("off must have no enforcement line, got %q", line)
	}
}

// TestSandboxFlagRestrictedEnforces is the M5 acceptance proof that the live flag
// path actually enforces: --sandbox restricted, set purely through the CLI helpers
// (configureSandbox + provisionSandbox), builds an ENFORCED env on this bwrap host,
// denies an out-of-worktree write (file-tool layer), masks a credential from a
// spawned process (kernel layer), and reports a truthful enforcement line. Gated on
// a real bwrap host and skipped under -short (the integration-gate convention).
func TestSandboxFlagRestrictedEnforces(t *testing.T) {
	if testing.Short() {
		t.Skip("real-bwrap sandbox flag path skipped under -short")
	}
	t.Run("empty regular global git config", func(t *testing.T) {
		home := t.TempDir()
		config := filepath.Join(home, "gitconfig-empty")
		if err := os.WriteFile(config, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GIT_CONFIG_GLOBAL", config)
		runRestrictedSandboxEnforces(t, home)
	})
	t.Run("global git config on the null device", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
		runRestrictedSandboxEnforces(t, home)
	})
}

func runRestrictedSandboxEnforces(t *testing.T, home string) {
	t.Helper()
	facts := sandbox.RealProber{}.Probe()
	if facts.OS != "linux" || !facts.BwrapCapable || facts.BwrapPath == "" {
		t.Skip("bwrap not capable on this host")
	}
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	const secret = "SANDBOX-FLAG-SECRET-material-do-not-leak"
	secretPath := filepath.Join(home, ".ssh", "id_ed25519")
	if err := os.WriteFile(secretPath, []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	facts.Home = home // anchor the credential denylist at the fake home

	worktree := filepath.Join(home, "project")
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatal(err)
	}

	// The flag boundary: a non-off mode now carries inert without erroring (gate gone).
	cfg := agent.SessionConfig{}
	if err := cmdutil.ConfigureSandbox(&cfg, "restricted", "on"); err != nil {
		t.Fatalf("cmdutil.ConfigureSandbox(restricted): %v", err)
	}

	// The live-flip: provisioning builds an enforced env (file-tool layer + wrapper).
	env := execenv.NewLocalExecutionEnvironment(worktree)
	t.Cleanup(env.Cleanup)
	if err := cmdutil.ProvisionSandboxWithHost(env, &cfg, worktree, facts); err != nil {
		t.Fatalf("cmdutil.ProvisionSandboxWithHost(restricted): %v", err)
	}
	if env.Sandbox == nil || !env.Sandbox.Enforced() {
		t.Fatal("restricted flag path must build an enforced env")
	}
	if env.Wrapper == nil {
		t.Error("restricted flag path must attach a kernel wrapper")
	}

	// The startup enforcement line names the actual backend + mode (never overstates).
	line := sandboxEnforcementLine(env)
	if !strings.Contains(line, "bwrap") || !strings.Contains(line, "restricted") {
		t.Errorf("enforcement line must name bwrap + restricted, got %q", line)
	}

	// File-tool enforcement: an out-of-worktree write is a typed denial and never
	// reaches the host.
	outside := filepath.Join(home, "escape.txt")
	if _, werr := env.WriteFile(outside, "pwned"); !errors.As(werr, new(*sandbox.DeniedError)) {
		t.Errorf("out-of-worktree write under restricted must be a *sandbox.DeniedError, got %v", werr)
	}
	if _, err := os.Stat(outside); err == nil {
		t.Error("the denied out-of-worktree write must not reach the host filesystem")
	}

	// Kernel enforcement: a spawned process cannot read the masked credential.
	res, err := env.ExecCommand(context.Background(), "cat "+secretPath+" 2>&1 || true", 15000, worktree, nil)
	if err != nil {
		t.Fatalf("spawn under restricted failed: %v", err)
	}
	if strings.Contains(res.Stdout+res.Stderr, secret) {
		t.Errorf("a spawned process read the masked credential through the flag-provisioned sandbox:\n%s%s", res.Stdout, res.Stderr)
	}
}

// TestSandboxReprovisionAfterCleanup proves /clear provisions a new session with
// fresh scratch while retaining the old session's scratch for handoff. Like the
// production clear path, it resets the session ID and builds a fresh env: resuming
// the same named session intentionally reopens its scratch. Gated on a real bwrap
// host and skipped under -short.
func TestSandboxReprovisionAfterCleanup(t *testing.T) {
	if testing.Short() {
		t.Skip("real-bwrap sandbox re-provision skipped under -short")
	}
	facts := sandbox.RealProber{}.Probe()
	if facts.OS != "linux" || !facts.BwrapCapable || facts.BwrapPath == "" {
		t.Skip("bwrap not capable on this host")
	}
	home := t.TempDir()
	facts.Home = home
	worktree := filepath.Join(home, "project")
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := agent.SessionConfig{}
	if err := cmdutil.ConfigureSandbox(&cfg, "workspace-write", "on"); err != nil {
		t.Fatalf("configureSandbox: %v", err)
	}
	env := execenv.NewLocalExecutionEnvironment(worktree)
	t.Cleanup(env.Cleanup)
	if err := cmdutil.ProvisionSandboxWithHost(env, &cfg, worktree, facts); err != nil {
		t.Fatalf("first provision: %v", err)
	}
	if env.Wrapper == nil {
		t.Fatal("first provision must attach a wrapper")
	}
	tmp1 := env.Wrapper.ScratchDir()
	if _, err := os.Stat(tmp1); err != nil {
		t.Fatalf("first session tmp must exist: %v", err)
	}
	artifact := filepath.Join(tmp1, "handoff.txt")
	if err := os.WriteFile(artifact, []byte("handoff"), 0o600); err != nil {
		t.Fatal(err)
	}

	// The old session's Close() releases its env's lease but RETAINS
	// the scratch dir on disk for human handoff (6190f9d46, "retain delegate
	// scratch for handoff") - the /clear scenario must not destroy artifacts
	// a person may still want.
	env.Cleanup()
	if _, err := os.Stat(tmp1); err != nil {
		t.Errorf("first session tmp must be retained after Cleanup (handoff contract): %v", err)
	}

	// /clear copies the launch config, clears its picked ID, and provisions a new
	// env. Reusing either identity would instead model same-session scratch reuse.
	clearCfg := cfg
	clearCfg.SessionID = ""
	clearEnv := execenv.NewLocalExecutionEnvironment(worktree)
	t.Cleanup(clearEnv.Cleanup)
	if err := cmdutil.ProvisionSandboxWithHost(clearEnv, &clearCfg, worktree, facts); err != nil {
		t.Fatalf("re-provision after cleanup: %v", err)
	}
	if clearCfg.SessionID == "" || clearCfg.SessionID == cfg.SessionID {
		t.Fatal("cleared session must have a fresh identity")
	}
	// Old teardown must also be harmless while the replacement is live.
	env.Cleanup()
	if _, err := os.Stat(tmp1); err != nil {
		t.Errorf("first session tmp must remain after re-provision: %v", err)
	}
	if got, err := os.ReadFile(artifact); err != nil || string(got) != "handoff" {
		t.Errorf("old session's handoff artifact changed: %q, %v", got, err)
	}
	if clearEnv.Sandbox == nil || !clearEnv.Sandbox.Enforced() || clearEnv.Wrapper == nil {
		t.Fatal("re-provision must rebuild an enforced env")
	}
	tmp2 := clearEnv.Wrapper.ScratchDir()
	if tmp2 == tmp1 {
		t.Error("re-provision must mint a fresh tmp, not reuse the retained one")
	}
	if _, err := os.Stat(tmp2); err != nil {
		t.Errorf("re-provisioned session tmp must exist: %v", err)
	}
	// A spawn under the re-provisioned env runs (the cleared session is usable).
	res, err := clearEnv.ExecCommand(context.Background(), "echo REPROVISION-OK", 15000, worktree, nil)
	if err != nil {
		t.Fatalf("spawn after re-provision failed: %v", err)
	}
	if res.ExitCode != 0 {
		t.Errorf("spawn after re-provision exited %d: %q %q", res.ExitCode, res.Stdout, res.Stderr)
	}
	if !strings.Contains(res.Stdout, "REPROVISION-OK") {
		t.Errorf("spawn after re-provision did not run: %q %q", res.Stdout, res.Stderr)
	}
}

// TestReconcileClearSandbox: serve's /clear reuses the env, so the cleared session's
// config must inherit the env's ACTUAL sandbox (which on resume is the persisted
// mode, not the launch flag). An enforced env stamps its mode+net onto the cleared
// config; an off env clears the carrier so a launch flag can't make a cleared session
// persist a sandbox it isn't running. Hermetic: reconcile reads only the resolved
// policy inputs, so env.Sandbox is set directly (no bwrap needed).
func TestReconcileClearSandbox(t *testing.T) {
	home := t.TempDir()
	worktree := filepath.Join(home, "project")
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatal(err)
	}
	host := sandbox.HostFacts{OS: "linux", Home: home, BwrapPath: "/usr/bin/bwrap", BwrapCapable: true}
	net := false
	rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted, Network: &net}, host, worktree)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	// Enforced env (restricted, net off) but the launch flag was off: the cleared
	// config must inherit the env's mode + net so persisted and runtime agree.
	env := execenv.NewLocalExecutionEnvironment(worktree)
	env.Sandbox = &rp
	cfg := agent.SessionConfig{}
	reconcileClearSandbox(&cfg, env)
	if cfg.Sandbox != "restricted" {
		t.Errorf("cleared config must inherit the env mode, got %q", cfg.Sandbox)
	}
	if cfg.SandboxNet == nil || *cfg.SandboxNet {
		t.Errorf("cleared config must inherit net=off from the env, got %v", cfg.SandboxNet)
	}

	// Off env: the carrier is cleared even if the launch flag set a mode, so a
	// cleared session never persists a sandbox its env isn't enforcing.
	offEnv := execenv.NewLocalExecutionEnvironment(worktree)
	yes := true
	offCfg := agent.SessionConfig{Sandbox: "restricted", SandboxNet: &yes}
	reconcileClearSandbox(&offCfg, offEnv)
	if offCfg.Sandbox != "" || offCfg.SandboxNet != nil {
		t.Errorf("off env must clear the carrier, got Sandbox=%q Net=%v", offCfg.Sandbox, offCfg.SandboxNet)
	}
}

// backendlessSandboxHost resolves a mode successfully and then has no binary to
// enforce it with: EnableSandbox mints the session scratch it would have wrapped
// and only THEN refuses. It is the one provisioning failure that could leave a
// scratch directory, and the lease under it, behind.
func backendlessSandboxHost(t *testing.T) sandbox.HostFacts {
	t.Helper()
	return sandbox.HostFacts{OS: "linux", Home: t.TempDir(), BwrapCapable: true}
}

// A fresh session's sandbox is provisioned before NewSession picks the session's
// ID, so provisioning picks it: the scratch EnableSandbox mints must sit in the
// session's own tree, where archiving the session finds it.
func TestProvisionSandboxNamesTheFreshSessionsScratch(t *testing.T) {
	t.Setenv("TMPDIR", testfs.CanonicalTempDir(t))
	facts := sandbox.HostFacts{OS: "linux", Home: t.TempDir(), BwrapPath: "/usr/bin/bwrap", BwrapCapable: true}
	worktree := t.TempDir()
	cfg := agent.SessionConfig{}
	if err := cmdutil.ConfigureSandbox(&cfg, "restricted", "on"); err != nil {
		t.Fatalf("cmdutil.ConfigureSandbox(restricted): %v", err)
	}
	env := execenv.NewLocalExecutionEnvironment(worktree)
	t.Cleanup(func() { _ = env.DisposeSessionScratch() })

	if err := cmdutil.ProvisionSandboxWithHost(env, &cfg, worktree, facts); err != nil {
		t.Fatalf("cmdutil.ProvisionSandboxWithHost(restricted): %v", err)
	}
	if cfg.SessionID == "" {
		t.Fatal("provisioning a fresh session left SessionConfig.SessionID empty, so NewSession picks an ID the scratch is not named after")
	}
	want := filepath.Join("scratch", cfg.SessionID, cfg.SessionID)
	if got := env.SessionScratchDir(); !strings.HasSuffix(got, want) {
		t.Errorf("session scratch = %q, want it at %s in the system temp dir", got, want)
	}
}

// TestLaunchProvisioningFailureLeavesNoScratch pins why the provisioning-failure
// return in run and serve disposes nothing: there is nothing there to dispose. A
// session scratch appears in exactly two ways -- EnableSandbox provisions one for
// an enforced (or write-blocked) policy, and an unsandboxed environment mints one
// the first time it builds a command environment -- and neither has happened when
// provisioning fails: no command runs through the environment before it, and
// EnableSandbox disposes the scratch it minted on every way out. A step added
// before provisioning that DOES spawn a command fails here rather than silently
// leaking a directory and a live lease per failed launch.
func TestLaunchProvisioningFailureLeavesNoScratch(t *testing.T) {
	assertNoScratch := func(t *testing.T, err error, env *execenv.LocalExecutionEnvironment) {
		t.Helper()
		if !errors.As(err, new(*sandbox.RefusalError)) {
			t.Fatalf("launch error = %v, want a provisioning refusal", err)
		}
		// Pin WHICH refusal: the one EnableSandbox raises after it has already
		// minted the scratch. A refusal from the resolver instead would never
		// have created one, and the assertion below would prove nothing.
		if !strings.Contains(err.Error(), "no bwrap backend binary is available") {
			t.Fatalf("launch error = %v, want the refusal that follows the scratch mint", err)
		}
		if env == nil {
			t.Fatal("provisioning never ran, so the launch failed somewhere else")
		}
		if scratch := env.SessionScratchDir(); scratch != "" {
			t.Errorf("environment holds scratch %q after a failed provisioning, which nothing on this path disposes", scratch)
		}
	}

	t.Run("run", func(t *testing.T) {
		installRunScriptedProvider(t, &scriptedProvider{name: "openai"})
		facts := backendlessSandboxHost(t)
		var provisioned *execenv.LocalExecutionEnvironment
		old := runProvisionSandbox
		runProvisionSandbox = func(env *execenv.LocalExecutionEnvironment, cfg *agent.SessionConfig, cwd string) error {
			provisioned = env
			return cmdutil.ProvisionSandboxWithHost(env, cfg, cwd, facts)
		}
		t.Cleanup(func() { runProvisionSandbox = old })

		err := run(context.Background(), runConfig{
			prompt: "prompt", model: "openai/gpt-test", workDir: t.TempDir(), stateDir: t.TempDir(),
			noDefaultMarketplaces: true, sandboxMode: "restricted",
			stdout: io.Discard, stderr: io.Discard,
		})
		assertNoScratch(t, err, provisioned)
	})

	t.Run("serve", func(t *testing.T) {
		deps, _, args := newClearServeDeps(t)
		facts := backendlessSandboxHost(t)
		var provisioned *execenv.LocalExecutionEnvironment
		deps.provisionSandbox = func(env *execenv.LocalExecutionEnvironment, cfg *agent.SessionConfig, cwd string) error {
			provisioned = env
			return cmdutil.ProvisionSandboxWithHost(env, cfg, cwd, facts)
		}

		err := runServeWithDeps(append(args, "--sandbox", "restricted"), deps)
		assertNoScratch(t, err, provisioned)
	})
}

// Flag values are trimmed and case-folded before they are parsed, so padding
// or capitals around a mode neither fail nor change the decision.
func TestConfigureSandboxToleratesPaddingAndCase(t *testing.T) {
	cfg := agent.SessionConfig{}
	if err := cmdutil.ConfigureSandbox(&cfg, " Restricted ", " OFF "); err != nil {
		t.Fatal(err)
	}
	if cfg.Sandbox != "restricted" || cfg.SandboxNet == nil || *cfg.SandboxNet {
		t.Fatalf("carrier = Sandbox %q, SandboxNet %v; want restricted with the network off", cfg.Sandbox, cfg.SandboxNet)
	}

	off := agent.SessionConfig{}
	if err := cmdutil.ConfigureSandbox(&off, "  ", ""); err != nil {
		t.Fatalf("a blank mode is off: %v", err)
	}
	if off.Sandbox != "" || off.SandboxNet != nil {
		t.Fatalf("a blank mode set the carrier: Sandbox %q, SandboxNet %v", off.Sandbox, off.SandboxNet)
	}
}

// Off never asks the host what it can enforce, and an enforced mode builds both
// the in-process policy and the kernel wrapper from the facts it was given.
func TestProvisionSandboxProbesTheHostOnlyToEnforce(t *testing.T) {
	probes := 0
	home := t.TempDir()
	old := probeSandboxHost
	probeSandboxHost = func(*execenv.LocalExecutionEnvironment) sandbox.HostFacts {
		probes++
		return sandbox.HostFacts{OS: "linux", Home: home, BwrapPath: "/bin/true", BwrapCapable: true}
	}
	t.Cleanup(func() { probeSandboxHost = old })

	offEnv := execenv.NewLocalExecutionEnvironment(t.TempDir())
	t.Cleanup(offEnv.Cleanup)
	if err := provisionSandbox(offEnv, &agent.SessionConfig{}, offEnv.WorkingDirectory()); err != nil {
		t.Fatalf("off provisioning: %v", err)
	}
	if probes != 0 {
		t.Fatalf("off mode probed the host %d times", probes)
	}
	if offEnv.Sandbox != nil || offEnv.Wrapper != nil {
		t.Fatalf("off mode sandboxed the environment: Sandbox %v, Wrapper %v", offEnv.Sandbox, offEnv.Wrapper)
	}

	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	t.Cleanup(env.Cleanup)
	net := true
	cfg := agent.SessionConfig{Sandbox: "read-only", SandboxNet: &net}
	if err := provisionSandbox(env, &cfg, env.WorkingDirectory()); err != nil {
		t.Fatalf("read-only provisioning: %v", err)
	}
	if probes != 1 {
		t.Fatalf("read-only mode probed the host %d times, want 1", probes)
	}
	if env.Sandbox == nil || !env.Sandbox.Enforced() || env.Wrapper == nil {
		t.Fatalf("read-only mode did not enforce: Sandbox %v, Wrapper %v", env.Sandbox, env.Wrapper)
	}
}

// A mode the host cannot enforce refuses to start the session, and a persisted
// mode that names nothing is an error rather than a silent downgrade to off.
func TestProvisionSandboxWithHostRefusesWhatItCannotEnforce(t *testing.T) {
	cwd := t.TempDir()
	net := false

	env := execenv.NewLocalExecutionEnvironment(cwd)
	t.Cleanup(env.Cleanup)
	err := cmdutil.ProvisionSandboxWithHost(env, &agent.SessionConfig{Sandbox: "restricted", SandboxNet: &net}, cwd, sandbox.HostFacts{OS: "linux"})
	if !errors.As(err, new(*sandbox.RefusalError)) {
		t.Fatalf("restricted on a host without a backend: error = %v, want a refusal", err)
	}
	if env.Sandbox != nil || env.Wrapper != nil {
		t.Fatalf("a refused provisioning left the environment sandboxed: Sandbox %v, Wrapper %v", env.Sandbox, env.Wrapper)
	}
	if scratch := env.SessionScratchDir(); scratch != "" {
		t.Fatalf("a refused provisioning minted scratch %q", scratch)
	}

	bad := execenv.NewLocalExecutionEnvironment(cwd)
	t.Cleanup(bad.Cleanup)
	if err := cmdutil.ProvisionSandboxWithHost(bad, &agent.SessionConfig{Sandbox: "bogus"}, cwd, sandbox.HostFacts{}); err == nil {
		t.Fatal("a persisted mode that names no sandbox was accepted")
	}

	empty := execenv.NewLocalExecutionEnvironment(cwd)
	t.Cleanup(empty.Cleanup)
	if err := cmdutil.ProvisionSandboxWithHost(empty, &agent.SessionConfig{}, cwd, sandbox.HostFacts{}); err != nil {
		t.Fatalf("an empty persisted mode is off: %v", err)
	}
	if empty.Sandbox != nil {
		t.Fatalf("an empty persisted mode sandboxed the environment: %v", empty.Sandbox)
	}
}

// The startup line is read from what the environment enforces: nothing for an
// environment that is not sandboxed, and a line that changes with the mode for
// one that is.
func TestSandboxEnforcementLineFollowsTheEnforcedPolicy(t *testing.T) {
	if line := sandboxEnforcementLine(nil); line != "" {
		t.Fatalf("a missing environment has the line %q", line)
	}
	if line := sandboxEnforcementLine(execenv.NewLocalExecutionEnvironment(t.TempDir())); line != "" {
		t.Fatalf("an unsandboxed environment has the line %q", line)
	}

	lineFor := func(mode sandbox.Mode) string {
		home := t.TempDir()
		env := execenv.NewLocalExecutionEnvironment(t.TempDir())
		net := true
		rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: mode, Network: &net},
			sandbox.HostFacts{OS: "linux", Home: home, BwrapPath: "/bin/true", BwrapCapable: true}, env.WorkingDirectory())
		if err != nil {
			t.Fatalf("Resolve(%v): %v", mode, err)
		}
		env.Sandbox = &rp
		return sandboxEnforcementLine(env)
	}
	readOnly, restricted := lineFor(sandbox.ModeReadOnly), lineFor(sandbox.ModeRestricted)
	if readOnly == "" || restricted == "" {
		t.Fatalf("an enforced environment has no line: read-only %q, restricted %q", readOnly, restricted)
	}
	if readOnly == restricted {
		t.Fatalf("read-only and restricted environments announce the same line %q", readOnly)
	}
}

// A cleared session's carrier follows what its environment enforces, and a
// missing or unsandboxed environment clears it.
func TestReconcileClearSandboxClearsTheCarrierWithoutEnforcement(t *testing.T) {
	net := true
	carrier := func() agent.SessionConfig {
		return agent.SessionConfig{Sandbox: "restricted", SandboxNet: &net}
	}

	nilEnv := carrier()
	reconcileClearSandbox(&nilEnv, nil)
	if nilEnv.Sandbox != "" || nilEnv.SandboxNet != nil {
		t.Errorf("a missing environment left the carrier: Sandbox %q, SandboxNet %v", nilEnv.Sandbox, nilEnv.SandboxNet)
	}

	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	off := sandbox.ResolvedPolicy{}
	env.Sandbox = &off
	resolvedOff := carrier()
	reconcileClearSandbox(&resolvedOff, env)
	if resolvedOff.Sandbox != "" || resolvedOff.SandboxNet != nil {
		t.Errorf("an environment resolved to off left the carrier: Sandbox %q, SandboxNet %v", resolvedOff.Sandbox, resolvedOff.SandboxNet)
	}
}

// The production host probe describes this host: the facts the sandbox
// resolves a mode against name the operating system and home it runs on. The
// probe takes the PATH its spawned commands get from the environment, so the
// test supplies one and no login shell is started.
func TestDefaultSandboxHostProbeDescribesThisHost(t *testing.T) {
	facts := probeSandboxHost(&execenv.LocalExecutionEnvironment{LoginPATH: "/usr/bin:/bin"})
	if facts.OS != runtime.GOOS {
		t.Errorf("probed OS = %q, want %q", facts.OS, runtime.GOOS)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if facts.Home != home {
		t.Errorf("probed home = %q, want %q", facts.Home, home)
	}
}

func TestProvisionSandboxAttachesProbedFactsForSession(t *testing.T) {
	home := t.TempDir()
	worktree := t.TempDir()
	stateDir := t.TempDir()
	exePath := filepath.Join(t.TempDir(), "evener")
	if err := os.WriteFile(exePath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	probes := 0
	old := probeSandboxHost
	probeSandboxHost = func(*execenv.LocalExecutionEnvironment) sandbox.HostFacts {
		probes++
		return sandbox.HostFacts{
			OS:           "linux",
			Home:         home,
			BwrapPath:    "/usr/bin/bwrap",
			BwrapCapable: true,
		}
	}
	t.Cleanup(func() { probeSandboxHost = old })

	env := execenv.NewLocalExecutionEnvironment(worktree)
	t.Cleanup(env.Cleanup)
	net := true
	cfg := agent.SessionConfig{
		StateDir:          stateDir,
		Sandbox:           "restricted",
		SandboxNet:        &net,
		CodeMode:          true,
		CodeWorkerCommand: []string{exePath, "_code-worker"},
		MaxSubagentDepth:  1,
	}
	if err := provisionSandbox(env, &cfg, worktree); err != nil {
		t.Fatalf("provisionSandbox: %v", err)
	}
	if probes != 1 {
		t.Fatalf("probeSandboxHost called %d times after provision, want 1", probes)
	}
	// Clear PATH before NewSession so a fallback RealProber call cannot find
	// bwrap; delegate only advertises sandbox when NewSession reuses the
	// pre-probed facts attached by provisionSandbox.
	t.Setenv("PATH", t.TempDir())
	client := llm.NewClient()
	client.Register(serveLoggingAdapter{})
	prof := provider.NewOpenAIProfile("gpt-5.2")
	sess, err := agent.NewSession(client, prof, env, cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	if probes != 1 {
		t.Fatalf("probeSandboxHost called %d times after NewSession, want 1", probes)
	}
	var foundDelegate, hasSandboxProp bool
	for _, def := range sess.ToolDefinitions() {
		if def.Name != "delegate" {
			continue
		}
		foundDelegate = true
		props, _ := def.Parameters["properties"].(map[string]any)
		_, hasSandboxProp = props["sandbox"]
		break
	}
	if !foundDelegate {
		t.Fatal("expected delegate tool definition")
	}
	if !hasSandboxProp {
		t.Fatal("expected delegate tool definition to advertise sandbox from reused pre-probed facts")
	}
}
