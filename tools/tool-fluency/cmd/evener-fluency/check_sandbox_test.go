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
