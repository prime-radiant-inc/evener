package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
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

func resumedLaneMeta(sr *scriptedLaneRepo, id, lane string) schema.SessionMeta {
	return schema.SessionMeta{ID: id, ProfileID: "openai", Model: "gpt-5.2", ProjectDir: sr.mainRoot, WorktreePath: lane, WorktreeManaged: true, WorktreeRestoreRoot: sr.mainRoot}
}

func restoreLaneOnDir(t *testing.T, sr *scriptedLaneRepo, meta schema.SessionMeta, dir string, explicit bool) *Session {
	t.Helper()
	cfg := sr.restoreConfig()
	cfg.ExplicitWorkingDir = explicit
	sess, err := sr.restoreSessionOn(execenv.NewLocalExecutionEnvironment(dir), meta, cfg)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	return sess
}

func TestResumeWorktreeReentry_ExplicitDirPrecedence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, id, foreign string }{
		{"wins and keeps lane", "01RESUMEEXPLICITDIRKEEP0001", ""},
		{"foreign lock keeps persisted target", "01RESUMEEXTDFOREIGNLOCK001", "evener:someone-else-session"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sr := newScriptedLaneRepo(t)
			path := sr.addManagedLane(t, "lane")
			if tc.foreign != "" {
				sr.setLaneLock(t, path, tc.foreign)
			}
			chosenDir := scriptedCanonicalDir(t, t.TempDir())
			sess := restoreLaneOnDir(t, sr, resumedLaneMeta(sr, tc.id, path), chosenDir, true)
			if got := sess.currentEnv().WorkingDirectory(); got != chosenDir {
				t.Fatalf("runtime dir = %q, want explicit --dir %q", got, chosenDir)
			}
			got := sess.Meta()
			if got.WorktreePath != path || !got.WorktreeManaged || got.WorktreeRestoreRoot != sr.mainRoot || got.HomeDir() != sr.mainRoot {
				t.Errorf("Meta worktree = (%q,%v,%q) home %q, want lane %q under %q", got.WorktreePath, got.WorktreeManaged, got.WorktreeRestoreRoot, got.HomeDir(), path, sr.mainRoot)
			}
			if tc.foreign == "" && sess.WorktreeLane() != (WorktreeLane{}) {
				t.Errorf("WorktreeLane() = %+v, want no active occupancy for a retained lane", sess.WorktreeLane())
			}
			marker, wantLock := worktree.FormatSessionMarker(tc.id), worktree.FormatSessionMarker(tc.id)
			if tc.foreign != "" {
				wantLock = tc.foreign
			}
			if _, locked, reason := sr.laneLocked(t, path); !locked || reason != wantLock {
				t.Fatalf("live lane lock = (%v,%q), want (%v,%q)", locked, reason, true, wantLock)
			}
			if err := sess.autoSaveMeta(); err != nil {
				t.Fatalf("autoSaveMeta: %v", err)
			}
			persisted, err := schema.LoadSessionMeta(sr.stateDir, tc.id)
			if err != nil {
				t.Fatalf("load autosaved meta: %v", err)
			}
			if persisted.WorktreePath != path || !persisted.WorktreeManaged || persisted.WorktreeRestoreRoot != sr.mainRoot {
				t.Fatalf("persisted worktree fields = (%q,%v,%q), want lane record kept", persisted.WorktreePath, persisted.WorktreeManaged, persisted.WorktreeRestoreRoot)
			}
			if tc.foreign == "" {
				return
			}
			sess.Close()
			if _, locked, reason := sr.laneLocked(t, path); !locked || reason != tc.foreign {
				t.Fatalf("close lane lock = (%v,%q), want foreign marker %q untouched", locked, reason, tc.foreign)
			}
			sr.unlockLane(t, path)
			bare := restoreLaneOnDir(t, sr, persisted, sr.mainRoot, false)
			if got := bare.currentEnv().WorkingDirectory(); got != path {
				t.Fatalf("bare resume dir = %q, want retained target %q", got, path)
			}
			if _, locked, reason := sr.laneLocked(t, path); !locked || reason != marker {
				t.Fatalf("bare resume lane lock = (%v,%q), want own marker %q", locked, reason, marker)
			}
		})
	}
	t.Run("gone worktree stays chosen", func(t *testing.T) {
		t.Parallel()
		sr := newScriptedLaneRepo(t)
		chosenDir := scriptedCanonicalDir(t, t.TempDir())
		ghost := filepath.Join(sr.stateDir, "worktrees", "ghost-project", "ghost-lane")
		sess := restoreLaneOnDir(t, sr, resumedLaneMeta(sr, "01RESUMEEXPLICITDIRGONE0001", ghost), chosenDir, true)
		if got := sess.currentEnv().WorkingDirectory(); got != chosenDir {
			t.Fatalf("runtime dir = %q, want explicit --dir %q (not restore root %q)", got, chosenDir, sr.mainRoot)
		}
	})
	t.Run("recorded project home re-enters", func(t *testing.T) {
		t.Parallel()
		sr := newScriptedLaneRepo(t)
		path := sr.addManagedLane(t, "lane")
		sess := restoreLaneOnDir(t, sr, resumedLaneMeta(sr, "01RESUMEEXPLICITPROJECTHOME1", path), sr.mainRoot, true)
		if got := sess.currentEnv().WorkingDirectory(); got != path {
			t.Fatalf("runtime dir = %q, want re-entered worktree %q", got, path)
		}
		if got := sess.Meta().WorktreePath; got != path {
			t.Errorf("Meta().WorktreePath = %q, want %q", got, path)
		}
	})
}

func TestResumeWorktreeReentry_ExplicitDirInsideManagedLaneKeepsPersistedTarget(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	laneA := sr.addManagedLane(t, "lane-a")
	laneB := sr.addManagedLane(t, "lane-b")
	id := "01RESUMEEXPLICITDIRINLANEB01"
	meta := resumedLaneMeta(sr, id, laneA)
	meta.EnvInfo = schema.EnvironmentInfo{WorkingDir: laneA}
	sess := restoreLaneOnDir(t, sr, meta, laneB, true)
	if got := sess.currentEnv().WorkingDirectory(); got != laneB {
		t.Fatalf("runtime dir = %q, want %q", got, laneB)
	}
	if got := sess.WorktreeLane(); got.Path != laneB || !got.Managed {
		t.Fatalf("WorktreeLane() = %+v, want active occupancy in %q", got, laneB)
	}
	marker := worktree.FormatSessionMarker(id)
	for _, lane := range []string{laneA, laneB} {
		if _, locked, reason := sr.laneLocked(t, lane); !locked || reason != marker {
			t.Errorf("lane %s lock = (%v,%q), want own marker %q", lane, locked, reason, marker)
		}
	}
	if err := sess.autoSaveMeta(); err != nil {
		t.Fatalf("autoSaveMeta: %v", err)
	}
	persisted, err := schema.LoadSessionMeta(sr.stateDir, id)
	if err != nil {
		t.Fatalf("load autosaved meta: %v", err)
	}
	if persisted.WorktreePath != laneA || !persisted.WorktreeManaged || persisted.WorktreeRestoreRoot != sr.mainRoot || persisted.HomeDir() != sr.mainRoot {
		t.Errorf("persisted worktree = (%q,%v,%q) home %q, want target %q under %q", persisted.WorktreePath, persisted.WorktreeManaged, persisted.WorktreeRestoreRoot, persisted.HomeDir(), laneA, sr.mainRoot)
	}
	sess.Close()
	for _, lane := range []string{laneA, laneB} {
		if _, locked, reason := sr.laneLocked(t, lane); locked {
			t.Errorf("lane %s lock after close = %q, want released", lane, reason)
		}
	}
	bare := restoreLaneOnDir(t, sr, persisted, sr.mainRoot, false)
	if got := bare.currentEnv().WorkingDirectory(); got != laneA {
		t.Errorf("bare resume dir = %q, want persisted target %q", got, laneA)
	}
	if got := bare.WorktreeLane(); got.Path != laneA || !got.Managed {
		t.Errorf("bare resume WorktreeLane() = %+v, want active occupancy in %q", got, laneA)
	}
	if _, locked, reason := sr.laneLocked(t, laneA); !locked || reason != marker {
		t.Errorf("lane A lock after bare resume = (%v,%q), want %q", locked, reason, marker)
	}
	if _, locked, reason := sr.laneLocked(t, laneB); locked {
		t.Errorf("lane B lock after bare resume = %q, want unlocked", reason)
	}
}

func TestClose_UnlocksRetainedManagedLaneAfterExplicitDirResume(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, foreign, wantReason string
		wantLocked                bool
	}{
		{name: "own marker released"},
		{name: "foreign marker untouched", foreign: "evener:someone-else-session", wantLocked: true, wantReason: "evener:someone-else-session"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sr := newScriptedLaneRepo(t)
			lane := sr.addManagedLane(t, "lane")
			chosenDir := scriptedCanonicalDir(t, t.TempDir())
			if err := os.MkdirAll(filepath.Join(chosenDir, ".git"), 0o755); err != nil {
				t.Fatalf("create runtime project .git: %v", err)
			}
			id := "01RESUMEEXPLICITCLOSELOCK1"
			sess := restoreLaneOnDir(t, sr, resumedLaneMeta(sr, id, lane), chosenDir, true)
			wantLive := worktree.FormatSessionMarker(id)
			if tc.foreign != "" {
				sr.setLaneLock(t, lane, tc.foreign)
				wantLive = tc.foreign
			}
			if _, locked, reason := sr.laneLocked(t, lane); !locked || reason != wantLive {
				t.Fatalf("live lane lock = (%v,%q), want locked with %q", locked, reason, wantLive)
			}
			sess.Close()
			if _, locked, reason := sr.laneLocked(t, lane); locked != tc.wantLocked || reason != tc.wantReason {
				t.Fatalf("close lane lock = (%v,%q), want (%v,%q)", locked, reason, tc.wantLocked, tc.wantReason)
			}
			if !sr.lanePresent(lane) {
				t.Fatal("clean close removed the kept managed lane")
			}
		})
	}
}

func TestWorktreePrune_KeepsRetainedManagedLaneAfterExplicitDirResume(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	lane := r.addManagedWorktreeFixture(t, "lane")
	chosen := filepath.Join(r.mainRoot, "runtime-dir")
	if err := os.MkdirAll(chosen, 0o755); err != nil {
		t.Fatalf("create runtime dir: %v", err)
	}
	id := "01RESUMEPRUNEKEEPSLANE001"
	meta := schema.SessionMeta{
		ID: id, ProfileID: "openai", Model: "gpt-5.2",
		ProjectDir: r.mainRoot, WorktreePath: lane, WorktreeManaged: true, WorktreeRestoreRoot: r.mainRoot,
		EnvInfo: schema.EnvironmentInfo{WorkingDir: r.mainRoot},
	}
	sess, err := RestoreSessionFromMetaWithConfig(w3init_restoreClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(chosen), meta,
		RestoreSessionConfig{StateDir: r.stateDir, ExplicitWorkingDir: true, testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true}})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	if _, err := sess.worktreePrune(context.Background(), 0); err != nil {
		t.Fatalf("worktreePrune: %v", err)
	}
	entry := r.porcelainEntry(t, lane)
	if marker := worktree.FormatSessionMarker(id); !entry.Locked || entry.LockReason != marker {
		t.Fatalf("lane lock after prune = (%v,%q), want own marker %q", entry.Locked, entry.LockReason, marker)
	}
}

func TestClose_ReleasesSupersededRetainedManagedLaneAfterEnteringNewLane(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, foreign, wantReason string
		wantLocked                bool
	}{
		{name: "own marker released"},
		{name: "foreign marker untouched", foreign: "evener:someone-else-session", wantLocked: true, wantReason: "evener:someone-else-session"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			laneA := r.addManagedWorktreeFixture(t, "lane-a")
			repoB := newNamedCheckout(t, "runtime-project-b")
			projectB, err := identifier.ResolveProject(repoB)
			if err != nil {
				t.Fatalf("resolve runtime project: %v", err)
			}
			laneB := filepath.Join(r.stateDir, "worktrees", projectB.ID, "lane-b")
			if err := os.MkdirAll(filepath.Dir(laneB), 0o755); err != nil {
				t.Fatalf("create lane B parent: %v", err)
			}
			wtGit(t, repoB, "worktree", "add", "-q", "-b", "lane-b", "--", laneB, "HEAD")
			id := "01RESUMESUPERSEDEDLANE0001"
			meta := schema.SessionMeta{
				ID: id, ProfileID: "openai", Model: "gpt-5.2",
				ProjectDir: r.mainRoot, WorktreePath: laneA, WorktreeManaged: true, WorktreeRestoreRoot: r.mainRoot,
				EnvInfo: schema.EnvironmentInfo{WorkingDir: r.mainRoot},
			}
			sess, err := RestoreSessionFromMetaWithConfig(w3init_restoreClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(repoB), meta,
				RestoreSessionConfig{StateDir: r.stateDir, ExplicitWorkingDir: true, testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true}})
			if err != nil {
				t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
			}
			entryA := r.porcelainEntry(t, laneA)
			if marker := worktree.FormatSessionMarker(id); !entryA.Locked || entryA.LockReason != marker {
				t.Fatalf("live lane A lock = (%v,%q), want own marker %q", entryA.Locked, entryA.LockReason, marker)
			}
			if tc.foreign != "" {
				wtGit(t, r.mainRoot, "worktree", "unlock", laneA)
				wtGit(t, r.mainRoot, "worktree", "lock", "--reason", tc.foreign, laneA)
			}
			if err := sess.enterWorktree(laneB, true); err != nil {
				sess.Close()
				t.Fatalf("enter worktree lane B: %v", err)
			}
			sess.Close()
			entryA = r.porcelainEntry(t, laneA)
			if entryA.Locked != tc.wantLocked || entryA.LockReason != tc.wantReason {
				t.Fatalf("lane A lock after close = (%v,%q), want (%v,%q)", entryA.Locked, entryA.LockReason, tc.wantLocked, tc.wantReason)
			}
		})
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
	if err := sr.s.resumeWorktreeReentry(meta, false); err == nil {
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
	if err := sr.s.resumeWorktreeReentry(meta, false); err != nil {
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
	sr.s.worktreeRestoreEnv = nil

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
	if err := sr.s.resumeWorktreeReentry(meta, false); err != nil {
		t.Fatalf("re-entry returned %v, want a successful re-entry with the parked env omitted", err)
	}

	sr.s.mu.Lock()
	parked := sr.s.worktreeRestoreEnv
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
	if got := sess.WorktreeLane().Path; got != path {
		t.Errorf("WorktreeLane().Path = %q, want active occupancy %q", got, path)
	}
	if meta.WorktreePath != path || !meta.WorktreeManaged {
		t.Errorf("Meta worktree = (%q,%v), want managed lane (%q,true)", meta.WorktreePath, meta.WorktreeManaged, path)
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
	if got := sess.WorktreeLane().Path; got != path {
		t.Errorf("WorktreeLane().Path = %q, want active occupancy %q (co-occupying still tracked)", got, path)
	}
	if meta := sess.Meta(); meta.WorktreePath != path || !meta.WorktreeManaged {
		t.Errorf("Meta worktree = (%q,%v), want managed lane (%q,true)", meta.WorktreePath, meta.WorktreeManaged, path)
	}
}

func TestRestoreStartupOccupancyPreservesResumeTarget(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, id, parentID, laneLock string
		explicit                     bool
		wantUnlockedAfterClose       bool
	}{
		{
			name: "explicit dir into kept lane keeps empty target",
			id:   "01STARTUPTARGETEMPTY000001", explicit: true, wantUnlockedAfterClose: true,
		},
		{
			name: "fork sharing locked lane keeps inherited target",
			id:   "01STARTUPTARGETFORK0000001", parentID: "01STARTUPTARGETPARENT00001", laneLock: "evener:someone-else-session",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sr := newScriptedLaneRepo(t)
			lane := sr.addManagedLane(t, "lane")
			if tc.laneLock == "" {
				sr.unlockLane(t, lane)
			} else {
				sr.setLaneLock(t, lane, tc.laneLock)
			}
			meta := schema.SessionMeta{
				ID: tc.id, ProfileID: "openai", Model: "gpt-5.2",
				ParentSessionID: tc.parentID, ProjectDir: sr.mainRoot,
				EnvInfo: schema.EnvironmentInfo{WorkingDir: sr.mainRoot},
			}
			cfg := sr.restoreConfig()
			cfg.ExplicitWorkingDir = tc.explicit
			sess, err := sr.restoreSessionOn(execenv.NewLocalExecutionEnvironment(lane), meta, cfg)
			if err != nil {
				t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
			}
			closed := false
			t.Cleanup(func() {
				if !closed {
					sess.Close()
				}
			})
			if got := sess.currentEnv().WorkingDirectory(); got != lane {
				t.Fatalf("currentEnv WorkingDirectory = %q, want lane %q", got, lane)
			}
			if got := sess.WorktreeLane().Path; got != lane {
				t.Fatalf("WorktreeLane().Path = %q, want active occupancy %q for tools and clear", got, lane)
			}
			got := sess.Meta()
			if got.WorktreePath != "" || got.WorktreeManaged || got.WorktreeRestoreRoot != "" {
				t.Fatalf("Meta worktree = (%q,%v,%q), want original empty target preserved", got.WorktreePath, got.WorktreeManaged, got.WorktreeRestoreRoot)
			}
			if tc.parentID != "" && !got.InheritsWorktreeWorkingDir() {
				t.Fatal("fork sharing its parent's lane lost inherited working-directory lookup")
			}
			if err := sess.autoSaveMeta(); err != nil {
				t.Fatalf("autoSaveMeta: %v", err)
			}
			persisted, err := schema.LoadSessionMeta(sr.stateDir, tc.id)
			if err != nil {
				t.Fatalf("load autosaved meta: %v", err)
			}
			if persisted.WorktreePath != "" || persisted.WorktreeManaged || persisted.WorktreeRestoreRoot != "" {
				t.Fatalf("persisted worktree = (%q,%v,%q), want empty target preserved", persisted.WorktreePath, persisted.WorktreeManaged, persisted.WorktreeRestoreRoot)
			}
			wantMarker := tc.laneLock
			if wantMarker == "" {
				wantMarker = worktree.FormatSessionMarker(tc.id)
			}
			if _, locked, reason := sr.laneLocked(t, lane); !locked || reason != wantMarker {
				t.Fatalf("live lane lock = (%v,%q), want (%v,%q)", locked, reason, true, wantMarker)
			}
			sess.Close()
			closed = true
			_, locked, reason := sr.laneLocked(t, lane)
			if tc.wantUnlockedAfterClose {
				if locked {
					t.Fatalf("close lane lock = (%v,%q), want unlocked", locked, reason)
				}
			} else if !locked || reason != tc.laneLock {
				t.Fatalf("close lane lock = (%v,%q), want foreign marker preserved %q", locked, reason, tc.laneLock)
			}
		})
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
	r.s.resumeWorktreeReentry(meta, false)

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
	r.s.resumeWorktreeReentry(meta, false)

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
	r.s.resumeWorktreeReentry(meta, false)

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
	r.s.resumeWorktreeReentry(meta, false)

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
	r.s.resumeWorktreeReentry(meta, false)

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
	r.s.resumeWorktreeReentry(meta, false)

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

	r.s.applyInitInsideWorktreeLock(false)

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

	sess.applyInitInsideWorktreeLock(false)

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

	sess.applyInitInsideWorktreeLock(false)

	msgs := pendingTranscriptWarningMessages(sess)
	if len(msgs) != 1 {
		t.Errorf("buffered warnings = %d, want exactly 1 (%v)", len(msgs), msgs)
	}
	if got := sess.Meta().WorktreePath; got != "" {
		t.Errorf("Meta().WorktreePath = %q, want empty (resolution failure must not track occupancy)", got)
	}
}

// TestInitInside_LockStateUnverifiableWarns: the lockStateOf call inside the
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

	sess.applyInitInsideWorktreeLock(false)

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

	sess.applyInitInsideWorktreeLock(false)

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
	if got := sess.WorktreeLane().Path; got != path {
		t.Errorf("WorktreeLane().Path = %q, want active occupancy %q (co-occupying still tracked)", got, path)
	}
	if meta := sess.Meta(); meta.WorktreePath != path || !meta.WorktreeManaged {
		t.Errorf("Meta worktree = (%q,%v), want managed lane (%q,true)", meta.WorktreePath, meta.WorktreeManaged, path)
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

// TestInitInside_ForeignBareLockUnknownOwnerWarnsWithStarvedGitProbe reproduces
// #4132: it drives the REAL session-start git probe past its deadline
// (gitExecTimeout), so snapshotGit reports the launch cwd as "not a repo" while
// the cwd really is a foreign-bare-locked managed lane. Before the fix the
// session silently neither warned nor tracked.
//
// Not parallel: it shrinks the package-wide gitExecTimeout for one session's
// construction, and a test that changes a package-level var stays serial
// (docs/developing-evener/testing.md). A one-nanosecond deadline fails every
// probe exec deterministically, so no load is produced.
func TestInitInside_ForeignBareLockUnknownOwnerWarnsWithStarvedGitProbe(t *testing.T) {
	r, path := newForeignBareLockedLane(t)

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

	// The probe really ran and starved: a probe that completed before its
	// expired deadline was observed, or one that never ran, would let the test
	// pass without reproducing #4132.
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

	if got := sess.WorktreeLane().Path; got != path {
		t.Errorf("WorktreeLane().Path = %q, want canonical %q (symlink-spelled launch cwd escaped canonicalization)", got, path)
	}
	if meta := sess.Meta(); meta.WorktreePath != path || !meta.WorktreeManaged {
		t.Errorf("Meta worktree = (%q,%v), want managed lane (%q,true)", meta.WorktreePath, meta.WorktreeManaged, path)
	}
	entry := r.porcelainEntry(t, path)
	wantReason := worktree.FormatSessionMarker(sess.id)
	if !entry.Locked || entry.LockReason != wantReason {
		t.Errorf("porcelain entry for %s = locked=%v reason=%q, want locked=true reason=%q (lock key must match git's canonical porcelain entry)", path, entry.Locked, entry.LockReason, wantReason)
	}
}
