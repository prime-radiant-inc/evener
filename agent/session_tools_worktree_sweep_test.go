package agent

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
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

func TestSweepPolicy(t *testing.T) {
	t.Parallel()
	policy := sweepPolicy()
	if !policy.AbortOnError {
		t.Fatalf("expected abortOnError=true for sweep")
	}
	if policy.Collection != worktree.Explicit {
		t.Fatalf("sweep uses collection mode %v", policy.Collection)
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
	st := r.s.worktreeStateSnapshot()
	if st.Env == nil || st.MainRepoRoot == "" || st.RecordsRoot == "" {
		t.Fatalf("worktree state snapshot unusable: %+v", st)
	}
	run, control, done, err := r.s.worktreeControlRun(t.Context(), st.MainRepoRoot)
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
	removed, skipped, _ := r.s.collectRegisteredLanes(t.Context(), run, control, managed, owned.MetaDir, r.s.residueSweepPolicy())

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

			if _, err := h.s.worktreeSweep(context.Background(), 0); err == nil {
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

	if _, err := r.s.worktreeSweep(ctx, 0); err != nil {
		t.Fatalf("prune: %v", err)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Fatalf("lane collected after the request was cancelled: %v", statErr)
	}
}
