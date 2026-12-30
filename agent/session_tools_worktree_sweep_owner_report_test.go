package agent

// REAL git (see docs/developing-evener/testing.md): the reporting contract of
// issue #5471's fallback. A managed lane locked by a delegate marker whose
// owner session tree is NOT this session is still never collected by `sweep`
// — but its skip entry now carries the owner-liveness verdict, so a session
// facing a pile of locked delegate lanes can tell the dead-looking owners
// (the issue's 58 trees, ~6.7 GB) from live ones before applying the
// documented manual unlock recipe. Nothing here may change collection: every
// lane below stays skipped, locked and on disk whatever the verdict says.

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
)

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
	r.s.worktreeRendezvousDir = dir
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

func TestSweepPolicy(t *testing.T) {
	t.Parallel()
	policy := sweepPolicy()
	if !policy.abortOnError {
		t.Fatalf("expected abortOnError=true for sweep")
	}
	if policy.collection != worktree.Explicit {
		t.Fatalf("sweep uses collection mode %v", policy.collection)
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
	if st.env == nil || st.mainRepoRoot == "" || st.recordsRoot == "" {
		t.Fatalf("worktree state snapshot unusable: %+v", st)
	}
	run, control, done, err := r.s.worktreeControlRun(t.Context(), st.mainRepoRoot)
	if err != nil {
		t.Fatalf("control run: %v", err)
	}
	defer done()
	owned := worktree.ReadIndex(run, st.recordsRoot, st.project, r.s.cfg.WorktreeDir)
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
