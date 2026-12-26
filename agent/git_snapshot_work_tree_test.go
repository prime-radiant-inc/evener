package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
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

// A directory that is not absolute cannot be walked for repository metadata, so
// it is left to git itself to answer.
func TestHasGitMetadataAncestorDefersToGitForAnUnanchoredDirectory(t *testing.T) {
	t.Parallel()
	for _, dir := range []string{"", "  ", "relative/path"} {
		if !hasGitMetadataAncestor(dir) {
			t.Errorf("hasGitMetadataAncestor(%q) = false, want true", dir)
		}
	}
}

// scriptedGitEnv answers git probes from a table keyed by the joined argv and
// records the directory each probe ran in.
type scriptedGitEnv struct {
	execenv.ExecutionEnvironment
	workDir string
	results map[string]execenv.ExecResult
	dirs    []string
}

func (e *scriptedGitEnv) WorkingDirectory() string { return e.workDir }

func (e *scriptedGitEnv) ExecArgv(_ context.Context, _ string, args []string, _ int, workingDir string, _ map[string]string) (execenv.ExecResult, error) {
	e.dirs = append(e.dirs, workingDir)
	return e.results[strings.Join(stripSafeWorktreeGitArgs(args), " ")], nil
}

// A blank cwd means the environment's working directory, for the origin probe
// and the full snapshot alike.
func TestGitProbesRunInTheEnvironmentDirectoryWhenGivenABlankCwd(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := &scriptedGitEnv{workDir: root, results: map[string]execenv.ExecResult{
		"remote get-url origin":           {Stdout: "git@example.com:r.git\n"},
		"rev-parse --is-inside-work-tree": {Stdout: "true\n"},
	}}

	if got := gitOriginURL(context.Background(), env, "  "); got != "git@example.com:r.git" {
		t.Fatalf("gitOriginURL = %q", got)
	}
	snapshotGit(context.Background(), env, "")
	if len(env.dirs) < 2 {
		t.Fatalf("probes ran %d times, want the origin probe and the snapshot probes", len(env.dirs))
	}
	for _, dir := range env.dirs {
		if dir != root {
			t.Errorf("probe ran in %q, want %q", dir, root)
		}
	}
}

// A non-zero git exit is an answer, not output: the origin URL is empty and the
// status counts are not read from its stdout.
func TestGitProbesIgnoreStdoutFromANonZeroExit(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := &scriptedGitEnv{workDir: root, results: map[string]execenv.ExecResult{
		"remote get-url origin":                      {Stdout: "git@example.com:r.git\n", ExitCode: 2},
		"rev-parse --is-inside-work-tree":            {Stdout: "true\n"},
		"-c core.fsmonitor=false status --porcelain": {Stdout: " M a\n?? b\n", ExitCode: 128},
	}}

	if got := gitOriginURL(context.Background(), env, root); got != "" {
		t.Errorf("gitOriginURL after a failing exit = %q, want empty", got)
	}
	_, _, modified, untracked, _, statusKnown, probeFailed := snapshotGit(context.Background(), env, root)
	if statusKnown || probeFailed || modified != 0 || untracked != 0 {
		t.Fatalf("status after a failing exit = known:%v failed:%v modified:%d untracked:%d, want unknown and uncounted", statusKnown, probeFailed, modified, untracked)
	}
}
