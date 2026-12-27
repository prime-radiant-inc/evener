package execenv

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/gittest"
)

// fakeExecEnv is a minimal, fully scripted ExecutionEnvironment: every
// ExecCommand call is answered by a caller-supplied function, and every
// filesystem/query method is an inert stub. It exists to reach gitpath.go's
// branches that need a specific ExecCommand response (empty stdout, a
// non-zero exit, or a git-common-dir that doesn't match a real repo's
// structural shape) that real git cannot be coaxed into producing on
// demand — the ExecutionEnvironment interface is exactly this package's own
// seam for that (real git is exercised everywhere else in this file via
// NewLocalExecutionEnvironment).
type fakeExecEnv struct {
	workDir string
	exec    func(ctx context.Context, command string, timeoutMS int, workingDir string, envVars map[string]string) (ExecResult, error)
	exists  func(path string) bool
}

func (f *fakeExecEnv) Initialize() error        { return nil }
func (f *fakeExecEnv) Cleanup()                 {}
func (f *fakeExecEnv) WorkingDirectory() string { return f.workDir }
func (f *fakeExecEnv) Platform() string         { return "test" }
func (f *fakeExecEnv) OSVersion() string        { return "test" }

func (f *fakeExecEnv) ReadFile(string, *int, *int) (string, error)           { return "", nil }
func (f *fakeExecEnv) WriteFile(string, string) (string, error)              { return "", nil }
func (f *fakeExecEnv) EditFile(string, string, string, bool) (string, error) { return "", nil }
func (f *fakeExecEnv) FileExists(path string) bool {
	if f.exists != nil {
		return f.exists(path)
	}
	return false
}
func (f *fakeExecEnv) Glob(context.Context, string, string, ...bool) ([]string, error) {
	return nil, nil
}
func (f *fakeExecEnv) Grep(_ context.Context, _ string, _ string, _ string, _ bool, _ int, _ string, _ ...int) (string, error) {
	return "", nil
}
func (f *fakeExecEnv) ListDirectory(string, int) ([]DirEntry, error) { return nil, nil }

func (f *fakeExecEnv) ExecCommand(ctx context.Context, command string, timeoutMS int, workingDir string, envVars map[string]string) (ExecResult, error) {
	return f.exec(ctx, command, timeoutMS, workingDir, envVars)
}

var _ ExecutionEnvironment = (*fakeExecEnv)(nil)

func evalSym(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q): %v", p, err)
	}
	return filepath.Clean(r)
}

// (a) A main checkout resolves to its own root.
func TestResolveMainRepoRoot_MainRepo(t *testing.T) {
	repo := t.TempDir()
	gitInit(t, repo)
	env := NewLocalExecutionEnvironment(repo)
	if got, want := ResolveMainRepoRoot(env, repo), evalSym(t, repo); got != want {
		t.Fatalf("main repo root = %q, want %q", got, want)
	}
}

// (b) A linked worktree resolves to the MAIN root, not the worktree dir.
func TestResolveMainRepoRoot_LinkedWorktree(t *testing.T) {
	main, wt := gittest.NewLinkedWorktree(t)
	env := NewLocalExecutionEnvironment(wt)
	got := ResolveMainRepoRoot(env, wt)
	if want := evalSym(t, main); got != want {
		t.Fatalf("worktree main root = %q, want main %q", got, want)
	}
	if got == evalSym(t, wt) {
		t.Fatalf("resolved to the worktree dir %q, want the main root", got)
	}
}

// (c) Launched in a repo subdirectory whose env RootDir is the subdir: the
// structural walk must use os (the env FS would reject reading ../.git).
func TestResolveMainRepoRoot_RepoSubdir(t *testing.T) {
	repo := t.TempDir()
	gitInit(t, repo)
	sub := filepath.Join(repo, "pkg", "inner")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	env := NewLocalExecutionEnvironment(sub) // RootDir is the subdir
	if got, want := ResolveMainRepoRoot(env, sub), evalSym(t, repo); got != want {
		t.Fatalf("subdir main root = %q, want %q", got, want)
	}
}

// (d) --git-common-dir absolute output (linked worktree) must not be mangled by
// joining it with cwd; relative output (main checkout) is joined with cwd.
func TestResolveMainRepoRoot_CommonDirAbsoluteHandling(t *testing.T) {
	if got := mainRootCandidateFromCommonDir("/wt/abc", "/main/.git"); got != "/main" {
		t.Fatalf("absolute common: candidate = %q, want /main", got)
	}
	if got := mainRootCandidateFromCommonDir("/wt/abc", "/main/.git"); strings.Contains(got, "/wt/abc") {
		t.Fatalf("absolute common was mangled with cwd: %q", got)
	}
	if got := mainRootCandidateFromCommonDir("/repo", ".git"); got != "/repo" {
		t.Fatalf("relative common: candidate = %q, want /repo", got)
	}
}

// (e) Inside a submodule's primary checkout, resolution recovers the submodule
// working-tree root via the sanity-check fallback; two submodules of one
// superproject get different roots.
func TestResolveMainRepoRoot_Submodule(t *testing.T) {
	base := t.TempDir()
	suba := filepath.Join(base, "suba")
	subb := filepath.Join(base, "subb")
	super := filepath.Join(base, "super")
	for _, s := range []string{suba, subb, super} {
		gittest.Run(t, base, "init", "-q", filepath.Base(s))
		gittest.Run(t, s, "commit", "-q", "--allow-empty", "-m", "seed")
	}
	gittest.Run(t, super, "submodule", "add", "-q", "../suba", "suba")
	gittest.Run(t, super, "submodule", "add", "-q", "../subb", "subb")

	subaWork := filepath.Join(super, "suba")
	subbWork := filepath.Join(super, "subb")

	gotA := ResolveMainRepoRoot(NewLocalExecutionEnvironment(subaWork), subaWork)
	if want := evalSym(t, subaWork); gotA != want {
		t.Fatalf("submodule A root = %q, want %q", gotA, want)
	}
	gotB := ResolveMainRepoRoot(NewLocalExecutionEnvironment(subbWork), subbWork)
	if want := evalSym(t, subbWork); gotB != want {
		t.Fatalf("submodule B root = %q, want %q", gotB, want)
	}
	if gotA == gotB {
		t.Fatalf("two submodules resolved to the same root %q", gotA)
	}
}

// newSubmodule builds a repository holding one submodule, sub, and returns both
// working trees.
func newSubmodule(t *testing.T) (super, sub string) {
	t.Helper()
	base := realTempDir(t)
	super = filepath.Join(base, "super")
	for _, name := range []string{"lib", "super"} {
		gittest.Run(t, base, "init", "-q", name)
		gittest.Run(t, filepath.Join(base, name), "commit", "-q", "--allow-empty", "-m", "seed")
	}
	gittest.Run(t, super, "submodule", "add", "-q", "../lib", "sub")
	return super, filepath.Join(super, "sub")
}

// A submodule's checkout root is accepted only when it holds the directory
// asked about. Real git reports core.worktree as the root wherever it points.
func TestResolveMainRepoRoot_SubmoduleRootHoldsWorkingDirectory(t *testing.T) {
	t.Parallel()
	super, sub := newSubmodule(t)
	other := filepath.Join(filepath.Dir(super), "other")
	if err := os.Mkdir(other, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, sub, "config", "core.worktree", other)
	if top := gittest.Run(t, sub, "rev-parse", "--show-toplevel"); top != other {
		t.Fatalf("git reports root %q, want %q for this layout", top, other)
	}
	if got := ResolveMainRepoRoot(NewLocalExecutionEnvironment(sub), sub); got != "" {
		t.Fatalf("root = %q, want none", got)
	}
}

// The root taken from a shared Git directory is accepted only when it holds the
// checkout. With the superproject's .git a symlink, real git reports a
// submodule's directory under the link's target, which has no checkout.
func TestResolveMainRepoRoot_SharedGitDirectoryRootHoldsCheckout(t *testing.T) {
	t.Parallel()
	super, sub := newSubmodule(t)
	// The recorded worktree is relative to the Git directory, which moves.
	gittest.Run(t, sub, "config", "core.worktree", sub)
	store := filepath.Join(filepath.Dir(super), "store")
	if err := os.Rename(filepath.Join(super, ".git"), store); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(store, filepath.Join(super, ".git")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, ".git"), []byte("gitdir: ../.git/modules/sub\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if common := gittest.Run(t, sub, "rev-parse", "--git-common-dir"); common != filepath.Join(store, "modules", "sub") {
		t.Fatalf("git reports common directory %q, want it under %q for this layout", common, store)
	}
	if got := ResolveMainRepoRoot(NewLocalExecutionEnvironment(sub), sub); got != "" {
		t.Fatalf("root = %q, want none", got)
	}
}

// (f) The structural path resolves a linked worktree with the git binary
// entirely absent from PATH.
func TestResolveMainRepoRoot_StructuralWithoutGit(t *testing.T) {
	main, wt := gittest.NewLinkedWorktree(t)
	wantMain := evalSym(t, main)
	// Hide git: PATH points at an empty dir. Setup above already used real git.
	t.Setenv("PATH", t.TempDir())
	if _, err := exec.LookPath("git"); err == nil {
		t.Skip("git still resolvable after PATH override; cannot prove no-git path")
	}
	env := NewLocalExecutionEnvironment(wt)
	if got := ResolveMainRepoRoot(env, wt); got != wantMain {
		t.Fatalf("structural (no git) main root = %q, want %q", got, wantMain)
	}
}

// (g) Not a repository resolves to "".
func TestResolveMainRepoRoot_NotARepo(t *testing.T) {
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	if got := ResolveMainRepoRoot(env, dir); got != "" {
		t.Fatalf("non-repo root = %q, want empty", got)
	}
}

// gitCountingShim installs a PATH-shimmed `git` that tallies each invocation
// and answers `rev-parse --show-toplevel` directly with toplevel, rather than
// forwarding to a second, real git process. GitRootOrEmpty races this shim
// against its own hardcoded 2s exec timeout (gitRootUncached); under heavy
// concurrent load from sibling packages' tests (this repo's agent package
// alone has 2000+ t.Parallel subtests) a shim that forks a real git on top of
// itself can occasionally lose that race purely on scheduling, independent of
// whether the caching logic under test is correct — confirmed by direct
// reproduction (a run that took just over 2s and recorded 0 forks instead of
// 1). Keeping the shim to a single, trivial process removes that extra hop
// without weakening the count assertions below (still exactly-once, still
// cache-verified) or touching the production timeout. Returns the shim dir
// and a counter reader.
func gitCountingShim(t *testing.T, toplevel string) (string, func() int) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	shimDir := t.TempDir()
	counter := filepath.Join(shimDir, "count.log")
	script := "#!/bin/sh\nprintf 'x' >> '" + counter + "'\nprintf '%s\\n' '" + toplevel + "'\n"
	if err := os.WriteFile(filepath.Join(shimDir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return shimDir, func() int {
		b, err := os.ReadFile(counter)
		if err != nil {
			return 0
		}
		return len(b)
	}
}

// Cache: for one cwd inside a linked worktree, GitRootOrEmpty (worktree root)
// and ResolveMainRepoRoot (main root) return different answers and each caches
// in its own slot. Both local roots resolve structurally, so the counting shim
// should not be invoked.
func TestResolveMainRepoRoot_SeparateCacheSlots(t *testing.T) {
	main, wt := gittest.NewLinkedWorktree(t)
	wantMain := evalSym(t, main)
	wantWt := evalSym(t, wt)

	shimDir, count := gitCountingShim(t, wantWt)
	t.Setenv("PATH", shimDir)

	env := NewLocalExecutionEnvironment(wt)

	r1 := ResolveMainRepoRoot(env, wt)
	if n := count(); n != 0 {
		t.Fatalf("ResolveMainRepoRoot forked git %d times, want 0 (structural)", n)
	}
	w1 := GitRootOrEmpty(env, wt)
	if n := count(); n != 0 {
		t.Fatalf("GitRootOrEmpty forked git %d times, want 0 (structural)", n)
	}
	w2 := GitRootOrEmpty(env, wt)
	if n := count(); n != 0 {
		t.Fatalf("GitRootOrEmpty second call forked git (count=%d), want cached/structural", n)
	}
	r2 := ResolveMainRepoRoot(env, wt)
	if n := count(); n != 0 {
		t.Fatalf("ResolveMainRepoRoot second call forked git (count=%d), want cached/structural", n)
	}

	if r1 != wantMain || r2 != wantMain {
		t.Fatalf("main root = %q/%q, want %q", r1, r2, wantMain)
	}
	if w1 != wantWt || w2 != wantWt {
		t.Fatalf("worktree root = %q/%q, want %q", w1, w2, wantWt)
	}
	if wantMain == wantWt {
		t.Fatalf("main and worktree roots coincided (%q); cannot prove separate slots", wantMain)
	}
}

// Cache memoization: a second ResolveMainRepoRoot returns the cached value even
// after the worktree's .git pointer is removed, while a fresh env re-resolves.
func TestResolveMainRepoRoot_Memoized(t *testing.T) {
	main, wt := gittest.NewLinkedWorktree(t)
	wantMain := evalSym(t, main)

	env := NewLocalExecutionEnvironment(wt)
	if got := ResolveMainRepoRoot(env, wt); got != wantMain {
		t.Fatalf("first lookup = %q, want %q", got, wantMain)
	}
	if err := os.Remove(filepath.Join(wt, ".git")); err != nil {
		t.Fatalf("remove worktree .git: %v", err)
	}
	if got := ResolveMainRepoRoot(env, wt); got != wantMain {
		t.Fatalf("cached lookup after .git removal = %q, want %q", got, wantMain)
	}
	if got := ResolveMainRepoRoot(NewLocalExecutionEnvironment(wt), wt); got != "" {
		t.Fatalf("fresh env after .git removal = %q, want empty", got)
	}
}

// --- Non-*LocalExecutionEnvironment callers: GitRootOrEmpty and
// ResolveMainRepoRoot both special-case *LocalExecutionEnvironment for
// caching and fall straight through to the uncached resolver for any other
// ExecutionEnvironment implementation. ---

func TestGitRootOrEmpty_NonLocalEnv(t *testing.T) {
	repo := t.TempDir()
	env := &fakeExecEnv{
		workDir: repo,
		exec: func(_ context.Context, command string, _ int, _ string, _ map[string]string) (ExecResult, error) {
			if strings.Contains(command, "--show-toplevel") {
				return ExecResult{Stdout: repo, ExitCode: 0}, nil
			}
			return ExecResult{ExitCode: 1}, nil
		},
	}
	if got, want := GitRootOrEmpty(env, repo), evalSym(t, repo); got != want {
		t.Fatalf("GitRootOrEmpty (non-local env) = %q, want %q", got, want)
	}
}

func TestResolveMainRepoRoot_NonLocalEnv(t *testing.T) {
	// A plain (non-repo) dir: structuralMainRoot fails immediately, so
	// ResolveMainRepoRoot must fall through to mainRepoRootUncached and
	// invoke the fake env's ExecCommand rather than ever touching a cache.
	dir := t.TempDir()
	called := false
	env := &fakeExecEnv{
		workDir: dir,
		exec: func(_ context.Context, _ string, _ int, _ string, _ map[string]string) (ExecResult, error) {
			called = true
			return ExecResult{ExitCode: 1}, nil
		},
	}
	if got := ResolveMainRepoRoot(env, dir); got != "" {
		t.Fatalf("ResolveMainRepoRoot (non-local env) = %q, want empty", got)
	}
	if !called {
		t.Fatalf("ResolveMainRepoRoot (non-local env) never called ExecCommand")
	}
}

// --- gitRootUncached: response-shape edge cases only reachable with a
// scripted ExecCommand response (real git never emits exit 0 with empty
// stdout, or a toplevel that isn't a prefix of cwd). ---

func TestGitRootOrEmpty_EmptyStdout(t *testing.T) {
	dir := t.TempDir()
	env := &fakeExecEnv{
		workDir: dir,
		exec: func(_ context.Context, _ string, _ int, _ string, _ map[string]string) (ExecResult, error) {
			return ExecResult{Stdout: "   \n", ExitCode: 0}, nil
		},
	}
	if got := GitRootOrEmpty(env, dir); got != "" {
		t.Fatalf("GitRootOrEmpty with blank stdout = %q, want empty", got)
	}
}

func TestGitRootOrEmpty_ReportedRootNotPrefixOfCwd(t *testing.T) {
	dir := t.TempDir()
	elsewhere := t.TempDir()
	env := &fakeExecEnv{
		workDir: dir,
		exec: func(_ context.Context, _ string, _ int, _ string, _ map[string]string) (ExecResult, error) {
			// A root that shares no path relationship with cwd at all — the
			// sanity check must reject it rather than trust git blindly.
			return ExecResult{Stdout: elsewhere, ExitCode: 0}, nil
		},
	}
	if got := GitRootOrEmpty(env, dir); got != "" {
		t.Fatalf("GitRootOrEmpty with a root that isn't a prefix of cwd = %q, want empty", got)
	}
}

// --- gitBinaryMainRoot: response-shape edge cases ---

func TestResolveMainRepoRoot_CommonDirEmptyStdout(t *testing.T) {
	dir := t.TempDir()
	env := &fakeExecEnv{
		workDir: dir,
		exec: func(_ context.Context, command string, _ int, _ string, _ map[string]string) (ExecResult, error) {
			if strings.Contains(command, "--git-common-dir") {
				return ExecResult{Stdout: "  \n", ExitCode: 0}, nil
			}
			return ExecResult{ExitCode: 1}, nil
		},
	}
	if got := ResolveMainRepoRoot(env, dir); got != "" {
		t.Fatalf("ResolveMainRepoRoot with blank --git-common-dir stdout = %q, want empty", got)
	}
}

// TestGitRootOrEmpty_CappedStreamsNeedNotDiscardAWholeRoot is the class sweep
// for the stdout-only gates (round 16): the toplevel parser reads stdout, so a
// capped STDERR must not make a whole answer report itself unknown — while a
// capped STDOUT still must.
func TestGitRootOrEmpty_CappedStreamsNeedNotDiscardAWholeRoot(t *testing.T) {
	repo := t.TempDir()
	stderrCapped := &fakeExecEnv{
		workDir: repo,
		exec: func(_ context.Context, command string, _ int, _ string, _ map[string]string) (ExecResult, error) {
			if strings.Contains(command, "--show-toplevel") {
				return ExecResult{Stdout: repo, ExitCode: 0, StderrTruncated: true}, nil
			}
			return ExecResult{ExitCode: 1}, nil
		},
	}
	if got, want := GitRootOrEmpty(stderrCapped, repo), evalSym(t, repo); got != want {
		t.Fatalf("GitRootOrEmpty with a capped STDERR = %q, want %q: its stdout is whole", got, want)
	}

	stdoutCapped := &fakeExecEnv{
		workDir: repo,
		exec: func(_ context.Context, command string, _ int, _ string, _ map[string]string) (ExecResult, error) {
			if strings.Contains(command, "--show-toplevel") {
				return ExecResult{Stdout: repo, ExitCode: 0, StdoutTruncated: true}, nil
			}
			return ExecResult{ExitCode: 1}, nil
		},
	}
	if got := GitRootOrEmpty(stdoutCapped, repo); got != "" {
		t.Fatalf("GitRootOrEmpty with a capped STDOUT = %q, want unknown: a partial path is not a root", got)
	}
}

// TestExecGitOutput_CappedStreamsNeedNotDiscardAWholePath is the same sweep at
// the path the project resolver takes its verdict from: a capped STDERR leaves a
// whole git answer usable, and a capped STDOUT still refuses it.
func TestExecGitOutput_CappedStreamsNeedNotDiscardAWholePath(t *testing.T) {
	stderrCapped := &fakeExecEnv{
		exec: func(context.Context, string, int, string, map[string]string) (ExecResult, error) {
			return ExecResult{Stdout: "/x\n", ExitCode: 0, StderrTruncated: true}, nil
		},
	}
	got, err := execGitOutput(stderrCapped, "/x", "rev-parse", "--show-toplevel")
	if err != nil || got != "/x" {
		t.Fatalf("execGitOutput with a capped STDERR = %q, %v, want /x and no error", got, err)
	}

	stdoutCapped := &fakeExecEnv{
		exec: func(context.Context, string, int, string, map[string]string) (ExecResult, error) {
			return ExecResult{Stdout: "/x\n", ExitCode: 0, StdoutTruncated: true}, nil
		},
	}
	if _, err := execGitOutput(stdoutCapped, "/x", "rev-parse", "--show-toplevel"); !errors.Is(err, ErrOutputTruncated) {
		t.Fatalf("execGitOutput with a capped STDOUT = %v, want ErrOutputTruncated", err)
	}
}

// TestResolveMainRepoRoot_PrimaryGitBinaryCandidateSucceeds covers
// gitBinaryMainRoot's primary success arm (candidate resolves without
// falling to the --show-toplevel submodule recovery): a real ".git"
// directory at <candidate>/.git, reported as the common dir by a scripted
// --git-common-dir. The generic environment has no structural local walk, so
// the fixture still exercises the Git fallback while preserving containment.
func TestResolveMainRepoRoot_PrimaryGitBinaryCandidateSucceeds(t *testing.T) {
	candidate := t.TempDir()
	if err := os.MkdirAll(filepath.Join(candidate, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	candidate = evalSym(t, candidate)
	cwd := filepath.Join(candidate, "worktree")
	if err := os.Mkdir(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	common := filepath.Join(candidate, ".git")

	env := &fakeExecEnv{
		workDir: cwd,
		exists:  func(path string) bool { return path == filepath.Join(candidate, ".git") },
		exec: func(_ context.Context, command string, _ int, _ string, _ map[string]string) (ExecResult, error) {
			if strings.Contains(command, "--git-common-dir") {
				return ExecResult{Stdout: common, ExitCode: 0}, nil
			}
			if strings.Contains(command, "--show-toplevel") {
				return ExecResult{Stdout: candidate, ExitCode: 0}, nil
			}
			t.Fatalf("unexpected ExecCommand call: %q", command)
			return ExecResult{ExitCode: 1}, nil
		},
	}
	want := candidate
	if got := ResolveMainRepoRoot(env, cwd); got != want {
		t.Fatalf("ResolveMainRepoRoot (primary git-binary candidate) = %q, want %q", got, want)
	}
}

func TestResolveMainRepoRoot_ShowToplevelFails(t *testing.T) {
	dir := t.TempDir()
	env := &fakeExecEnv{
		workDir: dir,
		exec: func(_ context.Context, command string, _ int, _ string, _ map[string]string) (ExecResult, error) {
			switch {
			case strings.Contains(command, "--git-common-dir"):
				// A common dir with no corresponding real .git entry anywhere
				// forces the fallback to --show-toplevel.
				return ExecResult{Stdout: filepath.Join(dir, "nonexistent", ".git"), ExitCode: 0}, nil
			case strings.Contains(command, "--show-toplevel"):
				return ExecResult{ExitCode: 128}, nil
			}
			return ExecResult{ExitCode: 1}, nil
		},
	}
	if got := ResolveMainRepoRoot(env, dir); got != "" {
		t.Fatalf("ResolveMainRepoRoot with a failing --show-toplevel fallback = %q, want empty", got)
	}
}

func TestResolveMainRepoRoot_ShowToplevelEmptyStdout(t *testing.T) {
	dir := t.TempDir()
	env := &fakeExecEnv{
		workDir: dir,
		exec: func(_ context.Context, command string, _ int, _ string, _ map[string]string) (ExecResult, error) {
			switch {
			case strings.Contains(command, "--git-common-dir"):
				return ExecResult{Stdout: filepath.Join(dir, "nonexistent", ".git"), ExitCode: 0}, nil
			case strings.Contains(command, "--show-toplevel"):
				return ExecResult{Stdout: "  \n", ExitCode: 0}, nil
			}
			return ExecResult{ExitCode: 1}, nil
		},
	}
	if got := ResolveMainRepoRoot(env, dir); got != "" {
		t.Fatalf("ResolveMainRepoRoot with blank --show-toplevel stdout = %q, want empty", got)
	}
}

// Scripted answers that carry no usable root — blank stdout or a reported root
// that does not contain cwd — must resolve to empty rather than trusting the
// answer.
func TestGitRootResolution_BlankOrUnrelatedAnswers(t *testing.T) {
	cases := []struct {
		name    string
		resolve func(env ExecutionEnvironment, cwd string) string
		answer  func(dir, elsewhere, command string) ExecResult
	}{
		{
			name:    "worktree root with blank stdout",
			resolve: GitRootOrEmpty,
			answer: func(_, _, _ string) ExecResult {
				return ExecResult{Stdout: "   \n", ExitCode: 0}
			},
		},
		{
			name:    "worktree root with unrelated reported root",
			resolve: GitRootOrEmpty,
			answer: func(_, elsewhere, _ string) ExecResult {
				return ExecResult{Stdout: elsewhere, ExitCode: 0}
			},
		},
		{
			name:    "main root with blank git-common-dir output",
			resolve: ResolveMainRepoRoot,
			answer: func(_, _, command string) ExecResult {
				if strings.Contains(command, "--git-common-dir") {
					return ExecResult{Stdout: "  \n", ExitCode: 0}
				}
				return ExecResult{ExitCode: 1}
			},
		},
		{
			name:    "main root with blank show-toplevel output",
			resolve: ResolveMainRepoRoot,
			answer: func(dir, _, command string) ExecResult {
				switch {
				case strings.Contains(command, "--git-common-dir"):
					return ExecResult{Stdout: filepath.Join(dir, "nonexistent", ".git"), ExitCode: 0}
				case strings.Contains(command, "--show-toplevel"):
					return ExecResult{Stdout: "  \n", ExitCode: 0}
				}
				return ExecResult{ExitCode: 1}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			elsewhere := t.TempDir()
			env := &fakeExecEnv{
				workDir: dir,
				exec: func(_ context.Context, command string, _ int, _ string, _ map[string]string) (ExecResult, error) {
					return tc.answer(dir, elsewhere, command), nil
				},
			}
			if got := tc.resolve(env, dir); got != "" {
				t.Fatalf("resolution = %q, want empty", got)
			}
		})
	}
}

// --- DirsFromRootToCwd ---

func TestDirsFromRootToCwd_RelError(t *testing.T) {
	// filepath.Rel refuses to relate a relative path to an absolute one; the
	// function must fail safe to []{cwd} rather than propagate the error.
	got := DirsFromRootToCwd("relative/root", "/absolute/cwd")
	want := []string{"/absolute/cwd"}
	if len(got) != len(want) || got[0] != want[0] {
		t.Fatalf("DirsFromRootToCwd with an unrelatable root/cwd pair = %v, want %v", got, want)
	}
}

func TestDirsFromRootToCwd_Basic(t *testing.T) {
	got := DirsFromRootToCwd("/a/b", "/a/b/c/d")
	want := []string{"/a/b", "/a/b/c", "/a/b/c/d"}
	if len(got) != len(want) {
		t.Fatalf("DirsFromRootToCwd = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("DirsFromRootToCwd[%d] = %q, want %q (full: %v)", i, got[i], want[i], got)
		}
	}
}

func TestDirsFromRootToCwd_CwdOutsideRoot(t *testing.T) {
	got := DirsFromRootToCwd("/a/b", "/x/y")
	want := []string{"/x/y"}
	if len(got) != 1 || got[0] != want[0] {
		t.Fatalf("DirsFromRootToCwd with cwd outside root = %v, want %v", got, want)
	}
}

func TestDirsFromRootToCwd_RootEqualsCwd(t *testing.T) {
	got := DirsFromRootToCwd("/a/b", "/a/b")
	want := []string{"/a/b"}
	if len(got) != 1 || got[0] != want[0] {
		t.Fatalf("DirsFromRootToCwd with root==cwd = %v, want %v", got, want)
	}
}

func TestDirsFromRootToCwd_PathChain(t *testing.T) {
	cases := []struct {
		name string
		root string
		cwd  string
		want []string
	}{
		{
			name: "relative root and absolute cwd",
			root: "relative/root",
			cwd:  "/absolute/cwd",
			want: []string{"/absolute/cwd"},
		},
		{
			name: "nested cwd",
			root: "/a/b",
			cwd:  "/a/b/c/d",
			want: []string{"/a/b", "/a/b/c", "/a/b/c/d"},
		},
		{
			name: "cwd outside root",
			root: "/a/b",
			cwd:  "/x/y",
			want: []string{"/x/y"},
		},
		{
			name: "sibling directory outside root",
			root: "/a/b",
			cwd:  "/a/x",
			want: []string{"/a/x"},
		},
		{
			name: "root equals cwd",
			root: "/a/b",
			cwd:  "/a/b",
			want: []string{"/a/b"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := DirsFromRootToCwd(tc.root, tc.cwd)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("DirsFromRootToCwd(%q, %q) = %v, want %v", tc.root, tc.cwd, got, tc.want)
			}
		})
	}
}
