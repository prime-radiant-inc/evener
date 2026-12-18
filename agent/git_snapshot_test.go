package agent

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/llm"
)

// TestGitExecBudgetUnderTestExceedsProductionBound pins the #4138 fix: under
// `go test` the git exec bound is the named gitTestExecTimeout tripwire, never
// the production 2s bound that a load-starved `git log` outran, dropping the
// snapshot's commit titles (the reported
// TestPromptDataTypedInputs/root_interactive_anthropic failure).
//
// gitExecTimeoutMS is the value every exec actually receives, so this asserts
// the bound in force, not a constant restated. A behavioral guard — hold a real
// git log open past the bound — needs >2s of wall time against
// testing-budget.json's 3s per-test ceiling; #4138 demonstrates that path with a
// PATH `git` shim instead.
func TestGitExecBudgetUnderTestExceedsProductionBound(t *testing.T) {
	t.Parallel()
	if gitProductionExecTimeout != 2*time.Second {
		t.Fatalf("gitProductionExecTimeout = %v, want 2s: the production launch bound changed", gitProductionExecTimeout)
	}
	productionMS := int(gitProductionExecTimeout / time.Millisecond)
	if got := gitExecTimeoutMS(); got <= productionMS {
		t.Fatalf("gitExecTimeoutMS under `go test` = %dms, want more than the production bound %dms: at the production bound a load-starved `git log` drops the snapshot's commit titles again (#4138)", got, productionMS)
	}
}

type snapshotCountingEnv struct {
	root             string
	execCalls        int
	gitSnapshotCalls int
	commands         []string
}

func (e *snapshotCountingEnv) Initialize() error        { return nil }
func (e *snapshotCountingEnv) Cleanup()                 {}
func (e *snapshotCountingEnv) WorkingDirectory() string { return e.root }
func (e *snapshotCountingEnv) Platform() string         { return "linux" }
func (e *snapshotCountingEnv) OSVersion() string        { return "test" }
func (e *snapshotCountingEnv) ReadFile(string, *int, *int) (string, error) {
	return "", nil
}
func (e *snapshotCountingEnv) WriteFile(string, string) (string, error) {
	return "", nil
}
func (e *snapshotCountingEnv) EditFile(string, string, string, bool) (string, error) {
	return "", nil
}
func (e *snapshotCountingEnv) FileExists(string) bool { return false }
func (e *snapshotCountingEnv) Glob(context.Context, string, string, ...bool) ([]string, error) {
	return nil, nil
}
func (e *snapshotCountingEnv) Grep(_ context.Context, _ string, _ string, _ string, _ bool, _ int, _ string, _ ...int) (string, error) {
	return "", nil
}
func (e *snapshotCountingEnv) ListDirectory(string, int) ([]execenv.DirEntry, error) {
	return nil, nil
}
func (e *snapshotCountingEnv) ExecCommand(_ context.Context, command string, _ int, _ string, _ map[string]string) (execenv.ExecResult, error) {
	e.execCalls++
	e.commands = append(e.commands, command)
	if isGitSnapshotCommand(command) {
		e.gitSnapshotCalls++
	}
	return execenv.ExecResult{ExitCode: 1}, nil
}

func isGitSnapshotCommand(command string) bool {
	switch command {
	case "git rev-parse --is-inside-work-tree",
		"git rev-parse --abbrev-ref HEAD",
		"git -c core.fsmonitor=false status --porcelain",
		"git log -n 5 --pretty=format:%h%x20%s",
		"git remote get-url origin":
		return true
	default:
		return false
	}
}

type statusArgvRecordingEnv struct {
	truncationGitEnv
	statusArgs []string
}

func (e *statusArgvRecordingEnv) ExecArgv(ctx context.Context, name string, args []string, timeoutMS int, workingDir string, envVars map[string]string) (execenv.ExecResult, error) {
	if len(args) >= 2 && args[len(args)-2] == "status" {
		e.statusArgs = append([]string(nil), args...)
	}
	return e.truncationGitEnv.ExecArgv(ctx, name, args, timeoutMS, workingDir, envVars)
}

// TestSnapshotGitStatusProbeDisablesFSMonitor pins that the status probe
// disables core.fsmonitor so an fsmonitor daemon cannot hold the worktree open
// and block git worktree remove.
func TestSnapshotGitStatusProbeDisablesFSMonitor(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	base := truncationGitEnv{results: map[string]execenv.ExecResult{
		"rev-parse --is-inside-work-tree":            {Stdout: "true\n"},
		"-c core.fsmonitor=false status --porcelain": {Stdout: " M a\n"},
		"log -n 5 --pretty=format:%h%x20%s":          {Stdout: "abc first\n"},
	}}
	env := &statusArgvRecordingEnv{truncationGitEnv: base}
	_, _, mod, _, _, statusKnown, _ := snapshotGit(context.Background(), env, root)
	if !statusKnown || mod != 1 {
		t.Fatalf("status probe = known:%v modified:%d, want true/1", statusKnown, mod)
	}
	want := []string{"-c", "core.fsmonitor=false", "status", "--porcelain"}
	if strings.Join(env.statusArgs, " ") != strings.Join(want, " ") {
		t.Fatalf("status probe argv = %q, want %q", env.statusArgs, want)
	}
}

func TestSnapshotGit_NonRepoDoesNotShellOut(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := &snapshotCountingEnv{root: dir}

	inRepo, branch, modified, untracked, commits, _, _ := snapshotGit(context.Background(), env, dir)
	if inRepo {
		t.Fatal("expected inRepo=false for non-git directory")
	}
	if branch != "" || modified != 0 || untracked != 0 || len(commits) != 0 {
		t.Fatalf("snapshotGit returned repository data for non-git directory: branch=%q modified=%d untracked=%d commits=%v", branch, modified, untracked, commits)
	}
	if env.execCalls != 0 {
		t.Fatalf("ExecCommand calls = %d, want 0 for non-git directory", env.execCalls)
	}
}

// TestSnapshotGitReportsAnExecFailureDistinctFromAnEmptyRepository pins #4517:
// a git probe that could not run — killed at the deadline, failed to fork, or a
// cancelled context — must be reported as a probe failure, not folded into the
// empty values a repository with no commits or no changes legitimately
// produces. truncationGitEnv returns an error for an unscripted command, which
// is exactly `execenv.RunGit`'s "git did not run" contract.
func TestSnapshotGitReportsAnExecFailureDistinctFromAnEmptyRepository(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Run("empty log answer is not a probe failure", func(t *testing.T) {
		t.Parallel()
		env := truncationGitEnv{results: map[string]execenv.ExecResult{
			"rev-parse --is-inside-work-tree":            {Stdout: "true\n"},
			"rev-parse --abbrev-ref HEAD":                {Stdout: "main\n"},
			"-c core.fsmonitor=false status --porcelain": {},
			// An empty repository's `git log` exits non-zero WITH an answer;
			// that is an empty result, not "we could not ask".
			"log -n 5 --pretty=format:%h%x20%s": {ExitCode: 128},
		}}
		inRepo, _, _, _, commits, _, probeFailed := snapshotGit(context.Background(), env, root)
		if !inRepo {
			t.Fatal("an answered snapshot reported inRepo=false")
		}
		if probeFailed {
			t.Fatal("an answered empty log was reported as a probe failure")
		}
		if len(commits) != 0 {
			t.Fatalf("empty log answer produced commits %v", commits)
		}
	})

	t.Run("log exec failure is distinct", func(t *testing.T) {
		t.Parallel()
		env := truncationGitEnv{results: map[string]execenv.ExecResult{
			"rev-parse --is-inside-work-tree":            {Stdout: "true\n"},
			"rev-parse --abbrev-ref HEAD":                {Stdout: "main\n"},
			"-c core.fsmonitor=false status --porcelain": {},
			// The log probe is deliberately unscripted: ExecArgv returns an
			// error, so git never ran.
		}}
		inRepo, _, _, _, _, _, probeFailed := snapshotGit(context.Background(), env, root)
		if !inRepo {
			t.Fatal("a failed log probe lost the repository state the other probes answered")
		}
		if !probeFailed {
			t.Fatal("a log probe that did not run was reported as an empty commit list")
		}
	})

	t.Run("inside probe exec failure is distinct from a non-repository", func(t *testing.T) {
		t.Parallel()

		failed := truncationGitEnv{}
		inRepo, _, _, _, _, _, probeFailed := snapshotGit(context.Background(), failed, root)
		if inRepo {
			t.Fatal("an inside probe that did not run reported inRepo=true")
		}
		if !probeFailed {
			t.Fatal("an inside probe that did not run was reported as a genuine non-repository")
		}

		answered := truncationGitEnv{results: map[string]execenv.ExecResult{
			"rev-parse --is-inside-work-tree": {ExitCode: 1},
		}}
		inRepo, _, _, _, _, _, probeFailed = snapshotGit(context.Background(), answered, root)
		if inRepo {
			t.Fatal("an answered non-repository reported inRepo=true")
		}
		if probeFailed {
			t.Fatal("an answered non-repository was reported as a probe failure")
		}
	})
}

// TestSnapshotGitReportsASignalKilledProbeAsAFailure pins the other half of
// #4517: a git killed by a signal (the OOM killer at launch, for example) also
// returns *exec.ExitError, but it never answered. Only a process that exited is
// a completed answer, so the snapshot must report a probe failure.
func TestSnapshotGitReportsASignalKilledProbeAsAFailure(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	killed := exec.Command("sh", "-c", "kill -KILL $$")
	err := killed.Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ProcessState == nil || exitErr.Exited() {
		t.Fatalf("fixture: a self-killed process = %v, want a signal-terminated *exec.ExitError", err)
	}

	t.Run("inside probe", func(t *testing.T) {
		t.Parallel()
		env := truncationGitEnv{errs: map[string]error{
			"rev-parse --is-inside-work-tree": err,
		}}
		inRepo, _, _, _, _, _, probeFailed := snapshotGit(context.Background(), env, root)
		if inRepo {
			t.Fatal("a signal-killed inside probe reported inRepo=true")
		}
		if !probeFailed {
			t.Fatal("a signal-killed inside probe was reported as a completed non-repository answer")
		}
	})

	t.Run("answered nonzero exit stays an answer", func(t *testing.T) {
		t.Parallel()
		env := truncationGitEnv{results: map[string]execenv.ExecResult{
			"rev-parse --is-inside-work-tree": {ExitCode: 1},
		}}
		inRepo, _, _, _, _, _, probeFailed := snapshotGit(context.Background(), env, root)
		if inRepo || probeFailed {
			t.Fatalf("an answered non-repository = inRepo %v probeFailed %v, want false/false", inRepo, probeFailed)
		}
	})
}

func TestNewSession_TestConfigCanSkipGitSnapshot(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir .git: %v", err)
	}
	env := &snapshotCountingEnv{root: dir}
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})

	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), env, SessionConfig{
		testOnly: testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { sess.Close() })

	if env.gitSnapshotCalls != 0 {
		t.Fatalf("git snapshot calls = %d, want 0 when git snapshot is skipped; commands=%v", env.gitSnapshotCalls, env.commands)
	}
	if sess.envInfo.IsGitRepo {
		t.Fatal("envInfo.IsGitRepo = true, want false when git snapshot is skipped")
	}
}

func TestGitOriginURL_ReturnsOrigin(t *testing.T) {
	dir := t.TempDir()

	// Resolve symlinks (macOS /var -> /private/var).
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}

	env := execenv.NewLocalExecutionEnvironment(dir)

	// Init a repo and set an origin.
	mustExec(t, env, dir, "git init")
	mustExec(t, env, dir, "git remote add origin https://github.com/example/repo.git")

	got := gitOriginURL(context.Background(), env, dir)
	if got != "https://github.com/example/repo.git" {
		t.Fatalf("gitOriginURL: got %q, want %q", got, "https://github.com/example/repo.git")
	}
}

func TestGitOriginURL_NoOrigin(t *testing.T) {
	dir := t.TempDir()
	dir, _ = filepath.EvalSymlinks(dir)
	env := execenv.NewLocalExecutionEnvironment(dir)

	mustExec(t, env, dir, "git init")

	got := gitOriginURL(context.Background(), env, dir)
	if got != "" {
		t.Fatalf("gitOriginURL: got %q, want empty", got)
	}
}

func TestGitOriginURL_NotGitRepo(t *testing.T) {
	dir := t.TempDir()
	dir, _ = filepath.EvalSymlinks(dir)
	env := execenv.NewLocalExecutionEnvironment(dir)

	got := gitOriginURL(context.Background(), env, dir)
	if got != "" {
		t.Fatalf("gitOriginURL: got %q, want empty", got)
	}
}

func TestGitOriginURL_NilEnv(t *testing.T) {
	t.Parallel()
	got := gitOriginURL(context.Background(), nil, "/tmp/whatever")
	if got != "" {
		t.Fatalf("gitOriginURL(context.Background(), nil): got %q, want empty", got)
	}
}

func TestSnapshotGit_InGitRepo(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	env := execenv.NewLocalExecutionEnvironment(dir)
	defer env.Cleanup()
	ctx := context.Background()
	if _, err := env.ExecCommand(ctx, "git init", 5000, dir, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := env.ExecCommand(ctx, "git config user.email test@test.com", 5000, dir, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := env.ExecCommand(ctx, "git config user.name test", 5000, dir, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := env.ExecCommand(ctx, "git add f.txt && git commit -m initial", 5000, dir, nil); err != nil {
		t.Fatal(err)
	}

	inRepo, branch, mod, untracked, commits, _, _ := snapshotGit(context.Background(), env, dir)
	if !inRepo {
		t.Fatal("expected inRepo=true")
	}
	if branch == "" {
		t.Fatal("expected non-empty branch")
	}
	if len(commits) == 0 {
		t.Fatal("expected at least 1 commit")
	}
	if mod != 0 {
		t.Errorf("expected 0 modified files, got %d", mod)
	}
	if untracked != 0 {
		t.Errorf("expected 0 untracked files, got %d", untracked)
	}
}

// A lone CR inside a commit subject is content, not a line ending: git emits
// the raw byte in %s output, and the title reader must not split one commit
// into two titles. The stream's line structure belongs to the emitter (see
// lineend.NormalizeCRLF).
func TestSnapshotGit_LoneCRInCommitSubjectIsOneTitle(t *testing.T) {
	// The fixture runs under gittest.Env, so an ambient GIT_DIR (a hook or
	// worktree script exporting one) cannot redirect it into another
	// repository. snapshotGit spawns git with the process environment, so the
	// same variable is cleared for the call under test too.
	if orig, ok := os.LookupEnv("GIT_DIR"); ok {
		if err := os.Unsetenv("GIT_DIR"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Setenv("GIT_DIR", orig) })
	}
	dir := t.TempDir()
	env := execenv.NewLocalExecutionEnvironment(dir)
	defer env.Cleanup()
	gittest.Run(t, dir, "init")
	if err := os.WriteFile(filepath.Join(dir, "msg.txt"), []byte("fix\rsomething\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, dir, "commit", "--allow-empty", "-F", "msg.txt")
	_, _, _, _, commits, _, _ := snapshotGit(context.Background(), env, dir)
	if len(commits) != 1 || !strings.Contains(commits[0], "\r") {
		t.Fatalf("got %q from one commit, want a single title keeping the raw CR", commits)
	}
}

func TestSnapshotGit_NotAGitRepo(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := execenv.NewLocalExecutionEnvironment(dir)
	defer env.Cleanup()
	inRepo, _, _, _, _, _, _ := snapshotGit(context.Background(), env, dir)
	if inRepo {
		t.Fatal("expected inRepo=false for non-git directory")
	}
}

func TestSnapshotGit_FreshRepoNoCommits(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := execenv.NewLocalExecutionEnvironment(dir)
	defer env.Cleanup()
	ctx := context.Background()
	if _, err := env.ExecCommand(ctx, "git init", 5000, dir, nil); err != nil {
		t.Fatal(err)
	}

	inRepo, _, _, _, commits, _, probeFailed := snapshotGit(context.Background(), env, dir)
	if !inRepo {
		t.Fatal("expected inRepo=true")
	}
	if len(commits) != 0 {
		t.Errorf("expected 0 commits for fresh repo, got %d", len(commits))
	}
	if probeFailed {
		t.Fatal("a fresh repository's normal nonzero exits were reported as probe failures")
	}
}

// TestSnapshotGitBranch_ReportsTheCheckedOutBranchAndNothingWithoutACommit
// covers the per-turn branch probe: a repository with a commit reports its
// checked-out branch, and one with no commit yet, whose HEAD names no
// revision, reports no branch.
func TestSnapshotGitBranch_ReportsTheCheckedOutBranchAndNothingWithoutACommit(t *testing.T) {
	dir := t.TempDir()
	env := execenv.NewLocalExecutionEnvironment(dir)
	defer env.Cleanup()

	mustExec(t, env, dir, "git init")
	if got := snapshotGitBranch(env, dir); got != "" {
		t.Fatalf("branch before the first commit = %q, want none", got)
	}

	mustExec(t, env, dir, "git config user.email test@test.com && git config user.name test")
	mustExec(t, env, dir, "git checkout -b probe-branch && git commit --allow-empty -m initial")
	if got := snapshotGitBranch(env, dir); got != "probe-branch" {
		t.Fatalf("branch = %q, want probe-branch", got)
	}
}

func TestSnapshotGit_TracksModifiedAndUntracked(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	env := execenv.NewLocalExecutionEnvironment(dir)
	defer env.Cleanup()
	ctx := context.Background()
	if _, err := env.ExecCommand(ctx, "git init", 5000, dir, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := env.ExecCommand(ctx, "git config user.email test@test.com", 5000, dir, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := env.ExecCommand(ctx, "git config user.name test", 5000, dir, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := env.ExecCommand(ctx, "git add tracked.txt && git commit -m initial", 5000, dir, nil); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, "untracked.txt"), []byte("y"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("modified"), 0644); err != nil {
		t.Fatal(err)
	}

	_, _, mod, untracked, _, _, _ := snapshotGit(context.Background(), env, dir)
	if mod != 1 {
		t.Errorf("expected 1 modified, got %d", mod)
	}
	if untracked != 1 {
		t.Errorf("expected 1 untracked, got %d", untracked)
	}
}

// mustExec runs a git command in dir and fails the test on error.
func mustExec(t *testing.T, env execenv.ExecutionEnvironment, dir, cmd string) {
	t.Helper()
	// Set HOME to temp dir so git doesn't try to read user config.
	t.Setenv("HOME", t.TempDir())

	res, err := env.ExecCommand(context.Background(), cmd, 5000, dir, nil)
	if err != nil {
		t.Fatalf("exec %q: %v", cmd, err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("exec %q: exit %d: %s%s", cmd, res.ExitCode, res.Stdout, res.Stderr)
	}
}
