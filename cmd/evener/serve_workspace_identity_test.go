package main

import (
	"context"
	"net"
	"net/http"
	"os"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/commitprovenance"
	"primeradiant.com/evener/server"
)

func TestWorkspaceIdentityClearKeepsReferenceAndChangesInstance(t *testing.T) {
	deps, state, args := newClearServeDeps(t)
	args = append(args, "--manager")
	var gotRef string
	obs := runClearAttempt(t, deps, state, args, func(obs *clearObservation) {
		read := clearThreadRead(t, state.srv)
		gotRef = read.Thread.Evener.Ref
		if !state.session(0).Meta().Manager || !state.session(1).Meta().Manager {
			t.Errorf("Manager = initial:%t cleared:%t, want true for both", state.session(0).Meta().Manager, state.session(1).Meta().Manager)
		}
	})
	if obs.clearErr != nil {
		t.Fatalf("clear: %v", obs.clearErr)
	}
	wantRef := "local:" + obs.oldSessionID
	if obs.newSessionID == obs.oldSessionID {
		t.Fatalf("clear instance ID did not change: %q", obs.newSessionID)
	}
	if gotRef != wantRef {
		t.Fatalf("thread ref after Clear = %q, want stable %q", gotRef, wantRef)
	}
	meta, err := schema.LoadSessionMeta(args[7], obs.newSessionID)
	if err != nil {
		t.Fatalf("load cleared metadata: %v", err)
	}
	if !meta.Manager {
		t.Fatal("cleared session metadata lost Manager=true")
	}

	installServeScriptedProvider(t, &scriptedProvider{name: "openai"})
	var cancel context.CancelFunc
	resume := defaultServeDeps()
	resume.ensureConfigDirs = func() error { return nil }
	resume.seedMarketplaces = func(context.Context) error { return nil }
	resume.bridge = deps.bridge
	resume.newServer = func(cfg server.ServerConfig) serveServer {
		state.srv = &clearIdentityServer{Server: server.NewServer(cfg), state: state}
		return state.srv
	}
	resume.notifyContext = func(ctx context.Context, _ ...os.Signal) (context.Context, context.CancelFunc) {
		ctx, cancel = context.WithCancel(ctx)
		return ctx, cancel
	}
	preparedRef := ""
	var restartedPublicRef string
	prepare := resume.prepareAppIdentity
	resume.prepareAppIdentity = func(sourceID, threadID, ref, transcriptPath string) (server.PreparedAppIdentity, error) {
		preparedRef = ref
		if threadID != obs.newSessionID {
			t.Errorf("restart instance ID = %q, want %q", threadID, obs.newSessionID)
		}
		return prepare(sourceID, threadID, ref, transcriptPath)
	}
	resume.serveHTTP = func(*http.Server, net.Listener) error {
		read := clearThreadRead(t, state.srv)
		restartedPublicRef = read.Thread.Evener.Ref
		if read.Thread.ID != obs.newSessionID {
			t.Errorf("restarted public instance ID = %q, want %q", read.Thread.ID, obs.newSessionID)
		}
		if !read.Thread.Evener.Manager {
			t.Error("restarted public projection lost Manager=true")
		}
		cancel()
		return http.ErrServerClosed
	}
	resumeArgs := []string{
		"--model", "openai/gpt-test", "--addr", "127.0.0.1:0",
		"--resume", obs.newSessionID, "--dir", args[5],
		"--state-dir", args[7], "--run-dir", args[9],
	}
	if err := runServeWithDeps(resumeArgs, resume); err != nil {
		t.Fatalf("restart cleared session: %v", err)
	}
	if preparedRef != wantRef {
		t.Fatalf("restart prepared boot ref = %q, want stable %q", preparedRef, wantRef)
	}
	if restartedPublicRef != wantRef {
		t.Fatalf("restarted public ref = %q, want stable %q", restartedPublicRef, wantRef)
	}
	meta, err = schema.LoadSessionMeta(args[7], obs.newSessionID)
	if err != nil {
		t.Fatalf("load restarted metadata: %v", err)
	}
	if !meta.Manager {
		t.Fatal("restarted session metadata lost Manager=true")
	}
}

func TestResumeThenClearKeepsCommitProvenanceOff(t *testing.T) {
	stateDir := t.TempDir()
	const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
	seedResumableSession(t, stateDir, sessionID, sessionID)
	meta, err := schema.LoadSessionMeta(stateDir, sessionID)
	if err != nil {
		t.Fatalf("load seeded session: %v", err)
	}
	meta.Config.CommitProvenance = commitprovenance.ModeOff
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatalf("save seeded session: %v", err)
	}

	deps, state, baseArgs := newClearServeDeps(t)
	baseArgs[7] = stateDir
	args := append(append([]string(nil), baseArgs...), "--resume", sessionID)
	var clearErr error
	deps.serveHTTP = func(*http.Server, net.Listener) error {
		read := clearThreadRead(t, state.srv)
		clearErr = state.srv.clear(context.Background(), appwire.ThreadClearParams{
			Ref:                read.Thread.Evener.Ref,
			ClientMutationID:   "resume-clear-provenance",
			ExpectedInstanceID: sessionID,
		})
		if clearErr == nil {
			if got := state.session(0).Meta().Config.CommitProvenance; got != commitprovenance.ModeOff {
				t.Errorf("cleared session commit provenance = %q, want %q", got, commitprovenance.ModeOff)
			}
		}
		state.srv.shutdown()
		return http.ErrServerClosed
	}
	if err := runServeWithDeps(args, deps); err != nil {
		t.Fatalf("resume and clear: %v", err)
	}
	if clearErr != nil {
		t.Fatalf("clear: %v", clearErr)
	}
}

func TestResumeThenClearKeepsWorktreeDir(t *testing.T) {
	stateDir := t.TempDir()
	const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
	seedResumableSession(t, stateDir, sessionID, sessionID)
	meta, err := schema.LoadSessionMeta(stateDir, sessionID)
	if err != nil {
		t.Fatalf("load seeded session: %v", err)
	}
	meta.Config.WorktreeDir = "/srv/worktrees"
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatalf("save seeded session: %v", err)
	}

	deps, state, baseArgs := newClearServeDeps(t)
	baseArgs[7] = stateDir
	args := append(append([]string(nil), baseArgs...), "--resume", sessionID)
	var clearErr error
	deps.serveHTTP = func(*http.Server, net.Listener) error {
		read := clearThreadRead(t, state.srv)
		clearErr = state.srv.clear(context.Background(), appwire.ThreadClearParams{
			Ref:                read.Thread.Evener.Ref,
			ClientMutationID:   "resume-clear-worktree-dir",
			ExpectedInstanceID: sessionID,
		})
		if clearErr == nil {
			if got := state.session(0).Meta().Config.WorktreeDir; got != "/srv/worktrees" {
				t.Errorf("cleared session worktree_dir = %q, want %q", got, "/srv/worktrees")
			}
		}
		state.srv.shutdown()
		return http.ErrServerClosed
	}
	if err := runServeWithDeps(args, deps); err != nil {
		t.Fatalf("resume and clear: %v", err)
	}
	if clearErr != nil {
		t.Fatalf("clear: %v", clearErr)
	}
}

// A launch with --max-subagent-depth 0 records the disable choice in the
// session's metadata, and a later resume has no such flag to re-read. Clear
// replaces the session from the daemon's launch config, so it must take the
// disable choice (and its resolved zero depth) from the current session's
// metadata or the cleared thread silently regains delegation.
func TestResumeThenClearKeepsSubagentsDisabled(t *testing.T) {
	stateDir := t.TempDir()
	const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
	seedResumableSession(t, stateDir, sessionID, sessionID)
	meta, err := schema.LoadSessionMeta(stateDir, sessionID)
	if err != nil {
		t.Fatalf("load seeded session: %v", err)
	}
	meta.Config.DisableSubagents = true
	meta.Config.MaxSubagentDepth = 0
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatalf("save seeded session: %v", err)
	}

	deps, state, baseArgs := newClearServeDeps(t)
	baseArgs[7] = stateDir
	args := append(append([]string(nil), baseArgs...), "--resume", sessionID)
	var clearErr error
	deps.serveHTTP = func(*http.Server, net.Listener) error {
		read := clearThreadRead(t, state.srv)
		clearErr = state.srv.clear(context.Background(), appwire.ThreadClearParams{
			Ref:                read.Thread.Evener.Ref,
			ClientMutationID:   "resume-clear-subagents",
			ExpectedInstanceID: sessionID,
		})
		if clearErr == nil {
			cleared := state.session(0)
			if got := cleared.Meta().Config; !got.DisableSubagents || got.MaxSubagentDepth != 0 {
				t.Errorf("cleared session config = disabled %v depth %d, want disabled with depth 0", got.DisableSubagents, got.MaxSubagentDepth)
			}
		}
		state.srv.shutdown()
		return http.ErrServerClosed
	}
	if err := runServeWithDeps(args, deps); err != nil {
		t.Fatalf("resume and clear: %v", err)
	}
	if clearErr != nil {
		t.Fatalf("clear: %v", clearErr)
	}
}

func TestResumeThenClearKeepsSessionLaunchChoices(t *testing.T) {
	for _, tc := range []struct {
		name       string
		configure  func(*schema.SessionMeta)
		mutationID string
		check      func(*testing.T, *clearTestState)
	}{
		{
			name:       "commit provenance off",
			configure:  func(meta *schema.SessionMeta) { meta.Config.CommitProvenance = commitprovenance.ModeOff },
			mutationID: "resume-clear-provenance",
			check: func(t *testing.T, state *clearTestState) {
				if got := state.session(0).Meta().Config.CommitProvenance; got != commitprovenance.ModeOff {
					t.Errorf("cleared session commit provenance = %q, want %q", got, commitprovenance.ModeOff)
				}
			},
		},
		{
			name:       "worktree dir",
			configure:  func(meta *schema.SessionMeta) { meta.Config.WorktreeDir = "/srv/worktrees" },
			mutationID: "resume-clear-worktree-dir",
			check: func(t *testing.T, state *clearTestState) {
				if got := state.session(0).Meta().Config.WorktreeDir; got != "/srv/worktrees" {
					t.Errorf("cleared session worktree_dir = %q, want %q", got, "/srv/worktrees")
				}
			},
		},
		{
			name: "subagents disabled",
			configure: func(meta *schema.SessionMeta) {
				meta.Config.DisableSubagents = true
				meta.Config.MaxSubagentDepth = 0
			},
			mutationID: "resume-clear-subagents",
			check: func(t *testing.T, state *clearTestState) {
				cleared := state.session(0)
				if got := cleared.Meta().Config; !got.DisableSubagents || got.MaxSubagentDepth != 0 {
					t.Errorf("cleared session config = disabled %v depth %d, want disabled with depth 0", got.DisableSubagents, got.MaxSubagentDepth)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
			seedResumableSession(t, stateDir, sessionID, sessionID)
			meta, err := schema.LoadSessionMeta(stateDir, sessionID)
			if err != nil {
				t.Fatalf("load seeded session: %v", err)
			}
			tc.configure(&meta)
			if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
				t.Fatalf("save seeded session: %v", err)
			}

			deps, state, baseArgs := newClearServeDeps(t)
			baseArgs[7] = stateDir
			args := append(append([]string(nil), baseArgs...), "--resume", sessionID)
			var clearErr error
			deps.serveHTTP = func(*http.Server, net.Listener) error {
				read := clearThreadRead(t, state.srv)
				clearErr = state.srv.clear(context.Background(), appwire.ThreadClearParams{
					Ref:                read.Thread.Evener.Ref,
					ClientMutationID:   tc.mutationID,
					ExpectedInstanceID: sessionID,
				})
				if clearErr == nil {
					tc.check(t, state)
				}
				state.srv.shutdown()
				return http.ErrServerClosed
			}
			if err := runServeWithDeps(args, deps); err != nil {
				t.Fatalf("resume and clear: %v", err)
			}
			if clearErr != nil {
				t.Fatalf("clear: %v", clearErr)
			}
		})
	}
}

func TestLegacyMetadataResumePreparesCurrentSessionReference(t *testing.T) {
	installServeScriptedProvider(t, &scriptedProvider{name: "openai"})
	stateDir := t.TempDir()
	const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
	seedResumableSession(t, stateDir, sessionID, sessionID)

	deps := defaultServeDeps()
	deps.ensureConfigDirs = func() error { return nil }
	deps.seedMarketplaces = func(context.Context) error { return nil }
	var cancel context.CancelFunc
	deps.notifyContext = func(ctx context.Context, _ ...os.Signal) (context.Context, context.CancelFunc) {
		ctx, cancel = context.WithCancel(ctx)
		return ctx, cancel
	}
	preparedRef := ""
	prepare := deps.prepareAppIdentity
	deps.prepareAppIdentity = func(sourceID, threadID, ref, transcriptPath string) (server.PreparedAppIdentity, error) {
		preparedRef = ref
		return prepare(sourceID, threadID, ref, transcriptPath)
	}
	deps.serveHTTP = func(*http.Server, net.Listener) error {
		cancel()
		return http.ErrServerClosed
	}
	args := []string{
		"--model", "openai/gpt-test", "--addr", "127.0.0.1:0",
		"--resume", sessionID, "--dir", t.TempDir(),
		"--state-dir", stateDir, "--run-dir", t.TempDir(),
	}
	if err := runServeWithDeps(args, deps); err != nil {
		t.Fatalf("resume old-format session: %v", err)
	}
	if want := "local:" + sessionID; preparedRef != want {
		t.Fatalf("prepared session ref = %q, want %q", preparedRef, want)
	}
}

func TestLegacyClearKeepsTheConversationRefAcrossRestart(t *testing.T) {
	stateDir := t.TempDir()
	const originalSessionID = "02wMz5Txv1C3Hut0M8GCeB"
	seedResumableSession(t, stateDir, originalSessionID, originalSessionID)
	deps, state, baseArgs := newClearServeDeps(t)
	baseArgs[7] = stateDir
	args := append(append([]string(nil), baseArgs...), "--resume", originalSessionID)
	var initialPreparedRef string
	prepare := deps.prepareAppIdentity
	deps.prepareAppIdentity = func(sourceID, threadID, ref, transcriptPath string) (server.PreparedAppIdentity, error) {
		if threadID == originalSessionID {
			initialPreparedRef = ref
		}
		return prepare(sourceID, threadID, ref, transcriptPath)
	}

	var initialPublicRef, clearedPublicRef string
	var oldInstanceID, replacementID string
	var clearErr error
	deps.serveHTTP = func(*http.Server, net.Listener) error {
		oldInstanceID = originalSessionID
		initialRead := clearThreadRead(t, state.srv)
		initialPublicRef = initialRead.Thread.Evener.Ref
		if initialRead.Thread.ID != originalSessionID {
			t.Errorf("initial public instance ID = %q, want restored ID %q", initialRead.Thread.ID, originalSessionID)
		}
		if initialRead.Thread.Evener.Manager {
			t.Error("legacy non-Manager session projected Manager=true")
		}
		clearErr = state.srv.clear(context.Background(), appwire.ThreadClearParams{
			Ref:                initialPublicRef,
			ClientMutationID:   "legacy-clear",
			ExpectedInstanceID: oldInstanceID,
		})
		if clearErr == nil {
			replacement := state.session(0)
			replacementID = replacement.ID()
			cleared := clearThreadRead(t, state.srv)
			clearedPublicRef = cleared.Thread.Evener.Ref
			if cleared.Thread.Evener.Manager {
				t.Error("legacy Clear projection changed non-Manager session to Manager")
			}
		}
		state.srv.shutdown()
		return http.ErrServerClosed
	}
	if err := runServeWithDeps(args, deps); err != nil {
		t.Fatalf("serve legacy session and Clear: %v", err)
	}
	if clearErr != nil {
		t.Fatalf("Clear legacy session: %v", clearErr)
	}
	wantRef := "local:" + originalSessionID
	if initialPreparedRef != wantRef || initialPublicRef != wantRef {
		t.Fatalf("initial prepared/public refs = %q/%q, want %q", initialPreparedRef, initialPublicRef, wantRef)
	}
	if replacementID == "" || replacementID == oldInstanceID {
		t.Fatalf("Clear instance IDs = %q then %q, want a distinct replacement", oldInstanceID, replacementID)
	}
	if clearedPublicRef != wantRef {
		t.Fatalf("public ref after Clear = %q, want %q", clearedPublicRef, wantRef)
	}
	replacementMeta, err := schema.LoadSessionMeta(stateDir, replacementID)
	if err != nil {
		t.Fatalf("load replacement metadata: %v", err)
	}
	if replacementMeta.ID != replacementID {
		t.Fatalf("replacement metadata ID = %q, want %q", replacementMeta.ID, replacementID)
	}

	restartDeps, restartState, _ := newClearServeDeps(t)
	restartArgs := []string{
		"--model", "openai/gpt-test", "--addr", "127.0.0.1:0",
		"--resume", replacementID, "--dir", baseArgs[5],
		"--state-dir", stateDir, "--run-dir", baseArgs[9],
	}
	var restartPreparedRef, restartPublicRef, restartPublicInstanceID string
	restartPrepare := restartDeps.prepareAppIdentity
	restartDeps.prepareAppIdentity = func(sourceID, threadID, ref, transcriptPath string) (server.PreparedAppIdentity, error) {
		restartPreparedRef = ref
		return restartPrepare(sourceID, threadID, ref, transcriptPath)
	}
	restartDeps.serveHTTP = func(*http.Server, net.Listener) error {
		read := clearThreadRead(t, restartState.srv)
		restartPublicRef = read.Thread.Evener.Ref
		restartPublicInstanceID = read.Thread.ID
		if read.Thread.Evener.Manager {
			t.Error("restarted legacy projection changed non-Manager session to Manager")
		}
		restartState.srv.shutdown()
		return http.ErrServerClosed
	}
	if err := runServeWithDeps(restartArgs, restartDeps); err != nil {
		t.Fatalf("restart cleared legacy session: %v", err)
	}
	if restartPreparedRef != wantRef || restartPublicRef != wantRef {
		t.Fatalf("restarted prepared/public refs = %q/%q, want the cleared conversation's %q", restartPreparedRef, restartPublicRef, wantRef)
	}
	if restartPublicInstanceID != replacementID {
		t.Fatalf("restarted public instance ID = %q, want replacement %q", restartPublicInstanceID, replacementID)
	}
}
