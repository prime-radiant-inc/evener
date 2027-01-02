package agent

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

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

// sweepEntries extracts "removed" or "skipped" from a prune result.
func sweepEntries(t *testing.T, out map[string]any, key string) []map[string]any {
	t.Helper()
	raw, ok := out[key].([]map[string]any)
	if !ok {
		t.Fatalf("%s is %T, want []map[string]any", key, out[key])
	}
	return raw
}

// findSweepEntry locates a sweep-report entry by name across removed/skipped
// lists, returning nil when absent.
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

// TestWorktreeSweep_NotInGitRepo covers worktreeSweep's own "not in a git
// repository" guard.
func TestWorktreeSweep_NotInGitRepo(t *testing.T) {
	t.Parallel()
	dir := t.TempDir() // not a git repo at all
	s := newSession(t, withDir(dir))
	_, err := s.worktreeRuntime().Sweep(context.Background(), 0, s.worktree.Seams.BeforeStrandedMarkerRelease)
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

// TestWorktreeSweep_ListErrorPropagatesWhenGitUnavailable covers
// error-propagation from worktreeSweep's own first `worktree list --porcelain`
// call: with every git call failing, that listing fails and worktreeSweep must
// surface it rather than continuing to collect registered lanes.
func TestWorktreeSweep_ListErrorPropagatesWhenGitUnavailable(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	failAllWorktreeGit(r.s)

	_, err := r.sweepOp(t)
	if !errors.Is(err, errWorktreeGitUnavailable) {
		t.Fatalf("prune with git unavailable for sweep 1: err = %v, want the git-unavailable error", err)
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

	entry, ok := worktree.RegistryEntry(r.mainRoot, path)
	if !ok {
		t.Fatalf("no registry entry for %s", path)
	}
	gitFailOnArgsRepoShim(t, r.mainRoot, "--git-dir="+entry, "--work-tree="+path, "rev-parse", "HEAD")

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

	run, control, done, err := r.s.worktreeRuntime().ControlRun(context.Background(), r.mainRoot)
	if err != nil {
		t.Fatalf("worktreeControlRun: %v", err)
	}
	defer done()
	if _, err := r.s.worktreeRuntime().CollectLane(run, control, metaDir, id, id, path, true, r.s.residueSweepPolicy()); err != nil {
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

	run, control, done, err := r.s.worktreeRuntime().ControlRun(context.Background(), r.mainRoot)
	if err != nil {
		t.Fatalf("worktreeControlRun: %v", err)
	}
	defer done()
	if _, err := r.s.worktreeRuntime().CollectLane(run, control, metaDir, id, id, path, true, r.s.residueSweepPolicy()); err == nil {
		t.Fatal("collectLane returned nil after a failed branch probe; want the deleting-branch error")
	}
	if _, scErr := worktree.ReadSidecar(metaDir, id); scErr != nil {
		t.Errorf("sidecar deleted off a failed branch probe: %v", scErr)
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
				r.s.worktree.Seams.LiveWorkStub = func(p string) []string {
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
				r.s.worktree.Seams.LiveWorkStub = nil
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

// REAL git (see docs/developing-evener/testing.md): the reporting contract of
// issue #5471's fallback. A managed lane locked by a delegate marker whose
// owner session tree is NOT this session is still never collected by `sweep`
// — but its skip entry now carries the owner-liveness verdict, so a session
// facing a pile of locked delegate lanes can tell the dead-looking owners
// (the issue's 58 trees, ~6.7 GB) from live ones before applying the
// documented manual unlock recipe. Nothing here may change collection: every
// lane below stays skipped, locked and on disk whatever the verdict says.

// lockLaneWithDelegateMarker creates a managed lane and locks it with a
// foreign delegate marker (evener:dlg:<dlg>:<owner>), the lock shape a
// delegate's isolation lane carries.
func lockLaneWithDelegateMarker(t *testing.T, r *wtRepo, lane, dlgID, ownerSID string) string {
	t.Helper()
	path := r.addManagedWorktreeFixture(t, lane)
	wtGit(t, r.mainRoot, "worktree", "lock", "--reason", worktree.FormatDelegateMarker(dlgID, ownerSID), path)
	return path
}

// hermeticRendezvous points the session's rendezvous seam at an empty temp
// directory, so the owner-liveness probe reads no platform state.
func hermeticRendezvous(t *testing.T, r *wtRepo) string {
	t.Helper()
	dir := t.TempDir()
	r.s.mu.Lock()
	r.s.worktree.Seams.RendezvousDir = dir
	r.s.mu.Unlock()
	return dir
}

// seedOwnerRootSession writes the owner tree's root session meta: the walk
// from a delegate marker's session id stops at a non-subagent meta.
func seedOwnerRootSession(t *testing.T, stateDir, sid string) {
	t.Helper()
	if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{ID: sid}); err != nil {
		t.Fatalf("seed owner root meta: %v", err)
	}
}

// requireSessionLivelock skips where the lock is not applied, and fails where
// it is: linux and darwin are session_livelock_unix.go's arm, so the verdicts
// below read livelock evidence there and a failed acquisition or inspection is
// a regression, not a reason to skip.
func requireSessionLivelock(t *testing.T) {
	t.Helper()
	switch runtime.GOOS {
	case "linux", "darwin":
	default:
		t.Skip("session livelock is unavailable on this platform")
	}
	dir := t.TempDir()
	release, applied, err := schema.AcquireSessionLivelock(dir, "probe")
	if err != nil || !applied {
		t.Fatalf("acquire a livelock on %s: applied=%v err=%v", runtime.GOOS, applied, err)
	}
	defer release()
	if held, exists, err := schema.SessionLivelockHeld(dir, "probe"); err != nil || !held || !exists {
		t.Fatalf("a livelock this test just acquired reads held=%v exists=%v err=%v", held, exists, err)
	}
}

// requireLaneReportedSkippedAndKept asserts the reporting contract's
// invariant: the lane is in prune's skipped list with exactly the want reason,
// absent from removed, and its worktree is still on disk.
func requireLaneReportedSkippedAndKept(t *testing.T, r *wtRepo, lane, path, wantReason string) {
	t.Helper()
	out, err := r.sweepOp(t)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	skipped := sweepEntries(t, out, "skipped")
	e := findSweepEntry(t, skipped, lane)
	if e == nil {
		t.Fatalf("%s not in skipped: %+v", lane, skipped)
	}
	if e["reason"] != wantReason {
		t.Errorf("%s reason = %v, want %q", lane, e["reason"], wantReason)
	}
	if collected := findSweepEntry(t, sweepEntries(t, out, "removed"), lane); collected != nil {
		t.Errorf("%s collected by prune on an owner verdict: %+v", lane, collected)
	}
	if _, statErr := os.Stat(filepath.Join(path, ".git")); statErr != nil {
		t.Errorf("%s worktree removed by prune: %v", lane, statErr)
	}
}

func newSweepOwner(t *testing.T) (*wtRepo, string) {
	t.Helper()
	requireSessionLivelock(t)
	r := newWorktreeRepo(t)
	hermeticRendezvous(t, r)
	owner := identifier.MustNewSessionID()
	seedOwnerRootSession(t, r.stateDir, owner)
	return r, owner
}

// TestWorktreeSweepReportsDeadLookingDelegateLaneOwner: the issue's shape —
// an owner root whose process is long gone. Its livelock file exists but the
// flock is free (the OS released it at process death), and no rendezvous
// entry names a live pid, so the skip reason carries owner-dead-looking
// instead of a bare locked marker the model cannot act on. The lane is NOT
// collected: the verdict is reporting, and acting on it is the documented
// manual recipe's job.
func TestWorktreeSweepReportsDeadLookingDelegateLaneOwner(t *testing.T) {
	t.Parallel()
	r, owner := newSweepOwner(t)
	// Present-but-free: the file without the flock.
	if err := os.MkdirAll(schema.SessionsDir(r.stateDir), 0o755); err != nil {
		t.Fatalf("mkdir sessions dir: %v", err)
	}
	if err := os.WriteFile(schema.SessionLivelockPath(r.stateDir, owner), nil, 0o600); err != nil {
		t.Fatalf("seed free livelock: %v", err)
	}

	marker := worktree.FormatDelegateMarker("dlg_reportdead01", owner)
	path := lockLaneWithDelegateMarker(t, r, "dead-owner-lane", "dlg_reportdead01", owner)
	requireLaneReportedSkippedAndKept(t, r, "dead-owner-lane", path, "locked ("+marker+"); owner-dead-looking")
}

// TestWorktreeSweepReportsLiveDelegateLaneOwner: the preservation side — a
// held livelock is a live owner process, and the verdict says so. The lane is
// still not collected.
func TestWorktreeSweepReportsLiveDelegateLaneOwner(t *testing.T) {
	t.Parallel()
	r, owner := newSweepOwner(t)
	release, applied, err := schema.AcquireSessionLivelock(r.stateDir, owner)
	if err != nil || !applied || release == nil {
		t.Fatalf("hold owner livelock: applied=%t err=%v", applied, err)
	}
	defer release()

	marker := worktree.FormatDelegateMarker("dlg_reportlive01", owner)
	path := lockLaneWithDelegateMarker(t, r, "live-owner-lane", "dlg_reportlive01", owner)
	requireLaneReportedSkippedAndKept(t, r, "live-owner-lane", path, "locked ("+marker+"); owner-live")
}

// TestWorktreeSweepReportsUnverifiableDelegateLaneOwner: a marker whose owner
// session has no resolvable meta (a tree this state directory never knew, or
// a record already gone) answers owner-unverifiable — doubt is reported as
// doubt, never as death. The lane is still not collected.
func TestWorktreeSweepReportsUnverifiableDelegateLaneOwner(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	hermeticRendezvous(t, r)
	missingOwner := identifier.MustNewSessionID() // no meta, no livelock

	marker := worktree.FormatDelegateMarker("dlg_reportunver01", missingOwner)
	path := lockLaneWithDelegateMarker(t, r, "unverifiable-owner-lane", "dlg_reportunver01", missingOwner)
	requireLaneReportedSkippedAndKept(t, r, "unverifiable-owner-lane", path, "locked ("+marker+"); owner-unverifiable")
}

// TestLaneResidueSweepSkipsOwnerLivenessProbes: the automatic residue sweeps
// (startup and close, runLaneResidueSweep) discard every skip reason they
// build, so the owner-liveness verdict annotation there is pure cost — a
// rendezvous scan plus a session-meta walk per locked delegate lane, on every
// sweep, including during budgeted close. The verdict is the model-facing
// prune's reporting contract (issue #5471), so the gate is the policy: the
// residue policy leaves reclaimStrandedOwnMarker (the model-facing-only
// field) unset. Under the residue policy the built skip reason must stay the
// bare locked marker — no probe — while the model-facing sweep on the very
// same lane still reports the verdict. The lane is collected by neither.
func TestLaneResidueSweepSkipsOwnerLivenessProbes(t *testing.T) {
	t.Parallel()
	r, owner := newSweepOwner(t)
	// Present-but-free livelock: dead-looking evidence a probe would report.
	if err := os.MkdirAll(schema.SessionsDir(r.stateDir), 0o755); err != nil {
		t.Fatalf("mkdir sessions dir: %v", err)
	}
	if err := os.WriteFile(schema.SessionLivelockPath(r.stateDir, owner), nil, 0o600); err != nil {
		t.Fatalf("seed free livelock: %v", err)
	}

	marker := worktree.FormatDelegateMarker("dlg_sweepskip01", owner)
	path := lockLaneWithDelegateMarker(t, r, "sweep-skipped-lane", "dlg_sweepskip01", owner)

	// The residue sweep's own call: the same snapshot, runner, listing, metaDir
	// and policy runLaneResidueSweep passes collectRegisteredLanes.
	st := r.s.worktreeRuntime().ResolveState(false)
	if st.Env == nil || st.MainRepoRoot == "" || st.RecordsRoot == "" {
		t.Fatalf("worktree state snapshot unusable: %+v", st)
	}
	run, control, done, err := r.s.worktreeRuntime().ControlRun(t.Context(), st.MainRepoRoot)
	if err != nil {
		t.Fatalf("control run: %v", err)
	}
	defer done()
	owned := worktree.ReadIndex(run, st.RecordsRoot, st.Project, r.s.cfg.WorktreeDir)
	out, err := run("worktree", "list", "--porcelain")
	if err != nil {
		t.Fatalf("list worktrees: %v", err)
	}
	managed := owned.Entries(worktree.ParsePorcelain(out))
	removed, skipped, _ := r.s.worktreeRuntime().CollectRegisteredLanes(t.Context(), run, control, managed, owned.MetaDir, r.s.residueSweepPolicy(), r.s.worktree.Seams.BeforeStrandedMarkerRelease)

	var entry *WorktreeSweepEntry
	for i := range skipped {
		if skipped[i].Name == "sweep-skipped-lane" {
			entry = &skipped[i]
		}
	}
	if entry == nil {
		t.Fatalf("sweep-skipped-lane not skipped by the residue policy: %+v", skipped)
	}
	if entry.Reason != "locked ("+marker+")" {
		t.Errorf("residue sweep reason = %q, want the bare %q: the owner-liveness probe must not run under the residue policy", entry.Reason, "locked ("+marker+")")
	}
	for _, e := range removed {
		if e.Name == "sweep-skipped-lane" {
			t.Errorf("residue sweep collected a locked lane: %+v", e)
		}
	}
	if _, statErr := os.Stat(filepath.Join(path, ".git")); statErr != nil {
		t.Errorf("sweep-skipped-lane worktree removed: %v", statErr)
	}

	// The model-facing sweep on the same lane still reports the verdict.
	requireLaneReportedSkippedAndKept(t, r, "sweep-skipped-lane", path, "locked ("+marker+"); owner-dead-looking")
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

			if _, err := h.s.worktreeRuntime().Sweep(context.Background(), 0, h.s.worktree.Seams.BeforeStrandedMarkerRelease); err == nil {
				t.Fatal("sweep accepted a failed sidecar delete")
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

// The registry record is the only trace of a detached HEAD once the lane folder
// is deleted, so `git worktree prune` must not drop it while it holds commits.
func TestSweep_RegistrySweepKeepsOnlyRecordOfDetachedCommits(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		commit bool
	}{
		{name: "unreferenced commits", commit: true},
		{name: "nothing to lose"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			lanePath := r.createExitedLane(t)
			wtGit(t, lanePath, "checkout", "--detach")
			if tc.commit {
				commitStableLaneChange(t, lanePath)
			}
			if err := os.RemoveAll(lanePath); err != nil {
				t.Fatal(err)
			}

			out, err := r.sweepOp(t)
			if err != nil {
				t.Fatalf("sweep: %v", err)
			}

			if got := out["registry_pruned"]; got != !tc.commit {
				t.Errorf("registry_pruned = %v, want %t", got, !tc.commit)
			}
		})
	}
}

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
		inner := worktree.NewGitRunner(context.WithoutCancel(ctx), env)
		return func(args ...string) (string, error) {
			out, err := inner(args...)
			if len(args) > 1 && args[0] == "worktree" && args[1] == "list" {
				cancel()
			}
			return out, err
		}
	}

	if _, err := r.s.worktreeRuntime().Sweep(ctx, 0, r.s.worktree.Seams.BeforeStrandedMarkerRelease); err != nil {
		t.Fatalf("prune: %v", err)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Fatalf("lane collected after the request was cancelled: %v", statErr)
	}
}

// These cover P3 automatic residue collection (auto-delegate-lane-disposal spec
// §P3): the no-model-in-the-loop sweep that reclaims other sessions'
// cleanly-closed, unlocked, D0-auto-collectible delegate lanes.
//
// This file is MIXED across the two lane harnesses; see docs/developing-evener/testing.md for the
// rule. Most tests' subject is evener's own sweep DECISION — which skip rung fires
// (locked, in-grace, not-a-delegate), which arm collects, what it wrote to its
// stable controller, how the budget and the open timer gate the pass — so they run on
// the scripted git boundary (scriptedLaneRepo), where a lane is collectible via
// the Unchanged arm (tip == recorded base) and the per-lane git failures the
// sweep reacts to are injected at the boundary. These four stay on real git
// (wtRepo) because their subject IS git's own behavior:
//
//   - TestP3Sweep_CollectsUnlockedMergedForeignLanePastGrace — a real ff-merge
//     ancestry verdict over real commits
//   - TestP3Sweep_CherryOnlyMergedNeverCollected — real patch-equivalence
//     divergence, which only real `git cherry` and a real ancestry answer express
//   - TestP3Sweep_TwoConcurrentPassesCollectOnce — two passes racing the real
//     registry, serialized by git's own index locking
//   - TestP3CloseResidue_JoinsInFlightOpenPass — concurrent open+close git ops on
//     one real repository

// unlockLane releases a lane's evener:dlg lock directly with git, simulating the
// foreign session's close-time unlock that leaves the lane as P3 residue.
func (r *wtRepo) unlockLane(t *testing.T, path string) {
	t.Helper()
	wtGit(t, r.mainRoot, "worktree", "unlock", path)
}

// seedForeignUnlockedLane creates a delegate lane whose job record this session
// does NOT own (createDelegateWorktree records no job), then unlocks it — the
// shape a foreign session leaves behind at its clean close. Returns the delegate
// id, path, and recorded base SHA.
func (r *wtRepo) seedForeignUnlockedLane(t *testing.T) (delegateID, lanePath, baseSHA string) {
	return r.seedForeignUnlockedLaneOnBranch(t, "")
}

// seedForeignUnlockedLaneOnBranch is seedForeignUnlockedLane with the lane cut
// on branch ("" means the delegate id), for the divergent-branch residue-sweep
// canary.
func (r *wtRepo) seedForeignUnlockedLaneOnBranch(t *testing.T, branch string) (delegateID, lanePath, baseSHA string) {
	t.Helper()
	delegateID = r.s.delegateController.newDelegateID()
	path, _, base, _, _, err := r.s.createDelegateWorktree(context.Background(), delegateID, branch)
	if err != nil {
		t.Fatalf("createDelegateWorktree: %v", err)
	}
	r.unlockLane(t, path)
	return delegateID, path, base
}

// commitAndFastForwardMerge commits work in the lane, then fast-forwards main to
// the lane tip so the lane's commits are ancestry-reachable from refs/heads/main.
func (r *wtRepo) commitAndFastForwardMerge(t *testing.T, delegateID, lanePath string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(lanePath, "work.txt"), []byte("done\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	wtGit(t, lanePath, "add", "work.txt")
	wtGit(t, lanePath, "commit", "-m", "lane work")
	wtGit(t, r.mainRoot, "merge", "--ff-only", delegateID)
}

func (r *wtRepo) ageBeyondGrace(t *testing.T, delegateID string) {
	t.Helper()
	ageSidecar(t, r.metaDir(t, r.canonicalMain(t)), delegateID, laneGrace+time.Minute)
}

func (r *wtRepo) lanePresent(path string) bool {
	_, err := os.Stat(filepath.Join(path, ".git"))
	return err == nil
}

// TestP3Sweep_CollectsUnlockedMergedForeignLanePastGrace (spec test 21/22 core):
// an unlocked, ancestry-merged foreign delegate lane past grace is collected by
// the residue sweep (worktree + branch + sidecar gone).
//
// REAL git: the collectibility verdict is a real ancestry answer over a real
// ff-merge.
func TestP3Sweep_CollectsUnlockedMergedForeignLanePastGrace(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, path, _ := r.seedForeignUnlockedLane(t)
	r.commitAndFastForwardMerge(t, id, path)
	r.ageBeyondGrace(t, id)

	r.s.worktreeRuntime().RunLaneResidueSweep(context.Background(), r.s.residueSweepPolicy(), r.s.worktree.Seams.BeforeStrandedMarkerRelease)

	if r.lanePresent(path) {
		t.Error("merged unlocked foreign lane past grace was not collected")
	}
	if r.branchExists(t, id) {
		t.Error("lane branch survived residue collection")
	}
	if _, err := worktree.ReadSidecar(r.metaDir(t, r.canonicalMain(t)), id); err == nil {
		t.Error("lane sidecar survived residue collection")
	}
}

// TestP3Sweep_UnchangedForeignLaneCollected: an unlocked, never-advanced
// (tip==base) foreign lane past grace is collectible via the Unchanged arm.
func TestP3Sweep_UnchangedForeignLaneCollected(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t)
	id, path := r.seedForeignUnlockedLane(t)
	r.ageBeyondGrace(t, id, path)

	r.s.worktreeRuntime().RunLaneResidueSweep(context.Background(), r.s.residueSweepPolicy(), r.s.worktree.Seams.BeforeStrandedMarkerRelease)

	if r.lanePresent(path) {
		t.Error("unchanged unlocked foreign lane past grace was not collected")
	}
}

// TestP3Sweep_WithinGraceSkipped (spec test 27 grace arm): a fresh sidecar
// (within laneGrace) is left untouched, however collectible otherwise.
func TestP3Sweep_WithinGraceSkipped(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t)
	id, path := r.seedForeignUnlockedLane(t)
	// Unlocked and unchanged, so collectible on every rung BUT grace. No
	// ageBeyondGrace: the sidecar mtime is fresh (< laneGrace).

	r.s.worktreeRuntime().RunLaneResidueSweep(context.Background(), r.s.residueSweepPolicy(), r.s.worktree.Seams.BeforeStrandedMarkerRelease)

	if !r.lanePresent(path) {
		t.Error("within-grace lane was collected; grace must protect the hand-off window")
	}
	if !r.branchExists(t, id) {
		t.Error("within-grace lane branch deleted")
	}
}

// TestP3Sweep_LockedLaneSkipped (spec test 27): a locked lane (a still-live or
// crashed session's lock) is never collected by P3.
func TestP3Sweep_LockedLaneSkipped(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t)
	id, path := r.seedForeignUnlockedLane(t)
	r.ageBeyondGrace(t, id, path)
	// Re-lock it (foreign occupancy) — P3 collects UNLOCKED lanes only.
	r.setLaneLock(t, path, "evener:sess:other")

	r.s.worktreeRuntime().RunLaneResidueSweep(context.Background(), r.s.residueSweepPolicy(), r.s.worktree.Seams.BeforeStrandedMarkerRelease)

	if !r.lanePresent(path) {
		t.Error("locked lane was collected; P3 must skip any locked lane")
	}
}

// TestP3Sweep_CherryOnlyMergedNeverCollected (spec test 22): a lane
// patch-equivalent to main but NOT an ancestor of it is never collected by P3.
//
// REAL git: the whole point is the gap between real patch-equivalence and real
// ancestry over a real cherry-pick, which no model of git can express.
func TestP3Sweep_CherryOnlyMergedNeverCollected(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, path, _ := r.seedForeignUnlockedLane(t)

	if err := os.WriteFile(filepath.Join(path, "work.txt"), []byte("patch\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	wtGit(t, path, "add", "work.txt")
	wtGit(t, path, "commit", "-m", "lane work")
	laneTip := strings.TrimSpace(wtGit(t, path, "rev-parse", "HEAD"))
	if err := os.WriteFile(filepath.Join(r.mainRoot, "other.txt"), []byte("other\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	wtGit(t, r.mainRoot, "add", "other.txt")
	wtGit(t, r.mainRoot, "commit", "-m", "diverge main")
	wtGit(t, r.mainRoot, "cherry-pick", laneTip)
	r.ageBeyondGrace(t, id)

	r.s.worktreeRuntime().RunLaneResidueSweep(context.Background(), r.s.residueSweepPolicy(), r.s.worktree.Seams.BeforeStrandedMarkerRelease)

	if !r.lanePresent(path) {
		t.Error("cherry-only-merged lane wrongly collected by P3")
	}
	if !r.branchExists(t, id) {
		t.Error("cherry-only-merged lane branch deleted; must stay resumable")
	}
}

// TestP3Sweep_ManagedNonDelegateUntouched (spec test 27): an unlocked, merged
// MANAGED (non-delegate) worktree carries no DelegateID and is never P3 residue.
func TestP3Sweep_ManagedNonDelegateUntouched(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t)
	path := r.addManagedLane(t, "managed-lane") // unchanged, unlocked, no DelegateID
	r.ageBeyondGrace(t, "managed-lane", path)

	r.s.worktreeRuntime().RunLaneResidueSweep(context.Background(), r.s.residueSweepPolicy(), r.s.worktree.Seams.BeforeStrandedMarkerRelease)

	if !r.lanePresent(path) {
		t.Error("managed non-delegate worktree collected by P3; delegate lanes only")
	}
}

// TestP3Sweep_OwnStableClosureForeignStateAbsent (spec test 25): a collected
// lane owned by this stable controller closes resumability; a foreign lane has
// no durable controller state.
func TestP3Sweep_OwnStableClosureForeignStateAbsent(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t)

	ownID, ownPath := r.seedIsolationLane(t) // records stable controller ownership
	r.unlockLane(t, ownPath)
	r.ageBeyondGrace(t, ownID, ownPath)

	foreignID, foreignPath := r.seedForeignUnlockedLane(t)
	r.ageBeyondGrace(t, foreignID, foreignPath)

	r.s.worktreeRuntime().RunLaneResidueSweep(context.Background(), r.s.residueSweepPolicy(), r.s.worktree.Seams.BeforeStrandedMarkerRelease)

	if r.lanePresent(ownPath) {
		t.Error("own unlocked unchanged lane past grace not collected")
	}
	if !r.stableDisposalClosurePresent(t, ownID) {
		t.Error("own stable resumability not closed after collection")
	}
	if r.lanePresent(foreignPath) {
		t.Error("foreign lane not collected")
	}
	r.s.delegateController.mu.Lock()
	_, foreignKnown := r.s.delegateController.durable[foreignID]
	r.s.delegateController.mu.Unlock()
	if foreignKnown {
		t.Error("foreign lane acquired durable stable-controller state")
	}
}

// TestP3Sweep_OrphanBranchAndSidecarReclaimed (spec test 28): a delegate branch
// + sidecar with no registered worktree (a crash between remove and branch -D)
// is reclaimed by the sweep-2 arm.
func TestP3Sweep_OrphanBranchAndSidecarReclaimed(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t)
	id, path := r.seedForeignUnlockedLane(t)
	// Remove the worktree WITHOUT deleting the branch or sidecar — the orphan
	// shape a crash strands.
	metaDir := laneMetaDir(t, r.s, id, path)
	r.ageBeyondGrace(t, id, path)
	r.removeLane(t, path)

	r.s.worktreeRuntime().RunLaneResidueSweep(context.Background(), r.s.residueSweepPolicy(), r.s.worktree.Seams.BeforeStrandedMarkerRelease)

	if r.branchExists(t, id) {
		t.Error("orphan branch not reclaimed by the sweep-2 arm")
	}
	if _, err := worktree.ReadSidecar(metaDir, id); err == nil {
		t.Error("orphan sidecar not reclaimed by the sweep-2 arm")
	}
}

// TestP3Sweep_OverBudgetSkipsAndReports (spec test 23): a cancelled (expired)
// budget leaves the collectible lane untouched and reports the budget hit.
func TestP3Sweep_OverBudgetSkipsAndReports(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t)
	id, path := r.seedForeignUnlockedLane(t)
	r.ageBeyondGrace(t, id, path)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // budget already spent

	budgetHit := r.s.worktreeRuntime().RunLaneResidueSweep(ctx, r.s.residueSweepPolicy(), r.s.worktree.Seams.BeforeStrandedMarkerRelease)

	if !budgetHit {
		t.Error("expired-budget sweep did not report a budget hit")
	}
	if !r.lanePresent(path) {
		t.Error("expired-budget sweep collected a lane; every lane past the deadline must be skipped")
	}
}

// TestP3CloseResidue_OverBudgetWarns (spec test 23): the close pass emits exactly
// one warning when the shared budget is already spent.
func TestP3CloseResidue_OverBudgetWarns(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t)
	id, path := r.seedForeignUnlockedLane(t)
	r.ageBeyondGrace(t, id, path)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	r.s.disposeLaneResidueAtClose(ctx)

	warnings := drainBufferedWarnings(r.s)
	budgetWarns := 0
	for _, w := range warnings {
		if strings.Contains(w, "close budget exhausted") {
			budgetWarns++
		}
	}
	if budgetWarns != 1 {
		t.Errorf("over-budget close pass emitted %d budget warnings, want exactly 1 (%v)", budgetWarns, warnings)
	}
	if !r.lanePresent(path) {
		t.Error("over-budget close pass collected a lane")
	}
}

// drainBufferedWarnings non-blockingly reads every buffered event and returns the
// warning messages.
func drainBufferedWarnings(s *Session) []string {
	var msgs []string
	for {
		select {
		case ev := <-s.Events():
			if ev.Kind == events.EventWarning {
				if wd, ok := ev.Data.(events.WarningData); ok {
					msgs = append(msgs, wd.Message)
				}
			}
		default:
			return msgs
		}
	}
}

// TestP3Sweep_TwoConcurrentPassesCollectOnce (spec test 29): two passes racing on
// one repo collect each lane exactly once; the loser treats the git refusal /
// ENOENT as a skip and never escalates. Run under -race.
//
// REAL git: the race the test exists to exercise is two passes contending for
// one real registry, serialized by git's own index and ref locking.
func TestP3Sweep_TwoConcurrentPassesCollectOnce(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, path, _ := r.seedForeignUnlockedLane(t)
	r.commitAndFastForwardMerge(t, id, path)
	r.ageBeyondGrace(t, id)

	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			r.s.worktreeRuntime().RunLaneResidueSweep(context.Background(), r.s.residueSweepPolicy(), r.s.worktree.Seams.BeforeStrandedMarkerRelease)
		})
	}
	wg.Wait()

	if r.lanePresent(path) {
		t.Error("lane survived two concurrent passes")
	}
	if r.branchExists(t, id) {
		t.Error("lane branch survived two concurrent passes")
	}
}

// TestP3CollectLane_ConcurrentWinnerCompletesRemoval proves that a remove
// error means "lost race" rather than "lane survived" when another collector
// has already removed the worktree. The losing collector must finish the
// branch+sidecar cleanup instead of stranding residue.
func TestP3CollectLane_ConcurrentWinnerCompletesRemoval(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t)
	id, path := r.seedForeignUnlockedLane(t)

	// The remove lands and THEN reports failure, the shape a collector sees when
	// a concurrent winner removed the same worktree first.
	want := filepath.Clean(path)
	r.wrapRunner(func(next worktree.GitRunner, args []string) (string, error) {
		if len(args) >= 3 && args[0] == "worktree" && args[1] == "remove" && filepath.Clean(args[len(args)-1]) == want {
			if _, err := next(args...); err != nil {
				return "", err
			}
			return "", errors.New("scripted git: concurrent collector already removed worktree")
		}
		return next(args...)
	})

	run, control, done, err := r.s.worktreeRuntime().ControlRun(context.Background(), r.mainRoot)
	if err != nil {
		t.Fatalf("worktreeControlRun: %v", err)
	}
	defer done()
	metaDir := laneMetaDir(t, r.s, id, path)
	if _, err := r.s.worktreeRuntime().CollectLane(run, control, metaDir, id, id, path, true, r.s.residueSweepPolicy()); err != nil {
		t.Fatalf("collectLane after concurrent removal: %v", err)
	}

	if r.lanePresent(path) {
		t.Error("lane survived concurrent removal")
	}
	if r.branchExists(t, id) {
		t.Error("branch survived concurrent-winner cleanup")
	}
	if _, err := worktree.ReadSidecar(metaDir, id); err == nil {
		t.Error("sidecar survived concurrent-winner cleanup")
	}
}

// TestP3Sweep_Sweep2CollectsSweep1BranchFailure proves the remnant-cleanup
// contract behind concurrent P3 passes: if sweep 1 removes the worktree but
// loses its branch-delete race, sweep 2 must observe the now-orphaned
// branch+sidecar and finish collection in the same pass.
func TestP3Sweep_Sweep2CollectsSweep1BranchFailure(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t)
	id, path := r.seedForeignUnlockedLane(t)
	metaDir := laneMetaDir(t, r.s, id, path)
	r.ageBeyondGrace(t, id, path)

	// Sweep 1's branch delete loses its race exactly once, stranding the orphan
	// branch + sidecar sweep 2 must then reclaim.
	failedOnce := false
	r.wrapRunner(func(next worktree.GitRunner, args []string) (string, error) {
		if !failedOnce && len(args) == 3 && args[0] == "branch" && args[1] == "-D" && args[2] == id {
			failedOnce = true
			return "", errors.New("scripted git: forced one-shot branch failure")
		}
		return next(args...)
	})

	r.s.worktreeRuntime().RunLaneResidueSweep(context.Background(), r.s.residueSweepPolicy(), r.s.worktree.Seams.BeforeStrandedMarkerRelease)

	if r.lanePresent(path) {
		t.Error("lane survived one-shot branch-delete failure")
	}
	if r.branchExists(t, id) {
		t.Error("sweep 2 did not collect sweep 1's orphaned branch")
	}
	if _, err := worktree.ReadSidecar(metaDir, id); err == nil {
		t.Error("sweep 2 did not collect sweep 1's orphaned sidecar")
	}
}

// TestP3Timer_FiresAtDelayCollectsResidue (spec test 21): nothing before the
// delay; the open-pass timer collects at open+laneSweepDelay.
func TestP3Timer_FiresAtDelayCollectsResidue(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	r := newScriptedLaneRepoWithClock(t, clk)
	id, path := r.seedForeignUnlockedLane(t)
	r.ageBeyondGrace(t, id, path)
	// The timer's pass drives the boundary from its own goroutine while this test
	// polls the registry; both go through one mutex.
	obs := r.serializeGitAccess()

	clk.Advance(laneSweepDelay - time.Second)
	if !obs.lanePresent(path) {
		t.Fatal("lane collected before the open-pass delay elapsed")
	}

	clk.Advance(2 * time.Second) // cross laneSweepDelay
	// The open-pass timer callback (fireOpenLaneResidueSweep) does register on
	// sweepWG, but the fake clock fires it via `go w.fn()` from inside
	// Advance -- there is no happens-before edge between that Add(1) and a
	// bare sweepWG.Wait() called from here, so a naive wait on sweepWG can
	// observe the counter still at zero and return before the pass even
	// starts (unlike Close(), which only joins sweepWG after taking the same
	// mutex the callback Adds under). Polling the actual side effect is the
	// only race-free signal available from a test in this package.
	testwait.Until(t, "open-pass timer collects the residue lane", func() bool {
		return !obs.lanePresent(path)
	})
}

// TestP3Timer_CancelledByStopDoesNotFire (spec test 21): a stopped timer never
// runs its sweep, even after virtual time passes the delay.
func TestP3Timer_CancelledByStopDoesNotFire(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	r := newScriptedLaneRepoWithClock(t, clk)
	id, path := r.seedForeignUnlockedLane(t)
	r.ageBeyondGrace(t, id, path)

	// A pass that (incorrectly) fires would drive the boundary from its own
	// goroutine while this test reads the registry; both go through one mutex.
	obs := r.serializeGitAccess()

	r.s.stopLaneResidueSweepTimer()
	clk.Advance(2 * laneSweepDelay)

	// AfterFunc dispatches via `go fn()`, so Advance returns before a wrongly-
	// fired callback runs. Drain waits for any dispatched AfterFunc goroutine to
	// finish — deterministically, with no wall-clock sleep — so a callback that
	// (incorrectly) fired has fully run its registry mutation before we assert the
	// lane is still present.
	clk.Drain()
	if !obs.lanePresent(path) {
		t.Error("stopped open-pass timer still collected the lane")
	}
}

// TestP3Timer_SubagentSessionNotArmed (spec test 27): subagent sessions never
// arm the P3 open pass.
func TestP3Timer_SubagentSessionNotArmed(t *testing.T) {
	t.Parallel()
	cfg := worktreeTestSessionConfig()
	cfg.spawn.parentSessionID = "parent-session"
	r := newScriptedLaneRepoWithConfig(t, cfg)

	r.s.mu.Lock()
	armed := r.s.laneSweepTimer != nil
	r.s.mu.Unlock()
	if armed {
		t.Error("subagent session armed the P3 open-pass timer")
	}
}

// TestP3CloseResidue_SubagentSessionNoOp: a subagent session's close runs no P3
// residue pass (leaves foreign residue for the top-level session's passes).
func TestP3CloseResidue_SubagentSessionNoOp(t *testing.T) {
	t.Parallel()
	cfg := worktreeTestSessionConfig()
	cfg.spawn.parentSessionID = "parent-session"
	r := newScriptedLaneRepoWithConfig(t, cfg)
	id, path := r.seedForeignUnlockedLane(t)
	r.ageBeyondGrace(t, id, path)

	r.s.disposeLaneResidueAtClose(context.Background())

	if !r.lanePresent(path) {
		t.Error("subagent session's close pass collected residue; P3 is top-level only")
	}
}

// TestP3CloseResidue_NonLocalEnvNoOp: a non-local exec env runs no P3 pass.
func TestP3CloseResidue_NonLocalEnvNoOp(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t)
	id, path := r.seedForeignUnlockedLane(t)
	r.ageBeyondGrace(t, id, path)
	// Swap in a non-local env: P3 must not run.
	r.s.env = &timeoutEnv{wd: r.mainRoot}

	r.s.disposeLaneResidueAtClose(context.Background())

	if !r.lanePresent(path) {
		t.Error("non-local env ran a P3 close pass")
	}
	// restore a local env so t.Cleanup Close() behaves
	r.s.env = execenv.NewLocalExecutionEnvironment(r.mainRoot)
}

// TestP3CloseResidue_JoinsInFlightOpenPass (spec test 24): a concurrent open pass
// and close residue pass on one session never race on the same lane's git ops and
// never panic. Run under -race.
//
// REAL git: the two passes' git operations must contend for one real repository,
// which is the contention the test exists to prove safe.
func TestP3CloseResidue_JoinsInFlightOpenPass(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, path, _ := r.seedForeignUnlockedLane(t)
	r.commitAndFastForwardMerge(t, id, path)
	r.ageBeyondGrace(t, id)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); r.s.fireOpenLaneResidueSweep() }()
	go func() { defer wg.Done(); r.s.disposeLaneResidueAtClose(context.Background()) }()
	wg.Wait()

	if r.lanePresent(path) {
		t.Error("lane survived concurrent open+close residue passes")
	}
}

// --- real sweep plumbing (not the stub) ---

// TestWorktreeSweep_Sweep1_SkipsLiveRealBackgroundShellJob mirrors
// TestWorktreeSweep_Sweep1_SkipsLiveViaStub but drives a real background
// shell job through the same liveWorkUnder scan remove uses, confirming
// sweep's call site (runtime_sweep.go's sweep 1) sees the real
// plumbing too, not just the stub seam.
func TestWorktreeSweep_Sweep1_SkipsLiveRealBackgroundShellJob(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t).wt()
	res, err := r.create(t, map[string]any{"name": "live-lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)

	env := r.s.currentEnv()
	se, ok := env.(execenv.StreamingExecutor)
	if !ok {
		t.Fatal("session env does not support streaming")
	}
	shellRes := runShell(context.Background(), r.s.jobManager, se, shelltool.Request{
		Command:    "sleep 30",
		Background: true,
		WorkingDir: env.WorkingDirectory(),
	})
	if shellRes.JobID == "" || !shellRes.RunningInBackground {
		t.Fatalf("shell result = %+v, want a running background job", shellRes)
	}
	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit: %v", err)
	}

	out, err := r.sweepOp(t)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	e := findSweepEntry(t, sweepEntries(t, out, "skipped"), "live-lane")
	if e == nil {
		t.Fatal("live-lane not reported skipped")
	}
	reason, _ := e["reason"].(string)
	if !strings.Contains(reason, shellRes.JobID) {
		t.Errorf("reason = %q, want it to surface the live job id", reason)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Errorf("live-work worktree removed by sweep: %v", statErr)
	}

	if _, err := r.s.jobManager.stop(shellRes.JobID); err != nil {
		t.Fatalf("stop: %v", err)
	}
	waitForShellDone(t, r.s.jobManager, shellRes.JobID)

	out2, err := r.sweepOp(t)
	if err != nil {
		t.Fatalf("sweep after the shell job stopped: %v", err)
	}
	if findSweepEntry(t, sweepEntries(t, out2, "removed"), "live-lane") == nil {
		t.Fatal("live-lane not collected once the live shell job stopped")
	}
}

// ---------------------------------------------------------------------------
// stableWorktreeDisposalReason constant
// ---------------------------------------------------------------------------

func TestStableWorktreeDisposalReason(t *testing.T) {
	t.Parallel()
	if stableWorktreeDisposalReason != "isolation_disposed" {
		t.Fatalf("stableWorktreeDisposalReason = %q", stableWorktreeDisposalReason)
	}
}

// ---------------------------------------------------------------------------
// subtreeWatchesTargeting with nil jobManager and no subagents
// ---------------------------------------------------------------------------

func TestSubtreeWatchesTargetingNoJobManager(t *testing.T) {
	t.Parallel()
	s := &Session{
		subagents: &subagentManager{},
	}
	// jobManager is nil, subagents is initialized but empty
	if s.subtreeWatchesTargeting("dlg_test", "") {
		t.Fatalf("expected false with no jobManager or subagents")
	}
}

// ---------------------------------------------------------------------------
// jobManager.watchesTargeting with no watches
// ---------------------------------------------------------------------------

func TestWatchesTargetingEmpty(t *testing.T) {
	t.Parallel()
	jm := &jobManager{}
	// Call watchesTargeting — it will lock jm.mu and iterate the empty watch registry
	if jm.watchesTargeting("dlg_test", "") {
		t.Fatalf("expected false with empty watches")
	}
}

// TestWorktreeDispose_CleansResidentPointerWhenCleanupKeepsLane covers the
// retry path after cleanup preserves late dirty residue: the first dispose
// tears the child down but keeps the lane, so it must clear the controller's
// exact runtime pointer or the retry sees an untracked resident runtime.
func TestWorktreeDispose_CleansResidentPointerWhenCleanupKeepsLane(t *testing.T) {
	r := newWorktreeRepo(t)
	delegateID, lanePath, _ := r.seedIsolationLane(t)
	_, childID := attachResidentUnlockChild(t, r, delegateID)
	r.s.worktree.Seams.DisposeBeforeRemove = func(path string) {
		_ = os.WriteFile(filepath.Join(path, "late-dirty.txt"), []byte("late\n"), 0o644)
	}

	if _, err := r.s.worktreeDispose(context.Background(), delegateID, worktree.DisposeOptions{}); err != nil {
		t.Fatalf("first dispose: %v", err)
	}
	if _, err := os.Stat(lanePath); err != nil {
		t.Fatalf("first dispose should keep the late-dirty lane: %v", err)
	}
	if r.s.subagents.get(childID) != nil {
		t.Fatal("first dispose left the torn-down child in the subagent registry")
	}
	c := r.s.delegateController
	c.mu.Lock()
	live := c.live[delegateID]
	untracked := live != nil && live.runtime != nil
	c.mu.Unlock()
	if untracked {
		t.Fatal("first dispose left the controller's resident runtime pointer in place")
	}

	if _, err := r.s.worktreeDispose(context.Background(), delegateID, worktree.DisposeOptions{ForceDirty: true}); err != nil {
		t.Fatalf("dispose retry after kept lane: %v", err)
	}
}

// ---------------------------------------------------------------------------
// isDelegateID + worktreeDispose validation (empty id)
// ---------------------------------------------------------------------------

func TestWorktreeDisposeEmptyID(t *testing.T) {
	t.Parallel()
	s := &Session{}
	// This will fail at beginDispose or earlier, depending on session state.
	// We can't easily call worktreeDispose without a valid Session, but
	// the validation for empty id happens before beginDispose.
	_, err := s.worktreeDispose(context.TODO(), "", worktree.DisposeOptions{})
	if err == nil {
		t.Fatalf("expected error for empty id")
	}
	if !strings.Contains(err.Error(), "id is required") {
		t.Fatalf("expected 'id is required' error, got %v", err)
	}
}

func TestWorktreeDisposeNonDelegateID(t *testing.T) {
	t.Parallel()
	s := &Session{}
	_, err := s.worktreeDispose(context.TODO(), "not_a_delegate_id", worktree.DisposeOptions{})
	if err == nil {
		t.Fatalf("expected error for non-delegate id")
	}
	if !strings.Contains(err.Error(), "not a delegate id") {
		t.Fatalf("expected 'not a delegate id' error, got %v", err)
	}
}

// The closing gate refuses the whole op before the controller is consulted.
func TestWorktreeDisposeRefusesOnClosingSession(t *testing.T) {
	t.Parallel()
	s := &Session{}
	s.closing = true
	_, err := s.worktreeDispose(context.TODO(), "dlg_valid", worktree.DisposeOptions{})
	if err == nil {
		t.Fatal("expected a refusal on a closing session")
	}
	if !strings.Contains(err.Error(), "session is closing") {
		t.Fatalf("expected closing refusal, got %v", err)
	}
}

// A refused admission must release the close-gate registration it took:
// Close() joins disposeWG before draining, so a registration leaked by a
// refusal would hang the session's teardown forever.
func TestWorktreeDisposeRefusedAdmissionReleasesCloseGate(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	if _, err := s.worktreeDispose(context.TODO(), "dlg_never_seeded", worktree.DisposeOptions{}); err == nil {
		t.Fatal("expected a refusal for an unseeded delegate id")
	}
	done := make(chan struct{})
	go func() {
		s.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("Close did not return after a refused admission; the close-gate registration leaked")
	}
}

func TestWorktreeDisposeWhitespaceID(t *testing.T) {
	t.Parallel()
	s := &Session{}
	// Whitespace-only id should be trimmed to empty
	_, err := s.worktreeDispose(context.TODO(), "   ", worktree.DisposeOptions{})
	if err == nil {
		t.Fatalf("expected error for whitespace id")
	}
	if !strings.Contains(err.Error(), "id is required") {
		t.Fatalf("expected 'id is required' after trim, got %v", err)
	}
}

func TestWorktreeDisposeValidDelegateID(t *testing.T) {
	t.Parallel()
	s := &Session{}
	// A valid delegate id passes the id check but fails at disposeDelegateLane
	// since delegateController is nil
	_, err := s.worktreeDispose(context.TODO(), "dlg_abc123", worktree.DisposeOptions{})
	if err == nil {
		t.Fatalf("expected error (session not initialized)")
	}
	// Should fail at delegateController nil check, not at id validation
	if strings.Contains(err.Error(), "id is required") || strings.Contains(err.Error(), "not a delegate id") {
		t.Fatalf("should not fail on id validation for valid delegate id: %v", err)
	}
	if !strings.Contains(err.Error(), "delegate controller is unavailable") {
		t.Fatalf("expected controller unavailable error, got %v", err)
	}
}

var _ = fmt.Sprintf

// TestWatchesTargeting_SendMatch covers the cfg.send.To == id branch (lines 422-424).
func TestWatchesTargeting_SendMatch(t *testing.T) {
	t.Parallel()
	jm := &jobManager{}
	jm.watches.Put(watchKey{Target: "job_1"}, &watchConfig{
		send: &watch.Send{To: "dlg_target"},
	})
	if !jm.watchesTargeting("dlg_target", "") {
		t.Fatal("expected true for send.To match")
	}
}

// TestWatchesTargeting_PendingMatch covers the cfg.pending match branch (lines 425-428).
func TestWatchesTargeting_PendingMatch(t *testing.T) {
	t.Parallel()
	jm := &jobManager{}
	jm.watches.Put(watchKey{Target: "job_1"}, &watchConfig{
		pending: map[jobstore.WatchSendKey]*jobstore.WatchSendState{
			{ResolvedSendTo: "dlg_target"}: {},
		},
	})
	if !jm.watchesTargeting("dlg_target", "") {
		t.Fatal("expected true for pending match")
	}
}

// TestWatchesTargeting_TerminalFlushMatch covers the terminalFlush match branch (lines 431-435).
func TestWatchesTargeting_TerminalFlushMatch(t *testing.T) {
	t.Parallel()
	cfg := &watchConfig{
		pending: map[jobstore.WatchSendKey]*jobstore.WatchSendState{
			{ResolvedSendTo: "dlg_target"}: {},
		},
	}
	jm := &jobManager{}
	jm.watches.MarkDetached(cfg)
	if !jm.watchesTargeting("dlg_target", "") {
		t.Fatal("expected true for terminalFlush match")
	}
}

// TestWatchesTargeting_ReceiverMatch covers the watchConfigMatchesReceiver
// branch (#695): a stable-receiver watch's send.To is the
// stableWatchReceiverTarget sentinel, never the delegate id, so only
// receiver-identity matching catches it.
func TestWatchesTargeting_ReceiverMatch(t *testing.T) {
	t.Parallel()
	jm := &jobManager{}
	jm.watches.Put(watchKey{Target: "job_1"}, &watchConfig{
		send:               &watch.Send{To: watch.StableReceiverTarget},
		receiverSessionID:  "child-session",
		receiverDelegateID: "dlg_target",
	})
	if !jm.watchesTargeting("dlg_target", "child-session") {
		t.Fatal("expected true for receiver-identity match despite sentinel send.To")
	}
}

// TestWatchesTargeting_ReceiverSessionMismatch covers watchConfigMatchesReceiver
// requiring BOTH receiverSessionID and receiverDelegateID: a delegate-id match
// alone, with the wrong session, must not count as targeting.
func TestWatchesTargeting_ReceiverSessionMismatch(t *testing.T) {
	t.Parallel()
	jm := &jobManager{}
	jm.watches.Put(watchKey{Target: "job_1"}, &watchConfig{
		send:               &watch.Send{To: watch.StableReceiverTarget},
		receiverSessionID:  "other-session",
		receiverDelegateID: "dlg_target",
	})
	if jm.watchesTargeting("dlg_target", "child-session") {
		t.Fatal("expected false: receiverDelegateID matches but receiverSessionID does not")
	}
}

// TestWatchesTargeting_TerminalFlushReceiverMatch covers the receiver-identity
// check in the terminalFlush loop.
func TestWatchesTargeting_TerminalFlushReceiverMatch(t *testing.T) {
	t.Parallel()
	cfg := &watchConfig{
		receiverSessionID:  "child-session",
		receiverDelegateID: "dlg_target",
	}
	jm := &jobManager{}
	jm.watches.MarkDetached(cfg)
	if !jm.watchesTargeting("dlg_target", "child-session") {
		t.Fatal("expected true for terminalFlush receiver-identity match")
	}
}

// TestSubtreeWatchesTargeting_ReceiverMatchInSubagent covers receiverSessionID
// propagating unchanged through the subagent recursion (#695): a
// receiver-routed watch armed in a subagent's own job manager must still be
// found from the ancestor's subtree scan.
func TestSubtreeWatchesTargeting_ReceiverMatchInSubagent(t *testing.T) {
	t.Parallel()
	childJM := &jobManager{}
	childJM.watches.Put(watchKey{Target: "job_1"}, &watchConfig{
		send:               &watch.Send{To: watch.StableReceiverTarget},
		receiverSessionID:  "child-session",
		receiverDelegateID: "dlg_target",
	})
	child := &Session{
		jobManager: childJM,
		subagents:  &subagentManager{},
	}
	s := &Session{
		subagents: &subagentManager{},
	}
	s.subagents.children.Track("child-session", &subagent{sess: child})
	if !s.subtreeWatchesTargeting("dlg_target", "child-session") {
		t.Fatal("expected true for a receiver-routed watch armed in a subagent's job manager")
	}
}

// TestWatchesTargeting_DescendantReceiverClassDoesNotMatch pins a KNOWN,
// verified-benign gap surfaced by the #695 adversarial review (round 2):
// configureDescendantReceiverWatch (session_tools_jobs.go) always stamps an
// empty receiverDelegateID (session.ID() only, never owningDelegateID), so
// watchConfigMatchesReceiver -- which requires both fields -- can never match
// this class here, regardless of receiverSessionID. This is intentionally
// left uncaught: the watch lives in the owner descendant's own job manager,
// which Session.close's subagent cascade tears down synchronously within the
// same dispose call (see TestDescendantReceiverWatchSurvivesJobManagerClose
// for the proof that its delivery closure cannot fire afterward). If this
// test starts failing because receiverDelegateID stops being empty for this
// class, the doc comment on watchesTargeting needs re-reviewing, not just
// this assertion.
func TestWatchesTargeting_DescendantReceiverClassDoesNotMatch(t *testing.T) {
	t.Parallel()
	jm := &jobManager{}
	jm.watches.Put(watchKey{Target: "job_1"}, &watchConfig{
		receiverSessionID:  "child-session",
		receiverDelegateID: "", // configureDescendantReceiverWatch's actual shape
	})
	if jm.watchesTargeting("dlg_target", "child-session") {
		t.Fatal("expected false: the descendant-receiver class always carries an empty receiverDelegateID and cannot match here today")
	}
}

// These tests cover the dispose-only manage_worktree surface (delegate-lane
// disposal spec §P1 "Availability"; test 17):
//
//   - leaf delegate (allowance 0)                 -> no manage_worktree at all
//   - non-isolated coordinator (allowance>0)      -> full tool incl. dispose
//   - isolated coordinator (allowance>0, worktree) -> dispose-only variant:
//       schema op enum lists only "dispose"; every other op refused in-handler
//       with the isolation rationale; dispose itself proceeds to its ladder.
//
// Both the spawn and restore paths run initSessionState, so a subagent session
// built directly with the spawn config exercises the same chokepoint.

func newSubagentSessionForAvailability(t *testing.T, isolation string, allowance int) *Session {
	t.Helper()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	cfg := SessionConfig{
		MaxSubagentDepth: 3,
		testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}
	cfg.spawn.parentSessionID = "parent-session-id"
	cfg.spawn.depth = 1
	cfg.spawn.delegationAllowance = allowance
	cfg.spawn.isolation = isolation
	s, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func manageWorktreeOpEnum(t *testing.T, def llm.ToolDefinition) []string {
	t.Helper()
	props, ok := def.Parameters["properties"].(map[string]any)
	if !ok {
		t.Fatalf("manage_worktree parameters missing properties: %+v", def.Parameters)
	}
	op, ok := props["operation"].(map[string]any)
	if !ok {
		t.Fatalf("manage_worktree missing operation property: %+v", props)
	}
	rawEnum, ok := op["enum"].([]string)
	if !ok {
		t.Fatalf("manage_worktree operation enum not []string: %+v", op["enum"])
	}
	return rawEnum
}

func TestWorktreeAvailability_LeafDelegateHasNoTool(t *testing.T) {
	t.Parallel()
	s := newSubagentSessionForAvailability(t, "", 0)
	if s.reg.Get("manage_worktree") != nil {
		t.Error("leaf delegate (allowance 0) must not have manage_worktree at all")
	}
}

func TestWorktreeAvailability_LeafIsolatedDelegateHasNoTool(t *testing.T) {
	t.Parallel()
	s := newSubagentSessionForAvailability(t, "worktree", 0)
	if s.reg.Get("manage_worktree") != nil {
		t.Error("isolated leaf delegate (allowance 0) must not have manage_worktree at all")
	}
}

func TestWorktreeAvailability_NonIsolatedCoordinatorHasFullTool(t *testing.T) {
	t.Parallel()
	s := newSubagentSessionForAvailability(t, "", 1)
	rt := s.reg.Get("manage_worktree")
	if rt == nil {
		t.Fatal("non-isolated coordinator (allowance>0) must have the full manage_worktree tool")
	}
	enum := manageWorktreeOpEnum(t, rt.Definition)
	for _, want := range []string{"create", "list", "switch", "exit", "remove", "sweep", "unlock", "dispose"} {
		if !slices.Contains(enum, want) {
			t.Errorf("full tool op enum %v missing %q", enum, want)
		}
	}
}

func TestWorktreeAvailability_IsolatedCoordinatorHasDisposeOnlyVariant(t *testing.T) {
	t.Parallel()
	s := newSubagentSessionForAvailability(t, "worktree", 1)
	rt := s.reg.Get("manage_worktree")
	if rt == nil {
		t.Fatal("isolated coordinator (allowance>0) must have the dispose-only manage_worktree surface")
	}
	enum := manageWorktreeOpEnum(t, rt.Definition)
	if len(enum) != 1 || enum[0] != "dispose" {
		t.Fatalf("dispose-only variant op enum = %v, want exactly [\"dispose\"]", enum)
	}
}

func TestWorktreeAvailability_IsolatedCoordinatorRefusesNonDisposeOps(t *testing.T) {
	t.Parallel()
	s := newSubagentSessionForAvailability(t, "worktree", 1)
	rt := s.reg.Get("manage_worktree")
	if rt == nil {
		t.Fatal("isolated coordinator must have the dispose-only surface")
	}
	env := s.currentEnv()
	for _, op := range []string{"create", "list", "switch", "exit", "remove", "sweep", "unlock"} {
		_, err := rt.Exec(context.Background(), env, map[string]any{"operation": op, "name": "x"})
		if err == nil {
			t.Errorf("op %q on the dispose-only surface must be refused in-handler", op)
			continue
		}
		if !strings.Contains(err.Error(), "isolation worktree lane") {
			t.Errorf("op %q refusal = %q, want the isolation rationale", op, err.Error())
		}
	}
}

func TestWorktreeAvailability_IsolatedCoordinatorDisposePassesGate(t *testing.T) {
	t.Parallel()
	s := newSubagentSessionForAvailability(t, "worktree", 1)
	rt := s.reg.Get("manage_worktree")
	if rt == nil {
		t.Fatal("isolated coordinator must have the dispose-only surface")
	}
	// dispose with an unknown id must reach the dispose ladder (not the surface
	// gate). Assert the error is NOT the surface refusal.
	_, err := rt.Exec(context.Background(), s.currentEnv(), map[string]any{"operation": "dispose", "id": "dlg_nonexistent"})
	if err != nil && strings.Contains(err.Error(), "isolation worktree lane") {
		t.Errorf("dispose must pass the surface gate; got surface refusal: %v", err)
	}
}

// initSessionState is the shared chokepoint for spawn AND restore, so a
// restored worktree-isolated coordinator must be served the same dispose-only
// variant (spec §P1 "Availability"; test 17 restore-path case).
func TestWorktreeAvailability_IsolatedCoordinatorDisposeOnlyAfterRestore(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stateDir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	cfg := SessionConfig{
		StateDir:         stateDir,
		MaxSubagentDepth: 3,
		testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}
	cfg.spawn.parentSessionID = "parent-session-id"
	cfg.spawn.depth = 1
	cfg.spawn.delegationAllowance = 1
	cfg.spawn.isolation = "worktree"
	s, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	meta := s.Meta()
	s.Close()

	restoreCfg := RestoreSessionConfig{
		StateDir: stateDir,
		testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}
	restoreCfg.spawn.parentSessionID = "parent-session-id"
	restoreCfg.spawn.depth = 1
	restoreCfg.spawn.delegationAllowance = 1
	restoreCfg.spawn.isolation = "worktree"
	restored, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta, restoreCfg)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	t.Cleanup(func() { restored.Close() })

	rt := restored.reg.Get("manage_worktree")
	if rt == nil {
		t.Fatal("restored isolated coordinator must have the dispose-only manage_worktree surface")
	}
	enum := manageWorktreeOpEnum(t, rt.Definition)
	if len(enum) != 1 || enum[0] != "dispose" {
		t.Fatalf("restored dispose-only variant op enum = %v, want exactly [\"dispose\"]", enum)
	}
	_, err = rt.Exec(context.Background(), restored.currentEnv(), map[string]any{"operation": "create", "name": "x"})
	if err == nil || !strings.Contains(err.Error(), "isolation worktree lane") {
		t.Errorf("restored surface must refuse create with the isolation rationale, got: %v", err)
	}
}

// Guard the pure schema shape independently of session wiring.
func TestDefManageWorktreeDisposeOnly_SchemaListsOnlyDispose(t *testing.T) {
	t.Parallel()
	def := tool.DefManageWorktreeDisposeOnly()
	if def.Name != "manage_worktree" {
		t.Errorf("dispose-only variant name = %q, want manage_worktree (same tool name)", def.Name)
	}
	enum := manageWorktreeOpEnum(t, def)
	if len(enum) != 1 || enum[0] != "dispose" {
		t.Fatalf("dispose-only variant op enum = %v, want exactly [\"dispose\"]", enum)
	}
}

// unlockThroughTool drives the registered manage_worktree tool, so the test
// covers the schema/dispatch wiring as well as the operation body.
func (r *wtRepo) unlockThroughTool(t *testing.T, id string) (map[string]any, error) {
	t.Helper()
	rt := r.s.reg.Get("manage_worktree")
	if rt == nil {
		t.Fatal("registry is missing manage_worktree")
	}
	out, err := rt.Exec(t.Context(), r.s.currentEnv(), map[string]any{"operation": "unlock", "id": id})
	if err != nil {
		return nil, err
	}
	m, ok := out.(map[string]any)
	if !ok {
		t.Fatalf("unlock result is %T, want map[string]any", out)
	}
	return m, nil
}

// attachResidentUnlockChild installs a resident runtime for a seeded delegate,
// the shape a delegate presents after its last generation finished but before
// the idle release evicted it.
func attachResidentUnlockChild(t *testing.T, r *wtRepo, delegateID string) (*Session, string) {
	t.Helper()
	child := newSession(t)
	c := r.s.delegateController
	c.mu.Lock()
	aggregate := c.durable[delegateID]
	if aggregate == nil {
		c.mu.Unlock()
		t.Fatalf("delegate %s has no durable aggregate", delegateID)
	}
	childID := aggregate.Descriptor.ChildSessionID
	live := c.live[delegateID]
	if live == nil {
		live = &delegateLiveState{}
		c.live[delegateID] = live
	}
	// A finished generation has no open binding; the resident pointer is what
	// the unlock release must evict.
	live.binding = nil
	live.runtime = child
	c.evidenceVersion++
	c.mu.Unlock()

	r.s.subagents.mu.Lock()
	r.s.subagents.children.Track(childID, &subagent{id: childID, sess: child})
	r.s.subagents.mu.Unlock()
	t.Cleanup(func() { r.s.subagents.removeSession(childID, child) })
	return child, childID
}

func assertUnlockLaneStillLocked(t *testing.T, r *wtRepo, lanePath, delegateID string) {
	t.Helper()
	registered, locked, reason := r.laneLocked(t, lanePath)
	if !registered {
		t.Fatalf("lane %s is no longer registered", lanePath)
	}
	if !locked {
		t.Fatalf("lane %s lost its lock", lanePath)
	}
	m, ok := worktree.ParseMarker(reason)
	if !ok || m.DelegateID != delegateID || m.SessionID != r.s.id {
		t.Fatalf("lane lock reason = %q, want this parent's evener:dlg marker for %s", reason, delegateID)
	}
}

func TestManageWorktreeUnlock_ReleasesDelegateLaneWithoutRetiring(t *testing.T) {
	r := newWorktreeRepo(t)
	delegateID, lanePath, _ := r.seedIsolationLane(t)
	dirtyPath := filepath.Join(lanePath, "uncommitted-recovery.txt")
	if err := os.WriteFile(dirtyPath, []byte("work the parent must recover\n"), 0o600); err != nil {
		t.Fatalf("seed uncommitted lane work: %v", err)
	}
	assertUnlockLaneStillLocked(t, r, lanePath, delegateID)

	res, err := r.unlockThroughTool(t, delegateID)
	if err != nil {
		t.Fatalf("unlock: %v", err)
	}
	if res["status"] != "unlocked" || res["id"] != delegateID || res["path"] != lanePath {
		t.Fatalf("unlock result = %#v, want status unlocked id/path for %s at %s", res, delegateID, lanePath)
	}
	registered, locked, _ := r.laneLocked(t, lanePath)
	if !registered {
		t.Fatal("unlock deregistered the lane")
	}
	if locked {
		t.Fatal("unlock left the delegate lane locked")
	}
	if _, err := os.Stat(lanePath); err != nil {
		t.Fatalf("lane directory is gone after unlock: %v", err)
	}
	if !r.branchExists(t, delegateID) {
		t.Fatal("unlock deleted the delegate branch")
	}
	aggregate := delegateAggregateSnapshot(t, r.s.delegateController, delegateID)
	if !aggregate.Resumable || aggregate.NotResumableReason != "" {
		t.Fatalf("unlock closed resumability: resumable=%t reason=%q", aggregate.Resumable, aggregate.NotResumableReason)
	}
	if r.stableDisposalClosurePresent(t, delegateID) {
		t.Fatal("unlock marked the delegate disposed")
	}

	// The issue's outcome: after unlock the parent can switch in and read the
	// delegate's uncommitted work. switch takes the session marker, proving the
	// delegate's lock really is gone rather than merely hidden.
	rt := r.s.reg.Get("manage_worktree")
	if rt == nil {
		t.Fatal("registry is missing manage_worktree")
	}
	out, err := rt.Exec(t.Context(), r.s.currentEnv(), map[string]any{"operation": "switch", "path": lanePath})
	if err != nil {
		t.Fatalf("switch into the unlocked lane: %v", err)
	}
	if status := out.(map[string]any)["status"]; status != "switched" {
		t.Fatalf("switch status = %v, want switched", status)
	}
	_, locked, reason := r.laneLocked(t, lanePath)
	if !locked || reason != worktree.FormatSessionMarker(r.s.id) {
		t.Fatalf("lane after switch = locked=%t reason=%q, want this session's marker", locked, reason)
	}
	got, err := os.ReadFile(dirtyPath)
	if err != nil || string(got) != "work the parent must recover\n" {
		t.Fatalf("uncommitted lane work after switch = %q err=%v", got, err)
	}
	if _, err := rt.Exec(t.Context(), r.s.currentEnv(), map[string]any{"operation": "exit"}); err != nil {
		t.Fatalf("exit the recovered lane: %v", err)
	}
}

func TestManageWorktreeUnlock_RefusesWhenCallerIsNotTheParent(t *testing.T) {
	r := newWorktreeRepo(t)
	delegateID, lanePath, _ := r.seedIsolationLane(t)
	other := newSession(t)

	if _, err := other.worktreeUnlock(context.Background(), delegateID); !errors.Is(err, errDelegateNotControllable) {
		t.Fatalf("unlock from a non-parent error = %v, want the ownership refusal", err)
	}
	assertUnlockLaneStillLocked(t, r, lanePath, delegateID)
}

func TestManageWorktreeUnlock_RefusesADelegateMarkerOwnedByAnotherParent(t *testing.T) {
	r := newWorktreeRepo(t)
	delegateID, lanePath, _ := r.seedIsolationLane(t)
	wtGit(t, r.mainRoot, "worktree", "unlock", lanePath)
	foreign := worktree.FormatDelegateMarker(delegateID, "some-other-parent")
	wtGit(t, r.mainRoot, "worktree", "lock", "--reason", foreign, lanePath)

	_, err := r.unlockThroughTool(t, delegateID)
	if !errors.Is(err, errWorktreeLaneLockNotOwned) {
		t.Fatalf("unlock on a foreign lock error = %v, want the parent-marker refusal", err)
	}
	_, locked, reason := r.laneLocked(t, lanePath)
	if !locked || reason != foreign {
		t.Fatalf("foreign lock = locked=%t reason=%q, want it untouched", locked, reason)
	}
}

func TestManageWorktreeUnlock_RefusesASessionMarker(t *testing.T) {
	r := newWorktreeRepo(t)
	delegateID, lanePath, _ := r.seedIsolationLane(t)
	wtGit(t, r.mainRoot, "worktree", "unlock", lanePath)
	wtGit(t, r.mainRoot, "worktree", "lock", "--reason", "evener:some-other-session", lanePath)

	_, err := r.unlockThroughTool(t, delegateID)
	if !errors.Is(err, errWorktreeLaneLockNotOwned) {
		t.Fatalf("unlock on a session marker error = %v, want the state-machine refusal", err)
	}
	_, locked, reason := r.laneLocked(t, lanePath)
	if !locked || reason != "evener:some-other-session" {
		t.Fatalf("session lock = locked=%t reason=%q, want it untouched", locked, reason)
	}
}

func TestManageWorktreeUnlock_RefusesARunningResidentChild(t *testing.T) {
	r := newWorktreeRepo(t)
	delegateID, lanePath, _ := r.seedIsolationLane(t)
	_, childID := attachResidentUnlockChild(t, r, delegateID)
	sub := r.s.subagents.get(childID)
	sub.mu.Lock()
	sub.running = true
	sub.mu.Unlock()
	t.Cleanup(func() {
		sub.mu.Lock()
		sub.running = false
		sub.mu.Unlock()
	})

	_, err := r.unlockThroughTool(t, delegateID)
	if !errors.Is(err, errWorktreeLaneBusy) {
		t.Fatalf("unlock with a running resident child error = %v, want the gate refusal", err)
	}
	assertUnlockLaneStillLocked(t, r, lanePath, delegateID)
	if r.s.subagents.get(childID) == nil {
		t.Fatal("refused unlock dropped the resident child")
	}
}

func TestManageWorktreeUnlock_RefusesAnUntrackedResidentRuntime(t *testing.T) {
	r := newWorktreeRepo(t)
	delegateID, lanePath, _ := r.seedIsolationLane(t)
	child := newSession(t)
	c := r.s.delegateController
	c.mu.Lock()
	live := c.live[delegateID]
	live.binding = nil
	live.runtime = child
	c.mu.Unlock()
	t.Cleanup(func() {
		c.mu.Lock()
		if live := c.live[delegateID]; live != nil && live.runtime == child {
			live.runtime = nil
		}
		c.mu.Unlock()
	})

	_, err := r.unlockThroughTool(t, delegateID)
	if !errors.Is(err, errWorktreeLaneRuntimeUntracked) {
		t.Fatalf("unlock with an untracked resident runtime error = %v, want the fail-closed refusal", err)
	}
	assertUnlockLaneStillLocked(t, r, lanePath, delegateID)
}

func TestManageWorktreeUnlock_RefusesWhileRuntimeReleaseIsInFlight(t *testing.T) {
	r := newWorktreeRepo(t)
	delegateID, lanePath, _ := r.seedIsolationLane(t)
	child := newSession(t)
	c := r.s.delegateController
	entries := []delegateRuntimeReclamationEntry{{delegateID: delegateID, runtime: child}}
	c.beginRuntimeReleaseInFlight(entries)
	t.Cleanup(func() { c.endRuntimeReleaseInFlight(entries) })

	_, err := r.unlockThroughTool(t, delegateID)
	if !errors.Is(err, errWorktreeLaneBusy) {
		t.Fatalf("unlock while a runtime release is in flight error = %v, want the handoff refusal", err)
	}
	assertUnlockLaneStillLocked(t, r, lanePath, delegateID)
}

func TestClaimIdleRuntimeReleaseRefusesUnderLaneHandoff(t *testing.T) {
	r := newWorktreeRepo(t)
	delegateID, _, _ := r.seedIsolationLane(t)
	attachResidentUnlockChild(t, r, delegateID)
	c := r.s.delegateController
	if admission := c.beginSubtreeLaneHandoff(delegateID); admission != laneHandoffAcquired {
		t.Fatalf("begin handoff admission = %v, want acquired", admission)
	}
	defer c.endSubtreeLaneHandoff(delegateID)

	claim, retryable, err := c.ClaimIdleRuntimeRelease(delegateID)
	if err != nil {
		t.Fatalf("claim idle runtime release under handoff: %v", err)
	}
	if claim != nil || !retryable {
		t.Fatalf("claim under handoff = (%v, retryable=%t), want nil and retryable", claim, retryable)
	}
}

// TestManageWorktreeUnlock_EvictsBeforeUnlockAndRetriesAfterSpentRelease covers
// #2066 (never hand the lane off while the child is resident) and #4530 (a
// release that consumed its one-time teardown pass and reported failure must
// not make every later unlock impossible).
func TestManageWorktreeUnlock_EvictsBeforeUnlockAndRetriesAfterSpentRelease(t *testing.T) {
	r := newWorktreeRepo(t)
	delegateID, lanePath, _ := r.seedIsolationLane(t)
	child, childID := attachResidentUnlockChild(t, r, delegateID)

	lockedAtReleaseFailure := false
	restoreFault := setRetirementReleaseFault(func(point string) error {
		if point == "transcript_close" {
			// Observe the lock AT the failure, not after any compensating
			// re-lock: #2066 is about the window before the lane is released.
			_, locked, _ := r.laneLocked(t, lanePath)
			lockedAtReleaseFailure = locked
			return errors.New("injected resident-release failure")
		}
		return nil
	})
	_, err := r.unlockThroughTool(t, delegateID)
	restoreFault()
	if !errors.Is(err, errWorktreeRuntimeRelease) {
		t.Fatalf("unlock with a failing resident release error = %v, want the release failure", err)
	}
	if !lockedAtReleaseFailure {
		t.Fatal("unlock released the lane before the resident runtime release failed")
	}
	if !child.retirementTeardownSpent() {
		t.Fatal("first release failure did not consume the child's one-time teardown pass")
	}
	// #2066: the lock must still be held while the child is retained.
	assertUnlockLaneStillLocked(t, r, lanePath, delegateID)
	if r.s.subagents.get(childID) == nil {
		t.Fatal("failed unlock dropped the resident child")
	}
	c := r.s.delegateController
	c.mu.Lock()
	live := c.live[delegateID]
	resident := live != nil && live.runtime == child
	c.mu.Unlock()
	if !resident {
		t.Fatal("failed unlock dropped the controller's resident runtime pointer")
	}

	// The first attempt consumed the child's single teardown pass. #4530: the
	// retry must treat that spent pass as already-released and proceed.
	res, err := r.unlockThroughTool(t, delegateID)
	if err != nil {
		t.Fatalf("retry after a spent release pass: %v", err)
	}
	if res["status"] != "unlocked" {
		t.Fatalf("retry result = %#v, want status unlocked", res)
	}
	_, locked, _ := r.laneLocked(t, lanePath)
	if locked {
		t.Fatal("retry left the delegate lane locked")
	}
	if r.s.subagents.get(childID) != nil {
		t.Fatal("retry left the released child in the subagent registry")
	}
	c.mu.Lock()
	live = c.live[delegateID]
	resident = live != nil && live.runtime != nil
	c.mu.Unlock()
	if resident {
		t.Fatal("retry left the controller's resident runtime pointer in place")
	}
	aggregate := delegateAggregateSnapshot(t, c, delegateID)
	if !aggregate.Resumable {
		t.Fatalf("retry closed resumability: reason=%q", aggregate.NotResumableReason)
	}
}

func TestDelegateHasResidentDescendants(t *testing.T) {
	r := newWorktreeRepo(t)
	parentID, lanePath, _ := r.seedIsolationLane(t)
	const nestedID = "dlg_nested_unlock_fixture"
	seedNestedIdleDelegate(t, r.s.delegateController, nestedID, parentID, lanePath)

	c := r.s.delegateController
	if c.delegateHasResidentDescendants(parentID) {
		t.Fatal("idle descendant without a runtime reported resident")
	}
	child := newSession(t)
	c.mu.Lock()
	c.live[nestedID] = &delegateLiveState{runtime: child}
	c.mu.Unlock()
	if !c.delegateHasResidentDescendants(parentID) {
		t.Fatal("descendant with a resident runtime was not reported")
	}
	c.mu.Lock()
	c.live[nestedID].runtime = nil
	c.mu.Unlock()
	if c.delegateHasResidentDescendants(parentID) {
		t.Fatal("descendant runtime cleared but still reported resident")
	}

	// A nested isolated delegate's resident runtime also blocks unlock:
	// releasing the parent would leave that runtime in the parent's registry.
	nestedChild := newSession(t)
	c.mu.Lock()
	nested := c.durable[nestedID]
	nested.Descriptor.Isolation = "worktree"
	nested.Descriptor.WorkingDir = filepath.Join(t.TempDir(), "nested-lane")
	c.live[nestedID] = &delegateLiveState{runtime: nestedChild}
	c.mu.Unlock()
	t.Cleanup(func() {
		c.mu.Lock()
		if live := c.live[nestedID]; live != nil && live.runtime == nestedChild {
			live.runtime = nil
		}
		c.mu.Unlock()
	})
	if !c.delegateHasResidentDescendants(parentID) {
		t.Fatal("nested isolated delegate's resident runtime was not reported")
	}
}

// The admission ladder unlock shares with dispose refuses malformed ids
// before any lane state is touched, and refuses the whole operation once the
// session is closing, naming the unlock operation in both refusals.
func TestManageWorktreeUnlock_RefusesAtAdmission(t *testing.T) {
	t.Parallel()
	for name, id := range map[string]string{
		"empty id":        "",
		"whitespace id":   "  ",
		"non-delegate id": "job_1",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := (&Session{}).worktreeUnlock(context.Background(), id)
			if err == nil {
				t.Fatal("expected a refusal")
			}
			if !strings.Contains(err.Error(), "invalid_request: manage_worktree unlock:") {
				t.Fatalf("refusal = %v, want unlock's invalid_request form", err)
			}
		})
	}
	t.Run("closing session", func(t *testing.T) {
		s := &Session{}
		s.closing = true
		_, err := s.worktreeUnlock(context.Background(), "dlg_valid")
		if err == nil {
			t.Fatal("expected a refusal on a closing session")
		}
		if !strings.Contains(err.Error(), "session is closing") {
			t.Fatalf("refusal = %v, want the closing refusal", err)
		}
	})
}
