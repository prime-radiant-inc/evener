package execenv

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestProjectResolver_Abs_AbsolutePath covers the absolute-path fast path
// in Abs (line 41-42).
func TestProjectResolver_Abs_AbsolutePath(t *testing.T) {
	env := &fakeExecEnv{workDir: t.TempDir()}
	r := NewProjectResolver(env)
	got, err := r.Abs("/foo/bar")
	if err != nil {
		t.Fatalf("Abs: %v", err)
	}
	if got != "/foo/bar" {
		t.Fatalf("Abs = %q, want /foo/bar", got)
	}
}

// TestProjectResolver_Abs_RelativePath covers the relative-path resolution
// in Abs (lines 44-52).
func TestProjectResolver_Abs_RelativePath(t *testing.T) {
	dir := t.TempDir()
	env := &fakeExecEnv{workDir: dir}
	r := NewProjectResolver(env)
	got, err := r.Abs("subdir")
	if err != nil {
		t.Fatalf("Abs: %v", err)
	}
	want := filepath.Join(dir, "subdir")
	if got != want {
		t.Fatalf("Abs = %q, want %q", got, want)
	}
}

// TestProjectResolver_EvalSymlinks_NonLocal covers the EvalSymlinks non-local
// path via pwd -P (lines 70-83).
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
// EvalSymlinks path where ExecCommand returns an error (line 73-74).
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
// EvalSymlinks path where pwd -P exits non-zero (line 76-77).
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
// gitBinaryMainRootStrict (line 220-224) using a fake env with a Git entry
// ancestor so the non-local branch returns an error.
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

// TestEnvHasGitEntryAncestor covers the envHasGitEntryAncestor function
// (lines 103-114).
func TestEnvHasGitEntryAncestor(t *testing.T) {
	dir := t.TempDir()
	// Create a .git entry.
	os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
	env := &fakeExecEnv{
		workDir: dir,
		exists: func(path string) bool {
			return path == filepath.Join(dir, ".git")
		},
	}
	if !envHasGitEntryAncestor(env, dir) {
		t.Fatal("expected Git entry ancestor")
	}

	// No .git — should return false.
	env2 := &fakeExecEnv{
		workDir: t.TempDir(),
		exists:  func(path string) bool { return false },
	}
	if envHasGitEntryAncestor(env2, t.TempDir()) {
		t.Fatal("expected no Git entry ancestor")
	}
}
