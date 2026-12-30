package workspace

import (
	"context"
	"testing"

	"primeradiant.com/evener/agent/execenv"
)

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
