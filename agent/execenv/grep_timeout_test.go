//go:build linux || darwin

package execenv

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent/sandbox"
)

// TestSandboxedGrepTimesOutWhenWalkStalls holds the sandboxed native walk
// stalled past the configured grep budget with a live caller context, so the
// search's own bound must stop it. Not parallel: swaps secureBrowseWalkDir.
func TestSandboxedGrepTimesOutWhenWalkStalls(t *testing.T) {
	root := realTempDir(t)
	if err := os.WriteFile(filepath.Join(root, "match.txt"), []byte("needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	env := NewLocalExecutionEnvironment(root)
	env.Sandbox = resolvePolicy(t, sandbox.ModeRestricted, filepath.Dir(root), root)
	t.Cleanup(env.Cleanup)
	budget := 25 * time.Millisecond
	env.grepTimeout = &budget

	walk := secureBrowseWalkDir
	t.Cleanup(func() { secureBrowseWalkDir = walk })

	synctest.Test(t, func(t *testing.T) {
		secureBrowseWalkDir = func(fsys fs.FS, name string, fn fs.WalkDirFunc) error {
			time.Sleep(4 * budget)
			return walk(fsys, name, fn)
		}

		assertWalkTimesOutAndHonorsCancel(t, func(ctx context.Context) error {
			_, err := env.Grep(ctx, "needle", root, "", false, 100, "files_with_matches")
			return err
		})
	})
}

// TestUnsandboxedGrepTimesOutWhenWalkStalls covers the off-sandbox native
// fallback arm on a re-rooted child environment, pinning both the fallback walk
// bound and WithWorkingDirectory preserving grepTimeout. Not parallel: swaps grepWalk.
func TestUnsandboxedGrepTimesOutWhenWalkStalls(t *testing.T) {
	root := realTempDir(t)
	if err := os.WriteFile(filepath.Join(root, "match.txt"), []byte("needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	parent := NewLocalExecutionEnvironment(filepath.Dir(root))
	parent.lookPath = func(string) (string, error) { return "", errors.New("rg unavailable") }
	budget := 25 * time.Millisecond
	parent.grepTimeout = &budget
	env := parent.WithWorkingDirectory(root)
	t.Cleanup(env.Cleanup)

	walk := grepWalk
	t.Cleanup(func() { grepWalk = walk })

	synctest.Test(t, func(t *testing.T) {
		grepWalk = func(fsys fs.FS, name string, fn fs.WalkDirFunc) error {
			time.Sleep(4 * budget)
			return walk(fsys, name, fn)
		}

		assertWalkTimesOutAndHonorsCancel(t, func(ctx context.Context) error {
			_, err := env.Grep(ctx, "needle", root, "", false, 100, "files_with_matches")
			return err
		})
	})
}

// TestConfinedGrepTimesOutWhenWalkStalls covers GrepConfinedFiles (backing
// memory_search) under the production default 10s grep budget. Not parallel:
// swaps secureBrowseWalkDir.
func TestConfinedGrepTimesOutWhenWalkStalls(t *testing.T) {
	env, err := NewConfinedFileEnvironment(realTempDir(t), "memory/personal")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(env.Cleanup)
	if _, err := env.WriteFile("notes.md", "needle\n"); err != nil {
		t.Fatal(err)
	}

	walk := secureBrowseWalkDir
	t.Cleanup(func() { secureBrowseWalkDir = walk })

	synctest.Test(t, func(t *testing.T) {
		secureBrowseWalkDir = func(fsys fs.FS, name string, fn fs.WalkDirFunc) error {
			time.Sleep(11 * time.Second)
			return walk(fsys, name, fn)
		}

		assertWalkTimesOutAndHonorsCancel(t, func(ctx context.Context) error {
			_, err := env.GrepConfinedFiles(ctx, "needle", ".", "", false, 100, "files_with_matches", 0, nil)
			return err
		})
	})
}

// TestRipgrepDisclosureGrepTimesOutWithoutFailingCompletedSearch verifies that
// when ripgrep finishes with no matches (exit 1) and the best-effort exclusion
// walk stalls past the grep budget, the search stops walking and returns its
// completed empty result rather than failing, while caller cancellation still
// returns context.Canceled. Not parallel: swaps grepWalk.
func TestRipgrepDisclosureGrepTimesOutWithoutFailingCompletedSearch(t *testing.T) {
	root := realTempDir(t)
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("ignored.txt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "ignored.txt"), []byte("needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	env := NewLocalExecutionEnvironment(root)
	env.EnvPolicy = EnvPolicyNone
	env.lookPath = func(string) (string, error) { return "/fixture/rg", nil }
	budget := 25 * time.Millisecond
	stepDelay := 15 * time.Millisecond
	env.commandFactory = &scriptedExitRuntime{code: 1, delay: stepDelay}
	env.grepTimeout = &budget
	t.Cleanup(env.Cleanup)

	walk := grepWalk
	t.Cleanup(func() { grepWalk = walk })

	synctest.Test(t, func(t *testing.T) {
		grepWalk = func(fsys fs.FS, name string, fn fs.WalkDirFunc) error {
			time.Sleep(stepDelay)
			return walk(fsys, name, fn)
		}

		out, err := env.Grep(context.Background(), "needle", root, "", false, 100, "files_with_matches")
		if err != nil || out != "" {
			t.Fatalf("Grep = (%q, %v), want empty result with timed-out disclosure note omitted", out, err)
		}

		assertCanceledSearch(t, func(ctx context.Context) error {
			_, err := env.Grep(ctx, "needle", root, "", false, 100, "files_with_matches")
			return err
		})
	})
}

func assertWalkTimesOutAndHonorsCancel(t *testing.T, search func(context.Context) error) {
	t.Helper()
	if err := search(context.Background()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("search error = %v, want context.DeadlineExceeded", err)
	}
	assertCanceledSearch(t, search)
}

func assertCanceledSearch(t *testing.T, search func(context.Context) error) {
	t.Helper()
	// A canceled caller context still reports context.Canceled, never the
	// internal search deadline.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := search(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("search error = %v, want context.Canceled", err)
	}
}

type scriptedExitError int

func (scriptedExitError) Error() string { return "exit status" }

type scriptedExitRuntime struct {
	scriptedCommandRuntime
	code  int
	delay time.Duration
}

func (r *scriptedExitRuntime) Shell(string) commandRuntime {
	return &scriptedExitRuntime{code: r.code, delay: r.delay}
}

func (r *scriptedExitRuntime) Argv(_ string, args ...string) commandRuntime {
	delay := r.delay
	if slices.Contains(args, "--files") {
		delay = 0
	}
	return &scriptedExitRuntime{code: r.code, delay: delay}
}

func (r *scriptedExitRuntime) Wait() error {
	r.waitCalls++
	if r.delay > 0 {
		time.Sleep(r.delay)
	}
	if r.code == 0 {
		return nil
	}
	return scriptedExitError(r.code)
}

func (r *scriptedExitRuntime) ExitCode(err error) (int, bool) {
	if code, ok := errors.AsType[scriptedExitError](err); ok {
		return int(code), true
	}
	return 0, false
}
