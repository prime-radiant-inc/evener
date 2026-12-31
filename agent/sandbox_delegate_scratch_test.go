package agent

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

// A candidate does not always OWN what it holds: prepareSubagentEnvironment
// hands back the parent's environment untouched when the delegate needs neither
// a working-dir re-root nor a box of its own. close() already guards its scratch
// handoff on the child's ownsEnv for exactly that reason, and the discard path
// has to make the same distinction — otherwise aborting one candidate deletes the
// scratch dir out from under the live parent still working in it.
func TestDiscardRestoredCandidateLeavesASharedEnvironmentAlone(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	parent := newSession(t, withClient(client), withDir(t.TempDir()))
	shared, ok := parent.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("parent env = %T, want a local environment", parent.currentEnv())
	}
	if _, err := shared.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatalf("ExecCommand: %v", err)
	}
	sharedScratch := shared.SessionScratchDir()
	if sharedScratch == "" {
		t.Fatal("the parent minted no session scratch, so there is nothing to protect")
	}

	// A candidate on the parent's own environment, exactly as a delegate with no
	// working dir and no per-delegate box gets one.
	candidate, err := NewSession(client, parent.currentProfile(), shared, SessionConfig{
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession on the parent's environment: %v", err)
	}

	candidate.discardRestoredCandidate()

	if _, err := os.Stat(sharedScratch); err != nil {
		t.Errorf("discarding a candidate on the parent's shared environment removed its scratch %s: %v", sharedScratch, err)
	}
	if got := shared.SessionScratchDir(); got != sharedScratch {
		t.Errorf("parent scratch = %q after the discard, want the one it is still using %q", got, sharedScratch)
	}
}

// A grandchild restore runs as the CHILD owner, and a child never runs
// prepareRetainedScratch — so the failed restore settles with no pool, the
// exact state the round-11 nil-pool dispose branch was written for. But the
// environment it fails on can be the live parent's shared one, not a fresh
// one this restore created: the caller's mintedScratch gate only proves the
// environment held no SCRATCH at adoption time, while the parent's
// world-usable TMPDIR directory — provisioned long before this restore and
// still serving the parent's spawned children — is something
// DisposeSessionScratch also removes, breaking removeUnsandboxedTmpLocked's
// own rule that a live env keeps its container. The settle must leave the
// shared environment alone entirely — its container by that rule, and since
// round 51 its scratch too: the empty-snapshot record cannot attribute what
// stands there, so the construction's own mint now stays with the live parent
// that owns it.
func TestRestoreIdleFailureOnASharedEnvKeepsTheParentTempContainer(t *testing.T) {
	meta, client, profile, stateDir, workspace, _ := closedDelegateResourceBootstrapFixture(t)
	root, err := restoreDelegateResourceBootstrapSession(client, profile, workspace, meta, stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()

	// The child owner: its own working directory gives it a private plain
	// unsandboxed environment (the write-capable ceiling keeps the restore off
	// the read-only floor), and being a child it owns no retained-scratch pool.
	childID := identifier.MustNewSessionID()
	childWorkspace := t.TempDir()
	childConfig := meta.Config.Clone()
	childConfig.AgentName = "subagent"
	childDescriptor := delegatestore.Descriptor{
		ChildSessionID:    childID,
		TranscriptRef:     bucketref.RefFor("", childID),
		OwnerSessionID:    meta.ID,
		VisibleSessionID:  meta.ID,
		Task:              "own the grandchild's restore",
		AgentType:         "default",
		ResolvedProfileID: "openai",
		ResolvedModel:     "gpt-5.2",
		FrozenRolePrompt:  defaultSubagentInstructions,
		ToolNameCeiling:   []string{"communicate", "write_file"},
		WorkingDir:        childWorkspace,
		LocalEnvPolicy:    "default",
		Config:            childConfig,
		Resumable:         true,
	}
	saveColdRestorableChild(t, stateDir, meta, childID, meta.ID, childDescriptor.Task, childWorkspace, 1)
	childSub, _, err := (delegateRuntime{owner: root}).restoreIdle(delegateStartCommit{
		lease:      delegateLease{delegateID: identifier.MustNewDelegateID()},
		ctx:        context.Background(),
		descriptor: childDescriptor,
	})
	if err != nil {
		t.Fatalf("restore the child owner: %v", err)
	}
	defer childSub.sess.discardRestoredCandidate()
	parent := childSub.sess
	parentEnv, ok := parent.env.(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("child owner env = %T, want a local environment", parent.env)
	}
	if dir := parentEnv.SessionScratchDir(); dir != "" {
		t.Fatalf("fixture expected the child owner's environment scratchless before the grandchild restore, got %q", dir)
	}

	// The parent's environment has already served commands, so it holds the
	// world-usable TMPDIR directory every spawned child receives. The scratch
	// that first command minted is then dropped — DisposeUnsandboxedScratch's
	// own contract keeps the container and its lease — so the grandchild's
	// restore enters against a scratchless environment that nonetheless holds
	// a live container: exactly the live-parent shape.
	probe, err := parentEnv.ExecCommand(context.Background(), `printf %s "$TMPDIR"`, 5000, "", nil)
	if err != nil {
		t.Fatalf("probe the parent's TMPDIR: %v", err)
	}
	containerDir := strings.TrimSpace(probe.Stdout)
	if containerDir == "" {
		t.Fatal("fixture expected the parent environment to hold a TMPDIR directory")
	}
	parentEnv.DisposeUnsandboxedScratch()
	if dir := parentEnv.SessionScratchDir(); dir != "" {
		t.Fatalf("fixture expected the parent environment scratchless before the grandchild restore, got %q", dir)
	}

	// The grandchild is committed against the child owner with the SAME
	// working directory, which is what routes its restore onto the parent's
	// live shared environment instead of building a fresh one.
	grandchildID := identifier.MustNewSessionID()
	grandchildConfig := meta.Config.Clone()
	grandchildConfig.AgentName = "subagent"
	grandchildDescriptor := delegatestore.Descriptor{
		ChildSessionID:    grandchildID,
		TranscriptRef:     bucketref.RefFor("", grandchildID),
		OwnerSessionID:    childID,
		VisibleSessionID:  childID,
		Task:              "fail construction on the shared environment",
		AgentType:         "default",
		ResolvedProfileID: "openai",
		ResolvedModel:     "gpt-5.2",
		FrozenRolePrompt:  defaultSubagentInstructions,
		ToolNameCeiling:   []string{"communicate", "write_file"},
		WorkingDir:        childWorkspace,
		LocalEnvPolicy:    "default",
		Config:            grandchildConfig,
		Resumable:         true,
	}
	saveColdRestorableChild(t, stateDir, meta, grandchildID, childID, grandchildDescriptor.Task, childWorkspace, 2)
	// The snapshot only runs commands in a repo, and running commands is what
	// mints the shared environment's scratch.
	sbxGit(t, childWorkspace, "init", "-q")
	scratchBase := t.TempDir()
	t.Setenv(envvars.TmpDir.Name, scratchBase)
	boom := errors.New("grandchild construction failed")
	parent.cfg.testOnly.skipGitSnapshot = false
	parent.cfg.testOnly.sessionInitFault = func(point string) error {
		if point == "builtin_agents" {
			return boom
		}
		return nil
	}

	if _, _, err := (delegateRuntime{owner: parent}).restoreIdle(delegateStartCommit{
		lease:      delegateLease{delegateID: identifier.MustNewDelegateID()},
		ctx:        context.Background(),
		descriptor: grandchildDescriptor,
	}); !errors.Is(err, boom) {
		t.Fatalf("restoreIdle error = %v, want %v", err, boom)
	}

	// The grandchild's construction minted a fresh scratch on the shared
	// environment — and on a shared environment that mint cannot be told
	// apart from a concurrent actor's, so it stays with the live parent that
	// owns it: the environment reuses it on its next command, and its close
	// releases the lease for the sweeper to collect.
	if dirs := sandboxScratchDirs(t, scratchBase); len(dirs) != 1 {
		t.Errorf("failed grandchild restore left %v scratch dirs; the shared env must keep exactly the one mint it holds", dirs)
	}
	if dir := parentEnv.SessionScratchDir(); dir == "" {
		t.Fatal("the shared environment lost the minted scratch it owns")
	}
	// The parent's container is NOT this restore's to remove: the live parent
	// and its already-spawned children still point at it as TMPDIR.
	if _, err := os.Stat(containerDir); err != nil {
		t.Errorf("the failed grandchild restore destroyed the live parent's TMPDIR directory %q: %v", containerDir, err)
	}
}

// disposeUnadoptedSubagentSession is the create-path twin of
// discardRestoredCandidate, and the two have to make the same two decisions:
// drop BOTH scratch dirs of an environment built for the child (Close only
// releases the unsandboxed one's lease and keeps the directory), and leave a
// shared environment alone, since it belongs to the live parent.
func TestDisposeUnadoptedSubagentSessionDisposesEveryScratchItOwns(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})

	owned := newSession(t, withClient(client), withDir(t.TempDir()))
	ownedEnv, ok := owned.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("child env = %T, want a local environment", owned.currentEnv())
	}
	if _, err := ownedEnv.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatalf("ExecCommand: %v", err)
	}
	ownedScratch := ownedEnv.SessionScratchDir()
	if ownedScratch == "" {
		t.Fatal("the child env minted no session scratch, so there is nothing to dispose")
	}

	owned.ownsEnv = true
	disposeUnadoptedSubagentSession(owned)

	if got := owned.State(); got != SessionClosed {
		t.Errorf("unadopted child state = %q, want %q", got, SessionClosed)
	}
	if _, err := os.Stat(ownedScratch); !os.IsNotExist(err) {
		t.Errorf("unadopted child retained its scratch %s: stat err = %v", ownedScratch, err)
	}

	parent := newSession(t, withClient(client), withDir(t.TempDir()))
	shared, ok := parent.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("parent env = %T, want a local environment", parent.currentEnv())
	}
	if _, err := shared.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatalf("ExecCommand: %v", err)
	}
	sharedScratch := shared.SessionScratchDir()
	// Counting Cleanup is how the second decision is observable: Cleanup is what
	// releases the environment's live scratch leases and signals the processes it
	// tracks, and on a shared environment both belong to the live parent.
	counted := &cleanupCountingEnv{ExecutionEnvironment: shared}
	sharing, err := NewSession(client, parent.currentProfile(), counted, SessionConfig{
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession on the parent's environment: %v", err)
	}

	disposeUnadoptedSubagentSession(sharing)

	if got := sharing.State(); got != SessionClosed {
		t.Errorf("child sharing the parent's environment was left %q, want %q", got, SessionClosed)
	}
	if got := counted.count(); got != 0 {
		t.Errorf("unadopted child ran Cleanup %d time(s) on the parent's environment, releasing the parent's live scratch lease and signalling the processes it tracks", got)
	}
	if _, err := os.Stat(sharedScratch); err != nil {
		t.Errorf("disposing a child on the parent's shared environment removed its scratch %s: %v", sharedScratch, err)
	}
}

// A stable delegate's construction hands prepareSubagentRunFromSelection an
// environment the isolation step already prepared, so the spawn's own rollback
// deliberately leaves that environment alone and delegateIsolation.cleanup is
// what rolls it back. The construction it wraps runs the child's git snapshot, which mints an
// unsandboxed environment's scratch, so this rollback has to drop both dirs too.
func TestDelegateIsolationCleanupDisposesEveryScratchItOwns(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	owner := newSession(t, withClient(client), withDir(t.TempDir()))
	fresh := owner.currentEnv().(*execenv.LocalExecutionEnvironment).WithWorkingDirectory(t.TempDir())
	if _, err := fresh.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatalf("ExecCommand: %v", err)
	}
	scratch := fresh.SessionScratchDir()
	if scratch == "" {
		t.Fatal("the isolated env minted no session scratch, so there is nothing to dispose")
	}

	// No worktree path: this is the plain re-rooted/boxed lane, whose rollback is
	// only the environment.
	delegateIsolation{env: fresh, ownsFreshEnv: true}.cleanup(owner, "")

	if _, err := os.Stat(scratch); !os.IsNotExist(err) {
		t.Errorf("delegate isolation rollback retained scratch %s: stat err = %v", scratch, err)
	}
}

// Worktree re-entry (a resume of a session that was working in a worktree)
// REPLACES the session's environment with a clone rooted in that worktree, and
// initSessionState's snapshot then mints THAT clone's scratch, named after the
// session. A restore that fails after re-entry keeps that named scratch for the
// next resume and leaves no disposable scratch behind.
func TestWorktreeReentryRestoreFailureKeepsOnlyTheNamedScratch(t *testing.T) {
	lane, _ := sbxLane(t)
	launchDir := t.TempDir()
	stateDir := t.TempDir()
	meta := artifactRestoreMeta(t)
	meta.WorktreePath = lane
	meta.WorktreeRestoreRoot = launchDir

	scratchBase := t.TempDir()
	t.Setenv(envvars.TmpDir.Name, scratchBase)
	boom := errors.New("restore failed after the snapshot")
	cfg := artifactRestoreConfig(t, stateDir)
	// Production's snapshot path, so the re-entered environment mints its scratch
	// before the fault fails the restore after it.
	cfg.testOnly.skipGitSnapshot = false
	cfg.testOnly.sessionInitFault = func(point string) error {
		if point == "builtin_agents" {
			return boom
		}
		return nil
	}

	launchEnv := execenv.NewLocalExecutionEnvironment(launchDir)
	if _, err := RestoreSessionFromMetaWithConfig(newArtifactTestClient(), NewOpenAIProfile("gpt-5.2"), launchEnv, meta, cfg); !errors.Is(err, boom) {
		t.Fatalf("restore error = %v, want %v", err, boom)
	}
	// The launch environment belongs to the caller, whose own failure path
	// disposes it (run.go, serve.go, restoreIdle); everything left after that is
	// the restore's own.
	_ = launchEnv.DisposeSessionScratch()

	want := filepath.Join("scratch", meta.ID, meta.ID)
	if left := sandboxScratchDirs(t, scratchBase); !slices.Equal(left, []string{want}) {
		t.Errorf("failed worktree re-entry restore left scratch %v, want only the session's named %s", left, want)
	}
}

// A fresh WithWorkingDirectory clone SHARES the parent's process table -- the
// runningPIDs map is copied by pointer -- so Cleanup on a child's OWN clone
// signals the parent's in-flight tools, not just the child's. An unadopted child
// therefore never runs its environment's Cleanup at all: it closes the session
// and disposes the scratch it owns, and every tracked process stays with the
// environment that tracks it.
func TestDisposeUnadoptedSubagentSessionLeavesTheParentsProcessesAlone(t *testing.T) {
	dir := t.TempDir()
	parentEnv := execenv.NewLocalExecutionEnvironment(dir)
	t.Cleanup(parentEnv.Cleanup)
	handle, err := parentEnv.StreamCommand(context.Background(), "sleep 30", dir, nil, io.Discard)
	if err != nil {
		t.Fatalf("StreamCommand: %v", err)
	}
	exited := make(chan struct{})
	go func() {
		_, _ = handle.Wait()
		close(exited)
	}()

	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	child, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), parentEnv.WithWorkingDirectory(t.TempDir()), SessionConfig{
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession on a fresh clone: %v", err)
	}

	child.ownsEnv = true
	disposeUnadoptedSubagentSession(child)

	// No bound needed: a Cleanup that reached this process would have signalled
	// it, waited out the termination grace and killed it, all before the dispose
	// call returned — so its exit is already visible here if it happened at all.
	select {
	case <-exited:
		t.Fatalf("disposing an unadopted child ended the parent's in-flight process %d", handle.Pid)
	default:
	}
	// The other half: the process is still the parent's to end, so it never left
	// the environment that tracks it. Awaiting the real exit rather than a bound;
	// a cleanup that never ends it hangs until the package deadline, which is the
	// same failure with a clearer report.
	parentEnv.Cleanup()
	<-exited
}

// TestDelegate_PerDelegateSandboxCleansScratchOnSpawnFailure: when a
// per-delegate sandbox EnableSandbox's a fresh env and the spawn then fails at
// NewSession, the provisioned scratch dir must release its lease, not leak it. A nil child
// client (via childClientFactory) forces NewSession to fail AFTER EnableSandbox. Not
// parallel: it isolates TMPDIR to observe the sandbox scratch base.
func TestDelegate_PerDelegateSandboxCleansScratchOnSpawnFailure(t *testing.T) {
	isolated := t.TempDir()
	t.Setenv("TMPDIR", isolated)

	lane, home := sbxLane(t)
	facts := sbxBwrapFacts(home)
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	s := newSession(t, withClient(c), withDir(lane), withConfig(SessionConfig{
		StateDir:         packageFixtureTempDir(t, "sbx-leak-*"),
		MaxSubagentDepth: 1,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
			sandboxProber:       sandboxtest.FakeProber{Facts: facts},
			childClientFactory:  func() *llm.Client { return nil },
		},
	}))

	if before := sandboxScratchDirs(t, isolated); len(before) != 0 {
		t.Fatalf("isolated tmp base must start free of sandbox scratch, got %v", before)
	}

	res := s.createDelegate(context.Background(), delegateArgs{Task: "child task", Sandbox: "restricted"})
	if res.Err == nil {
		t.Fatal("expected NewSession to fail with a nil child client")
	}
	// The failed start keeps its stable identity, so its named scratch stays
	// in the root's tree for the archive; what must not outlive the failure
	// is the lease that keeps the crashed-scratch sweeper away from it.
	kept := sandboxScratchDirs(t, isolated)
	if len(kept) == 0 {
		t.Fatal("the failed start kept no scratch, so the lease check below would prove nothing")
	}
	for _, dir := range kept {
		if scratchLeaseHeld(t, filepath.Join(sandbox.UserTempDir(isolated), dir)) {
			t.Errorf("per-delegate sandbox scratch %s still holds its lease after the failed start", dir)
		}
	}
}

// A per-delegate-sandbox delegate owns a fresh env whose EnableSandbox mints its
// scratch in the root's tree. Closing an unarchived parent keeps that scratch.
// Not parallel: isolates TMPDIR to observe the scratch base.
func TestParentCloseKeepsPerDelegateSandboxScratch(t *testing.T) {
	isolated := t.TempDir()
	t.Setenv("TMPDIR", isolated)

	lane, home := sbxLane(t)
	facts := sbxBwrapFacts(home)
	c := delegateTestClient(func(req llm.Request) llm.Response { return communicateWithDefaultOutput("done") })
	s := newSession(t, withClient(c), withDir(lane), withConfig(SessionConfig{
		StateDir:         packageFixtureTempDir(t, "sbx-close-*"),
		MaxSubagentDepth: 1,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
			sandboxProber:       sandboxtest.FakeProber{Facts: facts},
		},
	}))

	res := s.createDelegate(context.Background(), delegateArgs{
		Task:    "do sandboxed work",
		Sandbox: "restricted",
	})
	if res.Err != nil {
		t.Fatalf("createDelegate: %v", res.Err)
	}
	// The sandboxed child provisioned a scratch dir named in the parent's tree.
	got := sandboxScratchDirs(t, isolated)
	if len(got) == 0 {
		t.Fatalf("expected a per-delegate sandbox scratch dir after spawn, found none in %s", isolated)
	}
	tree := filepath.Join("scratch", s.id) + string(filepath.Separator)
	for _, dir := range got {
		if !strings.HasPrefix(dir, tree) {
			t.Errorf("delegate scratch %s is outside the root's tree %s", dir, tree)
		}
	}

	// Closing an unarchived parent keeps the child's scratch: only archiving the
	// root removes the tree.
	s.Close()
	if left := sandboxScratchDirs(t, isolated); !slices.Equal(left, got) {
		t.Errorf("parent close changed the per-delegate scratch: before %v, after %v", got, left)
	}
}
