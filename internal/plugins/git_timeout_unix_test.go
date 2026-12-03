//go:build unix

package plugins

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestGit_BoundsCallsWithoutADeadline pins the default bound every git
// invocation carries: a stalled fetch under a context that has no deadline of
// its own still returns, so a marketplace fetch cannot hang its caller
// forever. The fake git parks until it is terminated.
func TestGit_BoundsCallsWithoutADeadline(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\n" +
		"trap 'exit 143' TERM\n" +
		"n=0\n" +
		"while [ $n -lt 100 ]; do sleep 0.1; n=$((n + 1)); done\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	previousTimeout := gitCommandTimeout
	gitCommandTimeout = 200 * time.Millisecond
	t.Cleanup(func() { gitCommandTimeout = previousTimeout })

	for _, tc := range []struct {
		name string
		run  func(context.Context) error
	}{
		{"git", func(ctx context.Context) error {
			_, err := git(ctx, "", "fetch")
			return err
		}},
		{"gitStdout", func(ctx context.Context) error {
			_, err := gitStdoutImpl(ctx, "", "fetch")
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			done := make(chan error, 1)
			go func() { done <- tc.run(context.Background()) }()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("a stalled git invocation returned nil")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("a git invocation under a context with no deadline never returned")
			}
		})
	}
}
