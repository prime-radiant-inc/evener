//go:build unix

package execenv

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testfs"
)

// workspaceHoldingTheTempDir is a workspace with the process temp dir inside
// it, which is also the first world temp base; rest are the bases after it.
func workspaceHoldingTheTempDir(t *testing.T, workspace string, rest ...string) (tempDir string) {
	t.Helper()
	tempDir = openTempBase(t, filepath.Join(workspace, "tmp"))
	t.Setenv("TMPDIR", tempDir)
	t.Cleanup(sandbox.SetWorldTempBasesForTesting(append([]string{tempDir}, rest...)))
	return tempDir
}

func requireEmptyDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("%s holds %v, want nothing", dir, entries)
	}
}

// A sandboxed session's directories go in the first base outside its write
// roots, and nothing is left in a base that was skipped.
func TestEnableSandboxSkipsABaseInsideAWriteRoot(t *testing.T) {
	for _, session := range []string{"S1", ""} {
		t.Run("session "+session, func(t *testing.T) {
			workspace, outside := testfs.CanonicalTempDir(t), openTempBase(t, filepath.Join(testfs.CanonicalTempDir(t), "base"))
			tempDir := workspaceHoldingTheTempDir(t, workspace, outside)
			env := NewLocalExecutionEnvironment(workspace)
			env.SetScratchIdentity(session, session)
			if err := env.EnableSandbox(resolvedAt(t, t.TempDir(), workspace, sandbox.ModeWorkspaceWrite)); err != nil {
				t.Fatalf("EnableSandbox: %v", err)
			}
			t.Cleanup(func() { _ = env.DisposeSessionScratch() })
			for _, dir := range []string{env.Wrapper.ScratchDir(), env.Wrapper.TmpDir()} {
				if !identifier.PathUnder(dir, outside) {
					t.Errorf("session directory %s is not in %s", dir, outside)
				}
			}
			requireEmptyDir(t, tempDir)
		})
	}
}

// A temp directory minted before the sandbox was enabled is not handed to it
// when a write root contains that directory.
func TestEnableSandboxReplacesATempDirInsideAWriteRoot(t *testing.T) {
	workspace, outside := testfs.CanonicalTempDir(t), openTempBase(t, filepath.Join(testfs.CanonicalTempDir(t), "base"))
	workspaceHoldingTheTempDir(t, workspace, outside)
	env := NewLocalExecutionEnvironment(workspace)
	env.SetScratchIdentity("S1", "S1")
	t.Cleanup(func() { _ = env.DisposeSessionScratch() })
	earlier := env.ownedTmpDir()
	if !identifier.PathUnder(earlier, workspace) {
		t.Fatalf("unsandboxed temp directory = %q, want one in the workspace", earlier)
	}
	if err := env.EnableSandbox(resolvedAt(t, t.TempDir(), workspace, sandbox.ModeWorkspaceWrite)); err != nil {
		t.Fatalf("EnableSandbox: %v", err)
	}
	if got := env.Wrapper.TmpDir(); !identifier.PathUnder(got, outside) {
		t.Errorf("sandboxed temp directory = %s, want one in %s", got, outside)
	}
	if err := env.DisposeSessionScratch(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(earlier); !os.IsNotExist(err) {
		t.Errorf("the earlier temp directory outlived the session: %v", err)
	}
}

// With every base inside a write root the sandbox does not start, and leaves
// nothing behind.
func TestEnableSandboxRefusesWhenEveryBaseIsInsideAWriteRoot(t *testing.T) {
	workspace := testfs.CanonicalTempDir(t)
	tempDir := workspaceHoldingTheTempDir(t, workspace)
	env := NewLocalExecutionEnvironment(workspace)
	env.SetScratchIdentity("S1", "S1")
	if err := env.EnableSandbox(resolvedAt(t, t.TempDir(), workspace, sandbox.ModeWorkspaceWrite)); err == nil {
		_ = env.DisposeSessionScratch()
		t.Fatal("EnableSandbox accepted session directories inside a write root")
	}
	if env.Wrapper != nil || env.Sandbox != nil {
		t.Error("a refused sandbox was left attached")
	}
	requireEmptyDir(t, tempDir)
}

// scratchProvisions are the ways an env comes to its session's scratch. Each
// provisions env's and returns it.
var scratchProvisions = map[string]func(*testing.T, *LocalExecutionEnvironment) string{
	"sandboxed": func(t *testing.T, env *LocalExecutionEnvironment) string {
		if err := env.EnableSandbox(resolvedAt(t, t.TempDir(), env.RootDir, sandbox.ModeWorkspaceWrite)); err != nil {
			t.Fatalf("EnableSandbox: %v", err)
		}
		return env.SessionScratchDir()
	},
	"unsandboxed": func(_ *testing.T, env *LocalExecutionEnvironment) string {
		return env.unsandboxedScratchDir()
	},
	"uploads": func(t *testing.T, env *LocalExecutionEnvironment) string {
		dir, _, err := env.EnsureSessionScratch()
		if err != nil {
			t.Fatalf("EnsureSessionScratch: %v", err)
		}
		return dir
	},
}

// twoTempBases makes the process temp dir a base where this user's directory
// cannot be used, with a usable one after it. Removing blocker makes the first
// usable too.
func twoTempBases(t *testing.T) (usable, blocker string) {
	t.Helper()
	unusable := openTempBase(t, filepath.Join(testfs.CanonicalTempDir(t), "unusable"))
	usable = openTempBase(t, filepath.Join(testfs.CanonicalTempDir(t), "usable"))
	blocker = sandbox.UserTempDir(unusable)
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", unusable)
	t.Cleanup(sandbox.SetWorldTempBasesForTesting([]string{unusable, usable}))
	return usable, blocker
}

// A base where this user's directory cannot be used sends the scratch to the next
// one, as it does the temp directory.
func TestScratchSkipsABaseWhoseUserDirCannotBeUsed(t *testing.T) {
	for name, provision := range scratchProvisions {
		for _, session := range []string{"S1", ""} {
			t.Run(name+"/session "+session, func(t *testing.T) {
				usable, _ := twoTempBases(t)
				env := NewLocalExecutionEnvironment(testfs.CanonicalTempDir(t))
				env.SetScratchIdentity(session, session)
				t.Cleanup(func() { _ = env.DisposeSessionScratch() })
				if dir := provision(t, env); !identifier.PathUnder(dir, usable) {
					t.Errorf("scratch = %q, want one in %s", dir, usable)
				}
			})
		}
	}
}

// A session that starts again reopens the scratch that holds its files, also when
// a base ahead of that one has become usable since.
func TestAResumedSessionReopensTheScratchThatHoldsItsFiles(t *testing.T) {
	for name, provision := range scratchProvisions {
		t.Run(name, func(t *testing.T) {
			_, blocker := twoTempBases(t)
			workspace := testfs.CanonicalTempDir(t)
			life := func() string {
				env := NewLocalExecutionEnvironment(workspace)
				env.SetScratchIdentity("S1", "S1")
				dir := provision(t, env)
				if err := env.EndSessionScratch(); err != nil {
					t.Fatal(err)
				}
				return dir
			}
			earlier := life()
			if err := os.Remove(blocker); err != nil {
				t.Fatal(err)
			}
			if resumed := life(); resumed != earlier {
				t.Errorf("the resumed session's scratch is %s, its files are in %s", resumed, earlier)
			}
		})
	}
}

// A session whose scratch is in an older tree keeps working there, also when only
// its record says which base that is in.
func TestAResumedSessionReopensAnOlderScratch(t *testing.T) {
	for name, provision := range scratchProvisions {
		for _, recorded := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/recorded %v", name, recorded), func(t *testing.T) {
				base := openTempBase(t, filepath.Join(testfs.CanonicalTempDir(t), "base"))
				t.Setenv("TMPDIR", base)
				t.Cleanup(sandbox.SetWorldTempBasesForTesting([]string{base}))
				env := NewLocalExecutionEnvironment(testfs.CanonicalTempDir(t))
				env.SetScratchIdentity("ROOT", "S1")
				if recorded {
					base = testfs.CanonicalTempDir(t)
					env.SetRecordedScratchBase(base)
				}
				t.Cleanup(func() { _ = env.DisposeSessionScratch() })
				earlier := filepath.Join(base, "evener-scratch-ROOT", "S1")
				if err := os.MkdirAll(earlier, 0o700); err != nil {
					t.Fatal(err)
				}
				if dir := provision(t, env); dir != earlier {
					t.Errorf("the resumed session's scratch is %s, its files are in %s", dir, earlier)
				}
				if env.SessionScratchBase() != base || env.SessionScratchTreeRoot() != "ROOT" {
					t.Errorf("recorded base %s and root %s", env.SessionScratchBase(), env.SessionScratchTreeRoot())
				}
			})
		}
	}
}

// Scratch that a root the sandbox can write has come to contain is not reopened
// there, whatever it holds.
func TestASandboxedResumeLeavesAScratchInsideAWriteRoot(t *testing.T) {
	workspace, outside := testfs.CanonicalTempDir(t), openTempBase(t, filepath.Join(testfs.CanonicalTempDir(t), "base"))
	workspaceHoldingTheTempDir(t, workspace, outside)
	earlier := NewLocalExecutionEnvironment(workspace)
	earlier.SetScratchIdentity("S1", "S1")
	if dir := earlier.unsandboxedScratchDir(); !identifier.PathUnder(dir, workspace) {
		t.Fatalf("unsandboxed scratch = %q, want one in the workspace", dir)
	}
	if err := earlier.EndSessionScratch(); err != nil {
		t.Fatal(err)
	}
	env := NewLocalExecutionEnvironment(workspace)
	env.SetScratchIdentity("S1", "S1")
	t.Cleanup(func() { _ = env.DisposeSessionScratch() })
	if err := env.EnableSandbox(resolvedAt(t, t.TempDir(), workspace, sandbox.ModeWorkspaceWrite)); err != nil {
		t.Fatalf("EnableSandbox: %v", err)
	}
	if dir := env.SessionScratchDir(); !identifier.PathUnder(dir, outside) {
		t.Errorf("sandboxed scratch = %q, want one in %s", dir, outside)
	}
}
