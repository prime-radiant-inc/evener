package main

import (
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/sandbox"
)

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

// TestChecksDoNotSeeOperatorCredentials: a check executes agent-authored code,
// so credential-named variables from the operator's environment must not reach
// it, with or without a sandbox, while ordinary variables still do.
func TestChecksDoNotSeeOperatorCredentials(t *testing.T) {
	t.Setenv("EVENER_FLUENCY_TEST_API_KEY", "s3cret")
	t.Setenv("EXAMPLE_KEY", "present")
	t.Setenv("EXAMPLE_PAT", "present")
	t.Setenv("WATSONX_AI_APIKEY", "present")
	t.Setenv("EVENER_FLUENCY_TEST_BENIGN", "visible")
	t.Setenv("EVENER_FLUENCY_TEST_KEYSTORE", "kept")
	t.Setenv("EXAMPLE_PATH", "kept")
	probe := probeFile{Expect: expectSpec{Checks: []checkSpec{{
		Name: "credential env",
		Run: `for name in EVENER_FLUENCY_TEST_API_KEY EXAMPLE_KEY EXAMPLE_PAT WATSONX_AI_APIKEY; do
	if env | grep -q "^$name="; then echo "$name leaked"; exit 1; fi
done
[ "$EVENER_FLUENCY_TEST_BENIGN" = visible ] && [ "$EVENER_FLUENCY_TEST_KEYSTORE" = kept ] && [ "$EXAMPLE_PATH" = kept ]`,
	}}}}
	t.Run("off", func(t *testing.T) {
		if findings := runChecks(unsandboxedChecks, probe, t.TempDir()); len(findings) != 0 {
			t.Fatalf("check did not see a scrubbed environment: %+v", findings)
		}
	})
	t.Run("restricted", func(t *testing.T) {
		requireEnforcingSandboxHost(t)
		work, err := os.MkdirTemp("/var/tmp", "fluency-check-env-")
		if err != nil {
			t.Skipf("create non-/tmp sandbox fixture: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(work) })
		cfg := runConfig{sandbox: "restricted", sandboxNet: "off"}
		if findings := runChecks(cfg, probe, work); len(findings) != 0 {
			t.Fatalf("check did not see a scrubbed environment: %+v", findings)
		}
	})
}

// TestACheckThatCannotStartIsAnInfraFinding: when the host cannot give a
// probe's checks the probe's sandbox, each check is reported as a harness
// failure rather than as the model's outcome, and nothing runs unconfined.
func TestACheckThatCannotStartIsAnInfraFinding(t *testing.T) {
	origHost := runnerProbeSandboxHost
	runnerProbeSandboxHost = func() sandbox.HostFacts { return sandbox.HostFacts{OS: "linux", Home: t.TempDir()} }
	t.Cleanup(func() { runnerProbeSandboxHost = origHost })
	work := t.TempDir()
	marker := filepath.Join(work, "ran")
	probe := probeFile{Expect: expectSpec{Checks: []checkSpec{
		{Name: "first", Run: "touch " + marker},
		{Name: "second", Run: "true"},
	}}}
	findings := runChecks(runConfig{sandbox: "restricted"}, probe, work)
	if len(findings) != 2 || findings[0].Category != "infra" || findings[1].Category != "infra" {
		t.Fatalf("findings = %+v, want one infra finding per check", findings)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("a check ran although its sandbox could not be provisioned (stat: %v)", err)
	}
}

// TestGitChecksIgnoreTheOperatorsGitConfig: a check grades the fixture's own
// repository, so a restricted probe's git checks pass however the operator's
// global git config is laid out, including one that includes a file the
// sandbox does not grant.
func TestGitChecksIgnoreTheOperatorsGitConfig(t *testing.T) {
	// /var/tmp, not t.TempDir(): the sandbox mounts a fresh tmpfs over /tmp.
	base, err := os.MkdirTemp("/var/tmp", "fluency-check-git-")
	if err != nil {
		t.Skipf("create non-/tmp sandbox fixture: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	included := filepath.Join(base, "included.gitconfig")
	mustWrite(t, included, "[core]\n\tautocrlf = false\n")
	global := filepath.Join(base, "global.gitconfig")
	mustWrite(t, global, "[include]\n\tpath = "+included+"\n")
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	requireEnforcingSandboxHost(t)

	work := filepath.Join(base, "work")
	if err := os.Mkdir(work, 0o755); err != nil {
		t.Fatal(err)
	}
	probe := probeFile{Expect: expectSpec{Checks: []checkSpec{{Name: "git", Run: "git init -q . && git status --porcelain"}}}}
	if findings := runChecks(runConfig{sandbox: "restricted", sandboxNet: "off"}, probe, work); len(findings) != 0 {
		t.Fatalf("git check under the probe sandbox: %+v", findings)
	}
}
