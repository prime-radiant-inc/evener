//go:build unix

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/internal/testperm"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// mintRootScratch runs a command on sess's environment so it mints its
// scratch, writes a file there, and returns the scratch path.

func mintRootScratch(t *testing.T, sess *Session) string {
	t.Helper()
	local, ok := sess.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("env = %T, want a local environment", sess.currentEnv())
	}
	if _, err := local.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatal(err)
	}
	scratch := local.SessionScratchDir()
	if scratch == "" {
		t.Fatal("no scratch minted")
	}
	if err := os.WriteFile(filepath.Join(scratch, "notes.md"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	return scratch
}

// TestRootCloseKeepsItsScratch: a daemon session's scratch
// outlives close. It goes when the hub archives or deletes the session.
func TestRootCloseKeepsItsScratch(t *testing.T) {
	root := newQueuePersistTestSession(t, t.TempDir())
	scratch := mintRootScratch(t, root)
	if want := filepath.Join("scratch", root.ID()); !strings.HasSuffix(filepath.Dir(scratch), want) {
		t.Fatalf("root scratch %s is not in its tree %s", scratch, want)
	}
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(scratch)) })
	root.Close()
	if _, err := os.Stat(filepath.Join(scratch, "notes.md")); err != nil {
		t.Fatalf("root close removed its scratch's file: %v", err)
	}
}

// TestOneShotRootCloseKeepsItsScratch: a one-shot run's exit is an ordinary
// end. Its scratch is kept, like any session's, until the hub archives or
// deletes the session.
func TestOneShotRootCloseKeepsItsScratch(t *testing.T) {
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	root, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir, TurnEndsProcess: true})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	scratch := mintRootScratch(t, root)
	root.Close()
	assertScratchSettledAtEnd(t, "one-shot root", scratch)
}

// sessionEndProbePluginDir writes a plugin whose SessionEnd hook touches marker
// only if the directory named in pathFile still exists when the hook runs.
// Modeled on newResumeHookPluginDir (session_recovery_test.go).
func sessionEndProbePluginDir(t *testing.T, pathFile, marker string) string {
	t.Helper()
	pluginDir := filepath.Join(t.TempDir(), "session-end-probe")
	metaDir := filepath.Join(pluginDir, ".claude-plugin")
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	command := fmt.Sprintf("test -d \"$(cat %q)\" && touch %q", pathFile, marker)
	manifest := fmt.Sprintf(`{
  "name": "session-end-probe",
  "version": "0.0.1",
  "hooks": {
    "SessionEnd": [
      {"hooks": [{"type": "command", "command": %q, "timeout": 5}]}
    ]
  }
}`, command)
	if err := os.WriteFile(filepath.Join(metaDir, "plugin.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	return pluginDir
}

// TestSessionEndHookRunsBeforeScratchIsEnded: SessionEnd hooks and MCP servers
// run with TMPDIR inside the scratch, so close ends it last.
func TestSessionEndHookRunsBeforeScratchIsEnded(t *testing.T) {
	work := t.TempDir()
	pathFile := filepath.Join(work, "scratch-path")
	marker := filepath.Join(work, "hook-saw-scratch")
	meta := schema.SessionMeta{
		ID:        "01KSESSIONENDPROBE000000000",
		ProfileID: "test",
		Model:     "gpt-5.2",
		Config:    schema.ConfigSnapshot{PluginDirs: []string{sessionEndProbePluginDir(t, pathFile, marker)}},
		TurnCount: 1,
	}
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	sess, err := RestoreSessionFromMetaWithConfig(client, NewOpenAIProfile("gpt-5.2"), env, meta,
		RestoreSessionConfig{StateDir: t.TempDir()})
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	local, ok := sess.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("session env = %T, want a local environment", sess.currentEnv())
	}
	if _, err := local.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatal(err)
	}
	scratch := local.SessionScratchDir()
	if scratch == "" {
		t.Fatal("no scratch minted")
	}
	if err := os.WriteFile(pathFile, []byte(scratch), 0o600); err != nil {
		t.Fatal(err)
	}
	sess.Close()
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("the SessionEnd hook did not see the scratch %s still present: %v", scratch, err)
	}
	assertScratchSettledAtEnd(t, "restored root", scratch)
}

// TestDelegateRestoreLeavesTheHandedEnvironmentUnnamed: a delegate restore can
// be handed its parent's own environment (a shared delegate), so naming that
// environment after the delegate would put the parent's next scratch in a tree
// no archive of the root ever removes. Only a root restore names it.
func TestDelegateRestoreLeavesTheHandedEnvironmentUnnamed(t *testing.T) {
	meta := artifactRestoreMeta(t)
	meta.IsSubagent = true
	cfg := artifactRestoreConfig(t, t.TempDir())
	cfg.spawn.parentSessionID = artifactRestoreMeta(t).ID
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	sess, err := RestoreSessionFromMetaWithConfig(newArtifactTestClient(), NewOpenAIProfile("gpt-5.2"), env, meta, cfg)
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	t.Cleanup(sess.Close)
	if root, session := env.ScratchIdentity(); root != "" {
		t.Errorf("a delegate restore named the environment it was handed (%s/%s)", root, session)
	}
}

// TestSharedEnvDelegateMetaRecordsTheScratchOwner: a delegate handed its
// parent's environment writes into that parent's scratch directory, so its
// meta must record the session the environment names as the directory's owner —
// the hub serves the delegate's scratch through that record.
func TestSharedEnvDelegateMetaRecordsTheScratchOwner(t *testing.T) {
	delegate := artifactRestoreMeta(t)
	delegate.IsSubagent = true
	rootID := artifactRestoreMeta(t).ID
	parent := artifactRestoreMeta(t).ID
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	env.SetScratchIdentity(rootID, parent)
	cfg := artifactRestoreConfig(t, t.TempDir())
	// The live spawn carrier is what makes this the IN-PROCESS restore: with a
	// parent session named, the restore leaves the handed environment's identity
	// alone instead of naming it from the meta.
	cfg.spawn.parentSessionID = parent
	sess, err := RestoreSessionFromMetaWithConfig(newArtifactTestClient(), NewOpenAIProfile("gpt-5.2"), env, delegate, cfg)
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	t.Cleanup(sess.Close)
	if got := sess.Meta().ScratchDirSessionID; got != parent {
		t.Errorf("shared-env delegate meta records scratch dir session %q, want the environment owner %q", got, parent)
	}
	// The in-process path hands the child the parent's own environment, so the
	// restore must leave that environment's identity exactly as the parent named
	// it: adopting the recorded owner belongs to a bare restore, not this one.
	if root, owner := env.ScratchIdentity(); root != rootID || owner != parent {
		t.Errorf("in-process delegate restore named the handed environment %s/%s, want the parent's own %s/%s", root, owner, rootID, parent)
	}
}

// TestBareRestoreNamesTheRecordedScratchOwner: a restore with no spawn carrier
// has only the meta to reconstruct a scratch it shared with its parent, so it
// must name the environment after the RECORDED owner — the session whose
// directory in the tree the scratch occupies — and not after the session itself:
// naming it after the session mints a second, empty directory beside the one its
// transcript names, and the first autosave rewrites the recorded owner as
// unowned.
//
// This is the restore constructor's contract, NOT a CLI capability: a bare
// `serve --resume` or `run --resume` of a delegate is refused before any restore
// (refuseBareDelegateResume in cmd/evener/resume_guard.go), and the daemon's own
// delegate restore always carries a live spawn parent. Every path that does reach
// this branch therefore arrives through the constructor, so the assertion is made
// at the seam all of them share.
func TestBareRestoreNamesTheRecordedScratchOwner(t *testing.T) {
	rootID := artifactRestoreMeta(t).ID
	ownerID := artifactRestoreMeta(t).ID
	delegate := artifactRestoreMeta(t)
	delegate.IsSubagent = true
	delegate.ScratchTreeRootID = rootID
	delegate.ScratchDirSessionID = ownerID
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	sess, err := RestoreSessionFromMetaWithConfig(newArtifactTestClient(), NewOpenAIProfile("gpt-5.2"), env, delegate, artifactRestoreConfig(t, t.TempDir()))
	if err != nil {
		t.Fatalf("bare restore: %v", err)
	}
	t.Cleanup(sess.Close)
	if root, owner := env.ScratchIdentity(); root != rootID || owner != ownerID {
		t.Fatalf("bare restore named its scratch %s/%s, want the recorded %s/%s", root, owner, rootID, ownerID)
	}
	// A named scratch is kept at close and TestMain collects it; never remove a
	// directory reached through filepath.Dir, which is the shared temp root when
	// allocation fell back to a disposable scratch.
	scratch := mintRootScratch(t, sess)
	if got := sandbox.SessionScratchOwnerOf(scratch); got != ownerID {
		t.Errorf("restored delegate mints the directory of %q, want the recorded owner %q", got, ownerID)
	}
	if got := sandbox.SessionScratchTreeRootOf(scratch); got != rootID {
		t.Errorf("restored delegate mints in tree %q, want the recorded tree %q", got, rootID)
	}
	if got := sess.Meta().ScratchDirSessionID; got != ownerID {
		t.Errorf("meta after the bare restore records scratch dir session %q, want the recorded owner %q", got, ownerID)
	}
}

// TestBareRestoreNamesFromTheRecordNotTheCallersCopy: the meta a caller passes
// can predate the durable record — a daemon that recorded an owner after the
// caller read the file. The restore must name the environment from the record it
// reloads under session ownership, not from that stale copy, or it reopens the
// wrong directory and clears the owner it was supposed to honor. The reload is
// reached through RestoreSessionConfig's own seam: a StateDir plus
// AcquireSessionOwnership reloads the meta after ownership is taken.
func TestBareRestoreNamesFromTheRecordNotTheCallersCopy(t *testing.T) {
	stateDir := t.TempDir()
	rootID := artifactRestoreMeta(t).ID
	ownerID := artifactRestoreMeta(t).ID
	delegate := artifactRestoreMeta(t)
	delegate.IsSubagent = true
	// The caller's copy knows the tree but not the owner the record later gained.
	stale := delegate
	stale.ScratchTreeRootID = rootID
	recorded := delegate
	recorded.ScratchTreeRootID = rootID
	recorded.ScratchDirSessionID = ownerID
	if err := schema.SaveSessionMeta(stateDir, recorded); err != nil {
		t.Fatalf("save the durable record: %v", err)
	}
	cfg := artifactRestoreConfig(t, stateDir)
	cfg.AcquireSessionOwnership = func(string) error { return nil }
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	sess, err := RestoreSessionFromMetaWithConfig(newArtifactTestClient(), NewOpenAIProfile("gpt-5.2"), env, stale, cfg)
	if err != nil {
		t.Fatalf("bare restore: %v", err)
	}
	t.Cleanup(sess.Close)
	if root, owner := env.ScratchIdentity(); root != rootID || owner != ownerID {
		t.Errorf("bare restore named its scratch %s/%s from the caller's copy, want the recorded %s/%s", root, owner, rootID, ownerID)
	}
	// The name must decide the DIRECTORY, not only the identity the test read
	// back: a named scratch keeps it at close and TestMain collects it, so no
	// cleanup removes a path reached through filepath.Dir.
	scratch := mintRootScratch(t, sess)
	if got := sandbox.SessionScratchOwnerOf(scratch); got != ownerID {
		t.Errorf("restored session mints the directory of %q, want the recorded owner %q", got, ownerID)
	}
	if got := sandbox.SessionScratchTreeRootOf(scratch); got != rootID {
		t.Errorf("restored session mints in tree %q, want the recorded tree %q", got, rootID)
	}
}

// TestSelfOwnedScratchMetaRecordsNoScratchOwner: a delegate resumed as the root
// of its tree names its environment after itself, and every session whose
// environment names it after itself owns its scratch; the meta records no
// owner beyond the session.
func TestSelfOwnedScratchMetaRecordsNoScratchOwner(t *testing.T) {
	meta := artifactRestoreMeta(t)
	rootID := artifactRestoreMeta(t).ID
	meta.IsSubagent = true
	meta.JobTreeRootSessionID = rootID
	sess, err := RestoreSessionFromMetaWithConfig(newArtifactTestClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, artifactRestoreConfig(t, t.TempDir()))
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	t.Cleanup(sess.Close)
	if got := sess.Meta().ScratchDirSessionID; got != "" {
		t.Errorf("a session that owns its scratch records scratch dir session %q, want none", got)
	}
}

// TestMetaRecordsTheScratchTempDir: the hub removes an archived session's tree
// from its own temp dir, which a daemon started with another TMPDIR does not
// use. The meta records the daemon's temp dir so the hub looks there too.
func TestMetaRecordsTheScratchTempDir(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	root := newSession(t)
	if got := root.Meta().ScratchTempDir; got != os.TempDir() {
		t.Errorf("meta ScratchTempDir = %q, want this process's temp dir %q", got, os.TempDir())
	}
}

// A relative TMPDIR means nothing to the hub, which runs in another working
// directory, so the meta records it resolved against the daemon's.
func TestMetaRecordsARelativeTempDirAsAbsolute(t *testing.T) {
	cwd := t.TempDir()
	t.Chdir(cwd)
	if err := os.Mkdir(filepath.Join(cwd, "reltmp"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", "reltmp")
	root := newSession(t)
	if got, want := root.Meta().ScratchTempDir, filepath.Join(cwd, "reltmp"); got != want {
		t.Errorf("meta ScratchTempDir = %q, want the absolute %q", got, want)
	}
}

// TestMetaRecordsTheBaseItsScratchWasAllocatedIn: a hub searches the recorded
// base for the session's scratch, so the meta records the base the scratch was
// allocated in, which is the resolved form of a symlinked temp dir.
func TestMetaRecordsTheBaseItsScratchWasAllocatedIn(t *testing.T) {
	allocated, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "tmp")
	if err := os.Symlink(allocated, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", link)
	root := newSession(t)
	mintRootScratch(t, root)
	if got := root.Meta().ScratchTempDir; got != allocated {
		t.Errorf("meta ScratchTempDir = %q, want the allocated scratch base %q", got, allocated)
	}
}

// TestWorktreeDelegateMetaRecordsTheScratchOwner: a worktree-isolated delegate
// of a sandboxed parent re-roots its parent's kernel wrapper, which still
// carries the scratch minted for the parent — the delegate's commands write
// into that directory even though the clone's own mint identity names the
// child. Its meta must record the parent, the session that owns the directory,
// or the hub searches a directory the delegate never writes into.
func TestWorktreeDelegateMetaRecordsTheScratchOwner(t *testing.T) {
	delegate := artifactRestoreMeta(t)
	delegate.IsSubagent = true
	rootID := artifactRestoreMeta(t).ID
	parent := artifactRestoreMeta(t).ID
	cwd := t.TempDir()
	lane := filepath.Join(cwd, "lane")
	if err := os.Mkdir(lane, 0o755); err != nil {
		t.Fatal(err)
	}
	net := true
	rp, err := sandbox.Resolve(
		sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite, Network: &net},
		sandbox.HostFacts{OS: "linux", Home: t.TempDir(), BwrapPath: "/fixture/bwrap", BwrapCapable: true},
		cwd)
	if err != nil {
		t.Fatalf("resolve the parent's policy: %v", err)
	}
	env := execenv.NewLocalExecutionEnvironment(cwd)
	env.SetScratchIdentity(rootID, parent)
	if err := env.EnableSandbox(&rp); err != nil {
		t.Fatalf("enable the parent's sandbox: %v", err)
	}
	t.Cleanup(env.DisposeSandboxScratch)
	child := env.WithWorkingDirectory(lane)
	child.SetScratchIdentity(rootID, delegate.ID)
	if got, want := child.SessionScratchDir(), env.SessionScratchDir(); got == "" || got != want {
		t.Fatalf("the re-rooted clone writes into %q, want its parent's wrapper scratch %q", got, want)
	}
	sess, err := RestoreSessionFromMetaWithConfig(newArtifactTestClient(), NewOpenAIProfile("gpt-5.2"), child, delegate, artifactRestoreConfig(t, t.TempDir()))
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	t.Cleanup(sess.Close)
	if got := sess.Meta().ScratchDirSessionID; got != parent {
		t.Errorf("worktree delegate meta records scratch dir session %q, want the wrapper scratch's owner %q", got, parent)
	}
}

// TestChildOfAResumedDelegateRecordsTheScratchsTreeRoot: `serve --resume
// <delegate>` restores a delegate as the root of its children — a child
// spawned after the resume inherits the resumed delegate's id as its
// delegate-tree root — but the environment the child shares still writes into
// the ORIGINAL root's tree. The meta must record the tree the scratch actually
// occupies, or the hub composes one nobody wrote into and refuses the child's
// scratch documents.
func TestChildOfAResumedDelegateRecordsTheScratchsTreeRoot(t *testing.T) {
	stateDir := t.TempDir()
	rootID := artifactRestoreMeta(t).ID
	resumed := artifactRestoreMeta(t)
	resumed.IsSubagent = true
	resumed.ScratchTreeRootID = rootID
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	parent, err := RestoreSessionFromMetaWithConfig(newArtifactTestClient(), NewOpenAIProfile("gpt-5.2"), env, resumed, artifactRestoreConfig(t, stateDir))
	if err != nil {
		t.Fatalf("restore the resumed delegate: %v", err)
	}
	t.Cleanup(parent.Close)
	mintRootScratch(t, parent)
	if _, session := env.ScratchIdentity(); session != resumed.ID {
		t.Fatalf("the resumed delegate's environment names %q, want the delegate %q", session, resumed.ID)
	}
	child := artifactRestoreMeta(t)
	child.IsSubagent = true
	cfg := artifactRestoreConfig(t, stateDir)
	cfg.spawn = spawnConfig{
		delegateController:    parent.delegateController,
		delegateRootSessionID: parent.delegateRootSessionID,
		parentSessionID:       parent.ID(),
	}
	sess, err := RestoreSessionFromMetaWithConfig(newArtifactTestClient(), NewOpenAIProfile("gpt-5.2"), env, child, cfg)
	if err != nil {
		t.Fatalf("restore the child: %v", err)
	}
	t.Cleanup(sess.Close)
	if got := sess.Meta().ScratchTreeRootID; got != rootID {
		t.Errorf("child of a resumed delegate records scratch tree %q, want the original root's tree %q", got, rootID)
	}
}

// TestDelegateResumedAsRootReopensItsScratchInItsRootsTree: `serve --resume
// <delegate>` restores a delegate as a top-level session. Its scratch is still
// its directory in its root's tree, so it reopens what it had and goes when the
// root is archived, instead of opening a tree of its own nobody archives.
func TestDelegateResumedAsRootReopensItsScratchInItsRootsTree(t *testing.T) {
	meta := artifactRestoreMeta(t)
	rootID := artifactRestoreMeta(t).ID
	meta.IsSubagent = true
	meta.JobTreeRootSessionID = rootID
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	sess, err := RestoreSessionFromMetaWithConfig(newArtifactTestClient(), NewOpenAIProfile("gpt-5.2"), env, meta, artifactRestoreConfig(t, t.TempDir()))
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	t.Cleanup(sess.Close)
	if root, session := env.ScratchIdentity(); root != rootID || session != meta.ID {
		t.Errorf("delegate resumed as a root named its scratch %s/%s, want %s/%s", root, session, rootID, meta.ID)
	}
}

// TestDelegateResumedAsRootKeepsItsTreeAcrossResumes: a delegate resumed as a
// root re-roots its job clock at its own ID, so the job tree root no longer
// names the spawning root. Its meta records the scratch tree root itself, and
// a second resume from that meta reopens the same directory.
func TestDelegateResumedAsRootKeepsItsTreeAcrossResumes(t *testing.T) {
	meta := artifactRestoreMeta(t)
	rootID := artifactRestoreMeta(t).ID
	meta.IsSubagent = true
	meta.JobTreeRootSessionID = rootID
	first, err := RestoreSessionFromMetaWithConfig(newArtifactTestClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, artifactRestoreConfig(t, t.TempDir()))
	if err != nil {
		t.Fatalf("first restore: %v", err)
	}
	saved := first.Meta()
	first.Close()
	if saved.ScratchTreeRootID != rootID {
		t.Fatalf("meta after the first resume records scratch tree root %q, want %q", saved.ScratchTreeRootID, rootID)
	}

	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	second, err := RestoreSessionFromMetaWithConfig(newArtifactTestClient(), NewOpenAIProfile("gpt-5.2"), env, saved, artifactRestoreConfig(t, t.TempDir()))
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	t.Cleanup(second.Close)
	if root, _ := env.ScratchIdentity(); root != rootID {
		t.Errorf("second resume named its scratch tree %q, want %q", root, rootID)
	}
}

// TestResumeReopensTheSameScratch: a session's scratch outlives close, and the
// restored session reopens the same directory, files and all.
func TestResumeReopensTheSameScratch(t *testing.T) {
	dir := t.TempDir()
	root1 := newQueuePersistTestSession(t, dir)
	scratch := mintRootScratch(t, root1)
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(scratch)) })
	meta := root1.Meta()
	root1.Close()

	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	root2, err := RestoreSessionFromMetaWithConfig(client, NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(dir), meta, RestoreSessionConfig{StateDir: dir})
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	defer root2.Close()
	env2, ok := root2.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("restored env = %T, want a local environment", root2.currentEnv())
	}
	if _, err := env2.ExecCommand(context.Background(), "true", 5000, dir, nil); err != nil {
		t.Fatalf("restored session cannot run a command: %v", err)
	}
	if got := env2.SessionScratchDir(); filepath.Clean(got) != filepath.Clean(scratch) {
		t.Fatalf("restored scratch = %q, want the same %q", got, scratch)
	}
	if _, err := os.Stat(filepath.Join(scratch, "notes.md")); err != nil {
		t.Fatalf("the restored session's scratch lost its file: %v", err)
	}
}

// A session whose scratch is in the base its meta records, which this process
// would not look in by itself, reopens it there.
func TestResumeReopensTheScratchInTheRecordedBase(t *testing.T) {
	base := testfs.CanonicalTempDir(t)
	meta := artifactRestoreMeta(t)
	meta.ScratchTempDir = base
	scratch := filepath.Join(base, "evener-scratch-"+meta.ID, meta.ID)
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	sess, err := RestoreSessionFromMetaWithConfig(newArtifactTestClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, artifactRestoreConfig(t, t.TempDir()))
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	t.Cleanup(sess.Close)
	if got := mintRootScratch(t, sess); got != scratch {
		t.Errorf("the resumed session's scratch is %s, its files are in %s", got, scratch)
	}
	if got := sess.Meta().ScratchTempDir; got != base {
		t.Errorf("the resumed session records base %s, want %s", got, base)
	}

	child := artifactRestoreMeta(t)
	child.ScratchTempDir = base
	childScratch := filepath.Join(base, "evener-scratch-"+meta.ID, child.ID)
	if err := os.MkdirAll(childScratch, 0o700); err != nil {
		t.Fatal(err)
	}
	descriptor := delegatestore.Descriptor{ChildSessionID: child.ID, WorkingDir: testfs.CanonicalTempDir(t)}
	restored, _, _, err := sess.restoreDelegateEnvironmentFor(descriptor, child, nil)
	if err != nil {
		t.Fatal(err)
	}
	env := restored.(*execenv.LocalExecutionEnvironment)
	t.Cleanup(func() { _ = env.EndSessionScratch() })
	if got, _, err := env.EnsureSessionScratch(); err != nil || got != childScratch {
		t.Errorf("the restored delegate's scratch is %s (%v), its files are in %s", got, err, childScratch)
	}
}

func TestDisposeOwnedChildScratchRespectsOwnershipAndColdMeta(t *testing.T) {
	base := testfs.CanonicalTempDir(t)
	otherBase := testfs.CanonicalTempDir(t)
	t.Setenv("TMPDIR", base)

	stateDir := t.TempDir()
	rootID := artifactRestoreMeta(t).ID
	root := newQueuePersistTestSession(t, stateDir)
	rootScratch := mintRootScratch(t, root)
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(rootScratch)) })

	// Warm owned child: removed while root's scratch stays.
	ownedChildID := artifactRestoreMeta(t).ID
	ownedScratch, err := sandbox.OpenSessionScratch(base, root.scratchTreeRootID(), ownedChildID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ownedScratch.Dir, "tmp.txt"), []byte("owned"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = ownedScratch.Retain()
	root.disposeOwnedChildScratch(ownedChildID, nil)
	if _, err := os.Lstat(ownedScratch.Dir); !os.IsNotExist(err) {
		t.Errorf("owned child scratch %s survived disposal: %v", ownedScratch.Dir, err)
	}
	if _, err := os.Stat(filepath.Join(rootScratch, "notes.md")); err != nil {
		t.Errorf("disposing owned child removed parent scratch: %v", err)
	}

	// Cold owned child whose scratch lives in a different recorded TMPDIR.
	coldChildID := artifactRestoreMeta(t).ID
	coldScratch, err := sandbox.OpenSessionScratch(otherBase, rootID, coldChildID)
	if err != nil {
		t.Fatal(err)
	}
	_ = coldScratch.Retain()
	coldMeta := schema.SessionMeta{
		ID:                coldChildID,
		IsSubagent:        true,
		ScratchTreeRootID: rootID,
		ScratchTempDir:    otherBase,
	}
	if err := schema.SaveSessionMeta(stateDir, coldMeta); err != nil {
		t.Fatal(err)
	}
	root.disposeOwnedChildScratch(coldChildID, nil)
	if _, err := os.Lstat(coldScratch.Dir); !os.IsNotExist(err) {
		t.Errorf("cold owned child scratch %s survived disposal: %v", coldScratch.Dir, err)
	}

	// Shared-scratch child (ScratchDirSessionID points to parent): parent's
	// scratch must NOT be touched.
	sharedChildID := artifactRestoreMeta(t).ID
	sharedMeta := schema.SessionMeta{
		ID:                  sharedChildID,
		IsSubagent:          true,
		ScratchTreeRootID:   root.scratchTreeRootID(),
		ScratchDirSessionID: root.ID(),
		ScratchTempDir:      base,
	}
	if err := schema.SaveSessionMeta(stateDir, sharedMeta); err != nil {
		t.Fatal(err)
	}
	root.disposeOwnedChildScratch(sharedChildID, nil)
	if _, err := os.Stat(filepath.Join(rootScratch, "notes.md")); err != nil {
		t.Errorf("shared-scratch child disposal removed parent scratch: %v", err)
	}

	// Even passing the parent's own id never removes the parent scratch.
	root.disposeOwnedChildScratch(root.ID(), nil)
	if _, err := os.Stat(filepath.Join(rootScratch, "notes.md")); err != nil {
		t.Errorf("disposeOwnedChildScratch(parentID) removed parent scratch: %v", err)
	}

	// Live wrapperless child whose EndSessionScratch already cleared its live
	// base: persisted ScratchTempDir still locates and removes its directory.
	endedChildMeta := artifactRestoreMeta(t)
	endedChildMeta.IsSubagent = true
	endedChildMeta.ScratchTreeRootID = root.scratchTreeRootID()
	endedChildMeta.ScratchTempDir = otherBase
	endedScratch, err := sandbox.OpenSessionScratch(otherBase, root.scratchTreeRootID(), endedChildMeta.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(endedScratch.Dir, "gone.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = endedScratch.Retain()
	endedEnv := execenv.NewLocalExecutionEnvironment(t.TempDir())
	endedEnv.SetScratchIdentity(root.scratchTreeRootID(), endedChildMeta.ID)
	endedChild, err := NewSession(newArtifactTestClient(), NewOpenAIProfile("gpt-5.2"), endedEnv, SessionConfig{
		StateDir: stateDir,
		spawn:    spawnConfig{sessionID: endedChildMeta.ID, parentSessionID: root.ID()},
		testOnly: testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(endedChild.Close)
	// Persist the recorded base after NewSession initializes the session so the
	// test models a wrapperless child whose prior run allocated scratch in
	// otherBase before EndSessionScratch cleared the live env's scratch fields.
	if err := schema.SaveSessionMeta(stateDir, endedChildMeta); err != nil {
		t.Fatal(err)
	}
	_ = endedEnv.EndSessionScratch()
	root.disposeOwnedChildScratch(endedChildMeta.ID, endedChild)
	if _, err := os.Lstat(endedScratch.Dir); !os.IsNotExist(err) {
		t.Errorf("ended wrapperless child scratch %s survived disposal: %v", endedScratch.Dir, err)
	}
}

func TestDisposeDelegateLanesAtCloseRemovesChildScratch(t *testing.T) {
	base := testfs.CanonicalTempDir(t)
	t.Setenv("TMPDIR", base)

	r := newWorktreeRepo(t)
	delegateID, _, _ := r.seedIsolationLane(t)
	snaps := r.s.delegateController.ownedStableWorktreeSnapshots(r.s)
	var childID string
	for _, snap := range snaps {
		if snap.delegateID == delegateID {
			childID = snap.descriptor.ChildSessionID
			break
		}
	}
	if childID == "" {
		t.Fatal("seeded lane did not record a child session ID")
	}

	parentScratch, err := sandbox.OpenSessionScratch(base, r.s.scratchTreeRootID(), r.s.ID())
	if err != nil {
		t.Fatal(err)
	}
	_ = parentScratch.Retain()
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(parentScratch.Dir)) })

	childScratch, err := sandbox.OpenSessionScratch(base, r.s.scratchTreeRootID(), childID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(childScratch.Dir, "work.txt"), []byte("child"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = childScratch.Retain()

	r.s.disposeDelegateLanesAtClose(context.Background())

	if _, err := os.Lstat(childScratch.Dir); !os.IsNotExist(err) {
		t.Errorf("disposed lane child scratch %s survived close disposal: %v", childScratch.Dir, err)
	}
	if _, err := os.Stat(parentScratch.Dir); err != nil {
		t.Errorf("parent scratch %s removed when lane disposed: %v", parentScratch.Dir, err)
	}
}

func TestDisposeDelegateLanesAtCloseKeepsScratchWhenLaneRetained(t *testing.T) {
	base := testfs.CanonicalTempDir(t)
	t.Setenv("TMPDIR", base)

	r := newWorktreeRepo(t)
	// Add a local submodule to main before seeding the delegate lane so the lane
	// is clean at BaseSHA, passes closeStableWorktreeResumability, and then
	// non-force git worktree remove refuses because the submodule is initialized.
	subRepo := t.TempDir()
	wtGit(t, subRepo, "init", "-b", "main")
	wtGit(t, subRepo, "config", "user.name", "test")
	wtGit(t, subRepo, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(subRepo, "s.txt"), []byte("sub\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wtGit(t, subRepo, "add", "s.txt")
	wtGit(t, subRepo, "commit", "-m", "sub")
	wtGit(t, r.mainRoot, "-c", "protocol.file.allow=always", "submodule", "add", subRepo, "sub")
	wtGit(t, r.mainRoot, "commit", "-m", "add submodule")

	delegateID, lanePath, _ := r.seedIsolationLane(t)
	wtGit(t, lanePath, "-c", "protocol.file.allow=always", "submodule", "update", "--init")
	var childID string
	for _, snap := range r.s.delegateController.ownedStableWorktreeSnapshots(r.s) {
		if snap.delegateID == delegateID {
			childID = snap.descriptor.ChildSessionID
			break
		}
	}
	if childID == "" {
		t.Fatal("seeded lane did not record a child session ID")
	}

	childScratch, err := sandbox.OpenSessionScratch(base, r.s.scratchTreeRootID(), childID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(childScratch.Dir, "work.txt"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = childScratch.Retain()
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(childScratch.Dir)) })

	r.s.disposeDelegateLanesAtClose(context.Background())

	if _, err := os.Stat(filepath.Join(lanePath, ".git")); err != nil {
		t.Fatalf("expected clean lane with initialized submodule to be retained, got: %v", err)
	}
	if _, err := os.Stat(filepath.Join(childScratch.Dir, "work.txt")); err != nil {
		t.Errorf("retained lane lost its child scratch %s: %v", childScratch.Dir, err)
	}
}

func TestDisposeOwnedChildScratchReturnsWarningOnFailure(t *testing.T) {
	testperm.RequireUnwritableDirEnforced(t)
	base := testfs.CanonicalTempDir(t)
	t.Setenv("TMPDIR", base)

	root := newQueuePersistTestSession(t, t.TempDir())
	childID := artifactRestoreMeta(t).ID
	childScratch, err := sandbox.OpenSessionScratch(base, root.scratchTreeRootID(), childID)
	if err != nil {
		t.Fatal(err)
	}
	_ = childScratch.Retain()
	tree := filepath.Dir(childScratch.Dir)
	if err := os.Chmod(tree, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(tree, 0o700)
		_ = os.RemoveAll(tree)
	})

	if warn := root.disposeOwnedChildScratch(childID, nil); warn == "" {
		t.Fatal("expected warning when child scratch removal fails, got empty string")
	}
}

func TestDisposeAbortedInlineWorktreeEmitsScratchWarning(t *testing.T) {
	testperm.RequireUnwritableDirEnforced(t)
	base := testfs.CanonicalTempDir(t)
	t.Setenv("TMPDIR", base)

	r := newWorktreeRepo(t)
	delegateID, lanePath, _ := r.seedIsolationLane(t)
	var childID string
	for _, snap := range r.s.delegateController.ownedStableWorktreeSnapshots(r.s) {
		if snap.delegateID == delegateID {
			childID = snap.descriptor.ChildSessionID
			break
		}
	}
	if childID == "" {
		t.Fatal("seeded lane did not record a child session ID")
	}
	childScratch, err := sandbox.OpenSessionScratch(base, r.s.scratchTreeRootID(), childID)
	if err != nil {
		t.Fatal(err)
	}
	_ = childScratch.Retain()
	tree := filepath.Dir(childScratch.Dir)
	if err := os.Chmod(tree, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(tree, 0o700)
		_ = os.RemoveAll(tree)
	})

	warnCh := make(chan events.WarningData, 8)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ev := range r.s.Events() {
			if w, ok := ev.Data.(events.WarningData); ok {
				select {
				case warnCh <- w:
				default:
				}
			}
		}
	}()

	if surviving := r.s.disposeAbortedInlineWorktree(context.Background(), delegateID, lanePath); surviving != "" {
		t.Fatalf("expected checkout removal to succeed, got surviving lane %q", surviving)
	}
	r.s.Close()
	<-done

	found := false
	for len(warnCh) > 0 {
		w := <-warnCh
		if strings.Contains(w.Message, childID) {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected WarningData naming %s after scratch cleanup failed during inline worktree disposal", childID)
	}
}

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
	r.s.cfg.testOnly.worktree.enterWorktreeAfterSwap = func() {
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

// TestRetirementReleaseOfASharedChildKeepsTheParentScratchLease pins the round
// 11 finding. A child spawned with neither a working dir nor a box of its own
// runs on its parent's very environment object: prepareSubagentEnvironment
// hands the parent's env through untouched and recordEnvironmentOwnership
// records it in parentSharedEnv. When that child is released for retirement its
// current environment is therefore the LIVE parent's object, and the parent is
// still working in it. Releasing the lease there takes the scratch off an
// environment the parent still owns; only the parent's own release may do that.
//
// The assertion is behavioural: a competing lock acquisition on the parent's
// scratch lease (the real OS-level flock) must still fail while the parent
// holds it. The parent stays live and is never retired here, so the outcome
// cannot be confused with the parent's own intended release.
func TestRetirementReleaseOfASharedChildKeepsTheParentScratchLease(t *testing.T) {
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	parent := newSession(t, withClient(client), withDir(t.TempDir()))
	shared, ok := parent.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("parent env = %T, want a local environment", parent.currentEnv())
	}
	// The parent's first command mints its scratch and takes the lease.
	if _, err := shared.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatalf("ExecCommand to mint the parent's scratch: %v", err)
	}
	parentScratch := heldParentScratch(t, shared)
	t.Cleanup(func() { _ = os.RemoveAll(parentScratch) })

	prepared := prepareStableChild(t, parent, delegateArgs{Task: "child task"})
	t.Cleanup(func() {
		prepared.disposeUnadopted()
	})
	child := prepared.sub.sess
	if child.currentEnv() != parent.currentEnv() {
		t.Fatal("the spawned child did not land on the parent's environment; this test would prove nothing")
	}
	if child.ownsEnv || child.parentSharedEnv == nil {
		t.Fatal("the spawned child did not record the parent's environment as shared; this test would prove nothing")
	}

	// A real reachable production release path for one resident child runtime.
	// It must settle the child's own resources only: its current environment is
	// the parent's own object, whose lease is the parent's to release.
	if err := child.releaseChildRuntimeForRetirement(context.Background()); err != nil {
		t.Fatalf("releaseChildRuntimeForRetirement: %v", err)
	}

	if !scratchLeaseHeld(t, parentScratch) {
		t.Errorf("the retired shared child released the parent's scratch %s lease while the parent is still working in it", parentScratch)
	}
}

// TestRetirementSettlesOwnEnvironmentScratch pins the positive direction
// the trap section warns about: a ROOT has parentSharedEnv nil, so the ownership
// guard must skip nothing and retirement must settle the root's own current and
// parked scratch.
func TestRetirementSettlesOwnEnvironmentScratch(t *testing.T) {
	dir := t.TempDir()
	root := newQueuePersistTestSession(t, dir)
	t.Cleanup(func() { root.Close() })
	rootLocal, ok := root.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("root env = %T, want a local environment", root.currentEnv())
	}
	if _, err := rootLocal.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatalf("ExecCommand to mint the root's scratch: %v", err)
	}
	currentScratch := heldParentScratch(t, rootLocal)
	t.Cleanup(func() { _ = os.RemoveAll(currentScratch) })

	// A root that entered a worktree parks its launch environment: the parked
	// object is the root's own, not a parent's shared one.
	parked := execenv.NewLocalExecutionEnvironment(t.TempDir())
	if _, err := parked.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatalf("ExecCommand on the parked environment: %v", err)
	}
	parkedScratch := parked.SessionScratchDir()
	if parkedScratch == "" {
		t.Fatal("the parked environment minted no session scratch")
	}
	t.Cleanup(func() { _ = os.RemoveAll(parkedScratch) })
	root.mu.Lock()
	root.worktree.Reset(root.worktree.CurrentPath(), root.worktree.CurrentManaged(), parked)
	root.mu.Unlock()

	root.endRetirementScratch()
	root.endOwnedCurrentScratch()

	// Retirement is not archive: the root's named scratch is kept with its lease
	// released, and the disposable parked one is removed.
	for name, scratch := range map[string]string{"current": currentScratch, "parked": parkedScratch} {
		assertScratchSettledAtEnd(t, name, scratch)
	}
}

// TestRetirementReleaseOfAnOwningChildReleasesItsOwnScratch is the child half of
// the positive direction: a child whose environment was built FOR it records no
// parentSharedEnv, so retirement must release that clone's lease and keep the
// directory. Only the child's own environment is settled; nothing here is the
// parent's.
func TestRetirementReleaseOfAnOwningChildReleasesItsOwnScratch(t *testing.T) {
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	parent := newSession(t, withClient(client), withDir(t.TempDir()))
	parentLocal, ok := parent.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("parent env = %T, want a local environment", parent.currentEnv())
	}

	childEnv := parentLocal.WithWorkingDirectory(t.TempDir())
	child, err := NewSession(client, parent.currentProfile(), childEnv, SessionConfig{
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession on the child's clone: %v", err)
	}
	child.ownsEnv = true
	if _, err := childEnv.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatalf("ExecCommand to mint the child's scratch: %v", err)
	}
	childScratch := childEnv.SessionScratchDir()
	if childScratch == "" {
		t.Fatal("the child minted no session scratch, so there is nothing to release")
	}
	t.Cleanup(func() { _ = os.RemoveAll(childScratch) })
	if !scratchLeaseHeld(t, childScratch) {
		t.Fatal("the child's scratch lease is not held before retirement")
	}

	if err := child.releaseChildRuntimeForRetirement(context.Background()); err != nil {
		t.Fatalf("releaseChildRuntimeForRetirement: %v", err)
	}

	assertScratchSettledAtEnd(t, "owning child", childScratch)
}

// TestRetirementSurvivesScratchRemovedUnderTheDaemon pins that scratch is not
// part of what a retirement must preserve. Scratch lives under the system temp
// directory, which can be cleaned while a daemon sits idle; a preparation that
// required it would fail on every idle tick and the daemon would never retire
// (#4270). A session whose scratch directory vanished under it still prepares,
// commits and releases.
func TestRetirementSurvivesScratchRemovedUnderTheDaemon(t *testing.T) {
	root, c, claim := retirementPrepareFixture(t)
	rootLocal, ok := root.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("root env = %T, want a local environment", root.currentEnv())
	}
	if _, err := rootLocal.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatalf("ExecCommand to mint the root's scratch: %v", err)
	}
	scratch := heldParentScratch(t, rootLocal)
	if err := os.RemoveAll(scratch); err != nil {
		t.Fatalf("remove the scratch from under the session: %v", err)
	}

	prepared, err := c.Prepare(context.Background(), claim)
	if err != nil {
		t.Fatalf("Prepare with the scratch removed: %v", err)
	}
	if err := c.Commit(claim); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := c.DrainReaders(context.Background()); err != nil {
		t.Fatalf("DrainReaders: %v", err)
	}
	if err := root.ReleaseForRetirement(context.Background(), prepared); err != nil {
		t.Fatalf("ReleaseForRetirement with the scratch removed: %v", err)
	}
}

// Mutation caught: treating a closed exhausted generation as a drained subtree
// while its real committed background shell is still alive. The human stop is
// the independent control and cleanup, not a hand-seeded controller state.
func TestManagerStopExhaustedDelegateWithRunningShell(t *testing.T) {
	t.Parallel()
	const marker = "EXHAUSTED-STOP-WORKER"
	pidPath := filepath.Join(t.TempDir(), "shell.pid")
	command := fmt.Sprintf("printf '%%s\\n' \"$$\" > %q; exec tail -f /dev/null", pidPath)
	adapter := newMessagingAdapter(marker)
	secondWorkerResponse := make(chan struct{})
	releaseSecondWorkerResponse := sync.OnceFunc(func() { close(secondWorkerResponse) })
	adapter.script("root", func(llm.Request) llm.Response {
		return delegateToolResponse("worker", marker)
	}, func(llm.Request) llm.Response { return agenttest.FinalResponse("root") })
	adapter.script(marker, func(llm.Request) llm.Response {
		args, _ := json.Marshal(map[string]any{"command": command, "mode": "background"})
		return agenttest.ToolCallResponse(llm.ToolCallData{ID: "shell", Name: "shell", Arguments: args, Type: "function"})
	}, func(llm.Request) llm.Response {
		<-secondWorkerResponse
		return jobListResponse("exhaust-rounds")
	})
	root := newMessagingRoot(t, adapter, func(cfg *SessionConfig) {
		cfg.MaxToolRoundsPerInput = 2
	})

	// Registered after the fixture so stop/exit proof precedes Session.Close and
	// TempDir removal even when a prerequisite or assertion fails.
	t.Cleanup(func() {
		// Stop completion can precede the previous driver's publication tail.
		if joined, err := root.delegateController.joinStopReconcileDriver(tripwireCtx(t)); !joined || err != nil {
			t.Errorf("cleanup previous stop driver: joined=%v err=%v", joined, err)
		}
		for _, row := range root.delegateController.Snapshot().rows {
			if _, err := jobStopTool(context.Background(), root, map[string]any{"job_id": row.id, "max_wait_ms": 5000}, 0); err != nil {
				t.Errorf("cleanup human stop %s: %v", row.id, err)
			}
		}
		root.Close()
		data, err := os.ReadFile(pidPath)
		if os.IsNotExist(err) {
			t.Log("CLEANUP: no owned shell PID file was created; session close joined admitted work")
			return
		}
		if err != nil {
			t.Errorf("cleanup PID read: %v", err)
			return
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil || pid <= 0 {
			t.Errorf("cleanup invalid PID: %q err=%v", data, err)
			return
		}
		if err := syscall.Kill(pid, 0); err != syscall.ESRCH {
			t.Errorf("cleanup owned PID %d still exists: %v", pid, err)
			return
		}
		t.Logf("CLEANUP: owned PID=%d absent, kill(0)=ESRCH before fixture removal", pid)
	})
	// Registered after process cleanup so LIFO releases a blocked scripted
	// provider step before stop/Close on every exit. The successful path releases
	// it as soon as root processing returns.
	t.Cleanup(releaseSecondWorkerResponse)

	if _, err := root.ProcessInput(t.Context(), "start", nil); err != nil {
		t.Fatalf("SETUP: root input failed: %v", err)
	}
	releaseSecondWorkerResponse()
	awaitRootReport(t, root)
	rows := root.delegateController.Snapshot().rows
	if len(rows) != 1 {
		t.Fatalf("SETUP: delegate rows=%d, want 1", len(rows))
	}
	waitForStableSupervisionRun(t, root, rows[0].descriptor.ChildSessionID)
	rows = root.delegateController.Snapshot().rows
	if len(rows) != 1 {
		t.Fatalf("SETUP: finalized delegate rows=%d, want 1", len(rows))
	}
	row := rows[0]
	if row.generation != 1 || row.currentRunOpen || row.pendingStopSeq != 0 {
		t.Fatalf("SETUP: generation=%d open=%v stopSeq=%d", row.generation, row.currentRunOpen, row.pendingStopSeq)
	}
	outcome := row.lastOutcome
	if outcome == nil || outcome.Status != delegatestore.OutcomeExhausted || outcome.ExhaustionBudget != delegatestore.ExhaustionBudgetToolRounds || outcome.ExhaustionLimit != 2 {
		t.Fatalf("SETUP: expected real tool-round exhaustion, got %+v", outcome)
	}
	if got := len(adapter.requestsFor(marker)); got != 2 {
		t.Fatalf("SETUP: child provider calls=%d, want exactly 2", got)
	}
	root.delegateController.mu.Lock()
	live := root.delegateController.live[row.id]
	var child *Session
	if live != nil {
		child = live.runtime
	}
	root.delegateController.mu.Unlock()
	if child == nil {
		t.Fatal("SETUP: exhausted delegate lost its live shell-owning runtime")
	}
	jm := child.jobManager
	records, err := loadStoredJobs(jm)
	if err != nil || len(records) != 1 {
		t.Fatalf("SETUP: shell records=%d err=%v", len(records), err)
	}
	var jobID string
	for _, record := range records {
		if record.Status != jobstore.StatusRunning || record.Command != command || record.ParentDelegateID != row.id {
			t.Fatalf("SETUP: expected one running owned real shell, got %+v", record)
		}
		jobID = record.JobID
	}
	done, found := jm.jobDone(jobID)
	if !found {
		t.Fatal("SETUP: no live shell completion handle")
	}
	select {
	case <-done:
		t.Fatal("SETUP: shell already completed")
	default:
	}
	var pid int
	testwait.Until(t, "owned shell PID readiness", func() bool {
		data, err := os.ReadFile(pidPath)
		if err != nil {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(data)))
		return err == nil && pid > 0
	})
	pgid, err := syscall.Getpgid(pid)
	if err != nil || pgid <= 0 {
		t.Fatalf("SETUP: owned PID=%d pgid=%d err=%v", pid, pgid, err)
	}
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("SETUP: owned PID=%d is not alive: %v", pid, err)
	}
	t.Logf("PREREQUISITES: delegate=%s child=%s generation=%d open=%v stopSeq=%d outcome=%s budget=%s limit=%d providerCalls=2 job=%s status=running PID=%d PGID=%d completion=open", row.id, child.ID(), row.generation, row.currentRunOpen, row.pendingStopSeq, outcome.Status, outcome.ExhaustionBudget, outcome.ExhaustionLimit, jobID, pid, pgid)

	manager, managerErr := root.StopOwnedDelegateForManager(t.Context(), appwire.SessionOwnedDelegateStopParams{DelegateID: row.id, MaxWaitMS: 5000})
	completionOpen := false
	select {
	case <-done:
	default:
		completionOpen = true
	}
	managerLeftRunning := false
	if completionOpen {
		switch err := syscall.Kill(pid, 0); err {
		case nil:
			managerLeftRunning = true
		case syscall.ESRCH:
			// The manager's stop killed the process; its completion is still
			// closing the channel.
		default:
			t.Fatalf("SETUP: Manager comparison liveness probe PID=%d: %v", pid, err)
		}
	}
	t.Logf("MANAGER: result=%+v err=%v shellCompletionOpen=%v", manager, managerErr, completionOpen)

	// On RED this cancels the exact work Manager left alive. On GREEN it
	// verifies that the independent human route leaves the cancelled shell so.
	// Join the previous driver, not only its earlier durable stop completion.
	if joined, err := root.delegateController.joinStopReconcileDriver(tripwireCtx(t)); !joined || err != nil {
		t.Fatalf("previous stop driver: joined=%v err=%v", joined, err)
	}
	if _, err := jobStopTool(t.Context(), root, map[string]any{"job_id": row.id, "max_wait_ms": 5000}, 0); err != nil {
		t.Fatalf("SETUP: human control stop failed: %v", err)
	}
	waitForTestSignal(t, done, "the exact owned shell completion")
	after, err := jm.findJobRecord(jobID)
	if err != nil || after == nil || after.Status != jobstore.StatusCommandKilled {
		t.Fatalf("SETUP: human control did not prove shell cancellation: record=%+v err=%v", after, err)
	}
	if err := syscall.Kill(pid, 0); err != syscall.ESRCH {
		t.Fatalf("SETUP: stopped owned PID=%d still exists: %v", pid, err)
	}
	if err := syscall.Kill(-pgid, 0); err != syscall.ESRCH {
		t.Fatalf("SETUP: stopped owned PGID=%d still exists: %v", pgid, err)
	}
	t.Logf("HUMAN CONTROL: job=%s status=%s completion=closed PID=%d PGID=%d both absent, kill(0)=ESRCH", jobID, after.Status, pid, pgid)
	if managerErr != nil {
		t.Fatalf("Manager stop error after prerequisites and successful human cancellation: %v", managerErr)
	}
	if managerLeftRunning {
		t.Fatalf("BEHAVIORAL RED: Manager outcome=%s left owned shell running, human subtree stop cancelled it", manager.Outcome)
	}
}
