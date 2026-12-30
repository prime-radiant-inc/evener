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
func TestWorktreeSweep_UnjudgeableLaneIsSkippedIntact(t *testing.T) {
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
			path := h.createExitedLane(t, name)
			tc.inject(faults, path)

			out, err := h.exec(map[string]any{"operation": "sweep"})
			if err != nil {
				t.Fatalf("sweep: %v", err)
			}
			if !worktreeFaultEntryHas(worktreeFaultEntries(t, out, "skipped"), name, "") {
				t.Fatalf("sweep did not report %q as skipped: %#v", name, out["skipped"])
			}
			if worktreeFaultEntryHas(worktreeFaultEntries(t, out, "removed"), name, "") {
				t.Fatalf("sweep reported %q as removed", name)
			}
			h.requireLaneIntact(t, path, name)
		})
	}
}

// A lane whose branch cannot be judged merged is kept: when the merge check
// itself fails, sweep never treats the lane as disposable.
func TestWorktreeSweep_MergeCheckFailureKeepsLane(t *testing.T) {
	t.Parallel()
	h, faults := newWorktreeFaultSession(t)
	const name = "merge-error"
	path := h.createExitedLane(t, name)
	h.git.entry(path).head = "tip-sweep-merge"
	h.git.branches[name] = "tip-sweep-merge"
	faults.mergeMode = worktreeFaultMergeError

	out, err := h.exec(map[string]any{"operation": "sweep"})
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if !worktreeFaultEntryHas(worktreeFaultEntries(t, out, "skipped"), name, "") {
		t.Fatalf("merge check failure missing from skipped entries: %#v", out["skipped"])
	}
	h.requireLaneIntact(t, path, name)
}

// A lane that cannot be collected is reported skipped and keeps whatever the
// failed step had not yet taken: the sidecar always survives, and the branch
// survives its own failed deletion.
func TestWorktreeSweep_CollectFailureKeepsRemainingEvidence(t *testing.T) {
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
				f.removeErr[path] = errors.New("scripted sweep remove failure")
			},
			wantLane:   true,
			wantBranch: true,
		},
		{
			name: "branch delete fails after the worktree is gone",
			inject: func(_ *scriptedWorktreeSession, f *worktreeFaults, name, _ string) {
				f.deleteErr[name] = errors.New("scripted sweep branch failure")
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
			path := h.createExitedLane(t, name)
			tc.inject(h, faults, name, path)

			out, err := h.exec(map[string]any{"operation": "sweep"})
			if err != nil {
				t.Fatalf("sweep: %v", err)
			}
			if !worktreeFaultEntryHas(worktreeFaultEntries(t, out, "skipped"), name, "") {
				t.Fatalf("sweep did not report %q as skipped: %#v", name, out["skipped"])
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
func TestWorktreeSweep_UnreconcilableSidecarIsSkippedIntact(t *testing.T) {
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

			out, err := h.exec(map[string]any{"operation": "sweep"})
			if err != nil {
				t.Fatalf("sweep: %v", err)
			}
			if !worktreeFaultEntryHas(worktreeFaultEntries(t, out, "skipped"), name, "") {
				t.Fatalf("sweep did not report %q as skipped: %#v", name, out["skipped"])
			}
			if _, ok := h.git.branches[name]; !ok {
				t.Fatal("sweep deleted a branch it could not reconcile")
			}
			if _, err := worktree.ReadSidecar(h.metaDir(), name); err != nil {
				t.Fatalf("sweep lost the sidecar it could not reconcile: %v", err)
			}
		})
	}
}

// Metadata that cannot be read is an error, not an empty store.
func TestWorktreeSweep_UnreadableMetadataDirectoryIsAnError(t *testing.T) {
	t.Parallel()
	h, _ := newWorktreeFaultSession(t)
	metaDir := h.metaDir()
	if err := os.MkdirAll(filepath.Dir(metaDir), 0o755); err != nil {
		t.Fatalf("mkdir metadata parent: %v", err)
	}
	if err := os.WriteFile(metaDir, []byte("not a directory"), 0o644); err != nil {
		t.Fatalf("create metadata file fixture: %v", err)
	}

	if _, err := h.exec(map[string]any{"operation": "sweep"}); err == nil {
		t.Fatal("sweep accepted an unreadable metadata directory")
	}
}

// When the sidecar store cannot delete, sweep reports the failure for every kind
// of record without a worktree instead of claiming it collected.
func TestWorktreeSweep_SidecarDeleteFailureIsAnError(t *testing.T) {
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

			if _, err := h.s.worktreeSweep(context.Background(), 0); err == nil {
				t.Fatal("sweep accepted a failed sidecar delete")
			}
		})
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
		paths[name] = h.createExitedLane(t, name)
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
