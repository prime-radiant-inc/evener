package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/sandbox"
)

// TestRunCheckScrubsOperatorCredentials: a check executes agent-authored code,
// so credential-named variables from the operator's environment must not reach
// it, while ordinary variables still do.
func TestRunCheckScrubsOperatorCredentials(t *testing.T) {
	work := t.TempDir()
	t.Setenv("EVENER_FLUENCY_TEST_API_KEY", "s3cret")
	t.Setenv("EVENER_FLUENCY_TEST_BENIGN", "visible")
	check := checkSpec{
		Name: "credential env",
		Run: `if env | grep -q '^EVENER_FLUENCY_TEST_API_KEY='; then echo leaked; exit 1; fi
printf '%s' "$EVENER_FLUENCY_TEST_BENIGN"`,
	}
	ok, detail := runCheck(nil, work, check, time.Minute)
	if !ok {
		t.Fatalf("check did not see a scrubbed environment: %s", detail)
	}
}

// TestCheckRunsUnderProbeSandbox: a check executes agent-authored code, so it
// must be confined exactly like the probe was. A restricted probe's check can
// read its own fixture but not a host file beside the work dir.
func TestCheckRunsUnderProbeSandbox(t *testing.T) {
	host := sandbox.RealProber{}.Probe()
	linuxBwrap := host.OS == "linux" && host.BwrapCapable && host.BwrapPath != ""
	darwinSeatbelt := host.OS == "darwin" && host.SeatbeltAvailable()
	if !linuxBwrap && !darwinSeatbelt {
		t.Skip("no enforcing sandbox backend on this host")
	}
	// Keep the wrapper's caches anchored at the fixture rather than the
	// runner's own Go settings, as the other sandbox live tests do.
	host.GoPath, host.GoModCache, host.GoCache, host.XDGCacheHome = "", "", "", ""
	origHost := runnerProbeSandboxHost
	runnerProbeSandboxHost = func() sandbox.HostFacts { return host }
	t.Cleanup(func() { runnerProbeSandboxHost = origHost })

	// /var/tmp, not t.TempDir(): the sandbox mounts a fresh tmpfs over /tmp.
	base, err := os.MkdirTemp("/var/tmp", "fluency-check-sandbox-")
	if err != nil {
		t.Skipf("create non-/tmp sandbox fixture: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	work := filepath.Join(base, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(work, "fixture.txt"), "fixture")
	mustWrite(t, filepath.Join(base, "secret.txt"), "host secret")

	runner, err := newCheckRunner(runConfig{sandbox: "restricted", sandboxNet: "off"}, probeFile{}, work)
	if err != nil {
		t.Fatalf("newCheckRunner: %v", err)
	}
	t.Cleanup(runner.Close)

	if ok, detail := runCheck(runner, work, checkSpec{Name: "fixture", Run: "cat fixture.txt"}, time.Minute); !ok {
		t.Fatalf("sandboxed check could not read its own fixture: %s", detail)
	}
	outside := filepath.Join(base, "secret.txt")
	if ok, detail := runCheck(runner, work, checkSpec{Name: "outside", Run: "cat " + outside}, time.Minute); ok {
		t.Fatalf("check read a host file outside the probe sandbox: %s", detail)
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
			runner, err := newCheckRunner(runConfig{sandbox: "workspace-write", sandboxNet: "on"}, probe, work)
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
