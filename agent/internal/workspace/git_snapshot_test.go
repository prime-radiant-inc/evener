package workspace

import (
	"context"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/gittest"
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
	if got := gitExecTimeoutMS(DefaultGitExecTimeout()); got <= productionMS {
		t.Fatalf("gitExecTimeoutMS under `go test` = %dms, want more than the production bound %dms: at the production bound a load-starved `git log` drops the snapshot's commit titles again (#4138)", got, productionMS)
	}
}

func gitProbeRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	return root
}

type gitProbeEnv struct {
	execenv.ExecutionEnvironment
	results    map[string]execenv.ExecResult
	errs       map[string]error
	statusArgs []string
}

func (e *gitProbeEnv) ExecArgv(_ context.Context, _ string, args []string, _ int, _ string, _ map[string]string) (execenv.ExecResult, error) {
	if len(args) >= 2 && args[len(args)-2] == "status" {
		e.statusArgs = append([]string(nil), args...)
	}
	key := strings.Join(args, " ")
	result, ok := e.results[key]
	err := e.errs[key]
	if !ok && err == nil {
		return execenv.ExecResult{}, errors.New("unscripted git: " + key)
	}
	return result, err
}

// TestSnapshotGitStatusProbeDisablesFSMonitor pins that the status probe
// disables core.fsmonitor so an fsmonitor daemon cannot hold the worktree open
// and block git worktree remove.
func TestSnapshotGitStatusProbeDisablesFSMonitor(t *testing.T) {
	t.Parallel()
	root := gitProbeRoot(t)
	env := &gitProbeEnv{results: map[string]execenv.ExecResult{
		"rev-parse --is-inside-work-tree":            {Stdout: "true\n"},
		"-c core.fsmonitor=false status --porcelain": {Stdout: " M a\n"},
		"log -n 5 --pretty=format:%h%x20%s":          {Stdout: "abc first\n"},
	}}
	_, _, mod, _, _, statusKnown, _ := SnapshotGit(context.Background(), env, root, DefaultGitExecTimeout())
	if !statusKnown || mod != 1 {
		t.Fatalf("status probe = known:%v modified:%d, want true/1", statusKnown, mod)
	}
	want := []string{"-c", "core.fsmonitor=false", "status", "--porcelain"}
	if strings.Join(env.statusArgs, " ") != strings.Join(want, " ") {
		t.Fatalf("status probe argv = %q, want %q", env.statusArgs, want)
	}
}

type snapshotCountingEnv struct {
	execenv.ExecutionEnvironment
	execCalls int
}

func (e *snapshotCountingEnv) ExecCommand(context.Context, string, int, string, map[string]string) (execenv.ExecResult, error) {
	e.execCalls++
	return execenv.ExecResult{ExitCode: 1}, nil
}

func TestSnapshotGit_NonRepoDoesNotShellOut(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := &snapshotCountingEnv{ExecutionEnvironment: execenv.NewLocalExecutionEnvironment(dir)}
	defer env.Cleanup()

	inRepo, branch, modified, untracked, commits, _, _ := SnapshotGit(context.Background(), env, dir, DefaultGitExecTimeout())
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
// produces. gitProbeEnv returns an error for an unscripted command, which
// is exactly `execenv.RunGit`'s "git did not run" contract.
func TestSnapshotGitReportsAnExecFailureDistinctFromAnEmptyRepository(t *testing.T) {
	t.Parallel()
	root := gitProbeRoot(t)

	t.Run("empty log answer is not a probe failure", func(t *testing.T) {
		t.Parallel()
		env := &gitProbeEnv{results: map[string]execenv.ExecResult{
			"rev-parse --is-inside-work-tree":            {Stdout: "true\n"},
			"rev-parse --abbrev-ref HEAD":                {Stdout: "main\n"},
			"-c core.fsmonitor=false status --porcelain": {},
			// An empty repository's `git log` exits non-zero WITH an answer;
			// that is an empty result, not "we could not ask".
			"log -n 5 --pretty=format:%h%x20%s": {ExitCode: 128},
		}}
		inRepo, _, _, _, commits, _, probeFailed := SnapshotGit(context.Background(), env, root, DefaultGitExecTimeout())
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
		env := &gitProbeEnv{results: map[string]execenv.ExecResult{
			"rev-parse --is-inside-work-tree":            {Stdout: "true\n"},
			"rev-parse --abbrev-ref HEAD":                {Stdout: "main\n"},
			"-c core.fsmonitor=false status --porcelain": {},
			// The log probe is deliberately unscripted: ExecArgv returns an
			// error, so git never ran.
		}}
		inRepo, _, _, _, _, _, probeFailed := SnapshotGit(context.Background(), env, root, DefaultGitExecTimeout())
		if !inRepo {
			t.Fatal("a failed log probe lost the repository state the other probes answered")
		}
		if !probeFailed {
			t.Fatal("a log probe that did not run was reported as an empty commit list")
		}
	})

	t.Run("inside probe exec failure is distinct from a non-repository", func(t *testing.T) {
		t.Parallel()

		failed := &gitProbeEnv{}
		inRepo, _, _, _, _, _, probeFailed := SnapshotGit(context.Background(), failed, root, DefaultGitExecTimeout())
		if inRepo {
			t.Fatal("an inside probe that did not run reported inRepo=true")
		}
		if !probeFailed {
			t.Fatal("an inside probe that did not run was reported as a genuine non-repository")
		}

		answered := &gitProbeEnv{results: map[string]execenv.ExecResult{
			"rev-parse --is-inside-work-tree": {ExitCode: 1},
		}}
		inRepo, _, _, _, _, _, probeFailed = SnapshotGit(context.Background(), answered, root, DefaultGitExecTimeout())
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
	root := gitProbeRoot(t)
	killed := exec.Command("sh", "-c", "kill -KILL $$")
	err := killed.Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ProcessState == nil || exitErr.Exited() {
		t.Fatalf("fixture: a self-killed process = %v, want a signal-terminated *exec.ExitError", err)
	}

	t.Run("inside probe", func(t *testing.T) {
		t.Parallel()
		env := &gitProbeEnv{errs: map[string]error{
			"rev-parse --is-inside-work-tree": err,
		}}
		inRepo, _, _, _, _, _, probeFailed := SnapshotGit(context.Background(), env, root, DefaultGitExecTimeout())
		if inRepo {
			t.Fatal("a signal-killed inside probe reported inRepo=true")
		}
		if !probeFailed {
			t.Fatal("a signal-killed inside probe was reported as a completed non-repository answer")
		}
	})

	t.Run("answered nonzero exit stays an answer", func(t *testing.T) {
		t.Parallel()
		env := &gitProbeEnv{results: map[string]execenv.ExecResult{
			"rev-parse --is-inside-work-tree": {ExitCode: 1},
		}}
		inRepo, _, _, _, _, _, probeFailed := SnapshotGit(context.Background(), env, root, DefaultGitExecTimeout())
		if inRepo || probeFailed {
			t.Fatalf("an answered non-repository = inRepo %v probeFailed %v, want false/false", inRepo, probeFailed)
		}
	})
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

	got := GitOriginURL(context.Background(), env, dir, DefaultGitExecTimeout())
	if got != "https://github.com/example/repo.git" {
		t.Fatalf("gitOriginURL: got %q, want %q", got, "https://github.com/example/repo.git")
	}
}

func TestGitOriginURL_NoOrigin(t *testing.T) {
	dir := t.TempDir()
	dir, _ = filepath.EvalSymlinks(dir)
	env := execenv.NewLocalExecutionEnvironment(dir)

	mustExec(t, env, dir, "git init")

	got := GitOriginURL(context.Background(), env, dir, DefaultGitExecTimeout())
	if got != "" {
		t.Fatalf("gitOriginURL: got %q, want empty", got)
	}
}

func TestGitOriginURL_NotGitRepo(t *testing.T) {
	dir := t.TempDir()
	dir, _ = filepath.EvalSymlinks(dir)
	env := execenv.NewLocalExecutionEnvironment(dir)

	got := GitOriginURL(context.Background(), env, dir, DefaultGitExecTimeout())
	if got != "" {
		t.Fatalf("gitOriginURL: got %q, want empty", got)
	}
}

func TestGitOriginURL_NilEnv(t *testing.T) {
	t.Parallel()
	got := GitOriginURL(context.Background(), nil, "/tmp/whatever", DefaultGitExecTimeout())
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

	inRepo, branch, mod, untracked, commits, _, _ := SnapshotGit(context.Background(), env, dir, DefaultGitExecTimeout())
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
	dir := t.TempDir()
	env := execenv.NewLocalExecutionEnvironment(dir)
	defer env.Cleanup()
	gittest.Run(t, dir, "init")
	if err := os.WriteFile(filepath.Join(dir, "msg.txt"), []byte("fix\rsomething\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, dir, "commit", "--allow-empty", "-F", "msg.txt")
	_, _, _, _, commits, _, _ := SnapshotGit(context.Background(), env, dir, DefaultGitExecTimeout())
	if len(commits) != 1 || !strings.Contains(commits[0], "\r") {
		t.Fatalf("got %q from one commit, want a single title keeping the raw CR", commits)
	}
}

func TestSnapshotGit_NotAGitRepo(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := execenv.NewLocalExecutionEnvironment(dir)
	defer env.Cleanup()
	inRepo, _, _, _, _, _, _ := SnapshotGit(context.Background(), env, dir, DefaultGitExecTimeout())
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

	inRepo, _, _, _, commits, _, probeFailed := SnapshotGit(context.Background(), env, dir, DefaultGitExecTimeout())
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
	if got := SnapshotGitBranch(env, dir, DefaultGitExecTimeout()); got != "" {
		t.Fatalf("branch before the first commit = %q, want none", got)
	}

	mustExec(t, env, dir, "git config user.email test@test.com && git config user.name test")
	mustExec(t, env, dir, "git checkout -b probe-branch && git commit --allow-empty -m initial")
	if got := SnapshotGitBranch(env, dir, DefaultGitExecTimeout()); got != "probe-branch" {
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

	_, _, mod, untracked, _, _, _ := SnapshotGit(context.Background(), env, dir, DefaultGitExecTimeout())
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

type snapshotClock struct{ clock.Clock }

func (snapshotClock) Now() time.Time {
	return time.Date(2026, 12, 31, 23, 0, 0, 0, time.FixedZone("west", -8*60*60))
}

func TestSnapshotEnvironmentInsideLinkedWorktree(t *testing.T) {
	t.Parallel()
	_, wt := gittest.NewLinkedWorktree(t)
	nested := filepath.Join(wt, "nested")
	touchFile(t, filepath.Join(nested, "project.go"))
	cwd := filepath.Join(t.TempDir(), "project")
	if err := os.Symlink(nested, cwd); err != nil {
		t.Fatal(err)
	}
	env := execenv.NewLocalExecutionEnvironment(cwd)
	defer env.Cleanup()
	info := SnapshotEnvironment(env, snapshotClock{})
	if info.WorkingDir != cwd || info.Today != "2027-01-01" || !strings.Contains(info.Workspace.Tree, "project.go") {
		t.Fatalf("snapshot of linked worktree subdirectory: %+v", info)
	}
	inRepo, branch, _, _, _, known, failed := SnapshotGit(t.Context(), env, "", DefaultGitExecTimeout())
	if !inRepo || branch != "feat" || !known || failed {
		t.Fatalf("repo=%v branch=%q known=%v failed=%v", inRepo, branch, known, failed)
	}
}

// Inside a repository's own metadata directory git exits 0 and answers
// "false" to --is-inside-work-tree: there is a repository, but no work tree to
// summarize, so the snapshot reports no repository and stops probing.
func TestSnapshotGitReportsNoRepositoryWhenGitAnswersNotInsideTheWorkTree(t *testing.T) {
	t.Parallel()
	root := gitProbeRoot(t)
	env := &gitProbeEnv{results: map[string]execenv.ExecResult{
		"rev-parse --is-inside-work-tree": {Stdout: "false\n"},
	}}

	inRepo, branch, modified, untracked, commits, statusKnown, probeFailed := SnapshotGit(context.Background(), env, root, DefaultGitExecTimeout())
	if inRepo || branch != "" || modified != 0 || untracked != 0 || commits != nil || statusKnown || probeFailed {
		t.Fatalf("snapshot = repo:%v branch:%q modified:%d untracked:%d commits:%v statusKnown:%v probeFailed:%v, want an empty non-repository answer",
			inRepo, branch, modified, untracked, commits, statusKnown, probeFailed)
	}
}

// A git status that dies partway has already printed some entries. Its non-zero
// exit makes the counts unknown; the partial list is not counted.
func TestSnapshotGitDoesNotCountStatusOutputFromANonZeroExit(t *testing.T) {
	t.Parallel()
	root := gitProbeRoot(t)
	exitErr := exec.Command("sh", "-c", "exit 128").Run()
	if _, ok := errors.AsType[*exec.ExitError](exitErr); !ok {
		t.Fatalf("fixture: a non-zero exit = %v, want an *exec.ExitError", exitErr)
	}
	env := &gitProbeEnv{
		results: map[string]execenv.ExecResult{
			"rev-parse --is-inside-work-tree":            {Stdout: "true\n"},
			"rev-parse --abbrev-ref HEAD":                {Stdout: "main\n"},
			"log -n 5 --pretty=format:%h%x20%s":          {Stdout: "abc first\n"},
			"-c core.fsmonitor=false status --porcelain": {Stdout: " M a\n?? b\n", ExitCode: 128},
		},
		errs: map[string]error{"-c core.fsmonitor=false status --porcelain": exitErr},
	}

	_, _, modified, untracked, _, statusKnown, probeFailed := SnapshotGit(context.Background(), env, root, DefaultGitExecTimeout())
	if statusKnown || probeFailed || modified != 0 || untracked != 0 {
		t.Fatalf("status after a failing exit = known:%v failed:%v modified:%d untracked:%d, want unknown and uncounted", statusKnown, probeFailed, modified, untracked)
	}
}

// Each probe that never ran is reported as a probe failure, not as an answer of
// "no branch", "no changes" or "no commits". The other probes' answers are kept.
func TestSnapshotGitReportsEachUnansweredProbeAsAFailure(t *testing.T) {
	t.Parallel()
	root := gitProbeRoot(t)
	answers := map[string]execenv.ExecResult{
		"rev-parse --is-inside-work-tree":            {Stdout: "true\n"},
		"rev-parse --abbrev-ref HEAD":                {Stdout: "main\n"},
		"-c core.fsmonitor=false status --porcelain": {Stdout: " M a\n"},
		"log -n 5 --pretty=format:%h%x20%s":          {Stdout: "abc first\n"},
	}
	for _, unanswered := range []string{
		"rev-parse --abbrev-ref HEAD",
		"-c core.fsmonitor=false status --porcelain",
	} {
		t.Run(unanswered, func(t *testing.T) {
			t.Parallel()
			results := map[string]execenv.ExecResult{}
			for k, v := range answers {
				if k != unanswered {
					results[k] = v
				}
			}
			inRepo, _, _, _, _, _, probeFailed := SnapshotGit(context.Background(), &gitProbeEnv{results: results}, root, DefaultGitExecTimeout())
			if !inRepo || !probeFailed {
				t.Fatalf("inRepo = %v, probeFailed = %v; want a repository with a failed probe", inRepo, probeFailed)
			}
		})
	}

	t.Run("truncated log", func(t *testing.T) {
		t.Parallel()
		results := maps.Clone(answers)
		results["log -n 5 --pretty=format:%h%x20%s"] = execenv.ExecResult{Stdout: "abc first\n", StdoutTruncated: true}
		_, _, _, _, commits, _, probeFailed := SnapshotGit(context.Background(), &gitProbeEnv{results: results}, root, DefaultGitExecTimeout())
		if !probeFailed || len(commits) != 0 {
			t.Fatalf("probeFailed = %v, commits = %v; want a failure and no partial commit list", probeFailed, commits)
		}
	})
}

// TestSnapshotGitRefusesATruncatedStatus pins the status parser: a truncated
// status stream must not be decoded into partial counts (a capped stream
// reporting 100 modified against a true 300 is the #4568 round-2 defect). Like
// a failed exec, the truncated capture yields no counts rather than a wrong one.
func TestSnapshotGitRefusesATruncatedStatus(t *testing.T) {
	t.Parallel()
	root := gitProbeRoot(t)
	env := &gitProbeEnv{results: map[string]execenv.ExecResult{
		"rev-parse --is-inside-work-tree":            {Stdout: "true\n"},
		"rev-parse --abbrev-ref HEAD":                {Stdout: "main\n"},
		"-c core.fsmonitor=false status --porcelain": {Stdout: " M a\n?? b\n", StdoutTruncated: true},
		"log -n 5 --pretty=format:%h%x20%s":          {Stdout: "abc first\n"},
	}}
	inRepo, branch, mod, untracked, _, statusKnown, _ := SnapshotGit(context.Background(), env, root, DefaultGitExecTimeout())
	if !inRepo || branch != "main" {
		t.Fatalf("snapshotGit on a truncated status = inRepo %v branch %q, want true/main", inRepo, branch)
	}
	if mod != 0 || untracked != 0 {
		t.Fatalf("a truncated status capture yielded %d modified / %d untracked, want 0/0 (refused, not decoded)", mod, untracked)
	}
	if statusKnown {
		t.Fatal("a truncated status capture reported the counts as known: the prompt would render a dirty repo as clean")
	}
}

// TestSnapshotGitKeepsCountsWhenOnlyStderrTrippedTheCap is MEDIUM 2 (round 15):
// the status and log guards read ExecResult.Truncated(), which fires for EITHER
// stream, so a successful porcelain status whose STDERR overflowed — a noisy hook
// or warning storm on a perfectly good status — was discarded along with its
// valid counts, and the prompt rendered a dirty repository as clean. These
// parsers read stdout only, so the stdout stream is what must be whole.
func TestSnapshotGitKeepsCountsWhenOnlyStderrTrippedTheCap(t *testing.T) {
	t.Parallel()
	root := gitProbeRoot(t)
	env := &gitProbeEnv{results: map[string]execenv.ExecResult{
		"rev-parse --is-inside-work-tree":            {Stdout: "true\n"},
		"rev-parse --abbrev-ref HEAD":                {Stdout: "main\n"},
		"-c core.fsmonitor=false status --porcelain": {Stdout: " M a\n?? b\n", StderrTruncated: true},
		"log -n 5 --pretty=format:%h%x20%s":          {Stdout: "abc first\n", StderrTruncated: true},
	}}
	inRepo, branch, mod, untracked, commits, statusKnown, _ := SnapshotGit(context.Background(), env, root, DefaultGitExecTimeout())
	if !inRepo || branch != "main" {
		t.Fatalf("inRepo %v branch %q, want true/main", inRepo, branch)
	}
	if !statusKnown || mod != 1 || untracked != 1 {
		t.Fatalf("a capped STDERR discarded a valid status: statusKnown=%v counts=%d/%d, want true/1/1",
			statusKnown, mod, untracked)
	}
	if len(commits) != 1 || commits[0] != "abc first" {
		t.Fatalf("a capped STDERR discarded a valid log: %q", commits)
	}
}

// TestSnapshotGitReportsStatusKnownWhenTheStatusWasRead pins the other side of
// the structured state: a status read that succeeded reports its counts as
// known, so the template renders them.
func TestSnapshotGitReportsStatusKnownWhenTheStatusWasRead(t *testing.T) {
	t.Parallel()
	root := gitProbeRoot(t)
	env := &gitProbeEnv{results: map[string]execenv.ExecResult{
		"rev-parse --is-inside-work-tree":            {Stdout: "true\n"},
		"rev-parse --abbrev-ref HEAD":                {Stdout: "main\n"},
		"-c core.fsmonitor=false status --porcelain": {Stdout: " M a\n?? b\n"},
		"log -n 5 --pretty=format:%h%x20%s":          {Stdout: "abc first\n"},
	}}
	_, _, mod, untracked, _, statusKnown, _ := SnapshotGit(context.Background(), env, root, DefaultGitExecTimeout())
	if !statusKnown {
		t.Fatal("a status read that succeeded reported the counts as unknown")
	}
	if mod != 1 || untracked != 1 {
		t.Fatalf("counts = %d modified / %d untracked, want 1/1", mod, untracked)
	}
}
