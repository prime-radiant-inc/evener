package agent

import (
	"context"
	"errors"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
)

// The production git runner sends one hardened git command line to the
// environment and maps the result: stdout comes back with success, a non-zero
// exit becomes a typed error carrying the exit code with the stdout git wrote.
func TestGitRunner_MapsEnvironmentResult(t *testing.T) {
	t.Parallel()
	env := &worktreeFaultExecEnv{DenyEnv: &agenttest.DenyEnv{WorkDir: t.TempDir()}}
	run := gitRunner(context.Background(), env)

	env.result = execenv.ExecResult{Stdout: "clean\n", ExitCode: 0}
	out, err := run("status", "--short")
	if err != nil || out != "clean\n" {
		t.Fatalf("successful git = (%q, %v)", out, err)
	}
	if want := "git " + strings.Join(safeWorktreeGitArgs, " ") + " status --short"; env.command != want {
		t.Fatalf("git command = %q, want %q", env.command, want)
	}

	env.result = execenv.ExecResult{Stdout: "partial", Stderr: "bad ref\n", ExitCode: 7}
	out, err = run("show-ref", "--verify", "refs/heads/lane")
	var gitErr *gitCmdError
	if out != "partial" || !errors.As(err, &gitErr) || gitErr.ExitCode() != 7 {
		t.Fatalf("failing git = (%q, %v)", out, err)
	}
}
