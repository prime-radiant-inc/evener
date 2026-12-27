package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/llm"
)

// These are REAL-git integration tests for the manage_worktree list and sweep
// arms (spec §5 list steps 1-3; sweep passes 1-3). They reuse
// wtRepo/wtGit/newWorktreeRepo/wtLaunchSession from
// session_tools_worktree_create_test.go and session_tools_worktree_switch_test.go.

// listOp drives the list operation through the registered tool surface.
func (r *wtRepo) listOp(t *testing.T) (map[string]any, error) {
	return r.listOpArgs(t, nil)
}

func (r *wtRepo) listOpArgs(t *testing.T, extra map[string]any) (map[string]any, error) {
	t.Helper()
	rt := r.s.reg.Get("manage_worktree")
	if rt == nil {
		t.Fatal("registry is missing manage_worktree")
	}
	args := map[string]any{"operation": "list"}
	maps.Copy(args, extra)
	out, err := rt.Exec(t.Context(), r.s.currentEnv(), args)
	if err != nil {
		return nil, err
	}
	m, ok := out.(map[string]any)
	if !ok {
		t.Fatalf("list result is %T, want map[string]any", out)
	}
	return m, nil
}

func TestWorktreeList_Pagination(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	r.addManagedWorktreeFixture(t, "page-lane-1")
	r.addManagedWorktreeFixture(t, "page-lane-2")
	r.addManagedWorktreeFixture(t, "page-lane-3")

	// Page 1: limit=2, offset=0
	p1, err := r.listOpArgs(t, map[string]any{"limit": 2, "offset": 0})
	if err != nil {
		t.Fatalf("list page 1: %v", err)
	}
	entries1 := listEntries(t, p1)
	if len(entries1) != 2 {
		t.Fatalf("page 1 entries count = %d, want 2", len(entries1))
	}
	if p1["total_entries"] != 3 {
		t.Fatalf("page 1 total_entries = %v, want 3", p1["total_entries"])
	}
	if p1["truncated"] != true {
		t.Fatalf("page 1 truncated = %v, want true", p1["truncated"])
	}
	if p1["next_offset"] != 2 {
		t.Fatalf("page 1 next_offset = %v, want 2", p1["next_offset"])
	}

	// Page 2: limit=2, offset=2
	p2, err := r.listOpArgs(t, map[string]any{"limit": 2, "offset": 2})
	if err != nil {
		t.Fatalf("list page 2: %v", err)
	}
	entries2 := listEntries(t, p2)
	if len(entries2) != 1 {
		t.Fatalf("page 2 entries count = %d, want 1", len(entries2))
	}
	if p2["total_entries"] != 3 {
		t.Fatalf("page 2 total_entries = %v, want 3", p2["total_entries"])
	}
	if p2["truncated"] != false {
		t.Fatalf("page 2 truncated = %v, want false", p2["truncated"])
	}

	// Page 3: offset >= total (empty page beyond bounds)
	p3, err := r.listOpArgs(t, map[string]any{"limit": 2, "offset": 10})
	if err != nil {
		t.Fatalf("list page 3: %v", err)
	}
	entries3 := listEntries(t, p3)
	if len(entries3) != 0 {
		t.Fatalf("page 3 entries count = %d, want 0", len(entries3))
	}
	if p3["total_entries"] != 3 {
		t.Fatalf("page 3 total_entries = %v, want 3", p3["total_entries"])
	}
	if p3["truncated"] != false {
		t.Fatalf("page 3 truncated = %v, want false", p3["truncated"])
	}
}

func TestWorktreeList_BoundsAndValidation(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	r.addManagedWorktreeFixture(t, "v-lane-1")

	// Negative limit
	if _, err := r.listOpArgs(t, map[string]any{"limit": -1}); !errors.Is(err, ErrWorktreeInvalidLimit) {
		t.Fatalf("expected error for limit -1, got: %v", err)
	}

	// Zero limit
	if _, err := r.listOpArgs(t, map[string]any{"limit": 0}); !errors.Is(err, ErrWorktreeInvalidLimit) {
		t.Fatalf("expected error for limit 0, got: %v", err)
	}

	// Negative offset
	if _, err := r.listOpArgs(t, map[string]any{"offset": -1}); !errors.Is(err, ErrWorktreeInvalidOffset) {
		t.Fatalf("expected error for offset -1, got: %v", err)
	}

	// Huge offset (1e20)
	p, err := r.listOpArgs(t, map[string]any{"offset": 1e20})
	if err != nil {
		t.Fatalf("unexpected error for huge offset: %v", err)
	}
	entries := listEntries(t, p)
	if len(entries) != 0 {
		t.Fatalf("expected 0 entries for huge offset, got: %d", len(entries))
	}
}

func TestWorktreeList_ExecuteCall_NoMaxCharsTruncation(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)

	// Create 18 managed + 6 unmanaged = 24 total worktrees with realistic paths
	for i := 1; i <= 18; i++ {
		name := fmt.Sprintf("feature-manage-worktree-pagination-fix-step-%02d", i)
		r.addManagedWorktreeFixture(t, name)
	}
	for i := 1; i <= 6; i++ {
		name := fmt.Sprintf("unmanaged-scratch-testing-lane-step-%02d", i)
		r.addUnmanagedWorktreeFixture(t, name, name)
	}

	// Execute through r.s.reg.ExecuteCall with default limit
	ctx := t.Context()
	call := llm.ToolCallData{
		ID:        "list-call-1",
		Name:      "manage_worktree",
		Arguments: json.RawMessage(`{"operation":"list"}`),
	}
	res := r.s.reg.ExecuteCall(ctx, r.s.currentEnv(), call)
	if res.IsError {
		t.Fatalf("ExecuteCall failed: %s", res.Output)
	}
	if res.Truncated {
		t.Fatalf("ExecuteCall truncated output mid-JSON at MaxChars=20,000! Output len=%d", len(res.Output))
	}

	var parsed map[string]any
	if err := json.Unmarshal([]byte(res.Output), &parsed); err != nil {
		t.Fatalf("ExecuteCall output is not valid JSON: %v\nOutput: %s", err, res.Output)
	}

	if parsed["total_entries"] != float64(18) {
		t.Fatalf("total_entries = %v, want 18", parsed["total_entries"])
	}
	if parsed["total_unmanaged"] != float64(6) {
		t.Fatalf("total_unmanaged = %v, want 6", parsed["total_unmanaged"])
	}
	if parsed["truncated"] != true {
		t.Fatalf("page 1 should be truncated")
	}

	// Traverse all pages using next_offset
	visitedManaged := make(map[string]bool)
	visitedUnmanaged := make(map[string]bool)

	offset := 0
	for {
		argsJSON, _ := json.Marshal(map[string]any{
			"operation": "list",
			"offset":    offset,
			"limit":     15,
		})
		pageCall := llm.ToolCallData{
			ID:        fmt.Sprintf("page-%d", offset),
			Name:      "manage_worktree",
			Arguments: json.RawMessage(argsJSON),
		}
		pageRes := r.s.reg.ExecuteCall(ctx, r.s.currentEnv(), pageCall)
		if pageRes.IsError || pageRes.Truncated {
			t.Fatalf("page at offset %d failed (isError=%v, truncated=%v): %s", offset, pageRes.IsError, pageRes.Truncated, pageRes.Output)
		}

		var pageData map[string]any
		if err := json.Unmarshal([]byte(pageRes.Output), &pageData); err != nil {
			t.Fatalf("invalid json on page at offset %d: %v", offset, err)
		}

		entries, _ := pageData["entries"].([]any)
		for _, raw := range entries {
			e := raw.(map[string]any)
			name := e["name"].(string)
			if visitedManaged[name] {
				t.Fatalf("duplicate managed worktree visited: %s", name)
			}
			visitedManaged[name] = true
		}

		unmanaged, _ := pageData["unmanaged"].([]any)
		for _, raw := range unmanaged {
			u := raw.(map[string]any)
			path := u["path"].(string)
			if visitedUnmanaged[path] {
				t.Fatalf("duplicate unmanaged worktree visited: %s", path)
			}
			visitedUnmanaged[path] = true
		}

		isTruncated, _ := pageData["truncated"].(bool)
		if !isTruncated {
			break
		}
		nextOffset, ok := pageData["next_offset"].(float64)
		if !ok || int(nextOffset) <= offset {
			t.Fatalf("invalid or non-advancing next_offset: %v (current %d)", pageData["next_offset"], offset)
		}
		offset = int(nextOffset)
	}

	if len(visitedManaged) != 18 {
		t.Fatalf("visited %d managed worktrees, want 18", len(visitedManaged))
	}
	if len(visitedUnmanaged) != 6 {
		t.Fatalf("visited %d unmanaged worktrees, want 6", len(visitedUnmanaged))
	}
}

// sweepOp drives the sweep operation through the registered tool surface.
func (r *wtRepo) sweepOp(t *testing.T) (map[string]any, error) {
	return r.sweepOpArgs(t, nil)
}

// sweepOpArgs drives the sweep operation with extra tool arguments beyond the
// operation name (the orphan arm's orphaned_delegate_days).
func (r *wtRepo) sweepOpArgs(t *testing.T, extra map[string]any) (map[string]any, error) {
	t.Helper()
	rt := r.s.reg.Get("manage_worktree")
	if rt == nil {
		t.Fatal("registry is missing manage_worktree")
	}
	args := map[string]any{"operation": "sweep"}
	maps.Copy(args, extra)
	out, err := rt.Exec(t.Context(), r.s.currentEnv(), args)
	if err != nil {
		return nil, err
	}
	m, ok := out.(map[string]any)
	if !ok {
		t.Fatalf("sweep result is %T, want map[string]any", out)
	}
	return m, nil
}

// listEntries extracts the "entries" slice from a list result as
// []map[string]any, failing the test on a shape mismatch.
func listEntries(t *testing.T, out map[string]any) []map[string]any {
	t.Helper()
	raw, ok := out["entries"].([]map[string]any)
	if !ok {
		t.Fatalf("entries is %T, want []map[string]any", out["entries"])
	}
	return raw
}

// findEntry locates the entry named name, failing the test if absent.
func findEntry(t *testing.T, entries []map[string]any, name string) map[string]any {
	t.Helper()
	for _, e := range entries {
		if e["name"] == name {
			return e
		}
	}
	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = fmt.Sprint(e["name"])
	}
	t.Fatalf("no entry named %q; have %v", name, names)
	return nil
}

// sweepEntries extracts "removed" or "skipped" from a prune result.
func sweepEntries(t *testing.T, out map[string]any, key string) []map[string]any {
	t.Helper()
	raw, ok := out[key].([]map[string]any)
	if !ok {
		t.Fatalf("%s is %T, want []map[string]any", key, out[key])
	}
	return raw
}

// findSweepEntry locates a prune-report entry by name across removed/skipped
// lists, failing the test if absent.
func findSweepEntry(t *testing.T, entries []map[string]any, name string) map[string]any {
	t.Helper()
	for _, e := range entries {
		if e["name"] == name {
			return e
		}
	}
	return nil
}

// commitInWorktree writes name/content and commits it inside dir, returning
// the new HEAD SHA.
func commitInWorktree(t *testing.T, dir, name, content, msg string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	wtGit(t, dir, "add", name)
	wtGit(t, dir, "commit", "-m", msg)
	return strings.TrimSpace(wtGit(t, dir, "rev-parse", "HEAD"))
}

// ageSidecar backdates name's sidecar mtime by age, so prune sweep 2's grace
// check (mtime-judged, spec §5) treats it as no longer fresh.
func ageSidecar(t *testing.T, metaDir, name string, age time.Duration) {
	t.Helper()
	path := filepath.Join(metaDir, worktree.EncodeSidecarName(name)+".json")
	old := time.Now().Add(-age)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatalf("chtimes %s: %v", path, err)
	}
}

func (r *wtRepo) seedRemovedSidecar(t *testing.T, name, tipAtRemoval string) string {
	t.Helper()
	canonicalMain := r.canonicalMain(t)
	metaDir := r.metaDir(t, canonicalMain)
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatalf("mkdir metaDir: %v", err)
	}
	sc := worktree.Sidecar{
		Name:            name,
		Branch:          name,
		BaseSHA:         r.head,
		MergeTarget:     "main",
		OriginalRoot:    canonicalMain,
		CreatorSession:  r.s.id,
		WorktreeRemoved: true,
		TipSHAAtRemoval: tipAtRemoval,
		CreatedAt:       time.Now().UTC().Format(time.RFC3339),
	}
	if err := worktree.WriteSidecarExcl(metaDir, name, sc); err != nil {
		t.Fatalf("write sidecar: %v", err)
	}
	return metaDir
}

func (r *wtRepo) commitInMainCheckout(t *testing.T, branch, name, content, msg string) string {
	t.Helper()
	if branchExistsInRepo(t, r.mainRoot, branch) {
		wtGit(t, r.mainRoot, "checkout", branch)
	} else {
		wtGit(t, r.mainRoot, "checkout", "-b", branch, r.head)
	}
	defer wtGit(t, r.mainRoot, "checkout", "main")
	if err := os.WriteFile(filepath.Join(r.mainRoot, name), []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	wtGit(t, r.mainRoot, "add", name)
	wtGit(t, r.mainRoot, "commit", "-m", msg)
	return strings.TrimSpace(wtGit(t, r.mainRoot, "rev-parse", "HEAD"))
}

// addOrphanedBranchLaneFixture registers a managed worktree whose sidecar
// records branch, which does not exist: the state a delegate dispose, or an
// earlier collection whose worktree remove survived a crash, leaves behind. The
// worktree is detached, so it can be removed without the missing branch.
func (r *wtRepo) addOrphanedBranchLaneFixture(t *testing.T, name, branch string) string {
	t.Helper()
	canonicalMain := r.canonicalMain(t)
	path := r.managedPath(t, canonicalMain, name)
	metaDir := r.metaDir(t, canonicalMain)
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatalf("mkdir metaDir: %v", err)
	}
	mergeTarget := strings.TrimSpace(wtGit(t, r.mainRoot, "branch", "--show-current"))
	sc := worktree.Sidecar{
		Name:           name,
		Branch:         branch,
		BaseSHA:        r.head,
		MergeTarget:    mergeTarget,
		OriginalRoot:   canonicalMain,
		CreatorSession: r.s.id,
		CreatedAt:      time.Now().UTC().Format(time.RFC3339),
	}
	if err := worktree.WriteSidecarExcl(metaDir, name, sc); err != nil {
		t.Fatalf("write sidecar: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir worktree parent: %v", err)
	}
	wtGit(t, r.mainRoot, "worktree", "add", "--detach", "--", path, r.head)
	return path
}

// ============================================================
// list
// ============================================================

// failAllWorktreeGit makes every lifecycle git call fail at the session's git
// boundary, the way a host with no usable git binary does, so the operation
// under test produces its failure in-process instead of forking a git command
// and waiting it out.
var errWorktreeGitUnavailable = errors.New(`exec: "git": executable file not found in $PATH`)

func failAllWorktreeGit(s *Session) {
	scriptedGitRunner(s, func([]string) (string, error, bool) {
		return "", errWorktreeGitUnavailable, true
	})
}

// TestWorktreeList_NotInGitRepo covers worktreeList's own "not in a git
// repository" guard.
func TestWorktreeList_NotInGitRepo(t *testing.T) {
	t.Parallel()
	dir := t.TempDir() // not a git repo at all
	s := newSession(t, withDir(dir))
	_, err := s.worktreeList(context.Background())
	if err == nil || !strings.Contains(err.Error(), "not in a git repository") {
		t.Fatalf("list outside a git repo: err = %v, want the not-in-a-git-repository error", err)
	}
}

// TestWorktreeList_ListWorktreesErrorsWhenGitUnavailable covers step 1's
// own `git worktree list --porcelain` error branch.
func TestWorktreeList_ListWorktreesErrorsWhenGitUnavailable(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	failAllWorktreeGit(r.s)

	_, err := r.listOp(t)
	if err == nil || !strings.Contains(err.Error(), "listing worktrees") {
		t.Fatalf("list with git hidden: err = %v, want the listing-worktrees error", err)
	}
}

// TestWorktreeSweep_NotInGitRepo covers worktreeSweep's own "not in a git
// repository" guard.
func TestWorktreeSweep_NotInGitRepo(t *testing.T) {
	t.Parallel()
	dir := t.TempDir() // not a git repo at all
	s := newSession(t, withDir(dir))
	_, err := s.worktreeSweep(context.Background(), 0)
	if err == nil || !strings.Contains(err.Error(), "not in a git repository") {
		t.Fatalf("prune outside a git repo: err = %v, want the not-in-a-git-repository error", err)
	}
}

// TestWorktreeSweep_DispatchPropagatesNonLocalEnvError covers the
// manage_worktree tool DISPATCH layer's own `if err != nil { return nil, err
// }` for the "sweep" operation specifically: sweep is documented as "never
// errors" for every scenario reachable through real git state, so the only way
// to observe this dispatch-level error-propagation branch is the
// non-local-execution-environment guard, driven through rt.Exec exactly as the
// model would invoke it.
func TestWorktreeSweep_DispatchPropagatesNonLocalEnvError(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t).wt()
	r.s.mu.Lock()
	r.s.env = &timeoutEnv{wd: r.mainRoot}
	r.s.mu.Unlock()

	_, err := r.sweepOp(t)
	if !errors.Is(err, errWorktreeLocalEnvRequired) {
		t.Fatalf("sweep via dispatch: err = %v, want the shared local-execution-environment refusal", err)
	}
}

// TestWorktreeList_GitUnavailableLifecycleOpsErrorClearly stays on REAL git:
// its subject is the absence of a git binary — ResolveMainRepoRoot's structural
// walk succeeding over a real repo with PATH emptied, and a lifecycle op failing
// through a real absent subprocess. A scripted runner would answer every command
// and there would be no missing binary to prove anything about.
func TestWorktreeList_GitUnavailableLifecycleOpsErrorClearly(t *testing.T) {
	r := newWorktreeRepo(t)
	if _, err := r.create(t, map[string]any{"name": "lane"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit: %v", err)
	}

	// Hide git entirely.
	t.Setenv("PATH", t.TempDir())
	if _, lookErr := exec.LookPath("git"); lookErr == nil {
		t.Skip("git still resolvable after PATH override; cannot prove the no-git path")
	}

	// ResolveMainRepoRoot's structural walk needs no git binary at all (the
	// execenv-level guarantee is proven directly in
	// agent/execenv/gitpath_mainroot_test.go's
	// TestResolveMainRepoRoot_StructuralWithoutGit; this corroborates it at
	// the manage_worktree call site, over the main checkout root itself).
	got := execenv.ResolveMainRepoRoot(r.s.currentEnv().(*execenv.LocalExecutionEnvironment), r.mainRoot)
	if got != r.canonicalMain(t) {
		t.Fatalf("ResolveMainRepoRoot without git = %q, want %q (main root, resolved structurally)", got, r.canonicalMain(t))
	}

	// A lifecycle operation (list) needs an actual git subprocess and must
	// fail cleanly (a non-nil error, not a panic and not a silent empty
	// success) when it is unavailable.
	rt := r.s.reg.Get("manage_worktree")
	if rt == nil {
		t.Fatal("registry is missing manage_worktree")
	}
	_, err := rt.Exec(t.Context(), r.s.currentEnv(), map[string]any{"operation": "list"})
	if err == nil {
		t.Fatal("expected list to error cleanly when git is unavailable")
	}
	if !strings.Contains(err.Error(), "manage_worktree list:") {
		t.Errorf("error = %q, want it to carry the manage_worktree list: prefix", err.Error())
	}
}

// TestWorktreeSweep_Sweep1ErrorPropagatesWhenGitUnavailable covers
// error-propagation from worktreeSweep's own first `worktree list --porcelain`
// call: with every git call failing, that listing fails and worktreeSweep must
// surface it rather than continuing to sweep 2/3. The name predates this
// coverage: the listing fails before collectRegisteredLanes, the first sweep,
// is called, so the sweep-1 error path is not what this test exercises.
func TestWorktreeSweep_Sweep1ErrorPropagatesWhenGitUnavailable(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	failAllWorktreeGit(r.s)

	_, err := r.sweepOp(t)
	if !errors.Is(err, errWorktreeGitUnavailable) {
		t.Fatalf("prune with git unavailable for sweep 1: err = %v, want the git-unavailable error", err)
	}
}

func TestWorktreeList_DoesNotSweep(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)

	// A non-managed sibling worktree, created directly with git (never
	// touched by manage_worktree), whose directory then goes missing —
	// exactly the "sibling lane on an unmounted volume" case spec §5 list
	// step 1 says list must never deregister.
	siblingPath := r.addSiblingWorktree(t, "sibling", "sibling-branch")
	if err := os.RemoveAll(siblingPath); err != nil {
		t.Fatalf("remove sibling dir: %v", err)
	}

	before := wtGit(t, r.mainRoot, "worktree", "list", "--porcelain")
	foundBefore := false
	for _, e := range worktree.ParsePorcelain(before) {
		if filepath.Clean(e.Path) == filepath.Clean(siblingPath) {
			foundBefore = true
			if !e.Prunable {
				t.Fatal("sibling entry should be prunable once its directory is gone")
			}
		}
	}
	if !foundBefore {
		t.Fatal("sibling entry missing before list even ran")
	}

	if _, err := r.listOp(t); err != nil {
		t.Fatalf("list: %v", err)
	}

	after := wtGit(t, r.mainRoot, "worktree", "list", "--porcelain")
	foundAfter := false
	for _, e := range worktree.ParsePorcelain(after) {
		if filepath.Clean(e.Path) == filepath.Clean(siblingPath) {
			foundAfter = true
		}
	}
	if !foundAfter {
		t.Fatal("list deregistered the non-managed prunable sibling; list must never run `git worktree prune`")
	}
}

func TestWorktreeList_StalenessFieldsThreeWorktreeFixture(t *testing.T) {
	assertFreshMetadata := func(t *testing.T, e map[string]any) {
		t.Helper()
		age, ok := e["age_seconds"].(float64)
		if !ok || age < 0 || age > 60 {
			t.Errorf("%v.age_seconds = %v, want a small non-negative number", e["name"], e["age_seconds"])
		}
		if e["has_metadata"] != true {
			t.Errorf("%v.has_metadata = %v, want true", e["name"], e["has_metadata"])
		}
	}

	t.Run("unchanged", func(t *testing.T) {
		t.Parallel()
		r := newWorktreeRepo(t)
		r.addManagedWorktreeFixture(t, "unchanged")

		out, err := r.listOp(t)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		entries := listEntries(t, out)
		if len(entries) != 1 {
			t.Fatalf("got %d entries, want 1: %+v", len(entries), entries)
		}
		e := findEntry(t, entries, "unchanged")
		if e["dirty"] != false {
			t.Errorf("unchanged.dirty = %v, want false", e["dirty"])
		}
		if e["ahead_commits"] != 0 {
			t.Errorf("unchanged.ahead_commits = %v, want 0", e["ahead_commits"])
		}
		if e["creator_session"] != r.s.id {
			t.Errorf("unchanged.creator_session = %v, want %s", e["creator_session"], r.s.id)
		}
		if e["locked"] != false {
			t.Errorf("unchanged.locked = %v, want false (exited)", e["locked"])
		}
		assertFreshMetadata(t, e)
	})

	t.Run("dirty ahead", func(t *testing.T) {
		t.Parallel()
		r := newWorktreeRepo(t)
		path := r.addManagedWorktreeFixture(t, "dirty-ahead")
		commitInWorktree(t, path, "a.txt", "a\n", "advance dirty-ahead")
		if err := os.WriteFile(filepath.Join(path, "b.txt"), []byte("uncommitted\n"), 0o644); err != nil {
			t.Fatalf("write b.txt: %v", err)
		}

		out, err := r.listOp(t)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		e := findEntry(t, listEntries(t, out), "dirty-ahead")
		if e["dirty"] != true {
			t.Errorf("dirty-ahead.dirty = %v, want true", e["dirty"])
		}
		if e["ahead_commits"] != 1 {
			t.Errorf("dirty-ahead.ahead_commits = %v, want 1", e["ahead_commits"])
		}
		if e["merged"] != false {
			t.Errorf("dirty-ahead.merged = %v, want false (main never advanced)", e["merged"])
		}
		assertFreshMetadata(t, e)
	})

	t.Run("merged", func(t *testing.T) {
		t.Parallel()
		r := newWorktreeRepo(t)
		path := r.addManagedWorktreeFixture(t, "merged-lane")
		commitInWorktree(t, path, "m.txt", "m\n", "advance merged-lane")
		wtGit(t, r.mainRoot, "merge", "--ff-only", "merged-lane")

		out, err := r.listOp(t)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		e := findEntry(t, listEntries(t, out), "merged-lane")
		if e["dirty"] != false {
			t.Errorf("merged-lane.dirty = %v, want false", e["dirty"])
		}
		if e["ahead_commits"] != 1 {
			t.Errorf("merged-lane.ahead_commits = %v, want 1", e["ahead_commits"])
		}
		if e["merged"] != true {
			t.Errorf("merged-lane.merged = %v, want true", e["merged"])
		}
		if e["merged_arm"] != "ancestry" {
			t.Errorf("merged-lane.merged_arm = %v, want ancestry", e["merged_arm"])
		}
		assertFreshMetadata(t, e)
	})
}

// TestWorktreeList_UnreadableStateReportsUnknownNotClean covers the direction a
// failed git read must fall in. list's dirty/ahead reads are best-effort, and
// their zero values ("clean", "0 ahead") are exactly the answer a model reads
// as "this lane holds nothing; abandoning it is safe". A read that failed must
// therefore be reported as unknown, both in the structured entry and in the
// summary message a model may read on its own.
func TestWorktreeList_UnreadableStateReportsUnknownNotClean(t *testing.T) {
	t.Run("status unreadable", func(t *testing.T) {
		t.Parallel()
		r := newWorktreeRepo(t)
		lane := r.addManagedWorktreeFixture(t, "status-unreadable")
		scriptedGitRunner(r.s, failGitArgsFrom(1, statusArgv(lane)...))

		out, err := r.listOp(t)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		e := findEntry(t, listEntries(t, out), "status-unreadable")
		if e["dirty_unknown"] != true {
			t.Errorf("dirty_unknown = %v, want true when the status read failed", e["dirty_unknown"])
		}
		msg, _ := out["message"].(string)
		if !strings.Contains(msg, "dirty unknown") {
			t.Errorf("summary must not present an unreadable tree as clean; got: %s", msg)
		}
	})

	t.Run("ahead count unreadable", func(t *testing.T) {
		t.Parallel()
		r := newWorktreeRepo(t)
		lane := r.addManagedWorktreeFixture(t, "ahead-unreadable")
		commitInWorktree(t, lane, "a.txt", "a\n", "advance ahead-unreadable")
		scriptedGitRunner(r.s, failGitArgsFrom(1, revListArgv(lane, r.head)...))

		out, err := r.listOp(t)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		e := findEntry(t, listEntries(t, out), "ahead-unreadable")
		if e["ahead_unknown"] != true {
			t.Errorf("ahead_unknown = %v, want true when the rev-list read failed", e["ahead_unknown"])
		}
		msg, _ := out["message"].(string)
		if strings.Contains(msg, "0 ahead") {
			t.Errorf("summary reported an unreadable ahead count as 0 ahead; got: %s", msg)
		}
		if !strings.Contains(msg, "ahead unknown") {
			t.Errorf("summary must say the ahead count is unknown; got: %s", msg)
		}
	})

	// The readable case must stay unflagged, so the unknown flags cannot be
	// satisfied by setting them unconditionally.
	t.Run("readable state is not unknown", func(t *testing.T) {
		t.Parallel()
		r := newWorktreeRepo(t)
		r.addManagedWorktreeFixture(t, "readable")

		out, err := r.listOp(t)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		e := findEntry(t, listEntries(t, out), "readable")
		if e["dirty_unknown"] != false || e["ahead_unknown"] != false {
			t.Errorf("readable lane flagged unknown: dirty_unknown=%v ahead_unknown=%v", e["dirty_unknown"], e["ahead_unknown"])
		}
	})
}

func TestWorktreeList_PrefixCollisionFiltering(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	r.addManagedWorktreeFixture(t, "real-lane")

	canonicalMain := r.canonicalMain(t)
	realProjectDir := filepath.Join(r.stateDir, "worktrees", resolvedProjectID(t, r.s.currentEnv(), canonicalMain))
	// A sibling directory whose name has realProjectDir's basename as a
	// literal STRING PREFIX (spec §5 list step 2: "not bare HasPrefix, which
	// collides when one Project.ID prefixes another").
	collidingProjectDir := realProjectDir + "-COLLIDE"
	collidingPath := filepath.Join(collidingProjectDir, "intruder")
	if err := os.MkdirAll(filepath.Dir(collidingPath), 0o755); err != nil {
		t.Fatalf("mkdir colliding parent: %v", err)
	}
	wtGit(t, r.mainRoot, "worktree", "add", "-b", "intruder-branch", collidingPath, r.head)

	out, err := r.listOp(t)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	entries := listEntries(t, out)
	if len(entries) != 1 {
		t.Fatalf("got %d entries, want 1 (intruder must be filtered out): %+v", len(entries), entries)
	}
	if entries[0]["name"] != "real-lane" {
		t.Errorf("entries[0].name = %v, want real-lane", entries[0]["name"])
	}
}

func TestWorktreeList_SymlinkedWorktreeRootCanonicalization(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	realStateDir := r.stateDir
	linkParent := t.TempDir()
	symlinkedStateDir := filepath.Join(linkParent, "state-link")
	if err := os.Symlink(realStateDir, symlinkedStateDir); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	r.s.stateDir = symlinkedStateDir

	path := r.addManagedWorktreeFixture(t, "lane")

	out, err := r.listOp(t)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	entries := listEntries(t, out)
	if len(entries) != 1 {
		t.Fatalf("got %d entries, want 1: %+v", len(entries), entries)
	}
	e := findEntry(t, entries, "lane")
	canonicalPath, evErr := filepath.EvalSymlinks(path)
	if evErr != nil {
		t.Fatalf("EvalSymlinks result path: %v", evErr)
	}
	gotPath, _ := e["path"].(string)
	gotCanonical, evErr2 := filepath.EvalSymlinks(gotPath)
	if evErr2 != nil {
		t.Fatalf("EvalSymlinks entry path %q: %v", gotPath, evErr2)
	}
	if gotCanonical != canonicalPath {
		t.Errorf("entry path canonicalizes to %q, want %q", gotCanonical, canonicalPath)
	}
}

// ============================================================
// prune — sweep 1 (registered managed worktrees)
// ============================================================

// TestWorktreeSweep_Sweep1_RevParseHeadFails covers sweep 1's own
// `git -C <path> rev-parse HEAD` error branch: the candidate is unlocked,
// has no live work, has a sidecar, and is clean, but the tip lookup itself
// fails — reported as a skip, never as a hard error (spec §5 sweep 1: a
// per-entry git-query failure is a soft skip).
func TestWorktreeSweep_Sweep1_RevParseHeadFails(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	path := r.addManagedWorktreeFixture(t, "lane")

	gitFailOnArgsRepoShim(t, r.mainRoot, "-C", path, "rev-parse", "HEAD")

	out, err := r.sweepOp(t)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	e := findSweepEntry(t, sweepEntries(t, out, "skipped"), "lane")
	if e == nil {
		t.Fatal("lane not reported skipped")
	}
	reason, _ := e["reason"].(string)
	if !strings.Contains(reason, "rev-parse HEAD failed") {
		t.Errorf("reason = %q, want it to explain the rev-parse HEAD failure", reason)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Errorf("worktree removed despite the rev-parse HEAD failure: %v", statErr)
	}
}

// TestWorktreeSweep_Sweep1_MergeCheckFails covers sweep 1's own
// disposableReason error branch: the candidate has commits beyond base (not
// unchanged), so disposableReason must call worktree.Merged, and the
// for-each-ref call that makes fails.
func TestWorktreeSweep_Sweep1_MergeCheckFails(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	path := r.addManagedWorktreeFixture(t, "lane")
	commitInWorktree(t, path, "a.txt", "a\n", "advance lane")

	gitFailOnArgsRepoShim(t, r.mainRoot, "for-each-ref", "--format=%(refname) %(objectname)", "refs/remotes/*/main")

	out, err := r.sweepOp(t)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	e := findSweepEntry(t, sweepEntries(t, out, "skipped"), "lane")
	if e == nil {
		t.Fatal("lane not reported skipped")
	}
	reason, _ := e["reason"].(string)
	if !strings.Contains(reason, "merge check failed") {
		t.Errorf("reason = %q, want it to explain the merge check failure", reason)
	}
}

// TestWorktreeSweep_Sweep1_BranchDeleteFailsDuringCollect covers sweep 1's
// own `git branch -D` failure during collection: the worktree itself
// removes cleanly, but deleting its now-orphaned branch fails. The lane is
// reported and its record stays, so a later prune finishes it.
func TestWorktreeSweep_Sweep1_BranchDeleteFailsDuringCollect(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	r.addManagedWorktreeFixture(t, "lane")

	gitFailOnArgsRepoShim(t, r.mainRoot, "branch", "-D", "lane")

	out, err := r.sweepOp(t)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if findSweepEntry(t, sweepEntries(t, out, "skipped"), "lane") == nil {
		t.Errorf("prune did not report the lane whose branch it could not delete as skipped: %+v", out)
	}
	if _, err := worktree.ReadSidecar(r.metaDir(t, r.canonicalMain(t)), "lane"); err != nil {
		t.Errorf("the record of a branch that is still there: %v", err)
	}
}

// TestWorktreeSweep_Sweep1_GoneBranchLaneCollected: a managed lane whose
// recorded branch was already deleted must still be collected. Deleting an
// already-absent branch is that deletion's success state, not a mutation
// failure.
func TestWorktreeSweep_Sweep1_GoneBranchLaneCollected(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	canonicalMain := r.canonicalMain(t)
	metaDir := r.metaDir(t, canonicalMain)
	path := r.addOrphanedBranchLaneFixture(t, "gone-branch-lane", "already-deleted-branch")

	out, err := r.sweepOp(t)
	if err != nil {
		t.Fatalf("prune with an already-gone branch: %v", err)
	}
	e := findSweepEntry(t, sweepEntries(t, out, "removed"), "gone-branch-lane")
	if e == nil {
		t.Fatalf("gone-branch-lane not collected: %+v", out)
	}
	if e["sidecar_removed"] != true {
		t.Errorf("gone-branch-lane sidecar_removed = %v, want true", e["sidecar_removed"])
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Errorf("gone-branch-lane worktree survived prune: err=%v", statErr)
	}
	if _, scErr := worktree.ReadSidecar(metaDir, "gone-branch-lane"); !os.IsNotExist(scErr) {
		t.Errorf("gone-branch-lane sidecar survived: err=%v", scErr)
	}
}

// TestWorktreeSweep_Sweep1_GoneBranchLaneDoesNotBlockOtherLanes pins the
// regression that bit us: one lane whose branch is already gone must not abort
// the pass and leave every other prunable lane uncollected. The stale lane is
// named to sort first, so an abort would strand the ordinary lane behind it.
func TestWorktreeSweep_Sweep1_GoneBranchLaneDoesNotBlockOtherLanes(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	canonicalMain := r.canonicalMain(t)
	metaDir := r.metaDir(t, canonicalMain)
	stalePath := r.addOrphanedBranchLaneFixture(t, "aaa-gone-branch-lane", "already-deleted-branch")
	ordinaryPath := r.addManagedWorktreeFixture(t, "zzz-ordinary-lane")

	out, err := r.sweepOp(t)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	removed := sweepEntries(t, out, "removed")
	if findSweepEntry(t, removed, "aaa-gone-branch-lane") == nil {
		t.Fatalf("gone-branch lane not collected: %+v", out)
	}
	if findSweepEntry(t, removed, "zzz-ordinary-lane") == nil {
		t.Fatalf("ordinary lane left uncollected; a stale lane blocked the pass: %+v", removed)
	}
	for _, p := range []string{stalePath, ordinaryPath} {
		if _, statErr := os.Stat(p); !os.IsNotExist(statErr) {
			t.Errorf("worktree %s survived prune: err=%v", p, statErr)
		}
	}
	if _, scErr := worktree.ReadSidecar(metaDir, "zzz-ordinary-lane"); !os.IsNotExist(scErr) {
		t.Errorf("ordinary-lane sidecar survived: err=%v", scErr)
	}
}

// TestWorktreeSweep_Sweep1_BranchDeleteRealFailureKeepsTheRecord is the negative
// guard for the gone-branch tolerance: a lane whose branch still exists, and whose
// branch deletion is genuinely refused, is reported skipped and keeps its sidecar.
// The sidecar names "main" (checked out at the main root), so `git branch -D main`
// is really refused while the branch exists.
func TestWorktreeSweep_Sweep1_BranchDeleteRealFailureKeepsTheRecord(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	canonicalMain := r.canonicalMain(t)
	metaDir := r.metaDir(t, canonicalMain)
	r.addOrphanedBranchLaneFixture(t, "blocked-lane", "main")

	out, err := r.sweepOp(t)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if findSweepEntry(t, sweepEntries(t, out, "skipped"), "blocked-lane") == nil {
		t.Errorf("prune did not report the lane whose branch it could not delete as skipped: %+v", out)
	}
	if !branchExistsInRepo(t, r.mainRoot, "main") {
		t.Error("main branch was deleted by the failure path")
	}
	if _, scErr := worktree.ReadSidecar(metaDir, "blocked-lane"); scErr != nil {
		t.Errorf("blocked-lane sidecar removed despite the real branch-delete failure: %v", scErr)
	}
}

// TestWorktreeSweep_Sweep1_GoneBranchPrefixCollisionCollected: git's
// for-each-ref matches a literal pattern as a prefix up to a slash, so
// refs/heads/foo also matches refs/heads/foo/bar. A lane whose branch foo is
// already gone must still be collected when a sibling branch foo/bar exists;
// reading the descendant match as "foo present" would keep the lane's record
// for good.
func TestWorktreeSweep_Sweep1_GoneBranchPrefixCollisionCollected(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	canonicalMain := r.canonicalMain(t)
	metaDir := r.metaDir(t, canonicalMain)
	// git forbids foo and foo/bar from coexisting, so foo is genuinely absent
	// while foo/bar exists — the shape that makes for-each-ref over-match.
	wtGit(t, r.mainRoot, "branch", "gone-prefix-lane/child", r.head)
	path := r.addOrphanedBranchLaneFixture(t, "gone-prefix-lane", "gone-prefix-lane")

	out, err := r.sweepOp(t)
	if err != nil {
		t.Fatalf("prune with a gone branch that prefixes an existing branch: %v", err)
	}
	e := findSweepEntry(t, sweepEntries(t, out, "removed"), "gone-prefix-lane")
	if e == nil {
		t.Fatalf("gone-prefix-lane not collected: %+v", out)
	}
	if e["sidecar_removed"] != true {
		t.Errorf("gone-prefix-lane sidecar_removed = %v, want true", e["sidecar_removed"])
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Errorf("gone-prefix-lane worktree survived prune: err=%v", statErr)
	}
	if _, scErr := worktree.ReadSidecar(metaDir, "gone-prefix-lane"); !os.IsNotExist(scErr) {
		t.Errorf("gone-prefix-lane sidecar survived: err=%v", scErr)
	}
	if !branchExistsInRepo(t, r.mainRoot, "gone-prefix-lane/child") {
		t.Error("the sibling branch gone-prefix-lane/child was deleted; it must be kept")
	}
}

// TestP3CollectLane_GoneBranchStillDeletesSidecar: under the P3
// skip-and-continue policy a lane whose branch is already gone must still have
// its sidecar deleted. Before the fix collectLane returned a deleting-branch
// error that the policy turned into a "collect race" skip *before* the sidecar
// delete, leaking the sidecar — the accumulation the stale
// sdk-migration-successor sidecar shows.
func TestP3CollectLane_GoneBranchStillDeletesSidecar(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t)
	id, path := r.seedForeignUnlockedLane(t)
	metaDir := laneMetaDir(t, r.s, id, path)
	delete(r.git.branches, id) // the lane's branch is already gone

	run, control, done, err := r.s.worktreeControlRun(context.Background(), r.mainRoot)
	if err != nil {
		t.Fatalf("worktreeControlRun: %v", err)
	}
	defer done()
	if _, err := r.s.collectLane(run, control, metaDir, id, id, path, true, r.s.residueSweepPolicy()); err != nil {
		t.Fatalf("collectLane on an already-gone branch: %v", err)
	}
	if r.lanePresent(path) {
		t.Error("lane survived collection")
	}
	if _, scErr := worktree.ReadSidecar(metaDir, id); !os.IsNotExist(scErr) {
		t.Errorf("sidecar leaked for an already-gone branch: err=%v", scErr)
	}
}

// TestP3CollectLane_BranchProbeFailureIsNotAbsence: when the branch-existence
// probe itself fails, the collector must treat it as doubt, not as "the branch
// is gone" — deleting the sidecar off a failed probe orphans a branch that may
// still exist, with no metadata for a later sweep to reconcile. Both the branch
// delete and the existence probe are forced to fail, so collectLane must return
// the deleting-branch error and leave the sidecar in place. The probe failure
// is injected for both probe shapes (show-ref and for-each-ref) so the case is
// red whichever command the collector probes with.
func TestP3CollectLane_BranchProbeFailureIsNotAbsence(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t)
	id, path := r.seedForeignUnlockedLane(t)
	metaDir := laneMetaDir(t, r.s, id, path)
	r.wrapRunner(func(next worktree.GitRunner, args []string) (string, error) {
		fail := (len(args) == 3 && args[0] == "branch" && args[1] == "-D" && args[2] == id) ||
			(len(args) == 4 && args[0] == "show-ref" && args[3] == "refs/heads/"+id) ||
			(len(args) == 3 && args[0] == "for-each-ref" && args[2] == "refs/heads/"+id)
		if fail {
			return "", fmt.Errorf("injected probe failure for %s", id)
		}
		return next(args...)
	})

	run, control, done, err := r.s.worktreeControlRun(context.Background(), r.mainRoot)
	if err != nil {
		t.Fatalf("worktreeControlRun: %v", err)
	}
	defer done()
	if _, err := r.s.collectLane(run, control, metaDir, id, id, path, true, r.s.residueSweepPolicy()); err == nil {
		t.Fatal("collectLane returned nil after a failed branch probe; want the deleting-branch error")
	}
	if _, scErr := worktree.ReadSidecar(metaDir, id); scErr != nil {
		t.Errorf("sidecar deleted off a failed branch probe: %v", scErr)
	}
}

// TestWorktreeSweep_Sweep2_NoMetaDirReturnsCleanly covers reconcileOrphanSidecars's
// own os.IsNotExist tolerance for ListSidecars: a repo with no managed
// worktree EVER created has no .meta directory at all, and prune must not
// treat that as an error.
func TestWorktreeSweep_Sweep2_NoMetaDirReturnsCleanly(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	out, err := r.sweepOp(t)
	if err != nil {
		t.Fatalf("prune with no .meta dir ever created: %v", err)
	}
	if len(sweepEntries(t, out, "removed")) != 0 || len(sweepEntries(t, out, "skipped")) != 0 {
		t.Errorf("prune with nothing managed = %+v, want empty removed/skipped", out)
	}
}

// TestWorktreeSweep_Sweep2_RevParseVerifyFails covers sweep 2's own
// `git rev-parse --verify refs/heads/<name>` error branch: the sidecar's
// branch genuinely exists (branchExists passed) per the fixture, but the
// verify call itself fails.
func TestWorktreeSweep_Sweep2_RevParseVerifyFails(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	path := r.addManagedWorktreeFixture(t, "lane")
	// Remove the worktree WITHOUT going through manage_worktree, leaving a
	// sidecar with no matching registered worktree (sweep 2's own target
	// shape) while the branch itself still exists.
	wtGit(t, r.mainRoot, "worktree", "remove", "--", path)
	ageSidecar(t, r.metaDir(t, r.canonicalMain(t)), "lane", worktree.ReconcileGrace+time.Minute)

	gitFailOnArgsRepoShim(t, r.mainRoot, "rev-parse", "--verify", "refs/heads/lane")

	out, err := r.sweepOp(t)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	e := findSweepEntry(t, sweepEntries(t, out, "skipped"), "lane")
	if e == nil {
		t.Fatal("lane not reported skipped")
	}
	reason, _ := e["reason"].(string)
	if !strings.Contains(reason, "rev-parse failed") {
		t.Errorf("reason = %q, want it to explain the rev-parse failure", reason)
	}
}

// TestWorktreeSweep_Sweep2_DeleteStaleSidecarFailsOnPermissionDenied covers
// sweep 2's own DeleteSidecar failure branch for the "stale sidecar, no
// worktree, no branch" arm: the metadata directory is read-only, so
// removing the sidecar file fails with a genuine permission error.
func TestWorktreeSweep_Sweep2_DeleteStaleSidecarFailsOnPermissionDenied(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	path := r.addManagedWorktreeFixture(t, "lane")
	wtGit(t, r.mainRoot, "worktree", "remove", "--", path)
	wtGit(t, r.mainRoot, "branch", "-D", "lane")
	metaDir := r.metaDir(t, r.canonicalMain(t))
	ageSidecar(t, metaDir, "lane", worktree.ReconcileGrace+time.Minute)
	chmodReadOnly(t, metaDir)

	_, err := r.sweepOp(t)
	if err == nil || !strings.Contains(err.Error(), "deleting stale sidecar") {
		t.Fatalf("prune with a read-only metaDir: err = %v, want the deleting-stale-sidecar error", err)
	}
}

func TestWorktreeSweep_Sweep1_RemovesDisposableMatrix(t *testing.T) {
	cases := []struct {
		name      string
		lane      string
		reason    string
		configure func(t *testing.T, r *wtRepo, path string)
	}{
		{
			name:   "unchanged",
			lane:   "unchanged",
			reason: "unchanged",
		},
		{
			name:   "merged ancestry",
			lane:   "anc-lane",
			reason: "merged (ancestry)",
			configure: func(t *testing.T, r *wtRepo, path string) {
				commitInWorktree(t, path, "a.txt", "a\n", "advance anc-lane")
				wtGit(t, r.mainRoot, "merge", "--ff-only", "anc-lane")
			},
		},
		{
			name:   "merged cherry",
			lane:   "squash-lane",
			reason: "merged (cherry)",
			configure: func(t *testing.T, r *wtRepo, path string) {
				commitInWorktree(t, path, "s.txt", "s\n", "advance squash-lane")
				// Squash-merge: content lands on main as a NEW commit, so ancestry
				// cannot recognize it; only patch-equivalence (`git cherry`) can.
				wtGit(t, r.mainRoot, "merge", "--squash", "squash-lane")
				wtGit(t, r.mainRoot, "commit", "-m", "squash squash-lane")
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			canonicalMain := r.canonicalMain(t)
			metaDir := r.metaDir(t, canonicalMain)

			path := r.addManagedWorktreeFixture(t, tc.lane)
			if tc.configure != nil {
				tc.configure(t, r, path)
			}

			out, err := r.sweepOp(t)
			if err != nil {
				t.Fatalf("prune: %v", err)
			}
			removed := sweepEntries(t, out, "removed")
			e := findSweepEntry(t, removed, tc.lane)
			if e == nil {
				t.Fatalf("%s not in removed: %+v", tc.lane, removed)
			}
			if e["reason"] != tc.reason {
				t.Errorf("%s reason = %v, want %s", tc.lane, e["reason"], tc.reason)
			}
			if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
				t.Errorf("%s worktree dir survived prune: err=%v", tc.lane, statErr)
			}
			if branchExistsInRepo(t, r.mainRoot, tc.lane) {
				t.Errorf("%s branch survived prune", tc.lane)
			}
			if _, scErr := worktree.ReadSidecar(metaDir, tc.lane); !os.IsNotExist(scErr) {
				t.Errorf("%s sidecar survived: err=%v", tc.lane, scErr)
			}
		})
	}
}

func TestWorktreeSweep_Sweep1_SkipsProtectedMatrix(t *testing.T) {
	cases := []struct {
		name         string
		lane         string
		reason       string
		contains     bool
		configure    func(t *testing.T, r *wtRepo, path string)
		clearLive    bool
		manualCreate func(t *testing.T, r *wtRepo) string
		branchKept   bool
		leaveLocked  bool
	}{
		{
			name:     "dirty",
			lane:     "dirty-lane",
			reason:   "dirty",
			contains: true,
			configure: func(t *testing.T, r *wtRepo, path string) {
				if err := os.WriteFile(filepath.Join(path, "d.txt"), []byte("uncommitted\n"), 0o644); err != nil {
					t.Fatalf("write dirty-lane d.txt: %v", err)
				}
			},
		},
		{
			name:      "live work",
			lane:      "live-lane",
			reason:    "job_live999",
			contains:  true,
			clearLive: true,
			configure: func(t *testing.T, r *wtRepo, path string) {
				r.s.worktreeLiveWorkStub = func(p string) []string {
					if p == filepath.Clean(path) {
						return []string{"job_live999 (shell, running)"}
					}
					return nil
				}
			},
		},
		{
			name:   "sidecar-less",
			lane:   "unmanaged-lane",
			reason: "sidecar-less",
			manualCreate: func(t *testing.T, r *wtRepo) string {
				canonicalMain := r.canonicalMain(t)
				path := r.managedPath(t, canonicalMain, "unmanaged-lane")
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatalf("mkdir unmanaged parent: %v", err)
				}
				// A worktree placed directly under the managed dir by hand (no sidecar) —
				// provenance unknown, not evener's to judge.
				wtGit(t, r.mainRoot, "worktree", "add", "-b", "unmanaged-lane", path, r.head)
				return path
			},
		},
		{
			name:       "unmerged",
			lane:       "unmerged-lane",
			reason:     "unmerged",
			branchKept: true,
			configure: func(t *testing.T, r *wtRepo, path string) {
				commitInWorktree(t, path, "u.txt", "u\n", "advance unmerged-lane")
			},
		},
		{
			name:        "locked",
			lane:        "locked-lane",
			reason:      "locked",
			contains:    true,
			leaveLocked: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			var path string
			if tc.manualCreate != nil {
				path = tc.manualCreate(t, r)
			} else if tc.leaveLocked {
				res, err := r.create(t, map[string]any{"name": tc.lane})
				if err != nil {
					t.Fatalf("create %s: %v", tc.lane, err)
				}
				path = res["path"].(string)
			} else {
				path = r.addManagedWorktreeFixture(t, tc.lane)
			}
			if tc.configure != nil {
				tc.configure(t, r, path)
			}

			out, err := r.sweepOp(t)
			if err != nil {
				t.Fatalf("prune: %v", err)
			}
			skipped := sweepEntries(t, out, "skipped")
			e := findSweepEntry(t, skipped, tc.lane)
			if e == nil {
				t.Fatalf("%s not in skipped: %+v", tc.lane, skipped)
			}
			reason, _ := e["reason"].(string)
			if tc.contains {
				if !strings.Contains(reason, tc.reason) {
					t.Errorf("%s reason = %q, want it to contain %q", tc.lane, reason, tc.reason)
				}
			} else if e["reason"] != tc.reason {
				t.Errorf("%s reason = %v, want %s", tc.lane, e["reason"], tc.reason)
			}
			if _, statErr := os.Stat(path); statErr != nil {
				t.Errorf("%s worktree removed by prune: %v", tc.lane, statErr)
			}
			if tc.branchKept && !branchExistsInRepo(t, r.mainRoot, tc.lane) {
				t.Error("unmerged-lane branch removed despite being unmerged")
			}

			if tc.clearLive {
				r.s.worktreeLiveWorkStub = nil
				out2, err := r.sweepOp(t)
				if err != nil {
					t.Fatalf("prune after clearing live stub: %v", err)
				}
				if findSweepEntry(t, sweepEntries(t, out2, "removed"), tc.lane) == nil {
					t.Fatal("live-lane not collected once live-work stub cleared")
				}
				if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
					t.Errorf("live-lane worktree survived second prune: err=%v", statErr)
				}
			}
		})
	}
}

func TestWorktreeSweep_Sweep1_SkipsMergeTargetUnknown(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	path := r.addManagedWorktreeFixture(t, "orphan-target-lane")
	// Advance the tip so it differs from base_sha: disposableReason must reach
	// the merge check rather than short-circuiting on the unchanged arm.
	commitInWorktree(t, path, "o.txt", "o\n", "advance orphan-target-lane")

	// The sidecar recorded merge_target="main" (the branch checked out at the
	// active root when the lane was created). Rename it away so that, at
	// prune time, neither refs/heads/main nor any refs/remotes/*/main
	// resolves — worktree.Merged's TargetUnknown path (spec §5).
	wtGit(t, r.mainRoot, "branch", "-m", "main", "main-renamed")

	out, err := r.sweepOp(t)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	e := findSweepEntry(t, sweepEntries(t, out, "skipped"), "orphan-target-lane")
	if e == nil {
		t.Fatal("orphan-target-lane not reported skipped")
	}
	if e["reason"] != "merge target unknown" {
		t.Errorf("reason = %v, want merge target unknown", e["reason"])
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Errorf("worktree removed despite an unresolvable merge target: %v", statErr)
	}
	if !branchExistsInRepo(t, r.mainRoot, "orphan-target-lane") {
		t.Error("branch removed despite an unresolvable merge target")
	}
}

// ============================================================
// prune — sweep 2 (sidecar reconciliation)
// ============================================================

func TestWorktreeSweep_Sweep2_StaleSidecarDeletedPostGrace(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	canonicalMain := r.canonicalMain(t)
	metaDir := r.metaDir(t, canonicalMain)
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatalf("mkdir metaDir: %v", err)
	}
	sc := worktree.Sidecar{
		Name: "ghost", Branch: "ghost", BaseSHA: r.head,
		OriginalRoot: canonicalMain, CreatorSession: r.s.id,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}
	if err := worktree.WriteSidecarExcl(metaDir, "ghost", sc); err != nil {
		t.Fatalf("write sidecar: %v", err)
	}
	ageSidecar(t, metaDir, "ghost", worktree.ReconcileGrace+time.Minute)

	out, err := r.sweepOp(t)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	e := findSweepEntry(t, sweepEntries(t, out, "removed"), "ghost")
	if e == nil {
		t.Fatal("ghost not reported removed")
	}
	reason, _ := e["reason"].(string)
	if !strings.Contains(reason, "stale sidecar") {
		t.Errorf("reason = %q, want it to mention stale sidecar", reason)
	}
	if _, scErr := worktree.ReadSidecar(metaDir, "ghost"); !os.IsNotExist(scErr) {
		t.Errorf("stale sidecar survived: err=%v", scErr)
	}
}

// TestWorktreeSweep_Sweep2_CorruptReservationSurfaced: a reserved name whose
// bytes do not decode (a crash-torn create no error path could clean up) is
// invisible to ListSidecars, so reconciliation must name it — the name stays
// uncreatable until a human removes the file, and the prune report is how that
// repair is discoverable. Prune reports it and leaves it alone: malformed
// metadata never authorizes a destructive cleanup.
func TestWorktreeSweep_Sweep2_CorruptReservationSurfaced(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	canonicalMain := r.canonicalMain(t)
	metaDir := r.metaDir(t, canonicalMain)
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatalf("mkdir metaDir: %v", err)
	}
	corruptPath := filepath.Join(metaDir, worktree.EncodeSidecarName("torn-lane")+".json")
	if err := os.WriteFile(corruptPath, []byte("{torn"), 0o644); err != nil {
		t.Fatalf("write corrupt sidecar: %v", err)
	}
	ageSidecar(t, metaDir, "torn-lane", worktree.ReconcileGrace+time.Minute)

	out, err := r.sweepOp(t)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	e := findSweepEntry(t, sweepEntries(t, out, "skipped"), "torn-lane")
	if e == nil {
		t.Fatal("corrupt reservation not reported skipped")
	}
	reason, _ := e["reason"].(string)
	if !strings.Contains(reason, "corrupt sidecar") {
		t.Errorf("reason = %q, want it to mention corrupt sidecar", reason)
	}
	if _, statErr := os.Stat(corruptPath); statErr != nil {
		t.Errorf("corrupt sidecar was removed: %v", statErr)
	}
}

func TestWorktreeSweep_Sweep2_FreshSidecarSurvivesGrace(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	canonicalMain := r.canonicalMain(t)
	metaDir := r.metaDir(t, canonicalMain)
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatalf("mkdir metaDir: %v", err)
	}
	sc := worktree.Sidecar{
		Name: "racing", Branch: "racing", BaseSHA: r.head,
		OriginalRoot: canonicalMain, CreatorSession: r.s.id,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}
	if err := worktree.WriteSidecarExcl(metaDir, "racing", sc); err != nil {
		t.Fatalf("write sidecar: %v", err)
	}
	// No aging: mtime is fresh (a concurrent create's sidecar, still in
	// grace — spec §5 sweep 2).

	out, err := r.sweepOp(t)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	e := findSweepEntry(t, sweepEntries(t, out, "skipped"), "racing")
	if e == nil {
		t.Fatal("racing not reported skipped")
	}
	if e["reason"] != "in-grace" {
		t.Errorf("reason = %v, want in-grace", e["reason"])
	}
	if _, scErr := worktree.ReadSidecar(metaDir, "racing"); scErr != nil {
		t.Errorf("fresh sidecar deleted despite grace: %v", scErr)
	}
}

func TestWorktreeSweep_Sweep2_AdoptedBranchSidecarDroppedBranchKept(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	laneTip := r.commitInMainCheckout(t, "adopt-lane", "a.txt", "a\n", "advance adopt-lane")
	metaDir := r.seedRemovedSidecar(t, "adopt-lane", laneTip)

	// The user builds on the kept branch after removal: a new commit whose
	// tip is neither base_sha nor the recorded tip_sha_at_removal.
	adoptedTip := r.commitInMainCheckout(t, "adopt-lane", "b.txt", "b\n", "user adopted this branch")
	if adoptedTip == laneTip {
		t.Fatal("adoptedTip did not advance")
	}

	ageSidecar(t, metaDir, "adopt-lane", worktree.ReconcileGrace+time.Minute)

	out, err := r.sweepOp(t)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	e := findSweepEntry(t, sweepEntries(t, out, "removed"), "adopt-lane")
	if e == nil {
		t.Fatal("adopt-lane not reported removed (sidecar drop)")
	}
	if e["reason"] != "adopted" {
		t.Errorf("reason = %v, want adopted", e["reason"])
	}
	if e["branch_removed"] != false {
		t.Errorf("branch_removed = %v, want false (adopted branch is kept)", e["branch_removed"])
	}
	if e["sidecar_removed"] != true {
		t.Errorf("sidecar_removed = %v, want true", e["sidecar_removed"])
	}
	if !branchExistsInRepo(t, r.mainRoot, "adopt-lane") {
		t.Error("adopted branch was deleted; it must be kept")
	}
	if _, scErr := worktree.ReadSidecar(metaDir, "adopt-lane"); !os.IsNotExist(scErr) {
		t.Errorf("sidecar survived an adopted branch: err=%v", scErr)
	}
	gotTip := strings.TrimSpace(wtGit(t, r.mainRoot, "rev-parse", "refs/heads/adopt-lane"))
	if gotTip != adoptedTip {
		t.Errorf("branch tip = %s, want unchanged %s (adopted branch must not move)", gotTip, adoptedTip)
	}
}

func TestWorktreeSweep_Sweep2_ResetToBaseCollected(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	laneTip := r.commitInMainCheckout(t, "reset-lane", "a.txt", "a\n", "advance reset-lane")
	metaDir := r.seedRemovedSidecar(t, "reset-lane", laneTip)

	// Branch reset back to base_sha: NOT adopted (spec §5's two-SHA rule) —
	// collectible via the unchanged arm exactly as if nothing was committed.
	wtGit(t, r.mainRoot, "update-ref", "refs/heads/reset-lane", r.head)

	ageSidecar(t, metaDir, "reset-lane", worktree.ReconcileGrace+time.Minute)

	out, err := r.sweepOp(t)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	e := findSweepEntry(t, sweepEntries(t, out, "removed"), "reset-lane")
	if e == nil {
		t.Fatal("reset-lane not reported removed")
	}
	if e["reason"] != "unchanged" {
		t.Errorf("reason = %v, want unchanged (not adopted)", e["reason"])
	}
	if branchExistsInRepo(t, r.mainRoot, "reset-lane") {
		t.Error("branch survived; a reset-to-base branch must be collected")
	}
	if _, scErr := worktree.ReadSidecar(metaDir, "reset-lane"); !os.IsNotExist(scErr) {
		t.Errorf("sidecar survived: err=%v", scErr)
	}
}

func TestWorktreeSweep_Sweep2_CheckedOutBranchSkipped(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	laneTip := r.commitInMainCheckout(t, "checkedout-lane", "a.txt", "a\n", "advance checkedout-lane")
	metaDir := r.seedRemovedSidecar(t, "checkedout-lane", laneTip)
	wtGit(t, r.mainRoot, "merge", "--ff-only", "checkedout-lane")

	otherPath := filepath.Join(realTempDirForTest(t), "other-checkout")
	wtGit(t, r.mainRoot, "worktree", "add", "--force", otherPath, "checkedout-lane")

	ageSidecar(t, metaDir, "checkedout-lane", worktree.ReconcileGrace+time.Minute)

	out, err := r.sweepOp(t)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	e := findSweepEntry(t, sweepEntries(t, out, "skipped"), "checkedout-lane")
	if e == nil {
		t.Fatal("checkedout-lane not reported skipped")
	}
	reason, _ := e["reason"].(string)
	if !strings.Contains(reason, "checked out at") || !strings.Contains(reason, otherPath) {
		t.Errorf("reason = %q, want it to say checked out at %s", reason, otherPath)
	}
	if !branchExistsInRepo(t, r.mainRoot, "checkedout-lane") {
		t.Error("branch was deleted despite being checked out elsewhere")
	}
	if _, scErr := worktree.ReadSidecar(metaDir, "checkedout-lane"); scErr != nil {
		t.Errorf("sidecar deleted despite the checked-out skip: %v", scErr)
	}
}

func TestWorktreeSweep_Sweep2_UnmergedResidueKept(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	laneTip := r.commitInMainCheckout(t, "residue-lane", "a.txt", "a\n", "advance residue-lane")
	metaDir := r.seedRemovedSidecar(t, "residue-lane", laneTip)
	// main is NOT advanced/merged.
	ageSidecar(t, metaDir, "residue-lane", worktree.ReconcileGrace+time.Minute)

	out, err := r.sweepOp(t)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	e := findSweepEntry(t, sweepEntries(t, out, "skipped"), "residue-lane")
	if e == nil {
		t.Fatal("residue-lane not reported skipped")
	}
	if e["reason"] != "unmerged" {
		t.Errorf("reason = %v, want unmerged", e["reason"])
	}
	if !branchExistsInRepo(t, r.mainRoot, "residue-lane") {
		t.Error("unmerged branch residue was deleted")
	}
	if _, scErr := worktree.ReadSidecar(metaDir, "residue-lane"); scErr != nil {
		t.Errorf("sidecar deleted despite unmerged residue: %v", scErr)
	}
}

// ============================================================
// prune — sweep 3 (git registry hygiene)
// ============================================================

func TestWorktreeSweep_Sweep3_GitWorktreeSweepCommandFails(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	path := r.addManagedWorktreeFixture(t, "vanished-lane")
	if err := os.RemoveAll(path); err != nil {
		t.Fatalf("remove dir out of band: %v", err)
	}

	gitFailOnArgsRepoShim(t, r.mainRoot, "worktree", "prune")

	_, err := r.sweepOp(t)
	if err == nil || !strings.Contains(err.Error(), "git worktree prune") {
		t.Fatalf("prune with the git worktree prune command failing: err = %v, want the git-worktree-prune error", err)
	}
}

func TestWorktreeSweep_Sweep3_RunsWhenAllPrunableManaged(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	path := r.addManagedWorktreeFixture(t, "vanished-lane")
	// Out-of-band directory deletion (never went through `remove`): git still
	// has the worktree registered and flags it prunable.
	if err := os.RemoveAll(path); err != nil {
		t.Fatalf("remove dir out of band: %v", err)
	}

	out, err := r.sweepOp(t)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if out["registry_pruned"] != true {
		t.Errorf("registry_pruned = %v, want true (only a managed entry is prunable)", out["registry_pruned"])
	}

	after := wtGit(t, r.mainRoot, "worktree", "list", "--porcelain")
	for _, e := range worktree.ParsePorcelain(after) {
		if filepath.Clean(e.Path) == filepath.Clean(path) {
			t.Errorf("vanished-lane still registered after sweep 3 ran: %+v", e)
		}
	}
}

func TestWorktreeSweep_Sweep3_SkippedWhenNonManagedPrunable(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	siblingPath := r.addSiblingWorktree(t, "sibling", "sibling-branch")
	if err := os.RemoveAll(siblingPath); err != nil {
		t.Fatalf("remove sibling dir: %v", err)
	}

	out, err := r.sweepOp(t)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if out["registry_pruned"] != false {
		t.Errorf("registry_pruned = %v, want false (a non-managed entry is prunable)", out["registry_pruned"])
	}
	skipReason, _ := out["registry_skip_reason"].(string)
	if !strings.Contains(skipReason, siblingPath) {
		t.Errorf("registry_skip_reason = %q, want it to name %s", skipReason, siblingPath)
	}

	after := wtGit(t, r.mainRoot, "worktree", "list", "--porcelain")
	found := false
	for _, e := range worktree.ParsePorcelain(after) {
		if filepath.Clean(e.Path) == filepath.Clean(siblingPath) {
			found = true
		}
	}
	if !found {
		t.Error("non-managed prunable sibling was deregistered; sweep 3 must have skipped")
	}
}

// A prune whose request is cancelled after the worktree listing stops before
// it collects any lane: the sweeps inherit the request context.
func TestWorktreeSweep_CancelReachesSweeps(t *testing.T) {
	r := newWorktreeRepo(t)
	path := r.addManagedWorktreeFixture(t, "unchanged")

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	// The runner itself ignores cancellation, so only the sweeps' own check of
	// the context can stop the collection.
	r.s.cfg.testOnly.worktreeGitRunner = func(_ context.Context, env execenv.ExecutionEnvironment) worktree.GitRunner {
		inner := gitRunner(context.WithoutCancel(ctx), env)
		return func(args ...string) (string, error) {
			out, err := inner(args...)
			if len(args) > 1 && args[0] == "worktree" && args[1] == "list" {
				cancel()
			}
			return out, err
		}
	}

	if _, err := r.s.worktreeSweep(ctx, 0); err != nil {
		t.Fatalf("prune: %v", err)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Fatalf("lane collected after the request was cancelled: %v", statErr)
	}
}

// requireLaneIntact fails unless the scripted lane is still registered, its
// branch still exists, and its sidecar still reads back.
func (h *scriptedWorktreeSession) requireLaneIntact(t *testing.T, path, name string) {
	t.Helper()
	if h.git.entry(path) == nil {
		t.Fatalf("lane %q is no longer registered at %q", name, path)
	}
	if _, ok := h.git.branches[name]; !ok {
		t.Fatalf("branch %q no longer exists", name)
	}
	if _, err := worktree.ReadSidecar(h.metaDir(), name); err != nil {
		t.Fatalf("sidecar for %q no longer reads back: %v", name, err)
	}
}

// scriptedLanesAtRoot creates each lane in turn, returning to the root checkout
// after each create, and maps each lane name to its path.
func scriptedLanesAtRoot(t *testing.T, h *scriptedWorktreeSession, names ...string) map[string]string {
	t.Helper()
	paths := make(map[string]string, len(names))
	for _, name := range names {
		paths[name] = scriptedCreate(t, h, name)
		h.exitToRoot(t)
	}
	return paths
}

// requireLanesSwept fails unless each named lane is in the sweep's removed list
// and is no longer registered.
func (h *scriptedWorktreeSession) requireLanesSwept(t *testing.T, out map[string]any, lanes map[string]string) {
	t.Helper()
	removed := worktreeFaultEntries(t, out, "removed")
	for name, path := range lanes {
		if !worktreeFaultEntryHas(removed, name, "") {
			t.Fatalf("sweep did not remove %q: %#v", name, out["removed"])
		}
		if h.git.entry(path) != nil {
			t.Fatalf("lane %q is still registered at %q", name, path)
		}
	}
}

// A sweep that carries a lane name is refused before any lane is touched:
// the operation covers every managed worktree in the project, so passing
// `name` means the caller wanted one lane and must be sent to `remove`.
func TestWorktreeSweep_NamedLaneIsRefusedBeforeAnySweep(t *testing.T) {
	t.Parallel()
	h, _ := newWorktreeFaultSession(t)
	lanes := scriptedLanesAtRoot(t, h, "merged-lane", "neighbor-lane")
	for name, path := range lanes {
		h.requireLaneIntact(t, path, name)
	}

	if _, err := h.exec(map[string]any{"operation": "sweep", "name": "merged-lane"}); err == nil {
		t.Fatal("sweep with a name was accepted")
	}
	for name, path := range lanes {
		h.requireLaneIntact(t, path, name)
	}

	// Control: both lanes are disposable, so an unnamed sweep removes them.
	out, err := h.exec(map[string]any{"operation": "sweep"})
	if err != nil {
		t.Fatalf("bare sweep: %v", err)
	}
	h.requireLanesSwept(t, out, lanes)
}

// A blank name names no lane, so a sweep that carries one still sweeps.
func TestWorktreeSweep_LaneSelectorIsRefusedBeforeAnySweep(t *testing.T) {
	t.Parallel()
	h, _ := newWorktreeFaultSession(t)
	lanes := scriptedLanesAtRoot(t, h, "merged-lane", "neighbor-lane")

	// A delegate id or a path names one lane just as a name does.
	for _, selector := range []struct{ field, value string }{
		{"id", "dlg_0123456789abcdef0123"},
		{"path", lanes["merged-lane"]},
	} {
		if _, err := h.exec(map[string]any{"operation": "sweep", selector.field: selector.value}); err == nil {
			t.Errorf("sweep with %s was accepted", selector.field)
			continue
		}
		for name, path := range lanes {
			h.requireLaneIntact(t, path, name)
		}
	}
}

func TestWorktreeSweep_BlankNameSweepsEveryLane(t *testing.T) {
	t.Parallel()
	h, _ := newWorktreeFaultSession(t)
	lanes := scriptedLanesAtRoot(t, h, "merged-lane", "neighbor-lane")

	out, err := h.exec(map[string]any{"operation": "sweep", "name": "  "})
	if err != nil {
		t.Fatalf("sweep with a blank name: %v", err)
	}
	h.requireLanesSwept(t, out, lanes)
}

// `prune` is retired: git's prune reads as lane-scoped, and a call that uses
// the old name is refused without touching any lane.
func TestWorktreeSweep_RetiredPruneNameIsRefused(t *testing.T) {
	t.Parallel()
	h, _ := newWorktreeFaultSession(t)
	lanes := scriptedLanesAtRoot(t, h, "merged-lane", "neighbor-lane")

	if _, err := h.exec(map[string]any{"operation": "prune"}); err == nil {
		t.Fatal("retired prune operation was accepted")
	}
	for name, path := range lanes {
		h.requireLaneIntact(t, path, name)
	}
}
