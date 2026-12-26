package agent

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/sandbox"
)

// probedFacts is the toolchain probe result the snapshots below render: both
// probes ran, git read its config, go and node are on PATH, rg is not, and `go env`
// reported the resolved cache paths.
func probedFacts() capabilityProbe {
	return capabilityProbe{
		gitProbed:      true,
		gitConfigReads: true,
		toolsProbed:    true,
		onPath:         map[string]bool{"go": true, "node": true, "rg": false},
		goCache:        "/scratch/s1/gocache",
		goModCache:     "/scratch/s1/gomodcache",
	}
}

// resolvePolicyForTest resolves a real policy for mode against a real git
// checkout, so the snapshots pin values the resolver actually produces rather
// than a hand-built literal that could drift from it. Host facts are fixed
// (linux/bwrap/overlay) so the result does not depend on the test host.
func resolvePolicyForTest(t *testing.T, mode sandbox.Mode) (*sandbox.ResolvedPolicy, string, string) {
	t.Helper()
	root := t.TempDir()
	home := t.TempDir()
	initGitRepo(t, root)
	host := sandbox.HostFacts{OS: "linux", Home: home, BwrapPath: "/usr/bin/bwrap", BwrapCapable: true, OverlaySupported: true}
	rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: mode}, host, root)
	if err != nil {
		t.Fatalf("Resolve(%s): %v", mode, err)
	}
	// The resolver canonicalizes the worktree (on macOS t.TempDir returns a
	// /var symlink into /private/var), so normalization must key off the
	// resolved root, not the raw temp path.
	return &rp, rp.Git.WorktreeRoot, home
}

// normalize makes a rendered preamble comparable across hosts by replacing the
// per-run temp paths with stable placeholders.
func normalize(s, root, home string) string {
	s = strings.ReplaceAll(s, root, "<root>")
	return strings.ReplaceAll(s, home, "<home>")
}

// scratchLineForTest is the scratch line for a session whose scratch is path.
func scratchLineForTest(path string) string {
	return "Scratch ($EVENER_SCRATCH_DIR): " + path
}

// TestCapabilityPreambleWorkspaceWrite pins the rendered preamble for a
// workspace-write session on an overlay-capable host.
func TestCapabilityPreambleWorkspaceWrite(t *testing.T) {
	policy, root, home := resolvePolicyForTest(t, sandbox.ModeWorkspaceWrite)
	got := strings.Join(capabilityPreambleLines(capabilityFacts{
		policy:     policy,
		scratchDir: "/scratch/s1",
		loginPATH:  true,
		probe:      probedFacts(),
	}), "\n")

	want := strings.Join([]string{
		"Writable roots: <root>; git metadata: 8 paths",
		"Masked paths: " + maskedCountString(policy),
		"PATH: login shell ($SHELL -lc)",
		scratchLineForTest("/scratch/s1"),
		"Cache: overlay",
		"Go cache: GOCACHE=/scratch/s1/gocache GOMODCACHE=/scratch/s1/gomodcache",
		"go: telemetry writes denied (harmless stderr noise)",
		"git config read: `git config --list` exit 0",
		"On PATH: go=yes node=yes rg=no",
	}, "\n")
	if diff := normalize(got, root, home); diff != want {
		t.Errorf("workspace-write preamble:\ngot:\n%s\nwant:\n%s", diff, want)
	}
}

// TestCapabilityPreambleRestricted pins the rendered preamble for a restricted
// session (session-private cache, no overlay).
func TestCapabilityPreambleRestricted(t *testing.T) {
	policy, root, home := resolvePolicyForTest(t, sandbox.ModeRestricted)
	got := strings.Join(capabilityPreambleLines(capabilityFacts{
		policy:     policy,
		scratchDir: "/scratch/s1",
		loginPATH:  true,
		probe:      probedFacts(),
	}), "\n")

	want := strings.Join([]string{
		"Writable roots: <root>; git metadata: 8 paths",
		"Masked paths: " + maskedCountString(policy),
		"PATH: login shell ($SHELL -lc)",
		scratchLineForTest("/scratch/s1"),
		"Cache: session-private",
		"Go cache: GOCACHE=/scratch/s1/gocache GOMODCACHE=/scratch/s1/gomodcache",
		"go: telemetry writes denied (harmless stderr noise)",
		"git config read: `git config --list` exit 0",
		"git under restricted: the global git config (~/.gitconfig, ~/.config/git/config) is readable but not writable; the grant covers those files only",
		"On PATH: go=yes node=yes rg=no",
	}, "\n")
	if diff := normalize(got, root, home); diff != want {
		t.Errorf("restricted preamble:\ngot:\n%s\nwant:\n%s", diff, want)
	}
}

// TestCapabilityPreambleRestrictedSeatbelt: the Seatbelt backend states the SAME
// git residuals as any other — no more. It used to carry a macOS-only extra, the
// xcrun shim's denied cache write and its multi-second cost; the env floor's
// toolchain PATH removed that residual on 2026-08-07, so stating it would now
// overstate the cost. This snapshot pins its absence, because a banner that
// never overstates is wrong in the pessimistic direction too.
func TestCapabilityPreambleRestrictedSeatbelt(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	initGitRepo(t, root)
	host := sandbox.HostFacts{OS: "darwin", Home: home, SandboxExecPath: "/usr/bin/sandbox-exec"}
	policy, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted}, host, root)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if policy.Backend != sandbox.BackendSeatbelt {
		t.Fatalf("backend = %s, want seatbelt", policy.Backend)
	}
	got := strings.Join(capabilityPreambleLines(capabilityFacts{
		policy: &policy, scratchDir: "/scratch/s1", loginPATH: true, probe: probedFacts(),
	}), "\n")

	want := strings.Join([]string{
		"Writable roots: <root>; git metadata: 8 paths",
		"Masked paths: " + maskedCountString(&policy),
		"PATH: login shell ($SHELL -lc)",
		scratchLineForTest("/scratch/s1"),
		"Cache: session-private",
		"Go cache: GOCACHE=/scratch/s1/gocache GOMODCACHE=/scratch/s1/gomodcache",
		"go: telemetry writes denied (harmless stderr noise)",
		"git config read: `git config --list` exit 0",
		"git under restricted: the global git config (~/.gitconfig, ~/.config/git/config) is readable but not writable; the grant covers those files only",
		"On PATH: go=yes node=yes rg=no",
	}, "\n")
	if diff := normalize(got, policy.Git.WorktreeRoot, home); diff != want {
		t.Errorf("restricted/seatbelt preamble:\ngot:\n%s\nwant:\n%s", diff, want)
	}
}

// TestCapabilityPreambleResidualsAreRestrictedOnly: the recorded git residuals
// belong to restricted mode, so no other mode may state them.
func TestCapabilityPreambleResidualsAreRestrictedOnly(t *testing.T) {
	for _, mode := range []sandbox.Mode{sandbox.ModeWorkspaceWrite, sandbox.ModeReadOnly} {
		policy, _, _ := resolvePolicyForTest(t, mode)
		got := strings.Join(capabilityPreambleLines(capabilityFacts{policy: policy, probe: probedFacts()}), "\n")
		if strings.Contains(got, "under restricted") {
			t.Errorf("%s must not state restricted-mode residuals:\n%s", mode, got)
		}
	}
	got := strings.Join(capabilityPreambleLines(capabilityFacts{probe: probedFacts()}), "\n")
	if strings.Contains(got, "under restricted") {
		t.Errorf("an unsandboxed session must not state restricted-mode residuals:\n%s", got)
	}
}

// TestCapabilityPreambleUnknownEnvMakesNoPathClaim: an execution environment
// this renderer cannot inspect yields NO PATH line. Rendering the "inherited
// process environment" default there would be a positive claim about an
// environment nobody measured — the same guess the preamble forbids everywhere
// else. Only the probe's measured lines survive.
func TestCapabilityPreambleUnknownEnvMakesNoPathClaim(t *testing.T) {
	t.Parallel()
	facts := capabilityFactsFromEnv(nil, probedFacts())
	if !facts.unknownEnv {
		t.Fatalf("an uninspectable env must be marked unknown: %+v", facts)
	}
	lines := capabilityPreambleLines(facts)
	for _, line := range lines {
		if strings.HasPrefix(line, "PATH:") {
			t.Errorf("an uninspectable env must make no PATH claim, got %q", line)
		}
	}
	got := strings.Join(lines, "\n")
	if !strings.Contains(got, "On PATH: go=yes node=yes rg=no") {
		t.Errorf("the probe's own measurements must still render, got:\n%s", got)
	}
}

// TestCapabilityPreambleUnsandboxed: an unsandboxed session gets the same
// section minus every sandbox-derived line (writable roots, masked count, cache
// strategy, and the sandbox-only go telemetry note).
func TestCapabilityPreambleUnsandboxed(t *testing.T) {
	t.Parallel()
	got := strings.Join(capabilityPreambleLines(capabilityFacts{
		scratchDir: "/scratch/s1",
		loginPATH:  false,
		probe:      probedFacts(),
	}), "\n")

	want := strings.Join([]string{
		"PATH: inherited process environment",
		scratchLineForTest("/scratch/s1"),
		"Go cache: GOCACHE=/scratch/s1/gocache GOMODCACHE=/scratch/s1/gomodcache",
		"git config read: `git config --list` exit 0",
		"On PATH: go=yes node=yes rg=no",
	}, "\n")
	if got != want {
		t.Errorf("unsandboxed preamble:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

// TMPDIR is a directory of its own in every session shape, so the scratch line
// never names it, and the sandbox line, where there is one, names both.
func TestPromptKeepsScratchAndTempApart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		policy   func(t *testing.T, root string) *sandbox.ResolvedPolicy
		confined bool
	}{
		{name: "sandboxed", confined: true, policy: func(t *testing.T, root string) *sandbox.ResolvedPolicy {
			host := sandbox.HostFacts{OS: "linux", Home: t.TempDir(), BwrapPath: "/usr/bin/bwrap", BwrapCapable: true, OverlaySupported: true}
			rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeReadOnly}, host, root)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			return &rp
		}},
		{name: "write-blocked", confined: true, policy: func(*testing.T, string) *sandbox.ResolvedPolicy {
			return &sandbox.ResolvedPolicy{Mode: sandbox.ModeOff, WriteBlocked: true}
		}},
		{name: "unsandboxed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			env := execenv.NewLocalExecutionEnvironment(root)
			t.Cleanup(func() { env.Cleanup(); _ = env.DisposeSessionScratch() })
			if tc.policy != nil {
				if err := env.EnableSandbox(tc.policy(t, root)); err != nil {
					t.Fatalf("EnableSandbox: %v", err)
				}
			} else if _, err := env.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
				t.Fatal(err)
			}
			scratch := env.SessionScratchDir()
			if scratch == "" {
				t.Fatal("fixture: the session has no scratch")
			}
			var named int
			for _, line := range capabilityPreambleLines(capabilityFactsFromEnv(env, probedFacts())) {
				if !strings.Contains(line, scratch) {
					continue
				}
				named++
				if !strings.Contains(line, "$EVENER_SCRATCH_DIR") || strings.Contains(line, "TMPDIR") {
					t.Errorf("scratch line = %q, want it to name $EVENER_SCRATCH_DIR only", line)
				}
			}
			if named != 1 {
				t.Errorf("preamble lines naming the scratch = %d, want 1", named)
			}
			line := sandboxPromptLine(env)
			if !tc.confined {
				if line != "" {
					t.Errorf("an unconfined session got a sandbox line: %q", line)
				}
				return
			}
			for _, name := range []string{"$EVENER_SCRATCH_DIR", "$TMPDIR"} {
				if !strings.Contains(line, name) {
					t.Errorf("sandbox line does not name %s: %q", name, line)
				}
			}
		})
	}
}

// TestCapabilityPreambleUnprobed: a probe that could not run renders "unprobed"
// for every measured line and never a guess. The sandbox-only telemetry note is
// withheld too — it is only stated when go was actually measured on PATH.
func TestCapabilityPreambleUnprobed(t *testing.T) {
	policy, root, home := resolvePolicyForTest(t, sandbox.ModeRestricted)
	got := strings.Join(capabilityPreambleLines(capabilityFacts{
		policy:     policy,
		scratchDir: "/scratch/s1",
		loginPATH:  true,
	}), "\n")

	want := strings.Join([]string{
		"Writable roots: <root>; git metadata: 8 paths",
		"Masked paths: " + maskedCountString(policy),
		"PATH: login shell ($SHELL -lc)",
		scratchLineForTest("/scratch/s1"),
		"Cache: session-private",
		"Go cache: unprobed",
		"git config read: unprobed",
		"git under restricted: the global git config (~/.gitconfig, ~/.config/git/config) is readable but not writable; the grant covers those files only",
		"On PATH: unprobed",
	}, "\n")
	if diff := normalize(got, root, home); diff != want {
		t.Errorf("unprobed preamble:\ngot:\n%s\nwant:\n%s", diff, want)
	}
}

// TestCapabilityPreambleGoAbsent: with go measured absent, no Go cache line is
// rendered at all (there is no resolved cache to state) and no telemetry note.
func TestCapabilityPreambleGoAbsent(t *testing.T) {
	t.Parallel()
	probe := probedFacts()
	probe.onPath["go"] = false
	probe.goCache, probe.goModCache = "", ""
	got := strings.Join(capabilityPreambleLines(capabilityFacts{
		scratchDir: "/scratch/s1",
		probe:      probe,
	}), "\n")

	want := strings.Join([]string{
		"PATH: inherited process environment",
		scratchLineForTest("/scratch/s1"),
		"git config read: `git config --list` exit 0",
		"On PATH: go=no node=yes rg=no",
	}, "\n")
	if got != want {
		t.Errorf("go-absent preamble:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

// TestCapabilityPreambleNoScratch: with no scratch dir provisioned, the scratch
// line is omitted rather than rendered with an empty or guessed path.
func TestCapabilityPreambleNoScratch(t *testing.T) {
	t.Parallel()
	got := strings.Join(capabilityPreambleLines(capabilityFacts{probe: probedFacts()}), "\n")
	if strings.Contains(got, "Scratch") {
		t.Errorf("no scratch dir must render no scratch line, got:\n%s", got)
	}
}

// TestParseCapabilityProbe: each probe's output parses into measured facts, and
// a reply missing any expected key is treated as unprobed rather than partially
// believed.
func TestParseCapabilityProbe(t *testing.T) {
	t.Parallel()
	if p := parseGitProbe("git=ok\n"); !p.gitProbed || !p.gitConfigReads {
		t.Errorf("parsed git probe = %+v, want a successful config read", p)
	}
	if p := parseGitProbe("git=no\n"); !p.gitProbed || p.gitConfigReads {
		t.Errorf("parsed git probe = %+v, want a measured failure (probed, not ok)", p)
	}
	if p := parseGitProbe(""); p.gitProbed {
		t.Errorf("empty git probe output must be unprobed, got %+v", p)
	}

	p := parseToolProbe("go=yes\nnode=no\nrg=yes\ngocache=/c/go\ngomodcache=/c/mod\n")
	if !p.toolsProbed || !p.onPath["go"] || p.onPath["node"] || !p.onPath["rg"] {
		t.Errorf("parsed tool probe = %+v, want go yes, node no, rg yes", p)
	}
	if p.goCache != "/c/go" || p.goModCache != "/c/mod" {
		t.Errorf("parsed cache = %q/%q, want /c/go and /c/mod", p.goCache, p.goModCache)
	}

	if p := parseToolProbe("go=yes\n"); p.toolsProbed {
		t.Errorf("a reply missing probed keys must be unprobed, got %+v", p)
	}
	if p := parseToolProbe(""); p.toolsProbed {
		t.Errorf("empty tool probe output must be unprobed, got %+v", p)
	}
}

// TestCapabilityPreambleGitProbeFailsAloneKeepsToolFacts: the two probes are
// bounded independently, so a git probe that times out (restricted mode's git
// costs ~4s per call — docs/internals/sandbox-internals.md) must leave the PATH and cache
// measurements standing rather than collapsing the whole preamble to
// "unprobed". Only the git line degrades.
func TestCapabilityPreambleGitProbeFailsAloneKeepsToolFacts(t *testing.T) {
	t.Parallel()
	probe := probedFacts()
	probe.gitProbed, probe.gitConfigReads = false, false
	got := strings.Join(capabilityPreambleLines(capabilityFacts{scratchDir: "/scratch/s1", probe: probe}), "\n")

	want := strings.Join([]string{
		"PATH: inherited process environment",
		scratchLineForTest("/scratch/s1"),
		"Go cache: GOCACHE=/scratch/s1/gocache GOMODCACHE=/scratch/s1/gomodcache",
		"git config read: unprobed",
		"On PATH: go=yes node=yes rg=no",
	}, "\n")
	if got != want {
		t.Errorf("git-only failure preamble:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

// TestProbeCapabilitiesGitTimeoutIsIndependent proves that independence against
// a REAL execution environment and a REAL subprocess: with the git budget cut to
// an interval no process can finish in, the git half comes back unprobed while
// the tool half still reports live, measured facts.
func TestProbeCapabilitiesGitTimeoutIsIndependent(t *testing.T) {
	prev := gitProbeTimeout
	gitProbeTimeout = time.Nanosecond
	t.Cleanup(func() { gitProbeTimeout = prev })

	dir := t.TempDir()
	env := execenv.NewLocalExecutionEnvironment(dir)
	t.Cleanup(env.Cleanup)

	p := probeCapabilities(env, dir)
	if p.gitProbed {
		t.Errorf("git probe must not report a result it could not measure: %+v", p)
	}
	if !p.toolsProbed || !p.onPath["go"] || p.goCache == "" {
		t.Errorf("a timed-out git probe must not consume the tool measurements: %+v", p)
	}
}

func TestCapabilityPreambleRendersInWorkspaceSection(t *testing.T) {
	data := promptData{
		WorkingDir:   "/w",
		Sandbox:      "restricted (network off) — fixed for this session",
		Capabilities: capabilityPreambleLines(capabilityFacts{scratchDir: "/scratch/s1", probe: probedFacts()}),
	}
	out, err := executeSystemPromptTemplate(data)
	if err != nil {
		t.Fatalf("render error: %v", err)
	}
	_, rest, found := strings.Cut(out, "<workspace>\n")
	workspace, _, closed := strings.Cut(rest, "</workspace>")
	if !found || !closed {
		t.Fatal("missing workspace block")
	}
	if !strings.Contains(workspace, data.Sandbox) {
		t.Errorf("workspace missing sandbox disclosure %q", data.Sandbox)
	}
	for _, line := range data.Capabilities {
		if !strings.Contains(workspace, "\n"+line+"\n") {
			t.Errorf("workspace missing capability line %q", line)
		}
	}
}

// TestProbeCapabilitiesLive runs the real probe through a real execution
// environment — no fake, no injected output — so a broken probe script fails
// here rather than silently rendering "unprobed" forever. go is necessarily on
// PATH inside `go test`, which makes its measurement and its resolved GOCACHE
// assertable facts rather than host assumptions.
func TestProbeCapabilitiesLive(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := execenv.NewLocalExecutionEnvironment(dir)
	t.Cleanup(env.Cleanup)

	p := probeCapabilities(env, dir)
	if !p.toolsProbed || !p.gitProbed {
		t.Fatalf("live probe did not produce a usable result: %+v", p)
	}
	if !p.onPath["go"] {
		t.Errorf("go must be measured on PATH inside a go test run: %+v", p)
	}
	if p.goCache == "" || p.goModCache == "" {
		t.Errorf("go env must resolve GOCACHE/GOMODCACHE: %+v", p)
	}
}

// TestProbeCapabilitiesGoEnvPinsToolchainLocal runs the real probe script
// through a real execution environment with a stub `go` first on PATH that
// records the GOTOOLCHAIN value each invocation carried. The pin must reach
// every `go env` invocation the probe script makes, and the probe must still
// consume the stub's answers.
func TestProbeCapabilitiesGoEnvPinsToolchainLocal(t *testing.T) {
	stubDir := t.TempDir()
	record := filepath.Join(t.TempDir(), "go-invocations.txt")
	stub := filepath.Join(stubDir, "go")
	script := "#!/bin/sh\n" +
		"echo \"GOTOOLCHAIN=${GOTOOLCHAIN-}\" >> \"$PROBE_STUB_RECORD\"\n" +
		"if [ \"$1\" = \"env\" ]; then\n" +
		"  case \"$2\" in\n" +
		"    GOCACHE) echo /stub/gocache ;;\n" +
		"    GOMODCACHE) echo /stub/gomodcache ;;\n" +
		"  esac\n" +
		"fi\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	// Force a known non-local starting state so the test is red on hosts whose
	// ambient environment happens to set GOTOOLCHAIN=local.
	t.Setenv("GOTOOLCHAIN", "auto")
	t.Setenv("PATH", stubDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("PROBE_STUB_RECORD", record)

	dir := t.TempDir()
	env := execenv.NewLocalExecutionEnvironment(dir)
	t.Cleanup(env.Cleanup)

	// Drive the tool probe directly: this test's contract is the tool probe's
	// go env calls, and the un-asserted git probe adds host-dependent stall
	// exposure without adding coverage here.
	out, ok := runProbeScript(env, dir, toolProbeScript(), toolProbeTimeout)
	if !ok {
		t.Fatal("tool probe did not produce a usable reply")
	}
	p := parseToolProbe(out)
	if !p.toolsProbed || p.goCache != "/stub/gocache" || p.goModCache != "/stub/gomodcache" {
		t.Fatalf("probe did not consume the stub go's answers: %+v", p)
	}
	data, err := os.ReadFile(record)
	if err != nil {
		t.Fatalf("stub go was never invoked: %v", err)
	}
	entries := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(entries) < 2 {
		t.Fatalf("expected both go env invocations recorded, got %q", string(data))
	}
	for _, e := range entries {
		if e != "GOTOOLCHAIN=local" {
			t.Errorf("probe invoked go without GOTOOLCHAIN=local: %q (all entries: %q)", e, string(data))
		}
	}
}

// TestProbeCapabilitiesUnrunnable: a probe that cannot run yields the zero
// value, which renders "unprobed" — never a guess.
func TestProbeCapabilitiesUnrunnable(t *testing.T) {
	t.Parallel()
	if p := probeCapabilities(nil, ""); p.toolsProbed || p.gitProbed {
		t.Errorf("a nil environment must leave the probe unprobed, got %+v", p)
	}
}

// maskedCountString renders the masked-path count the preamble states, so the
// snapshots assert the count comes from the resolved policy rather than pinning
// a number that changes whenever the denylist does.
func maskedCountString(p *sandbox.ResolvedPolicy) string {
	return strconv.Itoa(len(p.MaskedPaths))
}
