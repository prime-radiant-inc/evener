//go:build linux || darwin

package execenv

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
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

// TestUnsandboxedGrepTimesOutWhenWalkStalls covers both off-sandbox native
// walk routes (grepTakesNativeArm with rg installed, and the rg-absent
// fallback) on a re-rooted child environment, pinning WithWorkingDirectory
// preserving grepTimeout as well. Not parallel: swaps grepWalk and pseudoFsRoots.
func TestUnsandboxedGrepTimesOutWhenWalkStalls(t *testing.T) {
	root := realTempDir(t)
	if err := os.WriteFile(filepath.Join(root, "match.txt"), []byte("needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	walk := grepWalk
	t.Cleanup(func() { grepWalk = walk })

	for _, tc := range []struct {
		name       string
		pseudoRoot bool
		hasRg      bool
	}{
		{name: "rg absent fallback"},
		{name: "pseudo-root native route with rg installed", pseudoRoot: true, hasRg: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.pseudoRoot {
				stubPseudoFsRoots(t, root)
			}
			parent := NewLocalExecutionEnvironment(filepath.Dir(root))
			if tc.hasRg {
				parent.lookPath = func(string) (string, error) { return "/fixture/rg", nil }
			} else {
				parent.lookPath = func(string) (string, error) { return "", errors.New("rg unavailable") }
			}
			budget := 25 * time.Millisecond
			parent.grepTimeout = &budget
			env := parent.WithWorkingDirectory(root)
			t.Cleanup(env.Cleanup)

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
		})
	}
}

// TestConfinedGrepTimesOutWhenWalkStalls covers GrepConfinedFiles (backing
// memory_search) under the production confined 10s grep budget. Not parallel:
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
// when ripgrep finishes within the grep budget and a best-effort post-search
// disclosure step (either rg --files oversize counting or the native exclusion
// walk) exceeds the remaining shared budget, Grep preserves its completed
// search result with the timed-out disclosure omitted while caller cancellation
// still returns context.Canceled. Not parallel: swaps grepWalk.
func TestRipgrepDisclosureGrepTimesOutWithoutFailingCompletedSearch(t *testing.T) {
	root := realTempDir(t)
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("ignored.txt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "ignored.txt"), []byte("needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	matchPath := filepath.Join(root, "match.txt")
	if err := os.WriteFile(matchPath, []byte("needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oversizedPath := filepath.Join(root, "oversized.txt")
	oversizedFile, err := os.Create(oversizedPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := oversizedFile.Truncate(int64(grepMaxFileBytes) + 1); err != nil {
		_ = oversizedFile.Close()
		t.Fatal(err)
	}
	if err := oversizedFile.Close(); err != nil {
		t.Fatal(err)
	}

	budget := 25 * time.Millisecond
	stepDelay := 15 * time.Millisecond

	walk := grepWalk
	t.Cleanup(func() { grepWalk = walk })

	for _, tc := range []struct {
		name         string
		exitCode     int
		searchStdout string
		filesDelay   time.Duration
		filesStdout  string
		walkDelay    time.Duration
		wantOut      string
	}{
		{
			name:         "matches preserved when rg --files exceeds remaining budget",
			exitCode:     0,
			searchStdout: matchPath + "\x00",
			filesDelay:   stepDelay,
			filesStdout:  oversizedPath + "\x00",
			wantOut:      "match.txt",
		},
		{
			name:        "empty result preserved when rg --files exceeds remaining budget",
			exitCode:    1,
			filesDelay:  stepDelay,
			filesStdout: oversizedPath + "\x00",
			wantOut:     "",
		},
		{
			name:      "empty result preserved when exclusion walk exceeds remaining budget",
			exitCode:  1,
			walkDelay: stepDelay,
			wantOut:   "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := NewLocalExecutionEnvironment(root)
			env.EnvPolicy = EnvPolicyNone
			env.lookPath = func(string) (string, error) { return "/fixture/rg", nil }
			env.commandFactory = &scriptedExitRuntime{
				code:         tc.exitCode,
				delay:        stepDelay,
				searchStdout: tc.searchStdout,
				filesDelay:   tc.filesDelay,
				filesStdout:  tc.filesStdout,
			}
			env.grepTimeout = &budget
			t.Cleanup(env.Cleanup)

			synctest.Test(t, func(t *testing.T) {
				grepWalk = func(fsys fs.FS, name string, fn fs.WalkDirFunc) error {
					if tc.walkDelay > 0 {
						time.Sleep(tc.walkDelay)
					}
					return walk(fsys, name, fn)
				}

				out, err := env.Grep(context.Background(), "needle", root, "", false, 100, "files_with_matches")
				if err != nil || out != tc.wantOut {
					t.Fatalf("Grep = (%q, %v), want (%q, nil) with timed-out disclosure omitted", out, err, tc.wantOut)
				}

				assertCanceledSearch(t, func(ctx context.Context) error {
					_, err := env.Grep(ctx, "needle", root, "", false, 100, "files_with_matches")
					return err
				})
			})
		})
	}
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
	code         int
	delay        time.Duration
	earlyStdout  string
	lateStdout   string
	searchStdout string
	waitErr      error
	filesDelay   time.Duration
	filesStdout  string
	terminated   chan struct{}
	stopOnce     sync.Once
}

func (r *scriptedExitRuntime) Shell(string) commandRuntime {
	return &scriptedExitRuntime{code: r.code, delay: r.delay, terminated: make(chan struct{})}
}

func (r *scriptedExitRuntime) Argv(_ string, args ...string) commandRuntime {
	if slices.Contains(args, "--files") {
		return &scriptedExitRuntime{
			delay:        r.filesDelay,
			searchStdout: r.filesStdout,
			waitErr:      r.waitErr,
			terminated:   make(chan struct{}),
		}
	}
	return &scriptedExitRuntime{
		code:         r.code,
		delay:        r.delay,
		earlyStdout:  r.earlyStdout,
		lateStdout:   r.lateStdout,
		searchStdout: r.searchStdout,
		waitErr:      r.waitErr,
		terminated:   make(chan struct{}),
	}
}

func (r *scriptedExitRuntime) Terminate() {
	r.terminateCalls++
	r.stopOnce.Do(func() { close(r.terminated) })
}

func (r *scriptedExitRuntime) Kill() {
	r.killCalls++
	r.Terminate()
}

func (r *scriptedExitRuntime) Wait() error {
	r.waitCalls++
	if r.earlyStdout != "" && r.config.Stdout != nil {
		_, _ = r.config.Stdout.Write([]byte(r.earlyStdout))
	}
	if r.delay > 0 {
		select {
		case <-time.After(r.delay):
		case <-r.terminated:
			if r.lateStdout != "" && r.config.Stdout != nil {
				_, _ = r.config.Stdout.Write([]byte(r.lateStdout))
			}
			return scriptedExitError(143)
		}
	}
	if r.waitErr != nil {
		return r.waitErr
	}
	if r.searchStdout != "" && r.config.Stdout != nil {
		_, _ = r.config.Stdout.Write([]byte(r.searchStdout))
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
