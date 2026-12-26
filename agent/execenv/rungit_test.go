package execenv

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"primeradiant.com/evener/gittest"
)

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
// (agent/session_tools_worktree.go's gitRunner reads res.ExitCode before err and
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
	result        ExecResult
	shellCalls    int
	gotName       string
	gotArgs       []string
	gotTimeoutMS  int
	gotWorkingDir string
}

func (e *argvOnlyEnv) Initialize() error        { return nil }
func (e *argvOnlyEnv) Cleanup()                 {}
func (e *argvOnlyEnv) WorkingDirectory() string { return "" }
func (e *argvOnlyEnv) Platform() string         { return "test" }
func (e *argvOnlyEnv) OSVersion() string        { return "test" }
func (e *argvOnlyEnv) FileExists(string) bool   { return false }
func (e *argvOnlyEnv) Glob(context.Context, string, string, ...bool) ([]string, error) {
	return nil, nil
}
func (e *argvOnlyEnv) Grep(_ context.Context, _ string, _ string, _ string, _ bool, _ int, _ string, _ ...int) (string, error) {
	return "", nil
}
func (e *argvOnlyEnv) ListDirectory(string, int) ([]DirEntry, error) { return nil, nil }
func (e *argvOnlyEnv) ReadFile(string, *int, *int) (string, error)   { return "", nil }
func (e *argvOnlyEnv) WriteFile(string, string) (string, error)      { return "", nil }
func (e *argvOnlyEnv) EditFile(string, string, string, bool) (string, error) {
	return "", nil
}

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
	result ExecResult
	// platform is what Platform reports; empty keeps the original "test"
	// fixture value so pre-existing cases are unaffected.
	platform      string
	gotCommand    string
	gotTimeoutMS  int
	gotWorkingDir string
}

func (e *shellOnlyEnv) Initialize() error        { return nil }
func (e *shellOnlyEnv) Cleanup()                 {}
func (e *shellOnlyEnv) WorkingDirectory() string { return "" }
func (e *shellOnlyEnv) Platform() string {
	if e.platform == "" {
		return "test"
	}
	return e.platform
}
func (e *shellOnlyEnv) OSVersion() string      { return "test" }
func (e *shellOnlyEnv) FileExists(string) bool { return false }
func (e *shellOnlyEnv) Glob(context.Context, string, string, ...bool) ([]string, error) {
	return nil, nil
}
func (e *shellOnlyEnv) Grep(_ context.Context, _ string, _ string, _ string, _ bool, _ int, _ string, _ ...int) (string, error) {
	return "", nil
}
func (e *shellOnlyEnv) ListDirectory(string, int) ([]DirEntry, error) { return nil, nil }
func (e *shellOnlyEnv) ReadFile(string, *int, *int) (string, error)   { return "", nil }
func (e *shellOnlyEnv) WriteFile(string, string) (string, error)      { return "", nil }
func (e *shellOnlyEnv) EditFile(string, string, string, bool) (string, error) {
	return "", nil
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
	if err := os.WriteFile(filepath.Join(plain, "git"), []byte("#!/bin/sh\nprintf plain\n"), 0o644); err != nil {
		t.Fatal(err)
	}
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
