//go:build unix

package dev

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/internal/devtool/procgroup"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/internal/testwait"
)

// startHeldRun starts the evener-dev binary against the fixture with one shard
// held open, and returns the running command, the held test-binary pid, the
// scratch TMPDIR, and the hold directory. extraEnv arms fixture behaviour in
// the shard processes.
func startHeldRun(t *testing.T, extraEnv ...string) (*exec.Cmd, int, string, string) {
	t.Helper()
	bin := buildEvenerDev(t)
	tmp := testfs.CanonicalTempDir(t)
	holdDir := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(holdDir, "hold.fifo"), 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	workRoot := t.TempDir()
	if err := os.Symlink(fixtureModule(t), filepath.Join(workRoot, "agent")); err != nil {
		t.Fatalf("linking fixture as ./agent: %v", err)
	}

	cmd := exec.Command(bin, "dev", "agent-shards")
	cmd.Dir = workRoot
	cmd.Env = append(os.Environ(),
		"TMPDIR="+tmp,
		"GOWORK=off", // the fixture module lives outside the repo workspace
		// Neither the developer's `go env -w` file nor an exported GOFLAGS:
		// the runner refuses a test-side flag there, and a build flag would
		// change what these tests are running.
		"GOENV=off",
		"GOFLAGS=",
		"SHARD_FIXTURE_HOLD="+holdDir,
		"AGENT_SHARD_COUNT=2",
		"AGENT_SHARD_PARALLEL=1",
		"AGENT_SHARD_NO_SURVEY=1",
		"AGENT_SHARD_CACHE_DIR="+filepath.Join(t.TempDir(), "cache"),
	)
	cmd.Env = append(cmd.Env, extraEnv...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting held run: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})

	// Await the hold announcement; the ceiling is a tripwire sized for a
	// cold `go test -c` under load, not a mechanism.
	deadline := time.Now().Add(120 * time.Second)
	for {
		matches, _ := filepath.Glob(filepath.Join(holdDir, "held.*"))
		if len(matches) == 1 {
			var heldPid int
			if _, err := fmt.Sscanf(filepath.Base(matches[0]), "held.%d", &heldPid); err != nil {
				t.Fatalf("parsing held pid from %s: %v", matches[0], err)
			}
			return cmd, heldPid, tmp, holdDir
		}
		if time.Now().After(deadline) {
			t.Fatalf("held shard never announced; stderr:\n%s", &stderr)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// awaitFile waits for a path to appear, failing with label if it never does.
func awaitFile(t *testing.T, path, label string) {
	t.Helper()
	testwait.Until(t, label+": "+path+" to appear", func() bool {
		_, err := os.Stat(path)
		return err == nil
	})
}

// releaseHold unblocks a held shard by opening the write end of its FIFO.
// Only safe while the shard is still reading: an open with no reader blocks.
func releaseHold(t *testing.T, holdDir string) {
	t.Helper()
	fifo, err := os.OpenFile(filepath.Join(holdDir, "hold.fifo"), os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("opening hold fifo for release: %v", err)
	}
	_, _ = fifo.WriteString("x")
	_ = fifo.Close()
}

func awaitPidGone(t *testing.T, pid int, label string) {
	t.Helper()
	testwait.Until(t, fmt.Sprintf("%s: pid %d to disappear", label, pid), func() bool {
		return syscall.Kill(pid, 0) == syscall.ESRCH
	})
}

// TestAgentShardsHungTestFailsItsRunAndIsNamed pins what the test timeout is
// for: a test that never returns ends its own process at the timeout instead
// of holding the run until something outside kills it, the run is red, and
// what it prints names the test that was running. The shard path replays the
// failing shard's log; the survey path prints its excerpt. The caller's short
// -timeout stands in for the 10m default so the hang costs seconds. Under the
// timing capture the failed phase also writes no package row, so the gate reads
// the hung test as the test failure it is and never as a missing measurement.
func TestAgentShardsHungTestFailsItsRunAndIsNamed(t *testing.T) {
	for _, tc := range []struct {
		name     string
		noSurvey bool
		capture  bool
	}{
		{name: "shard", noSurvey: true},
		{name: "shard under the timing capture", noSurvey: true, capture: true},
		{name: "survey"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, stdout, stderr, _ := e2eConfig(t)
			cfg.noSurvey = tc.noSurvey
			if tc.capture {
				cfg.jsonDir = t.TempDir()
				cfg.jsonPackage = "shardfixture"
			}
			cfg.flags = []string{"-timeout=3s"}
			holdDir := t.TempDir()
			fifo := filepath.Join(holdDir, "hold.fifo")
			if err := syscall.Mkfifo(fifo, 0o600); err != nil {
				t.Fatalf("mkfifo: %v", err)
			}
			t.Setenv("SHARD_FIXTURE_HOLD", holdDir)

			done := make(chan int, 1)
			go func() { done <- runShards(cfg) }()
			var rc int
			select {
			case rc = <-done:
			case <-time.After(120 * time.Second):
				// The run is hung on the held test: release it so the run
				// can end, then fail. A non-blocking open finds no reader
				// once the holder is gone.
				if w, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
					_, _ = w.WriteString("x")
					_ = w.Close()
				}
				<-done
				t.Fatalf("the run outlived its held test's 3s timeout by two minutes\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
			}
			if rc == 0 {
				t.Fatalf("a run with a hung test exited 0\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
			}
			out := stdout.String() + stderr.String()
			if tc.noSurvey {
				failed := verdictShards(t, stdout.String(), "FAIL")
				if len(failed) != 1 {
					t.Fatalf("expected exactly the held test's shard to fail, got %v:\n%s", failed, stdout)
				}
				_, out, _ = strings.Cut(stdout.String(), "=== failing shard output ===")
			}
			if !strings.Contains(out, "TestFixtureHold") {
				t.Fatalf("the failure output does not name the hung test\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
			}
			if tc.capture {
				if _, err := os.Stat(filepath.Join(cfg.jsonDir, "agent.package.tsv")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("a hung phase wrote a package timing row (stat err %v), so it would read as a measurement", err)
				}
			}
		})
	}
}

// A test binary that hits go test's -timeout under test-cpu-exec panics and
// exits nonzero; the wrapper hands that status back and passes the panic
// through whole, so the package fails and its output still names the test
// that was running. The CPU line follows the panic and the parser still finds
// it, so the gate sees a failed package, not a missing measurement.
func TestTestCPUExecPassesAHungTestsTimeoutPanicThrough(t *testing.T) {
	holdDir := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(holdDir, "hold.fifo"), 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	bin := buildEvenerDev(t)
	isolateToolchainEnv(t)
	t.Setenv("GOWORK", "off")
	cmd := exec.Command("go", "test", "-json", "-count=1", "-timeout=3s", "-run", "^TestFixtureHold$", //nolint:noctx // bounded by the -timeout under test
		"-exec", "'"+bin+"' dev test-cpu-exec", ".")
	cmd.Dir = fixtureModule(t)
	cmd.Env = append(cmd.Environ(), "SHARD_FIXTURE_HOLD="+holdDir)
	out, err := cmd.Output()
	if _, ok := errors.AsType[*exec.ExitError](err); !ok {
		t.Fatalf("go test over a hung test under the wrapper = %v, want a failing exit\n%s", err, out)
	}
	for _, want := range []string{"panic: test timed out after 3s", "TestFixtureHold", `"Action":"fail","Package":"shardfixture"`} {
		if !bytes.Contains(out, []byte(want)) {
			t.Fatalf("the stream lacks %q:\n%s", want, out)
		}
	}
	rows, err := parseGoTestJSON(bytes.NewReader(out), []string{"shardfixture"})
	if err != nil {
		t.Fatalf("parsing the wrapped stream: %v\n%s", err, out)
	}
	cpuRowSeconds(t, rows, "shardfixture")
}

// A run that is interrupted while it is still starting children must stop the
// ones it registers afterwards as well as the ones it already had. Each child
// is a real group this test started, so no other process can be signalled.
// The child exits 0 once its stdin closes, so one the interrupter missed ends
// cleanly instead of by SIGTERM.
func TestInterrupterTerminatesGroupsRegisteredBeforeAndAfterTheSignal(t *testing.T) {
	startChild := func(t *testing.T) (pgid int, finish func() *os.ProcessState) {
		t.Helper()
		cmd := exec.Command("cat")
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := procgroup.Start(cmd); err != nil {
			t.Fatal(err)
		}
		return cmd.Process.Pid, func() *os.ProcessState {
			_ = stdin.Close()
			_ = cmd.Wait()
			return cmd.ProcessState
		}
	}

	in := &interrupter{}
	beforePgid, finishBefore := startChild(t)
	afterPgid, finishAfter := startChild(t)
	in.add(beforePgid)
	in.interrupt(syscall.SIGTERM)
	in.add(afterPgid)

	for name, state := range map[string]*os.ProcessState{
		"registered before the signal": finishBefore(),
		"registered after the signal":  finishAfter(),
	} {
		if ws := state.Sys().(syscall.WaitStatus); !ws.Signaled() || ws.Signal() != syscall.SIGTERM {
			t.Errorf("child %s ended with %v, want death by SIGTERM", name, state)
		}
	}
}

func TestAgentShardsSIGTERMExits143RetainsLogsReapsChildren(t *testing.T) {
	cmd, heldPid, tmp, _ := startHeldRun(t)

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("signaling runner: %v", err)
	}
	err := cmd.Wait()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 143 {
		t.Fatalf("interrupted runner exit = %v, want exit status 143", err)
	}
	stderr := cmd.Stderr.(*bytes.Buffer).String()
	if !strings.Contains(stderr, "SIGTERM") {
		t.Fatalf("interruption does not name its signal on stderr:\n%s", stderr)
	}
	want := filepath.Join(tmp, fmt.Sprintf("agent-test-shards.%d", cmd.Process.Pid))
	if !strings.Contains(stderr, want) {
		t.Fatalf("interrupted run did not point at retained logs %s:\n%s", want, stderr)
	}
	if _, statErr := os.Stat(want); statErr != nil {
		t.Fatalf("interrupted run's scratch %s not retained: %v", want, statErr)
	}
	awaitPidGone(t, heldPid, "held shard child after SIGTERM")
}

// TestAgentShardsSecondSignalEndsAWedgedRun pins the second Ctrl-C. A shard
// that ignores TERM leaves the runner waiting on it forever; the script's
// first handler cleared its traps, so the next signal took its default action
// and ended the run. Relaying only one signal makes the runner deaf to every
// signal after the first, and SIGKILL becomes the only way out.
func TestAgentShardsSecondSignalEndsAWedgedRun(t *testing.T) {
	cmd, heldPid, tmp, holdDir := startHeldRun(t, "SHARD_FIXTURE_IGNORE_TERM=1")

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("first SIGTERM: %v", err)
	}
	// The shard announcing the TERM it swallowed proves the runner handled
	// the first signal and forwarded it, so the second is never mistaken for
	// the first.
	awaitFile(t, filepath.Join(holdDir, fmt.Sprintf("termed.%d", heldPid)),
		"held shard never saw the runner's forwarded TERM")

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("second SIGTERM: %v", err)
	}
	// A deaf runner hangs here; the killer bounds the wait and its firing IS
	// the failure.
	killed := make(chan struct{})
	killer := time.AfterFunc(20*time.Second, func() {
		_ = cmd.Process.Signal(syscall.SIGKILL)
		close(killed)
	})
	err := cmd.Wait()
	timely := killer.Stop()
	if !timely {
		<-killed
	}
	// Whatever happened to the runner, the held shard is orphaned now: it
	// ignores TERM, so KILL is what ends it.
	_ = syscall.Kill(heldPid, syscall.SIGKILL)
	awaitPidGone(t, heldPid, "held shard child after the run ended")
	if !timely {
		t.Fatalf("second SIGTERM did not end the runner; it had to be SIGKILLed after 20s (wait: %v)", err)
	}

	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 143 {
		t.Fatalf("second SIGTERM: runner exit = %v, want exit status 143", err)
	}
	stderr := cmd.Stderr.(*bytes.Buffer).String()
	if !strings.Contains(stderr, "interrupted by SIGTERM") {
		t.Fatalf("first interruption not explained on stderr:\n%s", stderr)
	}
	if !strings.Contains(stderr, "SIGTERM again") {
		t.Fatalf("second signal not explained on stderr:\n%s", stderr)
	}
	// The logs the first signal retained are still on disk for diagnosis.
	want := filepath.Join(tmp, fmt.Sprintf("agent-test-shards.%d", cmd.Process.Pid))
	if _, statErr := os.Stat(want); statErr != nil {
		t.Fatalf("second-signal run's scratch %s not retained: %v", want, statErr)
	}
}

func TestAgentShardsSIGKILLLeftoverIsReclaimedByNextRun(t *testing.T) {
	cmd, heldPid, tmp, holdDir := startHeldRun(t)

	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("SIGKILLing runner: %v", err)
	}
	_ = cmd.Wait()

	leftover := filepath.Join(tmp, fmt.Sprintf("agent-test-shards.%d", cmd.Process.Pid))
	if _, err := os.Stat(leftover); err != nil {
		t.Fatalf("SIGKILL should leave scratch behind: %v", err)
	}

	// Release the orphaned held child (nothing reparents it once the runner
	// is KILLed), and wait for it to be truly gone before reclaiming.
	releaseHold(t, holdDir)
	awaitPidGone(t, heldPid, "held shard child after release")

	// The next run of the same tool — same TMPDIR, hold disarmed — reclaims
	// the dead runner's scratch and completes green.
	t.Setenv("TMPDIR", tmp)
	t.Setenv("GOWORK", "off")
	isolateToolchainEnv(t)
	var stdout, stderr bytes.Buffer
	cfg := shardsConfig{
		label: "agent", envPrefix: "AGENT", pkgDir: fixtureModule(t),
		count:    2,
		parallel: 1,
		noSurvey: true,
		cacheDir: filepath.Join(t.TempDir(), "cache"),
		stdout:   &stdout,
		stderr:   &stderr,
	}
	if rc := runShards(cfg); rc != 0 {
		t.Fatalf("next run rc = %d\nstdout:\n%s\nstderr:\n%s", rc, &stdout, &stderr)
	}
	if _, err := os.Stat(leftover); !os.IsNotExist(err) {
		t.Fatalf("next run did not reclaim the SIGKILL leftover %s: %v", leftover, err)
	}
}
