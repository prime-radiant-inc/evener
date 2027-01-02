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
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/sandbox"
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

func scriptedEnvironmentInfo(env execenv.ExecutionEnvironment, clk clock.Clock) schema.EnvironmentInfo {
	return schema.EnvironmentInfo{
		WorkingDir: env.WorkingDirectory(),
		Platform:   "scripted",
		OSVersion:  "scripted",
		Today:      clk.Now().UTC().Format("2006-01-02"),
	}
}

func TestWorktreeControlRunUsesConfiguredGitRunner(t *testing.T) {
	t.Parallel()

	called := false
	s := newSession(t, withConfig(SessionConfig{
		MaxSubagentDepth: 1,
		testOnly: testConfig{
			skipGitSnapshot: true,
			environmentInfo: scriptedEnvironmentInfo,
			worktreeGitRunner: func(context.Context, execenv.ExecutionEnvironment) worktree.GitRunner {
				called = true
				return func(args ...string) (string, error) {
					if len(args) != 1 || args[0] != "sentinel" {
						t.Fatalf("args = %q, want sentinel", args)
					}
					return "scripted", nil
				}
			},
		},
	}))

	run, _, done, err := s.worktreeRuntime().ControlRun(context.Background(), t.TempDir())
	if err != nil {
		t.Fatalf("worktreeControlRun: %v", err)
	}
	defer done()
	got, err := run("sentinel")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !called {
		t.Fatal("configured Git runner was not used")
	}
	if got != "scripted" {
		t.Fatalf("output = %q, want scripted", got)
	}
}

func TestSessionUsesConfiguredEnvironmentSnapshot(t *testing.T) {
	t.Parallel()

	called := false
	s := newSession(t, withConfig(SessionConfig{
		MaxSubagentDepth: 1,
		testOnly: testConfig{
			skipGitSnapshot: true,
			environmentInfo: func(env execenv.ExecutionEnvironment, _ clock.Clock) schema.EnvironmentInfo {
				called = true
				return schema.EnvironmentInfo{WorkingDir: env.WorkingDirectory(), Platform: "scripted", OSVersion: "scripted"}
			},
		},
	}))
	if !called {
		t.Fatal("configured environment snapshot was not used")
	}
	if got := s.envInfo.Platform; got != "scripted" {
		t.Fatalf("environment platform = %q, want scripted", got)
	}
}

// scriptedLaneForModel adds one locked managed lane straight through the model,
// bypassing the session, for tests whose subject is the model's own answers.
func scriptedLaneForModel(t *testing.T, g *scriptedWorktreeGit, name, path string) {
	t.Helper()
	if _, err := g.run("worktree", "add", "--lock", "--reason", "scripted", "-b", name, "--", path, "base-sha"); err != nil {
		t.Fatalf("worktree add %q: %v", name, err)
	}
}

// TestScriptedWorktreeGitDerivesDirtinessFromDisk pins the status arm to the
// lane's real contents. It is the assertion a constant clean answer cannot
// satisfy, which is what keeps the arm honest: a model that always reports
// clean lets every dirty-detection assertion on this harness pass regardless of
// what the production predicate does.
func TestScriptedWorktreeGitDerivesDirtinessFromDisk(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	git := newScriptedWorktreeGit(root)
	lane := filepath.Join(root, "lane")
	scriptedLaneForModel(t, git, "feature", lane)

	clean, offending, err := worktree.CleanTree(git.run, lane)
	if err != nil {
		t.Fatalf("CleanTree on fresh lane: %v", err)
	}
	if !clean || len(offending) != 0 {
		t.Fatalf("fresh lane: clean=%v offending=%v, want clean with nothing offending", clean, offending)
	}

	if err := os.MkdirAll(filepath.Join(lane, "sub"), 0o755); err != nil {
		t.Fatalf("mkdir lane subdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(lane, "sub", "work.txt"), []byte("uncommitted"), 0o644); err != nil {
		t.Fatalf("write uncommitted file: %v", err)
	}

	clean, offending, err = worktree.CleanTree(git.run, lane)
	if err != nil {
		t.Fatalf("CleanTree on dirty lane: %v", err)
	}
	if clean {
		t.Fatal("lane holding an uncommitted file reported clean")
	}
	if len(offending) != 1 || offending[0] != "?? sub/work.txt" {
		t.Fatalf("offending = %q, want [\"?? sub/work.txt\"]", offending)
	}
}

// TestScriptedWorktreeGitRefusesUnmodeledMergeVerdicts pins the merged
// predicate's arms to a loud failure. The model has no commit graph, so any
// answer it gave would be a stub of the very verdict the caller is asking
// about, and a merged-outcome assertion would pass without the predicate being
// exercised at all.
func TestScriptedWorktreeGitRefusesUnmodeledMergeVerdicts(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	git := newScriptedWorktreeGit(root)
	lane := filepath.Join(root, "lane")
	scriptedLaneForModel(t, git, "feature", lane)

	if _, err := git.run("merge-base", "--is-ancestor", "base-sha", "base-sha"); err == nil {
		t.Fatal("merge-base --is-ancestor answered a verdict the model does not derive")
	}
	if _, err := git.run("cherry", "base-sha", "base-sha", "base-sha"); err == nil {
		t.Fatal("cherry answered a verdict the model does not derive")
	}

	if _, err := worktree.Merged(git.run, "base-sha", "main", "base-sha"); err == nil {
		t.Fatal("Merged reported an outcome; the model must make the caller fail loudly instead")
	}
}

func TestScriptedWorktreeSessionPreservesLockAndRestoreInvariants(t *testing.T) {
	t.Parallel()
	h := newScriptedWorktreeSession(t)

	first, err := h.exec(map[string]any{"operation": "create", "name": "alpha"})
	if err != nil {
		t.Fatalf("create alpha: %v", err)
	}
	alpha, _ := first["path"].(string)
	h.requireCurrent(t, alpha, true)
	h.requireOwnLock(t, alpha)

	second, err := h.exec(map[string]any{"operation": "create", "name": "beta"})
	if err != nil {
		t.Fatalf("create beta: %v", err)
	}
	beta, _ := second["path"].(string)
	h.requireCurrent(t, beta, true)
	h.requireUnlocked(t, alpha)
	h.requireOwnLock(t, beta)

	if _, err := h.exec(map[string]any{"operation": "switch", "name": "alpha"}); err != nil {
		t.Fatalf("switch alpha: %v", err)
	}
	h.requireCurrent(t, alpha, true)
	h.requireOwnLock(t, alpha)
	h.requireUnlocked(t, beta)

	if _, err := h.exec(map[string]any{"operation": "exit"}); err != nil {
		t.Fatalf("exit: %v", err)
	}
	h.requireAtRoot(t)
	h.requireUnlocked(t, alpha)

	h.setLock(beta, "evener:foreign-session")
	before := h.s.currentEnv().WorkingDirectory()
	if _, err := h.exec(map[string]any{"operation": "switch", "name": "beta"}); err == nil {
		t.Fatal("switch to a foreign-locked worktree succeeded")
	}
	if got := h.s.currentEnv().WorkingDirectory(); got != before {
		t.Fatalf("foreign-lock refusal moved the session to %q, want %q", got, before)
	}
	h.requireForeignLock(t, beta, "evener:foreign-session")
}

// scriptedWorktreeSession drives a real Session through its registered
// manage_worktree tool while scriptedWorktreeGit replaces only Git's external
// command boundary. Files under t.TempDir are deliberate: the production
// worktree orchestration owns sidecars and .git pointer files through os.*, so
// keeping that layer real exercises the same persistence and structural-root
// paths without a host Git process.
type scriptedWorktreeSession struct {
	t    *testing.T
	s    *Session
	git  *scriptedWorktreeGit
	root string
}

func newScriptedWorktreeSession(t *testing.T) *scriptedWorktreeSession {
	t.Helper()
	root := scriptedCanonicalDir(t, t.TempDir())
	stateDir := scriptedCanonicalDir(t, t.TempDir())
	if err := os.MkdirAll(filepath.Join(root, ".git", "worktrees"), 0o755); err != nil {
		t.Fatalf("create scripted main git dir: %v", err)
	}

	git := newScriptedWorktreeGit(root)
	cfg := SessionConfig{
		MaxSubagentDepth: 1,
		StateDir:         stateDir,
		clock:            agenttest.NewFakeClock(),
		testOnly: testConfig{
			skipGitSnapshot:             true,
			minimalSystemPrompt:         true,
			minimalWorktreeToolRegistry: true,
			noSyncJobStore:              true,
			worktreeGitRunner: func(context.Context, execenv.ExecutionEnvironment) worktree.GitRunner {
				return git.run
			},
			environmentInfo: scriptedEnvironmentInfo,
		},
	}
	s := newSession(t, withDir(root), withConfig(cfg))
	return &scriptedWorktreeSession{t: t, s: s, git: git, root: root}
}

func scriptedCanonicalDir(t *testing.T, path string) string {
	t.Helper()
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q): %v", path, err)
	}
	return filepath.Clean(canonical)
}

func (h *scriptedWorktreeSession) exec(args map[string]any) (map[string]any, error) {
	h.t.Helper()
	rt := h.s.reg.Get("manage_worktree")
	if rt == nil || rt.Exec == nil {
		h.t.Fatal("manage_worktree is not registered with an executor")
	}
	out, err := rt.Exec(context.Background(), h.s.currentEnv(), args)
	if err != nil {
		return nil, err
	}
	result, ok := out.(map[string]any)
	if !ok {
		h.t.Fatalf("manage_worktree result is %T, want map[string]any", out)
	}
	return result, nil
}

func (h *scriptedWorktreeSession) requireCurrent(t *testing.T, path string, managed bool) {
	t.Helper()
	if got := h.s.currentEnv().WorkingDirectory(); got != path {
		t.Fatalf("current working directory = %q, want %q", got, path)
	}
	h.s.mu.Lock()
	current, gotManaged := h.s.worktree.CurrentPath(), h.s.worktree.CurrentManaged()
	h.s.mu.Unlock()
	if current != path || gotManaged != managed {
		t.Fatalf("session worktree state = (%q, %v), want (%q, %v)", current, gotManaged, path, managed)
	}
}

func (h *scriptedWorktreeSession) requireAtRoot(t *testing.T) {
	t.Helper()
	if got := h.s.currentEnv().WorkingDirectory(); got != h.root {
		t.Fatalf("current working directory = %q, want root %q", got, h.root)
	}
	h.s.mu.Lock()
	current, restore := h.s.worktree.CurrentPath(), h.s.worktree.RestoreEnv()
	h.s.mu.Unlock()
	if current != "" || restore != nil {
		t.Fatalf("session did not clear worktree restore state: current=%q restore=%v", current, restore)
	}
}

func (h *scriptedWorktreeSession) requireOwnLock(t *testing.T, path string) {
	t.Helper()
	entry := h.git.entry(path)
	if entry == nil {
		t.Fatalf("no scripted Git entry for %q", path)
	}
	want := worktree.FormatSessionMarker(h.s.id)
	if entry.lockReason != want {
		t.Fatalf("lock for %q = %q, want own marker %q", path, entry.lockReason, want)
	}
}

func (h *scriptedWorktreeSession) requireUnlocked(t *testing.T, path string) {
	t.Helper()
	entry := h.git.entry(path)
	if entry == nil {
		t.Fatalf("no scripted Git entry for %q", path)
	}
	if entry.lockReason != "" {
		t.Fatalf("lock for %q = %q, want unlocked", path, entry.lockReason)
	}
}

func (h *scriptedWorktreeSession) requireForeignLock(t *testing.T, path, reason string) {
	t.Helper()
	entry := h.git.entry(path)
	if entry == nil || entry.lockReason != reason {
		got := ""
		if entry != nil {
			got = entry.lockReason
		}
		t.Fatalf("lock for %q = %q, want foreign reason %q", path, got, reason)
	}
}

func (h *scriptedWorktreeSession) setLock(path, reason string) {
	h.t.Helper()
	entry := h.git.entry(path)
	if entry == nil {
		h.t.Fatalf("no scripted Git entry for %q", path)
	}
	entry.lockReason = reason
}

// scriptedLaneRepo is the delegate-lane counterpart to wtRepo: the same session
// orchestration and the same on-disk sidecars and .git pointer files, with
// scriptedWorktreeGit standing in for the git binary.
//
// WHEN TO USE THIS instead of newWorktreeRepo: only for a test whose subject is
// evener's own decision-making — which refusal rung fires, what event is emitted,
// what evener wrote to its own metadata, control flow. A test whose subject is
// git's observable behavior (real registry effects, real ancestry or dirty
// detection, real porcelain output, real ref rules) MUST use the real-git
// wtRepo harness, or it would be asserting against the model in
// session_tools_worktree_remove_test.go rather than against git. See
// docs/developing-evener/testing.md.
//
// The saving is large enough to matter: a real-git lane test averages ~1.2s and
// spawns ~14 git subprocesses; a scripted one runs in ~0.04s.
type scriptedLaneRepo struct {
	t        *testing.T
	s        *Session
	git      *scriptedWorktreeGit
	mainRoot string
	stateDir string
	clock    *agenttest.FakeClock
}

// newScriptedLaneRepo builds a session whose worktree git boundary is scripted,
// rooted at a real temp directory so sidecar and .git-pointer persistence stays
// real. cfgFns may adjust the SessionConfig before the session is built.
func newScriptedLaneRepo(t *testing.T) *scriptedLaneRepo {
	t.Helper()
	return newScriptedLaneRepoWithClock(t, agenttest.NewFakeClock())
}

// newScriptedLaneRepoWithClock is newScriptedLaneRepo with a caller-owned fake
// clock, for tests that advance time to fire a lane timer.
func newScriptedLaneRepoWithClock(t *testing.T, clk *agenttest.FakeClock) *scriptedLaneRepo {
	t.Helper()
	cfg := worktreeTestSessionConfig()
	cfg.clock = clk
	return newScriptedLaneRepoWithConfig(t, cfg)
}

// newScriptedLaneRepoWithConfig builds the session from a caller-supplied config,
// overlaying only what the scripted boundary requires. A caller that needs a
// specific spawn parentage or clock sets it on cfg.
func newScriptedLaneRepoWithConfig(t *testing.T, cfg SessionConfig) *scriptedLaneRepo {
	t.Helper()
	root := scriptedCanonicalDir(t, t.TempDir())
	stateDir := scriptedCanonicalDir(t, t.TempDir())
	for _, dir := range []string{"worktrees", "objects", "refs"} {
		if err := os.MkdirAll(filepath.Join(root, ".git", dir), 0o755); err != nil {
			t.Fatalf("create scripted main git dir: %v", err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatalf("create scripted main git dir: %v", err)
	}

	git := newScriptedWorktreeGit(root)
	cfg.StateDir = stateDir
	if cfg.MaxSubagentDepth == 0 {
		cfg.MaxSubagentDepth = 1
	}
	cfg.testOnly.skipGitSnapshot = true
	cfg.testOnly.minimalSystemPrompt = true
	cfg.testOnly.noSyncJobStore = true
	cfg.testOnly.environmentInfo = scriptedEnvironmentInfo
	cfg.testOnly.worktreeGitRunner = func(context.Context, execenv.ExecutionEnvironment) worktree.GitRunner {
		return git.run
	}

	s := newSession(t, withDir(root), withConfig(cfg))
	s.stateDir = stateDir
	s.mu.Lock()
	s.worktree.SetGitVersionOK(true)
	s.mu.Unlock()

	clock, _ := cfg.clock.(*agenttest.FakeClock)
	return &scriptedLaneRepo{t: t, s: s, git: git, mainRoot: root, stateDir: stateDir, clock: clock}
}

// laneLocked reports the scripted registry's lock state for path, matching
// wtRepo.laneLocked's signature so a converted test body needs no edit.
func (r *scriptedLaneRepo) laneLocked(t *testing.T, path string) (present, locked bool, reason string) {
	t.Helper()
	entry := r.git.entry(path)
	if entry == nil {
		return false, false, ""
	}
	return true, entry.lockReason != "", entry.lockReason
}

// lanePresent reports whether the scripted registry still has an entry.
func (r *scriptedLaneRepo) lanePresent(path string) bool {
	return r.git.entry(path) != nil
}

// branchExists reports whether the scripted branch set still carries name.
func (r *scriptedLaneRepo) branchExists(t *testing.T, name string) bool {
	t.Helper()
	_, ok := r.git.branches[name]
	return ok
}

// unlockLane releases a lane's lock directly, standing in for the foreign
// session's close-time unlock that leaves the lane as residue.
func (r *scriptedLaneRepo) unlockLane(t *testing.T, path string) {
	t.Helper()
	entry := r.git.entry(path)
	if entry == nil {
		t.Fatalf("no scripted entry for %q", path)
	}
	entry.lockReason = ""
}

// setLaneLock forces a lane's lock reason, for seeding a foreign or bare lock.
func (r *scriptedLaneRepo) setLaneLock(t *testing.T, path, reason string) {
	t.Helper()
	entry := r.git.entry(path)
	if entry == nil {
		t.Fatalf("no scripted entry for %q", path)
	}
	entry.lockReason = reason
}

// removeLane deregisters a lane and deletes its directory, standing in for
// `git worktree remove --force`.
func (r *scriptedLaneRepo) removeLane(t *testing.T, path string) {
	t.Helper()
	if _, err := r.git.run("worktree", "remove", "--force", "--", path); err != nil {
		t.Fatalf("scripted worktree remove %q: %v", path, err)
	}
}

// failLockRunner makes `worktree lock` fail while the returned flag is set,
// wrapping the scripted runner rather than real git. The returned observer reads
// lane state under the same mutex the boundary holds, which a test driving a
// retry TIMER must use instead of reading the model directly — see
// serializeGitAccess for why.
func (r *scriptedLaneRepo) failLockRunner() (*atomic.Bool, *scriptedLaneObserver) {
	var fail atomic.Bool
	obs := &scriptedLaneObserver{r: r}
	r.s.cfg.testOnly.worktreeGitRunner = func(context.Context, execenv.ExecutionEnvironment) worktree.GitRunner {
		return func(args ...string) (string, error) {
			obs.mu.Lock()
			defer obs.mu.Unlock()
			if fail.Load() && len(args) >= 2 && args[0] == "worktree" && args[1] == "lock" {
				return "", errors.New("injected worktree lock failure")
			}
			return r.git.run(args...)
		}
	}
	return &fail, obs
}

// laneMetaDir is the records directory holding the record of a lane that has one.
func laneMetaDir(t *testing.T, s *Session, name, lanePath string) string {
	t.Helper()
	metaDir, _, err := worktree.LaneRecord(s.currentStateDir(), name, lanePath)
	if err != nil {
		t.Fatalf("laneRecord(%s, %s): %v", name, lanePath, err)
	}
	return metaDir
}

// ageBeyondGrace backdates a lane's sidecar mtime past laneGrace, so a residue
// sweep considers it collectible. The sidecar is evener's own metadata and stays a
// real file under the scripted boundary; lanePath locates it the same way
// production does.
func (r *scriptedLaneRepo) ageBeyondGrace(t *testing.T, delegateID, lanePath string) {
	t.Helper()
	ageSidecar(t, laneMetaDir(t, r.s, delegateID, lanePath), delegateID, laneGrace+time.Minute)
}

// stableDisposalClosurePresent reads the stable resumability closure for
// delegateID under the scripted boundary.
func (r *scriptedLaneRepo) stableDisposalClosurePresent(t *testing.T, delegateID string) bool {
	t.Helper()
	return r.wt().stableDisposalClosurePresent(t, delegateID)
}

// wrapRunner interposes mw in front of the session's worktree git runner, so a
// test can inject a git-level failure the scripted model does not itself model
// (git refusing to remove a dirty worktree, or to lock an already-locked one).
// mw receives the next runner in the chain, so wraps compose.
func (r *scriptedLaneRepo) wrapRunner(mw func(next worktree.GitRunner, args []string) (string, error)) {
	inner := r.s.cfg.testOnly.worktreeGitRunner
	r.s.cfg.testOnly.worktreeGitRunner = func(ctx context.Context, env execenv.ExecutionEnvironment) worktree.GitRunner {
		next := inner(ctx, env)
		return func(args ...string) (string, error) { return mw(next, args) }
	}
}

// seedIsolationLane creates a stable-controller lane descriptor and lifecycle
// through the real production path under the scripted git boundary.
func (r *scriptedLaneRepo) seedIsolationLane(t *testing.T) (delegateID, lanePath string) {
	t.Helper()
	delegateID, lanePath, _ = r.wt().seedStableIsolationLane(t)
	return delegateID, lanePath
}

// wt exposes the scripted session through wtRepo, so the shared manage_worktree
// operation drivers (create, switchOp, exitOp, removeOp, sweepOp, listOp) and
// path helpers (managedPath, canonicalMain, metaDir) drive it unchanged. head is
// the scripted model's main tip, the SHA every lane is based on.
func (r *scriptedLaneRepo) wt() *wtRepo {
	return &wtRepo{s: r.s, mainRoot: r.mainRoot, stateDir: r.stateDir, head: r.git.branches["main"]}
}

// sessionAt builds an additional session over the SAME scripted git boundary,
// main repo and state dir, rooted at dir: a second session for a cross-session
// guard, or a session launched directly inside a lane (which therefore has no
// saved restore env).
func (r *scriptedLaneRepo) sessionAt(t *testing.T, dir string) *scriptedLaneRepo {
	t.Helper()
	cfg := worktreeTestSessionConfig()
	cfg.StateDir = r.stateDir
	cfg.clock = r.s.cfg.clock
	cfg.testOnly.environmentInfo = scriptedEnvironmentInfo
	cfg.testOnly.worktreeGitRunner = func(context.Context, execenv.ExecutionEnvironment) worktree.GitRunner {
		return r.git.run
	}

	s := newSession(t, withDir(dir), withConfig(cfg))
	s.stateDir = r.stateDir
	s.mu.Lock()
	s.worktree.SetGitVersionOK(true)
	s.mu.Unlock()
	return &scriptedLaneRepo{t: t, s: s, git: r.git, mainRoot: r.mainRoot, stateDir: r.stateDir, clock: r.clock}
}

// seedBranch adds a branch to the scripted branch set at the main tip, standing
// in for `git branch <name>` in the main checkout.
func (r *scriptedLaneRepo) seedBranch(t *testing.T, name string) {
	t.Helper()
	if _, exists := r.git.branches[name]; exists {
		t.Fatalf("scripted branch %q already exists", name)
	}
	r.git.branches[name] = r.git.branches["main"]
}

// addLane registers an unlocked worktree at path on a new branch, standing in
// for a `git worktree add` that manage_worktree did not perform — the fixture
// for a session that was launched inside a lane rather than entering one.
func (r *scriptedLaneRepo) addLane(t *testing.T, name, path string) {
	t.Helper()
	if _, err := r.git.run("worktree", "add", "--lock", "--reason", "", "-b", name, "--", path, r.git.branches["main"]); err != nil {
		t.Fatalf("scripted worktree add %q: %v", name, err)
	}
}

// reportGitVersion makes the boundary answer `git version` with version,
// leaving every other command to the scripted model — the fixture for the
// once-per-session version preflight.
func (r *scriptedLaneRepo) reportGitVersion(version string) {
	r.s.cfg.testOnly.worktreeGitRunner = func(context.Context, execenv.ExecutionEnvironment) worktree.GitRunner {
		return func(args ...string) (string, error) {
			if len(args) == 1 && args[0] == "version" {
				return "git version " + version + "\n", nil
			}
			return r.git.run(args...)
		}
	}
}

// gitCalls returns the argv of every command the session has sent to the
// scripted boundary, for a test whose subject is that evener refused BEFORE
// reaching git.
func (r *scriptedLaneRepo) gitCalls() [][]string { return r.git.calls }

// sawGitCommand reports whether any recorded argv starts with prefix.
func (r *scriptedLaneRepo) sawGitCommand(prefix ...string) bool {
	return r.git.sawCommand(prefix...)
}

// seedForeignUnlockedLane creates a delegate lane whose job record this session
// does NOT own (createDelegateWorktree records no job), then unlocks it — the
// shape a foreign session leaves behind at its clean close, and the input to a
// P3 residue sweep.
func (r *scriptedLaneRepo) seedForeignUnlockedLane(t *testing.T) (delegateID, lanePath string) {
	t.Helper()
	delegateID = r.s.delegateController.newDelegateID()
	path, _, _, _, _, err := r.s.createDelegateWorktree(context.Background(), delegateID, delegateID)
	if err != nil {
		t.Fatalf("createDelegateWorktree: %v", err)
	}
	r.unlockLane(t, path)
	return delegateID, path
}

// addManagedLane registers an unlocked MANAGED (non-delegate) worktree named
// name under the project's lane directory and writes its sidecar, the
// counterpart to wtRepo.addManagedWorktreeFixture: the shape a kept
// manage_worktree lane has after a clean close, carrying no DelegateID.
func (r *scriptedLaneRepo) addManagedLane(t *testing.T, name string) string {
	t.Helper()
	wt := r.wt()
	canonicalMain := wt.canonicalMain(t)
	path := wt.managedPath(t, canonicalMain, name)
	metaDir := wt.metaDir(t, canonicalMain)
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatalf("mkdir metaDir: %v", err)
	}
	sc := worktree.Sidecar{
		Name:           name,
		Branch:         name,
		BaseSHA:        r.git.branches["main"],
		MergeTarget:    "main",
		OriginalRoot:   canonicalMain,
		CreatorSession: r.s.id,
		CreatedAt:      time.Now().UTC().Format(time.RFC3339),
	}
	if err := worktree.WriteSidecarExcl(metaDir, name, sc); err != nil {
		t.Fatalf("write sidecar: %v", err)
	}
	r.addLane(t, name, path)
	return path
}

// addSiblingLane registers an unlocked worktree OUTSIDE the managed lane
// directory, at a symlink-resolved temp path — the scripted counterpart to
// wtRepo.addSiblingWorktree: a worktree registered to this repository that
// manage_worktree never created and therefore never locks.
func (r *scriptedLaneRepo) addSiblingLane(t *testing.T, dirName, branch string) string {
	t.Helper()
	path := filepath.Join(scriptedCanonicalDir(t, t.TempDir()), dirName)
	r.addLane(t, branch, path)
	return path
}

// scriptedGitRepoEnvironmentInfo reports the launch cwd as a git checkout on top
// of the plain scripted snapshot. The §5 init-inside occupancy rule no longer
// depends on it (it decides repo-ness structurally since #4132), but these
// sessions do launch inside a git worktree, so the snapshot should say so.
func scriptedGitRepoEnvironmentInfo(env execenv.ExecutionEnvironment, clk clock.Clock) schema.EnvironmentInfo {
	info := scriptedEnvironmentInfo(env, clk)
	info.IsGitRepo = true
	return info
}

// launchInside is sessionAt for a session that must run the §5 init-inside
// occupancy rule during its own construction: the environment snapshot reports
// the launch cwd as a git checkout.
func (r *scriptedLaneRepo) launchInside(t *testing.T, dir string) *scriptedLaneRepo {
	t.Helper()
	cfg := worktreeTestSessionConfig()
	cfg.StateDir = r.stateDir
	cfg.clock = r.s.cfg.clock
	cfg.testOnly.environmentInfo = scriptedGitRepoEnvironmentInfo
	cfg.testOnly.worktreeGitRunner = func(context.Context, execenv.ExecutionEnvironment) worktree.GitRunner {
		return r.git.run
	}

	s := newSession(t, withDir(dir), withConfig(cfg))
	s.stateDir = r.stateDir
	s.mu.Lock()
	s.worktree.SetGitVersionOK(true)
	s.mu.Unlock()
	return &scriptedLaneRepo{t: t, s: s, git: r.git, mainRoot: r.mainRoot, stateDir: r.stateDir, clock: r.clock}
}

// restoreSession restores a session from meta over the SAME scripted git
// boundary, main repo and state dir, rooted at launchDir — the resume-path
// counterpart to sessionAt, so the pre-init worktree re-entry step runs against
// the scripted registry.
func (r *scriptedLaneRepo) restoreSession(t *testing.T, meta schema.SessionMeta, launchDir string) *Session {
	t.Helper()
	sess, err := r.restoreSessionOn(execenv.NewLocalExecutionEnvironment(launchDir), meta, r.restoreConfig())
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	return sess
}

// restoreSessionOn restores meta onto a caller-built environment with cfg (the
// scripted boundary from restoreConfig plus whatever the caller adds), filling
// the profile defaults the harness's sessions use. The caller owns the error
// and the close.
func (r *scriptedLaneRepo) restoreSessionOn(env execenv.ExecutionEnvironment, meta schema.SessionMeta, cfg RestoreSessionConfig) (*Session, error) {
	if meta.ProfileID == "" {
		meta.ProfileID = "openai"
	}
	if meta.Model == "" {
		meta.Model = "gpt-5.2"
	}
	return RestoreSessionFromMetaWithConfig(w3init_restoreClient(), NewOpenAIProfile("gpt-5.2"), env, meta, cfg)
}

// restoreConfig is the restore-side counterpart of the session config
// newScriptedLaneRepoWithConfig overlays: the same scripted git boundary,
// against r's isolated state dir.
func (r *scriptedLaneRepo) restoreConfig() RestoreSessionConfig {
	return RestoreSessionConfig{StateDir: r.stateDir, testOnly: testConfig{
		skipGitSnapshot:     true,
		minimalSystemPrompt: true,
		noSyncJobStore:      true,
		environmentInfo:     scriptedEnvironmentInfo,
		worktreeGitRunner: func(context.Context, execenv.ExecutionEnvironment) worktree.GitRunner {
			return r.git.run
		},
	}}
}

// launchSession is the scripted counterpart of wtLaunchSession: a managed
// "launch" lane registered as if a prior create had made it, a second session
// rooted INSIDE it (so it has no saved restore env of its own), and a "work"
// lane created from there — which saves the launch lane as that session's
// restore target. It returns the launch session plus both lane paths, so a test
// of exit's or remove's restore-land relock rule has a managed landing spot.
func (r *scriptedLaneRepo) launchSession(t *testing.T) (launch *scriptedLaneRepo, launchPath, workPath string) {
	t.Helper()
	launchPath = r.addManagedLane(t, "launch")

	launch = r.sessionAt(t, launchPath)
	res, err := launch.wt().create(t, map[string]any{"name": "work"})
	if err != nil {
		t.Fatalf("create work from the launch lane: %v", err)
	}
	return launch, launchPath, res["path"].(string)
}

// laneLockReason returns a lane's scripted lock reason, or "" when the lane is
// registered and unlocked. It fails the test when the lane is absent, matching
// the shape of wtRepo.porcelainEntry's Locked/LockReason pair for a test that
// only cares about the reason.
func (r *scriptedLaneRepo) laneLockReason(t *testing.T, path string) string {
	t.Helper()
	entry := r.git.entry(path)
	if entry == nil {
		t.Fatalf("no scripted entry for %q", path)
	}
	return entry.lockReason
}

// serializeGitAccess puts every boundary call and every lane read the returned
// observer performs behind one mutex. A test that polls the scripted registry
// while a TIMER goroutine is driving it needs this: the model is a plain in-memory
// struct with no locking of its own (real git's serialization lives in the child
// process), so an unsynchronized poll is a data race under -race even when the
// production code is correct.
func (r *scriptedLaneRepo) serializeGitAccess() *scriptedLaneObserver {
	obs := &scriptedLaneObserver{r: r}
	r.wrapRunner(func(next worktree.GitRunner, args []string) (string, error) {
		obs.mu.Lock()
		defer obs.mu.Unlock()
		return next(args...)
	})
	return obs
}

// scriptedLaneObserver reads the scripted registry under the same mutex the
// boundary calls hold, for a test racing a timer-driven pass.
type scriptedLaneObserver struct {
	mu sync.Mutex
	r  *scriptedLaneRepo
}

// lanePresent is scriptedLaneRepo.lanePresent, synchronized.
func (o *scriptedLaneObserver) lanePresent(path string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.r.lanePresent(path)
}

// laneLocked is scriptedLaneRepo.laneLocked, synchronized — for a test that polls
// a lane's lock state while a re-lock retry timer drives the boundary.
func (o *scriptedLaneObserver) laneLocked(t *testing.T, path string) (present, locked bool, reason string) {
	t.Helper()
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.r.laneLocked(t, path)
}

// failGitArgs makes the boundary fail one exact argv and pass everything else
// through, the scripted counterpart of gitFailOnArgsRepoShim: the fixture for a
// test whose subject is how evener REACTS to a single git command failing, not to
// what makes it fail.
func (r *scriptedLaneRepo) failGitArgs(failArgs ...string) {
	r.wrapRunner(func(next worktree.GitRunner, args []string) (string, error) {
		if scriptedArgs(args, failArgs...) {
			return "", errors.New("injected failure of git " + strings.Join(failArgs, " "))
		}
		return next(args...)
	})
}

// An exit of one is a negative answer to merge-base, unlike an execution error.
type scriptedGitExitError string

func (e scriptedGitExitError) Error() string { return string(e) }
func (scriptedGitExitError) ExitCode() int   { return 1 }

// These tests cover porcelain-listing failure branches that are reached only
// after an earlier listing succeeded. A `git` shim cannot express that: the
// runner memoizes `worktree list --porcelain` (worktree.CachePorcelain), so
// "fail the Nth call" no longer maps onto "fail this particular read". They
// drive the branch through the scripted GitRunner seam instead, which names the
// read being failed rather than counting subprocesses.

// scriptedGitRunner installs a runner for s that delegates to real git except
// where script says otherwise. script receives the argv and returns
// (stdout, err, handled); handled=false falls through to real git.
//
// Delegating rather than faking everything keeps these tests honest: only the
// single command under test is synthetic, and the surrounding operation runs
// against the real repository exactly as before.
func scriptedGitRunner(s *Session, script func(args []string) (string, error, bool)) {
	s.cfg.testOnly.worktreeGitRunner = func(ctx context.Context, env execenv.ExecutionEnvironment) worktree.GitRunner {
		delegate := worktree.NewGitRunner(ctx, env)
		return func(args ...string) (string, error) {
			if out, err, handled := script(args); handled {
				return out, err
			}
			return delegate(args...)
		}
	}
}

// withWorktreeGitRunner installs a runner seam for s that chains any seam
// already installed and falls back to the production runner otherwise. It
// restores the prior seam when the test ends. intercept may observe or perturb
// a command; when it reports handled true its result is used and the command is
// not run again, otherwise the command runs normally.
func withWorktreeGitRunner(t *testing.T, s *Session, intercept func(ctx context.Context, inner worktree.GitRunner, args []string) (out string, err error, handled bool)) {
	t.Helper()
	base := s.cfg.testOnly.worktreeGitRunner
	t.Cleanup(func() { s.cfg.testOnly.worktreeGitRunner = base })
	s.cfg.testOnly.worktreeGitRunner = func(ctx context.Context, env execenv.ExecutionEnvironment) worktree.GitRunner {
		inner := worktree.NewGitRunner(ctx, env)
		if base != nil {
			inner = base(ctx, env)
		}
		return func(args ...string) (string, error) {
			if out, err, handled := intercept(ctx, inner, args); handled {
				return out, err
			}
			return inner(args...)
		}
	}
}

// withScriptedGitRunner installs script behind withWorktreeGitRunner.
func withScriptedGitRunner(t *testing.T, s *Session, script func(args []string) (string, error, bool)) {
	t.Helper()
	withWorktreeGitRunner(t, s, func(_ context.Context, _ worktree.GitRunner, args []string) (string, error, bool) {
		return script(args)
	})
}

// failNthPorcelainRead returns a script that fails the nth (1-based)
// `worktree list --porcelain` it sees and passes everything else through.
// Counting happens at the seam BELOW the cache, so n counts real reads — the
// reads the production code actually issues — not memo hits.
func failNthPorcelainRead(n int, stderr string) func(args []string) (string, error, bool) {
	seen := 0
	return func(args []string) (string, error, bool) {
		if len(args) != 3 || args[0] != "worktree" || args[1] != "list" || args[2] != "--porcelain" {
			return "", nil, false
		}
		seen++
		if seen == n {
			return "", scriptedGitExitError(stderr), true
		}
		return "", nil, false
	}
}

// pruneGitRegistry's own registry-hygiene listing failing.
//
// Sweep 3 only issues a fresh read when an earlier sweep changed the registry —
// the runner memoizes the listing otherwise — so this seeds a collectible lane
// for sweep 1 to remove. That removal invalidates the memo, sweep 3 re-reads,
// and this fails that read.
func TestWorktreeSweep_Sweep3_ListingFails(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	r.addManagedWorktreeFixture(t, "collectible-lane")
	scriptedGitRunner(r.s, failNthPorcelainRead(2, "forced sweep-3 listing failure"))

	_, err := r.sweepOp(t)
	if err == nil || !strings.Contains(err.Error(), "registry pass: listing worktrees") {
		t.Fatalf("prune with sweep 3's listing failing: err = %v, want the sweep-3 listing error", err)
	}
}

// The paired case, so the two prune listings stay distinguishable: sweep 1's
// initial scan failing reports the plain listing error, not sweep 3's.
func TestWorktreeSweep_InitialListingFails(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	scriptedGitRunner(r.s, failNthPorcelainRead(1, "forced initial listing failure"))

	_, err := r.sweepOp(t)
	if err == nil || !strings.Contains(err.Error(), "listing worktrees") {
		t.Fatalf("prune with the initial listing failing: err = %v, want the listing error", err)
	}
	if strings.Contains(err.Error(), "sweep 3") {
		t.Fatalf("initial-listing failure reported as sweep 3: %v", err)
	}
}

// The lock rule still applies on the happy path: a managed lane left unlocked by
// a clean close is re-locked with this session's marker on re-entry. This is the
// behavior the deleted branch sat next to, and it stays covered.
func TestResumeWorktreeReentry_ManagedUnlockedRelocksFromSharedListing(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	res, err := r.create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)
	wtGit(t, r.mainRoot, "worktree", "unlock", path)

	meta := schema.SessionMeta{WorktreePath: path, WorktreeManaged: true, WorktreeRestoreRoot: r.mainRoot}
	r.s.resumeWorktreeReentry(meta)

	if got := r.s.currentEnv().WorkingDirectory(); got != path {
		t.Fatalf("currentEnv WorkingDirectory = %q, want the re-entered lane %q", got, path)
	}
	entry := r.porcelainEntry(t, path)
	want := worktree.FormatSessionMarker(r.s.id)
	if !entry.Locked || entry.LockReason != want {
		t.Fatalf("lock = (%v,%q), want locked with %q", entry.Locked, entry.LockReason, want)
	}
}

// failGitArgsFrom returns a scriptedGitRunner script that fails every
// invocation whose argv matches argv exactly, starting with the nth (1-based)
// such match, and passes everything else through to real git. Failing "from
// the nth" rather than "the nth only" is what a spent deadline looks like from
// the caller's side: once the budget is gone, every later read fails too.
func failGitArgsFrom(n int, argv ...string) func([]string) (string, error, bool) {
	seen := 0
	return func(args []string) (string, error, bool) {
		if !scriptedArgs(args, argv...) {
			return "", nil, false
		}
		seen++
		if seen < n {
			return "", nil, false
		}
		return "", scriptedGitExitError("forced read failure"), true
	}
}

func statusArgv(lanePath string) []string {
	return []string{"-C", lanePath, "status", "--porcelain=v1", "--untracked-files=all"}
}

func revListArgv(lanePath, baseSHA string) []string {
	return []string{"-C", lanePath, "rev-list", "--count", baseSHA + "..HEAD"}
}

// unrootableSandbox gives the session's environment an enforced sandbox policy
// that retained no resolve inputs, so re-rooting it anywhere fails closed.
func unrootableSandbox(h *scriptedWorktreeSession) *execenv.LocalExecutionEnvironment {
	local := h.s.currentEnv().(*execenv.LocalExecutionEnvironment)
	local.Sandbox = &sandbox.ResolvedPolicy{Mode: sandbox.ModeWorkspaceWrite}
	return local
}

// When the control environment cannot be confined, whether because its sandbox
// cannot be re-rooted or because its control policy cannot be applied, every
// lifecycle operation is refused before any git command runs and nothing about
// the session changes.
func TestWorktreeControlEnv_UnconfinableControlRefusesEveryOperation(t *testing.T) {
	t.Parallel()
	causes := []struct {
		name         string
		breakControl func(h *scriptedWorktreeSession)
	}{
		{"sandbox cannot be re-rooted", func(h *scriptedWorktreeSession) { unrootableSandbox(h) }},
		{"control policy cannot be applied", func(h *scriptedWorktreeSession) {
			installWorktreeSeams(h.t, h.s, worktreeTestSeams{useControlPolicy: func(*execenv.LocalExecutionEnvironment, string) error {
				return errors.New("scripted control policy failure")
			}})
		}},
	}
	ctx := context.Background()
	operations := []struct {
		name string
		run  func(h *scriptedWorktreeSession) error
	}{
		{"control environment", func(h *scriptedWorktreeSession) error { _, err := h.s.worktreeRuntime().ControlEnv(h.root); return err }},
		{"create", func(h *scriptedWorktreeSession) error {
			active := h.s.currentEnv().(*execenv.LocalExecutionEnvironment)
			_, err := h.s.worktreeRuntime().CreateCore(ctx, active, "refused-create", "refused-create", "", worktree.EvCreate, "marker", "create", nil)
			return err
		}},
		{"switch by name", func(h *scriptedWorktreeSession) error {
			_, err := h.s.worktreeRuntime().SwitchByName(ctx, "lane")
			return err
		}},
		{"switch by path", func(h *scriptedWorktreeSession) error {
			_, err := h.s.worktreeRuntime().SwitchByPath(ctx, h.root)
			return err
		}},
		{"remove", func(h *scriptedWorktreeSession) error {
			_, err := h.s.worktreeRemove(ctx, "lane", false, false, false)
			return err
		}},
		{"list", func(h *scriptedWorktreeSession) error { _, err := h.s.worktreeRuntime().List(ctx); return err }},
		{"sweep", func(h *scriptedWorktreeSession) error {
			_, err := h.s.worktreeRuntime().Sweep(ctx, 0, h.s.worktree.Seams.BeforeStrandedMarkerRelease)
			return err
		}},
		{"exit", func(h *scriptedWorktreeSession) error {
			active := h.s.currentEnv().(*execenv.LocalExecutionEnvironment)
			lane := h.managedPath("lane")
			h.s.mu.Lock()
			h.s.worktree.Reset(h.s.worktree.CurrentPath(), h.s.worktree.CurrentManaged(), active)
			h.s.worktree.SetCurrent(lane, h.s.worktree.CurrentManaged())
			h.s.mu.Unlock()
			_, err := h.s.worktreeRuntime().ExitOp(ctx, h.s.recordLandedWorktree)
			return err
		}},
	}
	for _, cause := range causes {
		for _, op := range operations {
			t.Run(cause.name+"/"+op.name, func(t *testing.T) {
				t.Parallel()
				h, _ := newWorktreeFaultSession(t)
				cause.breakControl(h)

				if err := op.run(h); err == nil {
					t.Fatal("operation ran with an unconfinable control environment")
				}
				if len(h.git.calls) != 0 {
					t.Fatalf("refused operation ran git: %v", h.git.calls)
				}
			})
		}
	}
}

// A control environment that cannot be confined also keeps a failed delegate
// create from running its rollback unscoped: the lane is left for an operator.
func TestWorktreeCreateDelegateLane_RollbackSkippedWhenControlCannotBeConfined(t *testing.T) {
	t.Parallel()
	h, _ := newWorktreeFaultSession(t)
	path, _, _, _, project, err := h.s.createDelegateWorktree(context.Background(), "delegate", "delegate")
	if err != nil {
		t.Fatalf("createDelegateWorktree: %v", err)
	}
	unrootableSandbox(h)
	callsBefore := len(h.git.calls)

	h.s.rollbackFreshDelegateWorktree("delegate", "delegate", path, project)

	if len(h.git.calls) != callsBefore {
		t.Fatalf("unconfined rollback ran git: %v", h.git.calls[callsBefore:])
	}
	if h.git.entry(path) == nil {
		t.Fatal("unconfined rollback removed the lane")
	}
}

// An enter that fails closed on its sandbox keeps the session at its root and
// the sidecar intact; the target is never left locked by another owner.
func TestWorktreeSwitch_UnrootableSandboxRefusesEnter(t *testing.T) {
	t.Parallel()
	h, faults := newWorktreeFaultSession(t)
	const name = "sandbox-switch"
	path := scriptedCreate(t, h, name)
	h.exitToRoot(t)
	st := h.s.worktreeRuntime().ResolveState(false)
	porcelain := worktree.ParsePorcelain(h.git.porcelain())
	unrootableSandbox(h)

	if _, err := h.s.worktreeRuntime().EnterManagedWithPorcelain(st, faults.run, path, porcelain); err == nil {
		t.Fatal("managed switch accepted an unrootable sandbox")
	}
	h.requireAtRoot(t)
	if entry := h.git.entry(path); entry == nil || (entry.lockReason != "" && entry.lockReason != worktree.FormatSessionMarker(h.s.id)) {
		t.Fatalf("refused enter left the lane in state %#v, want unlocked or the session's own marker", entry)
	}
	if _, err := worktree.ReadSidecar(h.metaDir(), name); err != nil {
		t.Fatalf("refused enter lost the sidecar: %v", err)
	}
}

// enterWorktree refuses an unrootable sandbox and leaves the session at its root.
func TestWorktreeEnter_UnrootableSandboxIsRefused(t *testing.T) {
	t.Parallel()
	h, _ := newWorktreeFaultSession(t)
	unrootableSandbox(h)

	if err := h.s.enterWorktree(h.managedPath("sandbox-target"), true); err == nil {
		t.Fatal("enterWorktree accepted an unrootable sandbox")
	}
	h.requireAtRoot(t)
}
