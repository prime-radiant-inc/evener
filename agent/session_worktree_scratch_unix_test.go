//go:build unix

package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
)

// scratchFollowsReentryFixture builds the shape both re-entry scratch tests
// share: a scripted lane a clean close left unlocked, a resume meta pointing
// at it, and a launch environment that has already run a command — as the
// environment a resume is launched on often has by the time the session
// re-enters its worktree (the launcher's project resolution, for one) — so it
// owns a minted scratch and holds its lease.
func scratchFollowsReentryFixture(t *testing.T, id string) (*scriptedLaneRepo, schema.SessionMeta, *execenv.LocalExecutionEnvironment, string) {
	t.Helper()
	sr := newScriptedLaneRepo(t)
	res, err := sr.wt().create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)
	sr.unlockLane(t, path)
	meta := schema.SessionMeta{
		ID:                  id,
		WorktreePath:        path,
		WorktreeManaged:     true,
		WorktreeRestoreRoot: sr.mainRoot,
	}
	env := execenv.NewLocalExecutionEnvironment(sr.mainRoot)
	if _, err := env.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatalf("ExecCommand on the launch environment: %v", err)
	}
	scratch := env.SessionScratchDir()
	if scratch == "" {
		t.Fatal("the launch environment minted no session scratch, so there is nothing to follow the session")
	}
	t.Cleanup(func() { _ = os.RemoveAll(scratch) })
	if !scratchLeaseHeld(t, scratch) {
		t.Fatal("the launch environment's scratch lease is not held before the restore")
	}
	return sr, meta, env, scratch
}

// Re-entry swaps the session onto a clone rooted in the persisted worktree,
// and a clone owns nothing of its original, so the launch environment's
// scratch has to follow the session onto the clone: the session's own close
// reaches only the clone, and otherwise the original's lease is held for the
// rest of the daemon's uptime.
func TestResumeWorktreeReentry_LaunchEnvironmentScratchFollowsTheSession(t *testing.T) {
	sr, meta, env, scratch := scratchFollowsReentryFixture(t, "01RESUMESCRATCHFOLLOWS0001")
	sess, err := sr.restoreSessionOn(env, meta, sr.restoreConfig())
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	if got := sess.currentEnv().WorkingDirectory(); got != meta.WorktreePath {
		t.Fatalf("currentEnv WorkingDirectory = %q, want %q (re-entered)", got, meta.WorktreePath)
	}
	reentered, ok := sess.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("re-entered env = %T, want a local environment", sess.currentEnv())
	}
	if got := reentered.SessionScratchDir(); got != scratch {
		t.Errorf("re-entered environment scratch = %q, want the launch environment's %q", got, scratch)
	}

	sess.Close()

	if _, err := os.Lstat(scratch); !os.IsNotExist(err) {
		t.Errorf("session close left the scratch %s: %v", scratch, err)
	}
}

// A restore that fails after re-entry has no session to hand anything to, so
// the re-entered clone's scratch is dropped — and with the launch
// environment's scratch now the clone's, that drops it too, rather than leaving
// a directory and a held lease that neither the caller's disposal of the
// environment it handed in nor anything else will ever reach.
func TestResumeWorktreeReentry_RejectedRestoreDropsTheLaunchEnvironmentScratch(t *testing.T) {
	sr, meta, env, scratch := scratchFollowsReentryFixture(t, "01RESUMESCRATCHREJECTED001")
	boom := errors.New("restore failed after re-entry")
	cfg := sr.restoreConfig()
	cfg.testOnly.sessionInitFault = func(point string) error {
		if point == "builtin_agents" {
			return boom
		}
		return nil
	}

	sess, err := sr.restoreSessionOn(env, meta, cfg)
	if !errors.Is(err, boom) {
		t.Fatalf("RestoreSessionFromMetaWithConfig error = %v, want the injected %v", err, boom)
	}
	if sess != nil {
		t.Fatalf("a rejected restore returned a session %p", sess)
	}

	// The lease lives inside the scratch dir, so the directory's removal is the
	// lease's removal too.
	if _, err := os.Stat(scratch); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the launch environment's scratch %s survived the rejected restore: stat err = %v", scratch, err)
	}
}

// A child session may create its own native worktree lane. When the restore
// hands it an environment it owns (the delegate path now builds one), re-entry
// enters that lane and its scratch follows the session, like a root session.
func TestResumeWorktreeReentry_ChildSessionReentersOwnLane(t *testing.T) {
	sr, meta, env, scratch := scratchFollowsReentryFixture(t, "01RESUMESCRATCHCHILD000001")
	cfg := sr.restoreConfig()
	cfg.spawn.parentSessionID = "01PARENTSESSION00000000001"

	sess, err := sr.restoreSessionOn(env, meta, cfg)
	if err != nil {
		t.Fatalf("child re-entry: %v", err)
	}
	t.Cleanup(sess.Close)
	assertReenteredChildLane(t, sr, sess, meta, scratch)
}

// A bare `serve --resume <child-id>` restores a persisted child with an empty
// spawn carrier; only the persisted meta says it is a subagent. That restore
// already owns its environment, so it re-enters the child's own lane.
func TestResumeWorktreeReentry_BareResumeOfAPersistedChildReentersOwnLane(t *testing.T) {
	sr, meta, env, scratch := scratchFollowsReentryFixture(t, "01RESUMESCRATCHBARECHILD01")
	meta.IsSubagent = true
	meta.ParentSessionID = "01PARENTSESSION00000000002"

	sess, err := sr.restoreSessionOn(env, meta, sr.restoreConfig())
	if err != nil {
		t.Fatalf("bare child resume: %v", err)
	}
	t.Cleanup(sess.Close)
	assertReenteredChildLane(t, sr, sess, meta, scratch)
}

func assertReenteredChildLane(t *testing.T, sr *scriptedLaneRepo, sess *Session, meta schema.SessionMeta, scratch string) {
	t.Helper()
	if got := sess.currentEnv().WorkingDirectory(); got != meta.WorktreePath {
		t.Fatalf("currentEnv WorkingDirectory = %q, want the child lane %q", got, meta.WorktreePath)
	}
	if _, locked, reason := sr.laneLocked(t, meta.WorktreePath); !locked || reason != worktree.FormatSessionMarker(meta.ID) {
		t.Fatalf("child lane lock = locked=%t reason=%q, want its session marker", locked, reason)
	}
	reentered, ok := sess.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("re-entered env = %T, want a local environment", sess.currentEnv())
	}
	if got := reentered.SessionScratchDir(); got != scratch {
		t.Errorf("re-entered environment scratch = %q, want the handed-in environment's %q", got, scratch)
	}
}

// The init-inside occupancy lock is a root session's: a child launched inside
// a managed worktree never takes one (the lane is its parent's lifecycle). A
// bare resume of a persisted child has an empty spawn carrier, so that rule
// has to read the persisted subagent flag as well.
func TestInitInside_BareResumeOfAPersistedChildTakesNoLock(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	res, err := sr.wt().create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)
	sr.unlockLane(t, path)
	meta := schema.SessionMeta{
		ID:              "01RESUMEINITINSIDECHILD001",
		IsSubagent:      true,
		ParentSessionID: "01PARENTSESSION00000000003",
	}

	// Launched inside the lane, in a checkout: the shape the init-inside rule
	// reacts to (launchInside's seam).
	cfg := sr.restoreConfig()
	cfg.testOnly.environmentInfo = scriptedGitRepoEnvironmentInfo
	sess, err := sr.restoreSessionOn(execenv.NewLocalExecutionEnvironment(path), meta, cfg)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	t.Cleanup(sess.Close)

	if _, locked, reason := sr.laneLocked(t, path); locked {
		t.Errorf("a resumed child took the init-inside lock on %s (%q), want the lane left unlocked", path, reason)
	}
	if got := sess.Meta().WorktreePath; got != "" {
		t.Errorf("a resumed child recorded worktree occupancy %q, want none", got)
	}
}

// currentLocalEnv returns the session's current environment as the local one
// every worktree swap produces.
func currentLocalEnv(t *testing.T, s *Session) *execenv.LocalExecutionEnvironment {
	t.Helper()
	local, ok := s.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("current env = %T, want a local environment", s.currentEnv())
	}
	return local
}

// A resumed session re-enters its worktree on a clone that adopted the launch
// environment's scratch, and a later exit swaps it onto the restore-root clone
// saved at re-entry. Whichever environment the session holds when it closes is
// the only one its close releases, so the scratch has to follow the session
// across the exit too — otherwise the lease sits on a clone the exit discarded
// and is held for the rest of the daemon's uptime.
func TestWorktreeSwap_ScratchFollowsTheSessionThroughExitAfterReentry(t *testing.T) {
	sr, meta, env, scratch := scratchFollowsReentryFixture(t, "01RESUMESCRATCHEXIT0000001")
	sess, err := sr.restoreSessionOn(env, meta, sr.restoreConfig())
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	t.Cleanup(sess.Close)
	sess.mu.Lock()
	sess.worktree.SetGitVersionOK(true)
	sess.mu.Unlock()
	if got := currentLocalEnv(t, sess).SessionScratchDir(); got != scratch {
		t.Fatalf("re-entered environment scratch = %q, want the launch environment's %q", got, scratch)
	}
	r := &wtRepo{s: sess, mainRoot: sr.mainRoot, stateDir: sr.stateDir}

	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit: %v", err)
	}
	if got := currentLocalEnv(t, sess).WorkingDirectory(); got != sr.mainRoot {
		t.Fatalf("after exit the session is rooted at %q, want the restore root %q", got, sr.mainRoot)
	}
	if got := currentLocalEnv(t, sess).SessionScratchDir(); got != scratch {
		t.Errorf("exited environment scratch = %q, want the launch environment's %q", got, scratch)
	}

	sess.Close()

	if _, err := os.Lstat(scratch); !os.IsNotExist(err) {
		t.Errorf("close left the scratch %s: %v", scratch, err)
	}
}

// A live session that enters a worktree, exits it, and enters again holds a
// second clone when it closes, and that clone must own the scratch by then:
// every swap moves ownership onto the environment the session now holds.
func TestWorktreeSwap_ScratchFollowsTheSessionThroughEnterExitEnter(t *testing.T) {
	sr := newScriptedLaneRepo(t)
	r := sr.wt()
	launch := currentLocalEnv(t, r.s)
	// The session's first command is what mints the launch environment's
	// scratch and takes its lease.
	if _, err := launch.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatalf("ExecCommand on the launch environment: %v", err)
	}
	scratch := launch.SessionScratchDir()
	if scratch == "" {
		t.Fatal("the launch environment minted no session scratch, so there is nothing to follow the session")
	}
	t.Cleanup(func() { _ = os.RemoveAll(scratch) })
	if !scratchLeaseHeld(t, scratch) {
		t.Fatal("the launch environment's scratch lease is not held")
	}

	if _, err := r.create(t, map[string]any{"name": "lane"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if got := currentLocalEnv(t, r.s).SessionScratchDir(); got != scratch {
		t.Errorf("entered environment scratch = %q, want the launch environment's %q", got, scratch)
	}
	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit: %v", err)
	}
	if got := currentLocalEnv(t, r.s).SessionScratchDir(); got != scratch {
		t.Errorf("exited environment scratch = %q, want the launch environment's %q", got, scratch)
	}
	if _, err := r.switchOp(t, map[string]any{"name": "lane"}); err != nil {
		t.Fatalf("switch back into the lane: %v", err)
	}
	if got := currentLocalEnv(t, r.s).SessionScratchDir(); got != scratch {
		t.Errorf("re-entered environment scratch = %q, want the launch environment's %q", got, scratch)
	}

	r.s.Close()

	if _, err := os.Stat(scratch); err != nil {
		t.Errorf("close removed the named scratch %s, which is kept until its root is archived: %v", scratch, err)
	} else if scratchLeaseHeld(t, scratch) {
		t.Errorf("the named scratch %s lease is still held after close", scratch)
	}
}

// Every worktree switch keeps the TMPDIR the session's commands already use: a
// long session that switches often would otherwise collect one directory, and
// whatever build cache its commands put there, per switch until it closes.
func TestWorktreeSwap_TmpDirFollowsTheSessionAndGoesAtClose(t *testing.T) {
	sr := newScriptedLaneRepo(t)
	r := sr.wt()
	tmpDir := func() string {
		t.Helper()
		res, err := currentLocalEnv(t, r.s).ExecCommand(context.Background(), `printf %s "$TMPDIR"`, 5000, "", nil)
		if err != nil {
			t.Fatalf("read TMPDIR: %v", err)
		}
		return res.Stdout
	}
	first := tmpDir()
	if first == "" {
		t.Fatal("the session's command got no TMPDIR")
	}
	for _, step := range []struct {
		name string
		run  func() error
	}{
		{"create one", func() error { _, err := r.create(t, map[string]any{"name": "one"}); return err }},
		{"create two", func() error { _, err := r.create(t, map[string]any{"name": "two"}); return err }},
		{"switch to one", func() error { _, err := r.switchOp(t, map[string]any{"name": "one"}); return err }},
		{"exit", func() error { _, err := r.exitOp(t); return err }},
	} {
		if err := step.run(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if got := tmpDir(); got != first {
			t.Errorf("TMPDIR after %s = %q, want %q", step.name, got, first)
		}
	}

	r.s.Close()

	if _, err := os.Lstat(first); !os.IsNotExist(err) {
		t.Errorf("close left the session's TMPDIR %s: %v", first, err)
	}
}

// A child spawned with no working_dir shares the parent's environment object.
// The parent's enter moves the scratch off that object, so the child's next
// command mints a new one there, and the exit's move back must not drop it:
// that scratch is the one the child is working in, and dropping its pointer
// holds its lease for the daemon's uptime while the child's $TMPDIR silently
// changes a second time mid-session. The environment keeps what it owns; the
// incoming scratch is retained instead.
func TestWorktreeSwap_ExitKeepsTheScratchAChildMintedOnTheSharedEnvironment(t *testing.T) {
	sr := newScriptedLaneRepo(t)
	r := sr.wt()
	launch := currentLocalEnv(t, r.s)
	if _, err := launch.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatalf("root command on the launch environment: %v", err)
	}
	first := launch.SessionScratchDir()
	if first == "" {
		t.Fatal("the root's command minted no session scratch")
	}
	t.Cleanup(func() { _ = os.RemoveAll(first) })

	if _, err := r.create(t, map[string]any{"name": "lane"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	// What a child sharing the launch environment does next: its command mints
	// a scratch on the object the parent's enter just emptied.
	if _, err := launch.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatalf("child command on the launch environment: %v", err)
	}
	second := launch.SessionScratchDir()
	if second == "" || second == first {
		t.Fatalf("shared environment scratch after the enter = %q, want a fresh one beside %q", second, first)
	}
	t.Cleanup(func() { _ = os.RemoveAll(second) })
	if !scratchLeaseHeld(t, second) {
		t.Fatalf("the child's scratch %s lease is not held", second)
	}

	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit: %v", err)
	}
	if got := currentLocalEnv(t, r.s); got != launch {
		t.Fatalf("after exit the session holds %p, want the launch environment %p", got, launch)
	}
	if got := launch.SessionScratchDir(); got != second {
		t.Errorf("the exit changed the shared environment's scratch from %q to %q", second, got)
	}

	r.s.Close()

	// The exit handed the session's own scratch back to an environment that
	// already owned one, so AdoptSessionScratch released its lease and kept the
	// directory for anything still using it; the sweep reclaims it later.
	if _, err := os.Stat(first); err != nil {
		t.Errorf("the scratch the exit released (%s) is gone, want it left for the sweep: %v", first, err)
	} else if scratchLeaseHeld(t, first) {
		t.Errorf("the scratch the exit released (%s) still has its lease held", first)
	}
	if _, err := os.Lstat(second); !os.IsNotExist(err) {
		t.Errorf("close left the shared environment's scratch %s: %v", second, err)
	}
}

// A child spawned before its parent enters a worktree shares the environment
// the enter parks (worktreeRestoreEnv) and can mint a scratch there. If the
// parent closes while still entered, the child's teardown skips that
// environment (it is not the child's) and the parent's Cleanup runs on the
// current clone only, so the parked environment's scratch has to be retained
// at the parent's close — without a second process-table cleanup, since the
// parked environment shares the table the current clone's Cleanup just reaped.
func TestParentCloseWhileEnteredSettlesTheParkedEnvironmentScratch(t *testing.T) {
	sr := newScriptedLaneRepo(t)
	r := sr.wt()
	parent := r.s
	launch := currentLocalEnv(t, parent)
	// A child with no working_dir shares the parent's environment object.
	child, err := NewSession(parent.client, parent.currentProfile(), launch, SessionConfig{
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession on the parent's environment: %v", err)
	}
	parent.subagents.track(&subagent{id: child.id, sess: child, done: make(chan struct{})})
	var cleaned []execenv.ExecutionEnvironment
	parent.cfg.testOnly.envCleanupObserved = func(env execenv.ExecutionEnvironment) { cleaned = append(cleaned, env) }

	if _, err := r.create(t, map[string]any{"name": "lane"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	entered := currentLocalEnv(t, parent)
	if entered == launch {
		t.Fatal("the enter did not swap the parent onto a lane clone")
	}
	// The child's command mints a scratch on the parked environment; the
	// parent's own command mints the current clone's.
	if _, err := launch.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatalf("child command on the parked environment: %v", err)
	}
	parked := launch.SessionScratchDir()
	if parked == "" {
		t.Fatal("the child's command minted no scratch on the parked environment")
	}
	t.Cleanup(func() { _ = os.RemoveAll(parked) })
	if _, err := entered.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatalf("parent command on the lane clone: %v", err)
	}
	current := entered.SessionScratchDir()
	if current == "" || current == parked {
		t.Fatalf("lane clone scratch = %q, want one of its own beside the parked %q", current, parked)
	}
	t.Cleanup(func() { _ = os.RemoveAll(current) })
	if !scratchLeaseHeld(t, parked) || !scratchLeaseHeld(t, current) {
		t.Fatal("both scratch leases must be held before the parent closes")
	}

	parent.Close()

	if got := child.State(); got != SessionClosed {
		t.Errorf("shared-env child state after parent close = %q, want %q", got, SessionClosed)
	}
	for name, dir := range map[string]string{"parked": parked, "current": current} {
		assertScratchSettledAtEnd(t, name, dir)
	}
	if len(cleaned) != 1 || cleaned[0] != execenv.ExecutionEnvironment(entered) {
		t.Errorf("Cleanup ran on %d environment(s) %v, want exactly once on the current clone %p", len(cleaned), cleaned, entered)
	}
}

// retainedScratchDirsIn lists the session scratch dirs under base whose lease
// is no longer held: the ones some environment retained for a handoff.
func retainedScratchDirsIn(t *testing.T, base string) []string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(sandbox.UserTempDir(base), "disposable", "*"))
	if err != nil {
		t.Fatalf("glob session scratch dirs: %v", err)
	}
	var retained []string
	for _, dir := range found {
		if !scratchLeaseHeld(t, dir) {
			retained = append(retained, dir)
		}
	}
	return retained
}

// The swap's git snapshot runs commands on the entered
// clone before it is installed, and a command is what mints a scratch on an
// environment that owns none. The clone has to adopt the session's scratch
// before any of that runs, or the snapshot mints a fresh one, the adoption
// keeps it (the clone now owns one) and retains the session's original, and
// the enter silently changes $EVENER_SCRATCH_DIR while leaving an extra
// retained directory behind.
func TestWorktreeSwap_SnapshotOnTheEnteredCloneUsesTheSessionScratch(t *testing.T) {
	// The shared base repo is built once per package run under the temp dir
	// current at that moment; build it before this test redirects TMPDIR to a
	// directory it will delete.
	worktreeBaseRepo(t)
	isolated := t.TempDir()
	t.Setenv("TMPDIR", isolated)
	r := newWorktreeRepoWithConfig(t, worktreeTestSessionConfig(), withEnvironmentSnapshot())
	launch := currentLocalEnv(t, r.s)
	// The session's own snapshot at construction minted the launch scratch.
	scratch := launch.SessionScratchDir()
	if scratch == "" {
		t.Fatal("the session's construction snapshot minted no scratch on the launch environment")
	}
	if !scratchLeaseHeld(t, scratch) {
		t.Fatal("the launch environment's scratch lease is not held")
	}
	if got := retainedScratchDirsIn(t, isolated); len(got) != 0 {
		t.Fatalf("retained scratch dirs before the enter = %v, want none", got)
	}

	if _, err := r.create(t, map[string]any{"name": "lane"}); err != nil {
		t.Fatalf("create: %v", err)
	}

	if got := currentLocalEnv(t, r.s).SessionScratchDir(); got != scratch {
		t.Errorf("the enter changed the session's scratch from %q to %q", scratch, got)
	}
	if !scratchLeaseHeld(t, scratch) {
		t.Errorf("the session's scratch %s lease was released by the enter", scratch)
	}
	if got := retainedScratchDirsIn(t, isolated); len(got) != 0 {
		t.Errorf("the enter left retained scratch dirs %v behind, want none", got)
	}
}

// A session's close can begin while an enter is between moving the scratch
// onto the next environment and installing it. Close cleans the environment
// the session holds — the old one, which owns nothing any more — and the swap
// must not then install next with a lease nothing will ever release: it
// refuses, surfaces the refusal, and retains what next adopted.
func TestWorktreeSwap_CloseDuringTheSwapLeavesNoOwnerlessLease(t *testing.T) {
	sr := newScriptedLaneRepo(t)
	r := sr.wt()
	launch := currentLocalEnv(t, r.s)
	if _, err := launch.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatalf("root command on the launch environment: %v", err)
	}
	scratch := launch.SessionScratchDir()
	if scratch == "" {
		t.Fatal("the root's command minted no session scratch")
	}
	t.Cleanup(func() { _ = os.RemoveAll(scratch) })
	closeBegun := make(chan struct{})
	closeDone := make(chan struct{})
	r.s.cfg.testOnly.closeAfterDisposeSweepJoin = func() { close(closeBegun) }
	r.s.cfg.testOnly.swapEnvAfterAdopt = func(context.Context) {
		go func() {
			defer close(closeDone)
			r.s.Close()
		}()
		<-closeBegun
	}

	_, err := r.create(t, map[string]any{"name": "lane"})
	<-closeDone

	if err == nil {
		t.Error("the enter succeeded while the session closed under it, want a refusal")
	}
	if got := currentLocalEnv(t, r.s); got != launch {
		t.Errorf("the session installed %p during its close, want the launch environment %p kept", got, launch)
	}
	if _, statErr := os.Stat(scratch); statErr != nil {
		t.Errorf("close removed the named scratch %s, which is kept until its root is archived: %v", scratch, statErr)
	} else if scratchLeaseHeld(t, scratch) {
		t.Errorf("the named scratch %s lease is still held after close", scratch)
	}
}

// A swap that a close aborts after the move hands the session's scratch back to
// the environment the session still holds, so the close removes it LAST, after
// its SessionEnd hooks and MCP servers — which still run with TMPDIR inside it,
// and under bubblewrap fail on a missing bind source. Deleting it in the abort
// would pull it out from under them.
func TestWorktreeSwap_CloseDuringTheSwapKeepsTheScratchUntilCloseEnds(t *testing.T) {
	sr := newScriptedLaneRepo(t)
	r := sr.wt()
	launch := currentLocalEnv(t, r.s)
	if _, err := launch.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatalf("root command on the launch environment: %v", err)
	}
	scratch := launch.SessionScratchDir()
	if scratch == "" {
		t.Fatal("the root's command minted no session scratch")
	}
	t.Cleanup(func() { _ = os.RemoveAll(scratch) })
	var presentAtCleanup bool
	r.s.cfg.testOnly.envCleanupObserved = func(execenv.ExecutionEnvironment) {
		_, err := os.Stat(scratch)
		presentAtCleanup = err == nil
	}
	closeBegun := make(chan struct{})
	closeDone := make(chan struct{})
	r.s.cfg.testOnly.closeAfterDisposeSweepJoin = func() { close(closeBegun) }
	r.s.cfg.testOnly.swapEnvAfterAdopt = func(context.Context) {
		go func() {
			defer close(closeDone)
			r.s.Close()
		}()
		<-closeBegun
	}

	if _, err := r.create(t, map[string]any{"name": "lane"}); err == nil {
		t.Error("the enter succeeded while the session closed under it, want a refusal")
	}
	<-closeDone

	if !presentAtCleanup {
		t.Errorf("the aborted swap removed the session's scratch %s before the close's own cleanup and hooks ran", scratch)
	}
	if _, err := os.Stat(scratch); err != nil {
		t.Errorf("close removed the named scratch %s, which is kept until its root is archived: %v", scratch, err)
	} else if scratchLeaseHeld(t, scratch) {
		t.Errorf("the named scratch %s lease is still held after close", scratch)
	}
}

// The swap installs the new environment and runs the caller's record — which
// publishes the environment the enter parks (worktreeRestoreEnv) — in ONE
// s.mu hold, so no observer can see one without the other. By the time the
// swap returns both are recorded, and a close from there on finds the parked
// environment and retains the scratch a child sharing that object minted on
// it after the move; without that, the lease is one nothing releases.
//
// The close below runs concurrently, from inside the enter's tail: the
// earliest point outside the swap at which a close can land. That is NOT the
// interval between the install and the record — since the record joined the
// install's lock hold there is no such interval, and a seam between them
// would have to release the very lock that closes it.
//
// The hook releases as soon as the close has BEGUN, never waiting for it to
// return. Waiting would deadlock the two against each other: this hook runs
// inside the manage_worktree handler, which holds the dispatch admission on the
// close fence, so a close blocked on that join cannot finish and the hook
// blocked on the close cannot release it. Only the close budget breaks the tie,
// thirty seconds later and with a fence warning that means the opposite of what
// it says here. The assertions below pin both.
func TestWorktreeSwap_CloseAfterTheEnterSettlesTheParkedEnvironmentScratch(t *testing.T) {
	started := time.Now()
	sr := newScriptedLaneRepo(t)
	r := sr.wt()
	warnings := collectWarningsUntilClosed(r.s)
	launch := currentLocalEnv(t, r.s)
	if _, err := launch.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatalf("root command on the launch environment: %v", err)
	}
	first := launch.SessionScratchDir()
	if first == "" {
		t.Fatal("the root's command minted no session scratch")
	}
	t.Cleanup(func() { _ = os.RemoveAll(first) })
	var second string
	closeBegun := make(chan struct{})
	closeDone := make(chan struct{})
	r.s.cfg.testOnly.closeAfterDisposeSweepJoin = func() { close(closeBegun) }
	r.s.cfg.testOnly.enterWorktreeAfterSwap = func() {
		// Both halves of the swap's locked section are already visible: the
		// lane clone is installed AND the launch environment is parked.
		r.s.mu.Lock()
		installed, _ := r.s.env.(*execenv.LocalExecutionEnvironment)
		parked := r.s.worktree.RestoreEnv()
		r.s.mu.Unlock()
		if installed == launch {
			t.Errorf("the swap returned with the launch environment %p still installed", launch)
		}
		if parked != launch {
			t.Errorf("parked environment = %p, want the launch environment %p recorded with the install", parked, launch)
		}
		// What a child sharing the parked object does after the move: its
		// command mints a scratch on the object the enter just emptied.
		if _, err := launch.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
			t.Errorf("child command on the parked environment: %v", err)
		}
		second = launch.SessionScratchDir()
		// The close begins here, concurrently with the enter's tail, and has to
		// find the parked environment. Released at closeBegun: see the deadlock
		// this hook must not create, above.
		go func() {
			defer close(closeDone)
			r.s.Close()
		}()
		<-closeBegun
	}

	_, err := r.create(t, map[string]any{"name": "lane"})
	<-closeDone
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if second == "" || second == first {
		t.Fatalf("parked environment scratch after the move = %q, want a fresh one beside %q", second, first)
	}
	t.Cleanup(func() { _ = os.RemoveAll(second) })

	// The session's own scratch is named and kept for the root's archive; the
	// parked environment's later mint could not reopen that held name and is a
	// disposable scratch, which close removes.
	if _, statErr := os.Stat(first); statErr != nil {
		t.Errorf("close removed the session's named scratch %s: %v", first, statErr)
	} else if scratchLeaseHeld(t, first) {
		t.Errorf("the session's named scratch %s lease is still held after close", first)
	}
	if _, statErr := os.Lstat(second); !os.IsNotExist(statErr) {
		t.Errorf("close left the parked environment's disposable scratch %s: %v", second, statErr)
	}
	// The close drained its fence join instead of giving up on it. Both of
	// these are tripwires for the same regression — a hook that holds the
	// dispatch admission until the close returns — which costs the whole
	// close-cascade budget and reports work it walked past that was never
	// stuck. A healthy run here is well under a second.
	if got := fenceWarnings(<-warnings); len(got) != 0 {
		t.Errorf("the close gave up on its environment-work fence: %q", got)
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Errorf("the test took %s; the close waited out its budget instead of joining promptly", elapsed)
	}
}

// armMidMoveMint has env run one command inside the interval of the next
// scratch move that empties it — what a child sharing the object does when it
// finds no scratch there — and returns where to read the scratch that command
// minted. Empty after the move means the interval was never entered.
func armMidMoveMint(t *testing.T, env *execenv.LocalExecutionEnvironment) *string {
	t.Helper()
	minted := new(string)
	t.Cleanup(env.ObserveScratchMoveWindowForTesting(func() {
		if *minted != "" {
			return
		}
		if _, err := env.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
			t.Errorf("child command on the source environment mid-move: %v", err)
		}
		*minted = env.SessionScratchDir()
	}))
	return minted
}

// assertMidMoveOutcome checks the three things that have to hold once a child
// sharing the source object minted a scratch inside a move's interval: the
// environment the session landed on carries the session's own scratch across
// (the move took it before any mint could reach it), the source keeps exactly
// what the interval minted, and the session's close releases both leases while
// keeping both directories for the handoff.
func assertMidMoveOutcome(t *testing.T, s *Session, source *execenv.LocalExecutionEnvironment, carried, midMove string) {
	t.Helper()
	if midMove == "" {
		t.Fatal("the enter moved no scratch off the source environment, so no interval was observed")
	}
	t.Cleanup(func() { _ = os.RemoveAll(midMove) })
	if midMove == carried {
		t.Fatalf("the mid-move command got the session's own scratch %q, so the source had not been emptied yet", carried)
	}
	if got := currentLocalEnv(t, s).SessionScratchDir(); got != carried {
		t.Errorf("entered environment scratch = %q, want the %q the session carried across", got, carried)
	}
	if got := source.SessionScratchDir(); got != midMove {
		t.Errorf("source environment scratch = %q, want the %q minted mid-move", got, midMove)
	}

	s.Close()

	// The session's own scratch is named, so close keeps it for the root's
	// archive; the mid-move mint could not reopen that held name and is a
	// disposable scratch, which close removes.
	if _, err := os.Stat(carried); err != nil {
		t.Errorf("close removed the session's named scratch %s: %v", carried, err)
	} else if scratchLeaseHeld(t, carried) {
		t.Errorf("the session's named scratch %s lease is still held after close", carried)
	}
	if _, err := os.Lstat(midMove); !os.IsNotExist(err) {
		t.Errorf("close left the disposable mid-move scratch %s: %v", midMove, err)
	}
}

// The scratch move is two locked steps — take the source's fields, then
// install them on the target — and the two locks are never held together, so
// swaps in opposite directions cannot deadlock. That leaves an interval in
// which the source owns nothing, and a child sharing the source object can
// spawn there: its command finds no scratch and mints one the move never sees.
//
// The session accounts for that scratch anyway, because it accounts for the
// ENVIRONMENT: whichever of the two records the swap makes for the source — the
// enter's park or the abandoned set a later enter adds it to — is made under
// the install's own lock hold, and close is fenced against the swap that makes
// it (envWork), so a close can never observe an installed target without the
// source recorded. Both records are exercised here; both end in a released
// lease and a kept directory.
func TestWorktreeSwap_ScratchMintedOnTheSourceMidMoveStaysAccountedFor(t *testing.T) {
	t.Run("source the enter parks", func(t *testing.T) {
		sr := newScriptedLaneRepo(t)
		r := sr.wt()
		launch := currentLocalEnv(t, r.s)
		if _, err := launch.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
			t.Fatalf("root command on the launch environment: %v", err)
		}
		carried := launch.SessionScratchDir()
		if carried == "" {
			t.Fatal("the root's command minted no session scratch")
		}
		t.Cleanup(func() { _ = os.RemoveAll(carried) })
		midMove := armMidMoveMint(t, launch)

		if _, err := r.create(t, map[string]any{"name": "lane"}); err != nil {
			t.Fatalf("create: %v", err)
		}

		assertMidMoveOutcome(t, r.s, launch, carried, *midMove)
	})

	// A second enter parks nothing — worktreeRestoreEnv already holds the launch
	// environment — so the lane the session came from is reachable from nothing
	// it holds, and only the abandoned set keeps it within the close's reach.
	t.Run("source a second enter abandons", func(t *testing.T) {
		sr := newScriptedLaneRepo(t)
		r := sr.wt()
		launch := currentLocalEnv(t, r.s)
		if _, err := launch.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
			t.Fatalf("root command on the launch environment: %v", err)
		}
		carried := launch.SessionScratchDir()
		if carried == "" {
			t.Fatal("the root's command minted no session scratch")
		}
		t.Cleanup(func() { _ = os.RemoveAll(carried) })
		if _, err := r.create(t, map[string]any{"name": "a"}); err != nil {
			t.Fatalf("create a: %v", err)
		}
		laneA := currentLocalEnv(t, r.s)
		if laneA == launch {
			t.Fatal("the first enter did not swap the session onto a lane clone")
		}
		midMove := armMidMoveMint(t, laneA)

		if _, err := r.create(t, map[string]any{"name": "b"}); err != nil {
			t.Fatalf("create b: %v", err)
		}

		assertMidMoveOutcome(t, r.s, laneA, carried, *midMove)
	})
}

// heldScratchDirsIn lists the session scratch dirs under base whose lease is
// still held by a live owner.
func heldScratchDirsIn(t *testing.T, base string) []string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(sandbox.UserTempDir(base), "disposable", "*"))
	if err != nil {
		t.Fatalf("glob session scratch dirs: %v", err)
	}
	var held []string
	for _, dir := range found {
		if scratchLeaseHeld(t, dir) {
			held = append(held, dir)
		}
	}
	return held
}

// sessionOwnedScratchDirs is the set of scratch dirs the session's own
// environments (current and parked) report: the only leases a live session
// may hold.
func sessionOwnedScratchDirs(t *testing.T, s *Session) map[string]bool {
	t.Helper()
	own := map[string]bool{}
	if dir := currentLocalEnv(t, s).SessionScratchDir(); dir != "" {
		own[dir] = true
	}
	s.mu.Lock()
	parked := s.worktree.RestoreEnv()
	s.mu.Unlock()
	if parked != nil {
		if dir := parked.SessionScratchDir(); dir != "" {
			own[dir] = true
		}
	}
	return own
}

// A worktree lifecycle op runs its git through a control environment cloned
// for the op, and that clone's first command mints a scratch and takes its
// lease. Nothing references the clone after the op, so the op has to dispose
// it — every op, including one refused mid-swap and its rollback — or each op
// leaves a directory with a held lease for the daemon's uptime.
func TestWorktreeOps_ControlEnvironmentsLeaveNoHeldLease(t *testing.T) {
	// See TestWorktreeSwap_SnapshotOnTheEnteredCloneUsesTheSessionScratch: pin
	// the shared base repo before any subtest redirects TMPDIR.
	worktreeBaseRepo(t)
	t.Run("create, exit, remove", func(t *testing.T) {
		isolated := t.TempDir()
		t.Setenv("TMPDIR", isolated)
		r := newWorktreeRepo(t)
		assertOnlyOwnHeld := func(step string) {
			t.Helper()
			own := sessionOwnedScratchDirs(t, r.s)
			for _, dir := range heldScratchDirsIn(t, isolated) {
				if !own[dir] {
					t.Errorf("%s left a held lease on %s that no session environment owns", step, dir)
				}
			}
		}
		if _, err := r.create(t, map[string]any{"name": "lane"}); err != nil {
			t.Fatalf("create: %v", err)
		}
		assertOnlyOwnHeld("create")
		if _, err := r.exitOp(t); err != nil {
			t.Fatalf("exit: %v", err)
		}
		assertOnlyOwnHeld("exit")
		if _, err := r.removeOp(t, map[string]any{"name": "lane"}); err != nil {
			t.Fatalf("remove: %v", err)
		}
		assertOnlyOwnHeld("remove")
	})
	t.Run("refused create", func(t *testing.T) {
		isolated := t.TempDir()
		t.Setenv("TMPDIR", isolated)
		r := newWorktreeRepo(t)
		closeDone := armCloseDuringSwap(r, nil)
		_, err := r.create(t, map[string]any{"name": "lane"})
		<-closeDone
		if err == nil {
			t.Fatal("create succeeded while the session closed under its swap, want a refusal")
		}
		if held := heldScratchDirsIn(t, isolated); len(held) != 0 {
			t.Errorf("the refused create and the closed session left held leases on %v, want none", held)
		}
	})
	t.Run("refused switch", func(t *testing.T) {
		isolated := t.TempDir()
		t.Setenv("TMPDIR", isolated)
		r := newWorktreeRepo(t)
		if _, err := r.create(t, map[string]any{"name": "a"}); err != nil {
			t.Fatalf("create a: %v", err)
		}
		if _, err := r.create(t, map[string]any{"name": "b"}); err != nil {
			t.Fatalf("create b: %v", err)
		}
		closeDone := armCloseDuringSwap(r, nil)
		_, err := r.switchOp(t, map[string]any{"name": "a"})
		<-closeDone
		if err == nil {
			t.Fatal("switch succeeded while the session closed under its swap, want a refusal")
		}
		if held := heldScratchDirsIn(t, isolated); len(held) != 0 {
			t.Errorf("the refused switch and the closed session left held leases on %v, want none", held)
		}
	})
}

// The worktree report a delegate's finish and create result carry runs its
// git through clones built for the report — a lane probe and a control
// environment — and a command on either mints a scratch and takes its lease.
// The report has to dispose both on the way out, or every delegate finish on
// an unsandboxed session leaks a held lease.
func TestDelegateWorktreeReport_LeavesNoUnownedHeldLease(t *testing.T) {
	worktreeBaseRepo(t)
	isolated := t.TempDir()
	t.Setenv("TMPDIR", isolated)
	r := newWorktreeRepo(t)
	_, lanePath, _ := r.seedStableIsolationLane(t)

	report := r.s.delegateWorktreeReport("worktree", lanePath)

	if report == nil || report.Path != lanePath {
		t.Fatalf("delegateWorktreeReport = %+v, want a report for %s", report, lanePath)
	}
	own := sessionOwnedScratchDirs(t, r.s)
	for _, dir := range heldScratchDirsIn(t, isolated) {
		if !own[dir] {
			t.Errorf("the report left a held lease on %s that no session environment owns", dir)
		}
	}
}

// enterLaneWithSharedChild puts the session in a fresh lane and gives it a child
// that shares the lane environment OBJECT (a child with no working directory of
// its own gets the parent's environment untouched). It returns that environment,
// which the next enter will abandon.
func enterLaneWithSharedChild(t *testing.T, r *wtRepo, name string) *execenv.LocalExecutionEnvironment {
	t.Helper()
	if _, err := r.create(t, map[string]any{"name": name}); err != nil {
		t.Fatalf("create %s: %v", name, err)
	}
	lane := currentLocalEnv(t, r.s)
	child, err := NewSession(r.s.client, r.s.currentProfile(), lane, SessionConfig{
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession on the lane environment: %v", err)
	}
	r.s.subagents.track(&subagent{id: child.id, sess: child, done: make(chan struct{})})
	return lane
}

// A second enter leaves the first lane's environment reachable from nothing:
// worktreeRestoreEnv holds the LAUNCH environment, so the clone between two
// enters is neither current nor parked. A child spawned while the session was in
// it still shares the object and can mint a scratch there afterwards — one its
// own teardown skips, because the environment is not the child's, and one the
// current clone's Cleanup never reaches. Nothing but the parent's close can
// release it, so the parent's close has to.
func TestParentCloseSettlesScratchOnAnEnvironmentASecondEnterAbandoned(t *testing.T) {
	sr := newScriptedLaneRepo(t)
	r := sr.wt()
	launch := currentLocalEnv(t, r.s)

	laneA := enterLaneWithSharedChild(t, r, "a")
	if laneA == launch {
		t.Fatal("the enter did not swap the session onto a lane clone")
	}
	// The second enter drops laneA: current becomes laneB, parked stays launch.
	if _, err := r.create(t, map[string]any{"name": "b"}); err != nil {
		t.Fatalf("create b: %v", err)
	}
	if laneB := currentLocalEnv(t, r.s); laneB == laneA {
		t.Fatal("the second enter did not swap the session off laneA")
	}

	// What the shared child does afterwards: its command mints a scratch on the
	// environment the session has already dropped.
	if _, err := laneA.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatalf("child command on the abandoned environment: %v", err)
	}
	abandoned := laneA.SessionScratchDir()
	if abandoned == "" {
		t.Fatal("the child's command minted no scratch on the abandoned environment")
	}
	t.Cleanup(func() { _ = os.RemoveAll(abandoned) })
	if !scratchLeaseHeld(t, abandoned) {
		t.Fatal("the abandoned environment's scratch lease must be held before the close")
	}

	r.s.Close()

	if _, err := os.Stat(abandoned); err != nil {
		t.Errorf("close removed the named scratch %s, which is kept until its root is archived: %v", abandoned, err)
	} else if scratchLeaseHeld(t, abandoned) {
		t.Errorf("the named scratch %s lease is still held after close", abandoned)
	}
}

// The same session, exiting back to the launch environment before it closes.
// Every environment it swapped away from is abandoned — both lanes — but the
// launch environment it swapped back ONTO is not: it is current, close cleans
// it, and recording it as abandoned would have close retain the very
// environment it is about to tear down.
func TestParentCloseAfterExitSettlesEachAbandonedEnvironmentAndNotTheLaunchOne(t *testing.T) {
	sr := newScriptedLaneRepo(t)
	r := sr.wt()
	launch := currentLocalEnv(t, r.s)

	laneA := enterLaneWithSharedChild(t, r, "a")
	laneB := enterLaneWithSharedChild(t, r, "b")
	if laneA == laneB {
		t.Fatal("the second enter did not swap the session off laneA")
	}
	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit: %v", err)
	}
	if got := currentLocalEnv(t, r.s); got != launch {
		t.Fatalf("exit landed on %p, want the launch environment %p", got, launch)
	}

	scratches := map[string]string{}
	for name, env := range map[string]*execenv.LocalExecutionEnvironment{"laneA": laneA, "laneB": laneB} {
		if _, err := env.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
			t.Fatalf("child command on %s: %v", name, err)
		}
		dir := env.SessionScratchDir()
		if dir == "" {
			t.Fatalf("the child's command minted no scratch on %s", name)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		scratches[name] = dir
	}

	r.s.mu.Lock()
	abandoned := append([]*execenv.LocalExecutionEnvironment(nil), r.s.abandonedEnvs...)
	r.s.mu.Unlock()
	if len(abandoned) != 2 {
		t.Errorf("abandoned environments = %d, want exactly the two lanes (each recorded once)", len(abandoned))
	}
	for _, env := range abandoned {
		if env == launch {
			t.Error("the launch environment was recorded as abandoned; the close would retain the environment it is about to clean")
		}
	}

	r.s.Close()

	for name, dir := range scratches {
		assertScratchSettledAtEnd(t, name, dir)
	}
}

// A shared child (no working dir of its own) can exit a worktree it entered
// while its own close races that very exit. The exit's swap runs on the
// child's own environment, and its rollback installs nothing when the child
// is closing — but next, the environment the exit is swapping BACK ONTO, is
// the live parent's own object (shared == next: a shared child's exit is
// exempt from the scratch move, see swapEnvAndRefresh's step 0). The
// rollback's RetainSessionScratch must not run on that object: the parent is
// still working in it, and retaining releases a lease nothing adopted.
//
// The hook releases as soon as the child's own close has BEGUN, never waiting
// for it to return: the exit runs inside the manage_worktree dispatch, which
// holds the close fence, so waiting would deadlock the two against each other
// — the same deadlock TestWorktreeSwap_CloseDuringTheSwapLeavesNoOwnerlessLease
// avoids, here between a child and its own close instead of a root and its own.
func TestWorktreeSwap_CloseDuringASharedChildExitKeepsTheParentScratchLease(t *testing.T) {
	r := newWorktreeRepo(t)
	parent := r.s
	shared := currentLocalEnv(t, parent)
	if _, err := shared.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatalf("root command on the parent's environment: %v", err)
	}
	parentScratch := heldParentScratch(t, shared)
	sibling := r.addSiblingWorktree(t, "child-lane", "child-branch")

	prepared := prepareStableChild(t, parent, delegateArgs{Task: "child task", DelegationAllowance: new(2)})
	child := prepared.sub.sess
	if child.currentEnv() != parent.currentEnv() {
		t.Fatal("the spawned child did not land on the parent's environment; this test would prove nothing")
	}
	if child.ownsEnv {
		t.Fatal("the spawned child recorded that it owns the parent's environment; this test would prove nothing")
	}
	child.mu.Lock()
	child.worktree.SetGitVersionOK(true)
	child.stateDir = r.stateDir
	child.mu.Unlock()

	rt := child.reg.Get("manage_worktree")
	if rt == nil {
		t.Fatal("registry is missing manage_worktree")
	}
	if _, err := rt.Exec(t.Context(), child.currentEnv(), map[string]any{"operation": "switch", "path": sibling}); err != nil {
		t.Fatalf("switch by path onto the sibling worktree: %v", err)
	}
	clone := currentLocalEnv(t, child)
	if clone == shared {
		t.Fatal("the switch left the child on the parent's environment; this test would prove nothing")
	}
	if _, err := clone.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatalf("ExecCommand on the entered clone: %v", err)
	}
	cloneScratch := clone.SessionScratchDir()
	if cloneScratch == "" {
		t.Fatal("the entered clone minted no session scratch, so there is nothing to settle")
	}
	t.Cleanup(func() { _ = os.RemoveAll(cloneScratch) })

	closeBegun := make(chan struct{})
	closeDone := make(chan struct{})
	child.cfg.testOnly.closeAfterDisposeSweepJoin = func() { close(closeBegun) }
	child.cfg.testOnly.swapEnvAfterAdopt = func(context.Context) {
		go func() {
			defer close(closeDone)
			teardownChildSession(context.Background(), child)
		}()
		<-closeBegun
	}

	_, exitErr := rt.Exec(t.Context(), child.currentEnv(), map[string]any{"operation": "exit"})
	<-closeDone

	if exitErr == nil {
		t.Error("the exit succeeded while the child's own close began under it, want a refusal")
	}
	assertParentScratchUntouched(t, "the exit refused under the child's close", parentScratch)
	if _, err := os.Lstat(cloneScratch); !os.IsNotExist(err) {
		t.Errorf("close left the scratch %s: %v", cloneScratch, err)
	}
}

// A shared child (no working dir of its own) can enter a worktree while its own
// close races that very enter. Step 0 moves nothing on such a child's enter —
// its current environment IS the parent's own object — but step 1's git
// snapshot runs real git on next, the clone the enter built, and running a
// command is what mints a scratch, with a lease, on an environment that owns
// none. When the close wins before step 2 installs next, nothing will ever
// reference that clone again, so the refused enter leaves the scratch base
// exactly as it found it: the clone's directory goes with the clone, lease and
// all. The control enter below is what makes that an assertion about disposal
// rather than about a scratch no one minted.
//
// The hook releases as soon as the child's own close has BEGUN, never waiting
// for it to return: the enter runs inside the manage_worktree dispatch, which
// holds the close fence, so waiting would deadlock the two against each other
// — the same deadlock TestWorktreeSwap_CloseDuringASharedChildExitKeepsTheParentScratchLease
// avoids, there for a shared child's exit instead of its enter.
func TestWorktreeSwap_CloseDuringASharedChildEnterDropsTheRefreshScratch(t *testing.T) {
	// The shared base repo is built once per package run under the temp dir
	// current at that moment; build it before this test redirects TMPDIR to a
	// directory it will delete. (Same discipline as
	// TestWorktreeSwap_SnapshotOnTheEnteredCloneUsesTheSessionScratch.)
	worktreeBaseRepo(t)
	isolated := t.TempDir()
	t.Setenv("TMPDIR", isolated)
	r := newWorktreeRepoWithConfig(t, worktreeTestSessionConfig(), withEnvironmentSnapshot())
	parent := r.s
	sibling := r.addSiblingWorktree(t, "child-lane", "child-branch")

	prepared := prepareStableChild(t, parent, delegateArgs{Task: "child task", DelegationAllowance: new(2)})
	child := prepared.sub.sess
	if child.currentEnv() != parent.currentEnv() {
		t.Fatal("the spawned child did not land on the parent's environment; this test would prove nothing")
	}
	if child.ownsEnv {
		t.Fatal("the spawned child recorded that it owns the parent's environment; this test would prove nothing")
	}
	child.mu.Lock()
	child.worktree.SetGitVersionOK(true)
	child.stateDir = r.stateDir
	child.mu.Unlock()

	// The control: the same enter with no close under it. The refresh alone
	// mints the entered clone's scratch — nothing runs a command on that clone
	// — which is the directory the racing arm below has to dispose.
	controlPrepared := prepareStableChild(t, parent, delegateArgs{Task: "control task", DelegationAllowance: new(2)})
	control := controlPrepared.sub.sess
	control.mu.Lock()
	control.worktree.SetGitVersionOK(true)
	control.stateDir = r.stateDir
	control.mu.Unlock()
	controlTool := control.reg.Get("manage_worktree")
	if controlTool == nil {
		t.Fatal("registry is missing manage_worktree on the control child")
	}
	if _, err := controlTool.Exec(t.Context(), control.currentEnv(), map[string]any{"operation": "switch", "path": sibling}); err != nil {
		t.Fatalf("control switch by path onto the sibling worktree: %v", err)
	}
	controlScratch := currentLocalEnv(t, control).SessionScratchDir()
	if controlScratch == "" {
		t.Fatal("the enter's refresh minted no scratch on the entered clone, so the racing arm below would prove nothing")
	}
	if !scratchLeaseHeld(t, controlScratch) {
		t.Fatal("the scratch the enter's refresh minted holds no lease, so the racing arm below would prove nothing")
	}
	teardownChildSession(context.Background(), control)

	before := sandboxScratchDirs(t, isolated)

	closeBegun := make(chan struct{})
	closeDone := make(chan struct{})
	child.cfg.testOnly.closeAfterDisposeSweepJoin = func() { close(closeBegun) }
	child.cfg.testOnly.swapEnvAfterAdopt = func(context.Context) {
		go func() {
			defer close(closeDone)
			teardownChildSession(context.Background(), child)
		}()
		<-closeBegun
	}

	rt := child.reg.Get("manage_worktree")
	if rt == nil {
		t.Fatal("registry is missing manage_worktree")
	}
	_, enterErr := rt.Exec(t.Context(), child.currentEnv(), map[string]any{"operation": "switch", "path": sibling})
	<-closeDone

	if enterErr == nil {
		t.Error("the enter succeeded while the child's own close began under it, want a refusal")
	}
	after := sandboxScratchDirs(t, isolated)
	slices.Sort(before)
	slices.Sort(after)
	if !slices.Equal(before, after) {
		t.Errorf("scratch dirs under %s changed from %v to %v; a refused enter must leave the scratch base exactly as it found it", isolated, before, after)
	}
	beforeSet := make(map[string]bool, len(before))
	for _, dir := range before {
		beforeSet[dir] = true
	}
	for _, dir := range after {
		if beforeSet[dir] {
			continue
		}
		if scratchLeaseHeld(t, filepath.Join(sandbox.UserTempDir(isolated), dir)) {
			t.Errorf("the refused enter left %s behind with its lease still held", dir)
		}
	}
}
