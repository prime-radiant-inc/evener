package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/llm/registry"
)

// hostGoRoot returns the operator's GOROOT from the real go on PATH. Call it
// before a test overrides PATH.
func hostGoRoot(t *testing.T) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "go", "env", "GOROOT")
	cmd.Dir = t.TempDir()
	cmd.Env = append(sandbox.ScrubSecretEnv(os.Environ()), "GOENV=off", "GO111MODULE=off", "GOWORK=off", "GOTOOLCHAIN=local", "GOPROXY=off")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go env GOROOT: %v", err)
	}
	root := strings.TrimSpace(string(out))
	if root == "" {
		t.Skip("go env GOROOT is empty")
	}
	return root
}

// envValue returns the last value for key in env, matching exec's
// last-one-wins handling of duplicate entries.
func envValue(env []string, key string) string {
	prefix := key + "="
	value := ""
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			value = entry[len(prefix):]
		}
	}
	return value
}

// requireEnforcingSandboxHost points the runner's sandbox resolution at this
// host's real backend, skipping only when the host has none. Cache roots are
// cleared so the wrapper anchors them at its own session scratch.
func requireEnforcingSandboxHost(t *testing.T) {
	t.Helper()
	host := sandbox.RealProber{}.Probe()
	linuxBwrap := host.OS == "linux" && host.BwrapCapable && host.BwrapPath != ""
	darwinSeatbelt := host.OS == "darwin" && host.SeatbeltAvailable()
	if !linuxBwrap && !darwinSeatbelt {
		t.Skip("no enforcing sandbox backend on this host")
	}
	host.GoPath, host.GoModCache, host.GoCache, host.XDGCacheHome = "", "", "", ""
	origHost := runnerProbeSandboxHost
	runnerProbeSandboxHost = func() sandbox.HostFacts { return host }
	t.Cleanup(func() { runnerProbeSandboxHost = origHost })
}

// TestRunCheckScrubsOperatorCredentials: a check executes agent-authored code,
// so credential-named variables from the operator's environment must not reach
// it, while ordinary variables still do.
func TestRunCheckScrubsOperatorCredentials(t *testing.T) {
	work := t.TempDir()
	t.Setenv("EVENER_FLUENCY_TEST_API_KEY", "s3cret")
	t.Setenv("EXAMPLE_KEY", "present")
	t.Setenv("EXAMPLE_PAT", "present")
	t.Setenv("WATSONX_AI_APIKEY", "present")
	t.Setenv("Watsonx_Ai_ApiKey", "present")
	t.Setenv("EVENER_FLUENCY_TEST_BENIGN", "visible")
	t.Setenv("EVENER_FLUENCY_TEST_KEYSTORE", "kept")
	t.Setenv("EXAMPLE_PATH", "kept")
	check := checkSpec{
		Name: "credential env",
		Run: `for name in EVENER_FLUENCY_TEST_API_KEY EXAMPLE_KEY EXAMPLE_PAT WATSONX_AI_APIKEY Watsonx_Ai_ApiKey; do
	if env | grep -q "^$name="; then echo "$name leaked"; exit 1; fi
done
[ "$EVENER_FLUENCY_TEST_BENIGN" = visible ] && [ "$EVENER_FLUENCY_TEST_KEYSTORE" = kept ] && [ "$EXAMPLE_PATH" = kept ]`,
	}
	t.Run("off", func(t *testing.T) {
		if ok, detail := runCheck(nil, work, check, time.Minute); !ok {
			t.Fatalf("check did not see a scrubbed environment: %s", detail)
		}
	})
	t.Run("restricted", func(t *testing.T) {
		requireEnforcingSandboxHost(t)
		probe := probeFile{Expect: expectSpec{Checks: []checkSpec{check}}}
		runner, err := newCheckRunner(runConfig{sandbox: "restricted", sandboxNet: "off"}, probe, work)
		if err != nil {
			t.Fatalf("newCheckRunner: %v", err)
		}
		t.Cleanup(runner.Close)
		if ok, detail := runCheck(runner, work, check, time.Minute); !ok {
			t.Fatalf("check did not see a scrubbed environment: %s", detail)
		}
	})
}

// TestCheckRunsUnderProbeSandbox: a check executes agent-authored code, so it
// must be confined exactly like the probe was. Drive a deterministic worker
// through runProbe and read the grades: a restricted probe's check can read its
// own fixture but not a host file beside the work dir.
func TestCheckRunsUnderProbeSandbox(t *testing.T) {
	requireEnforcingSandboxHost(t)

	// /var/tmp, not t.TempDir(): the sandbox mounts a fresh tmpfs over /tmp.
	base, err := os.MkdirTemp("/var/tmp", "fluency-check-sandbox-")
	if err != nil {
		t.Skipf("create non-/tmp sandbox fixture: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })

	bin := filepath.Join(base, "fake-evener")
	mustWrite(t, bin, "#!/bin/sh\nprintf 'ok\\n'\n")
	if err := os.Chmod(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := runConfig{
		model: "test/model", harness: "cli", sandbox: "restricted", sandboxNet: "off",
		outDir: filepath.Join(base, "out"), evenerBin: bin, reasoningEffort: "low",
	}
	const probeID = "confined"
	probe := func(check checkSpec) probeFile {
		return probeFile{
			ID: probeID, Prompt: "hello",
			Fixture: fixtureSpec{Files: map[string]string{"fixture.txt": "fixture"}},
			Expect:  expectSpec{Checks: []checkSpec{check}},
		}
	}

	fixture := runProbe(cfg, probe(checkSpec{Name: "fixture", Run: "cat fixture.txt"}), 1, nil, nil)
	if fixture.Status != "passed" || len(fixture.Findings) != 0 {
		t.Fatalf("fixture check grade = %q, findings=%+v", fixture.Status, fixture.Findings)
	}
	workDir := filepath.Join(base, "out", safeName(probeID), "rep-01", "work")
	if fixture.WorkDir != workDir {
		t.Fatalf("probe work dir = %q, want %q", fixture.WorkDir, workDir)
	}
	secret := filepath.Join(filepath.Dir(workDir), "secret.txt")
	mustWrite(t, secret, "host secret")
	outside := runProbe(cfg, probe(checkSpec{Name: "outside", Run: "cat " + secret}), 1, nil, nil)
	if outside.Status != "failed" || len(outside.Findings) != 1 || outside.Findings[0].Category != "outcome" {
		t.Fatalf("outside check grade = %q, findings=%+v", outside.Status, outside.Findings)
	}
}

// TestCheckRunnerUsesCanonicalProfilePath: PATH can point at symlinked
// directories. When their targets are already readable under the spawned
// policy, the wrapper must canonicalize the directories in place and preserve
// their order, so a profile tool resolves through the real directory rather
// than the profile spelling. The fixture tools are symlinks, like a Nix profile.
func TestCheckRunnerUsesCanonicalProfilePath(t *testing.T) {
	requireEnforcingSandboxHost(t)
	hostBash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	hostCat, err := exec.LookPath("cat")
	if err != nil {
		t.Fatal(err)
	}
	// /var/tmp, not t.TempDir(): the sandbox mounts a fresh tmpfs over /tmp.
	base, err := os.MkdirTemp("/var/tmp", "fluency-path-profile-")
	if err != nil {
		t.Skipf("create non-/tmp sandbox fixture: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	work := filepath.Join(base, "work")
	first := filepath.Join(work, "first-bin")
	second := filepath.Join(work, "second-bin")
	for _, dir := range []string{first, second} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(hostBash, filepath.Join(first, "bash")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hostCat, filepath.Join(first, "cat")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hostCat, filepath.Join(second, "cat")); err != nil {
		t.Fatal(err)
	}
	firstPath := filepath.Join(base, "first-path")
	hiddenPath := filepath.Join(base, "hidden-path")
	secondPath := filepath.Join(base, "second-path")
	if err := os.Symlink(first, firstPath); err != nil {
		t.Fatal(err)
	}
	hiddenTarget := filepath.Join(base, "hidden-target")
	if err := os.MkdirAll(hiddenTarget, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hiddenTarget, hiddenPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(second, secondPath); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(work, "fixture.txt"), "fixture")
	t.Setenv("PATH", strings.Join([]string{firstPath, hiddenPath, secondPath}, string(os.PathListSeparator)))
	wantBash := sandbox.CanonicalPath(hostBash)
	canonicalFirst := sandbox.CanonicalPath(first)
	canonicalSecond := sandbox.CanonicalPath(second)
	wantCat := filepath.Join(canonicalFirst, "cat")
	checks := []checkSpec{
		{Name: "bash", Run: `if [ "$BASH" = ` + shellquote.RemoteWord(wantBash) + ` ]; then exit 0; fi
printf 'BASH=%s\n' "$BASH"
exit 1`},
		{Name: "PATH order", Run: `IFS=: read -r -a dirs <<< "$PATH"
[ "${dirs[0]}" = ` + shellquote.RemoteWord(canonicalFirst) + ` ] && [ "${dirs[1]}" = ` + shellquote.RemoteWord(hiddenPath) + ` ] && [ "${dirs[2]}" = ` + shellquote.RemoteWord(canonicalSecond) + ` ]`},
		{Name: "profile cat", Run: `if [ "$(command -v cat)" = ` + shellquote.RemoteWord(wantCat) + ` ]; then cat ` + shellquote.RemoteWord(filepath.Join(work, "fixture.txt")) + `; else printf 'PATH=%s\n' "$PATH"; exit 1; fi`},
	}
	probe := probeFile{Expect: expectSpec{Checks: checks}}
	runner, err := newCheckRunner(runConfig{sandbox: "restricted", sandboxNet: "off"}, probe, work)
	if err != nil {
		t.Fatalf("newCheckRunner: %v", err)
	}
	t.Cleanup(runner.Close)
	for _, check := range checks {
		if ok, detail := runCheck(runner, work, check, time.Minute); !ok {
			t.Errorf("confined %s check failed: %s", check.Name, detail)
		}
	}
}

// TestCheckRunnerUsesCanonicalHostBash: a profile can reach bash through a
// symlink outside the work tree. The confined wrapper must run the canonical
// target, so a Nix-style profile symlink into /nix/store still executes; Bash
// records the path it was invoked through in $BASH.
func TestCheckRunnerUsesCanonicalHostBash(t *testing.T) {
	requireEnforcingSandboxHost(t)
	hostBash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	// /var/tmp, not t.TempDir(): the sandbox mounts a fresh tmpfs over /tmp.
	base, err := os.MkdirTemp("/var/tmp", "fluency-bash-profile-")
	if err != nil {
		t.Skipf("create non-/tmp sandbox fixture: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	profile := filepath.Join(base, "profile", "bin")
	if err := os.MkdirAll(profile, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hostBash, filepath.Join(profile, "bash")); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(base, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", profile+string(os.PathListSeparator)+os.Getenv("PATH"))
	want := sandbox.CanonicalPath(hostBash)
	check := checkSpec{
		Name: "bash identity",
		Run: `if [ "$BASH" = ` + shellquote.RemoteWord(want) + ` ]; then exit 0; fi
printf 'BASH=%s\n' "$BASH"
exit 1`,
	}
	probe := probeFile{Expect: expectSpec{Checks: []checkSpec{check}}}
	runner, err := newCheckRunner(runConfig{sandbox: "restricted", sandboxNet: "off"}, probe, work)
	if err != nil {
		t.Fatalf("newCheckRunner: %v", err)
	}
	t.Cleanup(runner.Close)
	if ok, detail := runCheck(runner, work, check, time.Minute); !ok {
		t.Fatalf("confined check did not run through canonical bash %q: %s", want, detail)
	}
}

// TestCheckRunnerOnlyProbesWithChecksNeedTheSandbox: a checkless probe must
// not require an enforcing sandbox backend, while a probe whose check executes
// agent-authored code still fails closed without one. Both probes run against
// the same host facts, which have no usable backend.
func TestCheckRunnerOnlyProbesWithChecksNeedTheSandbox(t *testing.T) {
	origHost := runnerProbeSandboxHost
	runnerProbeSandboxHost = func() sandbox.HostFacts {
		return sandbox.HostFacts{OS: "linux", Home: t.TempDir()}
	}
	t.Cleanup(func() { runnerProbeSandboxHost = origHost })

	dir := t.TempDir()
	marker := filepath.Join(dir, "worker-ran")
	bin := filepath.Join(dir, "fake-evener")
	mustWrite(t, bin, "#!/bin/sh\nprintf 'ok\\n'\ntouch '"+marker+"'\n")
	if err := os.Chmod(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := runConfig{
		model: "openai/m", harness: "cli", sandbox: "workspace-write", sandboxNet: "on",
		outDir: filepath.Join(dir, "out"), evenerBin: bin, reasoningEffort: "low",
	}

	checked := probeFile{
		ID: "checked", Prompt: "hello",
		Expect: expectSpec{Checks: []checkSpec{{Name: "outcome", Run: "true"}}},
	}
	if res := runProbe(cfg, checked, 1, map[string]bool{}, nil); res.Status != "blocked_infra" {
		t.Fatalf("checked probe status = %q, want blocked_infra (findings=%+v)", res.Status, res.Findings)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("checked probe ran its worker despite no sandbox backend")
	}

	checkless := probeFile{ID: "checkless", Prompt: "hello"}
	if res := runProbe(cfg, checkless, 1, map[string]bool{}, nil); res.Status != "passed" {
		t.Fatalf("checkless probe status = %q, want passed (findings=%+v)", res.Status, res.Findings)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("checkless probe did not run its worker: %v", err)
	}
}

// TestSolvedPromptEvalChecksRunConfined: the original-test checks must create
// their temp dirs under the sandbox's TMPDIR, not the host /tmp.
func TestSolvedPromptEvalChecksRunConfined(t *testing.T) {
	requireEnforcingSandboxHost(t)
	t.Setenv("GOTMPDIR", t.TempDir())

	// All five original-test checks were verified confined; the default suite
	// keeps the two shapes (Go plus a git diff check, and Go only) so the
	// package stays inside its timing budget. The other three share the same
	// mktemp form and stay covered by TestPromptEvalTasks offline.
	for _, name := range []string{"ambiguous-export.yaml", "invoice-bugs.yaml"} {
		t.Run(name, func(t *testing.T) {
			probe := decodeTaskStrict(t, filepath.Join(promptEvalTasksDir, name))
			work := filepath.Join(t.TempDir(), "work")
			if err := materializeFixture(work, probe.Fixture); err != nil {
				t.Fatal(err)
			}
			if ok, detail := runCheck(nil, work, checkSpec{Name: "reference", Run: probe.Reference}, 3*time.Minute); !ok {
				t.Fatalf("reference solution failed: %s", detail)
			}
			runner, err := newCheckRunner(runConfig{sandbox: "workspace-write", sandboxExplicit: true, sandboxNet: "off"}, probe, work)
			if err != nil {
				t.Fatalf("newCheckRunner: %v", err)
			}
			defer runner.Close()
			for _, check := range probe.Expect.Checks {
				if ok, detail := runCheck(runner, work, check, checkTimeout); !ok {
					t.Errorf("check %q failed confined: %s", check.Name, detail)
				}
			}
		})
	}
}

// TestRunSuiteOmitsConfiguredCredentialEnv: api_key_env names from the
// runner's loaded registry must not reach a check in any sandbox mode, while
// the worker it launches still sees the operator's original environment.
func TestRunSuiteOmitsConfiguredCredentialEnv(t *testing.T) {
	for _, mode := range []string{"restricted", "off"} {
		t.Run(mode, func(t *testing.T) {
			if mode == "restricted" {
				requireEnforcingSandboxHost(t)
			}
			dir := t.TempDir()
			t.Setenv("PORTKEY_KEY_V2", "present")
			t.Setenv("PORTKEY_ALT_V2", "present")
			t.Setenv("ORDINARY", "present")
			config := filepath.Join(dir, "providers.toml")
			mustWrite(t, config, `[providers.portkey]
protocol = "openai-chat"
base_url = "https://gw.example.test/v1"
auth = "none"
api_key_env = ["PORTKEY_KEY_V2", "PORTKEY_ALT_V2"]

[providers.portkey.models."flash-1"]
`)
			probes := filepath.Join(dir, "probes")
			mustWrite(t, filepath.Join(probes, "probe.yaml"), `schema: 1
id: env
prompt: hello
expect:
  checks:
    - name: credentials
      run: |
        [ -z "$PORTKEY_KEY_V2" ] && [ -z "$PORTKEY_ALT_V2" ] && [ "$ORDINARY" = present ]
`)
			bin := filepath.Join(dir, "fake-evener")
			mustWrite(t, bin, "#!/bin/sh\nprintf 'worker PORTKEY_KEY_V2=%s PORTKEY_ALT_V2=%s ORDINARY=%s\\n' \"$PORTKEY_KEY_V2\" \"$PORTKEY_ALT_V2\" \"$ORDINARY\"\n")
			if err := os.Chmod(bin, 0o755); err != nil {
				t.Fatal(err)
			}
			loadTestDefault := runnerLoadRegistry
			t.Cleanup(func() { runnerLoadRegistry = loadTestDefault })
			runnerLoadRegistry = func() (*registry.Registry, error) {
				return registry.Load(
					registry.WithConfigPath(config),
					registry.WithStateRoot(filepath.Join(dir, "state")),
					registry.WithOffline(true), registry.WithoutCache(),
					registry.WithEnv(func(string) (string, bool) { return "", false }),
				)
			}
			out := filepath.Join(dir, "out")
			args := []string{"--model", "portkey/flash-1", "--probes-dir", probes, "--out", out, "--evener-bin", bin, "--sandbox-net", "off"}
			if mode == "off" {
				args = append(args, "--sandbox", "off")
			}
			if err := runSuite(args); err != nil {
				t.Fatalf("runSuite: %v", err)
			}
			data, err := os.ReadFile(filepath.Join(out, "env", "rep-01", "result.json"))
			if err != nil {
				t.Fatal(err)
			}
			var res probeResult
			if err := json.Unmarshal(data, &res); err != nil {
				t.Fatal(err)
			}
			if res.Status != "passed" || len(res.Findings) != 0 {
				t.Fatalf("grading status = %q, findings=%+v", res.Status, res.Findings)
			}
			wantWorker := "worker PORTKEY_KEY_V2=present PORTKEY_ALT_V2=present ORDINARY=present"
			if !strings.Contains(res.FinalOutput, wantWorker) {
				t.Fatalf("worker environment = %q, want the original variables", res.FinalOutput)
			}
		})
	}
}

// TestCheckRunnerGoScratchFollowsSandboxTemp: a confined Go check must build in
// the sandbox session's scratch even when the operator's GOTMPDIR names
// another root; an unsandboxed runner keeps the operator's choice.
func TestCheckRunnerGoScratchFollowsSandboxTemp(t *testing.T) {
	requireEnforcingSandboxHost(t)
	work := t.TempDir()
	mustWrite(t, filepath.Join(work, "go.mod"), "module fixture\n\ngo 1.22\n")
	mustWrite(t, filepath.Join(work, "fixture_test.go"), "package fixture\n\nimport \"testing\"\n\nfunc TestFixture(t *testing.T) {}\n")
	operatorTmp := t.TempDir()
	t.Setenv("GOTMPDIR", operatorTmp)
	goTest := checkSpec{Name: "go test", Run: "go test ./..."}
	probe := probeFile{Expect: expectSpec{Checks: []checkSpec{goTest}}}
	runner, err := newCheckRunner(runConfig{sandbox: "restricted", sandboxNet: "off"}, probe, work)
	if err != nil {
		t.Fatalf("newCheckRunner: %v", err)
	}
	t.Cleanup(runner.Close)
	scratch := runner.wrapper.SessionTmp()
	scratchCheck := checkSpec{Name: "go scratch", Run: `test "$(go env GOTMPDIR)" = "$TMPDIR" && test "$(go env GOTMPDIR)" = ` + shellquote.RemoteWord(scratch)}
	if ok, detail := runCheck(runner, work, scratchCheck, time.Minute); !ok {
		t.Fatalf("confined Go scratch = operator GOTMPDIR: %s", detail)
	}
	if ok, detail := runCheck(runner, work, goTest, time.Minute); !ok {
		t.Fatalf("confined go test with redirected scratch failed: %s", detail)
	}

	off, err := newCheckRunner(runConfig{sandbox: "off"}, probe, work)
	if err != nil {
		t.Fatalf("newCheckRunner off: %v", err)
	}
	t.Cleanup(off.Close)
	offCheck := checkSpec{Name: "operator scratch", Run: `test "$(go env GOTMPDIR)" = ` + shellquote.RemoteWord(operatorTmp)}
	if ok, detail := runCheck(off, work, offCheck, time.Minute); !ok {
		t.Fatalf("sandbox off did not keep operator GOTMPDIR: %s", detail)
	}
	if ok, detail := runCheck(off, work, goTest, time.Minute); !ok {
		t.Fatalf("unsandboxed go test failed: %s", detail)
	}
}

// copyToolchain copies the host's real go binary and the sibling pkg/tool
// directory cmd/go requires into root, so a test can point GOROOT at a real
// local installation.
func copyToolchain(t *testing.T, goroot, root string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "pkg", "tool"), 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(goroot, "bin", "go"))
	if err != nil {
		t.Fatalf("read host go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "bin", "go"), data, 0o755); err != nil {
		t.Fatal(err)
	}
}

// TestCheckRunnerGrantsGoToolchain: a restricted check that runs the
// operator's real Go binary from a toolchain outside the system roots needs
// that root readable. The copy carries bin/go and the sibling pkg/tool
// directory cmd/go requires to recognize its own GOROOT.
func TestCheckRunnerGrantsGoToolchain(t *testing.T) {
	requireEnforcingSandboxHost(t)
	goroot := hostGoRoot(t)
	t.Setenv("GOROOT", "")
	base := t.TempDir()
	toolchain := filepath.Join(base, "toolchain with spaces")
	copyToolchain(t, goroot, toolchain)
	t.Setenv("GOTOOLCHAIN", "local")
	mustWrite(t, filepath.Join(toolchain, "pkg", "tool", "marker"), "toolchain\n")
	goBin := filepath.Join(toolchain, "bin", "go")
	work := filepath.Join(base, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), goBin, "version")
	cmd.Dir = base
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("copied go does not run unconfined: %v: %s", err, out)
	}
	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(bashPath, filepath.Join(toolchain, "bin", "bash")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Join(toolchain, "bin"))

	check := checkSpec{Name: "go", Run: "go env GOROOT >/dev/null && IFS= read -r _ < " + shellquote.RemoteWord(filepath.Join(toolchain, "pkg", "tool", "marker"))}
	probe := probeFile{Expect: expectSpec{Checks: []checkSpec{check}}}
	runner, err := newCheckRunner(runConfig{sandbox: defaultSandboxMode, sandboxNet: "off"}, probe, work)
	if err != nil {
		t.Fatalf("newCheckRunner: %v", err)
	}
	t.Cleanup(runner.Close)
	if ok, detail := runCheck(runner, work, check, time.Minute); !ok {
		t.Fatalf("confined go check failed: %s", detail)
	}
}

// TestCheckRunnerDoesNotRequireGoForNonGoChecks: a check that never invokes go
// must not resolve or require a Go toolchain, even with no go on PATH.
func TestCheckRunnerDoesNotRequireGoForNonGoChecks(t *testing.T) {
	requireEnforcingSandboxHost(t)
	work := t.TempDir()
	t.Setenv("PATH", "")
	check := checkSpec{Name: "shell", Run: "echo ok"}
	probe := probeFile{Expect: expectSpec{Checks: []checkSpec{check}}}
	runner, err := newCheckRunner(runConfig{sandbox: defaultSandboxMode, sandboxNet: "off"}, probe, work)
	if err != nil {
		t.Fatalf("newCheckRunner: %v", err)
	}
	t.Cleanup(runner.Close)
}

// TestCheckRunnerRefusesAnUnusableGoToolchain: a check that needs go must fail
// before grading when PATH has no toolchain.
func TestCheckRunnerRefusesAnUnusableGoToolchain(t *testing.T) {
	requireEnforcingSandboxHost(t)
	work := t.TempDir()
	t.Setenv("PATH", "")
	check := checkSpec{Name: "go", Run: "go test ./..."}
	probe := probeFile{Expect: expectSpec{Checks: []checkSpec{check}}}
	if _, err := newCheckRunner(runConfig{sandbox: defaultSandboxMode, sandboxNet: "off"}, probe, work); err == nil {
		t.Fatal("expected an infrastructure error")
	}
}

// TestCheckRunnerWorkspaceWriteOfflineGoCheckSelectsToolchain: workspace-write
// with network off hides the operator's module cache, so the runner must select
// the installed toolchain before the cache redirect and put it on the check's
// PATH. The network decision itself must stay off.
func TestCheckRunnerWorkspaceWriteOfflineGoCheckSelectsToolchain(t *testing.T) {
	requireEnforcingSandboxHost(t)
	goroot := hostGoRoot(t)
	hostPath := os.Getenv("PATH")
	t.Setenv("GOROOT", "")
	base := t.TempDir()
	toolchain := filepath.Join(base, "toolchain with spaces")
	copyToolchain(t, goroot, toolchain)
	t.Setenv("GOTOOLCHAIN", "local")
	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(bashPath, filepath.Join(toolchain, "bin", "bash")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Join(toolchain, "bin")+string(os.PathListSeparator)+hostPath)
	work := filepath.Join(base, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	wantRoot := sandbox.CanonicalPath(toolchain)
	check := checkSpec{Name: "go", Run: `if [ "$(go env GOROOT)" = ` + shellquote.RemoteWord(wantRoot) + ` ]; then exit 0; fi
go env GOROOT
exit 1`}
	probe := probeFile{Expect: expectSpec{Checks: []checkSpec{check}}}
	runner, err := newCheckRunner(runConfig{sandbox: "workspace-write", sandboxExplicit: true, sandboxNet: "off"}, probe, work)
	if err != nil {
		t.Fatalf("newCheckRunner: %v", err)
	}
	t.Cleanup(runner.Close)
	if want := filepath.Join(wantRoot, "bin"); runner.goBinDir != want {
		t.Fatalf("check PATH toolchain bin = %q, want selected toolchain %q", runner.goBinDir, want)
	}
	if runner.wrapper == nil || runner.wrapper.Policy().Network {
		t.Fatal("workspace-write check did not preserve network-off isolation")
	}
	// The check must use the runner's selected toolchain, not the copied
	// installation that was first on PATH while the runner was built.
	t.Setenv("PATH", hostPath)
	if ok, detail := runCheck(runner, work, check, time.Minute); !ok {
		t.Fatalf("check did not use selected toolchain: %s", detail)
	}
}

// TestCheckRunnerWorkspaceWriteOfflineGoCheckRefusesMissingToolchain: the
// network-off redirect leaves no toolchain to run, so setup must fail before
// grading rather than reporting a normal outcome failure.
func TestCheckRunnerWorkspaceWriteOfflineGoCheckRefusesMissingToolchain(t *testing.T) {
	requireEnforcingSandboxHost(t)
	t.Setenv("GOTOOLCHAIN", "auto")
	work := t.TempDir()
	mustWrite(t, filepath.Join(work, "go.mod"), "module fixture\n\ngo 1.22\n\ntoolchain go1.99.0\n")
	check := checkSpec{Name: "go", Run: "go test ./..."}
	probe := probeFile{Expect: expectSpec{Checks: []checkSpec{check}}}
	if _, err := newCheckRunner(runConfig{sandbox: "workspace-write", sandboxExplicit: true, sandboxNet: "off"}, probe, work); err == nil {
		t.Fatal("expected an infrastructure error before grading")
	}
}

// TestResolveGoToolchainRootHonorsFixtureRequirement: a fixture whose go.mod
// requires a toolchain that is not installed must fail before grading rather
// than silently use the launcher's Go.
func TestResolveGoToolchainRootHonorsFixtureRequirement(t *testing.T) {
	t.Setenv("GOTOOLCHAIN", "auto")
	work := t.TempDir()
	mustWrite(t, filepath.Join(work, "go.mod"), "module fixture\n\ngo 1.22\n\ntoolchain go1.99.0\n")
	if _, err := resolveGoToolchainRoot(work); err == nil {
		t.Fatal("expected an unavailable toolchain error")
	}
}

// TestResolveGoToolchainRootHonorsOperatorGoEnv: the resolver must use the
// operator's Go env file, which is where a toolchain's module cache and GOROOT
// may be configured, instead of forcing GOENV=off.
func TestResolveGoToolchainRootHonorsOperatorGoEnv(t *testing.T) {
	goroot := hostGoRoot(t)
	base := t.TempDir()
	toolchain := filepath.Join(base, "toolchain")
	copyToolchain(t, goroot, toolchain)
	t.Setenv("GOTOOLCHAIN", "local")
	goEnv := filepath.Join(base, "goenv")
	mustWrite(t, goEnv, "GOROOT="+toolchain+"\n")
	t.Setenv("GOENV", goEnv)
	t.Setenv("GOROOT", "")
	work := filepath.Join(base, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := resolveGoToolchainRoot(work)
	if err != nil {
		t.Fatalf("resolveGoToolchainRoot: %v", err)
	}
	if sandbox.CanonicalPath(got) != sandbox.CanonicalPath(toolchain) {
		t.Fatalf("resolved GOROOT = %q, want %q", got, toolchain)
	}
}

// TestToolchainEnvUsesOperatorGoModCache: GOMODCACHE set in the operator's Go
// env file must parameterize the offline file proxy, not be replaced by
// GOENV=off or GOPROXY=off. The env query uses the real local Go command.
func TestToolchainEnvUsesOperatorGoModCache(t *testing.T) {
	goroot := hostGoRoot(t)
	base := t.TempDir()
	cache := filepath.Join(base, "mod cache,with|separators")
	if err := os.MkdirAll(filepath.Join(cache, "cache", "download"), 0o755); err != nil {
		t.Fatal(err)
	}
	goEnv := filepath.Join(base, "goenv")
	mustWrite(t, goEnv, "GOMODCACHE="+cache+"\n")
	t.Setenv("GOENV", goEnv)
	t.Setenv("GOMODCACHE", "")
	if err := os.Unsetenv("GOMODCACHE"); err != nil {
		t.Fatal(err)
	}

	env := toolchainEnv(t.Context(), filepath.Join(goroot, "bin", "go"), t.TempDir())
	if got := envValue(env, "GOENV"); got != goEnv {
		t.Fatalf("GOENV = %q, want the operator's env file %q", got, goEnv)
	}
	proxy := envValue(env, "GOPROXY")
	if want := moduleCacheProxy(cache); proxy != want {
		t.Fatalf("GOPROXY = %q, want the GOMODCACHE file proxy %q", proxy, want)
	}
	if strings.ContainsAny(proxy, ",| ") {
		t.Fatalf("GOPROXY = %q, want escaped path separators and spaces", proxy)
	}
	if got := envValue(env, "GOSUMDB"); got != "off" {
		t.Fatalf("GOSUMDB = %q, want off", got)
	}
}

// TestModuleCacheProxyRequiresADownloadCache: an absent or relative module
// cache has no file proxy, so the resolver keeps its existing offline behavior.
func TestModuleCacheProxyRequiresADownloadCache(t *testing.T) {
	if got := moduleCacheProxy("relative/cache"); got != "off" {
		t.Fatalf("relative cache proxy = %q, want off", got)
	}
	if got := moduleCacheProxy(filepath.Join(t.TempDir(), "missing")); got != "off" {
		t.Fatalf("missing cache proxy = %q, want off", got)
	}
}

// TestCheckRunnerRefusesAToolchainTheSandboxMasks: a real Go installation under
// a masked credential directory resolves outside the sandbox but cannot run
// inside it, so the runner must fail before grading.
func TestCheckRunnerRefusesAToolchainTheSandboxMasks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	requireEnforcingSandboxHost(t)
	goroot := hostGoRoot(t)
	t.Setenv("GOROOT", "")
	toolchain := filepath.Join(home, ".ssh", "toolchain")
	copyToolchain(t, goroot, toolchain)
	t.Setenv("GOTOOLCHAIN", "local")
	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(bashPath, filepath.Join(toolchain, "bin", "bash")); err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	t.Setenv("PATH", filepath.Join(toolchain, "bin"))
	check := checkSpec{Name: "go", Run: "go version"}
	probe := probeFile{Expect: expectSpec{Checks: []checkSpec{check}}}
	if _, err := newCheckRunner(runConfig{sandbox: defaultSandboxMode, sandboxNet: "off"}, probe, work); err == nil {
		t.Fatal("expected an infrastructure error")
	}
}
