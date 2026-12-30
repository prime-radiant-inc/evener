package execenv

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func gitInit(t *testing.T, dir string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	cmd := exec.Command("git", "init", "-q", dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
}

// TestGitRootOrEmptyMemoizedPerEnv proves the per-environment cache: a second
// lookup returns the first result without re-resolving (so it survives the .git
// dir being removed under it), while a fresh environment re-resolves and sees
// the repo is gone.
func TestGitRootOrEmptyMemoizedPerEnv(t *testing.T) {
	dir := t.TempDir()
	gitInit(t, dir)
	// EvalSymlinks the dir so the expected root matches GitRootOrEmpty's own
	// symlink resolution (macOS /var -> /private/var, /tmp on some systems).
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}

	env := NewLocalExecutionEnvironment(dir)
	root := GitRootOrEmpty(env, dir)
	if root != resolved {
		t.Fatalf("git root = %q, want %q", root, resolved)
	}

	// Remove the repo. An uncached lookup would now return "".
	if err := os.RemoveAll(filepath.Join(dir, ".git")); err != nil {
		t.Fatalf("remove .git: %v", err)
	}

	if got := GitRootOrEmpty(env, dir); got != root {
		t.Fatalf("cached lookup after .git removal = %q, want cached %q", got, root)
	}
	fresh := NewLocalExecutionEnvironment(dir)
	if got := GitRootOrEmpty(fresh, dir); got != "" {
		t.Fatalf("fresh env after .git removal = %q, want empty (re-resolved)", got)
	}
}

// TestGitRootOrEmptyCacheKeyedByCwd proves distinct working dirs do not collide
// in the cache.
func TestGitRootOrEmptyCacheKeyedByCwd(t *testing.T) {
	repo := t.TempDir()
	gitInit(t, repo)
	resolvedRepo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	nonRepo := t.TempDir() // separate temp dir, not a repo

	env := NewLocalExecutionEnvironment(repo)
	if got := GitRootOrEmpty(env, repo); got != resolvedRepo {
		t.Fatalf("repo cwd = %q, want %q", got, resolvedRepo)
	}
	if got := GitRootOrEmpty(env, nonRepo); got != "" {
		t.Fatalf("non-repo cwd = %q, want empty (distinct cache key)", got)
	}
	// Repo lookup is unaffected by the non-repo lookup.
	if got := GitRootOrEmpty(env, repo); got != resolvedRepo {
		t.Fatalf("repo cwd after non-repo lookup = %q, want %q", got, resolvedRepo)
	}
}

func TestGitRootOrEmptyLocalNonRepoDoesNotForkGit(t *testing.T) {
	nonRepo := t.TempDir()
	shimDir, count := gitCountingShim(t, "/should/not/be/used")
	t.Setenv("PATH", shimDir)

	if got := GitRootOrEmpty(NewLocalExecutionEnvironment(nonRepo), nonRepo); got != "" {
		t.Fatalf("non-repo cwd = %q, want empty", got)
	}
	if n := count(); n != 0 {
		t.Fatalf("GitRootOrEmpty forked git %d times for a local non-repo, want 0", n)
	}
}

// gitRootProbeRuntime stands in for the `git rev-parse --show-toplevel` fork
// gitRootUncached falls back to. Wait holds briefly before answering, so a call
// whose context is already cancelled resolves that way deterministically rather
// than racing an instantly-finished command; Terminate releases it the way a
// SIGTERM'd git would end.
type gitRootProbeRuntime struct {
	inertCommandRuntime
	stdout     string
	waitErr    error
	config     commandRuntimeConfig
	terminated chan struct{}
	once       sync.Once
}

func (c *gitRootProbeRuntime) Configure(cfg commandRuntimeConfig) { c.config = cfg }
func (c *gitRootProbeRuntime) ExitCode(err error) (int, bool) {
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return exitErr.ExitCode(), true
	}
	return 0, false
}
func (c *gitRootProbeRuntime) Terminate() { c.once.Do(func() { close(c.terminated) }) }
func (c *gitRootProbeRuntime) Kill()      { c.Terminate() }

func (c *gitRootProbeRuntime) Wait() error {
	select {
	case <-c.terminated:
		return errors.New("git terminated before it answered")
	case <-time.After(50 * time.Millisecond):
	}
	if c.waitErr != nil {
		return c.waitErr
	}
	if c.config.Stdout != nil {
		_, _ = c.config.Stdout.Write([]byte(c.stdout))
	}
	return nil
}

// gitRootProbeFactory hands out a fresh probe per command, counting the forks
// so a test can tell a memoized answer from a re-resolved one.
type gitRootProbeFactory struct {
	stdout  string
	waitErr error
	forks   *int
}

func (f gitRootProbeFactory) new() commandRuntime {
	*f.forks++
	return &gitRootProbeRuntime{stdout: f.stdout, waitErr: f.waitErr, terminated: make(chan struct{})}
}

func (f gitRootProbeFactory) Shell(string) commandRuntime           { return f.new() }
func (f gitRootProbeFactory) Argv(string, ...string) commandRuntime { return f.new() }

// gitRootFallbackEnv builds an environment whose cwd defeats the structural
// resolution — a ".git" that is neither a directory nor a parseable gitdir
// pointer — so GitRootOrEmptyContext has to fall back to forking git, which the
// probe factory answers.
func gitRootFallbackEnv(t *testing.T) (env *LocalExecutionEnvironment, root string, forks *int) {
	t.Helper()
	root = t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".git"), []byte("neither a directory nor a gitdir pointer\n"), 0o644); err != nil {
		t.Fatalf("write .git: %v", err)
	}
	forks = new(int)
	env = NewLocalExecutionEnvironment(root)
	env.EnvPolicy = EnvPolicyNone
	env.commandFactory = gitRootProbeFactory{stdout: root + "\n", forks: forks}
	return env, root, forks
}

// A git-root resolution that never got an answer — its context was cancelled,
// git could not be run, the fork timed out — says nothing about the directory.
// Memoizing it makes the environment believe that directory is not a git
// repository for the rest of its life, and the environment outlives the request
// whose cancellation caused it. Only a definitive answer may be cached.
func TestGitRootOrEmptyContext_TransientFailureIsNotMemoized(t *testing.T) {
	env, root, forks := gitRootFallbackEnv(t)

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if got := GitRootOrEmptyContext(cancelled, env, root); got != "" {
		t.Fatalf("cancelled resolution = %q, want empty", got)
	}
	if *forks != 1 {
		t.Fatalf("cancelled resolution forked %d times, want 1", *forks)
	}

	got := GitRootOrEmptyContext(context.Background(), env, root)

	want, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	if got != want {
		t.Errorf("resolution after a cancelled one = %q, want %q: the cancelled call memoized its non-answer", got, want)
	}
	if *forks != 2 {
		t.Errorf("resolutions forked %d times, want 2: the second call took a cached non-answer instead of re-resolving", *forks)
	}
}

// The other half of the contract: a definitive answer IS memoized, so the
// fix above does not turn every resolution into a fork.
func TestGitRootOrEmptyContext_DefinitiveAnswerIsMemoized(t *testing.T) {
	env, root, forks := gitRootFallbackEnv(t)

	first := GitRootOrEmptyContext(context.Background(), env, root)
	second := GitRootOrEmptyContext(context.Background(), env, root)

	if first == "" || first != second {
		t.Fatalf("resolutions = %q then %q, want the same non-empty root", first, second)
	}
	if *forks != 1 {
		t.Errorf("resolutions forked %d times, want 1: the definitive answer was not memoized", *forks)
	}
}

// realExitError is a genuine *exec.ExitError from a process that ran and chose a
// non-zero status — what the command runtime hands back when git itself says
// "not a repository" (exit 128). It cannot be built by hand: it carries an
// os.ProcessState only a real wait produces, and telling it apart from a
// synthesized error is exactly what the classification under test does.
func realExitError(t *testing.T) error {
	t.Helper()
	err := exec.Command("sh", "-c", "exit 128").Run()
	if _, ok := errors.AsType[*exec.ExitError](err); !ok {
		t.Fatalf("sh -c 'exit 128' = %v, want an *exec.ExitError", err)
	}
	return err
}

// Git's own "not a repository" is a verdict about the directory, and a stable
// one — but the runner reports it as the process's non-zero exit, which is an
// error VALUE. A resolver that reads "error" as "no answer" therefore re-forks
// git on every resolution of a directory whose answer can never change. The
// classification has to be by error type, not by error presence.
func TestGitRootOrEmptyContext_GitsOwnVerdictIsMemoized(t *testing.T) {
	env, root, forks := gitRootFallbackEnv(t)
	env.commandFactory = gitRootProbeFactory{waitErr: realExitError(t), forks: forks}

	first := GitRootOrEmptyContext(context.Background(), env, root)
	second := GitRootOrEmptyContext(context.Background(), env, root)

	if first != "" || second != "" {
		t.Fatalf("resolutions = %q then %q, want empty for a directory git refuses", first, second)
	}
	if *forks != 1 {
		t.Errorf("resolutions forked git %d times, want 1: git's own verdict was read as no answer and never memoized", *forks)
	}
}
