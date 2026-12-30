package worktree

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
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
	env := &gitCommandEnv{DenyEnv: agenttest.DenyEnv{WorkDir: t.TempDir()}}
	run := NewGitRunner(t.Context(), env)

	env.result = execenv.ExecResult{Stdout: "clean\n", ExitCode: 0}
	out, err := run("status", "--short")
	if err != nil || out != "clean\n" {
		t.Fatalf("successful git = (%q, %v)", out, err)
	}
	if want := "git -c core.hooksPath=/dev/null -c core.fsmonitor=false status --short"; env.command != want {
		t.Fatalf("git command = %q, want %q", env.command, want)
	}

	env.result = execenv.ExecResult{Stdout: "partial", Stderr: "bad ref\n", ExitCode: 7}
	args := []string{"show-ref", "--verify", "refs/heads/lane"}
	out, err = run(args...)
	var gitErr *gitCmdError
	if out != "partial" || !errors.As(err, &gitErr) || gitErr.ExitCode() != 7 ||
		!slices.Equal(gitErr.args, args) || gitErr.stderr != strings.TrimSpace(env.result.Stderr) {
		t.Fatalf("failing git = (%q, %v)", out, err)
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
