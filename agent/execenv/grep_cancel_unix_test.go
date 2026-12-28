//go:build linux || darwin

package execenv

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/internal/testwait"
)

// Not parallel: it stubs the package-wide secureBrowseWalkDir walker.
func TestGrepStopsWhenContextIsCanceled(t *testing.T) {
	root := realTempDir(t)
	if err := os.MkdirAll(filepath.Join(root, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "nested", "match.txt"), []byte("needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	env := NewLocalExecutionEnvironment(root)
	env.Sandbox = resolvePolicy(t, sandbox.ModeRestricted, filepath.Dir(root), root)
	t.Cleanup(env.Cleanup)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	walk := secureBrowseWalkDir
	secureBrowseWalkDir = func(fsys fs.FS, name string, fn fs.WalkDirFunc) error {
		return walk(fsys, name, func(path string, entry fs.DirEntry, err error) error {
			if path == "." {
				cancel()
			}
			return fn(path, entry, err)
		})
	}
	t.Cleanup(func() { secureBrowseWalkDir = walk })

	_, err := env.Grep(ctx, "needle", root, "", false, 100, "files_with_matches")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Grep error = %v, want context.Canceled", err)
	}
}

// Not parallel: it stubs the package-wide grepWalk walker.
func TestUnsandboxedGrepStopsWhenContextIsCanceled(t *testing.T) {
	root := realTempDir(t)
	if err := os.WriteFile(filepath.Join(root, "match.txt"), []byte("needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	env := NewLocalExecutionEnvironment(root)
	env.lookPath = func(string) (string, error) { return "", errors.New("rg unavailable") }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	walk := grepWalk
	grepWalk = func(fsys fs.FS, name string, fn fs.WalkDirFunc) error {
		return walk(fsys, name, func(path string, entry fs.DirEntry, err error) error {
			if path == "." {
				cancel()
			}
			return fn(path, entry, err)
		})
	}
	t.Cleanup(func() { grepWalk = walk })

	_, err := env.Grep(ctx, "needle", root, "", false, 100, "files_with_matches")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Grep error = %v, want context.Canceled", err)
	}
}

// A search cancelled while ripgrep runs reports the cancellation and no text, so
// the result cannot read as "no matches".
func TestGrepRipgrepStopsWhenContextIsCanceled(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"content", "files_with_matches"} {
		t.Run(mode, func(t *testing.T) {
			root := realTempDir(t)
			rg := filepath.Join(root, "rg")
			if err := os.WriteFile(rg, []byte("#!/bin/sh\n: > .rg-started\ntrap 'exit 130' TERM INT\nwhile :; do sleep 1; done\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			env := NewLocalExecutionEnvironment(root)
			env.lookPath = func(string) (string, error) { return rg, nil }
			t.Cleanup(env.Cleanup)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var got string
			done := make(chan error, 1)
			go func() {
				var err error
				got, err = env.Grep(ctx, "needle", root, "", false, 100, mode)
				done <- err
			}()
			testwait.Until(t, "ripgrep to start", func() bool {
				select {
				case err := <-done:
					t.Fatalf("ripgrep command exited before cancellation: %v", err)
				default:
				}
				_, err := os.Stat(filepath.Join(root, ".rg-started"))
				return err == nil
			})
			cancel()

			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) || got != "" {
					t.Fatalf("cancelled Grep = %q, %v, want no text and context.Canceled", got, err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("ripgrep Grep did not stop after context cancellation")
			}
		})
	}
}
