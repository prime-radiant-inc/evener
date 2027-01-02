package agent

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/llm"
)

// These are integration tests for the manage_worktree switch and exit arms
// (spec §4). They reuse wtRepo/wtGit from
// session_tools_worktree_create_test.go.
//
// This file is MIXED across the two lane harnesses; see docs/developing-evener/testing.md for the
// rule. A test whose subject is evener's own decision-making — which refusal rung
// fires, its error text, the env-swap and restore-state bookkeeping, argument
// validation — runs on the scripted git boundary (scriptedLaneRepo, driven
// through wtRepo's shared operation helpers). These stay on real git because
// their subject IS git's observable behavior:
//
//   - the git-unavailable tests (TestWorktreeSwitch_*ErrorsWhenGitUnavailable,
//     TestLeaveCurrentWorktree_LockStateErrorPropagates,
//     TestWorktreeExit_LeaveCurrentErrorsWhenGitUnavailable) — the absence of a
//     git binary, which a scripted runner cannot express
//   - TestWorktreeSwitch_BetweenTwoManagedWorktrees,
//     TestWorktreeSwitch_ToCurrentIsNoOpLockKept,
//     TestWorktreeSwitch_ByPathInsideManagedDirGetsFullChoreographyLocked,
//     TestWorktreeCreateExitSwitch_RoundTripRelocks,
//     TestWorktreeExit_RestoresEnvClearsSavedEnvUnlocks,
//     TestWorktreeExit_RestoringIntoUnlockedManagedLaunchRootTakesLock — real
//     lock/unlock effects read back through real `--porcelain`
//   - TestWorktreeSwitch_ByPathSkipsMomentarilyAbsentPorcelainEntry — a real
//     prunable registry entry
//   - TestWorktreeSwitch_ByPathSymlinkedSpellingCanonicalizedAccept — git's own
//     canonical registry path vs a symlinked spelling
//   - TestWorktreeExit_RelockLockCommandFailsOnPermissionDenied — git's own
//     failure writing its "locked" marker file

// managedPath returns the path a managed worktree named name would live at
// for canonicalMain, matching worktreeRecordsRootForProject's derivation (stateDir set).
func (r *wtRepo) managedPath(t *testing.T, canonicalMain, name string) string {
	return filepath.Join(r.stateDir, "worktrees", resolvedProjectID(t, r.s.currentEnv(), canonicalMain), name)
}

// canonicalMain returns the symlink-resolved main repo root.
func (r *wtRepo) canonicalMain(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(r.mainRoot)
	if err != nil {
		t.Fatalf("EvalSymlinks main root: %v", err)
	}
	return root
}

// addSiblingWorktree creates a non-managed sibling worktree (never touched by
// manage_worktree) at a symlink-resolved temp path and returns its canonical
// path. Git canonicalizes worktree paths when it registers them (macOS
// t.TempDir() lands under /var, a symlink to /private/var), so the path must
// already be resolved here for later comparisons against switch results,
// WorkingDirectory(), or porcelain entries to line up — the same discipline
// canonicalMain applies to the main repo root.
func (r *wtRepo) addSiblingWorktree(t *testing.T, dirName, branch string) string {
	t.Helper()
	root := testfs.CanonicalTempDir(t)
	path := filepath.Join(root, dirName)
	wtGit(t, r.mainRoot, "worktree", "add", "-b", branch, path, r.head)
	return path
}

// switchOp drives the switch operation through the registered tool surface.
func (r *wtRepo) switchOp(t *testing.T, args map[string]any) (map[string]any, error) {
	t.Helper()
	rt := r.s.reg.Get("manage_worktree")
	if rt == nil {
		t.Fatal("registry is missing manage_worktree")
	}
	full := map[string]any{"operation": "switch"}
	maps.Copy(full, args)
	out, err := rt.Exec(t.Context(), r.s.currentEnv(), full)
	if err != nil {
		return nil, err
	}
	m, ok := out.(map[string]any)
	if !ok {
		t.Fatalf("switch result is %T, want map[string]any", out)
	}
	return m, nil
}

// exitOp drives the exit operation through the registered tool surface.
func (r *wtRepo) exitOp(t *testing.T) (map[string]any, error) {
	t.Helper()
	rt := r.s.reg.Get("manage_worktree")
	if rt == nil {
		t.Fatal("registry is missing manage_worktree")
	}
	out, err := rt.Exec(t.Context(), r.s.currentEnv(), map[string]any{"operation": "exit"})
	if err != nil {
		return nil, err
	}
	m, ok := out.(map[string]any)
	if !ok {
		t.Fatalf("exit result is %T, want map[string]any", out)
	}
	return m, nil
}

func (h *scriptedWorktreeSession) createExitedLane(t *testing.T, name string) string {
	t.Helper()
	path := scriptedCreate(t, h, name)
	h.exitToRoot(t)
	return path
}

// --- switch by name ---

// REAL git: every lock assertion here is read back out of git's own registry,
// and envInfo.GitBranch comes from a real git snapshot of the entered worktree.
func TestWorktreeSwitch_BetweenTwoManagedWorktrees(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepoWithConfig(t, SessionConfig{
		MaxSubagentDepth: 1,
		testOnly: testConfig{
			minimalSystemPrompt:         true,
			minimalWorktreeToolRegistry: true,
			noSyncJobStore:              true,
		},
	}, withEnvironmentSnapshot())
	resA, err := r.create(t, map[string]any{"name": "A"})
	if err != nil {
		t.Fatalf("create A: %v", err)
	}
	pathA := resA["path"].(string)

	if _, err := r.create(t, map[string]any{"name": "B"}); err != nil {
		t.Fatalf("create B: %v", err)
	}
	// create-away already unlocked A; sanity check before the switch under test.
	if r.porcelainEntry(t, pathA).Locked {
		t.Fatal("A unexpectedly still locked after create-away")
	}

	restoreBefore := r.s.worktree.RestoreEnv()
	if restoreBefore == nil || restoreBefore.WorkingDirectory() != r.mainRoot {
		t.Fatalf("saved restore env before switch = %v, want %s", restoreBefore, r.mainRoot)
	}

	out, err := r.switchOp(t, map[string]any{"name": "A"})
	if err != nil {
		t.Fatalf("switch to A: %v", err)
	}
	if out["path"] != pathA {
		t.Errorf("switch result path = %v, want %s", out["path"], pathA)
	}
	if out["branch"] != "A" {
		t.Errorf("switch result branch = %v, want A", out["branch"])
	}

	// Lock moved: A locked with our marker, B (the worktree we left) unlocked.
	eA := r.porcelainEntry(t, pathA)
	if !eA.Locked || eA.LockReason != worktree.FormatSessionMarker(r.s.id) {
		t.Errorf("A lock = (%v,%q), want locked with own marker", eA.Locked, eA.LockReason)
	}

	// envInfo refreshed: reflects branch A.
	if r.s.envInfo.GitBranch != "A" {
		t.Errorf("envInfo.GitBranch = %q, want A", r.s.envInfo.GitBranch)
	}
	if got := r.s.currentEnv().WorkingDirectory(); got != pathA {
		t.Errorf("currentEnv WorkingDirectory = %q, want %q", got, pathA)
	}

	// The saved restore env (from the very first create) is untouched by the
	// intermediate switch — still the original main root, not B.
	restoreAfter := r.s.worktree.RestoreEnv()
	if restoreAfter == nil || restoreAfter.WorkingDirectory() != r.mainRoot {
		t.Fatalf("saved restore env after switch = %v, want unchanged at %s", restoreAfter, r.mainRoot)
	}
}

// REAL git: the carrier must name the registered linked checkout that switch
// installed, and it must be observable only after currentEnv agrees with it.
func TestWorktreeSwitch_PublishesInstalledCWD(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	ctx := t.Context()
	changed := make(chan string, 8)
	r.s.ConsumeEventsLossless(func(ev events.SessionEvent) {
		if data, ok := ev.Data.(events.EnvironmentChangedData); ok {
			changed <- data.WorkingDir
		}
	}, func() {})
	nextCWD := func(stage string) string {
		t.Helper()
		select {
		case got := <-changed:
			return got
		case <-ctx.Done():
			t.Fatalf("%s cwd was not published", stage)
			return ""
		}
	}

	resultA, err := r.create(t, map[string]any{"name": "A"})
	if err != nil {
		t.Fatalf("create A: %v", err)
	}
	want := resultA["path"].(string)
	if got := nextCWD("create A"); got != want {
		t.Fatalf("create A published cwd = %q, want %q", got, want)
	}
	resultB, err := r.create(t, map[string]any{"name": "B"})
	if err != nil {
		t.Fatalf("create B: %v", err)
	}
	if got, wantB := nextCWD("create B"), resultB["path"].(string); got != wantB {
		t.Fatalf("create B published cwd = %q, want %q", got, wantB)
	}

	if _, err := r.switchOp(t, map[string]any{"name": "A"}); err != nil {
		t.Fatalf("switch to A: %v", err)
	}
	got := nextCWD("switch")
	if got != want {
		t.Fatalf("published cwd = %q, want %q", got, want)
	}
	if installed := r.s.currentEnv().WorkingDirectory(); installed != got {
		t.Fatalf("published %q before installation %q", got, installed)
	}
}

func TestWorktreeSwitch_FailedSwitchKeepsCWD(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	ctx := t.Context()
	changed := make(chan string, 8)
	drained := make(chan struct{})
	const sentinelRevision = ^uint64(0)
	var once sync.Once
	r.s.ConsumeEventsLossless(func(ev events.SessionEvent) {
		if data, ok := ev.Data.(events.EnvironmentChangedData); ok {
			changed <- data.WorkingDir
		}
		if data, ok := ev.Data.(events.QueueChangedData); ok && data.Revision == sentinelRevision {
			once.Do(func() { close(drained) })
		}
	}, func() {})

	result, err := r.create(t, map[string]any{"name": "A"})
	if err != nil {
		t.Fatalf("create A: %v", err)
	}
	want := result["path"].(string)
	select {
	case got := <-changed:
		if got != want {
			t.Fatalf("create A published cwd = %q, want %q", got, want)
		}
	case <-ctx.Done():
		t.Fatal("create A cwd was not published")
	}

	if _, err := r.switchOp(t, map[string]any{"name": "never-created"}); err == nil {
		t.Fatal("expected switch to a non-existent managed worktree to fail")
	}
	// sendEvent is ordered and lossless. Once this sentinel is consumed, every
	// event the failed operation emitted has already passed the same callback.
	r.s.emit(events.QueueChangedData{Revision: sentinelRevision})
	select {
	case <-drained:
	case <-ctx.Done():
		t.Fatal("event consumer did not reach the failed-switch sentinel")
	}
	select {
	case got := <-changed:
		t.Fatalf("failed switch published replacement cwd %q", got)
	default:
	}
	if installed := r.s.currentEnv().WorkingDirectory(); installed != want {
		t.Fatalf("failed switch installed cwd = %q, want unchanged %q", installed, want)
	}
}

// REAL git: "the lock did not change" is a claim about git's registry entry
// before and after, read through real `--porcelain`.
func TestWorktreeSwitch_ToCurrentIsNoOpLockKept(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	res, err := r.create(t, map[string]any{"name": "A"})
	if err != nil {
		t.Fatalf("create A: %v", err)
	}
	pathA := res["path"].(string)
	before := r.porcelainEntry(t, pathA)
	if !before.Locked {
		t.Fatal("A should be locked right after create")
	}

	out, err := r.switchOp(t, map[string]any{"name": "A"})
	if err != nil {
		t.Fatalf("switch to current A: %v", err)
	}
	if out["status"] != "unchanged" {
		t.Errorf("status = %v, want unchanged for a no-op switch", out["status"])
	}

	after := r.porcelainEntry(t, pathA)
	if !after.Locked || after.LockReason != before.LockReason {
		t.Errorf("lock changed on a no-op switch: before=(%v,%q) after=(%v,%q)",
			before.Locked, before.LockReason, after.Locked, after.LockReason)
	}
	if got := r.s.currentEnv().WorkingDirectory(); got != pathA {
		t.Errorf("currentEnv WorkingDirectory = %q, want unchanged %q", got, pathA)
	}
}

// A lane still carrying this session's own marker (crash residue) is entered
// without a second lock command, and entering the lane already occupied changes
// nothing.
func TestWorktreeSwitch_AdoptsOwnMarkerWithoutRelocking(t *testing.T) {
	t.Parallel()
	h, _ := newWorktreeFaultSession(t)
	const name = "adopt"
	path := h.createExitedLane(t, name)
	h.setLock(path, worktree.FormatSessionMarker(h.s.id))
	callsBefore := len(h.git.calls)

	out, err := h.exec(map[string]any{"operation": "switch", "name": name})
	if err != nil || out["status"] != "switched" {
		t.Fatalf("switch adopting own lock = (%#v, %v)", out, err)
	}
	h.requireCurrent(t, path, true)
	h.requireOwnLock(t, path)
	for _, call := range h.git.calls[callsBefore:] {
		if scriptedArgs(call[:min(len(call), 2)], "worktree", "lock") {
			t.Fatalf("adopting an own marker ran %v", call)
		}
	}

	if out, err = h.exec(map[string]any{"operation": "switch", "name": name}); err != nil || out["status"] != "unchanged" {
		t.Fatalf("switch current no-op = (%#v, %v)", out, err)
	}
	h.requireCurrent(t, path, true)
	h.requireOwnLock(t, path)
}

func TestWorktreeSwitch_ToCurrentOutOfBandForeignMarkerRefuses(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	r := sr.wt()
	res, err := r.create(t, map[string]any{"name": "A"})
	if err != nil {
		t.Fatalf("create A: %v", err)
	}
	pathA := res["path"].(string)

	// Out-of-band: replace A's own-session lock with a foreign marker while
	// the session still believes it occupies A (simulating another tool or
	// session interfering between create and this switch). Decide's
	// EvEnterCurrent row treats this as unreachable in well-behaved code and
	// fails safe — refuse rather than silently no-op.
	foreignReason := worktree.FormatSessionMarker("01FOREIGNSESSIONID0000002")
	sr.setLaneLock(t, pathA, foreignReason)

	_, err = r.switchOp(t, map[string]any{"name": "A"})
	if err == nil {
		t.Fatal("expected switch-to-current to refuse when the lock is no longer this session's own marker")
	}
	if !strings.Contains(err.Error(), foreignReason) {
		t.Errorf("error must name the foreign lock reason %q, got: %v", foreignReason, err)
	}

	// Refusal must not have mutated the env or the lock.
	if got := r.s.currentEnv().WorkingDirectory(); got != pathA {
		t.Errorf("currentEnv WorkingDirectory = %q after refused switch, want unchanged %q", got, pathA)
	}
	if got := sr.laneLockReason(t, pathA); got != foreignReason {
		t.Errorf("lock mutated by refused switch: got %q, want unchanged %q", got, foreignReason)
	}
}

// Switching to the lane the session occupies is refused when that lane no
// longer carries the session's own lock.
func TestWorktreeSwitch_CurrentLaneWithoutOwnLockIsRefused(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		reason string
	}{
		{"unlocked", ""},
		{"foreign lock", "evener:foreign-current"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, _ := newWorktreeFaultSession(t)
			path := scriptedCreate(t, h, "current")
			h.setLock(path, tc.reason)

			if _, err := h.exec(map[string]any{"operation": "switch", "name": "current"}); err == nil {
				t.Fatal("switch to a current lane without the session's lock succeeded")
			}
			h.requireCurrent(t, path, true)
			h.requireForeignLock(t, path, tc.reason)
		})
	}
}

func TestWorktreeSwitch_ForeignLockedTargetRefusesNamingReason(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		lane       string
		lockReason string
	}{
		{
			name:       "session marker on a lane",
			lane:       "A",
			lockReason: "evener:01FOREIGNSESSIONID0000000",
		},
		{
			name:       "session marker on lane",
			lane:       "lane",
			lockReason: "evener:01FOREIGNSESSIONID0000009",
		},
		{
			name:       "delegate marker on lane",
			lane:       "lane",
			lockReason: "evener:dlg:dlg_01FOREIGNDELEGATE0001:01FOREIGNPARENTSESSION02",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sr := newScriptedLaneRepo(t)
			r := sr.wt()
			res, err := r.create(t, map[string]any{"name": tc.lane})
			if err != nil {
				t.Fatalf("create %s: %v", tc.lane, err)
			}
			path := res["path"].(string)

			// Leave the lane (unlocks it), then simulate another owner claiming it.
			if _, err := r.exitOp(t); err != nil {
				t.Fatalf("exit: %v", err)
			}
			sr.setLaneLock(t, path, tc.lockReason)

			_, err = r.switchOp(t, map[string]any{"name": tc.lane})
			if err == nil {
				t.Fatal("expected switch to a foreign-locked target to be refused")
			}
			if !strings.Contains(err.Error(), tc.lockReason) {
				t.Errorf("error must name the foreign lock reason %q, got: %v", tc.lockReason, err)
			}
			// Refusal must not have entered the worktree.
			if got := r.s.currentEnv().WorkingDirectory(); got != r.mainRoot {
				t.Errorf("currentEnv WorkingDirectory = %q after refused switch, want unchanged %q", got, r.mainRoot)
			}
			// The foreign lock must survive untouched.
			if got := sr.laneLockReason(t, path); got != tc.lockReason {
				t.Errorf("foreign lock mutated: got %q, want unchanged %q", got, tc.lockReason)
			}
		})
	}
}

// A switch that is refused leaves the session where it was and the target
// unlocked: nothing is entered and no lock is left behind.
func TestWorktreeSwitch_RefusalKeepsPriorState(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		setup func(h *scriptedWorktreeSession, f *worktreeFaults, path string)
	}{
		{"target lock command fails", func(_ *scriptedWorktreeSession, f *worktreeFaults, path string) {
			f.lockErr[path] = errors.New("scripted lock failure")
		}},
		{"target has no git pointer", func(h *scriptedWorktreeSession, _ *worktreeFaults, path string) {
			if err := os.Remove(filepath.Join(path, ".git")); err != nil {
				h.t.Fatalf("remove .git pointer: %v", err)
			}
		}},
		{"worktree listing fails", func(_ *scriptedWorktreeSession, f *worktreeFaults, _ string) {
			f.listErr = errors.New("scripted porcelain failure")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, faults := newWorktreeFaultSession(t)
			const name = "refused"
			path := h.createExitedLane(t, name)
			tc.setup(h, faults, path)

			if _, err := h.exec(map[string]any{"operation": "switch", "name": name}); err == nil {
				t.Fatal("refused switch succeeded")
			}
			h.requireAtRoot(t)
			h.requireUnlocked(t, path)
			if _, err := worktree.ReadSidecar(h.metaDir(), name); err != nil {
				t.Fatalf("refused switch lost the sidecar: %v", err)
			}
		})
	}
}

// A switch whose departure unlock fails stays in the lane it was in with that
// lane's lock, and hands back the lock it took on the target.
func TestWorktreeSwitch_FailedDepartureUnlockGivesTargetLockBack(t *testing.T) {
	t.Parallel()
	t.Run("managed target", func(t *testing.T) {
		t.Parallel()
		h, faults := newWorktreeFaultSession(t)
		alpha := scriptedCreate(t, h, "switch-alpha")
		beta := scriptedCreate(t, h, "switch-beta")
		faults.unlockErr[beta] = errors.New("scripted switch-away unlock failure")

		if _, err := h.exec(map[string]any{"operation": "switch", "name": "switch-alpha"}); err == nil {
			t.Fatal("switch accepted a failed old-lane unlock")
		}
		h.requireCurrent(t, beta, true)
		h.requireOwnLock(t, beta)
		h.requireUnlocked(t, alpha)
	})

	t.Run("external target", func(t *testing.T) {
		t.Parallel()
		h, faults := newWorktreeFaultSession(t)
		path := scriptedCreate(t, h, "switch-external")
		external := h.addExternal("external")
		faults.unlockErr[path] = errors.New("scripted external switch unlock failure")

		if _, err := h.exec(map[string]any{"operation": "switch", "path": external}); err == nil {
			t.Fatal("external switch accepted a failed old-lane unlock")
		}
		h.requireCurrent(t, path, true)
		h.requireOwnLock(t, path)
		h.requireUnlocked(t, external)
	})
}

func TestWorktreeSwitch_RejectsInvalidName(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t).wt()
	_, err := r.switchOp(t, map[string]any{"name": "has space"})
	if err == nil {
		t.Fatal("expected switch to reject an invalid name")
	}
}

func TestWorktreeSwitch_NonexistentNameErrors(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t).wt()
	_, err := r.switchOp(t, map[string]any{"name": "never-created"})
	if err == nil {
		t.Fatal("expected switch to a non-existent managed worktree to fail")
	}
	if !strings.Contains(err.Error(), "no worktree at") {
		t.Errorf("error = %q, want it to contain %q", err.Error(), "no worktree at")
	}
}

func TestWorktreeSwitch_RequiresExactlyOneOfNameOrPath(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t).wt()
	if _, err := r.switchOp(t, map[string]any{}); err == nil {
		t.Error("expected an error when neither name nor path is given")
	}
	if _, err := r.switchOp(t, map[string]any{"name": "A", "path": "/tmp/x"}); err == nil {
		t.Error("expected an error when both name and path are given")
	}
}

// TestWorktreeSwitch_TargetLockInspectionErrorsWhenGitUnavailable covers
// worktreeEnterManaged's own lock inspection error branch (distinct from the
// same-target no-op path below): switching to a DIFFERENT managed worktree
// needs to inspect the TARGET's lock via a real git subprocess, which fails
// cleanly (not a panic, not a silent success) when git is hidden entirely.
//
// REAL git: the subject is the ABSENCE of a git binary. A scripted runner would
// answer every command, leaving nothing missing to prove anything about.
func TestWorktreeSwitch_TargetLockInspectionErrorsWhenGitUnavailable(t *testing.T) {
	r := newWorktreeRepo(t)
	if _, err := r.create(t, map[string]any{"name": "A"}); err != nil {
		t.Fatalf("create A: %v", err)
	}
	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit: %v", err)
	}

	t.Setenv("PATH", t.TempDir())
	if _, lookErr := exec.LookPath("git"); lookErr == nil {
		t.Skip("git still resolvable after PATH override; cannot prove the no-git path")
	}

	_, err := r.switchOp(t, map[string]any{"name": "A"})
	if err == nil || !strings.Contains(err.Error(), "inspecting the target lock") {
		t.Fatalf("switch to A with git hidden: err = %v, want the target-lock-inspection error", err)
	}
}

// TestWorktreeSwitch_CurrentLockInspectionErrorsWhenGitUnavailable covers
// the lock inspection error branch: switching to the
// worktree the session ALREADY occupies still needs to re-verify the lock
// (spec §4 switch step 1), which fails the same clean way with git hidden.
//
// REAL git: same reason as above — the missing binary IS the fixture.
func TestWorktreeSwitch_CurrentLockInspectionErrorsWhenGitUnavailable(t *testing.T) {
	r := newWorktreeRepo(t)
	if _, err := r.create(t, map[string]any{"name": "A"}); err != nil {
		t.Fatalf("create A: %v", err)
	}
	// The session is now inside A already.

	t.Setenv("PATH", t.TempDir())
	if _, lookErr := exec.LookPath("git"); lookErr == nil {
		t.Skip("git still resolvable after PATH override; cannot prove the no-git path")
	}

	_, err := r.switchOp(t, map[string]any{"name": "A"})
	if err == nil || !strings.Contains(err.Error(), "inspecting the current worktree lock") {
		t.Fatalf("switch to the already-occupied A with git hidden: err = %v, want the current-lock-inspection error", err)
	}
}

// TestLeaveCurrentWorktree_LockStateErrorPropagates is a direct white-box
// test of leaveCurrentWorktree's own lock inspection error branch, reached
// (in the tool surface) only as a sub-step of create-away/switch-away/exit —
// this exercises it in isolation with git hidden after a real occupied
// worktree is already in place.
//
// REAL git: the missing binary IS the fixture, and the runner under test is the
// production worktree.NewGitRunner rather than the session's injectable seam.
func TestLeaveCurrentWorktree_LockStateErrorPropagates(t *testing.T) {
	r := newWorktreeRepo(t)
	if _, err := r.create(t, map[string]any{"name": "A"}); err != nil {
		t.Fatalf("create A: %v", err)
	}
	mainRoot := r.canonicalMain(t)
	controlEnv := r.s.currentEnv().(*execenv.LocalExecutionEnvironment).WithWorkingDirectory(mainRoot)
	run := worktree.NewGitRunner(context.Background(), controlEnv)

	t.Setenv("PATH", t.TempDir())
	if _, lookErr := exec.LookPath("git"); lookErr == nil {
		t.Skip("git still resolvable after PATH override; cannot prove the no-git path")
	}

	err := r.s.worktreeRuntime().LeaveCurrent(run)
	if err == nil || !strings.Contains(err.Error(), "inspecting the current worktree lock") {
		t.Fatalf("leaveCurrentWorktree with git hidden: err = %v, want the lock-inspection error", err)
	}
}

// TestWorktreeControlRun_NonLocalEnvErrors is a direct white-box test of
// worktreeControlRun's own local-execution-environment guard (the same
// underlying check as TestWorktreeControlEnv_NonLocalEnvErrors, but through
// this thin wrapper specifically).
func TestWorktreeControlRun_NonLocalEnvErrors(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t).wt()
	r.s.mu.Lock()
	r.s.env = &timeoutEnv{wd: r.mainRoot}
	r.s.mu.Unlock()

	_, _, _, err := r.s.worktreeRuntime().ControlRun(context.Background(), r.mainRoot)
	if err == nil || !strings.Contains(err.Error(), "local execution environment") {
		t.Fatalf("worktreeControlRun with a non-local env: err = %v, want the local-execution-environment error", err)
	}
}

// TestWorktreeOps_NonLocalEnvRefused asserts that create, switch by name and
// path, remove, list, and sweep each refuse a non-local session environment
// with the shared local-execution-environment error value and text. Exit is
// excluded because its own "not in a worktree" check fires first regardless of
// the current environment type: the saved restore environment it inspects is
// independent of the current env's type.
func TestWorktreeOps_NonLocalEnvRefused(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t).wt()
	r.s.mu.Lock()
	r.s.env = &timeoutEnv{wd: r.mainRoot}
	r.s.mu.Unlock()

	const wantElem = "local execution environment"
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		run  func() error
	}{
		{"create x", func() error { _, err := r.s.worktreeRuntime().Create(ctx, "x", ""); return err }},
		{"switch by name x", func() error { _, err := r.s.worktreeRuntime().SwitchByName(ctx, "x"); return err }},
		{"switch by path /tmp/x", func() error { _, err := r.s.worktreeRuntime().SwitchByPath(ctx, "/tmp/x"); return err }},
		{"remove x", func() error { _, err := r.s.worktreeRemove(ctx, "x", false, false, false); return err }},
		{"list", func() error { _, err := r.s.worktreeRuntime().List(ctx); return err }},
		{"sweep", func() error {
			_, err := r.s.worktreeRuntime().Sweep(ctx, 0, r.s.worktree.Seams.BeforeStrandedMarkerRelease)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.run()
			if err == nil || !strings.Contains(err.Error(), wantElem) {
				t.Errorf("%s: err = %v, want it to contain %q", tc.name, err, wantElem)
			}
			if !errors.Is(err, errWorktreeLocalEnvRequired) {
				t.Errorf("%s: err = %v, want errWorktreeLocalEnvRequired", tc.name, err)
			}
		})
	}
}

// --- switch by path ---

// TestWorktreeSwitchByPath_NotInGitRepo covers worktreeSwitchByPath's own
// "not in a git repository" guard (st.mainRepoRoot == ""), independent of
// worktreeSwitchByName's identical-shaped guard.
func TestWorktreeSwitchByPath_NotInGitRepo(t *testing.T) {
	t.Parallel()
	dir := t.TempDir() // not a git repo at all
	s := newSession(t, withDir(dir))
	_, err := s.worktreeRuntime().SwitchByPath(context.Background(), dir)
	if err == nil || !strings.Contains(err.Error(), "not in a git repository") {
		t.Fatalf("switch by path outside a git repo: err = %v, want the not-in-a-git-repository error", err)
	}
}

// Switching by name outside a git repository is refused before any git command
// runs.
func TestWorktreeSwitch_OutsideRepositoryIsRefusedBeforeGit(t *testing.T) {
	t.Parallel()
	h, _ := newWorktreeFaultSession(t)
	if err := os.RemoveAll(filepath.Join(h.root, ".git")); err != nil {
		t.Fatalf("remove .git: %v", err)
	}

	if _, err := h.s.worktreeRuntime().SwitchByName(context.Background(), "lane"); err == nil {
		t.Fatal("switch by name outside a repository succeeded")
	}
	if len(h.git.calls) != 0 {
		t.Fatalf("refused switch ran git: %v", h.git.calls)
	}
}

// TestWorktreeSwitch_ByPathNonexistentPathErrors covers step 1's
// EvalSymlinks failure when the argument path does not exist at all.
func TestWorktreeSwitch_ByPathNonexistentPathErrors(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t).wt()
	ghost := filepath.Join(t.TempDir(), "does-not-exist")
	_, err := r.switchOp(t, map[string]any{"path": ghost})
	if err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("switch by path to a nonexistent path: err = %v, want a does-not-exist error", err)
	}
}

// TestWorktreeSwitch_ByPathListWorktreesErrorsWhenGitUnavailable covers step
// 1's `git worktree list --porcelain` error branch.
//
// REAL git: the missing binary IS the fixture.
func TestWorktreeSwitch_ByPathListWorktreesErrorsWhenGitUnavailable(t *testing.T) {
	r := newWorktreeRepo(t)
	t.Setenv("PATH", t.TempDir())
	if _, lookErr := exec.LookPath("git"); lookErr == nil {
		t.Skip("git still resolvable after PATH override; cannot prove the no-git path")
	}
	_, err := r.switchOp(t, map[string]any{"path": r.mainRoot})
	if err == nil || !strings.Contains(err.Error(), "listing worktrees") {
		t.Fatalf("switch by path with git hidden: err = %v, want the listing-worktrees error", err)
	}
}

// TestWorktreeSwitch_ByPathSkipsMomentarilyAbsentPorcelainEntry covers step
// 1's tolerance for a registered worktree whose directory is momentarily
// gone (a real "prunable" entry: git's registry still lists it, but its
// EvalSymlinks fails) — the scan must skip it rather than error out, so a
// LATER, resolvable entry (the target we actually asked for) is still
// found.
//
// REAL git: the fixture is a genuinely stale registry entry — git still lists a
// worktree whose directory was deleted behind its back.
func TestWorktreeSwitch_ByPathSkipsMomentarilyAbsentPorcelainEntry(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	// A sibling worktree whose directory is deleted out-of-band (not via
	// `git worktree remove`), leaving a stale, unresolvable porcelain entry.
	ghostRoot := t.TempDir()
	ghostPath := filepath.Join(ghostRoot, "ghost")
	wtGit(t, r.mainRoot, "worktree", "add", "-b", "ghost-branch", ghostPath, r.head)
	if err := os.RemoveAll(ghostPath); err != nil {
		t.Fatalf("remove ghost worktree dir: %v", err)
	}

	// A second, real sibling that we actually switch to — the scan must not
	// abort on the ghost entry before reaching this one.
	siblingPath := r.addSiblingWorktree(t, "sibling", "sibling-branch")

	out, err := r.switchOp(t, map[string]any{"path": siblingPath})
	if err != nil {
		t.Fatalf("switch by path past a ghost entry: %v", err)
	}
	if out["path"] != siblingPath {
		t.Errorf("switch result path = %v, want %s", out["path"], siblingPath)
	}
}

// REAL git: the fixture is a hand-made sibling worktree registered by real
// `worktree add` outside the managed dir, and the claim is that its real
// registry entry is never locked.
func TestWorktreeSwitch_ByPathSiblingManualWorktreeNoLockMutation(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	// A manually created worktree OUTSIDE the managed directory (as a human's
	// hand-made sibling lane would be), never touched by manage_worktree.
	siblingPath := r.addSiblingWorktree(t, "sibling", "sibling-branch")

	out, err := r.switchOp(t, map[string]any{"path": siblingPath})
	if err != nil {
		t.Fatalf("switch by path to sibling: %v", err)
	}
	if out["branch"] != "sibling-branch" {
		t.Errorf("branch = %v, want sibling-branch", out["branch"])
	}
	if got := r.s.currentEnv().WorkingDirectory(); got != siblingPath {
		t.Errorf("currentEnv WorkingDirectory = %q, want %q", got, siblingPath)
	}
	// No lock mutation: evener never locks worktrees it doesn't manage.
	e := r.porcelainEntry(t, siblingPath)
	if e.Locked {
		t.Errorf("sibling worktree got locked; by-path switch to a non-managed worktree must not mutate locks")
	}
}

// REAL git: same hand-made sibling fixture, same real "never locked" claim.
func TestWorktreeSwitch_ByPathToCurrentNonManagedUnlockedNoOps(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	// A manually created worktree OUTSIDE the managed directory, never locked
	// by evener (spec §4 switch by-path step 3: "no lock choreography — evener
	// does not mutate lock state on worktrees it does not manage"). There is
	// no lock decision to adjudicate on this site at all, so a redundant
	// switch back to it is a plain path-compare no-op, not a run through the
	// EvEnterCurrent lock-state gate (that gate is for the managed by-name
	// site, which does have a lock to protect).
	siblingPath := r.addSiblingWorktree(t, "sibling", "sibling-branch")

	if _, err := r.switchOp(t, map[string]any{"path": siblingPath}); err != nil {
		t.Fatalf("switch by path to sibling: %v", err)
	}
	if got := r.s.currentEnv().WorkingDirectory(); got != siblingPath {
		t.Fatalf("currentEnv WorkingDirectory = %q after first switch, want %q", got, siblingPath)
	}

	out, err := r.switchOp(t, map[string]any{"path": siblingPath})
	if err != nil {
		t.Fatalf("redundant switch-to-current on a non-managed worktree should no-op, not refuse: %v", err)
	}
	if out["status"] != "unchanged" {
		t.Errorf("status = %v, want unchanged for a no-op switch", out["status"])
	}

	// No-op must not have mutated the env or taken any lock.
	if got := r.s.currentEnv().WorkingDirectory(); got != siblingPath {
		t.Errorf("currentEnv WorkingDirectory = %q after no-op switch, want unchanged %q", got, siblingPath)
	}
	if r.porcelainEntry(t, siblingPath).Locked {
		t.Error("no-op switch-to-current must not have locked the non-managed sibling")
	}
}

// A switch to an unmanaged path whose enter fails leaves the session where it
// was, and the unmanaged lane is never locked.
func TestWorktreeSwitch_FailedEnterOfExternalPathKeepsPriorState(t *testing.T) {
	t.Parallel()
	h, _ := newWorktreeFaultSession(t)
	external := h.addExternal("enter-failure")
	installWorktreeSeams(t, h.s, worktreeTestSeams{enterWorktree: func(string, bool) error {
		return errors.New("scripted enter failure")
	}})

	if _, err := h.s.worktreeRuntime().SwitchByPath(context.Background(), external); err == nil {
		t.Fatal("switch accepted a failed enter")
	}
	h.requireAtRoot(t)
	h.requireUnlocked(t, external)
}

// REAL git: the accepted match is between a symlinked spelling and the CANONICAL
// path git itself recorded when it registered the worktree.
func TestWorktreeSwitch_ByPathSymlinkedSpellingCanonicalizedAccept(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	res, err := r.create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create lane: %v", err)
	}
	pathLane := res["path"].(string)
	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit: %v", err)
	}

	// A symlink elsewhere spelling the same real directory differently.
	linkDir := t.TempDir()
	linkPath := filepath.Join(linkDir, "lane-link")
	if err := os.Symlink(pathLane, linkPath); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	out, err := r.switchOp(t, map[string]any{"path": linkPath})
	if err != nil {
		t.Fatalf("switch by symlinked path: %v", err)
	}
	if out["path"] != pathLane {
		t.Errorf("switch result path = %v, want canonicalized %s", out["path"], pathLane)
	}
	if got := r.s.currentEnv().WorkingDirectory(); got != pathLane {
		t.Errorf("currentEnv WorkingDirectory = %q, want %q", got, pathLane)
	}
}

func TestWorktreeSwitch_UnregisteredPathRejected(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t).wt()
	stray := t.TempDir()

	_, err := r.switchOp(t, map[string]any{"path": stray})
	if err == nil {
		t.Fatal("expected switch to an unregistered path to be rejected")
	}
	if !strings.Contains(err.Error(), "is not a worktree registered to this repository") {
		t.Errorf("error = %q, want it to contain %q", err.Error(), "is not a worktree registered to this repository")
	}
	if got := r.s.currentEnv().WorkingDirectory(); got != r.mainRoot {
		t.Errorf("currentEnv WorkingDirectory = %q after rejected switch, want unchanged %q", got, r.mainRoot)
	}
}

// REAL git: the whole claim is that the by-path reroute really TAKES the lock in
// git's registry, read back through real `--porcelain`.
func TestWorktreeSwitch_ByPathInsideManagedDirGetsFullChoreographyLocked(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	res, err := r.create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create lane: %v", err)
	}
	pathLane := res["path"].(string)
	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit: %v", err)
	}
	if r.porcelainEntry(t, pathLane).Locked {
		t.Fatal("lane should be unlocked after exit")
	}

	out, err := r.switchOp(t, map[string]any{"path": pathLane})
	if err != nil {
		t.Fatalf("switch by path resolving inside managed dir: %v", err)
	}
	if out["path"] != pathLane {
		t.Errorf("switch result path = %v, want %s", out["path"], pathLane)
	}
	e := r.porcelainEntry(t, pathLane)
	if !e.Locked || e.LockReason != worktree.FormatSessionMarker(r.s.id) {
		t.Errorf("by-path switch into the managed dir must take the lock; got (%v,%q)", e.Locked, e.LockReason)
	}
}

// --- exit ---

// TestWorktreeExit_LeaveCurrentErrorsWhenGitUnavailable covers worktreeExit
// step 2's own leaveCurrentWorktree error-propagation site (distinct from
// TestLeaveCurrentWorktree_LockStateErrorPropagates' direct white-box test
// of the callee itself): hiding git entirely fails the VERY FIRST git call
// exit makes, so the error surfaces from this call site specifically.
//
// REAL git: the missing binary IS the fixture.
func TestWorktreeExit_LeaveCurrentErrorsWhenGitUnavailable(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	if _, err := r.create(t, map[string]any{"name": "lane"}); err != nil {
		t.Fatalf("create lane: %v", err)
	}
	restore := hideGitInRepo(t, r.mainRoot)
	defer restore()

	_, err := r.exitOp(t)
	if err == nil || !strings.Contains(err.Error(), "inspecting the current worktree lock") {
		t.Fatalf("exit with git hidden: err = %v, want the current-worktree-lock-inspection error", err)
	}
}

// TestWorktreeExit_RelockLockCommandFailsOnPermissionDenied covers step 4's
// relockRestoreTarget->ActLock `git worktree lock` failure branch: the
// restore root (launch) is genuinely unlocked, so Decide resolves to
// ActLock, but the lock command itself fails because its internal
// .git/worktrees/<id> directory has been made read-only (a real permission
// error, not a scripted one — git's own lock/unlock write a "locked" marker
// file there).
//
// REAL git: the failure under test is git's own, writing its lock marker into a
// directory it cannot write.
func TestWorktreeExit_RelockLockCommandFailsOnPermissionDenied(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	_, r2, launchPath, _ := wtLaunchSession(t, r)

	if r2.porcelainEntry(t, launchPath).Locked {
		t.Fatal("launch worktree should still be unlocked before exit")
	}
	internalDir := worktreeInternalDir(t, r.mainRoot, launchPath)
	chmodReadOnly(t, internalDir)

	_, err := r2.exitOp(t)
	if err == nil || !strings.Contains(err.Error(), "locking the restore target") {
		t.Fatalf("exit with the lock internal dir read-only: err = %v, want the locking-the-restore-target error", err)
	}
}

// An exit that cannot inspect or release the lane it leaves keeps the session in
// that lane with its lock, and succeeds once the fault clears.
func TestWorktreeExit_FailureKeepsSessionInLane(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		inject func(f *worktreeFaults, path string)
		clear  func(f *worktreeFaults, path string)
	}{
		{
			name:   "lock listing fails",
			inject: func(f *worktreeFaults, _ string) { f.listErr = errors.New("scripted exit list failure") },
			clear:  func(f *worktreeFaults, _ string) { f.listErr = nil },
		},
		{
			name:   "own lock cannot be released",
			inject: func(f *worktreeFaults, path string) { f.unlockErr[path] = errors.New("scripted exit unlock failure") },
			clear:  func(f *worktreeFaults, path string) { delete(f.unlockErr, path) },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, faults := newWorktreeFaultSession(t)
			const name = "exit-failure"
			path := scriptedCreate(t, h, name)
			tc.inject(faults, path)

			if _, err := h.exec(map[string]any{"operation": "exit"}); err == nil {
				t.Fatal("exit succeeded")
			}
			h.requireCurrent(t, path, true)
			h.requireOwnLock(t, path)
			if _, err := worktree.ReadSidecar(h.metaDir(), name); err != nil {
				t.Fatalf("failed exit lost the sidecar: %v", err)
			}

			tc.clear(faults, path)
			h.exitToRoot(t)
			h.requireUnlocked(t, path)
		})
	}
}

// REAL git: exit's non-destructiveness is proven against real state — the branch
// really still exists in the ref store, and the lane's real registry entry is
// really unlocked.
func TestWorktreeExit_RestoresEnvClearsSavedEnvUnlocks(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	res, err := r.create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create lane: %v", err)
	}
	pathLane := res["path"].(string)
	canonicalMain := r.canonicalMain(t)

	out, err := r.exitOp(t)
	if err != nil {
		t.Fatalf("exit: %v", err)
	}
	if out["restored_root"] != r.mainRoot {
		t.Errorf("restored_root = %v, want %s", out["restored_root"], r.mainRoot)
	}
	if out["left_path"] != pathLane {
		t.Errorf("left_path = %v, want %s", out["left_path"], pathLane)
	}

	if got := r.s.currentEnv().WorkingDirectory(); got != r.mainRoot {
		t.Errorf("currentEnv WorkingDirectory = %q, want %q", got, r.mainRoot)
	}
	if r.s.worktree.RestoreEnv() != nil {
		t.Errorf("saved restore env not cleared after exit")
	}

	// Worktree + branch + sidecar stay intact.
	if _, statErr := os.Stat(filepath.Join(pathLane, ".git")); statErr != nil {
		t.Errorf("worktree removed by exit: %v", statErr)
	}
	if !branchExistsInRepo(t, r.mainRoot, "lane") {
		t.Error("branch removed by exit")
	}
	if _, scErr := worktree.ReadSidecar(r.metaDir(t, canonicalMain), "lane"); scErr != nil {
		t.Errorf("sidecar removed by exit: %v", scErr)
	}

	// Unlocked.
	if r.porcelainEntry(t, pathLane).Locked {
		t.Error("lane still locked after exit")
	}
}

// REAL git: exit publishes the original checkout only after restoring the
// session environment from the linked checkout git created.
func TestWorktreeExit_PublishesInstalledCWD(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	ctx := t.Context()
	changed := make(chan string, 8)
	r.s.ConsumeEventsLossless(func(ev events.SessionEvent) {
		if data, ok := ev.Data.(events.EnvironmentChangedData); ok {
			changed <- data.WorkingDir
		}
	}, func() {})
	result, err := r.create(t, map[string]any{"name": "document-lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	select {
	case got := <-changed:
		if want := result["path"].(string); got != want {
			t.Fatalf("create published cwd = %q, want %q", got, want)
		}
	case <-ctx.Done():
		t.Fatal("create cwd was not published")
	}

	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit: %v", err)
	}
	select {
	case got := <-changed:
		if got != r.mainRoot {
			t.Fatalf("published cwd = %q, want %q", got, r.mainRoot)
		}
		if installed := r.s.currentEnv().WorkingDirectory(); installed != got {
			t.Fatalf("published %q before installation %q", got, installed)
		}
	case <-ctx.Done():
		t.Fatal("installed cwd was not published")
	}
}

func TestWorktreeExit_OutsideWorktreeErrorsNoSideEffects(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t).wt()
	_, err := r.exitOp(t)
	if err == nil {
		t.Fatal("expected exit outside a worktree to error")
	}
	if !strings.Contains(err.Error(), "not in a worktree") {
		t.Errorf("error = %v, want it to say 'not in a worktree'", err)
	}
	if got := r.s.currentEnv().WorkingDirectory(); got != r.mainRoot {
		t.Errorf("currentEnv WorkingDirectory = %q after a no-op exit error, want unchanged %q", got, r.mainRoot)
	}
	if r.s.worktree.RestoreEnv() != nil {
		t.Error("exit outside a worktree must not touch the saved restore env")
	}
}

func TestWorktreeExit_RestoringIntoManagedLaunchRootIdempotentRelockForeignWarns(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	launch, launchPath, pathWork := sr.launchSession(t)
	s2, r2 := launch.s, launch.wt()

	// Simulate another session/tool claiming the launch worktree while s2 was
	// away in "work".
	foreignReason := worktree.FormatSessionMarker("01FOREIGNSESSIONID0000001")
	sr.setLaneLock(t, launchPath, foreignReason)

	out, err := r2.exitOp(t)
	if err != nil {
		t.Fatalf("exit must warn-and-continue on a foreign-locked restore target, not refuse: %v", err)
	}
	if out["restored_root"] != launchPath {
		t.Errorf("restored_root = %v, want %s", out["restored_root"], launchPath)
	}
	warning, _ := out["warning"].(string)
	if warning == "" {
		t.Fatal("expected a surfaced warning for a foreign-locked restore target")
	}
	if !strings.Contains(warning, foreignReason) {
		t.Errorf("warning = %q, want it to name the foreign reason %q", warning, foreignReason)
	}

	// The session still lands there despite the foreign lock (a restore cannot
	// be refused).
	if got := s2.currentEnv().WorkingDirectory(); got != launchPath {
		t.Errorf("currentEnv WorkingDirectory = %q, want %q", got, launchPath)
	}
	// The session records the lane it landed in, so leaving or closing later
	// treats that lane as its own.
	if got := s2.Meta().WorktreePath; got != launchPath {
		t.Errorf("Meta().WorktreePath = %q, want %q", got, launchPath)
	}
	// The foreign lock on the launch worktree is left untouched (co-occupy, not
	// a forced takeover).
	if got := sr.laneLockReason(t, launchPath); got != foreignReason {
		t.Errorf("launch worktree lock = %q, want untouched %q", got, foreignReason)
	}
	// The worktree left ("work") was unlocked on the way out.
	if got := sr.laneLockReason(t, pathWork); got != "" {
		t.Errorf("work worktree still locked after exit: %q", got)
	}
}

// wtLaunchSession builds a managed "launch" worktree by hand (as if a prior
// create/switch had put it there), then roots a fresh session at it —
// simulating "the session was launched inside a managed worktree", and from
// inside it creates a "work" lane so the launch worktree is saved as the
// restore env. Shared by the exit relock-branch tests below and the
// foreign-warn test.
func wtLaunchSession(t *testing.T, r *wtRepo) (s2 *Session, r2 *wtRepo, launchPath, workPath string) {
	t.Helper()
	launchPath = r.addManagedWorktreeFixture(t, "launch")

	s2 = newSession(t, withDir(launchPath), withConfig(worktreeTestSessionConfig()))
	s2.stateDir = r.stateDir
	r2 = &wtRepo{s: s2, mainRoot: r.mainRoot, stateDir: r.stateDir, head: r.head}

	resWork, err := r2.create(t, map[string]any{"name": "work"})
	if err != nil {
		t.Fatalf("create work: %v", err)
	}
	return s2, r2, launchPath, resWork["path"].(string)
}

// REAL git: the assertion is that the restore really TAKES a lock in git's
// registry on a lane git itself reports as unlocked.
func TestWorktreeExit_RestoringIntoUnlockedManagedLaunchRootTakesLock(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	s2, r2, launchPath, _ := wtLaunchSession(t, r)

	if r2.porcelainEntry(t, launchPath).Locked {
		t.Fatal("launch worktree should still be unlocked before exit")
	}

	out, err := r2.exitOp(t)
	if err != nil {
		t.Fatalf("exit: %v", err)
	}
	if out["restored_root"] != launchPath {
		t.Errorf("restored_root = %v, want %s", out["restored_root"], launchPath)
	}
	if warning, _ := out["warning"].(string); warning != "" {
		t.Errorf("unexpected warning restoring into an unlocked managed launch root: %q", warning)
	}

	e := r2.porcelainEntry(t, launchPath)
	want := worktree.FormatSessionMarker(s2.id)
	if !e.Locked || e.LockReason != want {
		t.Errorf("launch worktree lock after exit = (%v,%q), want (%v,%q)", e.Locked, e.LockReason, true, want)
	}
}

func TestWorktreeExit_RestoringIntoOwnMarkerManagedLaunchRootAdopts(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	launch, launchPath, _ := sr.launchSession(t)
	s2, r2 := launch.s, launch.wt()

	// Crash-residue simulation: the launch worktree already carries this
	// session's own marker (as if a prior lock survived a crash) before the
	// restore lands there again.
	ownReason := worktree.FormatSessionMarker(s2.id)
	sr.setLaneLock(t, launchPath, ownReason)

	out, err := r2.exitOp(t)
	if err != nil {
		t.Fatalf("exit: %v", err)
	}
	if out["restored_root"] != launchPath {
		t.Errorf("restored_root = %v, want %s", out["restored_root"], launchPath)
	}
	if warning, _ := out["warning"].(string); warning != "" {
		t.Errorf("unexpected warning adopting an own-marker restore target: %q", warning)
	}

	if got := sr.laneLockReason(t, launchPath); got != ownReason {
		t.Errorf("launch worktree lock after exit = %q, want unchanged %q", got, ownReason)
	}
}

// TestWorktreeExit_RetiredLaunchWorktreeRefusesBeforeMutating covers the
// retired-launch-worktree exit path: the saved restore target no longer exists,
// so exit must refuse before unlocking the current worktree or swapping s.env,
// leaving the session operational where it is.
func TestWorktreeExit_RetiredLaunchWorktreeRefusesBeforeMutating(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		replaceWithDir bool
	}{
		{name: "missing directory"},
		{name: "unusable replacement directory", replaceWithDir: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sr := newScriptedLaneRepo(t)
			launch, launchPath, workPath := sr.launchSession(t)
			launch.addManagedLane(t, "spare")

			s2, r2 := launch.s, launch.wt()
			sr.removeLane(t, launchPath)
			if tc.replaceWithDir {
				if err := os.MkdirAll(launchPath, 0o755); err != nil {
					t.Fatalf("recreate empty launch dir: %v", err)
				}
			}
			ownMarker := worktree.FormatSessionMarker(s2.id)
			if got := sr.laneLockReason(t, workPath); got != ownMarker {
				t.Fatalf("work lane lock before exit = %q, want %q", got, ownMarker)
			}

			_, err := r2.exitOp(t)
			if err == nil {
				t.Fatal("exit with a retired launch worktree succeeded, want refusal")
			}
			if !strings.Contains(err.Error(), launchPath) {
				t.Errorf("exit refusal = %v, want it to name the retired restore target %s", err, launchPath)
			}

			if got := s2.currentEnv().WorkingDirectory(); got != workPath {
				t.Errorf("current worktree after refusal = %q, want unchanged %q", got, workPath)
			}
			if s2.worktree.RestoreEnv() == nil || s2.worktree.RestoreEnv().WorkingDirectory() != launchPath {
				t.Errorf("saved restore env after refusal = %v, want unchanged %s", s2.worktree.RestoreEnv(), launchPath)
			}
			if s2.worktree.CurrentPath() != workPath || !s2.worktree.CurrentManaged() {
				t.Errorf("occupied worktree after refusal = (%q, managed=%v), want unchanged (%q, true)",
					s2.worktree.CurrentPath(), s2.worktree.CurrentManaged(), workPath)
			}
			if got := sr.laneLockReason(t, workPath); got != ownMarker {
				t.Errorf("work lane lock after refusal = %q, want unchanged %q", got, ownMarker)
			}

			out, err := r2.switchOp(t, map[string]any{"name": "spare"})
			if err != nil {
				t.Fatalf("switch after exit refusal: %v", err)
			}
			sparePath, _ := out["path"].(string)
			if got := s2.currentEnv().WorkingDirectory(); got != sparePath {
				t.Errorf("current worktree after switch = %q, want %q", got, sparePath)
			}
		})
	}
}

// When the restore target cannot be relocked, neither exit nor remove loses the
// lane being left: its registry entry, branch and sidecar all stay, and the
// restore target is not left holding a lock it never took.
func TestWorktreeRestore_RelockFailureKeepsLeftLane(t *testing.T) {
	t.Parallel()
	for _, op := range []string{"exit", "remove"} {
		t.Run(op, func(t *testing.T) {
			t.Parallel()
			h, faults := newWorktreeFaultSession(t)
			const alphaName, betaName = "restore-alpha", "restore-beta"
			alpha := scriptedCreate(t, h, alphaName)
			beta := scriptedCreate(t, h, betaName)
			if _, err := h.exec(map[string]any{"operation": "switch", "name": alphaName}); err != nil {
				t.Fatalf("switch to restore target: %v", err)
			}
			// The session's saved restore location is itself a managed lane.
			restoreEnv := h.s.currentEnv().(*execenv.LocalExecutionEnvironment)
			h.s.mu.Lock()
			h.s.worktree.Reset(h.s.worktree.CurrentPath(), h.s.worktree.CurrentManaged(), restoreEnv)
			h.s.mu.Unlock()
			if _, err := h.exec(map[string]any{"operation": "switch", "name": betaName}); err != nil {
				t.Fatalf("switch away from restore target: %v", err)
			}
			faults.lockErr[alpha] = errors.New("scripted restore lock failure")

			args := map[string]any{"operation": op, "name": betaName, "delete_branch": true}
			if _, err := h.exec(args); err == nil {
				t.Fatalf("%s accepted a restore relock failure", op)
			}
			if h.git.entry(beta) == nil {
				t.Fatal("restore relock failure removed the lane being left")
			}
			if _, ok := h.git.branches[betaName]; !ok {
				t.Fatal("restore relock failure deleted the branch of the lane being left")
			}
			for _, name := range []string{alphaName, betaName} {
				sc, err := worktree.ReadSidecar(h.metaDir(), name)
				if err != nil {
					t.Fatalf("restore relock failure lost sidecar %q: %v", name, err)
				}
				if sc.WorktreeRemoved {
					t.Fatalf("restore relock failure marked sidecar %q removed", name)
				}
			}
			h.requireUnlocked(t, alpha)
		})
	}
}

// REAL git: the round trip's three lock states (locked, unlocked, relocked) are
// each read out of git's own registry.
func TestWorktreeCreateExitSwitch_RoundTripRelocks(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	resA, err := r.create(t, map[string]any{"name": "A"})
	if err != nil {
		t.Fatalf("create A: %v", err)
	}
	pathA := resA["path"].(string)
	if !r.porcelainEntry(t, pathA).Locked {
		t.Fatal("A should be locked right after create")
	}

	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit: %v", err)
	}
	if r.porcelainEntry(t, pathA).Locked {
		t.Fatal("A should be unlocked after exit")
	}

	out, err := r.switchOp(t, map[string]any{"name": "A"})
	if err != nil {
		t.Fatalf("switch back to A: %v", err)
	}
	if out["path"] != pathA {
		t.Errorf("switch result path = %v, want %s", out["path"], pathA)
	}

	e := r.porcelainEntry(t, pathA)
	if !e.Locked || e.LockReason != worktree.FormatSessionMarker(r.s.id) {
		t.Errorf("A relock = (%v,%q), want locked with own marker", e.Locked, e.LockReason)
	}
	if got := r.s.currentEnv().WorkingDirectory(); got != pathA {
		t.Errorf("currentEnv WorkingDirectory = %q, want %q", got, pathA)
	}
}

// mkToolCall builds an llm.ToolCallData with args JSON-encoded, matching the
// shape execToolBatch/execTool consume (see session_tools_dispatch_fuzz_test.go).
func mkToolCall(id, name string, args map[string]any) llm.ToolCallData {
	b, _ := json.Marshal(args)
	return llm.ToolCallData{ID: id, Name: name, Arguments: json.RawMessage(b), Type: "function"}
}

func TestWorktreeOrdering_ReadBeforeSwitchSeesOldEnvReadAfterSeesNewEnv(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t).wt()

	// Pre-create "lane" with distinguishing content, then exit back to
	// mainRoot so this test's batch starts from a known env.
	res, err := r.create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create lane: %v", err)
	}
	lanePath := res["path"].(string)
	if err := os.WriteFile(filepath.Join(lanePath, "marker.txt"), []byte("lane-content\n"), 0o644); err != nil {
		t.Fatalf("write lane marker: %v", err)
	}
	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit: %v", err)
	}
	if err := os.WriteFile(filepath.Join(r.mainRoot, "marker.txt"), []byte("main-content\n"), 0o644); err != nil {
		t.Fatalf("write main marker: %v", err)
	}

	// Two read_file calls before the switch, two after -- large enough
	// groups to exercise execToolBatch's genuine parallel read-batch
	// dispatch (session_tool_round.go's flushReadBatch "default" branch) on
	// both sides of the serializing manage_worktree call, per spec §2:
	// "Because the tool is non-read-only, execToolBatch serializes it
	// between any read-only batches."
	calls := []llm.ToolCallData{
		mkToolCall("before-1", "read_file", map[string]any{"file_path": "marker.txt"}),
		mkToolCall("before-2", "read_file", map[string]any{"file_path": "marker.txt"}),
		mkToolCall("switch", "manage_worktree", map[string]any{"operation": "switch", "name": "lane"}),
		mkToolCall("after-1", "read_file", map[string]any{"file_path": "marker.txt"}),
		mkToolCall("after-2", "read_file", map[string]any{"file_path": "marker.txt"}),
	}

	profile := r.s.currentProfile()

	results, err := r.s.execToolBatch(t.Context(), calls, profile, "")
	if err != nil {
		t.Fatalf("execToolBatch: %v", err)
	}
	if len(results) != len(calls) {
		t.Fatalf("execToolBatch returned %d results for %d calls", len(results), len(calls))
	}

	for _, idx := range []int{0, 1} {
		res := results[idx]
		if res.IsError {
			t.Fatalf("before-call %d errored: %s", idx, res.FullOutput)
		}
		if !strings.Contains(res.FullOutput, "main-content") {
			t.Errorf("before-call %d output = %q, want it to contain %q (old env, pre-swap)", idx, res.FullOutput, "main-content")
		}
		if strings.Contains(res.FullOutput, "lane-content") {
			t.Errorf("before-call %d output = %q, must NOT contain %q (that would mean it saw the post-swap env)", idx, res.FullOutput, "lane-content")
		}
	}

	if results[2].IsError {
		t.Fatalf("manage_worktree switch errored: %s", results[2].FullOutput)
	}

	for _, idx := range []int{3, 4} {
		res := results[idx]
		if res.IsError {
			t.Fatalf("after-call %d errored: %s", idx, res.FullOutput)
		}
		if !strings.Contains(res.FullOutput, "lane-content") {
			t.Errorf("after-call %d output = %q, want it to contain %q (new env, post-swap)", idx, res.FullOutput, "lane-content")
		}
		if strings.Contains(res.FullOutput, "main-content") {
			t.Errorf("after-call %d output = %q, must NOT contain %q (that would mean it still saw the pre-swap env)", idx, res.FullOutput, "main-content")
		}
	}

	if got := r.s.currentEnv().WorkingDirectory(); got != lanePath {
		t.Errorf("after the batch, currentEnv WorkingDirectory = %q, want %q (the switch must have actually landed)", got, lanePath)
	}
}

// These are REAL-git integration tests for the unmanaged-visibility half of
// `list` and for the `adopt` operation (spec §5 list; §6 "Metadata sidecar":
// a worktree without a sidecar inside the managed dir is provenance-unknown
// and is never auto-adopted). Their subject IS git's observable behavior — a
// hand-made `git worktree add` under the managed root, and what evener may then
// do with it — so they run on the real-git harness defined in
// session_tools_worktree_create_test.go / _switch_test.go.

// adoptOp drives the adopt operation through the registered tool surface.
func (r *wtRepo) adoptOp(t *testing.T, args map[string]any) (map[string]any, error) {
	t.Helper()
	rt := r.s.reg.Get("manage_worktree")
	if rt == nil {
		t.Fatal("registry is missing manage_worktree")
	}
	full := map[string]any{"operation": "adopt"}
	maps.Copy(full, args)
	out, err := rt.Exec(t.Context(), r.s.currentEnv(), full)
	if err != nil {
		return nil, err
	}
	m, ok := out.(map[string]any)
	if !ok {
		t.Fatalf("adopt result is %T, want map[string]any", out)
	}
	return m, nil
}

// addUnmanagedWorktreeFixture places a worktree under the managed root by
// hand — a raw `git worktree add`, no sidecar — which is exactly the stray
// evener must surface but never adopt on its own.
func (r *wtRepo) addUnmanagedWorktreeFixture(t *testing.T, name, branch string) string {
	t.Helper()
	path := r.managedPath(t, r.canonicalMain(t), name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir managed parent: %v", err)
	}
	wtGit(t, r.mainRoot, "worktree", "add", "-b", branch, path, r.head)
	return path
}

// listUnmanaged extracts the "unmanaged" slice from a list result.
func listUnmanaged(t *testing.T, out map[string]any) []map[string]any {
	t.Helper()
	raw, ok := out["unmanaged"].([]map[string]any)
	if !ok {
		t.Fatalf("unmanaged is %T, want []map[string]any", out["unmanaged"])
	}
	return raw
}

// TestWorktreeList_SurfacesUnmanagedWorktreesInTheirOwnSection covers brief
// step 1(a): a raw `git worktree add` under the managed root is reported in a
// labeled, id-less `unmanaged` section — path and branch only — and never
// mixed into the managed entries, whose names are the ones remove/switch
// accept.
func TestWorktreeList_SurfacesUnmanagedWorktreesInTheirOwnSection(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	r.addManagedWorktreeFixture(t, "managed-lane")
	strayPath := r.addUnmanagedWorktreeFixture(t, "stray-lane", "stray-lane")

	out, err := r.listOp(t)
	if err != nil {
		t.Fatalf("list: %v", err)
	}

	entries := listEntries(t, out)
	if len(entries) != 1 {
		t.Fatalf("managed entries = %d, want 1: %+v", len(entries), entries)
	}
	findEntry(t, entries, "managed-lane")

	unmanaged := listUnmanaged(t, out)
	if len(unmanaged) != 1 {
		t.Fatalf("unmanaged entries = %d, want 1: %+v", len(unmanaged), unmanaged)
	}
	u := unmanaged[0]
	if u["path"] != strayPath {
		t.Errorf("unmanaged path = %v, want %s", u["path"], strayPath)
	}
	if u["branch"] != "stray-lane" {
		t.Errorf("unmanaged branch = %v, want stray-lane", u["branch"])
	}
	if _, ok := u["name"]; ok {
		t.Errorf("unmanaged entry carries a name (%v); it is id-less until adopted", u["name"])
	}

	msg, _ := out["message"].(string)
	if !strings.Contains(msg, "unmanaged") || !strings.Contains(msg, strayPath) {
		t.Errorf("message = %q, want it to label the unmanaged worktree and name its path", msg)
	}
	// The digest's hands-off guarantee is model-facing text a caller acts on, so
	// it is pinned to the two things remove really delivers: sweep never touches
	// an unmanaged worktree, and remove refuses one only without force (step 5
	// gates on !force && !hasSidecar). Pinning the claims, not the sentence,
	// leaves ordinary rewording free but fails if the promise itself changes.
	if !strings.Contains(msg, "never sweeps") {
		t.Errorf("message = %q, want the never-sweeps guarantee", msg)
	}
	if !strings.Contains(msg, "never removes without force") {
		t.Errorf("message = %q, want the removal guarantee stated as force-gated, not absolute", msg)
	}
}

// TestWorktreeAdopt_RoundTripMakesItManaged covers brief step 1(b): adopt by
// path writes the sidecar recording the ADOPTING session as creator, after
// which the worktree appears managed and switch/remove work on it by name
// with no force.
func TestWorktreeAdopt_RoundTripMakesItManaged(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	strayPath := r.addUnmanagedWorktreeFixture(t, "stray-lane", "stray-lane")

	res, err := r.adoptOp(t, map[string]any{"path": strayPath})
	if err != nil {
		t.Fatalf("adopt: %v", err)
	}
	if res["path"] != strayPath {
		t.Errorf("adopt path = %v, want %s", res["path"], strayPath)
	}
	if res["name"] != "stray-lane" || res["branch"] != "stray-lane" {
		t.Errorf("adopt name/branch = %v/%v, want stray-lane/stray-lane", res["name"], res["branch"])
	}

	metaDir := r.metaDir(t, r.canonicalMain(t))
	sc, err := worktree.ReadSidecar(metaDir, "stray-lane")
	if err != nil {
		t.Fatalf("read adopted sidecar: %v", err)
	}
	if sc.CreatorSession != r.s.id {
		t.Errorf("sidecar creator_session = %q, want the adopting session %q", sc.CreatorSession, r.s.id)
	}
	if sc.Name != "stray-lane" || sc.Branch != "stray-lane" {
		t.Errorf("sidecar name/branch = %q/%q, want stray-lane/stray-lane", sc.Name, sc.Branch)
	}
	if sc.OriginalRoot != r.canonicalMain(t) {
		t.Errorf("sidecar original_root = %q, want %q", sc.OriginalRoot, r.canonicalMain(t))
	}
	if sc.CreatedAt == "" {
		t.Error("sidecar created_at is empty")
	}

	// It is managed now: out of the unmanaged section, into the entries.
	out, err := r.listOp(t)
	if err != nil {
		t.Fatalf("list after adopt: %v", err)
	}
	if u := listUnmanaged(t, out); len(u) != 0 {
		t.Errorf("unmanaged after adopt = %+v, want empty", u)
	}
	e := findEntry(t, listEntries(t, out), "stray-lane")
	if e["has_metadata"] != true {
		t.Errorf("adopted entry has_metadata = %v, want true", e["has_metadata"])
	}

	// switch and remove now work on it by name, with no force.
	if _, err := r.switchOp(t, map[string]any{"name": "stray-lane"}); err != nil {
		t.Fatalf("switch to adopted worktree: %v", err)
	}
	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit adopted worktree: %v", err)
	}
	if _, err := r.removeOp(t, map[string]any{"name": "stray-lane"}); err != nil {
		t.Fatalf("remove adopted worktree without force: %v", err)
	}
	if _, statErr := os.Stat(strayPath); !os.IsNotExist(statErr) {
		t.Errorf("adopted worktree still present after remove: %v", statErr)
	}
}

// TestWorktreeAdopt_Refusals drives every state adopt must refuse. Each refusal
// names its own reason and leaves the worktree's provenance as it found it: no
// sidecar appears, and one that already exists is not rewritten.
func TestWorktreeAdopt_Refusals(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		lane string
		// arrange places the worktree and returns its path.
		arrange func(t *testing.T, r *wtRepo) string
		// want is the refusal's sentinel. The invalid-name row has none: its
		// directory and branch agree, so no later guard could refuse it.
		want error
	}{
		{
			// A registered worktree outside the managed root stays switchable and
			// exitable but never evener's to remove or sweep (spec §4 by-path step
			// 4), and adoption is the only thing that would change that.
			name: "outside the managed root",
			lane: "sibling",
			arrange: func(t *testing.T, r *wtRepo) string {
				return r.addSiblingWorktree(t, "sibling", "sibling-branch")
			},
			want: errWorktreeOutsideManagedRoot,
		},
		{
			// git accepts feat+x as a branch; evener's name rule does not.
			name: "name evener would not create",
			lane: "feat+x",
			arrange: func(t *testing.T, r *wtRepo) string {
				return r.addUnmanagedWorktreeFixture(t, "feat+x", "feat+x")
			},
		},
		{
			name: "detached HEAD",
			lane: "stray-lane",
			arrange: func(t *testing.T, r *wtRepo) string {
				path := r.addUnmanagedWorktreeFixture(t, "stray-lane", "stray-lane")
				wtGit(t, path, "checkout", "--detach")
				return path
			},
			want: errWorktreeDetachedHead,
		},
		{
			// A managed worktree's directory name IS its branch name: remove and
			// sweep both delete refs/heads/<name>, so adopting a mismatch would aim
			// them at the wrong branch.
			name: "branch differs from the directory name",
			lane: "stray-lane",
			arrange: func(t *testing.T, r *wtRepo) string {
				return r.addUnmanagedWorktreeFixture(t, "stray-lane", "some-other-branch")
			},
			want: errWorktreeBranchNameMismatch,
		},
		{
			// A lock held by someone else is that owner's occupancy (spec §5 lock
			// state machine), refused rather than raced.
			name: "locked by another session",
			lane: "stray-lane",
			arrange: func(t *testing.T, r *wtRepo) string {
				path := r.addUnmanagedWorktreeFixture(t, "stray-lane", "stray-lane")
				wtGit(t, r.mainRoot, "worktree", "lock", "--reason", "evener:some-other-session", path)
				return path
			},
			want: errWorktreeLockedByAnotherOwner,
		},
		{
			// A second adopt must not relabel an existing lane's creator.
			name: "already managed",
			lane: "lane",
			arrange: func(t *testing.T, r *wtRepo) string {
				return r.createExitedLane(t)
			},
			want: errWorktreeAlreadyManaged,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			path := tc.arrange(t, r)
			metaDir := r.metaDir(t, r.canonicalMain(t))
			before, beforeErr := worktree.ReadSidecar(metaDir, tc.lane)

			_, err := r.adoptOp(t, map[string]any{"path": path})
			if err == nil {
				t.Fatal("adopt accepted the worktree")
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("adopt err = %v, want %v", err, tc.want)
			}
			after, afterErr := worktree.ReadSidecar(metaDir, tc.lane)
			if (beforeErr == nil) != (afterErr == nil) || !reflect.DeepEqual(before, after) {
				t.Errorf("refused adopt changed the sidecar: before (%+v, %v), after (%+v, %v)", before, beforeErr, after, afterErr)
			}
		})
	}
}

// TestWorktreeAdopt_NothingAutoAdopts covers brief step 1(d): an un-adopted
// worktree under the managed root stays un-adopted. remove refuses it even
// with force, sweep leaves it alone as sidecar-less, and neither
// writes a sidecar behind the user's back — adoption is explicit only.
func TestWorktreeAdopt_NothingAutoAdopts(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	strayPath := r.addUnmanagedWorktreeFixture(t, "stray-lane", "stray-lane")
	metaDir := r.metaDir(t, r.canonicalMain(t))

	if _, err := r.listOp(t); err != nil {
		t.Fatalf("list: %v", err)
	}
	if _, scErr := worktree.ReadSidecar(metaDir, "stray-lane"); scErr == nil {
		t.Fatal("list auto-adopted the unmanaged worktree")
	}

	if _, err := r.removeOp(t, map[string]any{"name": "stray-lane", "force": true}); err == nil {
		t.Fatal("remove accepted an un-adopted worktree")
	}
	if _, err := os.Stat(strayPath); err != nil {
		t.Fatalf("remove took the un-adopted worktree: %v", err)
	}

	pruneOut, err := r.sweepOp(t)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if e := findSweepEntry(t, sweepEntries(t, pruneOut, "removed"), "stray-lane"); e != nil {
		t.Fatalf("sweep removed the un-adopted worktree: %+v", e)
	}
	skipped := findSweepEntry(t, sweepEntries(t, pruneOut, "skipped"), "stray-lane")
	if skipped == nil {
		t.Fatal("sweep did not report the un-adopted worktree as skipped")
	}
	if skipped["reason"] != "sidecar-less" {
		t.Errorf("sweep skip reason = %v, want sidecar-less", skipped["reason"])
	}

	if _, statErr := os.Stat(strayPath); statErr != nil {
		t.Errorf("un-adopted worktree was destroyed: %v", statErr)
	}
	if _, scErr := worktree.ReadSidecar(metaDir, "stray-lane"); scErr == nil {
		t.Error("remove/sweep auto-adopted the unmanaged worktree")
	}
}

// A worktree with no record stays unmanaged when a record elsewhere has its
// name.
func TestStraySharingARecordNameStaysUnmanaged(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	projectID := resolvedProjectID(t, r.s.currentEnv(), r.mainRoot)
	recorded := r.createAndLeave(t, "twin")
	custom, err := filepath.EvalSymlinks(packageFixtureTempDir(t, "worktree-dir-*"))
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	r.s.cfg.WorktreeDir = custom
	stray := r.addUnmanagedWorktreeAt(t, filepath.Join(custom, projectID, "twin"), "twin-stray")

	res, err := r.s.worktreeRuntime().List(context.Background())
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(res.Entries) != 1 || res.Entries[0].Path != recorded || len(res.Unmanaged) != 1 || res.Unmanaged[0].Path != stray {
		t.Fatalf("managed = %+v, unmanaged = %+v", res.Entries, res.Unmanaged)
	}
	if _, err := r.s.worktreeRemove(context.Background(), "twin", false, false, true); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if _, err := os.Stat(stray); err != nil {
		t.Fatalf("remove touched the stray: %v", err)
	}
}

// REAL git: with worktree_dir inside the checkout, the user's own worktrees can
// sit in the same directory. No record names them, so no operation may treat
// them as evener's.
func TestUnrecordedWorktreesInTheCreationDirectoryAreNotManaged(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newWorktreeRepo(t)
	r.s.cfg.WorktreeDir = ".worktrees"
	mine := filepath.Join(r.canonicalMain(t), ".worktrees", "mine")
	away := filepath.Join(r.canonicalMain(t), ".worktrees", "away")
	wtGit(t, r.mainRoot, "worktree", "add", "-b", "mine", mine)
	wtGit(t, r.mainRoot, "worktree", "add", "-b", "away", away)
	if err := os.Rename(away, filepath.Join(packageFixtureTempDir(t, "worktree-away-*"), "away")); err != nil {
		t.Fatalf("move away: %v", err)
	}

	res, err := r.s.worktreeRuntime().Sweep(ctx, 0, r.s.worktree.Seams.BeforeStrandedMarkerRelease)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if res.RegistryPruned {
		t.Fatal("prune swept the registry over a worktree no record names")
	}
	r.porcelainEntry(t, away) // still registered

	if _, err := r.s.worktreeRemove(ctx, "mine", true, true, false); err == nil {
		t.Fatal("remove force deleted a worktree no record names")
	}
	if _, err := os.Stat(mine); err != nil {
		t.Fatalf("remove took the user's worktree: %v", err)
	}

	for _, enter := range []func() (WorktreeSwitchResult, error){
		func() (WorktreeSwitchResult, error) { return r.s.worktreeRuntime().SwitchByName(ctx, "mine") },
		func() (WorktreeSwitchResult, error) { return r.s.worktreeRuntime().SwitchByPath(ctx, mine) },
	} {
		if got, err := enter(); err != nil || got.Path != mine {
			t.Fatalf("switch = %+v, %v, want path %s", got, err, mine)
		}
		if r.porcelainEntry(t, mine).Locked {
			t.Fatal("switch locked a worktree no record names")
		}
		if _, err := r.s.worktreeRuntime().ExitOp(ctx, r.s.recordLandedWorktree); err != nil {
			t.Fatalf("exit: %v", err)
		}
	}

	launched := r.restoreWorktreeSession(t, schema.SessionMeta{ID: r.s.id, WorktreeRestoreRoot: r.mainRoot}, mine)
	if r.porcelainEntry(t, mine).Locked {
		t.Fatal("starting inside a worktree no record names locked it")
	}
	resumed := r.restoreWorktreeSession(t, schema.SessionMeta{
		ID: launched.id, WorktreePath: mine, WorktreeManaged: true, WorktreeRestoreRoot: r.mainRoot,
	}, r.mainRoot)
	if got := resumed.currentEnv().WorkingDirectory(); got == mine || r.porcelainEntry(t, mine).Locked {
		t.Fatalf("resume took a worktree no record names (in %s)", got)
	}

	marker := worktree.FormatSessionMarker(r.s.id)
	wtGit(t, r.mainRoot, "worktree", "lock", "--reason", marker, mine)
	r.s.unlockOwnManagedWorktreeAtClose(ctx)
	if !r.porcelainEntry(t, mine).Locked {
		t.Fatal("close unlocked a worktree no record names")
	}
}

// REAL git: the record a removed lane leaves for its branch says nothing about
// a worktree added there since.
func TestRemovedLanesRecordDoesNotClaimItsName(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newWorktreeRepo(t)
	lane := r.createAndLeave(t, "x")
	dead := r.removeAndAddByHand(t, "x", lane)

	if res, err := r.s.worktreeRuntime().SwitchByName(ctx, "x"); err != nil || res.Path != lane {
		t.Fatalf("switch by name = %+v, %v, want path %s", res, err, lane)
	}
	if r.porcelainEntry(t, lane).Locked || r.s.Meta().WorktreeManaged {
		t.Error("switch by name took the worktree for evener's")
	}
	if _, err := r.s.worktreeRuntime().ExitOp(ctx, r.s.recordLandedWorktree); err != nil {
		t.Fatalf("exit: %v", err)
	}
	if _, err := r.s.worktreeRemove(ctx, "x", true, true, true); err == nil {
		t.Error("remove took a worktree no record names")
	}
	if sc, err := worktree.ReadSidecar(r.metaDir(t, r.canonicalMain(t)), "x"); err != nil || sc != dead {
		t.Errorf("record = %+v (err %v), want it left for the branch", sc, err)
	}

	if _, err := r.s.worktreeRuntime().Adopt(ctx, lane); err != nil {
		t.Fatalf("adopt: %v", err)
	}
	r.assertLaneManageable(t, "x", lane)
}

// A delegate lane's record can keep a branch named otherwise. Taking the name
// over would leave that branch with no record.
func TestAdoptKeepsARecordOfAnotherBranch(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	metaDir := r.metaDir(t, r.canonicalMain(t))
	lane := r.createAndLeave(t, "x")
	r.removeAndAddByHand(t, "x", lane)
	wtGit(t, r.mainRoot, "branch", "kept")
	if err := worktree.UpdateSidecar(metaDir, "x", func(sc *worktree.Sidecar) { sc.Branch = "kept" }); err != nil {
		t.Fatalf("UpdateSidecar: %v", err)
	}
	if res, err := r.s.worktreeRuntime().Adopt(context.Background(), lane); err == nil {
		t.Errorf("adopt = %+v, want a refusal", res)
	}
	if sc, err := worktree.ReadSidecar(metaDir, "x"); err != nil || sc.Branch != "kept" || !sc.WorktreeRemoved {
		t.Errorf("record = %+v (err %v), want it unchanged", sc, err)
	}
}

// The close that refuses the swap also cancels the request context the op's
// git runner is bound to; the target's unlock must not go through it.
func TestWorktreeSwitch_RefusedMidSwapUnlocksTheTargetOnACancelledRequestContext(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	r := sr.wt()
	resA, err := r.create(t, map[string]any{"name": "a"})
	if err != nil {
		t.Fatalf("create a: %v", err)
	}
	laneA := resA["path"].(string)
	if _, err := r.create(t, map[string]any{"name": "b"}); err != nil {
		t.Fatalf("create b: %v", err)
	}
	contextBoundScriptedGit(sr)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	closeDone := armCloseDuringSwap(r, cancel)

	_, err = r.s.worktreeRuntime().SwitchByName(ctx, "a")
	<-closeDone

	if err == nil {
		t.Fatal("switch succeeded while the session closed under its swap, want a refusal")
	}
	if _, locked, reason := sr.laneLocked(t, laneA); locked {
		t.Errorf("the refused switch left the target %s locked (%q), want it unlocked again", laneA, reason)
	}
}

// A switch refused mid-swap has already locked the target and unlocked the
// lane it was leaving. It gives the target's lock back and leaves the previous
// lane as the leave left it: the refusal means the session is closing, and
// its close unlocks its own lane on the way out — a re-lock landing after that
// would strand the lane under a dead session's marker, which prune skips and
// remove refuses. The session's recorded state stays where it was.
func TestWorktreeSwitch_RefusedMidSwapRestoresThePreviousLocks(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	r := sr.wt()
	resA, err := r.create(t, map[string]any{"name": "a"})
	if err != nil {
		t.Fatalf("create a: %v", err)
	}
	laneA := resA["path"].(string)
	resB, err := r.create(t, map[string]any{"name": "b"})
	if err != nil {
		t.Fatalf("create b: %v", err)
	}
	laneB := resB["path"].(string)
	marker := worktree.FormatSessionMarker(r.s.id)
	if _, locked, reason := sr.laneLocked(t, laneB); !locked || reason != marker {
		t.Fatalf("lane b before the switch: locked=%v %q, want locked with %q", locked, reason, marker)
	}
	if _, locked, _ := sr.laneLocked(t, laneA); locked {
		t.Fatal("lane a is still locked before the switch; the create of b should have left it")
	}
	closeDone := armCloseDuringSwap(r, nil)

	_, err = r.switchOp(t, map[string]any{"name": "a"})
	<-closeDone

	if err == nil {
		t.Fatal("switch succeeded while the session closed under its swap, want a refusal")
	}
	if _, locked, reason := sr.laneLocked(t, laneA); locked {
		t.Errorf("the refused switch left the target %s locked (%q), want it unlocked again", laneA, reason)
	}
	if _, locked, reason := sr.laneLocked(t, laneB); locked && reason == marker {
		t.Errorf("the refused switch left the previous lane %s locked with the closed session's marker %q; nothing will ever release it", laneB, reason)
	}
	r.s.mu.Lock()
	current := r.s.worktree.CurrentPath()
	r.s.mu.Unlock()
	if current != laneB {
		t.Errorf("recorded current worktree = %q after the refused switch, want %q unchanged", current, laneB)
	}
	if got := r.s.Meta().WorktreePath; got != laneB {
		t.Errorf("Meta().WorktreePath = %q after the refused switch, want %q unchanged", got, laneB)
	}
}

// The mirror of TestWorktreeCreate_CloseWaitsForTheRefusedCreateRollback: the
// refused switch's target unlock runs in a defer, after the swap has left the
// close fence, on a control runner of its own. Its git forks on the process
// table the close reaps, so the close has to wait for it — walk past it and the
// target keeps this session's own marker, which prune skips and nothing
// automatic ever clears.
func TestWorktreeSwitch_CloseWaitsForTheRefusedSwitchTargetUnlock(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	r := sr.wt()
	resA, err := r.create(t, map[string]any{"name": "a"})
	if err != nil {
		t.Fatalf("create a: %v", err)
	}
	laneA := resA["path"].(string)
	if _, err := r.create(t, map[string]any{"name": "b"}); err != nil {
		t.Fatalf("create b: %v", err)
	}

	cleanupObserved := make(chan struct{})
	var cleanupDuringUnlock, holding atomic.Bool
	r.s.cfg.testOnly.envCleanupObserved = func(execenv.ExecutionEnvironment) { close(cleanupObserved) }
	closeAwaiting := observeCloseAwaitingEnvWork(r.s)
	rollbackHeld := make(chan struct{})

	// Hold the rollback at the one command that identifies it — the unlock of
	// the switch target — and watch for the close reaching environment cleanup
	// while it is held. Installed after the setup creates, and the close's own
	// unlock targets lane b (the recorded current worktree), so only the
	// rollback can match. The wait happens before the scripted double is
	// entered, so it never blocks the close's git behind it.
	base := r.s.cfg.testOnly.worktreeGitRunner
	r.s.cfg.testOnly.worktreeGitRunner = func(ctx context.Context, env execenv.ExecutionEnvironment) worktree.GitRunner {
		inner := base(ctx, env)
		return func(args ...string) (string, error) {
			if len(args) == 3 && args[0] == "worktree" && args[1] == "unlock" && args[2] == laneA &&
				holding.CompareAndSwap(false, true) {
				close(rollbackHeld)
				if closeWalkedPastHeldWork(t, closeAwaiting, cleanupObserved) {
					cleanupDuringUnlock.Store(true)
				}
			}
			return inner(args...)
		}
	}

	closeDone := armCloseDuringSwap(r, nil)
	// The swap is refused as soon as the close begins, and the rollback only
	// starts after it. Hold the close short of its environment-work join until
	// the rollback's git is held, so the join it then arrives at can only be
	// blocked by an admission that covers the rollback.
	armedCloseBegun := r.s.cfg.testOnly.closeAfterDisposeSweepJoin
	r.s.cfg.testOnly.closeAfterDisposeSweepJoin = func() {
		armedCloseBegun()
		awaitCloseFenceSignal(t, rollbackHeld, "the refused switch holding its target unlock")
	}

	_, err = r.switchOp(t, map[string]any{"name": "a"})
	<-closeDone

	if err == nil {
		t.Fatal("switch succeeded while the session closed under its swap, want a refusal")
	}
	if !holding.Load() {
		t.Fatal("the rollback never unlocked the switch target; the test observed nothing")
	}
	if cleanupDuringUnlock.Load() {
		t.Error("the close cleaned the session's environment while the refused switch's target unlock was still running")
	}
	if _, locked, reason := sr.laneLocked(t, laneA); locked {
		t.Errorf("the refused switch left the target %s locked (%q), want it unlocked again", laneA, reason)
	}
}
