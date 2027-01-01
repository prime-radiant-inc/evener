package worktree

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/gittest"
)

// TestDecideEveryCell enumerates every cell of the §5 lock state machine table
// — 15 events × 4 states = 60 cells — one explicit case each, with a comment
// citing the table row (and the body-text section that governs the split of
// the table's single "own marker" column into OwnSession/OwnDelegate). This is
// the review artifact for Task 9: each expected action is the verbatim table
// cell, with unreachable "—" cells failing safe to ActRefuse.
func TestDecideEveryCell(t *testing.T) {
	cases := []struct {
		ev   LockEvent
		st   LockState
		want LockAction
		why  string
	}{
		// Row "create (new worktree)": unlocked → atomic add --lock; locked
		// states are "—" (branch-exists error fired earlier; the tree does not
		// exist yet).
		{EvCreate, Unlocked, ActAtomicAddLock, "create/unlocked: atomic add --lock --reason"},
		{EvCreate, OwnSession, ActRefuse, "create/own: — unreachable"},
		{EvCreate, OwnDelegate, ActRefuse, "create/own-dlg: — unreachable"},
		{EvCreate, Foreign, ActRefuse, "create/foreign: — unreachable"},

		// Row "leave old worktree (switch-away, create-away, exit, clean
		// close)": unlocked → no-op; own marker → unlock; foreign → leave
		// untouched. OwnDelegate is a live lane of ours → left untouched like
		// foreign (§3 step 7; §7 clean close).
		{EvLeave, Unlocked, ActNone, "leave/unlocked: no-op"},
		{EvLeave, OwnSession, ActUnlock, "leave/own: unlock"},
		{EvLeave, OwnDelegate, ActNone, "leave/own-dlg: live lane, leave untouched (foreign col)"},
		{EvLeave, Foreign, ActNone, "leave/foreign: leave untouched"},

		// Row "enter (switch by name, or by path resolving managed)":
		// unlocked → lock; own → adopt (incl. crash residue); foreign → refuse.
		// §4 switch step 2: a delegate marker → a delegate is rooted there →
		// refuse.
		{EvEnter, Unlocked, ActLock, "enter/unlocked: lock"},
		{EvEnter, OwnSession, ActAdopt, "enter/own: adopt (incl. crash residue)"},
		{EvEnter, OwnDelegate, ActRefuse, "enter/own-dlg: live delegate lane → refuse (§9 Guards)"},
		{EvEnter, Foreign, ActRefuse, "enter/foreign: refuse"},

		// Row "switch to the worktree already occupied": own → no-op, lock
		// kept; unlocked and foreign are "—" (§4 switch step 1). Delegates
		// cannot switch, so OwnDelegate is unreachable too.
		{EvEnterCurrent, Unlocked, ActRefuse, "enter-current/unlocked: — unreachable"},
		{EvEnterCurrent, OwnSession, ActNone, "enter-current/own: no-op, lock kept"},
		{EvEnterCurrent, OwnDelegate, ActRefuse, "enter-current/own-dlg: unreachable (delegates cannot switch)"},
		{EvEnterCurrent, Foreign, ActRefuse, "enter-current/foreign: — unreachable"},

		// Row "restore landing in a managed worktree (exit, remove-current)":
		// unlocked → lock; own → adopt; foreign → warn + co-occupy. A restore
		// cannot be refused (§5 "Restores follow the same rule"); OwnDelegate
		// is not the session's own marker → warn + co-occupy.
		{EvRestoreLand, Unlocked, ActLock, "restore/unlocked: lock"},
		{EvRestoreLand, OwnSession, ActAdopt, "restore/own: adopt"},
		{EvRestoreLand, OwnDelegate, ActWarnCoOccupy, "restore/own-dlg: warn + co-occupy (foreign col; cannot refuse)"},
		{EvRestoreLand, Foreign, ActWarnCoOccupy, "restore/foreign: warn + co-occupy"},

		// Row "session init, launch cwd inside a managed worktree": unlocked →
		// lock; own → adopt (resumed same id); foreign → warn + co-occupy
		// (§5 occupancy locks).
		{EvInitInside, Unlocked, ActLock, "init/unlocked: lock"},
		{EvInitInside, OwnSession, ActAdopt, "init/own: adopt (resumed same id)"},
		{EvInitInside, OwnDelegate, ActWarnCoOccupy, "init/own-dlg: warn + co-occupy (foreign col)"},
		{EvInitInside, Foreign, ActWarnCoOccupy, "init/foreign: warn + co-occupy"},

		// Row "resume re-entry (§7)": unlocked → lock; own → adopt; foreign →
		// refuse re-entry, start at restore root + notice. Resume is the one
		// restore that can refuse; OwnDelegate is foreign to the resuming
		// session.
		{EvResumeReenter, Unlocked, ActLock, "resume/unlocked: lock"},
		{EvResumeReenter, OwnSession, ActAdopt, "resume/own: adopt (crash case)"},
		{EvResumeReenter, OwnDelegate, ActRefuseToRestoreRoot, "resume/own-dlg: refuse re-entry → restore root (foreign col)"},
		{EvResumeReenter, Foreign, ActRefuseToRestoreRoot, "resume/foreign: refuse re-entry → restore root + notice"},

		// Row "remove target, session not inside": unlocked → proceed; own →
		// unlock (crash residue) + proceed; foreign → refuse, force does not
		// override (§5 remove step 3). OwnDelegate is not our session marker →
		// refuse.
		{EvRemoveTarget, Unlocked, ActNone, "remove-target/unlocked: proceed"},
		{EvRemoveTarget, OwnSession, ActUnlockProceed, "remove-target/own: unlock crash residue + proceed"},
		{EvRemoveTarget, OwnDelegate, ActRefuse, "remove-target/own-dlg: not our session marker → refuse (§5 remove step 3)"},
		{EvRemoveTarget, Foreign, ActRefuse, "remove-target/foreign: refuse; force does not override"},

		// Row "remove target, session inside": unlocked → proceed; own →
		// unlock at the restore step; foreign → "—" (session inside holds its
		// own lock, §5 remove step 7).
		{EvRemoveCurrent, Unlocked, ActNone, "remove-current/unlocked: proceed"},
		{EvRemoveCurrent, OwnSession, ActUnlock, "remove-current/own: unlock at restore step"},
		{EvRemoveCurrent, OwnDelegate, ActRefuse, "remove-current/own-dlg: — unreachable"},
		{EvRemoveCurrent, Foreign, ActRefuse, "remove-current/foreign: — unreachable"},

		// Row "delegate creation (§9)": unlocked → atomic add --lock with
		// evener:dlg: marker; locked states are "—" (fresh delegate-id lane does
		// not exist yet).
		{EvDelegateCreate, Unlocked, ActAtomicAddLock, "dlg-create/unlocked: atomic add --lock evener:dlg:"},
		{EvDelegateCreate, OwnSession, ActRefuse, "dlg-create/own: — unreachable"},
		{EvDelegateCreate, OwnDelegate, ActRefuse, "dlg-create/own-dlg: — unreachable"},
		{EvDelegateCreate, Foreign, ActRefuse, "dlg-create/foreign: — unreachable"},

		// Row "delegate revival (delegate_send on a kept lane)": unlocked →
		// lock (evener:dlg:); own → adopt; foreign → refuse revival. Here "own
		// marker" is the delegate's own evener:dlg: (OwnDelegate); a plain
		// session marker means someone switched in → foreign → refuse (§7, §9).
		{EvDelegateRevive, Unlocked, ActLock, "dlg-revive/unlocked: lock evener:dlg:"},
		{EvDelegateRevive, OwnSession, ActRefuse, "dlg-revive/own-session: someone switched in → refuse"},
		{EvDelegateRevive, OwnDelegate, ActAdopt, "dlg-revive/own-dlg: adopt our own dlg marker"},
		{EvDelegateRevive, Foreign, ActRefuse, "dlg-revive/foreign: refuse revival"},

		// Row "disposal, unchanged lane": unlocked → unlock (vacuous) →
		// remove; own → unlock → remove; foreign → "—" (the dlg lock is the
		// disposer's). Owner is OwnDelegate. Unlocked is crash residue: no lock
		// to release → ActNone (returning ActUnlock would drive `git worktree
		// unlock` on an unlocked tree = git fatal; the table's "vacuous" flags
		// this). §9 step 4 crash-window note.
		{EvDisposeUnchanged, Unlocked, ActNone, "dispose-unchanged/unlocked: vacuous unlock, proceed to remove"},
		{EvDisposeUnchanged, OwnSession, ActRefuse, "dispose-unchanged/own-session: not the disposer's dlg marker → —"},
		{EvDisposeUnchanged, OwnDelegate, ActUnlock, "dispose-unchanged/own-dlg: unlock → remove"},
		{EvDisposeUnchanged, Foreign, ActRefuse, "dispose-unchanged/foreign: — the dlg lock is the disposer's"},

		// Row "disposal, changed lane": unlocked → keep; own → unlock, keep;
		// foreign → "—". Owner is OwnDelegate; changed lanes stay resumable.
		{EvDisposeChanged, Unlocked, ActNone, "dispose-changed/unlocked: keep"},
		{EvDisposeChanged, OwnSession, ActRefuse, "dispose-changed/own-session: not the disposer's dlg marker → —"},
		{EvDisposeChanged, OwnDelegate, ActUnlock, "dispose-changed/own-dlg: unlock, keep"},
		{EvDisposeChanged, Foreign, ActRefuse, "dispose-changed/foreign: —"},

		// Row "release a delegate lane's lock (unlock, issue #481)": only the
		// delegate's own evener:dlg: marker is releasable. Unlocked has no lock
		// to release, a session marker is not the delegate's, and a foreign lock
		// is not ours to touch: all fail safe to ActRefuse.
		{EvUnlockDelegate, Unlocked, ActRefuse, "unlock/unlocked: no delegate marker to release → refuse"},
		{EvUnlockDelegate, OwnSession, ActRefuse, "unlock/own-session: not the delegate's dlg marker → refuse"},
		{EvUnlockDelegate, OwnDelegate, ActUnlock, "unlock/own-dlg: release the marker, keep the lane"},
		{EvUnlockDelegate, Foreign, ActRefuse, "unlock/foreign: not ours to touch → refuse"},

		// Row "prune candidate": unlocked → eligible (other conditions apply);
		// any locked → skip. Owner-independent (§5 prune sweep 1); the prune
		// sweep adds its own-marker residue exception.
		{EvSweepCandidate, Unlocked, ActNone, "sweep/unlocked: eligible, other conditions apply"},
		{EvSweepCandidate, OwnSession, ActSkip, "sweep/own-session: locked → skip"},
		{EvSweepCandidate, OwnDelegate, ActSkip, "sweep/own-dlg: locked → skip"},
		{EvSweepCandidate, Foreign, ActSkip, "sweep/foreign: locked → skip"},
	}

	if len(cases) != 15*4 {
		t.Fatalf("expected 60 cells (15 events × 4 states), enumerated %d", len(cases))
	}

	for _, c := range cases {
		got := Decide(c.ev, c.st)
		if got != c.want {
			t.Errorf("Decide(%s, %s) = %s, want %s — %s", c.ev, c.st, got, c.want, c.why)
		}
	}
}

// TestDecideTotalOutOfRange confirms Decide fails safe to ActRefuse (never
// panics) for out-of-range event and state ints — the brief's totality
// requirement. One out-of-range state per event covers every event's
// switch-on-state default (each already enumerates all 4 valid LockState
// values via TestDecideEveryCell, so only an out-of-range state can still
// reach that default).
func TestDecideTotalOutOfRange(t *testing.T) {
	cases := []struct {
		ev LockEvent
		st LockState
	}{
		{LockEvent(-1), Unlocked},
		{LockEvent(999), OwnSession},
		{EvCreate, LockState(999)},
		{EvLeave, LockState(999)},
		{EvEnter, LockState(-1)},
		{EvEnter, LockState(999)},
		{EvEnterCurrent, LockState(999)},
		{EvRestoreLand, LockState(999)},
		{EvInitInside, LockState(999)},
		{EvResumeReenter, LockState(999)},
		{EvRemoveTarget, LockState(999)},
		{EvRemoveCurrent, LockState(999)},
		{EvDelegateCreate, LockState(999)},
		{EvDelegateRevive, LockState(999)},
		{EvDisposeUnchanged, LockState(999)},
		{EvDisposeChanged, LockState(999)},
		{EvSweepCandidate, LockState(42)},
		{LockEvent(-7), LockState(-7)},
	}
	for _, c := range cases {
		if got := Decide(c.ev, c.st); got != ActRefuse {
			t.Errorf("Decide(%d, %d) = %s, want ActRefuse (fail safe)", c.ev, c.st, got)
		}
	}
}

// TestLockStateString, TestLockEventString, and TestLockActionString cover
// the three Stringer implementations (used in test failure messages and any
// future debug logging) for every named constant plus an out-of-range value,
// matching Decide's own fail-safe-default contract.
func TestLockStateString(t *testing.T) {
	cases := []struct {
		st   LockState
		want string
	}{
		{Unlocked, "Unlocked"},
		{OwnSession, "OwnSession"},
		{OwnDelegate, "OwnDelegate"},
		{Foreign, "Foreign"},
		{LockState(999), "LockState(?)"},
	}
	for _, c := range cases {
		if got := c.st.String(); got != c.want {
			t.Errorf("LockState(%d).String() = %q, want %q", c.st, got, c.want)
		}
	}
}

func TestLockEventString(t *testing.T) {
	cases := []struct {
		ev   LockEvent
		want string
	}{
		{EvCreate, "EvCreate"},
		{EvLeave, "EvLeave"},
		{EvEnter, "EvEnter"},
		{EvEnterCurrent, "EvEnterCurrent"},
		{EvRestoreLand, "EvRestoreLand"},
		{EvInitInside, "EvInitInside"},
		{EvResumeReenter, "EvResumeReenter"},
		{EvRemoveTarget, "EvRemoveTarget"},
		{EvRemoveCurrent, "EvRemoveCurrent"},
		{EvDelegateCreate, "EvDelegateCreate"},
		{EvDelegateRevive, "EvDelegateRevive"},
		{EvDisposeUnchanged, "EvDisposeUnchanged"},
		{EvDisposeChanged, "EvDisposeChanged"},
		{EvUnlockDelegate, "EvUnlockDelegate"},
		{EvSweepCandidate, "EvSweepCandidate"},
		{LockEvent(999), "LockEvent(?)"},
	}
	for _, c := range cases {
		if got := c.ev.String(); got != c.want {
			t.Errorf("LockEvent(%d).String() = %q, want %q", c.ev, got, c.want)
		}
	}
}

func TestLockActionString(t *testing.T) {
	cases := []struct {
		act  LockAction
		want string
	}{
		{ActNone, "ActNone"},
		{ActLock, "ActLock"},
		{ActAdopt, "ActAdopt"},
		{ActUnlock, "ActUnlock"},
		{ActUnlockProceed, "ActUnlockProceed"},
		{ActRefuse, "ActRefuse"},
		{ActWarnCoOccupy, "ActWarnCoOccupy"},
		{ActRefuseToRestoreRoot, "ActRefuseToRestoreRoot"},
		{ActSkip, "ActSkip"},
		{ActAtomicAddLock, "ActAtomicAddLock"},
		{LockAction(999), "LockAction(?)"},
	}
	for _, c := range cases {
		if got := c.act.String(); got != c.want {
			t.Errorf("LockAction(%d).String() = %q, want %q", c.act, got, c.want)
		}
	}
}

func TestClassifyReason(t *testing.T) {
	const (
		ownSID   = "01HXYZSESSION"
		otherSID = "01HXYZOTHER"
		ownDlg   = "dlg_01HXYZMINE"
		otherDlg = "dlg_01HXYZTHEIRS"
	)
	cases := []struct {
		name     string
		reason   string
		ownSID   string
		ownDlgID string
		want     LockState
	}{
		{
			name:   "own session marker",
			reason: FormatSessionMarker(ownSID),
			ownSID: ownSID,
			want:   OwnSession,
		},
		{
			name:     "own delegate marker",
			reason:   FormatDelegateMarker(ownDlg, ownSID),
			ownSID:   ownSID,
			ownDlgID: ownDlg,
			want:     OwnDelegate,
		},
		{
			name:   "another session's marker",
			reason: FormatSessionMarker(otherSID),
			ownSID: ownSID,
			want:   Foreign,
		},
		{
			name:     "another delegate's marker",
			reason:   FormatDelegateMarker(otherDlg, otherSID),
			ownSID:   ownSID,
			ownDlgID: ownDlg,
			want:     Foreign,
		},
		{
			// Our own session id parents this delegate lane, but it is NOT the
			// delegate we are acting as — a live lane of ours is foreign for
			// occupancy (§9 Guards; the brief's key nuance).
			name:     "our session but a different delegate",
			reason:   FormatDelegateMarker(otherDlg, ownSID),
			ownSID:   ownSID,
			ownDlgID: ownDlg,
			want:     Foreign,
		},
		{
			// A parent session (ownDlgID empty) meeting one of its delegates'
			// lanes: foreign — the parent cannot enter/switch a live lane.
			name:   "session actor meeting its own delegate lane",
			reason: FormatDelegateMarker(ownDlg, ownSID),
			ownSID: ownSID,
			want:   Foreign,
		},
		{
			name:   "reasonless lock (bare git worktree lock)",
			reason: "",
			ownSID: ownSID,
			want:   Foreign,
		},
		{
			name:   "non-evener garbage reason",
			reason: "held by hand",
			ownSID: ownSID,
			want:   Foreign,
		},
		{
			name:   "truncated delegate marker",
			reason: "evener:dlg:x",
			ownSID: ownSID,
			want:   Foreign,
		},
		{
			// Empty ownSID must never match a real (non-empty) session id.
			name:   "empty ownSID does not match",
			reason: FormatSessionMarker(ownSID),
			ownSID: "",
			want:   Foreign,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := ClassifyReason(c.reason, c.ownSID, c.ownDlgID); got != c.want {
				t.Errorf("ClassifyReason(%q, %q, %q) = %s, want %s", c.reason, c.ownSID, c.ownDlgID, got, c.want)
			}
		})
	}
}

// Git creates the registry and reports the effective marker after each edit.
func newLockedLane(t *testing.T, reason string) (main, lane string, files *execenv.LocalExecutionEnvironment) {
	t.Helper()
	main, lane = gittest.NewLinkedWorktree(t)
	gittest.Run(t, main, "worktree", "lock", "--reason", reason, lane)
	files = execenv.NewLocalExecutionEnvironment(main)
	t.Cleanup(files.Cleanup)
	return main, lane, files
}

func requireLaneMarker(t *testing.T, lane, want string) {
	t.Helper()
	out := gittest.Run(t, lane, "worktree", "list", "--porcelain")
	entry, ok := EntryAt(ParsePorcelain(out), lane)
	if !ok || entry.Locked != (want != "") || entry.LockReason != want {
		t.Fatalf("lane %q: listed=%v, locked=%v reason=%q, want marker %q", lane, ok, entry.Locked, entry.LockReason, want)
	}
}

// Releasing a marker needs the same write authority as the sandboxed
// `git worktree remove` that follows. Without it the marker stays put.
func TestReleaseStrandedOwnMarker_HonorsTheControlPolicy(t *testing.T) {
	t.Parallel()
	own := FormatSessionMarker("owner")
	main, lane, files := newLockedLane(t, own)
	policy, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeReadOnly}, sandbox.HostFacts{
		OS: "linux", Home: t.TempDir(), BwrapPath: "/usr/bin/bwrap", BwrapCapable: true, OverlaySupported: true,
	}, main)
	if err != nil {
		t.Fatal(err)
	}
	files.Sandbox = &policy
	if err := files.UseControlPolicy(main); err != nil {
		t.Fatal(err)
	}
	unexpected := func(s string) { t.Fatalf("unexpected handoff or warning: %s", s) }
	if released, err := ReleaseClaimedLock(files, lane, Marker{SessionID: "other"}, unexpected, nil, unexpected); released || err != nil {
		t.Fatalf("foreign marker reached the write probe: released=%v, err=%v", released, err)
	}
	var denied *sandbox.DeniedError
	if released, err := ReleaseClaimedLock(files, lane, Marker{SessionID: "owner"}, unexpected, nil, unexpected); released || !errors.As(err, &denied) {
		t.Fatalf("release = (%v, %v), want a control policy refusal", released, err)
	}
	if err := RewriteLaneLock(files, lane, own, FormatSessionMarker("replacement"), unexpected); !errors.As(err, &denied) {
		t.Fatalf("transfer = %v, want a control policy refusal", err)
	}
	requireLaneMarker(t, lane, own)
}

func TestClaimedLockRollback(t *testing.T) {
	t.Parallel()
	expected := Marker{SessionID: "parent", DelegateID: "delegate"}
	reason := FormatDelegateMarker(expected.DelegateID, expected.SessionID)
	lockedLane := func(t *testing.T) (lane, dir string, files *execenv.LocalExecutionEnvironment) {
		t.Helper()
		main, lane, files := newLockedLane(t, reason)
		dir, ok := RegistryEntry(main, CanonicalOrClean(lane))
		if !ok {
			t.Fatal("missing registry entry")
		}
		return lane, dir, files
	}
	for _, tc := range []struct {
		name, replacement string
		readError         bool
	}{
		{"different parent", FormatDelegateMarker(expected.DelegateID, "other") + "\n", false},
		{"different delegate", FormatDelegateMarker("other", expected.SessionID) + "\n", false},
		{"unreadable replacement", strings.Repeat("x", 1<<20), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lane, dir, files := lockedLane(t)
			locked := filepath.Join(dir, "locked")
			before := func(string) {
				if err := os.WriteFile(locked, []byte(tc.replacement), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			recheck := func() bool {
				t.Fatal("rechecked a replacement lock")
				return false
			}
			released, err := ReleaseClaimedLock(files, lane, expected, before, recheck, func(s string) { t.Error(s) })
			if released || (err != nil) != tc.readError {
				t.Fatalf("release = (%v, %v), want rollback with read error=%v", released, err, tc.readError)
			}
			if got, err := os.ReadFile(locked); err != nil || string(got) != tc.replacement {
				t.Fatalf("restored %d bytes: %v", len(got), err)
			}
		})
	}
	t.Run("a lock taken during recheck wins", func(t *testing.T) {
		main, lane, files := newLockedLane(t, reason)
		other := FormatSessionMarker("other")
		recheck := func() bool {
			gittest.Run(t, main, "worktree", "lock", "--reason", other, lane)
			return false
		}
		if released, err := ReleaseClaimedLock(files, lane, expected, nil, recheck, func(s string) { t.Error(s) }); released || err != nil {
			t.Fatalf("release = (%v, %v), want an abandoned release", released, err)
		}
		requireLaneMarker(t, lane, other)
	})
	for _, allow := range []bool{false, true} {
		name := "a missing claim prevents rollback"
		if allow {
			name = "a missing claim only warns after release"
		}
		t.Run(name, func(t *testing.T) {
			lane, dir, files := lockedLane(t)
			recheck := func() bool {
				claims, err := fs.Glob(os.DirFS(dir), "locked.orphan-release-*")
				if err != nil || len(claims) != 1 {
					t.Fatalf("claims = %v, %v", claims, err)
				}
				if err := os.Remove(filepath.Join(dir, claims[0])); err != nil {
					t.Fatal(err)
				}
				return allow
			}
			warnings := 0
			released, err := ReleaseClaimedLock(files, lane, expected, nil, recheck, func(string) { warnings++ })
			if allow {
				if !released || err != nil || warnings != 1 {
					t.Fatalf("release = (%v, %v), warnings = %d", released, err, warnings)
				}
			} else if released || !errors.Is(err, fs.ErrNotExist) || warnings != 0 {
				t.Fatalf("rollback = (%v, %v), warnings = %d", released, err, warnings)
			}
			requireLaneMarker(t, lane, "")
		})
	}
}

func TestRestoreLockMarkerAfterCollectionFailure(t *testing.T) {
	t.Parallel()
	owner := Marker{SessionID: "owner"}
	reason := FormatSessionMarker(owner.SessionID)
	main, lane, files := newLockedLane(t, reason)
	warn := func(s string) { t.Error(s) }
	if released, err := ReleaseClaimedLock(files, lane, owner, nil, nil, warn); !released || err != nil {
		t.Fatalf("release = (%v, %v)", released, err)
	}
	requireLaneMarker(t, lane, "")
	RestoreLockMarker(files, lane, reason, "stranded own", warn)
	requireLaneMarker(t, lane, reason)
	RestoreLockMarker(files, lane, FormatSessionMarker("older"), "stranded own", warn)
	requireLaneMarker(t, lane, reason)
	gittest.Run(t, main, "worktree", "unlock", lane)
	gittest.Run(t, main, "worktree", "remove", lane)
	RestoreLockMarker(files, lane, reason, "stranded own", warn)
	warnings := 0
	RestoreLockMarker(files, main, reason, "stranded own", func(string) { warnings++ })
	if warnings != 1 {
		t.Fatalf("invalid registry pointer produced %d warnings, want one", warnings)
	}
}
