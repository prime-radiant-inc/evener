package dev

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func startWebChecks(t *testing.T, launcher *fakeLauncher) *testGate {
	t.Helper()
	gate := newWebChecksGate()
	gate.now = stoppedClock()
	return startGate(t, gate, launcher, make(chan os.Signal, 4))
}

// A gate given no clock times its checks by the wall clock: run is the
// gate's entry point, and a caller that sets only the launcher, scratch and
// streams still gets verdicts.
func TestWebChecksWithoutAClockUseTheWallClock(t *testing.T) {
	launcher := newFakeLauncher()
	tg := startGate(t, newWebChecksGate(), launcher, make(chan os.Signal, 4))
	for range webChecks {
		launcher.awaitStart(t).exit <- 0
	}
	if r := tg.await(t); r.status != 0 {
		t.Fatalf("result = %+v, want 0", r)
	}
	if got := strings.Count(tg.stdout.String(), "PASS  web-"); got != len(webChecks) {
		t.Fatalf("stdout = %q, want a PASS per check", tg.stdout.String())
	}
}

// typecheck, test and lint are independent readers of the same sources, so all
// three start at once and the verdicts print in that fixed order.
func TestWebChecksRunTogetherAndReportInOrder(t *testing.T) {
	launcher := newFakeLauncher()
	tg := startWebChecks(t, launcher)
	var started []*fakeGuard
	for range webChecks {
		started = append(started, launcher.awaitStart(t))
	}
	launcher.assertNoStart(t, "every check had started")
	// Finish them in reverse: the verdict order is fixed, not arrival order.
	for _, g := range slices.Backward(started) {
		g.exit <- 0
	}
	if r := tg.await(t); r.status != 0 || r.keep {
		t.Fatalf("result = %+v, want 0 and the scratch removed", r)
	}
	if want := "PASS  web-typecheck (0.0s)\nPASS  web-test (0.0s)\nPASS  web-lint (0.0s)\n"; tg.stdout.String() != want {
		t.Fatalf("stdout = %q, want %q", tg.stdout.String(), want)
	}
}

// Each verdict carries its check's wall time, start to exit, so a slow gate
// names its critical path. The clock is read once per start and once per
// exit; the test hands it each reading, so the order it reads them is pinned.
func TestWebChecksVerdictsCarryEachChecksWallTime(t *testing.T) {
	launcher := newFakeLauncher()
	launcher.output["typecheck"] = "src/app.tsx(3,1): error TS2322\n"
	readings := make(chan time.Time)
	gate := newWebChecksGate()
	gate.now = func() time.Time { return <-readings }
	read := func(at time.Time) {
		t.Helper()
		select {
		case readings <- at:
		case <-time.After(tripwire):
			t.Fatal("the gate never read the clock")
		}
	}
	tg := startGate(t, gate, launcher, make(chan os.Signal, 4))
	t0 := time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC)
	guards := map[string]*fakeGuard{}
	for range webChecks {
		read(t0)
		g := launcher.awaitStart(t)
		guards[g.name] = g
	}
	for _, finish := range []struct {
		check   string
		status  int
		elapsed time.Duration
	}{
		{"lint", 0, 2449 * time.Millisecond},
		{"typecheck", 2, 61080 * time.Millisecond},
		{"test", 0, 143240 * time.Millisecond},
	} {
		guards[finish.check].exit <- finish.status
		read(t0.Add(finish.elapsed))
	}
	if r := tg.await(t); r.status != 2 {
		t.Fatalf("result = %+v, want typecheck's 2", r)
	}
	if want := "PASS  web-test (143.2s)\nPASS  web-lint (2.4s)\n"; !strings.HasSuffix(tg.stdout.String(), want) {
		t.Fatalf("stdout = %q, want it to end with %q", tg.stdout.String(), want)
	}
	if want := "FAIL  web-typecheck (exit 2, 61.1s)\n"; tg.stderr.String() != want {
		t.Fatalf("stderr = %q, want %q", tg.stderr.String(), want)
	}
}

// A check that never exits is a hang, not a slow gate: the gate TERMs it,
// KILLs it after the grace, and reports the wedged check by name with its own
// status instead of waiting forever.
func TestWebChecksTimeOutAWedgedCheck(t *testing.T) {
	launcher := newFakeLauncher()
	gate := newWebChecksGate()
	gate.now = stoppedClock()
	gate.checkTimeout = 200 * time.Millisecond
	gate.killGrace = 100 * time.Millisecond
	tg := startGate(t, gate, launcher, make(chan os.Signal, 4))

	started := map[string]*fakeGuard{}
	for range webChecks {
		g := launcher.awaitStart(t)
		started[g.name] = g
	}
	for name, g := range started {
		if name != "test" {
			g.exit <- 0
		}
	}
	wedged := started["test"]
	select {
	case <-wedged.terminated:
	case <-time.After(tripwire):
		t.Fatal("the wedged check was never TERMed")
	}
	select {
	case <-wedged.killed:
	case <-time.After(tripwire):
		t.Fatal("the wedged check was never KILLed after its grace")
	}
	wedged.exit <- 137

	r := tg.await(t)
	if r.status != webCheckTimedOutStatus || !r.keep {
		t.Fatalf("result = %+v, want the timeout status and the scratch kept", r)
	}
}

// A check can exit as soon as the timeout's TERM lands, before the gate's
// select consumes the timeout event. The timeout must be latched at TERM, not
// at that select, so the verdict is the timeout whether the exit or the event
// is read first.
func TestWebChecksTimeoutLatchedBeforeTERM(t *testing.T) {
	launcher := newFakeLauncher()
	gate := newWebChecksGate()
	gate.now = stoppedClock()
	gate.checkTimeout = 100 * time.Millisecond
	gate.killGrace = 50 * time.Millisecond
	launcher.terminateExit["test"] = 143
	tg := startGate(t, gate, launcher, make(chan os.Signal, 4))

	started := map[string]*fakeGuard{}
	for range webChecks {
		g := launcher.awaitStart(t)
		started[g.name] = g
	}
	for name, g := range started {
		if name != "test" {
			g.exit <- 0
		}
	}
	r := tg.await(t)
	if r.status != webCheckTimedOutStatus || !r.keep {
		t.Fatalf("result = %+v, want the timeout status and the scratch kept", r)
	}
}

// The timeout policy belongs to web-checks: make test-web is the gate that
// wedged in #5951.
func TestWebChecksGateOwnsTheCheckTimeout(t *testing.T) {
	if got := newWebChecksGate().checkTimeout; got != defaultCheckTimeout {
		t.Fatalf("web-checks checkTimeout = %s, want %s", got, defaultCheckTimeout)
	}
}

// An interrupt replaces the gate's select with stop's wait. A check that had
// already timed out and ignored its TERM must still get the grace KILL there,
// or the interrupted gate would wait for a second signal.
func TestWebChecksInterruptAfterTimeoutStillKillsTheWedgedCheck(t *testing.T) {
	launcher := newFakeLauncher()
	gate := newWebChecksGate()
	gate.now = stoppedClock()
	gate.checkTimeout = 200 * time.Millisecond
	gate.killGrace = 100 * time.Millisecond
	tg := startGate(t, gate, launcher, make(chan os.Signal, 4))

	started := map[string]*fakeGuard{}
	for range webChecks {
		g := launcher.awaitStart(t)
		started[g.name] = g
	}
	for name, g := range started {
		if name != "test" {
			g.exit <- 0
		}
	}
	wedged := started["test"]
	select {
	case <-wedged.terminated:
	case <-time.After(tripwire):
		t.Fatal("the wedged check was never TERMed")
	}
	tg.signals <- syscall.SIGTERM
	select {
	case <-wedged.killed:
	case <-time.After(tripwire):
		t.Fatal("the interrupted gate never KILLed the timed-out check")
	}
	wedged.exit <- 137
	if r := tg.await(t); r.status != signalStatus(syscall.SIGTERM) || !r.keep {
		t.Fatalf("result = %+v, want the signal status and the scratch kept", r)
	}
}

// A check interrupted before its deadline is still the timeout's charge: the
// deadline timer fires during stop's wait, TERMs, and KILLs after the grace.
func TestWebChecksInterruptBeforeDeadlineStillKillsTheWedgedCheck(t *testing.T) {
	launcher := newFakeLauncher()
	gate := newWebChecksGate()
	gate.now = stoppedClock()
	gate.checkTimeout = 200 * time.Millisecond
	gate.killGrace = 100 * time.Millisecond
	tg := startGate(t, gate, launcher, make(chan os.Signal, 4))

	started := map[string]*fakeGuard{}
	for range webChecks {
		g := launcher.awaitStart(t)
		started[g.name] = g
	}
	for name, g := range started {
		if name != "test" {
			g.exit <- 0
		}
	}
	wedged := started["test"]
	tg.signals <- syscall.SIGTERM
	select {
	case <-wedged.killed:
	case <-time.After(tripwire):
		t.Fatal("the interrupted gate never KILLed the check at its deadline")
	}
	wedged.exit <- 137
	if r := tg.await(t); r.status != signalStatus(syscall.SIGTERM) || !r.keep {
		t.Fatalf("result = %+v, want the signal status and the scratch kept", r)
	}
}

// An interrupt TERMs every running check: none of them is exempt.
func TestWebChecksInterruptTermsEveryCheck(t *testing.T) {
	launcher := newFakeLauncher()
	tg := startWebChecks(t, launcher)
	var started []*fakeGuard
	for range webChecks {
		started = append(started, launcher.awaitStart(t))
	}
	tg.signals <- syscall.SIGTERM
	for _, g := range started {
		select {
		case <-g.terminated:
		case <-time.After(tripwire):
			t.Fatalf("the interrupted gate never TERMed web-%s", g.name)
		}
		g.exit <- 143
	}
	if r := tg.await(t); r.status != 143 || !r.keep {
		t.Fatalf("result = %+v, want 143 and the scratch kept", r)
	}
}

func TestWebChecksFailureReplaysOnlyTheFailingLog(t *testing.T) {
	launcher := newFakeLauncher()
	launcher.output["typecheck"] = "src/app.tsx(3,1): error TS2322\n"
	launcher.output["lint"] = "lint chatter\n"
	tg := startWebChecks(t, launcher)
	for range webChecks {
		g := launcher.awaitStart(t)
		status := 0
		if g.name == "typecheck" {
			status = 2
		}
		g.exit <- status
	}
	r := tg.await(t)
	if r.status != 2 || !r.keep {
		t.Fatalf("result = %+v, want typecheck's 2 and the scratch kept", r)
	}
	if !strings.Contains(tg.stderr.String(), "FAIL  web-typecheck (exit 2, 0.0s)") || !strings.Contains(tg.stdout.String(), "error TS2322") {
		t.Fatalf("stdout = %s\nstderr = %s", tg.stdout.String(), tg.stderr.String())
	}
	if strings.Contains(tg.stdout.String(), "lint chatter") {
		t.Fatalf("a passing check's log was replayed: %s", tg.stdout.String())
	}
}

// Each check is `npm run <check>` in the frontend, contained in private roots
// under its own scratch directory, with Node's compile cache off and Vite's dep
// cache pointed at that root rather than the checkout.
func TestWebChecksLaunchEachCheckContained(t *testing.T) {
	launcher := newFakeLauncher()
	tg := startWebChecks(t, launcher)
	for range webChecks {
		launcher.awaitStart(t).exit <- 0
	}
	tg.await(t)
	for _, check := range webChecks {
		spec := launcher.specs[check]
		if !slices.Equal(spec.argv, []string{"npm", "run", check}) || spec.dir != frontendDir {
			t.Errorf("%s spec = %+v", check, spec)
		}
		env := map[string]string{}
		for _, entry := range spec.env {
			k, v, _ := strings.Cut(entry, "=")
			env[k] = v
		}
		if env["NODE_DISABLE_COMPILE_CACHE"] != "1" {
			t.Errorf("%s NODE_DISABLE_COMPILE_CACHE = %q", check, env["NODE_DISABLE_COMPILE_CACHE"])
		}
		root := filepath.Join(tg.gate.scratch, check)
		for _, name := range []string{"HOME", "TMPDIR", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME"} {
			if !strings.HasPrefix(env[name], root+string(os.PathSeparator)) {
				t.Errorf("%s %s = %q, want inside %s", check, name, env[name], root)
			}
		}
		// Vite's dep optimizer would otherwise write the checkout's .vite-cache,
		// which a read-only checkout denies (issue #4193). The gate points it at
		// the check's own private root instead.
		if got, want := env["EVENER_FRONTEND_VITE_CACHE_DIR"], filepath.Join(root, "vite-cache"); got != want {
			t.Errorf("%s EVENER_FRONTEND_VITE_CACHE_DIR = %q, want %q", check, got, want)
		}
	}
}

func TestWebChecksRunInTheirOwnProcessGroups(t *testing.T) {
	for _, check := range webChecks {
		if !webCheckSpec(check, t.TempDir()).group {
			t.Errorf("web-%s is not started in its own process group", check)
		}
	}
}

func TestLatestSignalPrefersAWaitingSecondSignal(t *testing.T) {
	signals := make(chan os.Signal, 1)
	if got := latestSignal(syscall.SIGINT, signals); got != syscall.SIGINT {
		t.Fatalf("with nothing waiting, latestSignal = %v, want the first signal", got)
	}
	signals <- syscall.SIGTERM
	if got := latestSignal(syscall.SIGINT, signals); got != syscall.SIGTERM {
		t.Fatalf("with a second signal waiting, latestSignal = %v, want it", got)
	}
}

// TestWebCheckSpecAddsTheVitestJSONReporter pins issue #144's frontend seam:
// with EVENER_WEB_VITEST_JSON set, only the test check carries the extra
// vitest reporter flags the timing ratchet reads, written per-reporter
// (--outputFile.json) so the default reporter keeps the human log. typecheck
// and lint are untouched.
func TestWebCheckSpecAddsTheVitestJSONReporter(t *testing.T) {
	out := filepath.Join(t.TempDir(), "report.json")
	t.Setenv("EVENER_WEB_VITEST_JSON", out)
	want := []string{"npm", "run", "test", "--", "--reporter=default", "--reporter=json", "--outputFile.json=" + out}
	if got := webCheckSpec("test", t.TempDir()).argv; !slices.Equal(got, want) {
		t.Fatalf("test spec argv = %v, want %v", got, want)
	}
	for _, check := range []string{"typecheck", "lint"} {
		if got := webCheckSpec(check, t.TempDir()).argv; !slices.Equal(got, []string{"npm", "run", check}) {
			t.Fatalf("%s spec argv = %v, want the plain npm run, unchanged", check, got)
		}
	}
}

// TestWebCheckSpecWithoutTheJSONEnvIsUnchanged pins the other half: unset, the
// test check runs exactly `npm run test`, so a run that captures no durations
// pays nothing for the seam.
func TestWebCheckSpecWithoutTheJSONEnvIsUnchanged(t *testing.T) {
	t.Setenv("EVENER_WEB_VITEST_JSON", "")
	if got := webCheckSpec("test", t.TempDir()).argv; !slices.Equal(got, []string{"npm", "run", "test"}) {
		t.Fatalf("test spec argv = %v, want the plain npm run", got)
	}
}

// The gate's parts, each on its own runner, together run what the whole gate
// runs: the test check's three scripts, one of them cut into vitest shards,
// and the other checks once.
func TestWebChecksPartsRunTheWholeGateOnce(t *testing.T) {
	t.Setenv("EVENER_WEB_VITEST_JSON", "/tmp/vitest-report.json")
	run := map[string][][]string{}
	for _, part := range []string{"checks", "1/2", "2/2"} {
		gate, err := newWebPartGate(part)
		if err != nil {
			t.Fatal(err)
		}
		if gate.slots != len(gate.checks) {
			t.Errorf("part %s has %d slots for %d checks that do not depend on one another", part, gate.slots, len(gate.checks))
		}
		for _, check := range gate.checks {
			argv := gate.spec(check, t.TempDir()).argv
			run[strings.Join(argv[:3], " ")] = append(run[strings.Join(argv[:3], " ")], argv[3:])
		}
	}
	report := []string{"--reporter=default", "--reporter=json", "--outputFile.json=/tmp/vitest-report.json"}
	want := map[string][][]string{
		"npm run typecheck":           {{}},
		"npm run check-package-tests": {{}},
		"npm run test:scripts":        {{}},
		"npm run lint":                {{}},
		"npm run test:unit": {
			append([]string{"--", "--shard=1/2"}, report...),
			append([]string{"--", "--shard=2/2"}, report...),
		},
	}
	if !reflect.DeepEqual(run, want) {
		t.Fatalf("the parts run %q, want %q", run, want)
	}
}

// Vite refuses to serve files from a path with a colon in it, and the preview
// tests serve a copy they make under TMPDIR, so no root a part hands its
// checks may hold one. Each must be the directory the gate made.
func TestWebChecksPartsGiveEachCheckServableRoots(t *testing.T) {
	for _, part := range []string{"checks", "1/2"} {
		gate, err := newWebPartGate(part)
		if err != nil {
			t.Fatal(err)
		}
		launcher := newFakeLauncher()
		tg := startGate(t, gate, launcher, make(chan os.Signal, 4))
		for range gate.checks {
			started := launcher.awaitStart(t)
			launcher.mu.Lock()
			spec := launcher.specs[started.name]
			launcher.mu.Unlock()
			for _, entry := range spec.env {
				name, dir, _ := strings.Cut(entry, "=")
				if !filepath.IsAbs(dir) {
					continue
				}
				if strings.Contains(strings.TrimPrefix(dir, tg.gate.scratch), ":") {
					t.Errorf("part %s: %s gets %s=%s", part, spec.name, name, dir)
				}
				if name == "TMPDIR" {
					if info, err := os.Stat(dir); err != nil || !info.IsDir() {
						t.Errorf("part %s: %s gets a TMPDIR the gate did not make: %s", part, spec.name, dir)
					}
				}
			}
			started.exit <- 0
		}
		if r := tg.await(t); r.status != 0 {
			t.Fatalf("part %s: result = %+v, want 0", part, r)
		}
	}
}

func TestWebChecksRefuseAnUnknownPart(t *testing.T) {
	for _, part := range []string{"", "check", "tests"} {
		if _, err := newWebPartGate(part); err == nil {
			t.Errorf("part %q was accepted", part)
		}
	}
}
