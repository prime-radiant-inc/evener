package execenv

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/gittest"
)

// The file tools write where a command could: under bubblewrap a command sees
// the worktree registry read-only, but for its own worktree's entry.

// registryEnv returns an environment that may write to a whole repository with
// linked worktrees "own" and "other", working in the main checkout or, when cwd
// names one, in that worktree. It also returns the main checkout.
func registryEnv(t *testing.T, cwd string) (env *LocalExecutionEnvironment, main string) {
	t.Helper()
	home := realTempDir(t)
	main = filepath.Join(home, "main")
	if err := os.Mkdir(main, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, main, "init", "-q")
	gittest.Run(t, main, "commit", "-q", "--allow-empty", "-m", "start")
	for _, lane := range []string{"own", "other"} {
		gittest.Run(t, main, "worktree", "add", "-q", filepath.Join(main, ".worktrees", lane))
	}
	if cwd != "" {
		cwd = filepath.Join(".worktrees", cwd)
	}
	policy := sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite, ExtraWritableRoots: []string{main}}
	return sbTestEnv(t, policy, sbTestHost(home), filepath.Join(main, cwd)), main
}

func requireGitProtected(t *testing.T, mutations map[string]error) {
	t.Helper()
	for name, err := range mutations {
		var denied *sandbox.DeniedError
		if !errors.As(err, &denied) || denied.ReasonKind != sandbox.DenialGitProtected {
			t.Errorf("%s = %v, want a protected git surface", name, err)
		}
	}
}

func TestFileToolsFollowTheReadOnlyWorktreeRegistry(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ cwd, target string }{
		"an entry, from the main checkout":                {"", "own/HEAD"},
		"a new file, from the main checkout":              {"", "own/new"},
		"a new entry, from the main checkout":             {"", "new"},
		"another entry, from a linked worktree":           {"own", "other/HEAD"},
		"a new file in one, from a linked worktree":       {"own", "other/new"},
		"a new entry, from a linked worktree":             {"own", "new"},
		"an entry of a like name, from a linked worktree": {"own", "own2"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env, main := registryEnv(t, tc.cwd)
			path := filepath.Join(main, ".git", "worktrees", filepath.FromSlash(tc.target))
			plain := filepath.Join(main, "plain")
			if err := os.WriteFile(plain, []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
			_, write := env.WriteFile(path, "x")
			_, edit := env.EditFile(path, "a", "b", false)
			approved := env.WithSandboxInvocationGrant(path, path).(*LocalExecutionEnvironment)
			requireGitProtected(t, map[string]error{
				"write":            write,
				"edit":             edit,
				"write raw":        env.WriteFileRaw(path, nil, 0o644),
				"write node":       env.WriteNodeFile(path, nil, 0o644, false, false),
				"append":           env.AppendNodeFile(path, nil, 0o644, false, false),
				"make directory":   env.MkdirNode(path+".d", 0o755, false, false),
				"make directories": env.MkdirNode(filepath.Join(path+".d", "e"), 0o755, false, true),
				"rename from":      env.RenamePath(path, filepath.Join(main, "moved")),
				"rename to":        env.RenameNode(plain, path),
				"unlink":           env.UnlinkNode(path),
				"remove":           env.RemovePath(path),
				"remove tree":      env.RmNode(path, true, false),
				"approved write":   approved.WriteFileRaw(path, nil, 0o644),
			})
		})
	}
}

func TestFileToolsKeepTheWorktreeRegistryInPlace(t *testing.T) {
	t.Parallel()
	for _, dir := range []string{".git/worktrees", ".git/worktrees/own", ".git/worktrees/other"} {
		t.Run(dir, func(t *testing.T) {
			t.Parallel()
			env, main := registryEnv(t, "own")
			dir := filepath.Join(main, filepath.FromSlash(dir))
			requireGitProtected(t, map[string]error{
				"rename":      env.RenamePath(dir, filepath.Join(main, "moved")),
				"remove tree": env.RmNode(dir, true, false),
			})
		})
	}
}

func TestFileToolsWriteInTheirOwnWorktreeEntry(t *testing.T) {
	t.Parallel()
	env, main := registryEnv(t, "own")
	entry := filepath.Join(main, ".git", "worktrees", "own")
	if err := errors.Join(
		env.WriteFileRaw(filepath.Join(entry, "note"), nil, 0o644),
		env.WriteFileRaw(filepath.Join(entry, "dir", "note"), nil, 0o644),
		env.MkdirNode(filepath.Join(entry, "dir", "sub"), 0o755, false, true),
		env.RenamePath(filepath.Join(entry, "note"), filepath.Join(entry, "dir", "moved")),
		env.RmNode(filepath.Join(entry, "dir"), true, false),
	); err != nil {
		t.Errorf("writing in the session's own entry: %v", err)
	}
	if err := env.WriteFileRaw(filepath.Join(main, ".worktrees", "other", "file"), nil, 0o644); err != nil {
		t.Errorf("writing a file of another worktree: %v", err)
	}
}

// Evener's own worktree operations edit the registry through this policy.
func TestControlPolicyFileToolsWriteInTheWorktreeRegistry(t *testing.T) {
	t.Parallel()
	for _, cwd := range []string{"", "own"} {
		env, main := registryEnv(t, cwd)
		control := env.WithControlPolicy(main)
		t.Cleanup(control.Cleanup)
		marker := filepath.Join(main, ".git", "worktrees", "other", "marker")
		if err := errors.Join(control.WriteFileRaw(marker, nil, 0o644), control.RemovePath(marker)); err != nil {
			t.Errorf("from %q: %v", cwd, err)
		}
	}
}
