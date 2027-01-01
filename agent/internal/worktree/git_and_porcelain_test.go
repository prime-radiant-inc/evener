package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testfs"
)

// The shell fallback can return an execution error even with a zero exit code.
type gitCommandEnv struct {
	agenttest.DenyEnv
	result  execenv.ExecResult
	err     error
	command string
}

func (e *gitCommandEnv) ExecCommand(_ context.Context, command string, _ int, _ string, _ map[string]string) (execenv.ExecResult, error) {
	e.command = command
	return e.result, e.err
}

func TestGitRunner_MapsEnvironmentResult(t *testing.T) {
	t.Parallel()
	env := &gitCommandEnv{}
	run := NewGitRunner(t.Context(), env)

	env.result = execenv.ExecResult{Stdout: "clean\n", ExitCode: 0}
	stdout, err := run("status", "--short")
	if err != nil || stdout != "clean\n" {
		t.Fatalf("successful git = (%q, %v)", stdout, err)
	}
	if want := "git -c core.hooksPath=/dev/null -c core.fsmonitor=false status --short"; env.command != want {
		t.Fatalf("git command = %q, want %q", env.command, want)
	}

	env.result = execenv.ExecResult{Stdout: "partial", Stderr: "bad ref\n", ExitCode: 7}
	args := []string{"show-ref", "--verify", "refs/heads/lane"}
	stdout, err = run(args...)
	var gitErr *gitCmdError
	if stdout != "partial" || !errors.As(err, &gitErr) || gitErr.ExitCode() != 7 ||
		!slices.Equal(gitErr.args, args) || gitErr.stderr != strings.TrimSpace(env.result.Stderr) {
		t.Fatalf("failing git = (%q, %v)", stdout, err)
	}
}

func TestGitRunner_ExitZeroButErrorPropagates(t *testing.T) {
	t.Parallel()
	env := &gitCommandEnv{result: execenv.ExecResult{Stdout: "partial\n"}, err: errors.New("wait: unexpected I/O error")}
	out, err := NewGitRunner(t.Context(), env)("status")
	if !errors.Is(err, env.err) || out != env.result.Stdout {
		t.Fatalf("git with exit=0 and an execution error = (%q, %v)", out, err)
	}
}

func TestGitCmdError(t *testing.T) {
	t.Parallel()
	t.Run("with stderr", func(t *testing.T) {
		err := &gitCmdError{code: 1, args: []string{"status"}, stderr: "not a repo"}
		for _, field := range []string{strings.Join(err.args, " "), strconv.Itoa(err.code), err.stderr} {
			if !strings.Contains(err.Error(), field) {
				t.Fatalf("git diagnostic %q lost %q", err, field)
			}
		}
	})
	t.Run("without stderr", func(t *testing.T) {
		err := &gitCmdError{code: 128, args: []string{"checkout"}}
		if !strings.HasSuffix(err.Error(), strconv.Itoa(err.code)) {
			t.Fatalf("expected diagnostic to end at exit code: %q", err)
		}
	})
	t.Run("ExitCode method", func(t *testing.T) {
		err := &gitCmdError{code: 42, args: []string{"log"}}
		if err.ExitCode() != 42 {
			t.Fatalf("ExitCode = %d, want 42", err.ExitCode())
		}
	})
}

// Supply stream cap flags at the argv boundary without generating huge files.
type gitCaptureEnv struct {
	agenttest.DenyEnv
	result     execenv.ExecResult
	args       []string
	timeoutMS  int
	workingDir string
}

func (e *gitCaptureEnv) ExecArgv(_ context.Context, program string, args []string, timeoutMS int, workingDir string, _ map[string]string) (execenv.ExecResult, error) {
	e.args = append([]string{program}, args...)
	e.timeoutMS, e.workingDir = timeoutMS, workingDir
	return e.result, nil
}

func checkGitCapture(t *testing.T, result execenv.ExecResult, wantErr error, args ...string) {
	t.Helper()
	env := &gitCaptureEnv{result: result}
	out, err := NewGitRunner(t.Context(), env)(args...)
	if env.timeoutMS != 300_000 || env.workingDir != "" {
		t.Fatalf("managed git timeout = %d ms, directory override = %q", env.timeoutMS, env.workingDir)
	}
	want := append([]string{"git", "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false"}, args...)
	if !slices.Equal(env.args, want) || !errors.Is(err, wantErr) || out != result.Stdout {
		t.Fatalf("%q = (%q, %v), want %q = (%q, %v)", env.args, out, err, want, result.Stdout, wantErr)
	}
}

func TestGitRunnerRefusesATruncatedPorcelainCapture(t *testing.T) {
	t.Parallel()
	checkGitCapture(t, execenv.ExecResult{Stdout: "worktree /x\n", StdoutTruncated: true}, execenv.ErrOutputTruncated, "worktree", "list", "--porcelain")
}

func TestGitRunnerLetsAParsedCommandThroughWhenOnlyStderrTrippedTheCap(t *testing.T) {
	t.Parallel()
	checkGitCapture(t, execenv.ExecResult{Stdout: "worktree /x\n", StderrTruncated: true}, nil, "worktree", "list", "--porcelain")
	checkGitCapture(t, execenv.ExecResult{Stdout: "worktree /x\n", StdoutTruncated: true}, execenv.ErrOutputTruncated, "worktree", "list", "--porcelain")
}

func TestGitRunnerPreservesATruncatedMutation(t *testing.T) {
	t.Parallel()
	checkGitCapture(t, execenv.ExecResult{Stdout: "Preparing worktree\n[... 9 bytes omitted ...]\nhint: done\n", StdoutTruncated: true}, nil,
		"worktree", "add", "--lock", "--reason", "r", "-b", "b", "--", "/p", "base")
	checkGitCapture(t, execenv.ExecResult{Stdout: "locked\n", StdoutTruncated: true}, nil, "worktree", "lock", "--reason", "m", "/p")
	checkGitCapture(t, execenv.ExecResult{Stdout: "worktree /x\n", StdoutTruncated: true}, execenv.ErrOutputTruncated, "worktree", "list", "--porcelain")
}

func TestShortSHA(t *testing.T) {
	t.Parallel()
	tests := []struct {
		input, want string
	}{
		{"abcdef1234567890", "abcdef123456"},
		{"abcdef", "abcdef"},
		{"", ""},
		{"abcdef123456", "abcdef123456"},  // exactly 12
		{"abcdef1234567", "abcdef123456"}, // 13 chars
	}
	for _, tt := range tests {
		if got := ShortSHA(tt.input); got != tt.want {
			t.Errorf("ShortSHA(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

func TestShortSHA_UntruncatedWhenShort(t *testing.T) {
	t.Parallel()
	cases := []string{"", "abc", "0123456789ab"} // len 0, 3, 12 (== the cutoff)
	for _, c := range cases {
		if got := ShortSHA(c); got != c {
			t.Errorf("ShortSHA(%q) = %q, want unchanged", c, got)
		}
	}
	if got := ShortSHA("0123456789abcdef"); got != "0123456789ab" {
		t.Errorf("ShortSHA(16 chars) = %q, want the first 12", got)
	}
}

// runGit runs git with dir as its working directory, failing the test on a
// non-zero exit so fixture setup errors surface immediately rather than as a
// confusing downstream assertion failure.
func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := runGitRaw(dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func runGitRaw(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(cmd.Env,
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		"HOME="+dir,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("git %s: %w\n%s", strings.Join(args, " "), err, out)
	}
	return string(out), nil
}

// buildPorcelainFixture spins up a real git repo (git 2.43, the version this
// package is developed against) with one worktree of each kind the parser
// must handle: a plain branch worktree, a detached-HEAD worktree, a
// worktree locked with a reason containing spaces, one locked with a reason
// containing a newline (which git C-quotes — spec §5), and one made
// prunable by moving its directory away without telling git (mirrors a
// user/OS deleting a worktree's directory out from under git, which is what
// makes `prunable` show up in real porcelain output — never `git worktree
// remove`, which would just deregister it cleanly). It returns the raw
// `git worktree list --porcelain` output plus the repo's canonical root so
// callers can build expectations.
func buildPorcelainFixture(t *testing.T) (porcelain, repoRoot string) {
	t.Helper()
	base := testfs.CanonicalTempDir(t)
	repo := filepath.Join(base, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	// The base is canonical, so repo is already the spelling git registers
	// (macOS t.TempDir() lands under /var, a symlink to /private/var) and the
	// porcelain entries parsed below compare equal against it.
	runGit(t, repo, "init", "-q", "-b", "main")
	runGit(t, repo, "config", "user.email", "test@example.com")
	runGit(t, repo, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(repo, "f.txt"), []byte("hi\n"), 0o644); err != nil {
		t.Fatalf("write f.txt: %v", err)
	}
	runGit(t, repo, "add", "f.txt")
	runGit(t, repo, "commit", "-q", "-m", "init")

	runGit(t, repo, "worktree", "add", "-q", "wt-branch", "-b", "branch1")
	runGit(t, repo, "worktree", "add", "-q", "--detach", "wt-detached")
	runGit(t, repo, "worktree", "add", "-q", "wt-locked-space", "-b", "branch2")
	runGit(t, repo, "worktree", "lock", "wt-locked-space", "--reason", "reason with spaces")
	runGit(t, repo, "worktree", "add", "-q", "wt-locked-newline", "-b", "branch3")
	runGit(t, repo, "worktree", "lock", "wt-locked-newline", "--reason", "line one\nline two")
	runGit(t, repo, "worktree", "add", "-q", "wt-prunable", "-b", "branch4")
	if err := os.Rename(filepath.Join(repo, "wt-prunable"), filepath.Join(base, "wt-prunable-moved-away")); err != nil {
		t.Fatalf("move wt-prunable away: %v", err)
	}

	out := runGit(t, repo, "worktree", "list", "--porcelain")
	return out, repo
}

func TestParsePorcelain_RealGitFixture(t *testing.T) {
	t.Parallel()
	out, repo := buildPorcelainFixture(t)
	entries := ParsePorcelain(out)

	byPath := make(map[string]PorcelainEntry, len(entries))
	for _, e := range entries {
		byPath[e.Path] = e
	}
	if len(entries) != 6 {
		t.Fatalf("got %d entries, want 6 (raw output:\n%s)", len(entries), out)
	}

	main, ok := byPath[repo]
	if !ok {
		t.Fatalf("no entry for main worktree %q; entries: %+v", repo, entries)
	}
	if main.Bare {
		t.Errorf("main worktree: Bare = true, want false")
	}
	if main.Branch != "refs/heads/main" {
		t.Errorf("main worktree: Branch = %q, want refs/heads/main", main.Branch)
	}
	if main.Head == "" {
		t.Errorf("main worktree: Head is empty")
	}

	branchEntry, ok := byPath[filepath.Join(repo, "wt-branch")]
	if !ok {
		t.Fatalf("no entry for wt-branch")
	}
	if branchEntry.Branch != "refs/heads/branch1" {
		t.Errorf("wt-branch: Branch = %q, want refs/heads/branch1", branchEntry.Branch)
	}
	if branchEntry.Detached || branchEntry.Locked || branchEntry.Prunable {
		t.Errorf("wt-branch: unexpected flags set: %+v", branchEntry)
	}

	detached, ok := byPath[filepath.Join(repo, "wt-detached")]
	if !ok {
		t.Fatalf("no entry for wt-detached")
	}
	if !detached.Detached {
		t.Errorf("wt-detached: Detached = false, want true")
	}
	if detached.Branch != "" {
		t.Errorf("wt-detached: Branch = %q, want empty", detached.Branch)
	}

	lockedSpace, ok := byPath[filepath.Join(repo, "wt-locked-space")]
	if !ok {
		t.Fatalf("no entry for wt-locked-space")
	}
	if !lockedSpace.Locked {
		t.Errorf("wt-locked-space: Locked = false, want true")
	}
	if lockedSpace.LockReason != "reason with spaces" {
		t.Errorf("wt-locked-space: LockReason = %q, want %q", lockedSpace.LockReason, "reason with spaces")
	}

	lockedNewline, ok := byPath[filepath.Join(repo, "wt-locked-newline")]
	if !ok {
		t.Fatalf("no entry for wt-locked-newline")
	}
	if !lockedNewline.Locked {
		t.Errorf("wt-locked-newline: Locked = false, want true")
	}
	if lockedNewline.LockReason != "line one\nline two" {
		t.Errorf("wt-locked-newline: LockReason = %q, want %q", lockedNewline.LockReason, "line one\nline two")
	}

	prunable, ok := byPath[filepath.Join(repo, "wt-prunable")]
	if !ok {
		t.Fatalf("no entry for wt-prunable")
	}
	if !prunable.Prunable {
		t.Errorf("wt-prunable: Prunable = false, want true")
	}
	if prunable.PrunableReason == "" {
		t.Errorf("wt-prunable: PrunableReason is empty")
	}
}

func TestParsePorcelain_BareRepo(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	repo := filepath.Join(base, "bare.git")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	runGit(t, repo, "init", "-q", "--bare", "-b", "main")
	out := runGit(t, repo, "worktree", "list", "--porcelain")

	entries := ParsePorcelain(out)
	if len(entries) != 1 {
		t.Fatalf("got %d entries, want 1 (raw:\n%s)", len(entries), out)
	}
	if !entries[0].Bare {
		t.Errorf("bare repo entry: Bare = false, want true")
	}
}

func TestParsePorcelain_QuotedReasonWithEscapes(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	// See buildPorcelainFixture: repo must be symlink-resolved to compare
	// equal against git's own (canonicalized) porcelain path entries.
	if resolved, err := filepath.EvalSymlinks(repo); err == nil {
		repo = resolved
	}
	runGit(t, repo, "init", "-q", "-b", "main")
	runGit(t, repo, "config", "user.email", "test@example.com")
	runGit(t, repo, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(repo, "f.txt"), []byte("hi\n"), 0o644); err != nil {
		t.Fatalf("write f.txt: %v", err)
	}
	runGit(t, repo, "add", "f.txt")
	runGit(t, repo, "commit", "-q", "-m", "init")
	runGit(t, repo, "worktree", "add", "-q", "wt-quote", "-b", "branchq")
	reason := "he said \"hi\" and used a \\backslash\\ and a\ttab"
	runGit(t, repo, "worktree", "lock", "wt-quote", "--reason", reason)

	out := runGit(t, repo, "worktree", "list", "--porcelain")
	if !strings.Contains(out, `locked "he said \"hi\" and used a \\backslash\\ and a\tt`) {
		t.Fatalf("fixture sanity check failed; raw porcelain locked line not C-quoted as expected:\n%s", out)
	}

	entries := ParsePorcelain(out)
	var found *PorcelainEntry
	for i := range entries {
		if entries[i].Path == filepath.Join(repo, "wt-quote") {
			found = &entries[i]
		}
	}
	if found == nil {
		t.Fatalf("no entry for wt-quote")
	}
	if found.LockReason != reason {
		t.Errorf("LockReason = %q, want %q", found.LockReason, reason)
	}
}

func TestCUnquote(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"plain unquoted passes through", "reason with spaces", "reason with spaces"},
		{"empty string", "", ""},
		{"simple quoted no escapes", `"hello"`, "hello"},
		{"newline escape", `"line one\nline two"`, "line one\nline two"},
		{"tab escape", `"a\tb"`, "a\tb"},
		{"quote escape", `"he said \"hi\""`, `he said "hi"`},
		{"backslash escape", `"a\\b"`, `a\b`},
		{"octal escape", `"bell\001end"`, "bell\x01end"},
		{"multibyte via octal (café)", `"caf\303\251"`, "café"},
		{"unquoted string that merely starts with a quote char is untouched", `"unterminated`, `"unterminated`},
		{"unrecognized escape is preserved verbatim", `"a\zb"`, `a\zb`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := CUnquote(c.in)
			if got != c.want {
				t.Errorf("CUnquote(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

func TestParsePorcelain_EmptyInput(t *testing.T) {
	if got := ParsePorcelain(""); len(got) != 0 {
		t.Errorf("ParsePorcelain(\"\") = %+v, want empty", got)
	}
}

// recordingRunner is a GitRunner that records every argv it is handed and
// replies with a canned porcelain listing.
func recordingRunner(calls *[]string, porcelain string) GitRunner {
	return func(args ...string) (string, error) {
		*calls = append(*calls, strings.Join(args, " "))
		if len(args) >= 2 && args[0] == "worktree" && args[1] == "list" {
			return porcelain, nil
		}
		return "", nil
	}
}

const twoLanePorcelain = "worktree /repo\nHEAD aaa\nbranch refs/heads/main\n\n" +
	"worktree /repo/wt/lane-a\nHEAD bbb\nbranch refs/heads/lane-a\nlocked evener:dlg:s1:d1\n\n" +
	"worktree /repo/wt/lane-b\nHEAD ccc\nbranch refs/heads/lane-b\n\n"

// Repeated reads with no intervening mutation must shell out once. This is the
// whole point: a close pass over N lanes ran `git worktree list` N times.
func TestPorcelainCacheReusesListingWithinAPass(t *testing.T) {
	t.Parallel()
	var calls []string
	run := CachePorcelain(recordingRunner(&calls, twoLanePorcelain))

	for range 5 {
		if _, err := ReadPorcelain(run); err != nil {
			t.Fatalf("ReadPorcelain: %v", err)
		}
	}

	if got := listCalls(calls); got != 1 {
		t.Fatalf("worktree list ran %d times, want 1", got)
	}
}

// A mutation invalidates the cache: the next read must see fresh state, or a
// dispose loop would judge later lanes against the worktree layout as it was
// before earlier lanes were removed.
func TestPorcelainCacheInvalidatesOnMutation(t *testing.T) {
	t.Parallel()
	for _, mutation := range [][]string{
		{"worktree", "remove", "--", "/repo/wt/lane-a"},
		{"worktree", "add", "/repo/wt/lane-c"},
		{"worktree", "unlock", "/repo/wt/lane-a"},
		{"worktree", "lock", "--reason", "evener:dlg:s1:d1", "/repo/wt/lane-b"},
		{"worktree", "prune"},
	} {
		t.Run(strings.Join(mutation, "_"), func(t *testing.T) {
			t.Parallel()
			var calls []string
			run := CachePorcelain(recordingRunner(&calls, twoLanePorcelain))

			if _, err := ReadPorcelain(run); err != nil {
				t.Fatal(err)
			}
			if _, err := run(mutation...); err != nil {
				t.Fatal(err)
			}
			if _, err := ReadPorcelain(run); err != nil {
				t.Fatal(err)
			}

			if got := listCalls(calls); got != 2 {
				t.Fatalf("worktree list ran %d times, want 2 (mutation must invalidate)", got)
			}
		})
	}
}

// Only worktree-state mutations invalidate. A read-only query alongside the
// listing must not throw the cache away, or the fix buys nothing on the paths
// that interleave reads.
func TestPorcelainCacheSurvivesReadOnlyCommands(t *testing.T) {
	t.Parallel()
	var calls []string
	run := CachePorcelain(recordingRunner(&calls, twoLanePorcelain))

	if _, err := ReadPorcelain(run); err != nil {
		t.Fatal(err)
	}
	for _, readOnly := range [][]string{
		{"rev-parse", "HEAD"},
		{"status", "--porcelain"},
		{"show-ref", "--verify", "refs/heads/lane-a"},
		{"merge-base", "--is-ancestor", "aaa", "bbb"},
		{"worktree", "list", "--porcelain"},
	} {
		if _, err := run(readOnly...); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ReadPorcelain(run); err != nil {
		t.Fatal(err)
	}

	if got := listCalls(calls); got != 1 {
		t.Fatalf("worktree list ran %d times, want 1: read-only commands must not invalidate", got)
	}
}

// A command that mutates refs or the working tree can change what the porcelain
// listing reports (HEAD, branch), so those invalidate too.
func TestPorcelainCacheInvalidatesOnRefMutation(t *testing.T) {
	t.Parallel()
	for _, mutation := range [][]string{
		{"branch", "-D", "lane-a"},
		{"checkout", "-b", "lane-d"},
		{"commit", "-m", "x"},
		{"merge", "lane-a"},
		{"switch", "main"},
		{"reset", "--hard"},
	} {
		t.Run(mutation[0], func(t *testing.T) {
			t.Parallel()
			var calls []string
			run := CachePorcelain(recordingRunner(&calls, twoLanePorcelain))
			if _, err := ReadPorcelain(run); err != nil {
				t.Fatal(err)
			}
			if _, err := run(mutation...); err != nil {
				t.Fatal(err)
			}
			if _, err := ReadPorcelain(run); err != nil {
				t.Fatal(err)
			}
			if got := listCalls(calls); got != 2 {
				t.Fatalf("worktree list ran %d times, want 2", got)
			}
		})
	}
}

// A failed listing must not be cached as a success: the next read has to retry.
func TestPorcelainCacheDoesNotCacheErrors(t *testing.T) {
	t.Parallel()
	var calls []string
	fail := true
	run := CachePorcelain(func(args ...string) (string, error) {
		calls = append(calls, strings.Join(args, " "))
		if fail {
			return "", errors.New("boom")
		}
		return twoLanePorcelain, nil
	})

	if _, err := ReadPorcelain(run); err == nil {
		t.Fatal("first read succeeded, want the runner's error")
	}
	fail = false
	entries, err := ReadPorcelain(run)
	if err != nil {
		t.Fatalf("retry after failure: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("entries = %d, want 3", len(entries))
	}
	if got := listCalls(calls); got != 2 {
		t.Fatalf("worktree list ran %d times, want 2: a failed listing must not be cached", got)
	}
}

// The cached listing must parse to exactly what the uncached one does — the
// cache is a call-count optimization, never a change in reported state.
func TestPorcelainCacheReturnsSameEntriesAsUncached(t *testing.T) {
	t.Parallel()
	var direct, cached []string
	plain := recordingRunner(&direct, twoLanePorcelain)
	run := CachePorcelain(recordingRunner(&cached, twoLanePorcelain))

	want, err := ReadPorcelain(plain)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ReadPorcelain(run)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("cached %d entries, uncached %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("entry %d: cached %+v, uncached %+v", i, got[i], want[i])
		}
	}
}

// A nil runner must stay nil rather than becoming a non-nil wrapper that panics
// on first use.
func TestCachingWorktreeRunnerNilPassesThrough(t *testing.T) {
	t.Parallel()
	if CachePorcelain(nil) != nil {
		t.Fatal("wrapping a nil runner produced a non-nil runner")
	}
}

func TestIsWorktreeListPreserving(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		args []string
		want bool
	}{
		{"nil", nil, true},
		{"empty", []string{}, true},
		{"symbolic_ref_read", []string{"symbolic-ref", "--short", "HEAD"}, true},
		{"symbolic_ref_write", []string{"symbolic-ref", "-q", "HEAD", "refs/heads/x"}, false},
		{"worktree_remove", []string{"worktree", "remove", "lane"}, false},
		{"worktree_bare", []string{"worktree"}, false},
		{"read_only_cmd", []string{"status", "--porcelain"}, true},
		{"mutating_cmd", []string{"checkout", "main"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := isWorktreeListPreserving(tc.args); got != tc.want {
				t.Fatalf("isWorktreeListPreserving(%v) = %v, want %v", tc.args, got, tc.want)
			}
		})
	}
}

func listCalls(calls []string) int {
	n := 0
	for _, c := range calls {
		if strings.HasPrefix(c, "worktree list") {
			n++
		}
	}
	return n
}

func TestRemovedRecordClaimsBranchButNotReplacementCheckout(t *testing.T) {
	root, base := initRepo(t)
	project := identifier.Project{ID: "project", CanonicalPath: root}
	state := testfs.CanonicalTempDir(t)
	records := filepath.Join(state, "worktrees")
	meta := MetaDir(filepath.Join(records, project.ID))
	if err := os.MkdirAll(meta, 0o755); err != nil {
		t.Fatal(err)
	}
	sc := Sidecar{Name: "lane", Path: filepath.Join(root, "lane"), OriginalRoot: root, Branch: "kept", WorktreeRemoved: true}
	if err := WriteSidecarExcl(meta, sc.Name, sc); err != nil {
		t.Fatal(err)
	}
	if dir, got, err := LaneRecord(state, sc.Name, sc.Path); err != nil || dir != meta || got != sc {
		t.Fatalf("remaining branch: %q, %+v, %v", dir, got, err)
	}
	addWorktree(t, root, sc.Name, base)
	if _, _, err := LaneRecord(state, sc.Name, sc.Path); !os.IsNotExist(err) {
		t.Fatalf("replacement record: %v", err)
	}
	idx := ReadIndex(makeGitRunner(t, root), records, project, "")
	if path, record := idx.ByName(sc.Name); path != filepath.Join(idx.CreateDir, sc.Name) || record != nil || idx.Records(sc.Path) {
		t.Fatalf("replacement claimed: %q, %+v", path, record)
	}
}

func TestMetaDirForProject(t *testing.T) {
	t.Parallel()
	result := MetaDir("/project/dir")
	if result != filepath.Join("/project/dir", ".meta") { //nolint:gocritic // test needs absolute path
		t.Fatalf("metaDir = %q", result)
	}
}

func TestRelPathUnderManagedDir(t *testing.T) {
	t.Parallel()
	t.Run("under", func(t *testing.T) {
		dir := t.TempDir()
		sub := filepath.Join(dir, "subdir")
		if err := os.MkdirAll(sub, 0755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		rel, ok := relPathUnderManagedDir(CanonicalOrClean(sub), dir)
		if !ok || rel != "subdir" {
			t.Fatalf("rel=%q ok=%v", rel, ok)
		}
	})
	t.Run("equal (not ok)", func(t *testing.T) {
		dir := t.TempDir()
		_, ok := relPathUnderManagedDir(dir, dir)
		if ok {
			t.Fatalf("expected ok=false for equal paths")
		}
	})
	t.Run("not under", func(t *testing.T) {
		dir1 := t.TempDir()
		dir2 := t.TempDir()
		_, ok := relPathUnderManagedDir(dir1, dir2)
		if ok {
			t.Fatalf("expected ok=false for unrelated paths")
		}
	})
}

func TestIsUnderManagedDir(t *testing.T) {
	t.Parallel()
	t.Run("under", func(t *testing.T) {
		dir := t.TempDir()
		sub := filepath.Join(dir, "sub")
		if err := os.MkdirAll(sub, 0755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if !UnderManagedDir(CanonicalOrClean(sub), dir) {
			t.Fatalf("expected true for path under dir")
		}
	})
	t.Run("not under", func(t *testing.T) {
		dir1 := t.TempDir()
		dir2 := t.TempDir()
		if UnderManagedDir(dir1, dir2) {
			t.Fatalf("expected false for unrelated paths")
		}
	})
	t.Run("equal", func(t *testing.T) {
		dir := t.TempDir()
		if UnderManagedDir(dir, dir) {
			t.Fatalf("expected false for equal paths")
		}
	})
}

// TestRelPathUnderManagedDir_RelErrorReturnsFalse covers
// relPathUnderManagedDir's own filepath.Rel error branch: mismatched
// absolute/relative arguments (Rel refuses to relate a relative path to an
// absolute one) must report ok=false rather than propagate the error or
// panic. Every real production caller always passes two absolute,
// already-canonicalized paths, so this is only reachable via a direct call
// with deliberately mismatched inputs, exactly as exercised here.
func TestRelPathUnderManagedDir_RelErrorReturnsFalse(t *testing.T) {
	t.Parallel()
	_, ok := relPathUnderManagedDir("relative/path", "/absolute/dir")
	if ok {
		t.Fatalf("relPathUnderManagedDir with mismatched absolute/relative args: ok=true, want false")
	}
}

// TestCovProjectIsGitCheckout covers ProjectIsGitCheckout.
func TestCovProjectIsGitCheckout(t *testing.T) {
	t.Parallel()
	// Empty canonical path — false.
	if ProjectIsGitCheckout(identifier.Project{}) {
		t.Fatal("empty project should return false")
	}

	// Non-git directory — false.
	dir := t.TempDir()
	if ProjectIsGitCheckout(identifier.Project{CanonicalPath: dir}) {
		t.Fatal("non-git dir should return false")
	}

	// Git directory — true.
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !ProjectIsGitCheckout(identifier.Project{CanonicalPath: dir}) {
		t.Fatal("git dir should return true")
	}
}

// TestCovProjectIsGitCheckout_NoPath covers ProjectIsGitCheckout with empty path.
func TestCovProjectIsGitCheckout_NoPath(t *testing.T) {
	t.Parallel()
	if ProjectIsGitCheckout(identifier.Project{}) {
		t.Fatal("empty project should return false")
	}
}
