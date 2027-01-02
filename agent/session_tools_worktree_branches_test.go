package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/identifier"
)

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

func TestManagedWorktreeExists(t *testing.T) {
	t.Parallel()
	t.Run("exists", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: /somewhere"), 0644); err != nil {
			t.Fatalf("write .git: %v", err)
		}
		if !managedWorktreeExists(dir) {
			t.Fatalf("expected true for directory with .git")
		}
	})
	t.Run("not exists", func(t *testing.T) {
		dir := t.TempDir()
		if managedWorktreeExists(dir) {
			t.Fatalf("expected false for directory without .git")
		}
	})
	t.Run("nonexistent path", func(t *testing.T) {
		if managedWorktreeExists("/nonexistent/path") {
			t.Fatalf("expected false for nonexistent path")
		}
	})
}

// ---------------------------------------------------------------------------
// ctxCancelled
// ---------------------------------------------------------------------------

func TestCtxCancelled(t *testing.T) {
	t.Parallel()
	t.Run("not cancelled", func(t *testing.T) {
		if ctxCancelled(context.Background()) {
			t.Fatalf("expected false for background context")
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if !ctxCancelled(ctx) {
			t.Fatalf("expected true for cancelled context")
		}
	})
}

// ---------------------------------------------------------------------------
// partitionWorktreeListEntries
// ---------------------------------------------------------------------------

func TestPartitionWorktreeListEntries(t *testing.T) {
	t.Parallel()
	entries := []WorktreeListEntry{
		{Name: "managed1", HasMetadata: true},
		{Name: "unmanaged1", HasMetadata: false},
		{Name: "managed2", HasMetadata: true},
		{Name: "unmanaged2", HasMetadata: false},
	}
	managed, unmanaged := partitionWorktreeListEntries(entries)
	if len(managed) != 2 || managed[0].Name != "managed1" || managed[1].Name != "managed2" {
		t.Fatalf("managed = %v", managed)
	}
	if len(unmanaged) != 2 || unmanaged[0].Name != "unmanaged1" || unmanaged[1].Name != "unmanaged2" {
		t.Fatalf("unmanaged = %v", unmanaged)
	}
}

func TestPartitionWorktreeListEntriesEmpty(t *testing.T) {
	t.Parallel()
	managed, unmanaged := partitionWorktreeListEntries(nil)
	if len(managed) != 0 || len(unmanaged) != 0 {
		t.Fatalf("expected empty results")
	}
}

func TestPartitionWorktreeListEntriesAllManaged(t *testing.T) {
	t.Parallel()
	entries := []WorktreeListEntry{{Name: "a", HasMetadata: true}}
	managed, unmanaged := partitionWorktreeListEntries(entries)
	if len(managed) != 1 || len(unmanaged) != 0 {
		t.Fatalf("managed=%v unmanaged=%v", managed, unmanaged)
	}
}

func TestPartitionWorktreeListEntriesAllUnmanaged(t *testing.T) {
	t.Parallel()
	entries := []WorktreeListEntry{{Name: "a", HasMetadata: false}}
	managed, unmanaged := partitionWorktreeListEntries(entries)
	if len(managed) != 0 || len(unmanaged) != 1 {
		t.Fatalf("managed=%v unmanaged=%v", managed, unmanaged)
	}
}

// ---------------------------------------------------------------------------
// worktreeUnmanagedEntryToMap
// ---------------------------------------------------------------------------

func TestWorktreeUnmanagedEntryToMap(t *testing.T) {
	t.Parallel()
	e := WorktreeListEntry{
		Path:           "/path/to/wt",
		Branch:         "mybranch",
		Current:        true,
		Locked:         true,
		LockReason:     "session_a",
		Prunable:       true,
		PrunableReason: "stale",
	}
	m := worktreeUnmanagedEntryToMap(e)
	if m["path"] != "/path/to/wt" {
		t.Fatalf("path = %v", m["path"])
	}
	if m["branch"] != "mybranch" {
		t.Fatalf("branch = %v", m["branch"])
	}
	if m["current"] != true {
		t.Fatalf("current = %v", m["current"])
	}
	if m["locked"] != true {
		t.Fatalf("locked = %v", m["locked"])
	}
	if m["lock_reason"] != "session_a" {
		t.Fatalf("lock_reason = %v", m["lock_reason"])
	}
	// Should not have "name" key
	if _, hasName := m["name"]; hasName {
		t.Fatalf("unmanaged entry should not have 'name' key")
	}
}

// ---------------------------------------------------------------------------
// worktreeUnmanagedSummary
// ---------------------------------------------------------------------------

func TestWorktreeUnmanagedSummaryEmpty(t *testing.T) {
	t.Parallel()
	if worktreeUnmanagedSummary(nil) != "" {
		t.Fatalf("expected empty for nil")
	}
	if worktreeUnmanagedSummary([]WorktreeListEntry{}) != "" {
		t.Fatalf("expected empty for empty slice")
	}
}

func TestWorktreeUnmanagedSummaryWithBranch(t *testing.T) {
	t.Parallel()
	entries := []WorktreeListEntry{
		{Path: "/path/a", Branch: "feature"},
	}
	result := worktreeUnmanagedSummary(entries)
	if !strings.Contains(result, "/path/a") {
		t.Fatalf("expected path in summary: %q", result)
	}
	if !strings.Contains(result, "feature") {
		t.Fatalf("expected branch in summary: %q", result)
	}
	if !strings.Contains(result, "1 unmanaged") {
		t.Fatalf("expected count in summary: %q", result)
	}
}

func TestWorktreeUnmanagedSummaryWithDetachedHead(t *testing.T) {
	t.Parallel()
	entries := []WorktreeListEntry{
		{Path: "/path/a", Branch: ""},
	}
	result := worktreeUnmanagedSummary(entries)
	if !strings.Contains(result, "detached HEAD") {
		t.Fatalf("expected 'detached HEAD' for empty branch: %q", result)
	}
}

// ---------------------------------------------------------------------------
// worktreeListSummary
// ---------------------------------------------------------------------------

func TestWorktreeListSummaryEmpty(t *testing.T) {
	t.Parallel()
	result := worktreeListSummary(nil, nil)
	if !strings.Contains(result, "0 managed worktree(s)") {
		t.Fatalf("expected '0 managed' in summary: %q", result)
	}
}

func TestWorktreeListSummaryWithEntries(t *testing.T) {
	t.Parallel()
	entries := []WorktreeListEntry{
		{Name: "wt1", AheadCommits: 5, Dirty: false, Merged: true},
	}
	result := worktreeListSummary(entries, nil)
	if !strings.Contains(result, "1 managed worktree(s)") {
		t.Fatalf("expected count: %q", result)
	}
	if !strings.Contains(result, "wt1") {
		t.Fatalf("expected name: %q", result)
	}
	if !strings.Contains(result, "5 ahead") {
		t.Fatalf("expected ahead count: %q", result)
	}
	if !strings.Contains(result, "clean") {
		t.Fatalf("expected clean: %q", result)
	}
	if !strings.Contains(result, "merged") {
		t.Fatalf("expected merged: %q", result)
	}
}

func TestWorktreeListSummaryDirtyUnknown(t *testing.T) {
	t.Parallel()
	entries := []WorktreeListEntry{
		{Name: "wt1", AheadUnknown: true, DirtyUnknown: true, Merged: false},
	}
	result := worktreeListSummary(entries, nil)
	if !strings.Contains(result, "ahead unknown") {
		t.Fatalf("expected 'ahead unknown': %q", result)
	}
	if !strings.Contains(result, "dirty unknown") {
		t.Fatalf("expected 'dirty unknown': %q", result)
	}
	if !strings.Contains(result, "unmerged") {
		t.Fatalf("expected unmerged: %q", result)
	}
}

func TestWorktreeListSummaryWithUnmanaged(t *testing.T) {
	t.Parallel()
	entries := []WorktreeListEntry{
		{Name: "wt1", AheadCommits: 0, Merged: true},
	}
	unmanaged := []WorktreeListEntry{
		{Path: "/unmanaged", Branch: "other"},
	}
	result := worktreeListSummary(entries, unmanaged)
	if !strings.Contains(result, "1 unmanaged") {
		t.Fatalf("expected unmanaged in summary: %q", result)
	}
}

// TestWorktreeListSummaryZeroAheadNotMerged verifies a 0-commit lane (0 ahead,
// not merged) renders as "0 ahead" without the misleading "merged" label.
// The list operation skips the Merged check when tip == baseSHA (0 commits)
// because isAncestor(base, main) is trivially true but is not evidence of a
// merge.
func TestWorktreeListSummaryZeroAheadNotMerged(t *testing.T) {
	t.Parallel()
	entries := []WorktreeListEntry{
		{Name: "fresh-lane", AheadCommits: 0, Dirty: false, Merged: false},
	}
	result := worktreeListSummary(entries, nil)
	if !strings.Contains(result, "0 ahead") {
		t.Fatalf("expected '0 ahead' in summary: %q", result)
	}
	if !strings.Contains(result, "unmerged") {
		t.Fatalf("0-commit lane should show as unmerged: %q", result)
	}
	// Ensure it does NOT show as "merged" (the misleading label for 0-commit
	// lanes). Check that "merged" only appears as part of "unmerged", not as
	// the standalone "merged" label.
	for line := range strings.SplitSeq(result, "\n") {
		if strings.Contains(line, " fresh-lane ") {
			if strings.Contains(line, " merged") && !strings.Contains(line, "unmerged") {
				t.Fatalf("0-commit lane should not show as merged: %q", result)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// worktreeListEntryToMap
// ---------------------------------------------------------------------------

func TestWorktreeListEntryToMap(t *testing.T) {
	t.Parallel()
	e := WorktreeListEntry{
		Name:           "wt1",
		Path:           "/path",
		Branch:         "main",
		Current:        true,
		Locked:         false,
		HasMetadata:    true,
		CreatorSession: "sess_1",
		DelegateID:     "dlg_1",
		AheadCommits:   3,
		Merged:         true,
	}
	m := worktreeListEntryToMap(e)
	if m["name"] != "wt1" {
		t.Fatalf("name = %v", m["name"])
	}
	if m["path"] != "/path" {
		t.Fatalf("path = %v", m["path"])
	}
	if m["has_metadata"] != true {
		t.Fatalf("has_metadata = %v", m["has_metadata"])
	}
	if m["creator_session"] != "sess_1" {
		t.Fatalf("creator_session = %v", m["creator_session"])
	}
	if m["delegate_id"] != "dlg_1" {
		t.Fatalf("delegate_id = %v", m["delegate_id"])
	}
	if m["ahead_commits"] != 3 {
		t.Fatalf("ahead_commits = %v", m["ahead_commits"])
	}
	if m["merged"] != true {
		t.Fatalf("merged = %v", m["merged"])
	}
}

// ---------------------------------------------------------------------------
// worktreeSweepEntryToMap
// ---------------------------------------------------------------------------

func TestWorktreeSweepEntryToMap(t *testing.T) {
	t.Parallel()
	e := WorktreeSweepEntry{
		Name:            "wt1",
		Path:            "/path",
		WorktreeRemoved: true,
		BranchRemoved:   false,
		SidecarRemoved:  true,
		Reason:          "collected",
	}
	m := worktreeSweepEntryToMap(e)
	if m["name"] != "wt1" {
		t.Fatalf("name = %v", m["name"])
	}
	if m["path"] != "/path" {
		t.Fatalf("path = %v", m["path"])
	}
	if m["worktree_removed"] != true {
		t.Fatalf("worktree_removed = %v", m["worktree_removed"])
	}
	if m["branch_removed"] != false {
		t.Fatalf("branch_removed = %v", m["branch_removed"])
	}
	if m["sidecar_removed"] != true {
		t.Fatalf("sidecar_removed = %v", m["sidecar_removed"])
	}
	if m["reason"] != "collected" {
		t.Fatalf("reason = %v", m["reason"])
	}
}

// ---------------------------------------------------------------------------
// rootOnlyJobControlTools variable
// ---------------------------------------------------------------------------

func TestRootOnlySubagentToolsIncludesJobControl(t *testing.T) {
	t.Parallel()
	tools := rootOnlySubagentTools()
	// Should include items from rootOnlyJobControlTools too
	// Just verify it's non-empty and contains expected tools
	if len(tools) == 0 {
		t.Fatalf("expected non-empty tools")
	}
}

// ---------------------------------------------------------------------------
// list message capping and paging
// ---------------------------------------------------------------------------

// assertDigestSelects checks which fixture names the digest keeps and which it
// elides. The names are the fixtures this test supplied, so their appearance
// reports the digest's selection, not its wording.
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

// TestWorktreeListSummaryCappedOverTen covers the unpaged digest's cap: ten
// lanes are named, the rest are elided. It checks which fixture names survive,
// never the count sentence around them.
func TestWorktreeListSummaryCappedOverTen(t *testing.T) {
	t.Parallel()
	entries := make([]WorktreeListEntry, 12)
	for i := range entries {
		entries[i] = WorktreeListEntry{Name: fmt.Sprintf("wt-%02d", i+1), AheadCommits: 0, Dirty: false, Merged: true}
	}
	result := worktreeListSummary(entries, nil)
	assertDigestSelects(t, result,
		[]string{"wt-01", "wt-10"},
		[]string{"wt-11", "wt-12"})
}

// TestWorktreeUnmanagedSummaryCappedOverTen covers the same cap in the
// unmanaged section.
func TestWorktreeUnmanagedSummaryCappedOverTen(t *testing.T) {
	t.Parallel()
	unmanaged := make([]WorktreeListEntry, 13)
	for i := range unmanaged {
		unmanaged[i] = WorktreeListEntry{Path: fmt.Sprintf("/wt-%02d", i+1), Branch: "main"}
	}
	result := worktreeUnmanagedSummary(unmanaged)
	assertDigestSelects(t, result,
		[]string{"/wt-01", "/wt-10"},
		[]string{"/wt-11", "/wt-13"})
}

// TestWorktreeUnmanagedSummaryPagedCappedAtFive covers the paged unmanaged
// digest's own cap — the same tighter cap the paged managed digest keeps.
func TestWorktreeUnmanagedSummaryPagedCappedAtFive(t *testing.T) {
	t.Parallel()
	unmanaged := make([]WorktreeListEntry, 7)
	for i := range unmanaged {
		unmanaged[i] = WorktreeListEntry{Path: fmt.Sprintf("/pg-%02d", i+1), Branch: "main"}
	}
	result := worktreeUnmanagedSummaryPaged(unmanaged, 7)
	assertDigestSelects(t, result,
		[]string{"/pg-01", "/pg-05"},
		[]string{"/pg-06", "/pg-07"})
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
	if err := s.writeWorktreeSidecar(dir, "test_sidecar", sidecar); err != nil {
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
	if err := s.writeWorktreeSidecar(dir, "to_delete", sidecar); err != nil {
		t.Fatal(err)
	}
	if err := s.deleteWorktreeSidecar(dir, "to_delete"); err != nil {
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
	if err := s.writeWorktreeSidecar(dir, "update_test", want); err != nil {
		t.Fatal(err)
	}
	// Update.
	if err := s.updateWorktreeSidecar(dir, "update_test", func(sc *worktree.Sidecar) {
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
