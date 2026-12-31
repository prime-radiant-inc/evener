//go:build unix

package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/internal/testperm"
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
// Modeled on newResumeHookPluginDir (session_resume_hooks_test.go).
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
