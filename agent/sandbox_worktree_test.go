package agent

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/llm"
)

// sbxWorktreeSession builds a minimal session suitable for exercising the worktree
// env-swap paths (no git snapshot / project prompts, minimal prompt).
func sbxWorktreeSession(t *testing.T) *Session {
	t.Helper()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	return newSession(t, withClient(c), withConfig(SessionConfig{
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}))
}

// sbxMainAndLanes materializes a main repo with two linked worktrees.
func sbxMainAndLanes(t *testing.T) (main, laneA, laneB, home string) {
	t.Helper()
	base := t.TempDir()
	main = filepath.Join(base, "main")
	if err := os.MkdirAll(main, 0o755); err != nil {
		t.Fatal(err)
	}
	sbxGit(t, main, "init", "-q")
	sbxGit(t, main, "commit", "-q", "--allow-empty", "-m", "init")
	laneA = filepath.Join(base, "a")
	laneB = filepath.Join(base, "b")
	sbxGit(t, main, "worktree", "add", "-q", laneA, "-b", "fa")
	sbxGit(t, main, "worktree", "add", "-q", laneB, "-b", "fb")
	return evalSyms(t, main), evalSyms(t, laneA), evalSyms(t, laneB), t.TempDir()
}

func evalSyms(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Clean(r)
}

// TestWorktreeControlEnvUsesControlPolicy: the manage_worktree control env carries
// the CONTROL policy (main repo + registry writable, config/hooks denied), NOT the
// current worktree's tool policy.
func TestWorktreeControlEnvUsesControlPolicy(t *testing.T) {
	t.Parallel()
	main, laneA, _, home := sbxMainAndLanes(t)
	facts := sbxBwrapFacts(home)

	s := sbxWorktreeSession(t)
	laneEnv := execenv.NewLocalExecutionEnvironment(laneA)
	laneEnv.Sandbox = sbxResolve(t, facts, laneA, sandbox.ModeWorkspaceWrite)
	s.mu.Lock()
	s.env = laneEnv
	s.mu.Unlock()

	le, err := s.worktreeControlEnv(main)
	if err != nil {
		t.Fatalf("worktreeControlEnv: %v", err)
	}
	if le.Sandbox == nil || !le.Sandbox.Enforced() {
		t.Fatal("control env must be sandboxed")
	}
	// Anchored at the MAIN repo, not the current lane's tool root.
	if le.Sandbox.Git.WorktreeRoot != main {
		t.Errorf("control env worktree = %q, want main %q (not lane %q)", le.Sandbox.Git.WorktreeRoot, main, laneA)
	}
	registry := filepath.Join(main, ".git", "worktrees")
	if !rootGrantsAny(le.Sandbox.Spawned.WriteRoots, registry) {
		t.Errorf("control env must grant the registry %q writable: %v", registry, le.Sandbox.Spawned.WriteRoots)
	}
	for _, denied := range []string{filepath.Join(main, ".git", "config"), filepath.Join(main, ".git", "hooks")} {
		if !slices.Contains(le.Sandbox.Git.ProtectedPaths, denied) {
			t.Errorf("control env must keep %q write-protected: %v", denied, le.Sandbox.Git.ProtectedPaths)
		}
	}
}

// TestEnterExitWorktreeReRootsAndRestores: entering a managed worktree re-roots the
// session sandbox to that worktree; exiting restores the pre-worktree env with its
// original roots.
func TestEnterExitWorktreeReRootsAndRestores(t *testing.T) {
	t.Parallel()
	_, laneA, laneB, home := sbxMainAndLanes(t)
	facts := sbxBwrapFacts(home)

	s := sbxWorktreeSession(t)
	laneAEnv := execenv.NewLocalExecutionEnvironment(laneA)
	laneAEnv.Sandbox = sbxResolve(t, facts, laneA, sandbox.ModeWorkspaceWrite)
	if err := s.swapEnvAndRefresh(laneAEnv, nil); err != nil {
		t.Fatalf("swapEnvAndRefresh: %v", err)
	}

	s.enterWorktree(laneB, true)
	entered := s.currentEnv().(*execenv.LocalExecutionEnvironment)
	if entered.Sandbox == nil || entered.Sandbox.Git.WorktreeRoot != laneB {
		t.Errorf("enterWorktree must re-root the sandbox to lane B %q, got %+v", laneB, entered.Sandbox)
	}
	if !rootGrantsAny(entered.Sandbox.FileTool.WriteRoots, laneB) || rootGrantsAny(entered.Sandbox.FileTool.WriteRoots, laneA) {
		t.Errorf("entered sandbox write roots must be lane B only: %v", entered.Sandbox.FileTool.WriteRoots)
	}

	root, ok, err := s.exitWorktree()
	if err != nil || !ok || root != laneA {
		t.Fatalf("exitWorktree must restore lane A, got (%q, %v)", root, ok)
	}
	restored := s.currentEnv().(*execenv.LocalExecutionEnvironment)
	if restored.Sandbox == nil || restored.Sandbox.Git.WorktreeRoot != laneA {
		t.Errorf("exitWorktree must restore the lane A sandbox, got %+v", restored.Sandbox)
	}
	if restored.SandboxReRootError() != nil {
		t.Errorf("restoring a saved env must not re-root or error, got %v", restored.SandboxReRootError())
	}
}

// TestEnterWorktreeRefusesUnsatisfiableReRoot: a switch/create into a target whose
// sandbox policy the host cannot re-anchor is REFUSED — enterWorktree returns the
// re-root error and leaves the session in its prior confined env, never running
// unconfined in the new worktree (the cardinal fail-open).
func TestEnterWorktreeRefusesUnsatisfiableReRoot(t *testing.T) {
	t.Parallel()
	_, laneA, laneB, _ := sbxMainAndLanes(t)

	s := sbxWorktreeSession(t)
	laneAEnv := execenv.NewLocalExecutionEnvironment(laneA)
	// An ENFORCED policy that retained no resolve inputs (a hand-built literal)
	// cannot be re-rooted, so WithWorkingDirectory to any target fails closed — a
	// deterministic stand-in for a target the host cannot classify/enforce.
	laneAEnv.Sandbox = &sandbox.ResolvedPolicy{Mode: sandbox.ModeRestricted, Backend: sandbox.BackendBwrap}
	s.swapEnvAndRefresh(laneAEnv, nil)

	if err := s.enterWorktree(laneB, true); err == nil {
		t.Fatal("enterWorktree into an unsatisfiable re-root target must be refused")
	}

	cur, ok := s.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatal("session env must still be a LocalExecutionEnvironment")
	}
	if cur != laneAEnv {
		t.Error("a refused switch must leave the session in its prior env pointer")
	}
	if cur.Sandbox == nil {
		t.Error("the prior env must stay confined (Sandbox non-nil) after a refused switch")
	}
	if cur.RootDir != laneA {
		t.Errorf("session must stay rooted at the prior worktree %q, got %q", laneA, cur.RootDir)
	}

	s.mu.Lock()
	gotPath := s.worktreeCurrentPath
	gotRestore := s.worktreeRestoreEnv
	s.mu.Unlock()
	if gotPath == laneB {
		t.Error("worktreeCurrentPath must not advance to the refused target")
	}
	if gotRestore != nil {
		t.Error("a refused switch must not save a restore env")
	}
}

// rootGrantsAny reports whether any root equals or is an ancestor of target.
func rootGrantsAny(roots []string, target string) bool {
	for _, r := range roots {
		if r == target {
			return true
		}
		if rel, err := filepath.Rel(r, target); err == nil && rel != ".." && !hasDotDotPrefix(rel) {
			return true
		}
	}
	return false
}

func hasDotDotPrefix(rel string) bool {
	return rel == ".." || (len(rel) >= 3 && rel[0] == '.' && rel[1] == '.' && rel[2] == filepath.Separator)
}

// A sandboxed session is not moved to a worktree that contains its scratch and
// temp directories, and goes on working where it was.
func TestEnterWorktreeRefusesARootHoldingTheSessionDirs(t *testing.T) {
	if !sandbox.SessionTmpSupported {
		t.Skip("no session temp directory on this platform")
	}
	_, laneA, laneB, home := sbxMainAndLanes(t)
	base := filepath.Join(laneB, "tmp")
	if err := os.Mkdir(base, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(base, 0o777|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", base)
	t.Cleanup(sandbox.SetWorldTempBasesForTesting([]string{base}))

	s := sbxWorktreeSession(t)
	env := execenv.NewLocalExecutionEnvironment(laneA)
	if err := env.EnableSandbox(sbxResolve(t, sbxBwrapFacts(home), laneA, sandbox.ModeWorkspaceWrite)); err != nil {
		t.Fatalf("EnableSandbox: %v", err)
	}
	t.Cleanup(func() { _ = env.DisposeSessionScratch() })
	if err := s.swapEnvAndRefresh(env, nil); err != nil {
		t.Fatalf("swapEnvAndRefresh: %v", err)
	}

	err := s.enterWorktree(laneB, true)
	if _, refused := errors.AsType[*sandbox.RefusalError](err); !refused {
		t.Fatalf("enterWorktree error = %v, want a sandbox refusal", err)
	}
	cur := s.currentEnv().(*execenv.LocalExecutionEnvironment)
	if cur != env || cur.Wrapper == nil || cur.RootDir != laneA {
		t.Fatalf("a refused switch must leave the session confined in %s, got %+v", laneA, cur)
	}
	for _, dir := range []string{laneA, cur.SessionScratchDir()} {
		if _, err := cur.WriteFile(filepath.Join(dir, "after"), "x"); err != nil {
			t.Errorf("writing in %s after the refusal: %v", dir, err)
		}
	}
}
