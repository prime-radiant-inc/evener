package agent

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
)

// These cover worktree SessionMeta persistence, resume re-entry, and the
// init-inside occupancy lock (native worktree tools spec §7 "Persistence and
// resume" + §5 table row "session init, launch cwd inside a managed worktree").
//
// This file is MIXED across the two lane harnesses; see docs/developing-evener/testing.md for the
// rule. Most tests' subject is evener's own re-entry DECISION — lock, adopt, refuse
// to the restore root, warn and co-occupy, no-op — plus the notice text and what
// evener recorded in its own SessionMeta, so they run on the scripted git boundary
// (scriptedLaneRepo), with the verification and lock failures the decision reacts
// to injected at the boundary. These six stay on real git (wtRepo) because their
// subject IS git's own behavior:
//
//   - TestResumeWorktreeReentry_ManagedSymlinkCanonicalizesBeforeContainment —
//     canonicalization of a symlinked spelling against git's own canonical
//     registry path
//   - TestResumeWorktreeReentry_UnresolvableMainRootNoticesAndRestoresRoot — a
//     corrupted .git pointer driven through ResolveMainRepoRoot's structural walk
//     and its git-binary fallback
//   - TestResumeWorktreeReentry_NotRegisteredAtPathNoticesAndRestoresRoot —
//     rewrites the real .git/worktrees/<id>/gitdir reverse pointer, so git's own
//     registry reports the worktree at a different path
//   - TestResumeWorktreeReentry_ManagedForeignBareLockUnknownOwnerNotice — the
//     real --porcelain shape of a reasonless `git worktree lock`
//   - TestInitInside_ForeignBareLockUnknownOwnerWarns — same reasonless lock shape
//   - TestInitInside_ForeignBareLockUnknownOwnerWarnsDespiteNotARepoSnapshot —
//     same bare-lock shape with the snapshot reporting not-a-repo (#4132)
//   - TestInitInside_ForeignBareLockUnknownOwnerWarnsWithStarvedGitProbe —
//     the same bare-lock shape with the git probe starved past its deadline
//     (#4132)
//   - TestInitInside_SymlinkSpelledCwdCanonicalizesStoredPathAndLockKey — the lock
//     key must match git's canonical porcelain entry for the lane

// warningMessages drains every buffered EventWarning message off sess. Safe
// to call once sess's synchronous construction-time emits are done (they are
// already sitting in the buffered events channel by the time the caller has
// sess back).
func warningMessages(sess *Session) []string {
	var msgs []string
	for {
		select {
		case ev := <-sess.Events():
			if ev.Kind != events.EventWarning {
				continue
			}
			if data, ok := ev.Data.(events.WarningData); ok {
				msgs = append(msgs, data.Message)
			}
		default:
			return msgs
		}
	}
}

// pendingTranscriptWarningMessages returns the message text of every
// currently-buffered pendingTranscriptWarnings entry, WITHOUT draining it.
// resumeWorktreeReentry and applyInitInsideWorktreeLock now buffer their
// warnings there (kata 57j8) rather than emitting directly, so they only
// reach the events channel via the session's OWN emitSessionStartEnvelope
// call during construction. A test that invokes either function a second
// time, directly, on a session that already finished construction (the
// pattern several tests below use to isolate the function under test) will
// never see another emitSessionStartEnvelope flush — inspect the buffer
// itself instead of warningMessages(sess) in that shape of test.
func pendingTranscriptWarningMessages(sess *Session) []string {
	msgs := make([]string, 0, len(sess.pendingTranscriptWarnings))
	for _, w := range sess.pendingTranscriptWarnings {
		msgs = append(msgs, w.Message)
	}
	return msgs
}

func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		if !strings.Contains(s, sub) {
			return false
		}
	}
	return true
}

func anyContainsAll(msgs []string, subs ...string) bool {
	for _, m := range msgs {
		if containsAll(m, subs...) {
			return true
		}
	}
	return false
}

// restoreWorktreeSession is the shared driver for the resumeWorktreeReentry
// tests: it calls RestoreSessionFromMetaWithConfig with the given meta,
// rooted at launchDir, against r's isolated state dir.
func (r *wtRepo) restoreWorktreeSession(t *testing.T, meta schema.SessionMeta, launchDir string) *Session {
	t.Helper()
	if meta.ProfileID == "" {
		meta.ProfileID = "openai"
	}
	if meta.Model == "" {
		meta.Model = "gpt-5.2"
	}
	sess, err := RestoreSessionFromMetaWithConfig(
		w3init_restoreClient(), NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(launchDir), meta,
		RestoreSessionConfig{StateDir: r.stateDir, testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true}},
	)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	return sess
}

// --- SessionMeta round-trip ---

// TestWorktreeMeta_ReflectsManagedOccupancyAfterCreate covers Meta() wiring:
// after create, the live session's meta carries the managed worktree path,
// the managed flag, and the restore root recorded by the first enterWorktree
// (spec §7 "Persistence and resume").
func TestWorktreeMeta_ReflectsManagedOccupancyAfterCreate(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	r := sr.wt()
	res, err := r.create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)

	meta := r.s.Meta()
	if meta.WorktreePath != path {
		t.Errorf("Meta().WorktreePath = %q, want %q", meta.WorktreePath, path)
	}
	if !meta.WorktreeManaged {
		t.Error("Meta().WorktreeManaged = false, want true")
	}
	if meta.WorktreeRestoreRoot != r.mainRoot {
		t.Errorf("Meta().WorktreeRestoreRoot = %q, want %q", meta.WorktreeRestoreRoot, r.mainRoot)
	}
}

// TestWorktreeMeta_PathEnteredNonManagedTracksPathButNotManaged covers a
// by-path switch into a non-managed (unregistered-with-evener) sibling
// worktree: Meta() still records WorktreePath/WorktreeRestoreRoot (spec §7:
// "both switch modes swap the env, so both must survive resume") but
// WorktreeManaged is false.
func TestWorktreeMeta_PathEnteredNonManagedTracksPathButNotManaged(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	r := sr.wt()
	sibling := sr.addSiblingLane(t, "sibling", "sibling")

	out, err := r.switchOp(t, map[string]any{"path": sibling})
	if err != nil {
		t.Fatalf("switch by path: %v", err)
	}
	if out["path"] != sibling {
		t.Fatalf("switch result path = %v, want %s", out["path"], sibling)
	}

	meta := r.s.Meta()
	if meta.WorktreePath != sibling {
		t.Errorf("Meta().WorktreePath = %q, want %q", meta.WorktreePath, sibling)
	}
	if meta.WorktreeManaged {
		t.Error("Meta().WorktreeManaged = true, want false (non-managed by-path entry)")
	}
	if meta.WorktreeRestoreRoot != r.mainRoot {
		t.Errorf("Meta().WorktreeRestoreRoot = %q, want %q", meta.WorktreeRestoreRoot, r.mainRoot)
	}
}

// --- resumeWorktreeReentry (spec §7) ---

func TestResumeWorktreeReentry_ManagedUnlocked_LocksAndRootsEnv(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	res, err := sr.wt().create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)
	// Simulate the state a clean close leaves behind (spec §7: "unlocked ->
	// ... the clean-close case — close unlocked it").
	sr.unlockLane(t, path)

	meta := schema.SessionMeta{
		ID:                  "01RESUMEMANAGEDUNLOCKED01",
		WorktreePath:        path,
		WorktreeManaged:     true,
		WorktreeRestoreRoot: sr.mainRoot,
	}
	sess := sr.restoreSession(t, meta, sr.mainRoot)

	if got := sess.currentEnv().WorkingDirectory(); got != path {
		t.Fatalf("currentEnv WorkingDirectory = %q, want %q (re-entered)", got, path)
	}
	_, locked, reason := sr.laneLocked(t, path)
	wantMarker := worktree.FormatSessionMarker(meta.ID)
	if !locked || reason != wantMarker {
		t.Errorf("lock = (%v,%q), want locked with %q", locked, reason, wantMarker)
	}
	if got := sess.Meta().WorktreePath; got != path {
		t.Errorf("resumed Meta().WorktreePath = %q, want %q", got, path)
	}
	if !sess.Meta().WorktreeManaged {
		t.Error("resumed Meta().WorktreeManaged = false, want true")
	}
}

func TestResumeWorktreeReentry_ManagedOwnMarkerStale_Adopts(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	res, err := sr.wt().create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)
	creatorID := sr.s.id // create already locked path with evener:<creatorID>

	meta := schema.SessionMeta{
		ID:                  creatorID, // same session id resuming: the crash case
		WorktreePath:        path,
		WorktreeManaged:     true,
		WorktreeRestoreRoot: sr.mainRoot,
	}
	sess := sr.restoreSession(t, meta, sr.mainRoot)

	if got := sess.currentEnv().WorkingDirectory(); got != path {
		t.Fatalf("currentEnv WorkingDirectory = %q, want %q (re-entered)", got, path)
	}
	_, locked, reason := sr.laneLocked(t, path)
	wantMarker := worktree.FormatSessionMarker(creatorID)
	if !locked || reason != wantMarker {
		t.Errorf("lock = (%v,%q), want adopted (unchanged) lock %q", locked, reason, wantMarker)
	}
}

func TestResumeWorktreeReentry_ManagedForeign_RestoresRootAndNotices(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	res, err := sr.wt().create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)
	// Simulate another session having moved in after our clean close.
	sr.setLaneLock(t, path, "evener:someone-else-session")

	meta := schema.SessionMeta{
		ID:                  "01RESUMEMANAGEDFOREIGN001",
		WorktreePath:        path,
		WorktreeManaged:     true,
		WorktreeRestoreRoot: sr.mainRoot,
	}
	sess := sr.restoreSession(t, meta, sr.mainRoot)

	if got := sess.currentEnv().WorkingDirectory(); got != sr.mainRoot {
		t.Fatalf("currentEnv WorkingDirectory = %q, want restore root %q (refused re-entry)", got, sr.mainRoot)
	}
	if _, _, reason := sr.laneLocked(t, path); reason != "evener:someone-else-session" {
		t.Errorf("foreign lock must be left untouched, got %q", reason)
	}
	msgs := warningMessages(sess)
	if !anyContainsAll(msgs, path, "someone-else-session") {
		t.Errorf("no notice naming the occupant among warnings: %v", msgs)
	}
	if got := sess.Meta().WorktreePath; got != "" {
		t.Errorf("resumed (refused) Meta().WorktreePath = %q, want empty", got)
	}
}

// TestResumeWorktreeReentry_RefusesUnconfinedSandboxReroot is roborev round 7's
// High: re-entry publishes the clone WithWorkingDirectory returned, and that
// method's failure mode is an environment with BOTH Sandbox and Wrapper nil plus
// a sticky refusal. Publishing it runs the restored
// session with unconfined file and command tools, so re-entry has to consult the
// refusal exactly as the five other call sites do (enterWorktree among them).
func TestResumeWorktreeReentry_RefusesUnconfinedSandboxReroot(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	res, err := sr.wt().create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)
	// Simulate the state a clean close leaves behind, so re-entry takes the
	// lock-and-re-enter path all the way to the environment swap.
	sr.unlockLane(t, path)

	local, ok := sr.s.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatal("session has no local environment")
	}
	// An enforced policy that retains no re-root inputs (a hand-built literal) is
	// exactly what WithWorkingDirectory cannot re-anchor to another directory: the
	// clone comes back fail-closed.
	local.Sandbox = &sandbox.ResolvedPolicy{Mode: sandbox.ModeRestricted, Backend: sandbox.BackendBwrap}

	meta := schema.SessionMeta{
		ID:                  sr.s.id,
		WorktreePath:        path,
		WorktreeManaged:     true,
		WorktreeRestoreRoot: sr.mainRoot,
	}
	if err := sr.s.resumeWorktreeReentry(meta); err == nil {
		t.Fatal("re-entry accepted an environment whose sandbox could not be re-rooted")
	}
	active, ok := sr.s.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatal("session has no local environment after the refused re-entry")
	}
	if !sameEnvironment(active, local) {
		t.Error("refused re-entry still swapped the session environment")
	}
	if active.Sandbox == nil {
		t.Fatalf("refused re-entry left the session unconfined (Sandbox=%v Wrapper=%v)", active.Sandbox, active.Wrapper)
	}
	if active.SandboxReRootError() != nil {
		t.Fatalf("session ended up on an environment carrying a refused re-root: %v", active.SandboxReRootError())
	}
}

// TestResumeWorktreeReentry_RefusedEntryDoesNotLandOnUnconfinedRestoreRoot is
// the notice half of round 7's High: a refused re-entry lands the session at the
// persisted restore root, which is a second publication of a
// WithWorkingDirectory child. When the host cannot re-anchor the policy there
// either, the session has to stay on its prior, confined environment instead of
// falling back to an unconfined one — and the notice must not claim it landed.
func TestResumeWorktreeReentry_RefusedEntryDoesNotLandOnUnconfinedRestoreRoot(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	local, ok := sr.s.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatal("session has no local environment")
	}
	// An enforced policy that retains no re-root inputs (a hand-built literal)
	// cannot be re-anchored to the restore root either.
	local.Sandbox = &sandbox.ResolvedPolicy{Mode: sandbox.ModeRestricted, Backend: sandbox.BackendBwrap}

	meta := schema.SessionMeta{
		ID:                  sr.s.id,
		WorktreePath:        filepath.Join(sr.mainRoot, "gone-lane"),
		WorktreeManaged:     true,
		WorktreeRestoreRoot: sr.mainRoot,
	}
	if err := sr.s.resumeWorktreeReentry(meta); err != nil {
		t.Fatalf("refused re-entry returned %v, want the restore-root notice path", err)
	}
	active, ok := sr.s.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatal("session has no local environment after the refused re-entry")
	}
	if active.Sandbox == nil {
		t.Fatalf("refused re-entry landed on an unconfined restore root (Sandbox=%v Wrapper=%v)", active.Sandbox, active.Wrapper)
	}
	if !sameEnvironment(active, local) {
		t.Error("refused re-entry swapped the session onto the restore-root environment")
	}
	for _, msg := range pendingTranscriptWarningMessages(sr.s) {
		if strings.Contains(msg, "resuming at") {
			t.Errorf("notice claims the session resumed at the restore root while it did not: %q", msg)
		}
	}
}

// TestResumeWorktreeReentry_RefusedParkedRerootOmitsTheRestoreEnv covers the
// residual of round 7's High that the finding did not name: the environment a
// successful re-entry PARKS for a later worktree exit is a third
// WithWorkingDirectory child built in this function, and exitWorktree swaps the
// session straight onto it with no refusal check of its own. Publishing a parked
// env whose re-root the host refused would therefore land the session unconfined
// the moment it left the worktree.
//
// The two re-roots are driven apart by the RESOLVE step rather than the policy:
// a policy produced by Resolve retains its inputs, so it re-anchors to the lane
// worktree, while a restore root whose .git pointer is unrecognizable makes
// ClassifyWorkspace refuse — the one cwd-dependent refusal in Resolve. So the
// re-entry itself succeeds and only the parked re-root is refused.
func TestResumeWorktreeReentry_RefusedParkedRerootOmitsTheRestoreEnv(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	res, err := sr.wt().create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)
	sr.unlockLane(t, path)

	local, ok := sr.s.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatal("session has no local environment")
	}
	// A Resolve-produced policy retains its resolve inputs, so unlike the
	// hand-built literal the other refusal tests use, this one re-roots
	// successfully to the lane; the refusal below comes from the restore root.
	host := sandbox.HostFacts{
		OS: "linux", Home: t.TempDir(),
		BwrapPath: "/usr/bin/bwrap", BwrapCapable: true,
	}
	resolved, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite}, host, sr.mainRoot)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	local.Sandbox = &resolved

	// create above entered the lane, which parks its own restore env. A resume
	// builds the Session fresh, so clear it to isolate THIS function's parked
	// re-root decision from that earlier enter's.
	sr.s.worktree.Reset(sr.s.worktree.CurrentPath(), sr.s.worktree.CurrentManaged(), nil)

	// A .git FILE that is not a "gitdir:" pointer is the unrecognized shape
	// ClassifyWorkspace fails closed on, so Resolve refuses at this root.
	badRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(badRoot, ".git"), []byte("not a gitdir pointer\n"), 0o600); err != nil {
		t.Fatalf("write .git: %v", err)
	}

	meta := schema.SessionMeta{
		ID:                  sr.s.id,
		WorktreePath:        path,
		WorktreeManaged:     true,
		WorktreeRestoreRoot: badRoot,
	}
	if err := sr.s.resumeWorktreeReentry(meta); err != nil {
		t.Fatalf("re-entry returned %v, want a successful re-entry with the parked env omitted", err)
	}

	sr.s.mu.Lock()
	parked := sr.s.worktree.RestoreEnv()
	sr.s.mu.Unlock()
	if parked != nil {
		if err := parked.SandboxReRootError(); err != nil {
			t.Fatalf("published a parked env whose re-root was refused (%v): a later worktree exit would land the session unconfined", err)
		}
		if parked.Sandbox == nil {
			t.Fatalf("published an unconfined parked env (Sandbox=nil, Wrapper=%v)", parked.Wrapper)
		}
	}

	// The omission has to be visible, not silent.
	found := false
	for _, msg := range pendingTranscriptWarningMessages(sr.s) {
		if strings.Contains(msg, badRoot) {
			found = true
		}
	}
	if !found {
		t.Errorf("omitted the restore environment for %s without buffering a warning", badRoot)
	}
}

func TestResumeWorktreeReentry_ManagedRegisteredOutsideProject_RestoresRootAndNotices(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	sibling := sr.addSiblingLane(t, "outside-managed", "outside-managed")

	meta := schema.SessionMeta{
		ID:                  "01RESUMEMANAGEDOUTSIDE001",
		WorktreePath:        sibling,
		WorktreeManaged:     true,
		WorktreeRestoreRoot: sr.mainRoot,
	}
	sess := sr.restoreSession(t, meta, sr.mainRoot)

	if got := sess.currentEnv().WorkingDirectory(); got != sr.mainRoot {
		t.Fatalf("currentEnv WorkingDirectory = %q, want restore root %q", got, sr.mainRoot)
	}
	msgs := warningMessages(sess)
	if !anyContainsAll(msgs, sibling, "managed") {
		t.Fatalf("no managed-containment notice among warnings: %v", msgs)
	}
	if got := sess.Meta().WorktreePath; got != "" {
		t.Fatalf("resumed outside managed tree with WorktreePath %q, want empty", got)
	}
}

// REAL git: the persisted alias must canonicalize to the SAME path git's own
// registry records for the lane, so both sides of the comparison have to be real.
func TestResumeWorktreeReentry_ManagedSymlinkCanonicalizesBeforeContainment(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	res, err := r.create(t, map[string]any{"name": "canonical-lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)
	wtGit(t, r.mainRoot, "worktree", "unlock", path)
	alias := filepath.Join(t.TempDir(), "canonical-lane-alias")
	if err := os.Symlink(path, alias); err != nil {
		t.Fatalf("symlink managed lane: %v", err)
	}

	meta := schema.SessionMeta{
		ID:                  "01RESUMEMANAGEDSYMLINK001",
		WorktreePath:        alias,
		WorktreeManaged:     true,
		WorktreeRestoreRoot: r.mainRoot,
	}
	sess := r.restoreWorktreeSession(t, meta, r.mainRoot)

	if got := sess.currentEnv().WorkingDirectory(); got != path {
		t.Fatalf("currentEnv WorkingDirectory = %q, want canonical lane %q", got, path)
	}
	if got := sess.Meta().WorktreePath; got != path {
		t.Fatalf("resumed WorktreePath = %q, want canonical lane %q", got, path)
	}
}

func TestResumeWorktreeReentry_NonManagedPathEntered_ReentersNoLock(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	sibling := sr.addSiblingLane(t, "sibling", "sibling")
	sr.unlockLane(t, sibling)

	meta := schema.SessionMeta{
		ID:                  "01RESUMENONMANAGEDPATH001",
		WorktreePath:        sibling,
		WorktreeManaged:     false,
		WorktreeRestoreRoot: sr.mainRoot,
	}
	sess := sr.restoreSession(t, meta, sr.mainRoot)

	if got := sess.currentEnv().WorkingDirectory(); got != sibling {
		t.Fatalf("currentEnv WorkingDirectory = %q, want %q (re-entered)", got, sibling)
	}
	if _, locked, reason := sr.laneLocked(t, sibling); locked {
		t.Errorf("non-managed re-entry must not take a lock, got locked (%q)", reason)
	}
	if got := sess.Meta().WorktreePath; got != sibling {
		t.Errorf("Meta().WorktreePath = %q, want %q", got, sibling)
	}
	if sess.Meta().WorktreeManaged {
		t.Error("Meta().WorktreeManaged = true, want false")
	}
}

func TestResumeWorktreeReentry_WorktreeGone_RestoresRootAndNotices(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	ghost := filepath.Join(sr.stateDir, "worktrees", "ghost-project", "ghost-lane")

	meta := schema.SessionMeta{
		ID:                  "01RESUMEWORKTREEGONE00001",
		WorktreePath:        ghost,
		WorktreeManaged:     true,
		WorktreeRestoreRoot: sr.mainRoot,
	}
	sess := sr.restoreSession(t, meta, sr.mainRoot)

	if got := sess.currentEnv().WorkingDirectory(); got != sr.mainRoot {
		t.Fatalf("currentEnv WorkingDirectory = %q, want restore root %q", got, sr.mainRoot)
	}
	msgs := warningMessages(sess)
	if !anyContainsAll(msgs, ghost, "no longer exists") {
		t.Errorf("no notice about the missing worktree among warnings: %v", msgs)
	}
	if got := sess.Meta().WorktreePath; got != "" {
		t.Errorf("resumed (gone) Meta().WorktreePath = %q, want empty", got)
	}
}

func TestResumeWorktreeReentry_WorktreeAndRestoreRootGone_KeepsLaunchDir(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	ghost := filepath.Join(sr.stateDir, "worktrees", "ghost-project", "ghost-lane")
	ghostRoot := filepath.Join(sr.stateDir, "ghost-checkout")

	meta := schema.SessionMeta{
		ID:                  "01RESUMEGHOSTCHECKOUT00001",
		WorktreePath:        ghost,
		WorktreeManaged:     true,
		WorktreeRestoreRoot: ghostRoot,
	}
	sess := sr.restoreSession(t, meta, sr.mainRoot)

	if got := sess.currentEnv().WorkingDirectory(); got != sr.mainRoot {
		t.Fatalf("currentEnv WorkingDirectory = %q, want the launch directory %q: the recorded restore root is gone", got, sr.mainRoot)
	}
	msgs := warningMessages(sess)
	if !anyContainsAll(msgs, ghost, "no longer exists") {
		t.Errorf("no notice about the missing worktree among warnings: %v", msgs)
	}
	if got := sess.Meta().WorktreePath; got != "" {
		t.Errorf("resumed (gone) Meta().WorktreePath = %q, want empty", got)
	}
}

// --- init-inside occupancy lock (spec §5) ---

func TestInitInside_ManagedUnlocked_LocksAtSessionStart(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t)
	res, err := r.wt().create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)
	// Simulate a kept lane that lost its lock (spec §5 rev-7 finding: "a
	// session merely launched inside a kept lane held no lock").
	r.unlockLane(t, path)

	sess := r.launchInside(t, path).s

	_, locked, reason := r.laneLocked(t, path)
	wantMarker := worktree.FormatSessionMarker(sess.id)
	if !locked || reason != wantMarker {
		t.Errorf("lock = (%v,%q), want locked with %q", locked, reason, wantMarker)
	}
	meta := sess.Meta()
	if meta.WorktreePath != path {
		t.Errorf("Meta().WorktreePath = %q, want %q", meta.WorktreePath, path)
	}
	if !meta.WorktreeManaged {
		t.Error("Meta().WorktreeManaged = false, want true")
	}
}

func TestInitInside_ManagedForeign_WarnsAndContinuesCoOccupying(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t)
	res, err := r.wt().create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)
	r.setLaneLock(t, path, "evener:someone-else-session")

	sess := r.launchInside(t, path).s

	if _, _, reason := r.laneLocked(t, path); reason != "evener:someone-else-session" {
		t.Errorf("foreign lock must be left untouched, got %q", reason)
	}
	msgs := warningMessages(sess)
	if !anyContainsAll(msgs, path, "someone-else-session", "co-occupying") {
		t.Errorf("no co-occupying notice among warnings: %v", msgs)
	}
	// The session continues (a session cannot be un-launched) and still
	// tracks its own occupancy despite the foreign lock (spec §5: "the
	// session continues but warns loudly that it is co-occupying").
	if got := sess.Meta().WorktreePath; got != path {
		t.Errorf("Meta().WorktreePath = %q, want %q (co-occupying still tracked)", got, path)
	}
}

// TestInitInside_CoOccupyWarningRidesAfterSessionStart (kata 57j8) asserts
// that applyInitInsideWorktreeLock's co-occupying warning does not jump the
// SESSION_START envelope on a FRESH session (NewSession, not resume) launched
// inside an existing managed worktree lane that's foreign-locked. et0x's
// ruling applies here exactly as it did to the two call sites it fixed: a
// client only creates its per-thread state off SESSION_START's projection,
// and a warning is never transcript-persisted, so one emitted before
// SESSION_START is lost, not merely reordered.
//
// The kata's own filing initially misattributed this to the RESUME-only
// resumeWorktreeReentry flow; applyInitInsideWorktreeLock runs from
// initSessionState, which NewSession also calls, so a FRESH session hitting
// this exact scenario (launched with its cwd already inside a kept,
// foreign-locked managed lane) reaches the same bug — fixing only the resume
// path would have fixed half of it. This test's r.launchInside goes through
// NewSession, not RestoreSessionFromMetaWithConfig, proving the fresh-session
// path is reachable, not just theorized.
func TestInitInside_CoOccupyWarningRidesAfterSessionStart(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t)
	res, err := r.wt().create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)
	r.setLaneLock(t, path, "evener:someone-else-session")

	sess := r.launchInside(t, path).s
	sess.Close()
	var evs []events.SessionEvent
	for ev := range sess.Events() {
		evs = append(evs, ev)
	}

	sessionStartIdx := -1
	warningIdx := -1
	for i, ev := range evs {
		switch ev.Kind {
		case events.EventSessionStart:
			if sessionStartIdx == -1 {
				sessionStartIdx = i
			}
		case events.EventWarning:
			if w, ok := ev.Data.(events.WarningData); ok && strings.Contains(w.Message, "co-occupying") && warningIdx == -1 {
				warningIdx = i
			}
		}
	}
	if sessionStartIdx == -1 {
		t.Fatalf("no SESSION_START event found; got %d events", len(evs))
	}
	if warningIdx == -1 {
		t.Fatalf("no co-occupying WARNING event found; got %+v", evs)
	}
	if warningIdx <= sessionStartIdx {
		t.Fatalf("co-occupying WARNING event (index %d) did not arrive after SESSION_START (index %d) — jumped the envelope", warningIdx, sessionStartIdx)
	}
}

func TestInitInside_NotInWorktree_NoOp(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t)
	sess := r.launchInside(t, r.mainRoot).s
	if got := sess.Meta().WorktreePath; got != "" {
		t.Errorf("Meta().WorktreePath = %q, want empty (not inside any worktree)", got)
	}
}

// --- resumeWorktreeReentry: gaps left by the scenarios above ---

// TestResumeWorktreeReentry_NonLocalEnvNoOp: worktree re-entry is a
// local-execution-environment-only feature; a non-local env is left
// completely untouched.
func TestResumeWorktreeReentry_NonLocalEnvNoOp(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t)
	r.s.mu.Lock()
	r.s.env = &timeoutEnv{wd: r.mainRoot}
	r.s.mu.Unlock()

	meta := schema.SessionMeta{WorktreePath: r.mainRoot}
	r.s.resumeWorktreeReentry(meta)

	if _, ok := r.s.currentEnv().(*timeoutEnv); !ok {
		t.Error("env replaced despite a non-local execution environment")
	}
	if got := r.s.Meta().WorktreePath; got != "" {
		t.Errorf("Meta().WorktreePath = %q, want empty (re-entry must no-op)", got)
	}
}

// TestResumeWorktreeReentry_UnresolvableMainRootNoticesAndRestoresRoot: the
// persisted path's own ".git" pointer no longer resolves to a main repo root
// (corrupted content, git unavailable for the binary fallback) — re-entry
// notices and lands at the restore root instead of guessing.
//
// REAL git: the refusal comes out of ResolveMainRepoRoot, whose structural walk
// and git-binary fallback sit below the worktree git-runner seam entirely.
func TestResumeWorktreeReentry_UnresolvableMainRootNoticesAndRestoresRoot(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	res, err := r.create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)
	if err := os.WriteFile(filepath.Join(path, ".git"), []byte("not a gitdir pointer\n"), 0o644); err != nil {
		t.Fatalf("corrupt .git pointer: %v", err)
	}
	restore := hideGitInRepo(t, r.mainRoot)

	meta := schema.SessionMeta{WorktreePath: path, WorktreeManaged: true, WorktreeRestoreRoot: r.mainRoot}
	r.s.resumeWorktreeReentry(meta)

	restore()
	if got := r.s.currentEnv().WorkingDirectory(); got != r.mainRoot {
		t.Fatalf("currentEnv WorkingDirectory = %q, want restore root %q", got, r.mainRoot)
	}
	msgs := pendingTranscriptWarningMessages(r.s)
	if !anyContainsAll(msgs, path, "no longer part of a git repository") {
		t.Errorf("no notice about the unresolvable main root: %v", msgs)
	}
}

// TestResumeWorktreeReentry_WorktreeListFailsNoticesAndRestoresRoot: the
// path's own ".git" pointer resolves fine (structural, no git needed), but
// the `worktree list --porcelain` verification call itself fails (git
// unavailable) — re-entry notices and lands at the restore root.
func TestResumeWorktreeReentry_WorktreeListFailsNoticesAndRestoresRoot(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t)
	res, err := r.wt().create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)
	r.wrapRunner(func(next worktree.GitRunner, args []string) (string, error) {
		if len(args) >= 2 && args[0] == "worktree" && args[1] == "list" {
			return "", errors.New("scripted git: worktree list unavailable")
		}
		return next(args...)
	})

	meta := schema.SessionMeta{WorktreePath: path, WorktreeManaged: true, WorktreeRestoreRoot: r.mainRoot}
	r.s.resumeWorktreeReentry(meta)

	if got := r.s.currentEnv().WorkingDirectory(); got != r.mainRoot {
		t.Fatalf("currentEnv WorkingDirectory = %q, want restore root %q", got, r.mainRoot)
	}
	msgs := pendingTranscriptWarningMessages(r.s)
	if !anyContainsAll(msgs, path, "could not be verified as a worktree") {
		t.Errorf("no notice about the worktree-list failure: %v", msgs)
	}
}

// TestResumeWorktreeReentry_NotRegisteredAtPathNoticesAndRestoresRoot: the
// path's own ".git" pointer is untouched and resolves fine, but git's
// registry reports the SAME internal worktree id at a different path (its
// reverse "gitdir" pointer was rewritten elsewhere) — the path is no longer
// "registered" at the persisted location, so re-entry notices and lands at
// the restore root.
//
// REAL git: the fixture rewrites the real .git/worktrees/<id>/gitdir reverse
// pointer, and it is git itself that must then report the worktree elsewhere.
func TestResumeWorktreeReentry_NotRegisteredAtPathNoticesAndRestoresRoot(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	res, err := r.create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)
	internalDir := worktreeInternalDir(t, r.canonicalMain(t), path)
	bogus := filepath.Join(t.TempDir(), "elsewhere", ".git")
	if err := os.WriteFile(filepath.Join(internalDir, "gitdir"), []byte(bogus+"\n"), 0o644); err != nil {
		t.Fatalf("rewrite reverse gitdir pointer: %v", err)
	}

	meta := schema.SessionMeta{WorktreePath: path, WorktreeManaged: true, WorktreeRestoreRoot: r.mainRoot}
	r.s.resumeWorktreeReentry(meta)

	if got := r.s.currentEnv().WorkingDirectory(); got != r.mainRoot {
		t.Fatalf("currentEnv WorkingDirectory = %q, want restore root %q", got, r.mainRoot)
	}
	msgs := pendingTranscriptWarningMessages(r.s)
	if !anyContainsAll(msgs, path, "no longer a registered worktree") {
		t.Errorf("no notice about the unregistered path: %v", msgs)
	}
}

// TestResumeWorktreeReentry_ManagedRelockFailsNoticesAndRestoresRoot: the lane is
// genuinely unlocked, but the re-lock command itself fails — re-entry notices and
// lands at the restore root rather than occupying an unprotected lane.
func TestResumeWorktreeReentry_ManagedRelockFailsNoticesAndRestoresRoot(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t)
	res, err := r.wt().create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)
	r.unlockLane(t, path)
	fail, _ := r.failLockRunner()
	fail.Store(true)

	meta := schema.SessionMeta{WorktreePath: path, WorktreeManaged: true, WorktreeRestoreRoot: r.mainRoot}
	r.s.resumeWorktreeReentry(meta)

	if got := r.s.currentEnv().WorkingDirectory(); got != r.mainRoot {
		t.Fatalf("currentEnv WorkingDirectory = %q, want restore root %q", got, r.mainRoot)
	}
	msgs := pendingTranscriptWarningMessages(r.s)
	if !anyContainsAll(msgs, path, "failed to re-lock previous worktree") {
		t.Errorf("no notice about the failed re-lock: %v", msgs)
	}
}

// TestResumeWorktreeReentry_ManagedForeignBareLockUnknownOwnerNotice: a bare
// `git worktree lock` (no --reason) is a reasonless, unparseable lock —
// Foreign with an empty reason — so the notice must fall back to naming "an
// unknown owner" rather than printing an empty occupant.
//
// REAL git: only real git emits the reasonless `locked` porcelain line the empty
// occupant is parsed from.
func TestResumeWorktreeReentry_ManagedForeignBareLockUnknownOwnerNotice(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	res, err := r.create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)
	wtGit(t, r.mainRoot, "worktree", "unlock", path)
	wtGit(t, r.mainRoot, "worktree", "lock", path) // bare lock: no --reason

	meta := schema.SessionMeta{WorktreePath: path, WorktreeManaged: true, WorktreeRestoreRoot: r.mainRoot}
	r.s.resumeWorktreeReentry(meta)

	if got := r.s.currentEnv().WorkingDirectory(); got != r.mainRoot {
		t.Fatalf("currentEnv WorkingDirectory = %q, want restore root %q", got, r.mainRoot)
	}
	msgs := pendingTranscriptWarningMessages(r.s)
	if !anyContainsAll(msgs, path, "an unknown owner") {
		t.Errorf("no notice naming an unknown owner for the bare-locked worktree: %v", msgs)
	}
}

// --- applyInitInsideWorktreeLock: gaps left by the scenarios above ---

// TestInitInside_NonLocalEnvNoOp: the occupancy lock is a
// local-execution-environment-only feature; a non-local env leaves occupancy
// untracked.
func TestInitInside_NonLocalEnvNoOp(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t)
	r.s.mu.Lock()
	r.s.env = &timeoutEnv{wd: r.mainRoot}
	r.s.mu.Unlock()

	r.s.applyInitInsideWorktreeLock()

	if got := r.s.Meta().WorktreePath; got != "" {
		t.Errorf("Meta().WorktreePath = %q, want empty (non-local env must no-op)", got)
	}
}

// TestInitInside_UnresolvableMainRootNoOp: when the launch cwd genuinely is
// not part of any repository, ResolveProjectWith legitimately reports no Git
// project and the function must no-op rather than panic or guess.
func TestInitInside_UnresolvableMainRootNoOp(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t)
	notARepo := scriptedCanonicalDir(t, t.TempDir())
	sess := r.launchInside(t, notARepo).s

	sess.applyInitInsideWorktreeLock()

	if got := sess.Meta().WorktreePath; got != "" {
		t.Errorf("Meta().WorktreePath = %q, want empty (unresolvable main root must no-op)", got)
	}
	// A project that resolves fine but is not a git checkout is the ordinary
	// non-repo case: it must stay silent rather than warn on every session
	// launched outside a repository (#4511).
	if msgs := pendingTranscriptWarningMessages(sess); len(msgs) != 0 {
		t.Errorf("non-repo launch warned: %v", msgs)
	}
}

// TestInitInside_ProjectResolutionFailureWarns reproduces #4511: when the
// session's project cannot be resolved at all (here: the launch directory is
// gone, standing in for a filesystem error such as EMFILE), the occupancy lock
// is neither applied nor reported unless the failure produces a warning.
func TestInitInside_ProjectResolutionFailureWarns(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t)
	gone := scriptedCanonicalDir(t, t.TempDir())
	missing := filepath.Join(gone, "gone")

	sess := r.sessionAt(t, r.mainRoot).s
	sess.mu.Lock()
	local := sess.env.(*execenv.LocalExecutionEnvironment)
	sess.env = local.WithWorkingDirectory(missing)
	sess.mu.Unlock()
	// The launch directory does not exist, so EvalSymlinks/Stat fail and the
	// project resolver cannot decide repo-ness at all.

	sess.applyInitInsideWorktreeLock()

	msgs := pendingTranscriptWarningMessages(sess)
	if len(msgs) != 1 {
		t.Errorf("buffered warnings = %d, want exactly 1 (%v)", len(msgs), msgs)
	}
	if got := sess.Meta().WorktreePath; got != "" {
		t.Errorf("Meta().WorktreePath = %q, want empty (resolution failure must not track occupancy)", got)
	}
}

// TestInitInside_LockStateUnverifiableWarns: the lock inspection call inside the
// occupancy check itself fails (git unavailable) — the session warns and
// does NOT track occupancy, rather than guessing the lock state.
func TestInitInside_LockStateUnverifiableWarns(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t)
	res, err := r.wt().create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)
	r.unlockLane(t, path)

	second := r.sessionAt(t, r.mainRoot)
	sess := second.s
	sess.mu.Lock()
	local := sess.env.(*execenv.LocalExecutionEnvironment)
	sess.env = local.WithWorkingDirectory(path)
	sess.mu.Unlock()
	second.wrapRunner(func(next worktree.GitRunner, args []string) (string, error) {
		if len(args) >= 2 && args[0] == "worktree" && args[1] == "list" {
			return "", errors.New("scripted git: worktree list unavailable")
		}
		return next(args...)
	})

	sess.applyInitInsideWorktreeLock()

	msgs := pendingTranscriptWarningMessages(sess)
	if !anyContainsAll(msgs, path, "could not inspect the lock") {
		t.Errorf("no warning about the unverifiable lock state: %v", msgs)
	}
	if got := sess.Meta().WorktreePath; got != "" {
		t.Errorf("Meta().WorktreePath = %q, want empty", got)
	}
}

// TestInitInside_RelockFailsWarns: the lane is genuinely unlocked, but the
// lock command itself fails (permission denied writing the internal marker
// file) — the session warns and does NOT track occupancy over an
// unprotected lane.
func TestInitInside_RelockFailsWarns(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t)
	res, err := r.wt().create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)
	r.unlockLane(t, path)

	second := r.sessionAt(t, r.mainRoot)
	sess := second.s
	sess.mu.Lock()
	local := sess.env.(*execenv.LocalExecutionEnvironment)
	sess.env = local.WithWorkingDirectory(path)
	sess.mu.Unlock()
	fail, _ := second.failLockRunner()
	fail.Store(true)

	sess.applyInitInsideWorktreeLock()

	msgs := pendingTranscriptWarningMessages(sess)
	if !anyContainsAll(msgs, path, "failed to lock worktree") {
		t.Errorf("no warning about the failed relock: %v", msgs)
	}
	if got := sess.Meta().WorktreePath; got != "" {
		t.Errorf("Meta().WorktreePath = %q, want empty", got)
	}
}

// newForeignBareLockedLane creates a managed lane and leaves it held by a bare
// `git worktree lock` (no --reason): a reasonless, unparseable lock — Foreign
// with an empty reason — that the co-occupying notice must fall back to
// "an unknown owner" for. REAL git: only real git emits the reasonless `locked`
// porcelain line the empty occupant is parsed from.
func newForeignBareLockedLane(t *testing.T) (*wtRepo, string) {
	t.Helper()
	r := newWorktreeRepo(t)
	res, err := r.create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)
	wtGit(t, r.mainRoot, "worktree", "unlock", path)
	wtGit(t, r.mainRoot, "worktree", "lock", path) // bare lock: no --reason
	return r, path
}

// assertCoOccupyingUnknownOwnerTracked asserts a co-occupying session: it warned
// about the foreign bare lock naming an unknown owner (the notice is the
// behavior the bare-lock cases exist to check), kept tracking the lane, and
// left the foreign lock itself alone rather than relocking over another
// owner's.
func assertCoOccupyingUnknownOwnerTracked(t *testing.T, r *wtRepo, sess *Session, path string) {
	t.Helper()
	if entry := r.porcelainEntry(t, path); !entry.Locked || entry.LockReason != "" {
		t.Errorf("porcelain entry for %s = locked=%v reason=%q, want the foreign bare lock preserved (locked=true, empty reason)", path, entry.Locked, entry.LockReason)
	}
	msgs := warningMessages(sess)
	if !anyContainsAll(msgs, path, "an unknown owner", "co-occupying") {
		t.Errorf("no co-occupying notice naming an unknown owner: %v", msgs)
	}
	if got := sess.Meta().WorktreePath; got != path {
		t.Errorf("Meta().WorktreePath = %q, want %q (co-occupying still tracked)", got, path)
	}
}

// TestInitInside_ForeignBareLockUnknownOwnerWarns: a foreign bare lock warns
// and the session continues co-occupying it.
func TestInitInside_ForeignBareLockUnknownOwnerWarns(t *testing.T) {
	t.Parallel()
	r, path := newForeignBareLockedLane(t)
	sess := newSession(t, withDir(path), withEnvironmentSnapshot(), withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: r.stateDir}))
	assertCoOccupyingUnknownOwnerTracked(t, r, sess, path)
}

// TestInitInside_ForeignBareLockUnknownOwnerWarnsDespiteNotARepoSnapshot: the
// snapshot reporting not-a-repo (no withEnvironmentSnapshot) must not disable the
// occupancy lock on a real, foreign-bare-locked managed lane.
func TestInitInside_ForeignBareLockUnknownOwnerWarnsDespiteNotARepoSnapshot(t *testing.T) {
	t.Parallel()
	r, path := newForeignBareLockedLane(t)
	sess := newSession(t, withDir(path),
		withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: r.stateDir}))
	assertCoOccupyingUnknownOwnerTracked(t, r, sess, path)
}

// hangGitWorkTreeProbe puts a git on PATH that never answers the snapshot's
// `rev-parse --is-inside-work-tree` and passes every other command to the real
// git. The hung probe ends only when its caller terminates it.
func hangGitWorkTreeProbe(t *testing.T) {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("find git: %v", err)
	}
	dir := t.TempDir()
	script := "#!/bin/sh\n" +
		"[ \"$*\" = \"rev-parse --is-inside-work-tree\" ] && exec sleep 600\n" +
		"exec " + execenv.ShellEscapeArgs(realGit) + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatalf("write git shim: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// TestInitInside_ForeignBareLockUnknownOwnerWarnsWithStarvedGitProbe reproduces
// #4132: it drives the REAL session-start git probe past its deadline
// (gitExecTimeout), so snapshotGit reports the launch cwd as "not a repo" while
// the cwd really is a foreign-bare-locked managed lane. Before the fix the
// session silently neither warned nor tracked.
//
// Not parallel: it sets PATH and shrinks the package-wide gitExecTimeout for one
// session's construction, and a test that changes process-wide state stays serial
// (docs/developing-evener/testing.md). An expired deadline alone does not fail the
// probe: the exec starts git anyway and then waits on the deadline and the exit
// together, so a git that has already exited can still win. The probe's git
// therefore never exits on its own, which leaves the deadline as the only outcome.
func TestInitInside_ForeignBareLockUnknownOwnerWarnsWithStarvedGitProbe(t *testing.T) {
	r, path := newForeignBareLockedLane(t)
	hangGitWorkTreeProbe(t)

	orig := gitExecTimeout
	gitExecTimeout = time.Nanosecond
	// Register the restore BEFORE newSession: a fatal inside it would otherwise
	// leave the starved deadline in place for the rest of the package run.
	t.Cleanup(func() { gitExecTimeout = orig })
	sess := newSession(t, withDir(path), withEnvironmentSnapshot(),
		withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: r.stateDir}))
	// Restore as soon as construction ends so this session's own Close runs with
	// the real deadline; the cleanup above is idempotent.
	gitExecTimeout = orig

	// The probe really ran and starved: one that answered, or one that never
	// ran, would let the test pass without reproducing #4132.
	if sess.envInfo.IsGitRepo || !sess.envInfo.GitSnapshotFailed {
		t.Fatalf("session-start git probe: IsGitRepo=%v GitSnapshotFailed=%v, want a probe that ran and failed",
			sess.envInfo.IsGitRepo, sess.envInfo.GitSnapshotFailed)
	}
	assertCoOccupyingUnknownOwnerTracked(t, r, sess, path)
}

// TestInitInside_SymlinkSpelledCwdCanonicalizesStoredPathAndLockKey: a session
// launched with its cwd inside a managed worktree via a symlinked spelling of
// that same directory (e.g. macOS's /var -> /private/var) must store and lock
// against the SAME canonical path a canonically-spelled launch would. Two
// spellings of one worktree must not hash to two different keys and escape
// the occupancy lock's mutual exclusion.
func TestInitInside_SymlinkSpelledCwdCanonicalizesStoredPathAndLockKey(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	res, err := r.create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)
	// r.create's own session already holds the lock; free it so the new
	// session below takes a fresh one (isolates this test from the separate
	// foreign/adopt lock-state cases covered above).
	wtGit(t, r.mainRoot, "worktree", "unlock", path)

	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(path, alias); err != nil {
		t.Fatalf("symlink %s -> %s: %v", alias, path, err)
	}
	if resolved, err := filepath.EvalSymlinks(alias); err != nil {
		t.Fatalf("EvalSymlinks(alias): %v", err)
	} else if resolved != path {
		t.Fatalf("test setup: alias resolves to %q, want %q", resolved, path)
	}

	sess := newSession(t, withDir(alias), withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: r.stateDir}))

	if got := sess.Meta().WorktreePath; got != path {
		t.Errorf("Meta().WorktreePath = %q, want canonical %q (symlink-spelled launch cwd escaped canonicalization)", got, path)
	}
	entry := r.porcelainEntry(t, path)
	wantReason := worktree.FormatSessionMarker(sess.id)
	if !entry.Locked || entry.LockReason != wantReason {
		t.Errorf("porcelain entry for %s = locked=%v reason=%q, want locked=true reason=%q (lock key must match git's canonical porcelain entry)", path, entry.Locked, entry.LockReason, wantReason)
	}
}

// outOfReach is a lane that still exists while nothing is at its path.
type outOfReach struct {
	r          *wtRepo
	name, lane string
	restore    func()
}

// useWorktreeDirOnAnotherDisk gives r an absolute worktree_dir on a stand-in for
// a mounted disk, and returns the functions that unmount it and mount it again.
func (r *wtRepo) useWorktreeDirOnAnotherDisk(t *testing.T) (unmount, mount func()) {
	t.Helper()
	disk, err := filepath.EvalSymlinks(packageFixtureTempDir(t, "worktree-disk-*"))
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	dir, away := filepath.Join(disk, "mounted", "worktrees"), filepath.Join(disk, "unmounted")
	r.s.cfg.WorktreeDir = dir
	return func() { mustRename(t, dir, away) }, func() { mustRename(t, away, dir) }
}

func namedRecoveryLane(t *testing.T, r *wtRepo) (string, string) {
	t.Helper()
	return "work", r.createAndLeave(t, "work")
}

func unmountedLane(seed func(*testing.T, *wtRepo) (string, string)) func(*testing.T) outOfReach {
	return func(t *testing.T) outOfReach {
		r := newWorktreeRepo(t)
		unmount, mount := r.useWorktreeDirOnAnotherDisk(t)
		name, lane := seed(t, r)
		r.writeUntracked(t, lane)
		unmount()
		return outOfReach{r, name, lane, mount}
	}
}

// laneInMovedState has a record that names the lane in the state directory's
// former place.
func laneInMovedState(t *testing.T) outOfReach {
	r := newWorktreeRepo(t)
	stateRoot, projectID := r.useStandardStateLayout(t)
	lane := r.createAndLeave(t, "work")
	r.writeUntracked(t, lane)
	movedRoot := filepath.Join(filepath.Dir(stateRoot), "moved", "evener")
	use := func(root string) {
		r.stateDir = filepath.Join(root, "projects", projectID)
		r.s.stateDir, r.s.cfg.StateDir, r.s.delegateController.stateDir = r.stateDir, r.stateDir, r.stateDir
	}
	mustRename(t, stateRoot, movedRoot)
	use(movedRoot)
	return outOfReach{r, "work", lane, func() {
		mustRename(t, movedRoot, stateRoot)
		use(stateRoot)
	}}
}

// REAL git: a lane on a disk that is not mounted, or in a state directory that
// moved, still has its uncommitted work. Taking it for deleted would drop git's
// entry for it, and with that its index and HEAD.
func TestALaneOutOfReachIsNotDeleted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	remove := func(t *testing.T, o outOfReach) {
		if _, err := o.r.s.worktreeRemove(ctx, o.name, true, false, true); err == nil {
			t.Error("remove took the lane without force_dirty")
		}
	}
	prune := func(t *testing.T, o outOfReach) {
		res, err := o.r.s.worktreeRuntime().Sweep(ctx, 0, o.r.s.worktree.Seams.BeforeStrandedMarkerRelease)
		if err != nil {
			t.Fatalf("prune: %v", err)
		}
		if len(res.Removed) != 0 || !slices.ContainsFunc(res.Skipped, func(e WorktreeSweepEntry) bool { return e.Name == o.name }) {
			t.Errorf("prune removed %+v and skipped %+v, want %s skipped", res.Removed, res.Skipped, o.name)
		}
		if res.RegistryPruned || res.RegistrySkipReason == "" {
			t.Errorf("prune ran its registry step (reason %q)", res.RegistrySkipReason)
		}
	}
	dispose := func(keepBranch bool) func(*testing.T, outOfReach) {
		return func(t *testing.T, o outOfReach) {
			if _, err := o.r.s.worktreeDispose(ctx, o.name, worktree.DisposeOptions{Force: true, KeepBranch: keepBranch}); err == nil {
				t.Error("dispose took the lane without force_dirty")
			}
			if o.r.stableDisposalClosurePresent(t, o.name) {
				t.Error("the delegate can no longer be resumed")
			}
		}
	}
	for name, tc := range map[string]struct {
		seed func(*testing.T) outOfReach
		op   func(*testing.T, outOfReach)
	}{
		"remove, unmounted":              {unmountedLane(namedRecoveryLane), remove},
		"remove, moved":                  {laneInMovedState, remove},
		"prune, unmounted":               {unmountedLane(namedRecoveryLane), prune},
		"prune, moved":                   {laneInMovedState, prune},
		"dispose, unmounted":             {unmountedLane(seedDelegateLane), dispose(false)},
		"dispose keep_branch, unmounted": {unmountedLane(seedDelegateLane), dispose(true)},
		"sweep, unmounted": {unmountedLane(seedAgedForeignLane), func(_ *testing.T, o outOfReach) {
			o.r.s.worktreeRuntime().RunLaneResidueSweep(ctx, o.r.s.residueSweepPolicy(), o.r.s.worktree.Seams.BeforeStrandedMarkerRelease)
		}},
		// Someone ran git's own prune while the disk was away.
		"sweep, unregistered": {unmountedLane(seedAgedForeignLane), func(t *testing.T, o outOfReach) {
			entry := filepath.Join(o.r.mainRoot, ".git", "worktrees", o.name)
			aside := filepath.Join(o.r.mainRoot, "aside")
			mustRename(t, entry, aside)
			o.r.s.worktreeRuntime().RunLaneResidueSweep(ctx, o.r.s.residueSweepPolicy(), o.r.s.worktree.Seams.BeforeStrandedMarkerRelease)
			mustRename(t, aside, entry)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			o := tc.seed(t)
			tc.op(t, o)
			o.restore()

			if status := wtGit(t, o.lane, "status", "--porcelain"); status != "?? untracked\n" {
				t.Errorf("status of the lane = %q, want only its untracked file", status)
			}
			if o.r.porcelainEntry(t, o.lane).Prunable {
				t.Error("git no longer finds the lane")
			}
			if _, err := worktree.ReadSidecar(o.r.metaDir(t, o.r.canonicalMain(t)), o.name); err != nil {
				t.Errorf("the lane's record: %v", err)
			}
			if !o.r.branchExists(t, o.name) {
				t.Error("the lane's branch is gone")
			}
		})
	}
}

// REAL git: force_dirty is consent to lose the uncommitted work of a lane nobody
// can look into, for one that is not coming back.
func TestForceDirtyTakesALaneOutOfReach(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, tc := range map[string]struct {
		seed func(*testing.T, *wtRepo) (string, string)
		op   func(o outOfReach) error
	}{
		"remove": {
			namedRecoveryLane,
			func(o outOfReach) error {
				_, err := o.r.s.worktreeRemove(ctx, o.name, false, true, true)
				return err
			},
		},
		"dispose": {
			seedDelegateLane,
			func(o outOfReach) error {
				_, err := o.r.s.worktreeDispose(ctx, o.name, worktree.DisposeOptions{ForceDirty: true})
				return err
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			o := unmountedLane(tc.seed)(t)
			if err := tc.op(o); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if o.r.branchExists(t, o.name) {
				t.Error("the branch is still there")
			}
			if _, err := worktree.ReadSidecar(o.r.metaDir(t, o.r.canonicalMain(t)), o.name); !os.IsNotExist(err) {
				t.Errorf("record read err = %v, want none", err)
			}
		})
	}
}

// REAL git: a create would put the missing directory back, on the disk under
// the mount point, and every lane that belongs there would look deleted.
func TestCreateDoesNotReplaceAWorktreeDirThatIsOutOfReach(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newWorktreeRepo(t)
	unmount, mount := r.useWorktreeDirOnAnotherDisk(t)
	r.createAndLeave(t, "work")
	unmount()
	if _, err := r.s.worktreeRuntime().Create(ctx, "next", ""); err == nil {
		t.Fatal("create went ahead without the directory of the recorded worktrees")
	}
	if r.branchExists(t, "next") {
		t.Error("the refused create left its branch")
	}
	mount()
	r.createAndLeave(t, "next")
}

// REAL git: git clean in the main checkout deletes a worktree_dir inside it with
// every lane. No disk is missing then, so the lanes are deleted ones.
func TestLanesDeletedWithTheirDirectoryInTheCheckoutCanGo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newWorktreeRepo(t)
	r.s.cfg.WorktreeDir = filepath.Join(".evener", "worktrees")
	r.createAndLeave(t, "removed")
	r.createAndLeave(t, "pruned")
	r.ageBeyondGrace(t, "pruned")
	disposed, _, _ := r.seedStableIsolationLane(t)
	wtGit(t, r.mainRoot, "clean", "-ffdx")
	if worktree.DirectoryExists(filepath.Join(r.mainRoot, ".evener")) {
		t.Fatal("git clean left the directory of the worktrees")
	}

	if _, err := r.s.worktreeRemove(ctx, "removed", false, false, true); err != nil {
		t.Errorf("remove: %v", err)
	}
	if _, err := r.s.worktreeDispose(ctx, disposed, worktree.DisposeOptions{}); err != nil {
		t.Errorf("dispose: %v", err)
	}
	// The first run drops git's entry, the next what is left without one.
	for range 2 {
		if res, err := r.s.worktreeRuntime().Sweep(ctx, 0, r.s.worktree.Seams.BeforeStrandedMarkerRelease); err != nil || !res.RegistryPruned {
			t.Errorf("prune = %+v, %v, want its registry step done", res, err)
		}
	}
	for _, name := range []string{"removed", "pruned", disposed} {
		if r.branchExists(t, name) {
			t.Errorf("the branch %s is still there", name)
		}
		if _, err := worktree.ReadSidecar(r.metaDir(t, r.canonicalMain(t)), name); !os.IsNotExist(err) {
			t.Errorf("record of %s: read err = %v, want none", name, err)
		}
	}
	if list := wtGit(t, r.mainRoot, "worktree", "list", "--porcelain"); len(worktree.ParsePorcelain(list)) != 1 {
		t.Errorf("git still lists\n%s", list)
	}
}

// checkouts are the git checkout arguments that leave a lane on its own branch,
// on none, and on another one.
var checkouts = map[string][]string{
	"own branch":     nil,
	"detached HEAD":  {"--detach"},
	"another branch": {"-b", "another"},
}

// laneMovedWithState is a lane in a state directory that moved, after git
// worktree repair told git where the lane is now.
func laneMovedWithState(t *testing.T, checkout []string) (r *wtRepo, name, lane string) {
	t.Helper()
	o := laneInMovedState(t)
	rel, err := filepath.Rel(filepath.Dir(filepath.Dir(o.lane)), o.lane)
	if err != nil {
		t.Fatalf("Rel: %v", err)
	}
	lane = filepath.Join(filepath.Dir(filepath.Dir(o.r.stateDir)), "worktrees", rel)
	wtGit(t, o.r.mainRoot, "worktree", "repair", lane)
	wtGit(t, lane, append([]string{"checkout"}, checkout...)...)
	o.r.porcelainEntry(t, lane)
	return o.r, o.name, lane
}

// REAL git: a lane that moved along with the directory lanes are created in is
// still its record's.
func TestALaneThatMovedWithItsDirectoryIsStillManaged(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, op := range map[string]func(t *testing.T, r *wtRepo, name, lane string){
		"list": func(t *testing.T, r *wtRepo, name, lane string) {
			res, err := r.s.worktreeRuntime().List(ctx)
			if err != nil || len(res.Entries) != 1 || res.Entries[0].Name != name || res.Entries[0].Path != lane {
				t.Errorf("list = %+v, %v, want %s at %s", res, err, name, lane)
			}
		},
		"remove": func(t *testing.T, r *wtRepo, name, lane string) {
			if _, err := r.s.worktreeRemove(ctx, name, false, false, true); err == nil {
				t.Error("remove took uncommitted work without force_dirty")
			}
			if _, err := r.s.worktreeRemove(ctx, name, false, true, true); err != nil {
				t.Fatalf("remove: %v", err)
			}
			if _, err := os.Lstat(lane); !os.IsNotExist(err) {
				t.Errorf("remove left %s: %v", lane, err)
			}
		},
		"sweep": func(t *testing.T, r *wtRepo, name, lane string) {
			if err := os.Remove(filepath.Join(lane, "untracked")); err != nil {
				t.Fatalf("remove: %v", err)
			}
			if _, err := r.s.worktreeRuntime().Sweep(ctx, 0, r.s.worktree.Seams.BeforeStrandedMarkerRelease); err != nil {
				t.Fatalf("sweep: %v", err)
			}
			if _, err := os.Lstat(lane); !os.IsNotExist(err) {
				t.Errorf("sweep left %s: %v", lane, err)
			}
			if r.branchExists(t, name) {
				t.Error("sweep left the branch")
			}
		},
		"switch, then close": func(t *testing.T, r *wtRepo, name, lane string) {
			if _, err := r.s.worktreeRuntime().SwitchByName(ctx, name); err != nil {
				t.Fatalf("switch: %v", err)
			}
			if _, locked, _ := r.laneLocked(t, lane); !locked {
				t.Error("the lane is not locked while the session is in it")
			}
			r.s.Close()
			if _, locked, reason := r.laneLocked(t, lane); locked {
				t.Errorf("the lane is still locked after close: %s", reason)
			}
		},
		"launch": func(t *testing.T, r *wtRepo, _, lane string) {
			r.launchIn(t, lane)
			if _, locked, _ := r.laneLocked(t, lane); !locked {
				t.Error("the lane is not locked while a session launched in it is open")
			}
		},
	} {
		for checkedOut, checkout := range checkouts {
			t.Run(name+", "+checkedOut, func(t *testing.T) {
				t.Parallel()
				r, name, lane := laneMovedWithState(t, checkout)
				op(t, r, name, lane)
			})
		}
	}
}

// REAL git: a lane somebody moved out of the directory lanes are created in is
// theirs to deal with. Nothing reports it as gone.
func TestALaneMovedElsewhereIsKept(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, tc := range map[string]struct {
		seed func(*testing.T, *wtRepo) (name, path string)
		op   func(r *wtRepo, name string) error
	}{
		"remove": {namedRecoveryLane, func(r *wtRepo, name string) error {
			_, err := r.s.worktreeRemove(ctx, name, true, true, true)
			return err
		}},
		"switch": {namedRecoveryLane, func(r *wtRepo, name string) error {
			_, err := r.s.worktreeRuntime().SwitchByName(ctx, name)
			return err
		}},
		"dispose": {seedUnlockedDelegateLane, func(r *wtRepo, id string) error {
			_, err := r.s.worktreeDispose(ctx, id, worktree.DisposeOptions{Force: true, ForceDirty: true})
			return err
		}},
		"sweep": {namedRecoveryLane, func(r *wtRepo, _ string) error {
			res, err := r.s.worktreeRuntime().Sweep(ctx, 0, r.s.worktree.Seams.BeforeStrandedMarkerRelease)
			if err == nil && len(res.Skipped) == 1 {
				err = errors.New(res.Skipped[0].Reason)
			}
			return err
		}},
	} {
		for checkedOut, checkout := range checkouts {
			t.Run(name+", "+checkedOut, func(t *testing.T) {
				t.Parallel()
				r := newWorktreeRepo(t)
				name, lane := tc.seed(t, r)
				wtGit(t, lane, append([]string{"checkout"}, checkout...)...)
				r.writeUntracked(t, lane)
				r.ageBeyondGrace(t, name)
				elsewhere := filepath.Join(filepath.Dir(r.stateDir), filepath.Base(r.stateDir)+"-elsewhere")
				wtGit(t, r.mainRoot, "worktree", "move", lane, elsewhere)
				t.Cleanup(func() { _ = os.RemoveAll(elsewhere) })

				if err := tc.op(r, name); err == nil {
					t.Error("no error, though the worktree is still on disk")
				}
				r.porcelainEntry(t, elsewhere)
				if _, err := os.Lstat(filepath.Join(elsewhere, "untracked")); err != nil {
					t.Errorf("uncommitted work: %v", err)
				}
				if sc, err := worktree.ReadSidecar(r.metaDir(t, r.mainRoot), name); err != nil || sc.WorktreeRemoved {
					t.Errorf("record = %+v, %v, want it as it was", sc, err)
				}
				if !r.branchExists(t, name) {
					t.Error("the branch is gone")
				}
			})
		}
	}
}

// REAL git: a worktree somebody added is not a lane that moved because its
// directory has the lane's name. The record of a deleted lane can still go.
func TestAWorktreeNamedLikeADeletedLaneIsNotThatLane(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	lane := r.createAndLeave(t, "work")
	elsewhere, err := filepath.EvalSymlinks(packageFixtureTempDir(t, "worktree-elsewhere-*"))
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	elsewhere = filepath.Join(elsewhere, "work")
	wtGit(t, r.mainRoot, "worktree", "add", "-b", "another", elsewhere)
	if err := os.RemoveAll(lane); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}
	wtGit(t, r.mainRoot, "worktree", "prune")

	if _, err := r.s.worktreeRemove(context.Background(), "work", false, false, true); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if r.branchExists(t, "work") {
		t.Error("the deleted lane's branch is still there")
	}
	r.porcelainEntry(t, elsewhere)
}

// REAL git: a lane's record names the main checkout it was made from. After that
// moved, and git worktree repair told git, the lane itself leads to the new place,
// so its delegate can still run in it and close gives it back.
func TestADelegateLaneIsLockedAfterTheMainCheckoutMoved(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lane, _ := r.seedStableIsolationLane(t)
	r.writeUntracked(t, lane)
	wtGit(t, r.mainRoot, "worktree", "unlock", lane)
	moved := filepath.Join(packageFixtureTempDir(t, "worktree-moved-*"), "checkout")
	mustRename(t, r.mainRoot, moved)
	r.mainRoot = moved
	wtGit(t, moved, "worktree", "repair")
	local := r.s.currentEnv().(*execenv.LocalExecutionEnvironment).WithWorkingDirectory(moved)
	if err := r.s.swapEnvAndRefresh(local, func() {}); err != nil {
		t.Fatalf("swap env: %v", err)
	}

	if err := r.s.worktreeRuntime().ReviveRevalidateDelegateLane(local, worktree.IsolationLane{DelegateID: id, Path: lane, MarkerSessionID: r.s.id}); err != nil {
		t.Fatalf("revive: %v", err)
	}
	if entry := r.porcelainEntry(t, lane); entry.LockReason != worktree.FormatDelegateMarker(id, r.s.id) {
		t.Errorf("entry = %+v, want the delegate's lock", entry)
	}
	r.s.disposeDelegateLanesAtClose(context.Background())
	if registered, locked, reason := r.laneLocked(t, lane); !registered || locked {
		t.Errorf("after close registered=%t locked=%t (%s), want the lane kept and unlocked", registered, locked, reason)
	}
}

// laneCommandIs reports whether args is the git command listTree issues against
// lanePath, i.e. `git -C <lane> <verb> ...`.
func laneCommandIs(args []string, lanePath, verb string) bool {
	return len(args) >= 3 && args[0] == "-C" && filepath.Clean(args[1]) == filepath.Clean(lanePath) && args[2] == verb
}

// These are REAL-git integration tests for the stranded-lane defect: a managed
// lane that still carries THIS session's own occupancy marker while the session
// occupies a different lane. That residue is what a process death inside a lane
// (followed by a resume that did not re-enter it) leaves behind, and the
// session's own marker is the one thing on the lane nobody else may release.
//
// They build on the wtRepo harness from session_tools_worktree_create_test.go.

func (r *wtRepo) strandOwnMarker(t *testing.T) (strandedPath string, current map[string]any) {
	t.Helper()
	first, err := r.create(t, map[string]any{"name": "stranded"})
	if err != nil {
		t.Fatalf("create stranded lane: %v", err)
	}
	strandedPath = first["path"].(string)
	current, err = r.create(t, map[string]any{"name": "current"})
	if err != nil {
		t.Fatalf("create current lane: %v", err)
	}
	// create-away released the first lane, so re-lock it with this session's
	// marker to stand in for the residue a dead incarnation left behind.
	wtGit(t, r.mainRoot, "worktree", "lock", "--reason", worktree.FormatSessionMarker(r.s.id), strandedPath)
	return strandedPath, current
}

// TestWorktreeSweep_ReclaimsStrandedOwnMarker pins the fix for the stranded
// lane: prune skips a lane locked with ANY marker (the occupancy rule), so a
// lane carrying the pruning session's own stale marker could never be reclaimed
// by prune at all — the documented recovery (`git worktree unlock`, then prune)
// could not be run through the tool. A lane the session does NOT occupy but
// still marks as its own is crash residue, which `remove` and `switch` already
// treat as unlocked-for-us (spec §5); prune must agree.
//
// The session's own CURRENT lane must stay protected: prune must not unlock or
// collect the lane the session is standing in.
func TestWorktreeSweep_ReclaimsStrandedOwnMarker(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	strandedPath, current := r.strandOwnMarker(t)
	currentPath := current["path"].(string)
	if _, locked, _ := r.laneLocked(t, strandedPath); !locked {
		t.Fatal("stranded lane not locked by the test setup")
	}

	out, err := r.sweepOp(t)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}

	if e := findSweepEntry(t, sweepEntries(t, out, "skipped"), "stranded"); e != nil {
		t.Errorf("stranded lane skipped by prune with reason %v; its own-session marker must not block reclamation", e["reason"])
	}
	if findSweepEntry(t, sweepEntries(t, out, "removed"), "stranded") == nil {
		t.Fatalf("stranded lane not reclaimed by prune: %+v", out)
	}
	if _, locked, reason := r.laneLocked(t, strandedPath); locked {
		t.Errorf("stranded lane still locked after prune: %q", reason)
	}
	if _, statErr := os.Stat(strandedPath); !os.IsNotExist(statErr) {
		t.Errorf("stranded lane worktree survived prune: err=%v", statErr)
	}

	// The lane the session actually occupies is not residue: prune protects the
	// current session's occupancy (spec §5 prune sweep 1).
	if _, locked, reason := r.laneLocked(t, currentPath); !locked {
		t.Errorf("prune released the session's own current-lane marker (%q)", reason)
	}
	if _, statErr := os.Stat(currentPath); statErr != nil {
		t.Errorf("prune removed the lane the session occupies: %v", statErr)
	}
}

// TestWorktreeSweep_StrandedOwnMarkerOnASkippedLaneKeepsItsLock is the safety
// half of the fix, and the reason the release is not done during evaluation: a
// lane the pass then SKIPS must keep its lock. Letting eligibility treat the
// marker as absent and unlocking eagerly would leave a lane this session's own
// live work is rooted in unlocked, and another session's prune cannot see that
// work — the lock is the only thing stopping it from removing the lane.
//
// Both skip rungs that could strand a live lane are covered: the dirty-lane
// rung (unverifiable-by-anyone would be a different story; a dirty lane is
// simply not collectible) and the live-work rung.
func TestWorktreeSweep_StrandedOwnMarkerOnASkippedLaneKeepsItsLock(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, r *wtRepo, lanePath string)
	}{
		{
			name: "dirty lane",
			prepare: func(t *testing.T, r *wtRepo, lanePath string) {
				if err := os.WriteFile(filepath.Join(lanePath, "uncommitted.txt"), []byte("wip\n"), 0o644); err != nil {
					t.Fatalf("dirty the lane: %v", err)
				}
			},
		},
		{
			name: "live work under it",
			prepare: func(t *testing.T, r *wtRepo, lanePath string) {
				r.s.worktree.Seams.LiveWorkStub = func(string) []string { return []string{"live-real"} }
				t.Cleanup(func() { r.s.worktree.Seams.LiveWorkStub = nil })
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			strandedPath, _ := r.strandOwnMarker(t)
			tc.prepare(t, r, strandedPath)

			out, err := r.sweepOp(t)
			if err != nil {
				t.Fatalf("prune: %v", err)
			}
			skipped := findSweepEntry(t, sweepEntries(t, out, "skipped"), "stranded")
			if skipped == nil {
				t.Fatalf("stranded lane was not skipped: %+v", out)
			}
			if _, locked, _ := r.laneLocked(t, strandedPath); !locked {
				t.Errorf("prune released the marker of a lane it skipped (%v); the next foreign prune could remove it", skipped["reason"])
			}
			if _, statErr := os.Stat(strandedPath); statErr != nil {
				t.Errorf("stranded lane worktree removed despite being skipped: %v", statErr)
			}
		})
	}
}

// TestWorktreeSweep_LeavesAnotherSessionsMarkerAlone pins the bound on the
// fix: only the pruning session's OWN marker is residue it may clear. Another
// session's marker is not the sweeper's to release, dead or alive, so prune
// must still skip it (spec §5: occupancy protects other sessions with no
// liveness guess).
func TestWorktreeSweep_LeavesAnotherSessionsMarkerAlone(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	first, err := r.create(t, map[string]any{"name": "other"})
	if err != nil {
		t.Fatalf("create other lane: %v", err)
	}
	otherPath := first["path"].(string)
	if _, err := r.create(t, map[string]any{"name": "keep"}); err != nil {
		t.Fatalf("create keep lane: %v", err)
	}
	// create-away released the first lane, so re-lock it with a DIFFERENT
	// session's marker while this session occupies the second lane.
	wtGit(t, r.mainRoot, "worktree", "lock", "--reason", worktree.FormatSessionMarker("some_other_session"), otherPath)

	out, err := r.sweepOp(t)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	e := findSweepEntry(t, sweepEntries(t, out, "skipped"), "other")
	if e == nil {
		t.Fatalf("another session's lane was not skipped by prune: %+v", out)
	}
	if _, locked, _ := r.laneLocked(t, otherPath); !locked {
		t.Error("prune released another session's marker")
	}
}

// TestLaneResidueSweep_LeavesOwnMarkerAlone: the automatic residue sweep never
// reclaims this session's own marker (only the model-facing prune does), so a
// lane locked with it is left exactly as it was. That is what keeps the sweep out
// of the lock-then-record window of a create/switch: the session locks its target
// with its own marker before recording that lane as current, and the only
// operation that releases that marker is a prune the session itself runs (a tool
// call, serialized against its own create/switch), never the timer pass.
func TestLaneResidueSweep_LeavesOwnMarkerAlone(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	strandedPath, current := r.strandOwnMarker(t)
	currentPath := current["path"].(string)

	r.s.worktreeRuntime().RunLaneResidueSweep(context.Background(), r.s.residueSweepPolicy(), r.s.worktree.Seams.BeforeStrandedMarkerRelease)

	if _, locked, reason := r.laneLocked(t, strandedPath); !locked {
		t.Errorf("the residue sweep released a plain session lane's own marker (%q); it must stay delegate-only", reason)
	}
	if _, locked, reason := r.laneLocked(t, currentPath); !locked {
		t.Errorf("the residue sweep released the session's own current-lane marker (%q)", reason)
	}
}

// TestWorktreeSweep_FailedCollectionKeepsTheStrandedMarker: the stranded marker
// is released to make way for a collection. When that collection then FAILS with
// the worktree still in place, the marker has to go back: prune reports the lane
// it could not collect, and an unlocked lane is one another session's prune may
// remove without ever seeing this session's live work under it.
//
// The failure is injected at `git worktree remove`, which is exactly the
// transient refusal the release has to survive.
func TestWorktreeSweep_FailedCollectionKeepsTheStrandedMarker(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	strandedPath, _ := r.strandOwnMarker(t)

	withWorktreeGitRunner(t, r.s, func(_ context.Context, inner worktree.GitRunner, args []string) (string, error, bool) {
		if len(args) >= 4 && args[0] == "worktree" && args[1] == "remove" &&
			filepath.Clean(args[len(args)-1]) == filepath.Clean(strandedPath) {
			return "", errors.New("injected transient remove failure"), true
		}
		return "", nil, false
	})

	out, err := r.sweepOp(t)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if findSweepEntry(t, sweepEntries(t, out, "skipped"), "stranded") == nil {
		t.Fatalf("prune did not report the lane it could not remove as skipped: %+v", out)
	}
	if _, statErr := os.Stat(strandedPath); statErr != nil {
		t.Fatalf("the lane should still exist after a refused remove: %v", statErr)
	}
	_, locked, reason := r.laneLocked(t, strandedPath)
	if !locked {
		t.Error("a failed collection left the lane unlocked; another session's prune could remove it")
	} else if want := worktree.FormatSessionMarker(r.s.id); reason != want {
		t.Errorf("lane lock reason = %q, want this session's own marker back (%q)", reason, want)
	}
}

// TestWorktreeSweep_AbandonsTheReleaseWhenTheMarkerChanged: the residue verdict
// comes from one `worktree list` snapshot taken at the top of the pass, and the
// lane can change hands before its turn — the documented manual `git worktree
// unlock` recovery, or a second process on the same session id, releases the
// marker and another session takes the lane. Releasing on the snapshot's word
// would then unlock THAT session's marker and hand its lane to removal.
//
// The window is recreated at the lane's own disposability check (after the
// snapshot, before the release): the marker is released and another session
// locks the lane there.
func TestWorktreeSweep_AbandonsTheReleaseWhenTheMarkerChanged(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	strandedPath, _ := r.strandOwnMarker(t)
	foreign := worktree.FormatSessionMarker("another_session")

	var swapped sync.Once
	withWorktreeGitRunner(t, r.s, func(_ context.Context, inner worktree.GitRunner, args []string) (string, error, bool) {
		if laneCommandIs(args, strandedPath, "status") {
			swapped.Do(func() {
				_, _ = inner("worktree", "unlock", strandedPath)
				_, _ = inner("worktree", "lock", "--reason", foreign, strandedPath)
			})
		}
		return "", nil, false
	})

	out, err := r.sweepOp(t)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if e := findSweepEntry(t, sweepEntries(t, out, "removed"), "stranded"); e != nil {
		t.Fatalf("prune collected a lane another session had taken: %+v", e)
	}
	if _, statErr := os.Stat(strandedPath); statErr != nil {
		t.Fatalf("the lane was removed despite the foreign marker: %v", statErr)
	}
	_, locked, reason := r.laneLocked(t, strandedPath)
	if !locked || reason != foreign {
		t.Errorf("lane lock = locked=%v reason=%q, want the other session's marker untouched (%q)", locked, reason, foreign)
	}
}

// TestWorktreeSweep_NeverReleasesAMarkerThatChangedAfterItWasConfirmed: the fresh
// listing that confirms the marker is this session's and the release that follows
// are separate steps, so another process can release the marker and a second
// session lock the lane in between. The release must act on the marker it
// actually removes, never unlocking the second session's lock and handing its
// lane to removal.
func TestWorktreeSweep_NeverReleasesAMarkerThatChangedAfterItWasConfirmed(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	strandedPath, _ := r.strandOwnMarker(t)
	foreign := worktree.FormatSessionMarker("another_session")

	r.s.worktree.Seams.BeforeStrandedMarkerRelease = func(lanePath string) {
		wtGit(t, r.mainRoot, "worktree", "unlock", lanePath)
		wtGit(t, r.mainRoot, "worktree", "lock", "--reason", foreign, lanePath)
	}

	out, err := r.sweepOp(t)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if e := findSweepEntry(t, sweepEntries(t, out, "removed"), "stranded"); e != nil {
		t.Fatalf("prune collected a lane another session had taken: %+v", e)
	}
	if _, statErr := os.Stat(strandedPath); statErr != nil {
		t.Fatalf("the lane was removed despite the foreign marker: %v", statErr)
	}
	_, locked, reason := r.laneLocked(t, strandedPath)
	if !locked || reason != foreign {
		t.Errorf("lane lock = locked=%v reason=%q, want the other session's marker untouched (%q)", locked, reason, foreign)
	}
}

// TestLaneResidueSweep_LeavesAnAgedDelegateLaneCarryingOwnMarkerAlone: a session
// that has locked an aged delegate lane with its own marker, and has not yet
// recorded the lane as current, holds the lane. The automatic residue sweep
// (which does include delegate lanes) must not read that marker as stranded.
func TestLaneResidueSweep_LeavesAnAgedDelegateLaneCarryingOwnMarkerAlone(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	_, path := seedAgedForeignLane(t, r)
	own := worktree.FormatSessionMarker(r.s.id)
	wtGit(t, r.mainRoot, "worktree", "lock", "--reason", own, path)

	r.s.worktreeRuntime().RunLaneResidueSweep(context.Background(), r.s.residueSweepPolicy(), r.s.worktree.Seams.BeforeStrandedMarkerRelease)

	if !r.lanePresent(path) {
		t.Fatal("the residue sweep collected a delegate lane the session had locked with its own marker")
	}
	if _, locked, reason := r.laneLocked(t, path); !locked || reason != own {
		t.Errorf("lane lock = locked=%v reason=%q, want the session's marker kept (%q)", locked, reason, own)
	}
}

// TestWorktreeSweep_RestoresTheMarkerWhenGitIsUnreachableAfterTheFailure: a
// collection can fail because the prune request was cancelled, and every git
// query the request's runner issues after that fails the same way. The marker
// must still go back, or the surviving lane is left open to another session's
// prune.
func TestWorktreeSweep_RestoresTheMarkerWhenGitIsUnreachableAfterTheFailure(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	strandedPath, _ := r.strandOwnMarker(t)

	var cancelled atomic.Bool
	withWorktreeGitRunner(t, r.s, func(_ context.Context, inner worktree.GitRunner, args []string) (string, error, bool) {
		if cancelled.Load() {
			return "", context.Canceled, true
		}
		if len(args) >= 4 && args[0] == "worktree" && args[1] == "remove" &&
			filepath.Clean(args[len(args)-1]) == filepath.Clean(strandedPath) {
			cancelled.Store(true)
			return "", context.Canceled, true
		}
		return "", nil, false
	})

	if _, err := r.sweepOp(t); err == nil {
		t.Fatal("prune reported success despite the injected cancellation")
	}
	_, locked, reason := r.laneLocked(t, strandedPath)
	if want := worktree.FormatSessionMarker(r.s.id); !locked || reason != want {
		t.Errorf("lane lock = locked=%v reason=%q, want this session's own marker back (%q)", locked, reason, want)
	}
}

// strandedLaneFixture makes a lane locked with this session's own marker while
// the session stands in another lane, and returns the lane and its registry
// entry name.
func strandedLaneFixture(t *testing.T) (r *wtRepo, lane, entry string) {
	t.Helper()
	r = newWorktreeRepo(t)
	first, err := r.create(t, map[string]any{"name": "stranded"})
	if err != nil {
		t.Fatalf("create stranded lane: %v", err)
	}
	lane = first["path"].(string)
	if _, err := r.create(t, map[string]any{"name": "current"}); err != nil {
		t.Fatalf("create current lane: %v", err)
	}
	wtGit(t, r.mainRoot, "worktree", "lock", "--reason", worktree.FormatSessionMarker(r.s.id), lane)
	pointer, err := identifier.ReadGitPointerFile(filepath.Join(lane, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	gitdir, _ := identifier.ParseGitdirPointer(string(pointer))
	return r, lane, filepath.Base(gitdir)
}

// replaceRegistryWithLink replaces the registry with a link to a copy of it and
// returns the copy. Each copied entry names the real common dir, so git keeps
// working through the link.
func replaceRegistryWithLink(t *testing.T, mainRoot string) string {
	t.Helper()
	registry := filepath.Join(mainRoot, ".git", "worktrees")
	elsewhere := filepath.Join(t.TempDir(), "worktrees")
	if err := os.CopyFS(elsewhere, os.DirFS(registry)); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(elsewhere)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if err := os.WriteFile(filepath.Join(elsewhere, e.Name(), "commondir"), []byte(filepath.Join(mainRoot, ".git")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Rename(registry, registry+"-real"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, registry); err != nil {
		t.Fatal(err)
	}
	return elsewhere
}

func requireLockUntouched(t *testing.T, lockFile, marker string) {
	t.Helper()
	got, err := os.ReadFile(lockFile)
	if err != nil || string(got) != marker+"\n" {
		t.Fatalf("a lock behind the link was edited: %q, %v", got, err)
	}
}

// A lock edit stays in the registry entry it started on.
func TestWorktreeLockEditStaysInTheRegistryEntryItOpened(t *testing.T) {
	t.Parallel()
	r, lane, entry := strandedLaneFixture(t)
	_, control, done, err := r.s.worktreeRuntime().ControlRun(context.Background(), r.mainRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	var elsewhere string
	r.s.worktree.Seams.BeforeStrandedMarkerRelease = func(string) { elsewhere = replaceRegistryWithLink(t, r.mainRoot) }

	if _, err := r.s.worktreeRuntime().ReleaseStrandedOwnMarker(control, lane, r.s.worktree.Seams.BeforeStrandedMarkerRelease); err != nil {
		t.Logf("release refused: %v", err)
	}
	requireLockUntouched(t, filepath.Join(elsewhere, entry, "locked"), worktree.FormatSessionMarker(r.s.id))
}

// Prune refuses to edit a lock through a registry that is a link, and leaves
// the lock behind it in place.
func TestWorktreeSweepRefusesALinkedRegistry(t *testing.T) {
	t.Parallel()
	r, lane, entry := strandedLaneFixture(t)
	elsewhere := replaceRegistryWithLink(t, r.mainRoot)

	out, err := r.sweepOp(t)
	if err == nil && findSweepEntry(t, sweepEntries(t, out, "removed"), "stranded") != nil {
		t.Error("prune collected a lane through a linked registry")
	}
	requireLockUntouched(t, filepath.Join(elsewhere, entry, "locked"), worktree.FormatSessionMarker(r.s.id))
	if _, statErr := os.Stat(lane); statErr != nil {
		t.Errorf("the lane was removed: %v", statErr)
	}
}

// A lane lock transfer stays in the registry entry it started on.
func TestWorktreeLaneTransferStaysInTheRegistryEntryItOpened(t *testing.T) {
	r := newWorktreeRepo(t)
	lane := filepath.Join(t.TempDir(), "adopted-lane")
	wtGit(t, r.mainRoot, "worktree", "add", "-q", lane, "-b", "adopted-lane")
	if err := r.s.enterWorktree(lane, true); err != nil {
		t.Fatalf("enter the lane: %v", err)
	}
	oldMarker := worktree.FormatSessionMarker(r.s.ID())
	wtGit(t, r.mainRoot, "worktree", "lock", "--reason", oldMarker, lane)
	var elsewhere string
	installWorktreeSeams(t, r.s, worktreeTestSeams{
		beforeLaneLockRewrite: func(string) { elsewhere = replaceRegistryWithLink(t, r.mainRoot) },
	})
	newID, err := identifier.NewSessionID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.TransferWorktreeLaneTo(newID); err != nil {
		t.Logf("transfer refused: %v", err)
	}
	requireLockUntouched(t, filepath.Join(elsewhere, "adopted-lane", "locked"), oldMarker)
}
