//go:build unix

package dev

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/internal/testwait"
)

// A non-syscall os.Signal sent through the runner's signal channel must be
// treated as SIGTERM: the handler interrupts the running shard.
func TestSignalHandlerNonSyscallSignal(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("GOWORK", "off")
	isolateToolchainEnv(t)

	holdDir := t.TempDir()
	fifo := filepath.Join(holdDir, "hold.fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	t.Setenv("SHARD_FIXTURE_HOLD", holdDir)

	signals := make(chan os.Signal, 2)
	var stdout, stderr bytes.Buffer
	cfg := shardsConfig{
		label: "agent", envPrefix: "AGENT", pkgDir: fixtureModule(t),
		count:       2,
		parallel:    1,
		concurrency: 1,
		noSurvey:    true,
		cacheDir:    filepath.Join(t.TempDir(), "cache"),
		stdout:      &stdout,
		stderr:      &stderr,
		signals:     signals,
	}
	done := make(chan int, 1)
	go func() { done <- runShards(cfg) }()

	releaseFIFO := func() {
		if w, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_, _ = w.WriteString("x")
			_ = w.Close()
		}
	}
	t.Cleanup(releaseFIFO)

	// The fixture announces its hold before blocking on the FIFO, and it stays
	// blocked until the signal kills it; a runner that ignores the signal
	// cannot race through two quick shards to a green exit. The held test is
	// in the first shard, and the one-slot concurrency has the second shard
	// waiting when the signal arrives, so the interrupted run must not launch
	// it.
	runDone := false
	runRC := 0
	testwait.UntilSeen(t, "the held shard's readiness marker", func() (bool, string) {
		matches, _ := filepath.Glob(filepath.Join(holdDir, "held.*"))
		if len(matches) > 0 {
			return true, ""
		}
		select {
		case runRC = <-done:
			runDone = true
			return true, ""
		default:
			return false, "no held marker"
		}
	})
	if runDone {
		t.Fatalf("run exited %d before the shard reached the hold FIFO\nstdout:\n%s\nstderr:\n%s", runRC, &stdout, &stderr)
	}

	signals <- fakeSignal{}
	var rc int
	select {
	case rc = <-done:
	case <-time.After(testwait.Budget(t)):
		releaseFIFO()
		select {
		case rc = <-done:
			t.Fatalf("rc = %d, want 143 after a non-syscall signal; the signal was ignored until the held shard was released\nstdout:\n%s\nstderr:\n%s", rc, &stdout, &stderr)
		case <-time.After(10 * time.Second):
			t.Fatalf("run neither stopped for a non-syscall signal nor exited after the held shard was released\nstdout:\n%s\nstderr:\n%s", &stdout, &stderr)
		}
	}
	if rc != 143 {
		t.Fatalf("rc = %d, want 143 after a non-syscall signal\nstdout:\n%s\nstderr:\n%s", rc, &stdout, &stderr)
	}
	if !strings.Contains(stderr.String(), "interrupted by SIGTERM") {
		t.Fatalf("stderr missing 'interrupted by SIGTERM': %q", stderr.String())
	}
}

type fakeSignal struct{}

func (fakeSignal) String() string { return "FAKE" }
func (fakeSignal) Signal()        {}

// TestTopLevelSkipMatchesGoSkipSemantics pins topLevelSkip to Go's own -skip
// matching: Go splits the pattern on '|' outside brackets and parentheses and
// compiles each alternative alone, so a flag group stays with its alternative.
// A pattern with a subtest level, or one Go would reject, is not applied.
func TestTopLevelSkipMatchesGoSkipSemantics(t *testing.T) {
	for _, tc := range []struct {
		pattern string
		ok      bool
		skipped map[string]bool
	}{
		{pattern: "^TestBeta$", ok: true, skipped: map[string]bool{"TestBeta": true, "TestBetaMax": false}},
		// (?i) scopes to its own alternative: Go runs TestBeta here.
		{pattern: "(?i)testalpha|testbeta", ok: true, skipped: map[string]bool{"TestAlpha": true, "TestBeta": false, "testbeta": true}},
		// The gate's composed shape: a group, then an alternative group.
		{pattern: "(Seq|Fuzz)|(^TestHub$)", ok: true, skipped: map[string]bool{"TestSeqX": true, "TestHub": true, "TestHubby": false}},
		// '|' inside a bracket is a literal, not a split.
		{pattern: "Test[|]Pipe", ok: true, skipped: map[string]bool{"Test|Pipe": true, "TestPipe": false}},
		{pattern: "TestGamma/never", ok: false},
		// Go splits off "[]", which does not compile, and refuses the run.
		{pattern: "[]|]", ok: false},
		{pattern: "", ok: false},
	} {
		skip, ok := topLevelSkip(tc.pattern)
		if ok != tc.ok {
			t.Fatalf("topLevelSkip(%q) ok = %v, want %v", tc.pattern, ok, tc.ok)
		}
		for name, want := range tc.skipped {
			if got := skip(name); got != want {
				t.Errorf("topLevelSkip(%q) skips %s = %v, want %v", tc.pattern, name, got, want)
			}
		}
	}
}

func TestRunShardCommandFailures(t *testing.T) {
	tests := []struct {
		name     string
		noSurvey bool
		pkgDir   func(*testing.T) string
		check    func(*testing.T, int, *bytes.Buffer, *bytes.Buffer)
	}{
		{
			name:   "build failure prints build log",
			pkgDir: brokenModuleDir,
			check: func(t *testing.T, rc int, stdout, stderr *bytes.Buffer) {
				if rc != 1 {
					t.Fatalf("build failure rc = %d, want 1\nstdout:\n%s\nstderr:\n%s", rc, stdout, stderr)
				}
				if !strings.Contains(stdout.String(), "agent-shards: build failed") {
					t.Fatalf("build failure stdout missing 'build failed':\n%s", stdout)
				}
			},
		},
		{
			name:     "no tests found",
			noSurvey: true,
			pkgDir:   emptyModuleDir,
			check: func(t *testing.T, rc int, stdout, stderr *bytes.Buffer) {
				if rc != 1 {
					t.Fatalf("no tests rc = %d, want 1\nstdout:\n%s\nstderr:\n%s", rc, stdout, stderr)
				}
				if stderr.Len() == 0 {
					t.Fatal("refusing to shard nothing left no diagnostic on stderr")
				}
				if got := verdictShards(t, stdout.String(), "PASS"); len(got) != 0 {
					t.Fatalf("an empty test set still ran shards %v:\n%s", got, stdout)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateToolchainEnv(t)
			t.Setenv("TMPDIR", t.TempDir())
			t.Setenv("GOWORK", "off")
			var stdout, stderr bytes.Buffer
			cfg := shardsConfig{
				label: "agent", envPrefix: "AGENT", pkgDir: tt.pkgDir(t),
				count: 2, parallel: 1, noSurvey: tt.noSurvey,
				cacheDir: filepath.Join(t.TempDir(), "cache"),
				stdout:   &stdout, stderr: &stderr,
			}
			tt.check(t, runShards(cfg), &stdout, &stderr)
		})
	}
}

func brokenModuleDir(t *testing.T) string {
	t.Helper()
	brokenDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(brokenDir, "go.mod"), []byte("module broken\n\ngo 1.23\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(brokenDir, "broken_test.go"), []byte("package broken\n\nfunc TestBroken(t *testing.T) {\n\tx := undefinedVar\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return brokenDir
}

func emptyModuleDir(t *testing.T) string {
	t.Helper()
	emptyDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(emptyDir, "go.mod"), []byte("module empty\n\ngo 1.23\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(emptyDir, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return emptyDir
}

func TestShardChildErrorCases(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T, cfg *shardsConfig, in *interrupter) error
	}{
		{
			name: "runToLog create error",
			run: func(t *testing.T, cfg *shardsConfig, in *interrupter) error {
				// Use a path under a file (not a directory) so Create fails.
				conflict := filepath.Join(t.TempDir(), "file")
				if err := os.WriteFile(conflict, []byte("x"), 0o644); err != nil {
					t.Fatal(err)
				}
				return cfg.runToLog(in, filepath.Join(conflict, "sub", "log"), ".", "true")
			},
		},
		{
			name: "captureChild start error",
			run: func(t *testing.T, cfg *shardsConfig, in *interrupter) error {
				_, err := cfg.captureChild(in, ".", "/nonexistent/binary/that/does/not/exist")
				return err
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := shardsConfig{}
			in := &interrupter{}
			if err := tt.run(t, &cfg, in); err == nil {
				t.Fatalf("%s should error", tt.name)
			}
		})
	}
}
