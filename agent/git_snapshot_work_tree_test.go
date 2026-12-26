package agent

import (
	"context"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/execenv"
)

// Inside a repository's own metadata directory git exits 0 and answers
// "false" to --is-inside-work-tree: there is a repository, but no work tree to
// summarize, so the snapshot reports no repository and stops probing.
func TestSnapshotGitReportsNoRepositoryWhenGitAnswersNotInsideTheWorkTree(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := &truncationGitEnv{results: map[string]execenv.ExecResult{
		"rev-parse --is-inside-work-tree": {Stdout: "false\n"},
	}}

	inRepo, branch, modified, untracked, commits, statusKnown, probeFailed := snapshotGit(context.Background(), env, root)
	if inRepo || branch != "" || modified != 0 || untracked != 0 || commits != nil || statusKnown || probeFailed {
		t.Fatalf("snapshot = repo:%v branch:%q modified:%d untracked:%d commits:%v statusKnown:%v probeFailed:%v, want an empty non-repository answer",
			inRepo, branch, modified, untracked, commits, statusKnown, probeFailed)
	}
}

// failedStatusEnv answers git status the way the local executor reports a
// completed non-zero exit: the captured result together with the exit error.
type failedStatusEnv struct {
	truncationGitEnv
	status  execenv.ExecResult
	exitErr error
}

func (e failedStatusEnv) ExecArgv(ctx context.Context, name string, args []string, timeoutMS int, workingDir string, envVars map[string]string) (execenv.ExecResult, error) {
	if slices.Contains(args, "status") {
		return e.status, e.exitErr
	}
	return e.truncationGitEnv.ExecArgv(ctx, name, args, timeoutMS, workingDir, envVars)
}

// A git status that dies partway has already printed some entries. Its non-zero
// exit makes the counts unknown; the partial list is not counted.
func TestSnapshotGitDoesNotCountStatusOutputFromANonZeroExit(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	exitErr := exec.Command("sh", "-c", "exit 128").Run()
	if _, ok := errors.AsType[*exec.ExitError](exitErr); !ok {
		t.Fatalf("fixture: a non-zero exit = %v, want an *exec.ExitError", exitErr)
	}
	answers := truncationGitEnv{results: map[string]execenv.ExecResult{
		"rev-parse --is-inside-work-tree":   {Stdout: "true\n"},
		"rev-parse --abbrev-ref HEAD":       {Stdout: "main\n"},
		"log -n 5 --pretty=format:%h%x20%s": {Stdout: "abc first\n"},
	}}
	env := failedStatusEnv{
		truncationGitEnv: answers,
		status:           execenv.ExecResult{Stdout: " M a\n?? b\n", ExitCode: 128},
		exitErr:          exitErr,
	}


	_, _, modified, untracked, _, statusKnown, probeFailed := snapshotGit(context.Background(), env, root)
	if statusKnown || probeFailed || modified != 0 || untracked != 0 {
		t.Fatalf("status after a failing exit = known:%v failed:%v modified:%d untracked:%d, want unknown and uncounted", statusKnown, probeFailed, modified, untracked)
	}
}

// Each probe that never ran is reported as a probe failure, not as an answer of
// "no branch", "no changes" or "no commits". The other probes' answers are kept.
func TestSnapshotGitReportsEachUnansweredProbeAsAFailure(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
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
			inRepo, _, _, _, _, _, probeFailed := snapshotGit(context.Background(), truncationGitEnv{results: results}, root)
			if !inRepo || !probeFailed {
				t.Fatalf("inRepo = %v, probeFailed = %v; want a repository with a failed probe", inRepo, probeFailed)
			}
		})
	}

	t.Run("truncated log", func(t *testing.T) {
		t.Parallel()
		results := maps.Clone(answers)
		results["log -n 5 --pretty=format:%h%x20%s"] = execenv.ExecResult{Stdout: "abc first\n", StdoutTruncated: true}
		_, _, _, _, commits, _, probeFailed := snapshotGit(context.Background(), truncationGitEnv{results: results}, root)
		if !probeFailed || len(commits) != 0 {
			t.Fatalf("probeFailed = %v, commits = %v; want a failure and no partial commit list", probeFailed, commits)
		}
	})
}
