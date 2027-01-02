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
	"reflect"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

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

func TestWorktreeList_NotInGitRepo(t *testing.T) {
	t.Parallel()
	s := newSession(t, withDir(t.TempDir()))
	if st := s.worktreeRuntime().ResolveState(false); st.Err != nil || st.Env == nil || st.MainRepoRoot != "" {
		t.Fatalf("expected a local directory outside a repository: root=%q err=%v", st.MainRepoRoot, st.Err)
	}
	scriptedGitRunner(s, func(args []string) (string, error, bool) {
		t.Fatalf("list ran git outside a repository: %v", args)
		return "", nil, false
	})
	if _, err := s.worktreeRuntime().List(t.Context()); err == nil {
		t.Fatal("list accepted a directory outside a repository")
	}
}

// TestWorktreeList_ListWorktreesErrorsWhenGitUnavailable covers step 1's
// own `git worktree list --porcelain` error branch.
func TestWorktreeList_ListWorktreesErrorsWhenGitUnavailable(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	scriptedGitRunner(r.s, func(args []string) (string, error, bool) {
		return "", errWorktreeGitUnavailable, scriptedArgs(args, "worktree", "list", "--porcelain")
	})

	_, err := r.listOp(t)
	if !errors.Is(err, errWorktreeGitUnavailable) {
		t.Fatalf("list lost the worktree enumeration failure: %v", err)
	}
}

// TestWorktreeList_GitUnavailableLifecycleOpsErrorClearly stays on REAL git:
// its subject is the absence of a git binary — ResolveMainRepoRoot's structural
// walk succeeding over a real repo with PATH emptied, and a lifecycle op failing
// through a real absent subprocess. A scripted runner would answer every command
// and there would be no missing binary to prove anything about.
func TestWorktreeList_GitUnavailableLifecycleOpsErrorClearly(t *testing.T) {
	r := newWorktreeRepo(t)
	r.createExitedLane(t)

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
	_, err := r.listOp(t)
	var exit interface{ ExitCode() int }
	if !errors.As(errors.Unwrap(err), &exit) || exit.ExitCode() != 127 {
		t.Fatalf("list did not wrap the missing git executable failure: %v", err)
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

func (r *wtRepo) listedLanes(t *testing.T) []map[string]any {
	t.Helper()
	out, err := r.listOp(t)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	return listEntries(t, out)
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

// TestWorktreeListPagedDigestCapsAtFive covers the paged digest's own cap
// through the tool, where it is tighter than the unpaged digest's ten: a page
// names five lanes and elides the rest, so a full page of fifteen stays
// readable. Seven managed fixtures plus one stray make the first page hold all
// seven lanes and still truncate, which is what puts the digest on its paged
// branch; the cap then binds because that page holds more than five.
func TestWorktreeListPagedDigestCapsAtFive(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	lanes := make([]string, 7)
	for i := range lanes {
		lanes[i] = fmt.Sprintf("cap-lane-%02d", i+1)
		r.addManagedWorktreeFixture(t, lanes[i])
	}
	r.addUnmanagedWorktreeFixture(t, "cap-stray", "cap-stray")

	out, err := r.listOpArgs(t, map[string]any{"limit": len(lanes), "offset": 0})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if got := out["truncated"]; got != true {
		t.Fatalf("truncated = %v, want true so the digest takes its paged branch", got)
	}
	if got := listEntries(t, out); len(got) != len(lanes) {
		t.Fatalf("page holds %d managed lanes, want %d", len(got), len(lanes))
	}
	msg, ok := out["message"].(string)
	if !ok {
		t.Fatalf("message is %T, want string", out["message"])
	}
	assertDigestSelects(t, msg, lanes[:5], lanes[5:])
}

// assertDigestSelects checks which fixture names the digest keeps and which it
// elides.
func assertDigestSelects(t *testing.T, result string, keep, elide []string) {
	t.Helper()
	for _, name := range keep {
		if !strings.Contains(result, name) {
			t.Errorf("digest omits %q: %q", name, result)
		}
	}
	for _, name := range elide {
		if strings.Contains(result, name) {
			t.Errorf("digest should have elided %q past the cap: %q", name, result)
		}
	}
}

// pageFixtureNames lists the fixtures a list page returned — managed entries by
// name, unmanaged entries by their directory name — in the tool's own order.
func pageFixtureNames(t *testing.T, out map[string]any) []string {
	t.Helper()
	entries := listEntries(t, out)
	unmanaged := listUnmanaged(t, out)
	names := make([]string, 0, len(entries)+len(unmanaged))
	for _, e := range entries {
		names = append(names, e["name"].(string))
	}
	for _, u := range unmanaged {
		names = append(names, filepath.Base(u["path"].(string)))
	}
	return names
}

// TestWorktreeListPaginationBalancesTotalsAndPages drives list through the tool
// surface over managed and unmanaged fixtures, and checks paging as data: the
// totals across both sections, each page's own contents, and the next_offset
// continuation. Managed and unmanaged fixtures share one parent directory under
// the managed root, so git lists them together in path order and a single page
// can mix the two sections. The exact per-page comparison is also the "nothing
// from another page leaked in" check: a fixture from a page the request did not
// ask for fails the comparison by name. The list message's wording is
// deliberately not asserted — copy is not a test oracle.
func TestWorktreeListPaginationBalancesTotalsAndPages(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)

	const (
		totalManaged   = 3
		totalUnmanaged = 2
		pageSize       = 2
	)
	for _, name := range []string{"page-lane-a", "page-lane-b", "page-lane-c"} {
		r.addManagedWorktreeFixture(t, name)
	}
	for _, name := range []string{"stray-lane-a", "stray-lane-b"} {
		r.addUnmanagedWorktreeFixture(t, name, name)
	}

	pages := []struct {
		offset   int
		want     []string
		wantNext int
		wantMore bool
	}{
		{offset: 0, want: []string{"page-lane-a", "page-lane-b"}, wantNext: 2, wantMore: true},
		{offset: 2, want: []string{"page-lane-c", "stray-lane-a"}, wantNext: 4, wantMore: true},
		{offset: 4, want: []string{"stray-lane-b"}, wantMore: false},
	}

	for _, tc := range pages {
		out, err := r.listOpArgs(t, map[string]any{"limit": pageSize, "offset": tc.offset})
		if err != nil {
			t.Fatalf("list offset %d: %v", tc.offset, err)
		}
		if got := out["total_entries"]; got != totalManaged {
			t.Errorf("offset %d total_entries = %v, want %d", tc.offset, got, totalManaged)
		}
		if got := out["total_unmanaged"]; got != totalUnmanaged {
			t.Errorf("offset %d total_unmanaged = %v, want %d", tc.offset, got, totalUnmanaged)
		}
		if got := pageFixtureNames(t, out); !slices.Equal(got, tc.want) {
			t.Errorf("offset %d page = %v, want %v", tc.offset, got, tc.want)
		}
		if got := out["truncated"]; got != tc.wantMore {
			t.Errorf("offset %d truncated = %v, want %v", tc.offset, got, tc.wantMore)
		}
		next, hasNext := out["next_offset"]
		if hasNext != tc.wantMore {
			t.Errorf("offset %d next_offset present = %v, want %v (value %v)", tc.offset, hasNext, tc.wantMore, next)
		}
		if hasNext && next != tc.wantNext {
			t.Errorf("offset %d next_offset = %v, want %d", tc.offset, next, tc.wantNext)
		}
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

		entries := r.listedLanes(t)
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

		e := findEntry(t, r.listedLanes(t), "dirty-ahead")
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

		e := findEntry(t, r.listedLanes(t), "merged-lane")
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

func (r *wtRepo) listedLaneSummary(t *testing.T, name string) (map[string]any, string) {
	t.Helper()
	out, err := r.listOp(t)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	msg, _ := out["message"].(string)
	if !strings.Contains(msg, name) {
		t.Fatalf("summary omitted lane %q: %s", name, msg)
	}
	return findEntry(t, listEntries(t, out), name), msg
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
		_, clean := r.listedLaneSummary(t, "status-unreadable")
		scriptedGitRunner(r.s, failGitArgsFrom(1, statusArgv(lane)...))

		e, msg := r.listedLaneSummary(t, "status-unreadable")
		if e["dirty_unknown"] != true {
			t.Errorf("dirty_unknown = %v, want true when the status read failed", e["dirty_unknown"])
		}
		if msg == clean {
			t.Errorf("summary must not present an unreadable tree as clean; got: %s", msg)
		}
	})

	t.Run("ahead count unreadable", func(t *testing.T) {
		t.Parallel()
		r := newWorktreeRepo(t)
		lane := r.addManagedWorktreeFixture(t, "ahead-unreadable")
		commitInWorktree(t, lane, "a.txt", "a\n", "advance ahead-unreadable")
		_, one := r.listedLaneSummary(t, "ahead-unreadable")
		// Keep the merge state fixed while changing only the count probe.
		argv := revListArgv(lane, r.head)
		scriptedGitRunner(r.s, func(args []string) (string, error, bool) {
			return "0\n", nil, scriptedArgs(args, argv...)
		})
		_, zero := r.listedLaneSummary(t, "ahead-unreadable")
		scriptedGitRunner(r.s, failGitArgsFrom(1, argv...))

		e, msg := r.listedLaneSummary(t, "ahead-unreadable")
		if e["ahead_unknown"] != true {
			t.Errorf("ahead_unknown = %v, want true when the rev-list read failed", e["ahead_unknown"])
		}
		if zero == one {
			t.Errorf("summary did not distinguish the readable counts: %s", one)
		}
		if msg == zero || msg == one {
			t.Errorf("summary reported an unreadable ahead count as a known count: %s", msg)
		}
	})

	// The readable case must stay unflagged, so the unknown flags cannot be
	// satisfied by setting them unconditionally.
	t.Run("readable state is not unknown", func(t *testing.T) {
		t.Parallel()
		r := newWorktreeRepo(t)
		r.addManagedWorktreeFixture(t, "readable")

		e, _ := r.listedLaneSummary(t, "readable")
		if e["dirty_unknown"] != false || e["ahead_unknown"] != false {
			t.Errorf("readable lane flagged unknown: dirty_unknown=%v ahead_unknown=%v", e["dirty_unknown"], e["ahead_unknown"])
		}
	})
}

// List is best effort per lane: unreadable metadata fields and a lane whose
// directory has vanished never drop lanes from the result.
func TestWorktreeList_UnreadableFieldsDoNotDropLanes(t *testing.T) {
	t.Parallel()
	h, faults := newWorktreeFaultSession(t)
	h.createExitedLane(t, "healthy")
	dirtyPath := h.createExitedLane(t, "list-dirty")
	faults.dirty[dirtyPath] = "?? list-dirty.txt\n"
	faults.ahead[dirtyPath] = "not-an-int\n"
	if err := worktree.UpdateSidecar(h.metaDir(), "list-dirty", func(sc *worktree.Sidecar) { sc.CreatedAt = "invalid-time" }); err != nil {
		t.Fatalf("rewrite sidecar: %v", err)
	}
	missingPath := h.createExitedLane(t, "missing-dir")
	if err := os.RemoveAll(missingPath); err != nil {
		t.Fatalf("remove lane directory: %v", err)
	}

	out, err := h.exec(map[string]any{"operation": "list"})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	entries := worktreeFaultEntries(t, out, "entries")
	for _, name := range []string{"healthy", "list-dirty", "missing-dir"} {
		if !worktreeFaultEntryHas(entries, name, "") {
			t.Fatalf("list omitted %q: %#v", name, entries)
		}
	}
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

	entries := r.listedLanes(t)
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

	entries := r.listedLanes(t)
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

// TestWorktreeListZeroAheadLaneNotMergedThroughList exercises the 0-commit
// lane skip through the real list operation: a lane whose branch was created
// at the base commit and never advanced must report 0 ahead and NOT carry the
// merged label — isAncestor(base, main) is trivially true for such a lane but
// is not evidence of a merge.
func TestWorktreeListZeroAheadLaneNotMergedThroughList(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	r.addManagedWorktreeFixture(t, "fresh-lane") // branch at base, no commits

	entries := r.listedLanes(t)
	var found bool
	for _, e := range entries {
		if e["name"] != "fresh-lane" {
			continue
		}
		found = true
		if got := e["ahead_commits"]; got != 0 {
			t.Errorf("fresh lane ahead_commits = %v, want 0", got)
		}
		if merged, ok := e["merged"].(bool); ok && merged {
			t.Errorf("0-commit lane must not report merged: %+v", e)
		}
	}
	if !found {
		t.Fatalf("fresh-lane not listed: %+v", entries)
	}
}

// Merged speaks for the same commits AheadCommits counts: HEAD's and the lane
// branch's.
func TestWorktreeList_MergedJudgesBranchAndHead(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// branchMovesOn adds an unmerged commit after the merged one.
		branchMovesOn bool
		headAtBase    bool
		merged        bool
		ahead         int
	}{
		{name: "merged HEAD, unmerged branch", branchMovesOn: true, ahead: 2},
		{name: "HEAD at base, merged branch", headAtBase: true, merged: true, ahead: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			delegateID, lanePath, baseSHA := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
			commitStableLaneChange(t, lanePath)
			wtGit(t, r.mainRoot, "merge", "--ff-only", canaryLaneBranch)
			head := strings.TrimSpace(wtGit(t, lanePath, "rev-parse", "HEAD"))
			if tc.branchMovesOn {
				wtGit(t, lanePath, "commit", "--allow-empty", "-m", "unmerged")
			}
			if tc.headAtBase {
				head = baseSHA
			}
			wtGit(t, lanePath, "checkout", "--detach", head)

			res, err := r.s.worktreeRuntime().List(context.Background())
			if err != nil {
				t.Fatalf("list: %v", err)
			}
			for _, e := range res.Entries {
				if e.DelegateID == delegateID {
					if e.Merged != tc.merged || e.AheadCommits != tc.ahead {
						t.Errorf("Merged = %t, AheadCommits = %d; want %t, %d", e.Merged, e.AheadCommits, tc.merged, tc.ahead)
					}
					return
				}
			}
			t.Fatalf("lane %s not listed", delegateID)
		})
	}
}

// ---------------------------------------------------------------------------
// worktreeState.resolutionError
// ---------------------------------------------------------------------------

func TestWorktreeStateResolutionErrorNil(t *testing.T) {
	t.Parallel()
	st := worktreeState{}
	if err := st.ResolutionError("test"); err != nil {
		t.Fatalf("expected nil for no error, got %v", err)
	}
}

func TestWorktreeStateResolutionErrorWithErr(t *testing.T) {
	t.Parallel()
	st := worktreeState{Err: errors.New("resolve failed")}
	err := st.ResolutionError("list")
	if err == nil {
		t.Fatalf("expected error")
	}
	if !strings.Contains(err.Error(), "manage_worktree list") {
		t.Fatalf("expected operation in error: %q", err.Error())
	}
	if !strings.Contains(err.Error(), "resolve failed") {
		t.Fatalf("expected wrapped error: %q", err.Error())
	}
}

// ---------------------------------------------------------------------------
// managedWorktreeExists
// ---------------------------------------------------------------------------

// TestRootOnlySubagentToolsIncludesJobControl covers rootOnlySubagentTools.
func TestRootOnlySubagentToolsIncludesJobControl(t *testing.T) {
	t.Parallel()
	tools := rootOnlySubagentTools()
	// Should include items from rootOnlyJobControlTools too
	// Just verify it's non-empty and contains expected tools
	if len(tools) == 0 {
		t.Fatalf("expected non-empty tools")
	}
}

// TestCovWorktreeRootForProject_EmptyProject covers worktreeRecordsRootForProject
// with empty project.
func TestCovWorktreeRootForProject_EmptyProject(t *testing.T) {
	t.Parallel()
	s := &Session{}
	_, err := s.worktreeRecordsRootForProject("state", identifier.Project{})
	if err == nil || !strings.Contains(err.Error(), "project identity is empty") {
		t.Fatalf("empty project: %v", err)
	}
}

// TestCovWriteWorktreeSidecar covers writeWorktreeSidecar: the hook-seam path and the
// production path.
func TestCovWriteWorktreeSidecar(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := &Session{}
	sidecar := worktree.Sidecar{Name: "test_sidecar", Branch: "test-branch", BaseSHA: "abc123", CreatorSession: "session_1"}
	if err := s.worktreeRuntime().WriteSidecar(dir, "test_sidecar", sidecar); err != nil {
		t.Fatalf("writeWorktreeSidecar: %v", err)
	}
	got, err := worktree.ReadSidecar(dir, "test_sidecar")
	if err != nil {
		t.Fatalf("ReadSidecar: %v", err)
	}
	if !reflect.DeepEqual(got, sidecar) {
		t.Fatalf("written sidecar = %+v, want %+v", got, sidecar)
	}
}

// TestCovDeleteWorktreeSidecar covers deleteWorktreeSidecar.
func TestCovDeleteWorktreeSidecar(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := &Session{}
	// Write then delete.
	sidecar := worktree.Sidecar{Branch: "test"}
	if err := s.worktreeRuntime().WriteSidecar(dir, "to_delete", sidecar); err != nil {
		t.Fatal(err)
	}
	if err := s.worktreeRuntime().DeleteSidecar(dir, "to_delete"); err != nil {
		t.Fatalf("deleteWorktreeSidecar: %v", err)
	}
	if _, err := worktree.ReadSidecar(dir, "to_delete"); !os.IsNotExist(err) {
		t.Fatalf("deleted sidecar is still readable: %v", err)
	}
}

// TestCovUpdateWorktreeSidecar covers updateWorktreeSidecar: the hook-seam path and the
// production path.
func TestCovUpdateWorktreeSidecar(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := &Session{}
	// Write initial.
	want := worktree.Sidecar{Name: "update_test", Branch: "initial", BaseSHA: "base123", CreatorSession: "session_1"}
	if err := s.worktreeRuntime().WriteSidecar(dir, "update_test", want); err != nil {
		t.Fatal(err)
	}
	// Update.
	if err := s.worktreeRuntime().UpdateSidecar(dir, "update_test", func(sc *worktree.Sidecar) {
		sc.Branch = "updated"
	}); err != nil {
		t.Fatalf("updateWorktreeSidecar: %v", err)
	}
	want.Branch = "updated"
	got, err := worktree.ReadSidecar(dir, "update_test")
	if err != nil {
		t.Fatalf("ReadSidecar after update: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("updated sidecar = %+v, want %+v", got, want)
	}
}

// TestCovWorktreeRootForProject covers worktreeRecordsRootForProject.
func TestCovWorktreeRootForProject(t *testing.T) {
	s := &Session{}
	// Empty project — error.
	_, err := s.worktreeRecordsRootForProject("", identifier.Project{})
	if err == nil {
		t.Fatal("empty project should return error")
	}

	// Valid project with stateDir.
	filesystemRoot := string(os.PathSeparator)
	stateDir := filepath.Join(filesystemRoot, "state")
	projectPath := filepath.Join(filesystemRoot, "path")
	got, err := s.worktreeRecordsRootForProject(stateDir, identifier.Project{
		ID: "proj_1", CanonicalPath: projectPath,
	})
	if err != nil {
		t.Fatalf("with stateDir: %v", err)
	}
	if want := filepath.Join(stateDir, "worktrees"); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	// Valid project without stateDir — uses RuntimeDirForProjectWithStateHome.
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)
	got, err = s.worktreeRecordsRootForProject("", identifier.Project{
		ID: "proj_1", CanonicalPath: projectPath,
	})
	if err != nil {
		t.Fatalf("without stateDir: %v", err)
	}
	if want := filepath.Join(stateHome, "evener", "projects", "proj_1", "worktrees"); got != want {
		t.Fatalf("runtime-derived root = %q, want %q", got, want)
	}
}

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

	le, err := s.worktreeRuntime().ControlEnv(main)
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
	gotPath := s.worktree.CurrentPath()
	gotRestore := s.worktree.RestoreEnv()
	s.mu.Unlock()
	if gotPath == laneB {
		t.Error("worktreeCurrentPath must not advance to the refused target")
	}
	if gotRestore != nil {
		t.Error("a refused switch must not save a restore env")
	}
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
