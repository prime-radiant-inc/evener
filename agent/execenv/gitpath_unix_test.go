//go:build unix

package execenv

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"
)

// An ancestor this process cannot stat says nothing about whether a .git is
// there. Reading the stat error as "no .git anywhere" and memoizing it makes
// the environment call the directory non-git for the rest of its life. Only
// ErrNotExist is an absence.
func TestUnreadableAncestorIsNotMemoized(t *testing.T) {
	cases := []struct {
		name    string
		resolve func(env ExecutionEnvironment, dir string) string
	}{
		{
			name: "worktree root resolver",
			resolve: func(env ExecutionEnvironment, dir string) string {
				return GitRootOrEmptyContext(context.Background(), env, dir)
			},
		},
		{
			name:    "main root resolver",
			resolve: ResolveMainRepoRoot,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if os.Geteuid() == 0 {
				t.Skip("root ignores directory permissions, so the stat cannot be made to fail")
			}
			base := t.TempDir()
			repo := filepath.Join(base, "repo")
			if err := os.MkdirAll(repo, 0o755); err != nil {
				t.Fatalf("mkdir repo: %v", err)
			}
			if err := os.Chmod(repo, 0o000); err != nil {
				t.Fatalf("chmod repo: %v", err)
			}
			t.Cleanup(func() { _ = os.Chmod(repo, 0o755) })
			env := NewLocalExecutionEnvironment(base)

			if got := tc.resolve(env, repo); got != "" {
				t.Fatalf("resolution under an unreadable ancestor = %q, want empty", got)
			}

			if err := os.Chmod(repo, 0o755); err != nil {
				t.Fatalf("restore repo mode: %v", err)
			}
			if err := os.Mkdir(filepath.Join(repo, ".git"), 0o755); err != nil {
				t.Fatalf("mkdir .git: %v", err)
			}

			got := tc.resolve(env, repo)
			want, err := filepath.EvalSymlinks(repo)
			if err != nil {
				t.Fatalf("EvalSymlinks: %v", err)
			}
			if got != want {
				t.Errorf("resolution once the ancestor became readable = %q, want %q: the stat error was memoized as an absence", got, want)
			}
		})
	}
}

// gitPointerStallTripwire bounds the fresh resolution. A regular pointer resolves
// in microseconds, so anything near this is the blocked open the finding names.
const gitPointerStallTripwire = 10 * time.Second

// TestFreshGitRootDoesNotBlockOnAFIFOPointer pins that the FRESH structural
// lookup cannot hang on a .git entry that is not a regular file.
//
// Child construction asks for the root uncached, deliberately: a session
// launched before `git init` must still find the repository a child would see.
// That freshness is what makes the read unsafe — the parent's probe is bounded
// and can give up, but the child's lookup is synchronous and runs before any
// subprocess timeout, so a FIFO at ".git" holds delegate creation open past
// Stop. The capped reader opens non-blocking and admits only a regular file, so
// the pointer answers "unreadable", which the caller records as unresolved
// rather than as the absence of a repository.
func TestFreshGitRootDoesNotBlockOnAFIFOPointer(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	fifoPath := filepath.Join(dir, ".git")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Skipf("named pipes unavailable here: %v", err)
	}

	// A readerless FIFO is the stall: a blocking open of the read end waits for
	// a writer that never comes. Because the resolution carries no context,
	// a failing implementation parks a goroutine for good, so the tripwire
	// attaches a writer to release it and let the binary exit cleanly instead
	// of hanging the whole package after the assertion already failed.
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			if f, err := os.OpenFile(fifoPath, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
				_ = f.Close()
			}
		})
	}

	resolved := make(chan struct{})
	go func() {
		_, _ = GitRootOrEmptyFreshDefinitive(NewLocalExecutionEnvironment(dir), dir)
		close(resolved)
	}()
	select {
	case <-resolved:
		release()
	case <-time.After(gitPointerStallTripwire):
		release()
		t.Fatal("the fresh git-root lookup blocked on a FIFO .git entry, which would hold child construction open past Stop")
	}
}
