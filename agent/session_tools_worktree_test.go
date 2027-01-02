package agent

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/identifier"
)

func resolvedProjectID(t *testing.T, env execenv.ExecutionEnvironment, path string) string {
	t.Helper()
	project, err := identifier.ResolveProjectWith(path, execenv.NewProjectResolver(env))
	if err != nil {
		t.Fatalf("resolve project %q: %v", path, err)
	}
	return project.ID
}

// TestWorktreeRootResolutionErrorDoesNotSelectFallbackIdentity ensures a
// RuntimeDir failure is returned to the worktree caller rather than silently
// switching storage to <mainRepoRoot>/.evener/worktrees.
func TestWorktreeRootResolutionErrorDoesNotSelectFallbackIdentity(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	missingRoot := filepath.Join(t.TempDir(), "missing-main-checkout")

	project, err := worktree.ResolveProject(s.currentEnv(), missingRoot)
	if err == nil {
		t.Fatal("worktree.ResolveProject returned nil error for an unresolvable project")
	}
	if got, err := s.worktreeRecordsRootForProject("", project); err == nil {
		t.Fatalf("worktreeRecordsRootForProject selected %q for the identity a failed resolution returned", got)
	}
}

// installWorktreeSeams registers test seams for s for the rest of the test.
func installWorktreeSeams(t *testing.T, s *Session, seams worktreeTestSeams) {
	t.Helper()
	s.cfg.testOnly.worktree = seams
}

func TestRollbackFreshDelegateWorktreeUsesCarriedProjectMetadataDir(t *testing.T) {
	t.Parallel()
	root := realTempDirForTest(t)
	stateDir := realTempDirForTest(t)
	s := newSession(t, withDir(root), withConfig(SessionConfig{StateDir: stateDir}))
	project := identifier.Project{ID: "carried-project", CanonicalPath: root}
	lanePath := filepath.Join(realTempDirForTest(t), "alternate-project", "delegate")

	var gotMetaDir string
	installWorktreeSeams(t, s, worktreeTestSeams{
		useControlPolicy: func(*execenv.LocalExecutionEnvironment, string) error { return nil },
		deleteSidecar: func(dir, _ string) error {
			gotMetaDir = dir
			return nil
		},
	})
	s.cfg.testOnly.worktreeGitRunner = func(context.Context, execenv.ExecutionEnvironment) worktree.GitRunner {
		return func(...string) (string, error) { return "", nil }
	}

	s.rollbackFreshDelegateWorktree("delegate", "delegate", lanePath, project)

	want := filepath.Join(stateDir, "worktrees", project.ID, ".meta")
	if gotMetaDir != want {
		t.Fatalf("rollback metadata dir = %q, want carried Project dir %q", gotMetaDir, want)
	}
}

// TestManageWorktreeToolRegisteredRegistryOnlyNonReadOnly asserts spec §2's
// registration shape (mirroring session_init_registry_test.go's registry-tool
// checks): manage_worktree is registered directly on the registry (not part
// of the provider profile's own tool definitions, like update_goal/task_list),
// it is non-read-only (so execToolBatch serializes it, per spec), and it is
// advertised to the model via ToolDefinitions().
func TestManageWorktreeToolRegisteredRegistryOnlyNonReadOnly(t *testing.T) {
	t.Parallel()
	s := newSession(t)

	rt := s.reg.Get("manage_worktree")
	if rt == nil {
		t.Fatal("registry is missing manage_worktree")
	}
	if rt.ReadOnly {
		t.Error("manage_worktree.ReadOnly = true, want false (list is part of a stateful lifecycle tool)")
	}

	for _, td := range s.profile.ToolDefinitions() {
		if td.Name == "manage_worktree" {
			t.Error("manage_worktree must not be part of the provider profile's tool definitions (registry-only per spec §2)")
		}
	}

	found := false
	for _, td := range s.ToolDefinitions() {
		if td.Name == "manage_worktree" {
			found = true
			break
		}
	}
	if !found {
		t.Error("manage_worktree not advertised in ToolDefinitions()")
	}
}

// TestManageWorktreeToolUnknownOperationErrors asserts the dispatch switch's
// default arm returns a clear error rather than panicking or silently
// no-opping for an operation string outside the enum. All six real
// operations (create/list/switch/exit/remove/prune) landed across Tasks
// 13-16; this now exercises the fallback arm, not a stub.
func TestManageWorktreeToolUnknownOperationErrors(t *testing.T) {
	t.Parallel()
	s := newSession(t)

	rt := s.reg.Get("manage_worktree")
	if rt == nil {
		t.Fatal("registry is missing manage_worktree")
	}
	_, err := rt.Exec(t.Context(), s.currentEnv(), map[string]any{"operation": "bogus"})
	if err == nil {
		t.Fatal("expected an error for an unknown operation, got nil")
	}
}

// TestWorktreeControlEnv_NonLocalEnvErrors is a direct white-box test of
// worktreeControlEnv's own local-execution-environment guard. Every current
// call site (worktreeCreateCore, worktreeControlRun's callers) only reaches
// this function after its OWN worktreeStateSnapshot/currentEnv check already
// confirmed a local env, so the guard here is otherwise unreachable through
// the tool surface — it exists as this function's own contract
// (worktreeControlEnv is usable standalone), verified directly.
func TestWorktreeControlEnv_NonLocalEnvErrors(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	s.mu.Lock()
	s.env = &timeoutEnv{wd: "/tmp"}
	s.mu.Unlock()

	_, err := s.worktreeControlEnv("/tmp")
	if err == nil || err.Error() != "manage_worktree requires a local execution environment" {
		t.Fatalf("worktreeControlEnv with a non-local env: err = %v, want the local-execution-environment error", err)
	}
}

// TestEnterWorktree_NonLocalEnvNoOps is a direct white-box test of
// enterWorktree's own local-execution-environment guard. Every current call
// site (worktreeCreate, worktreeEnterManaged, worktreeSwitchByPath) already
// confirmed a local env before reaching it, so this guard is otherwise
// unreachable through the tool surface — verified directly as this
// function's own standalone contract, mirroring
// TestWorktreeControlEnv_NonLocalEnvErrors above.
func TestEnterWorktree_NonLocalEnvNoOps(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	s.mu.Lock()
	s.env = &timeoutEnv{wd: "/tmp"}
	before := s.worktree.CurrentPath()
	s.mu.Unlock()

	s.enterWorktree("/tmp/somewhere", true)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.worktree.CurrentPath() != before {
		t.Errorf("enterWorktree with a non-local env mutated worktreeCurrentPath: got %q, want unchanged %q", s.worktree.CurrentPath(), before)
	}
}

// TestExitWorktree_NoSavedRestoreEnvReturnsFalse is a direct white-box test
// of exitWorktree's own "nothing to restore" guard. worktreeExit's own
// worktreeStateSnapshot check already filters this case out before ever
// calling exitWorktree, so this guard is otherwise unreachable through the
// tool surface — verified directly as this function's own standalone
// contract: a fresh session that never entered a worktree has no saved
// restore env.
func TestExitWorktree_NoSavedRestoreEnvReturnsFalse(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	root, ok, err := s.exitWorktree()
	if err != nil || ok || root != "" {
		t.Fatalf("exitWorktree with no saved restore env = (%q, %v), want (\"\", false)", root, ok)
	}
}

// TestWorktreeListSummaryLine covers the F4 ergonomics fix: the list result's
// human-readable message must carry a one-line-per-lane summary (name · ahead ·
// dirty · merged), not just a bare count — a live scenario showed a strong
// model ignore the rich entries array and shell out to git log because the
// message alone read as uninformative.
func TestWorktreeListSummaryLine(t *testing.T) {
	t.Parallel()
	entries := []WorktreeListEntry{
		{Name: "untouched-lane", AheadCommits: 0, Dirty: false, Merged: true},
		{Name: "work-lane", AheadCommits: 1, Dirty: false, Merged: false},
	}
	got := worktreeListSummary(entries, nil)
	for _, want := range []string{"2 managed worktree", "untouched-lane", "work-lane", "0 ahead", "1 ahead"} {
		if !strings.Contains(got, want) {
			t.Fatalf("list summary missing %q\ngot: %s", want, got)
		}
	}
	if worktreeListSummary(nil, nil) != "0 managed worktree(s)." {
		t.Fatalf("empty summary = %q", worktreeListSummary(nil, nil))
	}
}

// TestWorktreeListSummaryUnknownState: the summary is the one line a model may
// read instead of the entries array, so an unreadable lane must not be rendered
// with the zero values that read as "empty and clean".
func TestWorktreeListSummaryUnknownState(t *testing.T) {
	t.Parallel()
	got := worktreeListSummary([]WorktreeListEntry{
		{Name: "unreadable", DirtyUnknown: true, AheadUnknown: true},
	}, nil)
	for _, want := range []string{"ahead unknown", "dirty unknown"} {
		if !strings.Contains(got, want) {
			t.Errorf("summary missing %q\ngot: %s", want, got)
		}
	}
	for _, unwanted := range []string{"0 ahead", "clean"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("summary asserted %q for a lane it could not read\ngot: %s", unwanted, got)
		}
	}
}

// TestSweepDescriptionConveysBulkCleanup covers the F2 ergonomics fix: prune's
// description must convey that it removes lanes with no unmerged work
// (including from finished sessions), not read as a narrow "stale
// registrations" chore — no live run reached for prune under the old wording.
func TestSweepDescriptionConveysBulkCleanup(t *testing.T) {
	t.Parallel()
	desc := tool.DefManageWorktree().Description
	if strings.Contains(desc, "stale worktree registrations") {
		t.Fatal("sweep still described as 'stale worktree registrations' — undersells it")
	}
	if !strings.Contains(desc, "unmerged") {
		t.Fatalf("sweep description should mention it removes lanes with no unmerged work; got: %s", desc)
	}
}
