package execenv

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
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
	mkdirAll(t, sub)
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
	writeTestFile(t, filepath.Join(sub, ".git"), "gitdir: ../.git/modules/sub\n")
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

// --- gitBinaryMainRoot: response-shape edge cases ---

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
	mkdirAll(t, filepath.Join(candidate, ".git"))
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

func TestProjectResolver_Abs(t *testing.T) {
	dir := t.TempDir()
	r := NewProjectResolver(&fakeExecEnv{workDir: dir})
	for _, tc := range []struct{ in, want string }{
		{"/foo/bar", "/foo/bar"},
		{"subdir", filepath.Join(dir, "subdir")},
	} {
		got, err := r.Abs(tc.in)
		if err != nil || got != tc.want {
			t.Fatalf("Abs(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
}

func TestIsLocalEnv(t *testing.T) {
	if !isLocalEnv(NewLocalExecutionEnvironment(t.TempDir())) {
		t.Fatal("expected LocalExecutionEnvironment to be local")
	}
	if isLocalEnv(nil) {
		t.Fatal("expected nil env to not be local")
	}
}

// TestProjectResolver_EvalSymlinks_NonLocal covers the EvalSymlinks non-local
// path via pwd -P.
func TestProjectResolver_EvalSymlinks_NonLocal(t *testing.T) {
	env := &fakeExecEnv{
		workDir: t.TempDir(),
		exec: func(ctx context.Context, command string, timeoutMS int, workingDir string, envVars map[string]string) (ExecResult, error) {
			if strings.Contains(command, "pwd -P") {
				return ExecResult{ExitCode: 0, Stdout: t.TempDir() + "\n"}, nil
			}
			return ExecResult{ExitCode: 1}, nil
		},
	}
	r := NewProjectResolver(env)
	got, err := r.EvalSymlinks(".")
	if err != nil {
		t.Fatalf("EvalSymlinks non-local: %v", err)
	}
	if got == "" {
		t.Fatal("expected non-empty result")
	}
}

// TestProjectResolver_EvalSymlinks_NonLocal_ExecError covers the non-local
// EvalSymlinks path where ExecCommand returns an error.
func TestProjectResolver_EvalSymlinks_NonLocal_ExecError(t *testing.T) {
	env := &fakeExecEnv{
		workDir: t.TempDir(),
		exec: func(ctx context.Context, command string, timeoutMS int, workingDir string, envVars map[string]string) (ExecResult, error) {
			return ExecResult{}, context.DeadlineExceeded
		},
	}
	r := NewProjectResolver(env)
	_, err := r.EvalSymlinks(".")
	if err == nil {
		t.Fatal("expected error for exec failure")
	}
}

// TestProjectResolver_EvalSymlinks_NonLocal_NonZeroExit covers the non-local
// EvalSymlinks path where pwd -P exits non-zero.
func TestProjectResolver_EvalSymlinks_NonLocal_NonZeroExit(t *testing.T) {
	env := &fakeExecEnv{
		workDir: t.TempDir(),
		exec: func(ctx context.Context, command string, timeoutMS int, workingDir string, envVars map[string]string) (ExecResult, error) {
			return ExecResult{ExitCode: 1}, nil
		},
	}
	r := NewProjectResolver(env)
	_, err := r.EvalSymlinks(".")
	if err == nil || !strings.Contains(err.Error(), "exited with code") {
		t.Fatalf("error = %v, want exited with code", err)
	}
}

// TestGitBinaryMainRootStrict_ExecError covers the exec error path in
// gitBinaryMainRootStrict using a fake env with a Git entry ancestor so the
// non-local branch returns an error.
func TestGitBinaryMainRootStrict_ExecError(t *testing.T) {
	dir := t.TempDir()
	env := &fakeExecEnv{
		workDir: dir,
		exists: func(path string) bool {
			return path == filepath.Join(dir, ".git")
		},
		exec: func(ctx context.Context, command string, timeoutMS int, workingDir string, envVars map[string]string) (ExecResult, error) {
			return ExecResult{}, context.DeadlineExceeded
		},
	}
	_, isGit, err := gitBinaryMainRootStrict(env, dir)
	if err == nil {
		t.Fatal("expected error for exec failure")
	}
	if !isGit {
		t.Fatal("expected isGit=true for env with Git entry ancestor")
	}
}

func TestProjectResolver_NilEnvironment(t *testing.T) {
	for name, env := range map[string]ExecutionEnvironment{
		"nil interface": nil,
		"typed nil":     (*fakeExecEnv)(nil),
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recovered := recover(); recovered != nil {
					t.Fatalf("panicked: %v", recovered)
				}
			}()
			if _, err := identifier.ResolveProjectWith(filepath.Join(t.TempDir(), "project"), NewProjectResolver(env)); err == nil {
				t.Fatal("nil environment accepted")
			}
		})
	}
	if reflect.TypeOf(NewProjectResolver(nil)).Kind() != reflect.Pointer {
		t.Fatal("nil environment resolver is not a pointer nil-resolver")
	}
}

func TestProjectResolver_EmptyEnvironmentWorkingDirectoryRejectsRelative(t *testing.T) {
	env := &fakeExecEnv{workDir: "", exec: func(context.Context, string, int, string, map[string]string) (ExecResult, error) {
		return ExecResult{}, nil
	}}
	_, err := identifier.ResolveProjectWith("relative", NewProjectResolver(env))
	if err == nil || !strings.Contains(err.Error(), "working directory is empty") {
		t.Fatalf("relative path with empty environment cwd error = %v, want empty working directory error", err)
	}
}

func TestProjectResolver_GenericLinkedWorktreeUsesMainRoot(t *testing.T) {
	base := t.TempDir()
	main := filepath.Join(base, "main")
	worktree := filepath.Join(base, "worktree")
	cwd := filepath.Join(worktree, "nested")
	common := filepath.Join(main, ".git")
	commands := []string{}
	env := &fakeExecEnv{workDir: cwd, exists: func(path string) bool {
		return path == filepath.Join(main, ".git")
	}, exec: func(_ context.Context, command string, _ int, workingDir string, _ map[string]string) (ExecResult, error) {
		commands = append(commands, command+" @ "+workingDir)
		switch command {
		case "pwd -P":
			return ExecResult{Stdout: workingDir + "\n", ExitCode: 0}, nil
		case "git rev-parse --git-common-dir":
			return ExecResult{Stdout: common + "\n", ExitCode: 0}, nil
		case "git rev-parse --show-toplevel":
			return ExecResult{Stdout: worktree + "\n", ExitCode: 0}, nil
		default:
			t.Fatalf("unexpected command %q", command)
			return ExecResult{}, nil
		}
	}}
	project, err := identifier.ResolveProjectWith(".", NewProjectResolver(env))
	if err != nil {
		t.Fatal(err)
	}
	if project.CanonicalPath != main {
		t.Fatalf("canonical path = %q, want %q", project.CanonicalPath, main)
	}
	if len(commands) != 4 || commands[0] != "pwd -P @ "+cwd || commands[1] != "git rev-parse --git-common-dir @ "+cwd || commands[2] != "git rev-parse --show-toplevel @ "+cwd {
		t.Fatalf("generic command evidence = %v, want pwd, both Git commands, and final main-root pwd", commands)
	}
}

func TestProjectResolver_GenericVirtualNonGitDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "virtual-non-git")
	env := &fakeExecEnv{workDir: dir, exec: func(_ context.Context, command string, _ int, workingDir string, _ map[string]string) (ExecResult, error) {
		switch command {
		case "pwd -P":
			return ExecResult{Stdout: workingDir + "\n", ExitCode: 0}, nil
		case "git rev-parse --git-common-dir":
			return ExecResult{ExitCode: 128}, nil
		default:
			t.Fatalf("unexpected command %q", command)
			return ExecResult{}, nil
		}
	}}

	project, err := identifier.ResolveProjectWith(dir, NewProjectResolver(env))
	if err != nil {
		t.Fatal(err)
	}
	if project.CanonicalPath != dir {
		t.Fatalf("canonical path = %q, want virtual path %q", project.CanonicalPath, dir)
	}
}

func TestResolveMainRepoRootStrict_GenericDefiniteNonGit(t *testing.T) {
	dir := t.TempDir()
	env := &fakeExecEnv{workDir: dir, exec: func(_ context.Context, command string, _ int, _ string, _ map[string]string) (ExecResult, error) {
		if command != "git rev-parse --git-common-dir" {
			t.Fatalf("unexpected command %q", command)
		}
		return ExecResult{ExitCode: 128}, nil
	}}
	root, isGit, err := resolveMainRepoRoot(env, dir)
	if root != "" || isGit || err != nil {
		t.Fatalf("generic non-Git = (%q, %v, %v), want (empty, false, nil)", root, isGit, err)
	}
}

func TestResolveMainRepoRootStrict_GenericBogusCandidateRejected(t *testing.T) {
	cwd := t.TempDir()
	bogus := filepath.Join(t.TempDir(), "bogus")
	env := &fakeExecEnv{workDir: cwd, exec: func(_ context.Context, command string, _ int, _ string, _ map[string]string) (ExecResult, error) {
		switch command {
		case "git rev-parse --git-common-dir":
			return ExecResult{Stdout: filepath.Join(bogus, ".git") + "\n", ExitCode: 0}, nil
		case "git rev-parse --show-toplevel":
			return ExecResult{Stdout: cwd + "\n", ExitCode: 0}, nil
		default:
			t.Fatalf("unexpected command %q", command)
			return ExecResult{}, nil
		}
	}}
	root, isGit, err := resolveMainRepoRoot(env, cwd)
	if root != "" || !isGit || err == nil {
		t.Fatalf("bogus generic candidate = (%q, %v, %v), want (empty, true, error)", root, isGit, err)
	}
}

func TestResolveMainRepoRootStrict_GenericRelativeCommonDir(t *testing.T) {
	cwd := t.TempDir()
	if err := os.Mkdir(filepath.Join(cwd, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := &fakeExecEnv{workDir: cwd, exists: func(path string) bool {
		return path == filepath.Join(cwd, ".git")
	}, exec: func(_ context.Context, command string, _ int, _ string, _ map[string]string) (ExecResult, error) {
		switch command {
		case "git rev-parse --git-common-dir":
			return ExecResult{Stdout: ".git\n", ExitCode: 0}, nil
		case "git rev-parse --show-toplevel":
			return ExecResult{Stdout: cwd + "\n", ExitCode: 0}, nil
		default:
			t.Fatalf("unexpected command %q", command)
			return ExecResult{}, nil
		}
	}}
	root, isGit, err := resolveMainRepoRoot(env, cwd)
	if err != nil || !isGit || root != cwd {
		t.Fatalf("relative common generic = (%q, %v, %v), want (%q, true, nil)", root, isGit, err, cwd)
	}
}

func TestResolveMainRepoRootStrict_GenericSubmoduleCommonDirRequiresExistence(t *testing.T) {
	cases := []struct {
		name      string
		common    string
		exists    bool
		wantRoot  bool
		expectErr bool
	}{
		{name: "missing", common: "/bogus/.git/modules/name", exists: false, expectErr: true},
		{name: "ordinary", common: "/super/.git/modules/name", exists: true, wantRoot: true},
		{name: "nested", common: "/super/.git/modules/outer/modules/inner", exists: true, wantRoot: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cwd := filepath.Join(t.TempDir(), "worktree")
			mkdirAll(t, cwd)
			env := &fakeExecEnv{workDir: cwd, exists: func(path string) bool {
				return tc.exists && path == filepath.Clean(tc.common)
			}, exec: func(_ context.Context, command string, _ int, _ string, _ map[string]string) (ExecResult, error) {
				switch command {
				case "git rev-parse --git-common-dir":
					return ExecResult{Stdout: tc.common + "\n", ExitCode: 0}, nil
				case "git rev-parse --show-toplevel":
					return ExecResult{Stdout: filepath.Dir(cwd) + "\n", ExitCode: 0}, nil
				default:
					t.Fatalf("unexpected command %q", command)
					return ExecResult{}, nil
				}
			}}
			root, isGit, err := resolveMainRepoRoot(env, cwd)
			if tc.expectErr {
				if root != "" || !isGit || err == nil {
					t.Fatalf("missing submodule common = (%q, %v, %v), want (empty, true, error)", root, isGit, err)
				}
				return
			}
			if !tc.wantRoot || err != nil || !isGit || root != filepath.Dir(cwd) {
				t.Fatalf("valid submodule common = (%q, %v, %v), want (%q, true, nil)", root, isGit, err, filepath.Dir(cwd))
			}
		})
	}
}

func TestProjectResolver_LocalRepository(t *testing.T) {
	repo := t.TempDir()
	gitInit(t, repo)
	root, isGit, err := resolveMainRepoRoot(NewLocalExecutionEnvironment(repo), repo)
	if err != nil {
		t.Fatal(err)
	}
	if !isGit || root != evalSym(t, repo) {
		t.Fatalf("main checkout = (%q, %v), want (%q, true)", root, isGit, evalSym(t, repo))
	}
	project, err := identifier.ResolveProjectWith(repo, NewProjectResolver(NewLocalExecutionEnvironment(repo)))
	if err != nil {
		t.Fatal(err)
	}
	if project.CanonicalPath != evalSym(t, repo) {
		t.Fatalf("canonical path = %q, want %q", project.CanonicalPath, evalSym(t, repo))
	}
	if err := identifier.ValidateProjectID(project.ID); err != nil {
		t.Fatalf("project ID %q: %v", project.ID, err)
	}
}

func TestProjectResolver_LinkedWorktreeUsesMainCheckout(t *testing.T) {
	main, worktree := gittest.NewLinkedWorktree(t)
	project, err := identifier.ResolveProjectWith(worktree, NewProjectResolver(NewLocalExecutionEnvironment(worktree)))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := project.CanonicalPath, evalSym(t, main); got != want {
		t.Fatalf("canonical path = %q, want main %q", got, want)
	}
}

func TestProjectResolver_SubmoduleUsesSubmoduleCheckout(t *testing.T) {
	base := t.TempDir()
	sub := filepath.Join(base, "sub")
	super := filepath.Join(base, "super")
	gittest.Run(t, base, "init", "-q", "sub")
	gittest.Run(t, sub, "commit", "-q", "--allow-empty", "-m", "seed")
	gittest.Run(t, base, "init", "-q", "super")
	gittest.Run(t, super, "commit", "-q", "--allow-empty", "-m", "seed")
	gittest.Run(t, super, "submodule", "add", "-q", "../sub", "sub")
	worktree := filepath.Join(super, "sub")
	project, err := identifier.ResolveProjectWith(worktree, NewProjectResolver(NewLocalExecutionEnvironment(worktree)))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := project.CanonicalPath, evalSym(t, worktree); got != want {
		t.Fatalf("canonical path = %q, want submodule %q", got, want)
	}
}

func TestProjectResolver_NonGitDirectory(t *testing.T) {
	dir := t.TempDir()
	resolver := NewProjectResolver(NewLocalExecutionEnvironment(dir))
	root, isGit, err := resolver.MainCheckout(dir)
	if err != nil || isGit || root != "" {
		t.Fatalf("MainCheckout(non-Git) = (%q, %v, %v), want (empty, false, nil)", root, isGit, err)
	}
	project, err := identifier.ResolveProjectWith(dir, resolver)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := project.CanonicalPath, evalSym(t, dir); got != want {
		t.Fatalf("canonical path = %q, want %q", got, want)
	}
}

func TestProjectResolver_NonexistentDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "missing")
	_, err := identifier.ResolveProjectWith(dir, NewProjectResolver(NewLocalExecutionEnvironment(dir)))
	if err == nil {
		t.Fatal("ResolveProjectWith(nonexistent) error = nil")
	}
}

func TestProjectResolver_LocalRegularFileRejected(t *testing.T) {
	file := filepath.Join(t.TempDir(), "project-file")
	if err := os.WriteFile(file, []byte("not a directory\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	resolver := NewProjectResolver(NewLocalExecutionEnvironment(filepath.Dir(file)))
	if _, err := resolver.EvalSymlinks(file); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("EvalSymlinks(regular file) error = %v, want not a directory", err)
	}
	_, err := identifier.ResolveProjectWith(file, resolver)
	if err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("ResolveProjectWith(regular file) error = %v, want not a directory", err)
	}
}

func TestProjectResolver_GenericGitErrorsAreStrict(t *testing.T) {
	dir := t.TempDir()
	env := &fakeExecEnv{workDir: dir, exec: func(_ context.Context, command string, _ int, workingDir string, _ map[string]string) (ExecResult, error) {
		if command == "pwd -P" {
			if workingDir != dir {
				t.Fatalf("pwd working directory = %q, want %q", workingDir, dir)
			}
			return ExecResult{Stdout: dir + "\n", ExitCode: 0}, nil
		}
		return ExecResult{ExitCode: 128}, nil
	}, exists: func(path string) bool { return path == filepath.Join(dir, ".git") }}
	_, err := identifier.ResolveProjectWith(dir, NewProjectResolver(env))
	if err == nil || !strings.Contains(err.Error(), "Git checkout") {
		t.Fatalf("strict generic Git error = %v, want checkout error", err)
	}
}

func TestProjectResolver_GenericBlankDirectoryOutputIsStrict(t *testing.T) {
	dir := t.TempDir()
	env := &fakeExecEnv{workDir: dir, exec: func(_ context.Context, command string, _ int, _ string, _ map[string]string) (ExecResult, error) {
		if command != "pwd -P" {
			t.Fatalf("unexpected command %q", command)
		}
		return ExecResult{Stdout: " \n", ExitCode: 0}, nil
	}}
	_, err := identifier.ResolveProjectWith(dir, NewProjectResolver(env))
	if err == nil || !strings.Contains(err.Error(), "symlinks") || !strings.Contains(err.Error(), "blank output") {
		t.Fatalf("blank pwd error = %v, want symlink and blank output error", err)
	}
}

func TestProjectResolver_GenericContainmentMismatchIsStrict(t *testing.T) {
	dir := t.TempDir()
	elsewhere := t.TempDir()
	env := &fakeExecEnv{workDir: dir, exec: func(_ context.Context, command string, _ int, workingDir string, _ map[string]string) (ExecResult, error) {
		switch command {
		case "pwd -P":
			return ExecResult{Stdout: dir + "\n", ExitCode: 0}, nil
		case "git rev-parse --git-common-dir":
			return ExecResult{Stdout: filepath.Join(dir, "missing", ".git") + "\n", ExitCode: 0}, nil
		case "git rev-parse --show-toplevel":
			if workingDir != dir {
				t.Fatalf("git working directory = %q, want %q", workingDir, dir)
			}
			return ExecResult{Stdout: elsewhere + "\n", ExitCode: 0}, nil
		default:
			t.Fatalf("unexpected command %q", command)
			return ExecResult{}, nil
		}
	}, exists: func(path string) bool { return path == filepath.Join(dir, ".git") }}
	_, err := identifier.ResolveProjectWith(dir, NewProjectResolver(env))
	if err == nil || !strings.Contains(err.Error(), "Git checkout") {
		t.Fatalf("containment mismatch error = %v, want checkout error", err)
	}
}

func TestProjectResolver_MalformedDetectedPointerIsStrict(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, ".git"), "not a git pointer\n")
	_, err := identifier.ResolveProjectWith(dir, NewProjectResolver(NewLocalExecutionEnvironment(dir)))
	if err == nil || !strings.Contains(err.Error(), "Git checkout") {
		t.Fatalf("malformed pointer error = %v, want checkout error", err)
	}
}

func TestProjectResolver_GenericPathIsNotInterpolated(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "path;touch SHOULD_NOT_EXIST")
	mkdirAll(t, dir)
	var gotCommand, gotDir string
	env := &fakeExecEnv{workDir: filepath.Dir(dir), exec: func(_ context.Context, command string, _ int, workingDir string, _ map[string]string) (ExecResult, error) {
		gotCommand, gotDir = command, workingDir
		return ExecResult{Stdout: dir + "\n", ExitCode: 0}, nil
	}}
	if _, err := NewProjectResolver(env).EvalSymlinks(dir); err != nil {
		t.Fatal(err)
	}
	if gotCommand != "pwd -P" || gotDir != dir {
		t.Fatalf("generic pwd invocation = command %q, dir %q", gotCommand, gotDir)
	}
}

func TestResolveMainRepoRootStrict_NonGit(t *testing.T) {
	dir := t.TempDir()
	root, isGit, err := resolveMainRepoRoot(NewLocalExecutionEnvironment(dir), dir)
	if err != nil || isGit || root != "" {
		t.Fatalf("non-Git strict result = (%q, %v, %v), want (empty, false, nil)", root, isGit, err)
	}
}

func TestResolveMainRepoRootStrict_DetectedButUnresolvable(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, ".git"), "gitdir: missing/worktrees/nope\n")
	root, isGit, err := resolveMainRepoRoot(NewLocalExecutionEnvironment(dir), dir)
	if err == nil || !isGit || root != "" {
		t.Fatalf("unresolvable strict result = (%q, %v, %v), want (empty, true, error)", root, isGit, err)
	}
}

// localStructuralMainRoot answers every .git layout directly. Returning
// unhandled would hand the question to the Git binary.
func TestLocalStructuralMainRoot(t *testing.T) {
	cases := []struct {
		name        string
		setup       func(t *testing.T, dir string)
		wantRootDir bool
		wantGit     bool
		wantHandled bool
		wantErr     bool
	}{
		{
			name: "git directory resolves to itself",
			setup: func(t *testing.T, dir string) {
				if err := os.Mkdir(filepath.Join(dir, ".git"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
			wantRootDir: true,
			wantGit:     true,
			wantHandled: true,
		},
		{
			name:        "no git entry resolves as non-git",
			setup:       func(*testing.T, string) {},
			wantGit:     false,
			wantHandled: true,
		},
		{
			name: "malformed pointer is refused as git",
			setup: func(t *testing.T, dir string) {
				writeTestFile(t, filepath.Join(dir, ".git"), "not a gitdir pointer")
			},
			wantGit:     true,
			wantHandled: true,
			wantErr:     true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			tc.setup(t, dir)
			root, isGit, handled, err := localStructuralMainRoot(dir)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error for malformed Git pointer")
				}
			} else if err != nil {
				t.Fatalf("localStructuralMainRoot: %v", err)
			}
			if isGit != tc.wantGit || handled != tc.wantHandled {
				t.Errorf("isGit=%v handled=%v, want %v and %v", isGit, handled, tc.wantGit, tc.wantHandled)
			}
			wantRoot := ""
			if tc.wantRootDir {
				wantRoot = evalSym(t, dir)
			}
			if root != wantRoot {
				t.Errorf("root = %q, want %q", root, wantRoot)
			}
		})
	}
}

// TestLocalStructuralMainRoot_ReadGitFileError covers the ReadFile error path:
// a .git file that cannot be read returns an error.
func TestLocalStructuralMainRoot_ReadGitFileError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root, cannot test permission errors")
	}
	dir := t.TempDir()
	gitFile := filepath.Join(dir, ".git")
	writeTestFile(t, gitFile, "gitdir: /somewhere")
	// Remove read permission.
	if err := os.Chmod(gitFile, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(gitFile, 0o644) })
	_, _, _, err := localStructuralMainRoot(dir)
	if err == nil {
		t.Fatal("expected read error for unreadable .git file")
	}
}

// TestRunGitUsesArgvExecutorDirectly proves RunGit prefers the ArgvExecutor
// capability when env supports it: the scripted env records the exact argv,
// name, timeout, cwd, and env it received, with no shell command line built
// anywhere in the path.
func TestRunGitUsesArgvExecutorDirectly(t *testing.T) {
	fake := &argvOnlyEnv{result: ExecResult{Stdout: "ok", ExitCode: 0}}
	res, err := RunGit(context.Background(), fake, "/work/dir", 1234, "status", "--porcelain")
	if err != nil {
		t.Fatalf("RunGit: %v", err)
	}
	if res.Stdout != "ok" {
		t.Fatalf("RunGit result = %+v", res)
	}
	if fake.shellCalls != 0 {
		t.Fatalf("RunGit fell back to the shell wrapper: shellCalls = %d", fake.shellCalls)
	}
	if fake.gotName != "git" {
		t.Fatalf("ExecArgv name = %q, want %q", fake.gotName, "git")
	}
	if len(fake.gotArgs) != 2 || fake.gotArgs[0] != "status" || fake.gotArgs[1] != "--porcelain" {
		t.Fatalf("ExecArgv args = %v, want [status --porcelain]", fake.gotArgs)
	}
	if fake.gotTimeoutMS != 1234 {
		t.Fatalf("ExecArgv timeoutMS = %d, want 1234", fake.gotTimeoutMS)
	}
	if fake.gotWorkingDir != "/work/dir" {
		t.Fatalf("ExecArgv workingDir = %q, want %q", fake.gotWorkingDir, "/work/dir")
	}
}

// TestRunGitFallsBackToShellWithoutArgvExecutor proves environments that
// don't implement ArgvExecutor (test fakes, non-local environments) still
// work: RunGit falls back to ExecCommand with the args shell-escaped into a
// single command line, exactly as every git call site did before RunGit
// existed.
func TestRunGitFallsBackToShellWithoutArgvExecutor(t *testing.T) {
	fake := &shellOnlyEnv{result: ExecResult{Stdout: "ok", ExitCode: 0}}
	res, err := RunGit(context.Background(), fake, "/work/dir", 1234, "commit", "-m", "a message with spaces")
	if err != nil {
		t.Fatalf("RunGit: %v", err)
	}
	if res.Stdout != "ok" {
		t.Fatalf("RunGit result = %+v", res)
	}
	want := "git " + ShellEscapeArgs("commit", "-m", "a message with spaces")
	if fake.gotCommand != want {
		t.Fatalf("ExecCommand command = %q, want %q", fake.gotCommand, want)
	}
	if fake.gotTimeoutMS != 1234 || fake.gotWorkingDir != "/work/dir" {
		t.Fatalf("ExecCommand timeout/workingDir = %d/%q, want 1234//work/dir", fake.gotTimeoutMS, fake.gotWorkingDir)
	}
}

// TestRunGitRefusesShellFallbackOnWindows proves RunGit's fallback fails closed
// on a platform whose shell cannot honor ShellEscapeArgs' POSIX quoting:
// cmd.exe treats a single quote as an ordinary character and still expands
// %VAR%, so rendering "a & calc &" as "'a & calc &'" is not quoting there (see
// execsupport/shellquote's "POSIX shells only" contract). An environment that
// reports Windows and lacks ArgvExecutor must get an error instead of a command
// line — never ExecCommand("git " + ShellEscapeArgs(args...)). The refusal
// returns the zero ExecResult with the error: a caller that checks ExitCode
// before err must not read a synthetic git exit status into it.
func TestRunGitRefusesShellFallbackOnWindows(t *testing.T) {
	cases := []struct {
		name     string
		platform string
	}{
		{name: "windows", platform: "windows"},
		{name: "mixed case", platform: "Windows"},
		{name: "surrounding whitespace", platform: " windows "},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &shellOnlyEnv{platform: tc.platform, result: ExecResult{Stdout: "must not run"}}
			res, err := RunGit(context.Background(), fake, "/work/dir", 1234, "commit", "-m", "a & calc &")
			if err == nil {
				t.Fatalf("RunGit built a shell command line for platform %q: %q", tc.platform, fake.gotCommand)
			}
			if !errors.Is(err, errRunGitShellUnsupported) {
				t.Fatalf("RunGit error = %v, want it to wrap errRunGitShellUnsupported", err)
			}
			if fake.gotCommand != "" {
				t.Fatalf("RunGit still called ExecCommand with %q", fake.gotCommand)
			}
			if res != (ExecResult{}) {
				t.Fatalf("RunGit result = %+v, want the zero ExecResult: an error means git did not run, so there is no git exit status to report", res)
			}
		})
	}
}

// TestRunGitRefusalResultCannotBeMistakenForGitExit pins the refusal's result
// shape against the ExitCode-first caller idiom this package's callers use
// (worktree.NewGitRunner reads res.ExitCode before err and
// reports "git <args>: exit N" for any nonzero code). A synthetic 127 on the
// refusal would discard the actionable errRunGitShellUnsupported message and
// tell the user git ran and failed. The refusal must therefore return the zero
// ExecResult — an error means git did not run, so there is no exit status — and
// this test fails if the refusal ever carries a nonzero code again.
func TestRunGitRefusalResultCannotBeMistakenForGitExit(t *testing.T) {
	fake := &shellOnlyEnv{platform: "windows", result: ExecResult{Stdout: "must not run"}}
	res, err := RunGit(context.Background(), fake, "/work/dir", 1234, "worktree", "add", "wt")
	if err == nil {
		t.Fatalf("RunGit built a shell command line for a Windows environment: %q", fake.gotCommand)
	}
	if fake.gotCommand != "" {
		t.Fatalf("RunGit still called ExecCommand with %q", fake.gotCommand)
	}
	// The caller idiom, in the same order: ExitCode is read first.
	if res.ExitCode != 0 {
		t.Fatalf("ExitCode-first caller sees exit %d and would report a synthetic git status, discarding the real error: %v", res.ExitCode, err)
	}
	if !errors.Is(err, errRunGitShellUnsupported) {
		t.Fatalf("RunGit error = %v, want it to wrap errRunGitShellUnsupported", err)
	}
	if res != (ExecResult{}) {
		t.Fatalf("RunGit result = %+v, want the zero ExecResult", res)
	}
}

// TestRunGitShellFallbackStaysAvailableOnPOSIXPlatforms proves the Windows
// refusal does not regress any other platform: when the environment's shell
// does honor POSIX quoting — including fakes that report no real platform —
// RunGit still hands ExecCommand the escaped command line.
func TestRunGitShellFallbackStaysAvailableOnPOSIXPlatforms(t *testing.T) {
	for _, platform := range []string{"test", "linux", "darwin"} {
		t.Run(platform, func(t *testing.T) {
			fake := &shellOnlyEnv{platform: platform, result: ExecResult{Stdout: "ok", ExitCode: 0}}
			res, err := RunGit(context.Background(), fake, "/work/dir", 1234, "commit", "-m", "a & calc &")
			if err != nil {
				t.Fatalf("RunGit: %v", err)
			}
			if res.Stdout != "ok" {
				t.Fatalf("RunGit result = %+v", res)
			}
			want := "git " + ShellEscapeArgs("commit", "-m", "a & calc &")
			if fake.gotCommand != want {
				t.Fatalf("ExecCommand command = %q, want %q", fake.gotCommand, want)
			}
		})
	}
}

// TestRunGitAgainstRealGit exercises RunGit against a real LocalExecutionEnvironment
// (which implements ArgvExecutor) to prove the direct-exec path returns the
// same result shape a real git invocation is expected to: stdout trimmed of
// nothing extra, exit code 0, no error, for a real `git rev-parse
// --is-inside-work-tree` in a real repo.
func TestRunGitAgainstRealGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := t.TempDir()
	gitInit(t, dir)
	env := NewLocalExecutionEnvironment(dir)
	res, err := RunGit(context.Background(), env, dir, 5000, "rev-parse", "--is-inside-work-tree")
	if err != nil {
		t.Fatalf("RunGit: %v", err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("RunGit exit code = %d, stderr = %q", res.ExitCode, res.Stderr)
	}
}

type argvOnlyEnv struct {
	ExecutionEnvironment
	result        ExecResult
	shellCalls    int
	gotName       string
	gotArgs       []string
	gotTimeoutMS  int
	gotWorkingDir string
}

func (e *argvOnlyEnv) Platform() string { return "test" }

func (e *argvOnlyEnv) ExecCommand(context.Context, string, int, string, map[string]string) (ExecResult, error) {
	e.shellCalls++
	return ExecResult{}, nil
}

func (e *argvOnlyEnv) ExecArgv(_ context.Context, name string, args []string, timeoutMS int, workingDir string, _ map[string]string) (ExecResult, error) {
	e.gotName = name
	e.gotArgs = args
	e.gotTimeoutMS = timeoutMS
	e.gotWorkingDir = workingDir
	return e.result, nil
}

type shellOnlyEnv struct {
	ExecutionEnvironment
	result ExecResult
	// platform is what Platform reports; empty keeps the original "test"
	// fixture value so pre-existing cases are unaffected.
	platform      string
	gotCommand    string
	gotTimeoutMS  int
	gotWorkingDir string
}

func (e *shellOnlyEnv) Platform() string {
	if e.platform == "" {
		return "test"
	}
	return e.platform
}

func (e *shellOnlyEnv) ExecCommand(_ context.Context, command string, timeoutMS int, workingDir string, _ map[string]string) (ExecResult, error) {
	e.gotCommand = command
	e.gotTimeoutMS = timeoutMS
	e.gotWorkingDir = workingDir
	return e.result, nil
}

// TestRunGitRunsUnderTheTestProcessGitConfig pins TestMain's git isolation at
// RunGit on the local environment, which spawns git with the process
// environment: TestMain's gittest.IsolateProcess must reach it.
func TestRunGitRunsUnderTheTestProcessGitConfig(t *testing.T) {
	t.Parallel()
	gittest.RequireIsolated(t, func(dir string, args ...string) (string, error) {
		res, err := RunGit(t.Context(), NewLocalExecutionEnvironment(dir), dir, 0, args...)
		if err == nil && res.ExitCode != 0 {
			err = fmt.Errorf("git %v: exit %d", args, res.ExitCode)
		}
		return res.Stdout, err
	})
}

// RunGit finds git through the absolute entries of PATH, wherever an empty or
// relative entry sits. With no absolute entry to use, git does not start.
func TestRunGitUsesOnlyAbsolutePathEntries(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the git fixtures are POSIX scripts")
	}
	root := realTempDir(t)
	tools := realTempDir(t)
	if err := os.Mkdir(filepath.Join(root, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeExecFixture(t, filepath.Join(root, "git"), "#!/bin/sh\nprintf root\n")
	writeExecFixture(t, filepath.Join(root, "bin", "git"), "#!/bin/sh\nprintf bin\n")
	writeExecFixture(t, filepath.Join(tools, "git"), "#!/bin/sh\nprintf tools\n")
	t.Chdir(root)

	sep := string(os.PathListSeparator)
	for name, entry := range map[string]string{"empty": "", "dot": ".", "named": "bin"} {
		t.Run(name+" entry before an absolute one", func(t *testing.T) {
			t.Setenv("PATH", entry+sep+tools)
			res, err := RunGit(t.Context(), NewLocalExecutionEnvironment(root), root, 5000, "version")
			if err != nil || res.Stdout != "tools" {
				t.Fatalf("RunGit = %q, %v, want the git in the absolute entry", res.Stdout, err)
			}
		})
		t.Run(name+" entry alone", func(t *testing.T) {
			t.Setenv("PATH", entry+sep+entry)
			res, err := RunGit(t.Context(), NewLocalExecutionEnvironment(root), root, 5000, "version")
			if !errors.Is(err, exec.ErrDot) || res.Stdout != "" {
				t.Fatalf("RunGit = %q, %v, want exec.ErrDot and no output", res.Stdout, err)
			}
		})
	}
}

// Only an executable file is a program, so the search passes over anything else
// of that name.
func TestRunGitPassesOverEntriesThatHoldNoProgram(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the git fixtures are POSIX scripts")
	}
	directory, plain, tools := realTempDir(t), realTempDir(t), realTempDir(t)
	if err := os.Mkdir(filepath.Join(directory, "git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(plain, "git"), "#!/bin/sh\nprintf plain\n")
	writeExecFixture(t, filepath.Join(tools, "git"), "#!/bin/sh\nprintf tools\n")
	for name, first := range map[string]string{"directory": directory, "file that isn't executable": plain} {
		t.Run(name, func(t *testing.T) {
			// Only the login shell's PATH holds git, so os/exec's own search
			// of this process's PATH can't stand in for a missed one.
			t.Setenv("PATH", t.TempDir())
			env := NewLocalExecutionEnvironment(tools)
			env.LoginPATH = first + string(os.PathListSeparator) + tools
			res, err := RunGit(t.Context(), env, tools, 5000, "version")
			if err != nil || res.Stdout != "tools" {
				t.Fatalf("RunGit = %q, %v, want the executable git", res.Stdout, err)
			}
		})
	}
}

func TestExecArgvRunsAProgramNamedByPathFromTheWorkingDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fixtures are POSIX scripts")
	}
	root, tools := realTempDir(t), realTempDir(t)
	writeExecFixture(t, filepath.Join(root, "build.sh"), "#!/bin/sh\nprintf root\n")
	writeExecFixture(t, filepath.Join(tools, "build.sh"), "#!/bin/sh\nprintf tools\n")
	env := NewLocalExecutionEnvironment(root)
	t.Cleanup(env.Cleanup)
	res, err := env.ExecArgv(t.Context(), "./build.sh", nil, 0, "", map[string]string{"PATH": tools})
	if err != nil || res.Stdout != "root" {
		t.Fatalf("ExecArgv = %q, %v, want the program in the working directory", res.Stdout, err)
	}
}

// The file tools write where a command could: under bubblewrap a command sees
// the worktree registry read-only, but for its own worktree's entry.

// registryEnv returns an environment that may write to a whole repository with
// linked worktrees "own" and "other", working in the main checkout or, when cwd
// names one, in that worktree. It also returns the main checkout.
func registryEnv(t *testing.T, cwd string) (env *LocalExecutionEnvironment, main string) {
	t.Helper()
	home := realTempDir(t)
	main = filepath.Join(home, "main")
	if err := os.Mkdir(main, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, main, "init", "-q")
	gittest.Run(t, main, "commit", "-q", "--allow-empty", "-m", "start")
	for _, lane := range []string{"own", "other"} {
		gittest.Run(t, main, "worktree", "add", "-q", filepath.Join(main, ".worktrees", lane))
	}
	if cwd != "" {
		cwd = filepath.Join(".worktrees", cwd)
	}
	policy := sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite, ExtraWritableRoots: []string{main}}
	return sbTestEnv(t, policy, sbTestHost(home), filepath.Join(main, cwd)), main
}

func requireGitProtected(t *testing.T, mutations map[string]error) {
	t.Helper()
	for name, err := range mutations {
		var denied *sandbox.DeniedError
		if !errors.As(err, &denied) || denied.ReasonKind != sandbox.DenialGitProtected {
			t.Errorf("%s = %v, want a protected git surface", name, err)
		}
	}
}

func TestFileToolsFollowTheReadOnlyWorktreeRegistry(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ cwd, target string }{
		"an entry, from the main checkout":                {"", "own/HEAD"},
		"a new file, from the main checkout":              {"", "own/new"},
		"a new entry, from the main checkout":             {"", "new"},
		"another entry, from a linked worktree":           {"own", "other/HEAD"},
		"a new file in one, from a linked worktree":       {"own", "other/new"},
		"a new entry, from a linked worktree":             {"own", "new"},
		"an entry of a like name, from a linked worktree": {"own", "own2"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env, main := registryEnv(t, tc.cwd)
			path := filepath.Join(main, ".git", "worktrees", filepath.FromSlash(tc.target))
			plain := filepath.Join(main, "plain")
			writeTestFile(t, plain, "x")
			_, write := env.WriteFile(path, "x")
			_, edit := env.EditFile(path, "a", "b", false)
			approved := env.WithSandboxInvocationGrant(path, path).(*LocalExecutionEnvironment)
			requireGitProtected(t, map[string]error{
				"write":            write,
				"edit":             edit,
				"write raw":        env.WriteFileRaw(path, nil, 0o644),
				"write node":       env.WriteNodeFile(path, nil, 0o644, false, false),
				"append":           env.AppendNodeFile(path, nil, 0o644, false, false),
				"make directory":   env.MkdirNode(path+".d", 0o755, false, false),
				"make directories": env.MkdirNode(filepath.Join(path+".d", "e"), 0o755, false, true),
				"rename from":      env.RenamePath(path, filepath.Join(main, "moved")),
				"rename to":        env.RenameNode(plain, path),
				"unlink":           env.UnlinkNode(path),
				"remove":           env.RemovePath(path),
				"remove tree":      env.RmNode(path, true, false),
				"approved write":   approved.WriteFileRaw(path, nil, 0o644),
			})
		})
	}
}

func TestFileToolsKeepTheWorktreeRegistryInPlace(t *testing.T) {
	t.Parallel()
	for _, dir := range []string{".git/worktrees", ".git/worktrees/own", ".git/worktrees/other"} {
		t.Run(dir, func(t *testing.T) {
			t.Parallel()
			env, main := registryEnv(t, "own")
			dir := filepath.Join(main, filepath.FromSlash(dir))
			requireGitProtected(t, map[string]error{
				"rename":      env.RenamePath(dir, filepath.Join(main, "moved")),
				"remove tree": env.RmNode(dir, true, false),
			})
		})
	}
}

func TestFileToolsWriteInTheirOwnWorktreeEntry(t *testing.T) {
	t.Parallel()
	env, main := registryEnv(t, "own")
	entry := filepath.Join(main, ".git", "worktrees", "own")
	if err := errors.Join(
		env.WriteFileRaw(filepath.Join(entry, "note"), nil, 0o644),
		env.WriteFileRaw(filepath.Join(entry, "dir", "note"), nil, 0o644),
		env.MkdirNode(filepath.Join(entry, "dir", "sub"), 0o755, false, true),
		env.RenamePath(filepath.Join(entry, "note"), filepath.Join(entry, "dir", "moved")),
		env.RmNode(filepath.Join(entry, "dir"), true, false),
	); err != nil {
		t.Errorf("writing in the session's own entry: %v", err)
	}
	if err := env.WriteFileRaw(filepath.Join(main, ".worktrees", "other", "file"), nil, 0o644); err != nil {
		t.Errorf("writing a file of another worktree: %v", err)
	}
}

// Evener's own worktree operations edit the registry through this policy.
func TestControlPolicyFileToolsWriteInTheWorktreeRegistry(t *testing.T) {
	t.Parallel()
	for _, cwd := range []string{"", "own"} {
		env, main := registryEnv(t, cwd)
		control := env.WithControlPolicy(main)
		t.Cleanup(control.Cleanup)
		marker := filepath.Join(main, ".git", "worktrees", "other", "marker")
		if err := errors.Join(control.WriteFileRaw(marker, nil, 0o644), control.RemovePath(marker)); err != nil {
			t.Errorf("from %q: %v", cwd, err)
		}
	}
}
