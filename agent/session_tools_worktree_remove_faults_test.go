package agent

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/agent/internal/worktree"
)

// A remove that is refused or fails keeps the lane, its branch and its sidecar,
// and leaves the session where it was.
func TestWorktreeRemove_RefusalLeavesLaneBranchAndSidecar(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		args      map[string]any
		setup     func(h *scriptedWorktreeSession, f *worktreeFaults, name, path string)
		check     func(h *scriptedWorktreeSession, path string)
		noSidecar bool
	}{
		{
			name: "lock listing fails",
			setup: func(_ *scriptedWorktreeSession, f *worktreeFaults, _, _ string) {
				f.listErr = errors.New("scripted remove list failure")
			},
		},
		{
			name:      "no sidecar and no force",
			noSidecar: true,
			setup: func(h *scriptedWorktreeSession, _ *worktreeFaults, name, _ string) {
				if err := worktree.DeleteSidecar(h.metaDir(), name); err != nil {
					h.t.Fatalf("delete sidecar fixture: %v", err)
				}
			},
		},
		{
			name: "uncommitted changes",
			setup: func(_ *scriptedWorktreeSession, f *worktreeFaults, _, path string) {
				f.dirty[path] = "?? must-survive.txt\n"
			},
		},
		{
			name: "force does not bypass the uncommitted changes guard",
			args: map[string]any{"force": true},
			setup: func(_ *scriptedWorktreeSession, f *worktreeFaults, _, path string) {
				f.dirty[path] = "?? must-survive.txt\n"
			},
		},
		{
			name: "own crash residue lock cannot be released",
			setup: func(h *scriptedWorktreeSession, f *worktreeFaults, _, path string) {
				h.setLock(path, worktree.FormatSessionMarker(h.s.id))
				f.unlockErr[path] = errors.New("scripted residue unlock failure")
			},
			check: func(h *scriptedWorktreeSession, path string) { h.requireOwnLock(h.t, path) },
		},
		{
			name: "git worktree remove fails",
			setup: func(_ *scriptedWorktreeSession, f *worktreeFaults, _, path string) {
				f.removeErr[path] = errors.New("scripted remove failure")
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, faults := newWorktreeFaultSession(t)
			const name = "guarded"
			path := h.createExitedLane(t, name)
			tc.setup(h, faults, name, path)

			args := map[string]any{"operation": "remove", "name": name, "delete_branch": true}
			maps.Copy(args, tc.args)
			if _, err := h.exec(args); err == nil {
				t.Fatal("remove succeeded")
			}
			if h.git.entry(path) == nil {
				t.Fatal("refused remove deregistered the lane")
			}
			if _, ok := h.git.branches[name]; !ok {
				t.Fatal("refused remove deleted the branch")
			}
			if !tc.noSidecar {
				sc, err := worktree.ReadSidecar(h.metaDir(), name)
				if err != nil {
					t.Fatalf("refused remove lost the sidecar: %v", err)
				}
				if sc.WorktreeRemoved {
					t.Fatal("refused remove marked the sidecar removed")
				}
			}
			if tc.check != nil {
				tc.check(h, path)
			}
			h.requireAtRoot(t)
		})
	}
}

// A refused remove of the lane the session occupies leaves the session in it,
// still holding its own lock unless another owner holds the lane.
func TestWorktreeRemove_CurrentLaneRefusalKeepsSessionInIt(t *testing.T) {
	t.Parallel()
	const foreign = "evener:foreign-current"
	cases := []struct {
		name    string
		args    map[string]any
		setup   func(h *scriptedWorktreeSession, f *worktreeFaults, path string)
		foreign bool
	}{
		{
			name: "uncommitted changes",
			setup: func(_ *scriptedWorktreeSession, f *worktreeFaults, path string) {
				f.dirty[path] = "?? uncommitted.txt\n"
			},
		},
		{
			name: "force does not bypass the uncommitted changes guard",
			args: map[string]any{"force": true},
			setup: func(_ *scriptedWorktreeSession, f *worktreeFaults, path string) {
				f.dirty[path] = "?? uncommitted.txt\n"
			},
		},
		{
			name:    "foreign lock",
			foreign: true,
			setup:   func(h *scriptedWorktreeSession, _ *worktreeFaults, path string) { h.setLock(path, foreign) },
		},
		{
			name: "own lock cannot be released before the restore",
			setup: func(_ *scriptedWorktreeSession, f *worktreeFaults, path string) {
				f.unlockErr[path] = errors.New("scripted remove unlock failure")
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, faults := newWorktreeFaultSession(t)
			const name = "current"
			path := scriptedCreate(t, h, name)
			tc.setup(h, faults, path)

			args := map[string]any{"operation": "remove", "name": name}
			maps.Copy(args, tc.args)
			if _, err := h.exec(args); err == nil {
				t.Fatal("remove of the current lane succeeded")
			}
			h.requireCurrent(t, path, true)
			if tc.foreign {
				h.requireForeignLock(t, path, foreign)
			} else {
				h.requireOwnLock(t, path)
			}
			if _, err := worktree.ReadSidecar(h.metaDir(), name); err != nil {
				t.Fatalf("refused remove lost the sidecar: %v", err)
			}
		})
	}
}

// force_dirty is the consent that removes a lane with uncommitted changes, and a
// session standing in that lane is returned to its root.
func TestWorktreeRemove_ForceDirtyRemovesDirtyCurrentLane(t *testing.T) {
	t.Parallel()
	h, faults := newWorktreeFaultSession(t)
	const name = "dirty-current"
	path := scriptedCreate(t, h, name)
	faults.dirty[path] = "?? uncommitted.txt\n"

	out, err := h.exec(map[string]any{"operation": "remove", "name": name, "force_dirty": true, "delete_branch": true})
	if err != nil {
		t.Fatalf("forced dirty current removal: %v", err)
	}
	if out["branch_deleted"] != true || h.git.entry(path) != nil {
		t.Fatalf("forced dirty removal = %#v, entry=%#v", out, h.git.entry(path))
	}
	h.requireNoSidecar(t, name)
	h.requireAtRoot(t)
}

// force does not replace a missing record: a worktree without one is not
// evener's to remove.
func TestWorktreeRemove_ForceKeepsLaneWithoutSidecar(t *testing.T) {
	t.Parallel()
	h, _ := newWorktreeFaultSession(t)
	const name = "sidecar-less"
	path := h.createExitedLane(t, name)
	if err := worktree.DeleteSidecar(h.metaDir(), name); err != nil {
		t.Fatalf("delete sidecar fixture: %v", err)
	}

	out, err := h.exec(map[string]any{"operation": "remove", "name": name, "force": true, "delete_branch": true})
	if err == nil {
		t.Fatalf("forced sidecar-less removal = %#v, want a refusal", out)
	}
	if h.git.entry(path) == nil {
		t.Fatal("refused removal took the lane")
	}
	if _, exists := h.git.branches[name]; !exists {
		t.Fatalf("refused removal deleted branch %q", name)
	}
}

// A merge check that cannot answer never counts as merged: the branch and its
// sidecar survive the failed remove.
func TestWorktreeRemove_MergeCheckFailureKeepsBranchAndSidecar(t *testing.T) {
	t.Parallel()
	h, faults := newWorktreeFaultSession(t)
	const name = "merge-error"
	path := h.createExitedLane(t, name)
	h.git.entry(path).head = "tip-merge-error"
	h.git.branches[name] = "tip-merge-error"
	faults.mergeMode = worktreeFaultMergeError

	if _, err := h.exec(map[string]any{"operation": "remove", "name": name, "delete_branch": true}); err == nil {
		t.Fatal("remove accepted a merge check failure")
	}
	if got := h.git.branches[name]; got != "tip-merge-error" {
		t.Fatalf("merge check failure changed branch %q to %q", name, got)
	}
	if _, err := worktree.ReadSidecar(h.metaDir(), name); err != nil {
		t.Fatalf("merge check failure lost the sidecar: %v", err)
	}
}

// A remove whose sidecar bookkeeping fails reports the failure rather than
// claiming the lane cleanly removed.
func TestWorktreeRemove_SidecarBookkeepingFailureIsAnError(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		deleteBranch bool
		seams        worktreeTestSeams
	}{
		{"marking the sidecar removed", false, worktreeTestSeams{updateSidecar: func(string, string, func(*worktree.Sidecar)) error {
			return errors.New("scripted update failure")
		}}},
		{"deleting the sidecar", true, worktreeTestSeams{deleteSidecar: func(string, string) error {
			return errors.New("scripted delete failure")
		}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, _ := newWorktreeFaultSession(t)
			const name = "bookkeeping"
			h.createExitedLane(t, name)
			installWorktreeSeams(t, h.s, tc.seams)

			if _, err := h.s.worktreeRemove(context.Background(), name, false, false, tc.deleteBranch); err == nil {
				t.Fatal("remove accepted a sidecar bookkeeping failure")
			}
		})
	}
}

// force is the consent that deletes a branch the merge gate would keep; without
// it the branch of an unmerged lane survives the remove.
func TestWorktreeRemove_ForceDeletesUnmergedBranch(t *testing.T) {
	t.Parallel()
	h, faults := newWorktreeFaultSession(t)
	faults.mergeMode = worktreeFaultUnmerged

	kept := h.createExitedLane(t, "unmerged")
	h.git.entry(kept).head = "tip-unmerged"
	h.git.branches["unmerged"] = "tip-unmerged"
	out, err := h.exec(map[string]any{"operation": "remove", "name": "unmerged", "delete_branch": true})
	if err != nil {
		t.Fatalf("unmerged removal: %v", err)
	}
	if out["branch_deleted"] != false {
		t.Fatalf("unmerged branch disposition = %#v, want kept", out)
	}
	if _, ok := h.git.branches["unmerged"]; !ok {
		t.Fatal("unmerged branch was deleted without force")
	}

	forced := h.createExitedLane(t, "forced")
	h.git.entry(forced).head = "tip-forced"
	h.git.branches["forced"] = "tip-forced"
	out, err = h.exec(map[string]any{"operation": "remove", "name": "forced", "force": true, "delete_branch": true})
	if err != nil || out["branch_deleted"] != true {
		t.Fatalf("forced branch deletion = (%#v, %v)", out, err)
	}
	if _, ok := h.git.branches["forced"]; ok {
		t.Fatal("forced removal kept the branch")
	}
	h.requireNoSidecar(t, "forced")
}

// A subagent whose session has no environment is never reported as live work.
func TestWorktreeLiveWorkUnder_IgnoresSubagentWithoutEnvironment(t *testing.T) {
	t.Parallel()
	h, _ := newWorktreeFaultSession(t)
	child := &Session{id: "no-environment-child"}
	h.s.subagents.track(&subagent{id: child.id, sess: child})
	t.Cleanup(func() { h.s.subagents.remove(child.id) })

	if live := h.s.liveWorkUnder(h.root); len(live) != 0 {
		t.Fatalf("live work = %v, want none", live)
	}
}

func removalCandidate(t *testing.T) (*scriptedLaneRepo, string) {
	t.Helper()
	sr := newScriptedLaneRepo(t)
	path := sr.addManagedLane(t, "lane")
	return sr, path
}

// When more than one remove guard would refuse, the earlier one wins and the
// later ones are never consulted: the lock check precedes the live-work scan,
// which precedes provenance, which precedes the dirtiness probe. A refusal
// leaves the lane in place.

func TestWorktreeRemove_ForeignLockIsRefusedBeforeLiveWorkIsScanned(t *testing.T) {
	t.Parallel()
	sr, path := removalCandidate(t)
	r := sr.wt()
	sr.setLaneLock(t, path, worktree.FormatSessionMarker("01FOREIGNSESSIONID0000004"))

	var scans atomic.Int32
	r.s.worktreeLiveWorkStub = func(string) []string {
		scans.Add(1)
		return []string{"job_abc123 (shell, running)"}
	}

	if _, err := r.removeOp(t, map[string]any{"name": "lane"}); err == nil {
		t.Fatal("remove of a foreign-locked, busy lane was not refused")
	}
	if got := scans.Load(); got != 0 {
		t.Errorf("live-work scan ran %d times after the lock already refused", got)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("lane removed despite the refusal: %v", err)
	}
}

func TestWorktreeRemove_LiveWorkIsRefusedBeforeTheDirtinessProbe(t *testing.T) {
	t.Parallel()
	sr, path := removalCandidate(t)
	r := sr.wt()
	r.s.worktreeLiveWorkStub = func(p string) []string {
		if p == filepath.Clean(path) {
			return []string{"job_abc123 (shell, running)"}
		}
		return nil
	}

	if _, err := r.removeOp(t, map[string]any{"name": "lane"}); err == nil {
		t.Fatal("remove of a lane with live work was not refused")
	}
	if sr.sawGitCommand("-C", path, "status") {
		t.Error("dirtiness probe ran after the live-work guard already refused")
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("lane removed despite the refusal: %v", err)
	}
}

func TestWorktreeRemove_MissingProvenanceIsRefusedBeforeTheDirtinessProbe(t *testing.T) {
	t.Parallel()
	sr, path := removalCandidate(t)
	r := sr.wt()
	metaDir := r.metaDir(t, r.canonicalMain(t))
	if err := r.s.deleteWorktreeSidecar(metaDir, "lane"); err != nil {
		t.Fatalf("delete sidecar: %v", err)
	}

	if _, err := r.removeOp(t, map[string]any{"name": "lane"}); err == nil {
		t.Fatal("remove of a lane with no sidecar was not refused without force")
	}
	if sr.sawGitCommand("-C", path, "status") {
		t.Error("dirtiness probe ran after the provenance guard already refused")
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("lane removed despite the refusal: %v", err)
	}
}

// The negative assertions above are only meaningful if a remove that passes
// every guard does reach the dirtiness probe.
func TestWorktreeRemove_ACleanRemoveReachesTheDirtinessProbe(t *testing.T) {
	t.Parallel()
	sr, path := removalCandidate(t)

	if _, err := sr.wt().removeOp(t, map[string]any{"name": "lane"}); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if !sr.sawGitCommand("-C", path, "status") {
		t.Error("dirtiness probe was not recorded for a remove that passed every guard")
	}
}
