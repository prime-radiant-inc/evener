package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/internal/worktree"
)

// A registered lane whose state cannot be judged is skipped with its lane,
// branch and sidecar intact.
func TestWorktreePrune_UnjudgeableLaneIsSkippedIntact(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		inject func(f *worktreeFaults, path string)
	}{
		{"status check fails", func(f *worktreeFaults, path string) { f.statusErr[path] = errors.New("scripted status failure") }},
		{"head lookup fails", func(f *worktreeFaults, path string) { f.headErr[path] = errors.New("scripted head failure") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, faults := newWorktreeFaultSession(t)
			const name = "unjudgeable"
			path := scriptedCreate(t, h, name)
			h.exitToRoot(t)
			tc.inject(faults, path)

			out, err := h.exec(map[string]any{"operation": "prune"})
			if err != nil {
				t.Fatalf("prune: %v", err)
			}
			if !worktreeFaultEntryHas(worktreeFaultEntries(t, out, "skipped"), name, "") {
				t.Fatalf("prune did not report %q as skipped: %#v", name, out["skipped"])
			}
			if worktreeFaultEntryHas(worktreeFaultEntries(t, out, "removed"), name, "") {
				t.Fatalf("prune reported %q as removed", name)
			}
			if h.git.entry(path) == nil {
				t.Fatal("prune removed a lane it could not judge")
			}
			if _, ok := h.git.branches[name]; !ok {
				t.Fatal("prune deleted the branch of a lane it could not judge")
			}
			if _, err := worktree.ReadSidecar(h.metaDir(), name); err != nil {
				t.Fatalf("prune lost the sidecar of a lane it could not judge: %v", err)
			}
		})
	}
}

// A lane whose branch cannot be judged merged is kept: when the merge check
// itself fails, prune never treats the lane as disposable.
func TestWorktreePrune_MergeCheckFailureKeepsLane(t *testing.T) {
	t.Parallel()
	h, faults := newWorktreeFaultSession(t)
	const name = "merge-error"
	path := scriptedCreate(t, h, name)
	h.exitToRoot(t)
	h.git.entry(path).head = "tip-prune-merge"
	h.git.branches[name] = "tip-prune-merge"
	faults.mergeMode = worktreeFaultMergeError

	out, err := h.exec(map[string]any{"operation": "prune"})
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if !worktreeFaultEntryHas(worktreeFaultEntries(t, out, "skipped"), name, "") {
		t.Fatalf("merge check failure missing from skipped entries: %#v", out["skipped"])
	}
	if h.git.entry(path) == nil {
		t.Fatal("merge check failure removed the lane")
	}
	if _, ok := h.git.branches[name]; !ok {
		t.Fatal("merge check failure deleted the branch")
	}
	if _, err := worktree.ReadSidecar(h.metaDir(), name); err != nil {
		t.Fatalf("merge check failure lost the sidecar: %v", err)
	}
}

// A lane that cannot be collected is reported skipped and keeps whatever the
// failed step had not yet taken: the sidecar always survives, and the branch
// survives its own failed deletion.
func TestWorktreePrune_CollectFailureKeepsRemainingEvidence(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		inject     func(h *scriptedWorktreeSession, f *worktreeFaults, name, path string)
		wantLane   bool
		wantBranch bool
	}{
		{
			name: "worktree remove fails",
			inject: func(_ *scriptedWorktreeSession, f *worktreeFaults, _, path string) {
				f.removeErr[path] = errors.New("scripted prune remove failure")
			},
			wantLane:   true,
			wantBranch: true,
		},
		{
			name: "branch delete fails after the worktree is gone",
			inject: func(_ *scriptedWorktreeSession, f *worktreeFaults, name, _ string) {
				f.deleteErr[name] = errors.New("scripted prune branch failure")
			},
			wantLane:   false,
			wantBranch: true,
		},
		{
			name: "record delete fails after everything else is gone",
			inject: func(h *scriptedWorktreeSession, _ *worktreeFaults, _, _ string) {
				installWorktreeSeams(h.t, h.s, worktreeTestSeams{deleteSidecar: func(string, string) error {
					return errors.New("scripted sidecar delete failure")
				}})
			},
			wantLane:   false,
			wantBranch: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, faults := newWorktreeFaultSession(t)
			const name = "collect"
			path := scriptedCreate(t, h, name)
			h.exitToRoot(t)
			tc.inject(h, faults, name, path)

			out, err := h.exec(map[string]any{"operation": "prune"})
			if err != nil {
				t.Fatalf("prune: %v", err)
			}
			if !worktreeFaultEntryHas(worktreeFaultEntries(t, out, "skipped"), name, "") {
				t.Fatalf("prune did not report %q as skipped: %#v", name, out["skipped"])
			}
			if got := h.git.entry(path) != nil; got != tc.wantLane {
				t.Fatalf("lane registered = %v, want %v", got, tc.wantLane)
			}
			if _, got := h.git.branches[name]; got != tc.wantBranch {
				t.Fatalf("branch present = %v, want %v", got, tc.wantBranch)
			}
			if _, err := worktree.ReadSidecar(h.metaDir(), name); err != nil {
				t.Fatalf("failed collection lost the sidecar: %v", err)
			}
		})
	}
}

// A sidecar with no lane whose branch cannot be reconciled is reported skipped
// and keeps its sidecar.
func TestWorktreePrune_UnreconcilableSidecarIsSkippedIntact(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		branch string
		inject func(f *worktreeFaults, name string)
	}{
		{"branch lookup fails", "base-sha", func(f *worktreeFaults, name string) { f.refErr[name] = errors.New("scripted reconcile ref failure") }},
		{"merge check fails", "tip-reconcile-merge", func(f *worktreeFaults, _ string) { f.mergeMode = worktreeFaultMergeError }},
		{"branch checked out elsewhere", "base-sha", func(f *worktreeFaults, name string) {
			f.deleteErr[name] = errors.New("scripted checked-out branch refusal")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, faults := newWorktreeFaultSession(t)
			const name = "reconcile"
			h.git.branches[name] = tc.branch
			worktreeFaultWriteSidecar(t, h, name, "base-sha", false, "", true)
			tc.inject(faults, name)

			out, err := h.exec(map[string]any{"operation": "prune"})
			if err != nil {
				t.Fatalf("prune: %v", err)
			}
			if !worktreeFaultEntryHas(worktreeFaultEntries(t, out, "skipped"), name, "") {
				t.Fatalf("prune did not report %q as skipped: %#v", name, out["skipped"])
			}
			if _, ok := h.git.branches[name]; !ok {
				t.Fatal("prune deleted a branch it could not reconcile")
			}
			if _, err := worktree.ReadSidecar(h.metaDir(), name); err != nil {
				t.Fatalf("prune lost the sidecar it could not reconcile: %v", err)
			}
		})
	}
}

// Metadata that cannot be read is an error, not an empty store.
func TestWorktreePrune_UnreadableMetadataDirectoryIsAnError(t *testing.T) {
	t.Parallel()
	h, _ := newWorktreeFaultSession(t)
	metaDir := h.metaDir()
	if err := os.MkdirAll(filepath.Dir(metaDir), 0o755); err != nil {
		t.Fatalf("mkdir metadata parent: %v", err)
	}
	if err := os.WriteFile(metaDir, []byte("not a directory"), 0o644); err != nil {
		t.Fatalf("create metadata file fixture: %v", err)
	}

	if _, err := h.exec(map[string]any{"operation": "prune"}); err == nil {
		t.Fatal("prune accepted an unreadable metadata directory")
	}
}

// When the sidecar store cannot delete, prune reports the failure for every kind
// of record without a worktree instead of claiming it collected.
func TestWorktreePrune_SidecarDeleteFailureIsAnError(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		setup func(h *scriptedWorktreeSession, name string)
	}{
		{"stale sidecar", func(h *scriptedWorktreeSession, name string) {
			worktreeFaultWriteSidecar(h.t, h, name, "base-sha", false, "", true)
		}},
		{"adopted branch", func(h *scriptedWorktreeSession, name string) {
			h.git.branches[name] = "new-tip"
			worktreeFaultWriteSidecar(h.t, h, name, "base-sha", true, "removed-tip", true)
		}},
		{"disposable branch", func(h *scriptedWorktreeSession, name string) {
			h.git.branches[name] = "base-sha"
			worktreeFaultWriteSidecar(h.t, h, name, "base-sha", false, "", true)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, _ := newWorktreeFaultSession(t)
			tc.setup(h, "sidecar-delete")
			installWorktreeSeams(t, h.s, worktreeTestSeams{deleteSidecar: func(string, string) error {
				return errors.New("scripted sidecar delete failure")
			}})

			if _, err := h.s.worktreePrune(context.Background(), 0); err == nil {
				t.Fatal("prune accepted a failed sidecar delete")
			}
		})
	}
}
