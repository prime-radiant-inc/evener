package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// REAL-git integration tests for the orphaned-delegate reclaim arm (#5471):
// a delegate lane's lock belongs to its parent's disposal lifecycle, and when
// the parent session dies without clean closing, that lifecycle can never
// run — the lane stays locked forever, invisible to every bulk operation,
// reducible only by a manual per-delegate dispose. Prune with
// orphaned_delegate_days releases exactly those locks: parents provably
// unable to act (their store closed the delegate, or the session is gone or
// long-inactive), never a live one, and the ordinary rungs still decide
// removal (live work keeps the lane; only unchanged or merged lanes go).
//
// They build on the wtRepo harness from session_tools_worktree_create_test.go.

// sweepOrphanedOp drives the sweep tool with the orphan arm armed.
func (r *wtRepo) sweepOrphanedOp(t *testing.T, days float64) (map[string]any, error) {
	return r.sweepOpArgs(t, map[string]any{"orphaned_delegate_days": days})
}

// seedOrphanParent writes the durable state of a foreign parent session: a
// delegates journal naming one resumable delegate (resumability closed with
// closureReason when non-empty), written through the store's own append API,
// and a transcript file whose mtime carries the parent's last activity — the
// same signal the session listings read.
func seedOrphanParent(t *testing.T, r *wtRepo, sid, dlg, closureReason string, lastActive time.Time) {
	t.Helper()
	store, err := delegatestore.Open(schema.SessionDelegateJournalPath(r.stateDir, sid))
	if err != nil {
		t.Fatalf("open parent delegates journal: %v", err)
	}
	defer store.Close()
	events := []delegatestore.Event{{
		Kind:       delegatestore.EventDelegateCreated,
		Seq:        1,
		TS:         time.Now().UTC(),
		DelegateID: dlg,
		Created: &delegatestore.DelegateCreated{Descriptor: delegatestore.Descriptor{
			ChildSessionID:   "child-of-" + sid,
			TranscriptRef:    "local:child-of-" + sid,
			OwnerSessionID:   sid,
			VisibleSessionID: sid,
			Task:             "scout the area",
			AgentType:        "default",
			Resumable:        true,
			ToolNameCeiling:  []string{"communicate"},
		}},
	}}
	if closureReason != "" {
		events = append(events, delegatestore.Event{
			Kind:               delegatestore.EventDelegateResumabilityClosed,
			Seq:                2,
			TS:                 time.Now().UTC(),
			DelegateID:         dlg,
			ResumabilityClosed: &delegatestore.ResumabilityClosed{Reason: closureReason},
		})
	}
	if _, _, err := store.AppendBatch(delegatestore.State{}, events); err != nil {
		t.Fatalf("append parent delegate events: %v", err)
	}
	tp := schema.SessionTranscriptPath(r.stateDir, sid)
	if err := os.WriteFile(tp, []byte("{}\n"), 0o644); err != nil {
		t.Fatalf("write parent transcript: %v", err)
	}
	if err := os.Chtimes(tp, lastActive, lastActive); err != nil {
		t.Fatalf("chtimes parent transcript: %v", err)
	}
}

// delegateLane cuts a managed lane the way a foreign parent's isolation spawn
// leaves it: sidecar stamped with the delegate id, lock carrying the delegate
// marker, the session never inside it. It drives the production create core
// with the delegate-lane event and marker, exactly as createDelegateWorktree
// does for a live parent — only the marker names a foreign session, which is
// the residue the arm exists for.
func (r *wtRepo) delegateLane(t *testing.T, name, dlg, parentSID string) string {
	t.Helper()
	active, ok := r.s.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatal("delegateLane requires a local execution environment")
	}
	res, err := r.s.worktreeRuntime().CreateCore(t.Context(), active, name, name, "", worktree.EvDelegateCreate,
		worktree.FormatDelegateMarker(dlg, parentSID), "orphan-arm test lane",
		func(sc *worktree.Sidecar) { sc.DelegateID = dlg })
	if err != nil {
		t.Fatalf("create delegate lane: %v", err)
	}
	res.Done()
	return res.Path
}

// requireLaneSpared prunes with the orphan arm armed and asserts that laneName
// stays out of the removed and unlocked buckets and remains locked with fixture's
// delegate marker naming the parent session.
func requireLaneSpared(t *testing.T, r *wtRepo, laneName, lanePath string, fixture coldDelegateFixture) map[string]any {
	t.Helper()
	out, err := r.sweepOrphanedOp(t, 7)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if findSweepEntry(t, sweepEntries(t, out, "removed"), laneName) != nil {
		t.Fatalf("active lane %q was reclaimed: %+v", laneName, out)
	}
	if findSweepEntry(t, sweepEntries(t, out, "unlocked"), laneName) != nil {
		t.Fatalf("active lane %q was released by the orphan arm: %+v", laneName, out)
	}
	_, locked, reason := r.laneLocked(t, lanePath)
	if !locked {
		t.Fatalf("active lane %q lost its lock: %q", laneName, reason)
	}
	m, ok := worktree.ParseMarker(reason)
	if !ok || m.DelegateID != fixture.delegateID || m.SessionID != fixture.meta.ID {
		t.Fatalf("active lane %q lock = %q, want the delegate marker naming its parent session", laneName, reason)
	}
	return out
}

// TestWorktreeSweep_OrphanArmEligibility covers which delegate lanes the
// orphaned-delegate reclaim arm may release or collect. Each row prepares one
// lane and parent evidence, runs the arm, and checks the reported bucket, the
// lane's lock, and its worktree and branch.
func TestWorktreeSweep_OrphanArmEligibility(t *testing.T) {
	t.Parallel()
	sweepArmed := func(t *testing.T, r *wtRepo) (map[string]any, error) {
		return r.sweepOrphanedOp(t, 7)
	}
	sweepOff := func(t *testing.T, r *wtRepo) (map[string]any, error) {
		return r.sweepOp(t)
	}
	tests := []struct {
		name            string
		lane            string
		delegateID      string
		parentSessionID func(*wtRepo) string
		setup           func(t *testing.T, r *wtRepo, lanePath, parentSessionID, delegateID string)
		sweep           func(*testing.T, *wtRepo) (map[string]any, error)
		wantBucket      string
		wantLocked      bool
		wantWorktree    bool
		wantBranch      bool
	}{
		{
			// A stale parent that crashed without clean-closing is the residue
			// the arm exists for: its delegate is still resumable in its store,
			// but the session has been inactive past the threshold, so its
			// disposal lifecycle will not run before the operator judges it
			// abandoned. An unchanged lane of that parent is fully reclaimable:
			// released and collected in one pass.
			name:            "unchanged stale parent lane collected",
			lane:            "orphan-unchanged",
			delegateID:      "dlg_034foreignstale000000",
			parentSessionID: func(*wtRepo) string { return "034foreignstale0000000000000" },
			setup: func(t *testing.T, r *wtRepo, _, parentSessionID, delegateID string) {
				seedOrphanParent(t, r, parentSessionID, delegateID, "", time.Now().Add(-30*24*time.Hour))
			},
			sweep:      sweepArmed,
			wantBucket: "removed",
		},
		{
			// The unlock is the deliverable for an orphan holding work: the
			// branch stays, the worktree stays, but the lock goes, so the lane
			// is visible to the merge and force paths that were the only
			// cleanup before — and to a later prune once its work lands.
			name:            "unmerged stale parent lane unlocked and kept",
			lane:            "orphan-unmerged",
			delegateID:      "dlg_034foreignstale000001",
			parentSessionID: func(*wtRepo) string { return "034foreignstale0000000000001" },
			setup: func(t *testing.T, r *wtRepo, lanePath, parentSessionID, delegateID string) {
				seedOrphanParent(t, r, parentSessionID, delegateID, "", time.Now().Add(-30*24*time.Hour))
				// Unmerged work: a commit only this branch carries.
				commitInWorktree(t, lanePath, "unmerged.txt", "work the gates must keep", "unmerged work")
			},
			sweep:        sweepArmed,
			wantBucket:   "unlocked",
			wantWorktree: true,
			wantBranch:   true,
		},
		{
			// A parent active inside the threshold is not judged abandoned: its
			// lane keeps its lock whatever the flag says.
			name:            "active parent lane spared",
			lane:            "orphan-active-parent",
			delegateID:      "dlg_034foreignlive000000",
			parentSessionID: func(*wtRepo) string { return "034foreignlive0000000000000" },
			setup: func(t *testing.T, r *wtRepo, _, parentSessionID, delegateID string) {
				seedOrphanParent(t, r, parentSessionID, delegateID, "", time.Now())
			},
			sweep:        sweepArmed,
			wantBucket:   "skipped",
			wantLocked:   true,
			wantWorktree: true,
			wantBranch:   true,
		},
		{
			// A delegate whose own store closed its resumability is dead
			// regardless of activity: its disposal lifecycle already ran, and
			// only the lane's lock lagged behind it.
			name:            "store-dead delegate lane collected",
			lane:            "orphan-store-dead",
			delegateID:      "dlg_034foreigndead000000",
			parentSessionID: func(*wtRepo) string { return "034foreigndead0000000000000" },
			setup: func(t *testing.T, r *wtRepo, _, parentSessionID, delegateID string) {
				seedOrphanParent(t, r, parentSessionID, delegateID, stableWorktreeDisposalReason, time.Now())
			},
			sweep:      sweepArmed,
			wantBucket: "removed",
		},
		{
			// Without the flag the locked-lane rule stays absolute: today's
			// behavior.
			name:            "flag off lane skipped",
			lane:            "orphan-flag-off",
			delegateID:      "dlg_034foreignstale000002",
			parentSessionID: func(*wtRepo) string { return "034foreignstale0000000000002" },
			setup: func(t *testing.T, r *wtRepo, _, parentSessionID, delegateID string) {
				seedOrphanParent(t, r, parentSessionID, delegateID, "", time.Now().Add(-30*24*time.Hour))
			},
			sweep:        sweepOff,
			wantBucket:   "skipped",
			wantLocked:   true,
			wantWorktree: true,
			wantBranch:   true,
		},
		{
			// This session's own delegates are not the arm's business: their
			// disposer can still act, through the dispose operation that exists
			// for exactly that.
			name:            "own session delegate lane skipped",
			lane:            "own-delegate-lane",
			delegateID:      "dlg_034ownsdlginflagtest0",
			parentSessionID: func(r *wtRepo) string { return r.s.id },
			setup:           func(*testing.T, *wtRepo, string, string, string) {},
			sweep:           sweepArmed,
			wantBucket:      "skipped",
			wantLocked:      true,
			wantWorktree:    true,
			wantBranch:      true,
		},
		{
			// The marker and the sidecar must name the same delegate: a lane
			// whose provenance disagrees with the lock the plan was made around
			// stays locked.
			name:            "sidecar mismatch lane skipped",
			lane:            "orphan-mismatch",
			delegateID:      "dlg_034foreignstale000003",
			parentSessionID: func(*wtRepo) string { return "034foreignstale0000000000003" },
			setup: func(t *testing.T, r *wtRepo, _, parentSessionID, delegateID string) {
				seedOrphanParent(t, r, parentSessionID, delegateID, "", time.Now().Add(-30*24*time.Hour))
				// Someone rewrote the sidecar to name a different delegate.
				metaDir := r.metaDir(t, r.canonicalMain(t))
				if err := worktree.UpdateSidecar(metaDir, "orphan-mismatch", func(sc *worktree.Sidecar) {
					sc.DelegateID = "dlg_034somebodyelse00000"
				}); err != nil {
					t.Fatalf("rewrite sidecar: %v", err)
				}
			},
			sweep:        sweepArmed,
			wantBucket:   "skipped",
			wantLocked:   true,
			wantWorktree: true,
			wantBranch:   true,
		},
		{
			// A turn-budget-exhausted delegate is not disposal residue.
			// Exhaustion also closes resumability, but without the
			// quiescence-checked isolation disposal — the exhaustion path does
			// not drain the lane's shells — so an active parent's lane keeps
			// its lock even with the arm on: only the recorded isolation
			// disposal proves the parent's disposal lifecycle ran.
			name:            "turn-exhausted delegate lane skipped",
			lane:            "orphan-turn-exhausted",
			delegateID:      "dlg_034foreignlive000001",
			parentSessionID: func(*wtRepo) string { return "034foreignlive0000000000001" },
			setup: func(t *testing.T, r *wtRepo, _, parentSessionID, delegateID string) {
				seedOrphanParent(t, r, parentSessionID, delegateID, "turn_budget_exhausted", time.Now())
			},
			sweep:        sweepArmed,
			wantBucket:   "skipped",
			wantLocked:   true,
			wantWorktree: true,
			wantBranch:   true,
		},
		{
			// A nested delegate's lifecycle authority is its tree root's
			// journal, not its immediate parent's: the arm resolves the root
			// before reading, so a root-disposed delegate's lane is reclaimable
			// even while its immediate parent's transcript is fresh.
			name:            "nested parent journal resolved and lane collected",
			lane:            "orphan-nested",
			delegateID:      "dlg_034foreignnest000000",
			parentSessionID: func(*wtRepo) string { return "034foreignnest0000000000000" },
			setup: func(t *testing.T, r *wtRepo, _, parentSessionID, delegateID string) {
				const rootSessionID = "034foreignroot0000000000000"
				// The immediate parent's meta names the tree root whose journal
				// holds the delegate; the parent's own transcript stays fresh,
				// so only the store can settle the lane.
				if err := schema.SaveSessionMeta(r.stateDir, schema.SessionMeta{ID: parentSessionID, JobTreeRootSessionID: rootSessionID}); err != nil {
					t.Fatalf("save parent meta: %v", err)
				}
				seedOrphanParent(t, r, parentSessionID, delegateID, "", time.Now())
				seedOrphanParent(t, r, rootSessionID, delegateID, stableWorktreeDisposalReason, time.Now())
			},
			sweep:      sweepArmed,
			wantBucket: "removed",
		},
	}

	for _, row := range tests {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			parentSessionID := row.parentSessionID(r)
			lanePath := r.delegateLane(t, row.lane, row.delegateID, parentSessionID)
			row.setup(t, r, lanePath, parentSessionID, row.delegateID)

			out, err := row.sweep(t, r)
			if err != nil {
				t.Fatalf("prune: %v", err)
			}
			for _, bucket := range []string{"removed", "unlocked", "skipped"} {
				entry := findSweepEntry(t, sweepEntries(t, out, bucket), row.lane)
				if got, want := entry != nil, bucket == row.wantBucket; got != want {
					t.Errorf("lane in %s bucket = %v, want %v: %+v", bucket, got, want, out)
				}
			}
			if _, locked, reason := r.laneLocked(t, lanePath); locked != row.wantLocked {
				t.Errorf("lane locked = %v, want %v (marker %q)", locked, row.wantLocked, reason)
			}
			if _, statErr := os.Stat(lanePath); row.wantWorktree {
				if statErr != nil {
					t.Errorf("lane worktree missing: %v", statErr)
				}
			} else if !os.IsNotExist(statErr) {
				t.Errorf("lane worktree survived collection: err=%v", statErr)
			}
			if got := branchExistsInRepo(t, r.mainRoot, row.lane); got != row.wantBranch {
				t.Errorf("lane branch exists = %v, want %v", got, row.wantBranch)
			}
		})
	}
}

// A held livelock is the one durable witness that a live process owns the
// session id, and it outranks the transcript clock: a daemon from before the
// activity-evidence refresh leaves a live tree's transcript stale for a whole
// long command's run, so inactivity alone must not release a live owner's
// lane. Crashes release the flock with the process, so once the livelock is
// gone the same stale parent is reclaimable again.
func TestWorktreeSweep_OrphanArmWithholdsReleaseWhileLivelockHeld(t *testing.T) {
	t.Parallel()
	requireSessionLivelock(t)
	r := newWorktreeRepo(t)
	const parentSID = "034livestaleparent00000001"
	const dlg = "dlg_034livestaleparent000"
	lane := r.delegateLane(t, "orphan-live-owner", dlg, parentSID)
	seedOrphanParent(t, r, parentSID, dlg, "", time.Now().Add(-30*24*time.Hour))
	release, applied, err := schema.AcquireSessionLivelock(r.stateDir, parentSID)
	if err != nil || !applied || release == nil {
		t.Fatalf("hold parent livelock: applied=%t err=%v", applied, err)
	}

	out, err := r.sweepOrphanedOp(t, 7)
	if err != nil {
		t.Fatalf("prune with live owner: %v", err)
	}
	if findSweepEntry(t, sweepEntries(t, out, "removed"), "orphan-live-owner") != nil {
		t.Fatalf("a live owner's lane was collected on stale-evidence inactivity: %+v", out)
	}
	if e := findSweepEntry(t, sweepEntries(t, out, "unlocked"), "orphan-live-owner"); e != nil {
		t.Fatalf("a live owner's lane was reported unlocked: %+v", e)
	}
	if _, locked, reason := r.laneLocked(t, lane); !locked {
		t.Errorf("a live owner's lane was released: %q", reason)
	}

	// The flock dies with the process: once released, the same stale parent
	// is the crash residue the arm exists for.
	release()
	out, err = r.sweepOrphanedOp(t, 7)
	if err != nil {
		t.Fatalf("prune after livelock release: %v", err)
	}
	if findSweepEntry(t, sweepEntries(t, out, "removed"), "orphan-live-owner") == nil {
		t.Fatalf("stale parent's lane not collected after the livelock released: %+v", out)
	}
}

// A nested lane's marker names its immediate parent subagent, and subagents
// never take a livelock: only the hosting root's process does. The guard
// must resolve the parent to its tree root and probe the ROOT's livelock, or
// a live tree's nested lanes lose the live-owner protection entirely — the
// upgrade window again, one level down.
func TestWorktreeSweep_OrphanArmSparesNestedLaneWhileRootHoldsLivelock(t *testing.T) {
	t.Parallel()
	requireSessionLivelock(t)
	r := newWorktreeRepo(t)
	const rootSID = "034nestedroot00000000000000"
	const parentSID = "034nestedsub000000000000000"
	const dlg = "dlg_034nestedsub00000000"
	lane := r.delegateLane(t, "orphan-nested-live", dlg, parentSID)
	// The immediate parent is a subagent hosted by the tree root: its meta
	// chains upward, and the root's process is the only thing a livelock can
	// witness.
	if err := schema.SaveSessionMeta(r.stateDir, schema.SessionMeta{ID: parentSID, IsSubagent: true, ParentSessionID: rootSID}); err != nil {
		t.Fatalf("save nested parent meta: %v", err)
	}
	if err := schema.SaveSessionMeta(r.stateDir, schema.SessionMeta{ID: rootSID}); err != nil {
		t.Fatalf("save tree root meta: %v", err)
	}
	seedOrphanParent(t, r, parentSID, dlg, "", time.Now().Add(-30*24*time.Hour))
	release, applied, err := schema.AcquireSessionLivelock(r.stateDir, rootSID)
	if err != nil || !applied || release == nil {
		t.Fatalf("hold tree root livelock: applied=%t err=%v", applied, err)
	}

	out, err := r.sweepOrphanedOp(t, 7)
	if err != nil {
		t.Fatalf("prune with live tree root: %v", err)
	}
	if findSweepEntry(t, sweepEntries(t, out, "removed"), "orphan-nested-live") != nil {
		t.Fatalf("a live tree's nested lane was collected on stale-evidence inactivity: %+v", out)
	}
	if e := findSweepEntry(t, sweepEntries(t, out, "unlocked"), "orphan-nested-live"); e != nil {
		t.Fatalf("a live tree's nested lane was reported unlocked: %+v", e)
	}
	if _, locked, reason := r.laneLocked(t, lane); !locked {
		t.Errorf("a live tree's nested lane was released: %q", reason)
	}

	// The flock dies with the root's process: once released, the same stale
	// nested parent is reclaimable again.
	release()
	out, err = r.sweepOrphanedOp(t, 7)
	if err != nil {
		t.Fatalf("prune after the root's livelock released: %v", err)
	}
	if findSweepEntry(t, sweepEntries(t, out, "removed"), "orphan-nested-live") == nil {
		t.Fatalf("stale nested parent's lane not collected after the root's livelock released: %+v", out)
	}
}

// A session without a state directory cannot judge any parent's activity:
// the transcript stat would resolve against the process working directory
// and answer "missing" even for a live, running parent — the arm would treat
// every foreign delegate lane as orphaned. The arm disarms instead.
func TestOrphanArmDisarmsWithoutStateDir(t *testing.T) {
	t.Parallel()
	s := &Session{id: "034nonpersistentses0000", stateDir: ""}
	if _, _, ok := s.worktreeRuntime().OrphanedDelegateMarker(context.Background(),
		worktree.FormatDelegateMarker("dlg_034somebody00000", "034someparent000000000"),
		7*24*time.Hour, time.Now(), nil); ok {
		t.Fatal("the orphan arm claimed a lane without a state directory")
	}
}

// The arm's safety contract runs both directions: a released lane must be
// re-locked by the parent's own revival. Close-time disposal, the orphan arm,
// and the documented manual unlock all leave a kept lane unlocked, so a
// delegate_send that restarts the child must re-take the marker before the
// child runs another turn in it.
//
// TestDelegateReviveLaneLockHandling covers how revival treats an isolation
// lane: an unlocked lane is re-locked for the revived child, a lane held by a
// foreign session is refused without touching that lock, and a collected lane
// whose directory is gone is refused.
func TestDelegateReviveLaneLockHandling(t *testing.T) {
	t.Parallel()
	const foreignSID = "034somebodyelse00000000000"
	plainRestore := func(fixture coldDelegateFixture) (*Session, error) {
		return restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	}
	unsandboxedRestore := func(fixture coldDelegateFixture) (*Session, error) {
		return restoreDelegateResourceBootstrapSessionWithTestConfig(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir, testConfig{sandboxProber: unsandboxedProber(fixture.workspace)})
	}
	tests := []struct {
		name       string
		lane       string
		delegateID string
		parentSID  string
		restore    func(coldDelegateFixture) (*Session, error)
		prepare    func(t *testing.T, r *wtRepo, fixture coldDelegateFixture, lanePath string)
		wantErr    bool
		wantMarker func(fixture coldDelegateFixture) (delegateID, sessionID string)
	}{
		{
			// A released lane must be re-taken by revival before the child
			// runs another turn in it.
			name:       "unlocked lane re-locked for revived delegate",
			lane:       "revive-unlocked",
			delegateID: "dlg_revivetest00000",
			parentSID:  "034placeholder000000000",
			restore:    plainRestore,
			prepare: func(t *testing.T, r *wtRepo, fixture coldDelegateFixture, lanePath string) {
				fixture.ownLane(t, r, lanePath)
				wtGit(t, r.mainRoot, "worktree", "unlock", lanePath)
			},
			wantMarker: func(fixture coldDelegateFixture) (string, string) {
				return fixture.delegateID, fixture.meta.ID
			},
		},
		{
			// A lane the release exposed may have been adopted by another
			// session since. Revival refuses rather than run the child in a
			// checkout someone else owns, and never displaces the newer lock.
			name:       "foreign locked lane refused and lock kept",
			lane:       "revive-foreign",
			delegateID: "dlg_revivetest00001",
			parentSID:  "034placeholder000000001",
			restore:    plainRestore,
			prepare: func(t *testing.T, r *wtRepo, _ coldDelegateFixture, lanePath string) {
				wtGit(t, r.mainRoot, "worktree", "unlock", lanePath)
				// The way a real adoption locks: another session switches in
				// and locks under its own session marker. (A delegate marker's
				// identity is its delegate id — lockstate classifies the same
				// dlg id as that delegate's own marker whatever session id it
				// carries — so this is the shape that genuinely belongs to
				// someone else.)
				wtGit(t, r.mainRoot, "worktree", "lock", "--reason", worktree.FormatSessionMarker(foreignSID), lanePath)
			},
			wantErr: true,
			wantMarker: func(coldDelegateFixture) (string, string) {
				return "", foreignSID
			},
		},
		{
			// What a collection leaves: no checkout directory at all — removed
			// while this parent stays resident, the shape an armed prune leaves
			// behind. A removed lane must fail revival loudly: the arm (or
			// dispose) removes only lanes the ordinary gates judged disposable,
			// but a cold delegate's environment reconstruction does not validate
			// that the recorded working directory still exists, so without this
			// refusal a send could launch the provider into a checkout that is
			// no longer there.
			name:       "gone lane refused",
			lane:       "revive-gone",
			delegateID: "dlg_revivetest00003",
			parentSID:  "034placeholder000000003",
			restore:    unsandboxedRestore,
			prepare: func(t *testing.T, _ *wtRepo, _ coldDelegateFixture, lanePath string) {
				if err := os.RemoveAll(lanePath); err != nil {
					t.Fatalf("remove the collected lane's directory: %v", err)
				}
			},
			wantErr: true,
			wantMarker: func(coldDelegateFixture) (string, string) {
				return "dlg_revivetest00003", "034placeholder000000003"
			},
		},
	}

	for _, row := range tests {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			var lanePath string
			fixture := newColdDelegateFixtureConfigured(t, "", func(d *delegatestore.Descriptor) {
				d.Isolation = "worktree"
				lanePath = r.delegateLane(t, row.lane, row.delegateID, row.parentSID)
				d.WorkingDir = lanePath
			})
			root, err := row.restore(fixture)
			if err != nil {
				t.Fatalf("restore root: %v", err)
			}
			defer root.Close()
			row.prepare(t, r, fixture, lanePath)

			reservation, err := root.delegateController.ReserveStart(rootDelegateActor(root.id), fixture.delegateID)
			if err != nil {
				t.Fatalf("ReserveStart: %v", err)
			}
			started, err := root.delegateController.CommitStart(reservation)
			if err != nil {
				t.Fatalf("CommitStart: %v", err)
			}
			sub, restored, restoreErr := (delegateRuntime{owner: root}).restoreIdle(started)
			if (restoreErr != nil) != row.wantErr {
				t.Fatalf("restoreIdle error = %v, want error %v", restoreErr, row.wantErr)
			}
			if restoreErr == nil && restored {
				sub.sess.discardRestoredCandidate()
			}
			// The refused revive leaves its committed start unlaunched: fail it
			// as the send that owns it does, so the root's Close has no run to
			// wait on.
			_, _ = root.delegateController.FailCommittedRestart(started.lease, delegatePermanentStartFailure(context.Canceled, "test_cleanup"))

			_, locked, reason := r.laneLocked(t, lanePath)
			if !locked {
				t.Fatalf("lane lock missing after revive: %q", reason)
			}
			m, ok := worktree.ParseMarker(reason)
			wantDelegateID, wantSessionID := row.wantMarker(fixture)
			if !ok || m.DelegateID != wantDelegateID || m.SessionID != wantSessionID {
				t.Fatalf("lane lock = %q, want marker delegate=%q session=%q", reason, wantDelegateID, wantSessionID)
			}
		})
	}
}

// A retained child is the other revive path: a second delegate_send returns
// the resident child without reconstructing it, so that return must carry the
// same lane revalidation — the arm's released lock cannot be left off a child
// that is about to run another turn.
func TestDelegateSendReLocksUnlockedLaneForRetainedChild(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	var lanePath string
	fixture := newColdDelegateFixtureConfigured(t, "", func(d *delegatestore.Descriptor) {
		d.Isolation = "worktree"
		lanePath = r.delegateLane(t, "revive-retained", "dlg_revivetest00002", "034placeholder000000002")
		d.WorkingDir = lanePath
	})
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()
	fixture.ownLane(t, r, lanePath)
	finish := func(llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	}
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{finish})
	first := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "first turn", 10_000)
	if first.result.Err != nil {
		t.Fatalf("first send: %v", first.result.Err)
	}
	settleSendDelivery(t, root, first)
	if first.result.TimedOut {
		t.Fatalf("the lane-owning delegate's first send timed out; the presentation window cannot start with the spawn still in flight")
	}
	if sub := root.subagents.get(fixture.childID); sub == nil || sub.sess == nil {
		t.Fatalf("delegate %s is not retained after its run", fixture.childID)
	}
	// The end state the orphan arm and the manual unlock leave.
	wtGit(t, r.mainRoot, "worktree", "unlock", lanePath)

	fixture.adapter.setSteps([]func(llm.Request) llm.Response{finish})
	second := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "second turn", 10_000)
	if second.result.Err != nil {
		t.Fatalf("second send: %v", second.result.Err)
	}
	settleSendDelivery(t, root, second)

	_, locked, reason := r.laneLocked(t, lanePath)
	if !locked {
		t.Fatal("retained child ran another turn without the lane re-locked")
	}
	m, ok := worktree.ParseMarker(reason)
	if !ok || m.DelegateID != fixture.delegateID || m.SessionID != root.id {
		t.Fatalf("re-locked lane's lock = %q, want this session's marker for %s", reason, fixture.delegateID)
	}
}

// The arm's residue can wake a retained child through the automatic paths
// too, not just an explicit send: a notification-driven drive turn launches
// on the retained child's session. That launch revalidates the lane the same
// way — the released lock is re-taken before the turn runs.
func TestDelegateWakeReLocksUnlockedLane(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	var lanePath string
	fixture := newColdDelegateFixtureConfigured(t, "", func(d *delegatestore.Descriptor) {
		d.Isolation = "worktree"
		lanePath = r.delegateLane(t, "wake-relock", "dlg_waketest0000000", "034placeholder000000004")
		d.WorkingDir = lanePath
	})
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()
	fixture.ownLane(t, r, lanePath)
	finish := func(llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	}
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{finish})
	first := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "first turn", 10_000)
	if first.result.Err != nil {
		t.Fatalf("first send: %v", first.result.Err)
	}
	settleSendDelivery(t, root, first)
	sub := root.subagents.get(fixture.childID)
	if sub == nil || sub.sess == nil {
		t.Fatalf("delegate %s is not retained after its run", fixture.childID)
	}
	// The end state the orphan arm and the manual unlock leave.
	wtGit(t, r.mainRoot, "worktree", "unlock", lanePath)

	fixture.adapter.setSteps([]func(llm.Request) llm.Response{finish})
	if !root.driveSubagentNotificationTurn(sub) {
		t.Fatal("notification drive skipped the idle child")
	}

	_, locked, reason := r.laneLocked(t, lanePath)
	if !locked {
		t.Fatal("notification turn launched without the lane re-locked")
	}
	m, ok := worktree.ParseMarker(reason)
	if !ok || m.DelegateID != fixture.delegateID || m.SessionID != root.id {
		t.Fatalf("re-locked lane's lock = %q, want this session's marker for %s", reason, fixture.delegateID)
	}
}

// And when someone else holds the released lane, the automatic wake must not
// launch into their checkout: the drive reports not-launched and the newer
// lock is never touched.
func TestDelegateWakeRefusesForeignHeldLane(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	var lanePath string
	fixture := newColdDelegateFixtureConfigured(t, "", func(d *delegatestore.Descriptor) {
		d.Isolation = "worktree"
		lanePath = r.delegateLane(t, "wake-foreign", "dlg_waketest0000001", "034placeholder000000005")
		d.WorkingDir = lanePath
	})
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()
	wtGit(t, r.mainRoot, "worktree", "unlock", lanePath)
	wtGit(t, r.mainRoot, "worktree", "lock", "--reason", worktree.FormatDelegateMarker(fixture.delegateID, fixture.meta.ID), lanePath)
	finish := func(llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	}
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{finish})
	first := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "first turn", 10_000)
	if first.result.Err != nil {
		t.Fatalf("first send: %v", first.result.Err)
	}
	settleSendDelivery(t, root, first)
	sub := root.subagents.get(fixture.childID)
	if sub == nil || sub.sess == nil {
		t.Fatalf("delegate %s is not retained after its run", fixture.childID)
	}
	const foreignSID = "034somebodyelse00000000001"
	wtGit(t, r.mainRoot, "worktree", "unlock", lanePath)
	wtGit(t, r.mainRoot, "worktree", "lock", "--reason", worktree.FormatSessionMarker(foreignSID), lanePath)

	fixture.adapter.setSteps([]func(llm.Request) llm.Response{finish})
	if root.driveSubagentNotificationTurn(sub) {
		t.Fatal("notification drive launched into a lane held by another session")
	}

	_, locked, reason := r.laneLocked(t, lanePath)
	if !locked {
		t.Fatal("the foreign lock was displaced")
	}
	if m, ok := worktree.ParseMarker(reason); !ok || m.SessionID != foreignSID {
		t.Fatalf("foreign lock = %q, want the other session's marker", reason)
	}
}

// adoptForeignLane installs a foreign session's lock on the lane, contending
// with the tree's own wake machinery: a background wake for the shared child
// revalidates the lane at any moment and re-takes a just-released lane under
// the tree's own marker — the behavior under test — so the adoption retries
// until the foreign lock is the one that holds.
func adoptForeignLane(t *testing.T, r *wtRepo, lanePath, foreignSID string) {
	t.Helper()
	// The adoption is a state, not a command's success: a background wake
	// re-takes any gap, so retry until the lock that reads back is the foreign
	// one.
	testwait.UntilSeen(t, "the lane's foreign lock to hold", func() (bool, string) {
		if _, locked, _ := r.laneLocked(t, lanePath); locked {
			_, _ = runWorktreeGit(r.mainRoot, "worktree", "unlock", lanePath)
		}
		_, lockErr := runWorktreeGit(r.mainRoot, "worktree", "lock", "--reason", worktree.FormatSessionMarker(foreignSID), lanePath)
		_, locked, reason := r.laneLocked(t, lanePath)
		if lockErr == nil && locked {
			if m, ok := worktree.ParseMarker(reason); ok && m.SessionID == foreignSID {
				return true, ""
			}
		}
		return false, reason
	})
}

// A shared descendant's wake must not launch into an ancestor lane another
// session has adopted: the drive reports not-launched and the newer lock is
// never touched, exactly as a lane-owning delegate's wake does.
func TestDelegateWakeRefusesForeignHeldInheritedLane(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	lane := spawnSharedDescendantLane(t, r, "wake-inherited-foreign", "dlg_waketest0000003", "034placeholder000000007")
	const foreignSID = "034somebodyelse00000000002"
	adoptForeignLane(t, r, lane.lanePath, foreignSID)
	// The precondition the wake must refuse, verified where a failure can
	// name which side broke.
	if _, locked, reason := r.laneLocked(t, lane.lanePath); !locked {
		t.Fatalf("the shared child's lane is unlocked before its wake: %q", reason)
	} else if m, ok := worktree.ParseMarker(reason); !ok || m.SessionID != foreignSID {
		t.Fatalf("the shared child's lane lock before its wake = %q, want the foreign session's marker", reason)
	}

	lane.fixture.adapter.setSteps([]func(llm.Request) llm.Response{lane.finish})
	if lane.delegateSess.driveSubagentNotificationTurn(lane.sharedSub) {
		_, locked, reason := r.laneLocked(t, lane.lanePath)
		revalErr := lane.delegateSess.revalidateLaneForLaunch(lane.sharedDelegateID)
		t.Fatalf("shared descendant's wake launched into a lane held by another session (lane locked=%v reason=%q, lane validation now: %v)",
			locked, reason, revalErr)
	}

	_, locked, reason := r.laneLocked(t, lane.lanePath)
	if !locked {
		t.Fatal("the foreign lock was displaced")
	}
	if m, ok := worktree.ParseMarker(reason); !ok || m.SessionID != foreignSID {
		t.Fatalf("foreign lock = %q, want the other session's marker", reason)
	}
}

// Two launches sharing an inherited lane race to re-take it: the per-child
// guards serialize each child's own drives, not siblings, so both can inspect
// the lane unlocked and both reach for the lock. The loser's lock fails on
// git's "already locked" once the winner's has landed, and that failure must
// not fail the launch — the tree owns the lane now. The scripted runner
// forces the losing interleave with real git: the sibling's lock lands inside
// the loser's inspect-to-lock gap, and the loser's own lock then really
// refuses.
func TestDelegateLaunchAdoptsSiblingWonLaneAfterLockLoss(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	lane := spawnSharedDescendantLane(t, r, "sibling-won-lane", "dlg_waketest0000006", "034placeholder000000010")
	// The end state the orphan arm and the manual unlock leave.
	wtGit(t, r.mainRoot, "worktree", "unlock", lane.lanePath)

	var siblingWon atomic.Bool
	withWorktreeGitRunner(t, lane.delegateSess, func(_ context.Context, inner worktree.GitRunner, args []string) (string, error, bool) {
		if len(args) >= 2 && args[0] == "worktree" && args[1] == "lock" && siblingWon.CompareAndSwap(false, true) {
			// The sibling launch takes the lane inside the loser's gap
			// with the tree's own marker, so the loser's real lock
			// following it refuses as already locked.
			if _, err := inner("worktree", "lock", "--reason", worktree.FormatDelegateMarker(lane.fixture.delegateID, lane.fixture.meta.ID), lane.lanePath); err != nil {
				return "", err, true
			}
		}
		return "", nil, false
	})

	err := lane.delegateSess.revalidateLaneForLaunch(lane.sharedDelegateID)
	if err != nil {
		t.Fatalf("a launch whose sibling won the shared lane failed: %v", err)
	}
	_, locked, reason := r.laneLocked(t, lane.lanePath)
	if !locked {
		t.Fatal("the shared lane is left unlocked")
	}
	m, ok := worktree.ParseMarker(reason)
	if !ok || m.DelegateID != lane.fixture.delegateID || m.SessionID != lane.fixture.meta.ID {
		t.Fatalf("shared lane's lock = %q, want the lane-owning delegate's marker naming its parent session", reason)
	}
}

// spawnRetainedDelegateLane builds the smallest tree the orphan arm can
// misjudge: one isolation delegate whose lane is locked under its parent's
// marker and whose first turn finished, leaving the delegate retained and the
// parent idle. No other child exists, so nothing in the tree can refresh the
// parent's activity evidence on its own. The fixture lives in the repo
// harness's state dir, so the harness session's prune reads the same parent
// evidence the arm reads.
func spawnRetainedDelegateLane(t *testing.T, r *wtRepo, laneName, standInDlg, standInSID string, turns ...func(llm.Request) llm.Response) (coldDelegateFixture, *Session, string) {
	t.Helper()
	var lanePath string
	fixture := newColdDelegateFixtureConfiguredInState(t, "", r.stateDir, func(d *delegatestore.Descriptor) {
		d.Isolation = "worktree"
		d.ToolNameCeiling = []string{"communicate", "delegate", "shell"}
		d.DelegationAllowance = 1
		lanePath = r.delegateLane(t, laneName, standInDlg, standInSID)
		d.WorkingDir = lanePath
	})
	root, err := restoreDelegateResourceBootstrapSessionWithTestConfig(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir, testConfig{
		sandboxProber:              unsandboxedProber(fixture.workspace),
		disableDelegateIdleRelease: true,
	})
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	t.Cleanup(root.Close)
	// The lane ends locked under the real delegate's marker, the state a
	// live parent's isolation spawn leaves.
	wtGit(t, r.mainRoot, "worktree", "unlock", lanePath)
	wtGit(t, r.mainRoot, "worktree", "lock", "--reason", worktree.FormatDelegateMarker(fixture.delegateID, fixture.meta.ID), lanePath)
	finish := func(llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	}
	// The retained delegate's follow-up turns are scripted up front: the
	// fake adapter serves its steps by a cursor that survives reassignment,
	// so a later slice replacement after the cursor would never be served.
	// A turn that ends on its own final response never consumes the trailing
	// steps; a tool-calling one answers its result with them, and the second
	// trailing finish covers any completion nudge that follows.
	steps := []func(llm.Request) llm.Response{finish}
	steps = append(steps, turns...)
	trailingFinishes := []func(llm.Request) llm.Response{finish, finish}
	steps = append(steps, trailingFinishes...)
	fixture.adapter.setSteps(steps)
	first := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "first turn", 10_000)
	if first.result.Err != nil || first.commit == nil {
		t.Fatalf("first send: %+v", first.result)
	}
	// Acknowledge the report the way the parent's delegate_send does, or the
	// finished generation never finalizes and no later start is admitted.
	plans, err := first.commit.Complete(true)
	if err != nil {
		t.Fatalf("acknowledge the first turn: %v", err)
	}
	if err := root.executeDelegateMutationPlans(plans); err != nil {
		t.Fatalf("apply the first turn's acknowledgment: %v", err)
	}
	return fixture, root, lanePath
}

// captureDue reports whether a polling wait has reached the last second of its
// testwait budget, when the failure testwait is about to print is fixed. A cond
// whose failure text shells out to git, or reads the whole adapter script, runs
// that capture only then rather than on every poll.
func captureDue(t *testing.T, start time.Time) bool {
	t.Helper()
	return testwait.Budget(t)-time.Since(start) <= time.Second
}

// awaitActivityPublishFloor waits out the activity coalescer's window on the
// delegate's row: a report inside it advances the activity clock but publishes
// nothing, so its lane-evidence refresh rides the next publication. Waiting
// here establishes only that a later report is publication-eligible; it does
// not prove the freshness a test then observes is that report's, because the
// evidence ticker can refresh the same mtime.
func awaitActivityPublishFloor(t *testing.T, controller *delegateTreeController, delegateID string) {
	t.Helper()
	testwait.UntilSeen(t, "the delegate's activity publication floor to clear", func() (bool, string) {
		controller.mu.Lock()
		var published time.Time
		if live := controller.live[delegateID]; live != nil {
			published = live.activityPublishedAt
		}
		elapsed := controller.now().Sub(published)
		controller.mu.Unlock()
		return elapsed >= delegateActivityPublishInterval, elapsed.Round(time.Millisecond).String()
	})
}

// The released inherited lane is re-taken before the shared child's turn
// runs, and the wake counts as activity of the session the lane's marker
// names — the parent the orphan reclaim consults — not of the delegate
// driving the wake.
func TestDelegateWakeReLocksUnlockedInheritedLaneAndRecordsOwnerActivity(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	lane := spawnSharedDescendantLane(t, r, "wake-inherited-relock", "dlg_waketest0000004", "034placeholder000000008")
	// The parent's evidence is long-stale: the shared child's wake runs on the
	// delegate's machinery and touches no parent transcript of its own.
	parentTranscript := schema.SessionTranscriptPath(lane.fixture.stateDir, lane.fixture.meta.ID)
	stale := time.Now().Add(-30 * 24 * time.Hour)
	if err := os.Chtimes(parentTranscript, stale, stale); err != nil {
		t.Fatalf("backdate the parent's transcript: %v", err)
	}
	// The end state the orphan arm and the manual unlock leave.
	wtGit(t, r.mainRoot, "worktree", "unlock", lane.lanePath)

	// A not-launched drive is a retryable result in production — the caller
	// re-drives at the next loop boundary — and a loaded shard can decline a
	// launch for a reason that clears on its own. The wait re-drives until
	// the launch takes: the outcome assertions below cannot be satisfied
	// without one, and a decline that never clears fails with the state that
	// caused it. The lane-validation probe is not replayed for that report:
	// it refreshes the parent's evidence, the very signal asserted below.
	launchStart := time.Now()
	testwait.UntilSeen(t, "the shared child's notification drive to launch", func() (bool, string) {
		lane.fixture.adapter.setSteps([]func(llm.Request) llm.Response{lane.finish})
		if lane.delegateSess.driveSubagentNotificationTurn(lane.sharedSub) {
			return true, ""
		}
		if !captureDue(t, launchStart) {
			return false, ""
		}
		shared := lane.sharedSub
		shared.mu.Lock()
		closed, running, driving := shared.closed, shared.running, shared.driving
		shared.mu.Unlock()
		_, locked, reason := r.laneLocked(t, lane.lanePath)
		// Reproduce the drive's own preconditions, in its order, so the
		// failure names the one that declined: the drive's boolean cannot.
		mutRelease, mutErr := lane.delegateSess.beginRetirementMutation("delegate_drive")
		if mutErr == nil {
			mutRelease()
		}
		driveSlot, driveSlotOK := lane.delegateSess.reserveDriveSlot()
		if driveSlotOK {
			driveSlot.Release()
		}
		lane.delegateSess.mu.Lock()
		driverClosing := lane.delegateSess.closingOrClosedLocked()
		lane.delegateSess.mu.Unlock()
		return false, fmt.Sprintf("lane locked=%v reason=%q, sub closed=%v running=%v driving=%v; retirement mutation=%v, drive slot=%v, driver closing=%v",
			locked, reason, closed, running, driving, mutErr, driveSlotOK, driverClosing)
	})

	_, locked, reason := r.laneLocked(t, lane.lanePath)
	if !locked {
		t.Fatal("shared descendant's turn launched without the inherited lane re-locked")
	}
	m, ok := worktree.ParseMarker(reason)
	if !ok || m.DelegateID != lane.fixture.delegateID || m.SessionID != lane.fixture.meta.ID {
		t.Fatalf("re-locked lane's lock = %q, want the lane-owning delegate's marker naming its parent session", reason)
	}
	info, err := os.Stat(parentTranscript)
	if err != nil {
		t.Fatalf("stat the parent's transcript: %v", err)
	}
	if !info.ModTime().After(stale) {
		t.Fatal("the lane owner's activity evidence was not refreshed by the wake")
	}
}

// The inactivity verdict is a point-in-time claim, and the parent can resume
// between the eligibility check and the lock release — its revival adopts the
// marker in place, writing nothing the release's marker comparison could
// notice. The release therefore re-verifies the parent's inactivity while the
// claim holds the lock, and a parent that woke has its lock put back,
// untouched, with the lane reported skipped.
func TestWorktreeSweep_OrphanArmRestoresWhenParentWakesDuringRelease(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	const parentSID = "034foreignstale0000000000004"
	const dlg = "dlg_034foreignstale000004"
	lane := r.delegateLane(t, "orphan-wakes-mid-release", dlg, parentSID)
	seedOrphanParent(t, r, parentSID, dlg, "", time.Now().Add(-30*24*time.Hour))
	// The parent resumes inside the release window: the seam fires after the
	// eligibility plan, before the lock is claimed. A resume leaves the same
	// fresh-transcript signal here.
	var wakeErr error
	r.s.worktree.Seams.BeforeStrandedMarkerRelease = func(lanePath string) {
		if lanePath != lane {
			return
		}
		wakeErr = os.Chtimes(schema.SessionTranscriptPath(r.stateDir, parentSID), time.Now(), time.Now())
	}

	out, err := r.sweepOrphanedOp(t, 7)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if wakeErr != nil {
		t.Fatalf("wake the parent: %v", wakeErr)
	}
	if findSweepEntry(t, sweepEntries(t, out, "removed"), "orphan-wakes-mid-release") != nil {
		t.Fatalf("a resumed parent's lane was collected: %+v", out)
	}
	if e := findSweepEntry(t, sweepEntries(t, out, "unlocked"), "orphan-wakes-mid-release"); e != nil {
		t.Fatalf("a resumed parent's lane was reported unlocked: %+v", e)
	}
	if _, locked, reason := r.laneLocked(t, lane); !locked {
		t.Errorf("the resumed parent's lock was not restored: %q", reason)
	}
}

// A child-only wake is still parent activity, and it must not cost the lane.
// A notification drive runs the child's turn on the parent's own machinery,
// and a daemon from before the activity refresh leaves the parent's
// inactivity evidence stale even while the tree is demonstrably alive — its
// wake just ran. The parent's held livelock, not a release-window interleave,
// is the protection: a live owner's lane is never planned for release, so no
// release exists for a wake to race, and the prune leaves the tree's own
// machinery unharmed.
func TestWorktreeSweep_OrphanArmSparesLiveOwnerWhileWakeRuns(t *testing.T) {
	t.Parallel()
	requireSessionLivelock(t)
	r := newWorktreeRepo(t)
	var lanePath string
	// One state root, the shipped shape: the arm resolves a foreign parent's
	// evidence through the pruning session's state dir, so the parent must
	// live in that same root for the prune to see it at all. The fixture
	// bootstraps the parent straight into the pruning session's root.
	fixture := newColdDelegateFixtureConfiguredInState(t, "", r.stateDir, func(d *delegatestore.Descriptor) {
		d.Isolation = "worktree"
		lanePath = r.delegateLane(t, "orphan-wake-interleaved", "dlg_waketest0000002", "034placeholder000000006")
		d.WorkingDir = lanePath
	})
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, r.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()
	wtGit(t, r.mainRoot, "worktree", "unlock", lanePath)
	wtGit(t, r.mainRoot, "worktree", "lock", "--reason", worktree.FormatDelegateMarker(fixture.delegateID, fixture.meta.ID), lanePath)
	// The sidecar must name the same delegate the marker does, or the sweep's
	// provenance check refuses the lane before the release.
	if err := worktree.UpdateSidecar(r.metaDir(t, r.canonicalMain(t)), "orphan-wake-interleaved", func(sc *worktree.Sidecar) {
		sc.DelegateID = fixture.delegateID
	}); err != nil {
		t.Fatalf("align the sidecar's delegate: %v", err)
	}
	finish := func(llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	}
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{finish})
	first := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "first turn", 10_000)
	if first.result.Err != nil {
		t.Fatalf("first send: %v", first.result.Err)
	}
	settleSendDelivery(t, root, first)
	sub := root.subagents.get(fixture.childID)
	if sub == nil || sub.sess == nil {
		t.Fatalf("delegate %s is not retained after its run", fixture.childID)
	}
	// The tree's own wake runs on the parent's machinery: the drive launches
	// the child's notification turn, and its launch refresh and reports are
	// the parent's activity evidence. The turn must finish before the
	// evidence is backdated, so the backdate is the last write the evidence
	// carries — the shape a daemon from before the activity refresh leaves
	// behind.
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{finish})
	driveDone := make(chan bool, 1)
	go func() { driveDone <- root.driveSubagentNotificationTurn(sub) }()
	select {
	case drove := <-driveDone:
		if !drove {
			t.Fatal("the tree's own notification wake did not drive its turn")
		}
	case <-time.After(testwait.Budget(t)):
		t.Fatal("the notification drive never reported its handoff")
	}
	testwait.Until(t, "the wake's drive turn to finish", func() bool {
		sub.mu.Lock()
		defer sub.mu.Unlock()
		return !sub.driving
	})
	// The parent session now looks long-idle — the inactivity evidence the
	// arm reads is stale while the tree is demonstrably alive, its wake just
	// run. The parent's held livelock, not a release-window interleave, is
	// the protection: a live owner's lane is never planned for release, so
	// no release exists for a wake to race, and the prune leaves the tree's
	// own machinery unharmed. The release seam is the tripwire: no release
	// may even be attempted for a live owner's lane.
	parentTranscript := schema.SessionTranscriptPath(fixture.stateDir, fixture.meta.ID)
	stale := time.Now().Add(-30 * 24 * time.Hour)
	if err := os.Chtimes(parentTranscript, stale, stale); err != nil {
		t.Fatalf("backdate the parent's transcript: %v", err)
	}
	releaseAttempted := false
	r.s.worktree.Seams.BeforeStrandedMarkerRelease = func(p string) {
		if p == lanePath {
			releaseAttempted = true
		}
	}

	out, err := r.sweepOrphanedOp(t, 7)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if releaseAttempted {
		t.Fatal("a live owner's lane was planned for release on stale-evidence inactivity")
	}
	if findSweepEntry(t, sweepEntries(t, out, "removed"), "orphan-wake-interleaved") != nil {
		t.Fatalf("a live owner's running lane was collected: %+v", out)
	}
	if e := findSweepEntry(t, sweepEntries(t, out, "unlocked"), "orphan-wake-interleaved"); e != nil {
		t.Fatalf("a live owner's running lane was reported unlocked: %+v", e)
	}
	if _, locked, reason := r.laneLocked(t, lanePath); !locked {
		t.Errorf("the live owner's lock was not kept: %q", reason)
	}
}

// The evidence tickers fire every second, so the transcript rewrite is the
// hot path for a busy tree — and the mtime is the change stamp every reader
// downstream keys on: a same-size mtime move makes the foldcache refold a
// session's whole transcript and the hub's message search reindex. A
// transcript already touched within the refresh floor is as fresh as every
// consumer's threshold needs, so the rewrite must leave it alone, while a
// stale transcript is still rewritten immediately.
func TestRefreshActivityEvidenceLeavesFreshTranscriptAlone(t *testing.T) {
	t.Parallel()
	fixture := newColdDelegateFixtureConfigured(t, "", func(d *delegatestore.Descriptor) {})
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()
	finish := func(llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	}
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{finish})
	first := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "first turn", 10_000)
	if first.result.Err != nil || first.commit == nil {
		t.Fatalf("first send: %+v", first.result)
	}
	settleSendDelivery(t, root, first)

	transcript := schema.SessionTranscriptPath(fixture.stateDir, fixture.meta.ID)
	stale := time.Now().Add(-30 * 24 * time.Hour)
	if err := os.Chtimes(transcript, stale, stale); err != nil {
		t.Fatalf("backdate the transcript: %v", err)
	}
	root.refreshActivityEvidence(fixture.meta.ID)
	info, err := os.Stat(transcript)
	if err != nil {
		t.Fatalf("stat the transcript: %v", err)
	}
	if !info.ModTime().After(stale) {
		t.Fatal("a transcript idle past the floor was not refreshed")
	}

	// Inside the floor the mtime is the readers' change stamp: the refresh
	// must not move it.
	recent := time.Now().Add(-2 * time.Second)
	if err := os.Chtimes(transcript, recent, recent); err != nil {
		t.Fatalf("freshen the transcript: %v", err)
	}
	root.refreshActivityEvidence(fixture.meta.ID)
	info, err = os.Stat(transcript)
	if err != nil {
		t.Fatalf("stat the transcript: %v", err)
	}
	if !info.ModTime().Equal(recent) {
		t.Fatal("a transcript inside the refresh floor had its mtime rewritten")
	}
}

// A settled delegate that holds a running background job produces no turn,
// drain, or phase report for as long as the job waits silently — every
// existing evidence carrier is gone — so the lane's marker parent would go
// stale enough for a foreign prune to release the lane under the running
// job. The job itself must hold the evidence: the hold starts with the first
// running managed job and is released when the last one leaves the running
// set.
func TestWorktreeSweep_OrphanArmSparesLaneWhileSettledJobRuns(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	fixture, root, lanePath := spawnRetainedDelegateLane(t, r, "settled-job-lane", "dlg_orphanactive000004", "034orphanactive000004")
	parentTranscript := schema.SessionTranscriptPath(fixture.stateDir, fixture.meta.ID)
	sub := root.subagents.get(fixture.childID)
	if sub == nil || sub.sess == nil {
		t.Fatalf("delegate %s is not retained", fixture.childID)
	}
	child := sub.sess
	// The controller refuses shell work on a settled delegate's stale
	// lease, so a live job on a settled child is always one a run started
	// and outlived — the shape the job manager's start hook and the last
	// completion's finish hook manage, both scoped to the job's life, not
	// the run's. Engage the hold the way the start hook does.
	child.managedJobStarted()

	// The marker parent has now been idle past the operator's threshold —
	// the only live work is the settled child's running job.
	stale := time.Now().Add(-30 * 24 * time.Hour)
	if err := os.Chtimes(parentTranscript, stale, stale); err != nil {
		t.Fatalf("backdate the parent's transcript: %v", err)
	}

	// The job's own hold must keep the evidence fresh through the silent
	// wait.
	testwait.Until(t, "the settled background job to keep the lane owner's evidence fresh", func() bool {
		info, err := os.Stat(parentTranscript)
		return err == nil && info.ModTime().After(stale)
	})

	// A foreign session's prune — armed with a threshold the backdate
	// crosses but the refresh does not — must not release or collect the
	// lane while the job is still running.
	requireLaneSpared(t, r, "settled-job-lane", lanePath, fixture)

	// The last job ends and the hold is released with it — no ticker
	// outlives the last running job.
	child.managedJobFinished()
	child.laneEvidenceMu.Lock()
	jobs, stop := child.laneEvidenceJobs, child.laneEvidenceStop
	child.laneEvidenceMu.Unlock()
	if jobs != 0 || stop != nil {
		t.Fatalf("the finished job left its evidence hold behind: jobs=%d stop=%v", jobs, stop != nil)
	}
}

// A notification drive whose lane revalidation refuses — the lane removed,
// foreign-held, or unverifiable — can never deliver the notification it was
// kicked for, and the child's settled run gives the drain's grace machinery
// nothing to arm on. Without a stamp the drain keeps counting the queued
// notification as deliverable work and blocks until its context is
// cancelled; the refusal must mark the child given-up so the drain's
// liveness walks skip it, and a later revive that revalidates the lane
// successfully clears the stamp.
func TestDrainSkipsChildWhoseLaneRefusedDriveValidation(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	gate := t.TempDir()
	entered := gate + "/job-entered"
	release := gate + "/job-release"
	blockCmd := "sh -c 'touch " + entered + "; while [ ! -e " + release + " ]; do sleep 0.2; done'"
	args, err := json.Marshal(map[string]any{"command": blockCmd, "mode": "background"})
	if err != nil {
		t.Fatalf("marshal shell args: %v", err)
	}
	bgCall := func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(llm.ToolCallData{ID: "call_bg_shell", Name: "shell", Arguments: args, Type: "function"})
	}
	report := func(llm.Request) llm.Response {
		return quietYieldResponse("refused-drive-report", `{"content":"done"}`)
	}
	fixture, root, lanePath := spawnRetainedDelegateLane(t, r, "refused-drive-lane", "dlg_orphanactive000005", "034orphanactive0005", bgCall, report)

	// The child's turn spawns the background job and finishes; cancelling the
	// generation's send ctx settles it the way every bounded drain ctx does
	// in a real tree, leaving the job running with no generation, no drain,
	// and a settled child.
	sendCtx, sendCancel := context.WithCancel(context.Background())
	defer sendCancel()
	sendOutcome := make(chan delegateSendOutcome, 1)
	go func() {
		sendOutcome <- (delegateRuntime{owner: root}).send(sendCtx, fixture.delegateID, "background work", 60_000)
	}()
	testwait.Until(t, "the background job to start and its turn to finish", func() bool {
		if _, err := os.Stat(entered); err != nil {
			return false
		}
		return len(fixture.adapter.Requests()) >= 3
	})
	sendCancel()
	select {
	case <-sendOutcome:
	case <-time.After(testwait.Budget(t)):
		t.Fatal("the cancelled send never settled")
	}

	// A foreign session takes the lane before the job completes, so the
	// completion's wake cannot re-take it: every revalidation the wake and
	// the drain would run now refuses.
	const foreignSID = "034somebodyelse00000000009"
	wtGit(t, r.mainRoot, "worktree", "unlock", lanePath)
	wtGit(t, r.mainRoot, "worktree", "lock", "--reason", worktree.FormatSessionMarker(foreignSID), lanePath)

	// The job finishes and arms its completion attention on the settled
	// child. The attention can never be delivered while the lane is
	// foreign-held, and the child's settled run gives the drain's grace
	// machinery nothing to arm on — without a stamp the drain keeps counting
	// the owed attention as deliverable work.
	if err := os.WriteFile(release, nil, 0o644); err != nil {
		t.Fatalf("release the background job: %v", err)
	}
	testwait.Until(t, "the finished job to arm its completion attention", func() bool {
		sub := root.subagents.get(fixture.childID)
		if sub == nil || sub.sess == nil {
			return false
		}
		ids, err := sub.sess.pendingDelegateAttentionIDs()
		return err == nil && len(ids) > 0
	})

	drainCtx, drainCancel := context.WithTimeout(context.Background(), testwait.Budget(t))
	defer drainCancel()
	if _, err := root.DrainJobTree(drainCtx); err != nil {
		t.Fatalf("the drain blocked on a child whose lane refused revalidation: %v", err)
	}

	// The refused child is stamped given-up — the gate every drain walk and
	// drive loop reads — and the foreign lock was never displaced.
	if !root.childDriveGated(fixture.childID) {
		t.Fatal("a refused lane validation left the child counted as deliverable drain work")
	}
	_, locked, reason := r.laneLocked(t, lanePath)
	if !locked {
		t.Fatalf("the drain displaced the foreign lock: %q", reason)
	}
	if m, ok := worktree.ParseMarker(reason); !ok || m.SessionID != foreignSID {
		t.Fatalf("foreign lock = %q, want the other session's marker", reason)
	}
}

// The evidence a live tree refreshes is only as fresh as the refresh floor:
// a positive orphaned_delegate_days shorter than that window could judge a
// running delegate's parent inactive on evidence the tree is still within
// its rights to leave untouched, and release the lane under the running
// work. The tool must refuse such a threshold before touching any lane.
func TestWorktreeSweepRefusesSubMinuteOrphanThreshold(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	if _, err := r.sweepOrphanedOp(t, 0.0001); err == nil {
		t.Fatal("a sub-minute orphan threshold was accepted")
	}
	// A supported threshold still runs the prune.
	if _, err := r.sweepOrphanedOp(t, 7); err != nil {
		t.Fatalf("a supported orphan threshold was refused: %v", err)
	}
}

// An ordinary within-bound foreground shell completes inline and discards
// its delayed job — the ephemeral branch of the complete-or-handle settle —
// and that discard must release the evidence hold the job's start took, or
// every small foreground command leaks a ticking hold for the rest of the
// session, holding a retained child's lane falsely active.
func TestDiscardedShellResultReleasesEvidenceHold(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	args, err := json.Marshal(map[string]any{"command": "true"})
	if err != nil {
		t.Fatalf("marshal shell args: %v", err)
	}
	fgCall := func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(llm.ToolCallData{ID: "call_fg_true", Name: "shell", Arguments: args, Type: "function"})
	}
	fixture, root, lanePath := spawnRetainedDelegateLane(t, r, "inline-discard-lane", "dlg_orphanactive000006", "034orphanactive0006", fgCall)
	second := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "run a small command", 10_000)
	if second.result.Err != nil || second.commit == nil {
		t.Fatalf("the small-command send: %+v", second.result)
	}
	settleSendDelivery(t, root, second)
	sub := root.subagents.get(fixture.childID)
	if sub == nil || sub.sess == nil {
		t.Fatalf("delegate %s is not retained", fixture.childID)
	}
	child := sub.sess
	child.laneEvidenceMu.Lock()
	jobs, stop := child.laneEvidenceJobs, child.laneEvidenceStop
	child.laneEvidenceMu.Unlock()
	if jobs != 0 || stop != nil {
		t.Fatalf("an inline-discarded shell left its evidence hold behind: jobs=%d stop=%v", jobs, stop != nil)
	}
	_, locked, reason := r.laneLocked(t, lanePath)
	if !locked {
		t.Fatalf("the retained child's lane lost its lock: %q", reason)
	}
}

// The accepted orphan threshold must sit above the whole refresh cadence —
// the floor plus the tick interval and margin — or a prune armed at the
// a live tree's evidence as long-idle.
func TestOrphanThresholdMinimumCoversRefreshCadence(t *testing.T) {
	t.Parallel()
	// The minimum is not just the floor: a tick observing a transcript aged
	// just inside the floor skips it, and the refresh lands on the next
	// tick, so the accepted minimum must clear the floor by more than a
	// full tick.
	floorPlusTick := (activityEvidenceRefreshFloor + delegateActivityPublishInterval).Hours() / 24
	if minOrphanedDelegateDays <= floorPlusTick {
		t.Fatalf("the accepted minimum %.6g days does not exceed the refresh floor plus one tick %.6g days", minOrphanedDelegateDays, floorPlusTick)
	}

	// The cadence delivers its side of the bound: a live tree's evidence,
	// aged past the floor, is refreshed on the next tick — never older than
	// the cadence allows. The child's evidence ticker runs on a fake clock,
	// so only one tick interval of fake time passes before the refresh.
	r := newWorktreeRepo(t)
	fixture, root, _ := spawnRetainedDelegateLane(t, r, "cadence-lane", "dlg_orphanactive000007", "034orphanactive0007")
	sub := root.subagents.get(fixture.childID)
	if sub == nil || sub.sess == nil {
		t.Fatalf("delegate %s is not retained", fixture.childID)
	}
	child := sub.sess
	// The clock is swapped only once the child's run and its detached namer
	// have settled, so nothing reads it concurrently.
	waitForStableSupervisionRun(t, root, fixture.childID)
	clk := agenttest.NewFakeClockAt(time.Now())
	child.clock = clk
	child.managedJobStarted()
	defer child.managedJobFinished()
	clk.BlockUntil(1)
	transcript := schema.SessionTranscriptPath(fixture.stateDir, fixture.meta.ID)
	aged := time.Now().Add(-(activityEvidenceRefreshFloor + 2*delegateActivityPublishInterval))
	if err := os.Chtimes(transcript, aged, aged); err != nil {
		t.Fatalf("age the parent's transcript past the floor: %v", err)
	}
	clk.Advance(delegateActivityPublishInterval)
	testwait.Until(t, "evidence aged past the floor to be refreshed by the next tick", func() bool {
		info, err := os.Stat(transcript)
		return err == nil && info.ModTime().After(aged)
	})
}

// A shell whose start event persists locally but fails to forward is
// removed by commitDelayedShell itself — the one running-set exit the
// discard path does not cover — and that removal must release the evidence
// hold the job's start took.
func TestFailedShellStartForwardReleasesEvidenceHold(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	fixture, root, _ := spawnRetainedDelegateLane(t, r, "failed-forward-lane", "dlg_orphanactive000008", "034orphanactive0008")
	sub := root.subagents.get(fixture.childID)
	if sub == nil || sub.sess == nil {
		t.Fatalf("delegate %s is not retained", fixture.childID)
	}
	child := sub.sess
	jm := child.jobManager
	// Take the job manager out of the delegate shell-work accounting (its
	// settled lease cannot admit new shell work) and rig the start event's
	// forward to fail while its local durable write still succeeds.
	jm.mu.Lock()
	jm.beginShell = nil
	jm.forward = func(jobstore.Event) error { return errors.New("forward unavailable") }
	jm.mu.Unlock()
	run, err := jm.newDelayedShell(shelltool.Request{Command: "true", Background: true})
	if err != nil {
		t.Fatalf("start the delayed shell: %v", err)
	}
	if err := jm.commitDelayedShell(run); !errors.Is(err, errDelayedShellStartForwardFailed) {
		t.Fatalf("the rigged forward did not fail the commit: %v", err)
	}
	child.laneEvidenceMu.Lock()
	jobs, stop := child.laneEvidenceJobs, child.laneEvidenceStop
	child.laneEvidenceMu.Unlock()
	if jobs != 0 || stop != nil {
		t.Fatalf("a failed start forward left its evidence hold behind: jobs=%d stop=%v", jobs, stop != nil)
	}
}
