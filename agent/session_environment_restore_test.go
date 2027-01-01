package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/envctx"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func envRestoreConfig(probes *envctx.Probes) testConfig {
	return testConfig{
		skipGitSnapshot:     true,
		minimalSystemPrompt: true,
		noSyncJobStore:      true,
		envProbes:           probes,
	}
}

func envRestoreClient(reply string) *llm.Client {
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", repeatFinalResponse(1, reply)...))
	return client
}

func restorePromptState(t *testing.T, stateDir string, meta schema.SessionMeta, restoreDir string) *Session {
	t.Helper()
	return restoreSession(t, stateDir, meta,
		withRestoreClient(w3init_restoreClient()),
		withRestoreProfile(NewOpenAIProfile("gpt-5.2")),
		withRestoreEnv(execenv.NewLocalExecutionEnvironment(restoreDir)),
		withRestoreConfig(RestoreSessionConfig{
			testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true},
		}),
	)
}

func TestRestoreEnvironmentReconcilesCompactionWithStaleMetadata(t *testing.T) {
	for _, retained := range []string{"none", "full", "diff"} {
		t.Run(retained, func(t *testing.T) {
			now := envctxFixedTime
			branch, pressure := "work", "memory pressure: warn level"
			probes := &envctx.Probes{
				Now:       func() time.Time { return now },
				GitBranch: func(string) string { return branch },
				Memory:    func() string { return pressure },
			}
			dir := t.TempDir()
			compactStarted, releaseCompact := make(chan struct{}), make(chan struct{})
			var releaseOnce, startedOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(releaseCompact) }) }
			t.Cleanup(release)
			s := newScriptedSummaryCompactSession(t, "env-restore-fold", func(llm.Request) llm.Response {
				if retained == "diff" {
					startedOnce.Do(func() { close(compactStarted) })
					<-releaseCompact
				}
				return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nSaved work summary\n[END SUMMARY]")}
			}, withDir(dir), withConfig(SessionConfig{
				StateDir: dir,
				testOnly: envRestoreConfig(probes),
			}))
			if err := s.maybeAppendEnvironmentContext(); err != nil {
				t.Fatal(err)
			}
			stale := *loadMetaForTest(t, s).EnvContext
			seedNumberedSessionHistory(t, s, 8)
			s.contextMgr.PreserveRecentTurns = 1
			if retained == "diff" {
				// The old full context is in the folded prefix. A changed block
				// appended while summarization runs survives in the merged tail.
				done := make(chan error, 1)
				go func() { done <- s.Compact(context.Background()) }()
				select {
				case <-compactStarted:
				case err := <-done:
					t.Fatalf("compaction ended before summary boundary: %v", err)
				}
				now = now.Add(time.Hour)
				if err := s.maybeAppendEnvironmentContext(); err != nil {
					release()
					<-done
					t.Fatal(err)
				}
				release()
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			} else {
				if err := s.Compact(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			if retained == "full" {
				// The new full snapshot omits the now nominal optional fields.
				// Stale metadata still contains their old warning and branch.
				now = now.Add(time.Hour)
				branch, pressure = "", ""
				if err := s.maybeAppendEnvironmentContext(); err != nil {
					t.Fatal(err)
				}
			}
			before := countEnvironmentTurns(s)
			wantBefore := 1
			if retained == "none" {
				wantBefore = 0
			}
			if before != wantBefore {
				t.Fatalf("compaction retained %d environment turns, want %d", before, wantBefore)
			}
			stateDir, cwd := s.stateDir, s.currentEnv().WorkingDirectory()
			s.Close()
			meta := loadMetaForTest(t, s)
			meta.EnvContext = &stale
			if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
				t.Fatal(err)
			}
			restored := restoreSession(t, stateDir, meta,
				withRestoreClient(envRestoreClient("resumed")),
				withRestoreProfile(NewOpenAIProfile("gpt-5.2")),
				withRestoreEnv(execenv.NewLocalExecutionEnvironment(cwd)),
				withRestoreConfig(RestoreSessionConfig{testOnly: envRestoreConfig(probes)}),
			)
			if got, want := restored.envTracker.State().HasSent, retained == "full"; got != want {
				t.Fatalf("restored complete environment = %v, want %v for retained %s", got, want, retained)
			}
			sendOneUserInput(t, restored, "resume")
			wantCount := before
			if retained != "full" {
				wantCount++
			}
			if got := countEnvironmentTurns(restored); got != wantCount {
				t.Fatalf("resumed environment turns = %d, want %d", got, wantCount)
			}
			want := envctx.NewCollector(*probes).Collect(envctx.Inputs{Cwd: cwd, Sandbox: restored.cfg.Sandbox})
			if got := restored.envTracker.State(); !got.HasSent || got.Last != want {
				t.Fatalf("restored environment state = %+v, want complete %+v", got, want)
			}
		})
	}
}

func TestRestoreEnvironmentWithNoRetainedEntriesReemitsFullBlock(t *testing.T) {
	for _, transcriptState := range []string{"missing", "header-only"} {
		t.Run(transcriptState, func(t *testing.T) {
			dir := t.TempDir()
			testCfg := envRestoreConfig(fixedEnvProbes())
			client := envRestoreClient("ok")
			sess := newSession(t,
				withClient(client),
				withDir(dir),
				withStateDir(dir),
				withConfig(SessionConfig{testOnly: testCfg}),
			)
			sendOneUserInput(t, sess, "hello")
			if got := countEnvironmentTurns(sess); got != 1 {
				t.Fatalf("setup environment turns = %d, want 1", got)
			}
			sess.Close()

			meta := loadMetaForTest(t, sess)
			if err := schema.SaveSessionMeta(dir, meta); err != nil {
				t.Fatalf("save stale metadata: %v", err)
			}
			transcriptPath := schema.SessionTranscriptPath(dir, sess.ID())
			writer, entries, err := transcript.OpenWriterForSession(transcriptPath, sess.ID())
			if err != nil {
				t.Fatalf("open setup transcript: %v", err)
			}
			header := writer.Header()
			if err := writer.Close(); err != nil {
				t.Fatalf("close setup transcript: %v", err)
			}
			if len(entries) == 0 {
				t.Fatal("setup transcript unexpectedly has no durable entries")
			}
			switch transcriptState {
			case "missing":
				if err := os.Remove(transcriptPath); err != nil {
					t.Fatalf("remove transcript fixture: %v", err)
				}
			case "header-only":
				body, err := json.Marshal(header)
				if err != nil {
					t.Fatalf("marshal transcript header: %v", err)
				}
				body = append(body, '\n')
				if err := os.WriteFile(transcriptPath, body, 0o644); err != nil {
					t.Fatalf("write header-only transcript fixture: %v", err)
				}
			}

			restored := restoreSession(t, dir, meta,
				withRestoreClient(envRestoreClient("restored")),
				withRestoreProfile(NewOpenAIProfile("gpt-5.2")),
				withRestoreEnv(execenv.NewLocalExecutionEnvironment(dir)),
				withRestoreConfig(RestoreSessionConfig{testOnly: testCfg}),
			)
			sendOneUserInput(t, restored, "again")
			if got := countEnvironmentTurns(restored); got != 1 {
				t.Fatalf("%s restore environment turns = %d, want one newly emitted full block", transcriptState, got)
			}
			state := restored.envTracker.State()
			if !state.HasSent {
				t.Fatalf("%s restore did not persist an environment report", transcriptState)
			}
			restoredMeta := loadMetaForTest(t, restored)
			if restoredMeta.EnvContext == nil || !restoredMeta.EnvContext.HasSent {
				t.Fatalf("%s restore did not checkpoint the emitted environment report: %+v", transcriptState, restoredMeta.EnvContext)
			}
		})
	}
}

func TestRestoreFailureEnvironmentIsSeededWithoutLiveReplay(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	id := sess.ID()
	start, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "restore-environment",
		Input:            []appwire.InputItem{{Type: "text", Text: "restore-input"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, claimed, err := sess.claimClientMutationStart(); err != nil || !claimed {
		t.Fatalf("claim start: claimed=%v err=%v", claimed, err)
	}
	// Persist the failure intent, then stop before recovery has appended any
	// model context or input. Resume owns the remaining durable transaction.
	if err := sess.beginClientMutationFailure("restore-environment", errors.New("fixture failure")); err != nil {
		t.Fatal(err)
	}
	sess.Close()

	restored := restoreQueuePersistTestSession(t, dir, id)
	onDisk, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(restored.stateDir, restored.id), "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
	}
	entries := onDisk.Entries
	environments, inputs := 0, 0
	for _, entry := range entries {
		switch entry.Turn.Kind {
		case schema.TurnEnvironment:
			environments++
			if entry.Turn.StableTurnID == "" || entry.Turn.StableTurnID == start.Turn.ID {
				t.Fatalf("environment identity = %q, runnable identity = %q", entry.Turn.StableTurnID, start.Turn.ID)
			}
		case schema.TurnUserInput:
			if entry.Turn.StableTurnID == start.Turn.ID {
				inputs++
			}
		}
	}
	if environments != 1 || inputs != 1 {
		t.Fatalf("seeded recovery entries: environment=%d input=%d", environments, inputs)
	}
	var observed []events.EventKind
	drained := make(chan struct{})
	restored.ConsumeEventsLossless(func(event events.SessionEvent) {
		observed = append(observed, event.Kind)
	}, func() { close(drained) })
	restored.Close()
	<-drained
	if len(observed) == 0 || observed[0] != events.EventSessionStart {
		t.Fatalf("first restored event must introduce the session; observed %v", observed)
	}
	for _, kind := range observed {
		if kind == events.EventEnvironment {
			t.Fatal("restore replayed environment already present in the seed transcript")
		}
	}
}

func TestColdRestoreReusesSavedSystemPromptVerbatim(t *testing.T) {
	t.Parallel()
	stateDir, promptPath := t.TempDir(), filepath.Join(t.TempDir(), "launch-prompt.md")
	// The prompt opens with the render-failure diagnostic's words, so the
	// restore path proves it keeps a custom prompt that merely starts like the
	// diagnostic instead of discarding it as prose.
	writeTestFile(t, promptPath, "Template rendering failed: a custom launch prompt. LAUNCH_PROMPT_SENTINEL_4f2a")
	fresh := newSession(t, withStateDir(stateDir), withConfig(SessionConfig{SystemPromptFile: promptPath, testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true}}))
	launch := fresh.cachedSystemPrompt
	fresh.Close()
	meta := loadMetaForTest(t, fresh)
	reuse := func() { // the recorded prompt answers regardless of the old path
		r := restorePromptState(t, stateDir, meta, t.TempDir())
		if !r.systemPromptFrozen || r.cachedSystemPrompt != launch || !strings.Contains(launch, "LAUNCH_PROMPT_SENTINEL_4f2a") ||
			len(r.promptSourceLog) != 1 || r.promptSourceLog[0].Label != restoredSystemPromptLabel {
			t.Fatalf("restore (frozen=%t) sources=%+v did not reuse the recorded prompt:\n%s", r.systemPromptFrozen, r.promptSourceLog, r.cachedSystemPrompt)
		}
	}
	_ = os.Remove(promptPath)
	reuse()
	if _, err := NewSession(w3init_restoreClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{SystemPromptFile: promptPath}); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fresh session with a damaged prompt path err = %v, want a read error", err)
	}
	_ = os.Mkdir(promptPath, 0o755)
	reuse()
}

func TestLaunchRenderFailureRecordsNoPromptHeader(t *testing.T) {
	// Not parallel: forceSystemPromptRenderFailure swaps the package-global
	// template renderer.
	stateDir, promptPath := t.TempDir(), filepath.Join(t.TempDir(), "launch-prompt.md")
	writeTestFile(t, promptPath, "OVERRIDE_AFTER_FAILURE_SENTINEL_2d64")
	tpl := executeSystemPromptTemplate
	forceSystemPromptRenderFailure(t)
	sess := newSession(t, withStateDir(stateDir), withConfig(SessionConfig{MaxSubagentDepth: 1,
		SystemPromptFile: promptPath, testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true}}))
	id := sess.ID()
	if hdr := sessionHeader(t, stateDir, id); hdr.SystemPrompt != "" {
		t.Fatalf("transcript header recorded %q after a failed render, want no prompt", hdr.SystemPrompt)
	}
	executeSystemPromptTemplate = tpl
	if warning, failed := sess.refreshSystemPromptCache(sess.env); failed || warning != "" {
		t.Fatalf("recovery render: failed=%v warning=%q", failed, warning)
	}
	if !sess.systemPromptFrozen || !strings.Contains(sess.cachedSystemPrompt, "OVERRIDE_AFTER_FAILURE_SENTINEL_2d64") {
		t.Fatalf("recovery render did not freeze the override:\n%s", sess.cachedSystemPrompt)
	}
	sess.Close()
	meta := loadMetaForTest(t, sess) // pre-freeze shape: prose in meta only
	meta.LaunchSystemPrompt = "Template rendering failed: forced. Please report this bug."
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatalf("SaveSessionMeta: %v", err)
	}
	legacyDir := t.TempDir()
	if r := restorePromptState(t, stateDir, meta, legacyDir); !r.systemPromptFrozen ||
		!strings.Contains(r.cachedSystemPrompt, "OVERRIDE_AFTER_FAILURE_SENTINEL_2d64") || !strings.Contains(r.cachedSystemPrompt, legacyDir) {
		t.Fatalf("recorded failure prose swallowed the override:\n%s", r.cachedSystemPrompt)
	}
}

// The personal AGENTS.md a resumed session reads belongs to whoever restores
// it: a hub passes its own concrete config root on resume exactly as it does
// on spawn, while the snapshot carries whatever was true when the session was
// created — nothing at all for a pre-feature session, a stale root for one
// whose hub moved. An empty override is the restorer's own answer too, not a
// request to keep the snapshot's: a hub with no resolvable config root reads no
// personal doc on resume, matching what Settings reports and what its fresh
// sessions do, and never a path a departed hub left behind.
func TestRestoreSessionAppliesTheAgentsDocOverride(t *testing.T) {
	t.Parallel()
	oldDoc := filepath.Join(t.TempDir(), "old-AGENTS.md")
	for _, tc := range []struct{ override, want string }{
		{override: "", want: ""},
		{override: "/new/AGENTS.md", want: "/new/AGENTS.md"},
	} {
		stateDir := t.TempDir()
		seed := newSession(t,
			withStateDir(stateDir),
			withConfig(SessionConfig{
				AgentsDocPath: oldDoc,
				testOnly:      testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
			}),
		)
		seed.Close()
		meta := loadMetaForTest(t, seed)
		restored := restoreSession(t, stateDir, meta,
			withRestoreClient(w3init_restoreClient()),
			withRestoreProfile(NewOpenAIProfile("gpt-5.2")),
			withRestoreEnv(execenv.NewLocalExecutionEnvironment(t.TempDir())),
			withRestoreConfig(RestoreSessionConfig{
				AgentsDocPath: tc.override,
				testOnly:      testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
			}),
		)
		if got := restored.cfg.AgentsDocPath; got != tc.want {
			t.Errorf("restored AgentsDocPath for override %q = %q, want %q", tc.override, got, tc.want)
		}
	}
}

// A stable delegate restarted from its frozen descriptor reads the personal
// doc of whoever is running the tree now, not the one named when it was
// frozen: after a resume through a hub whose config root moved, a root session
// and its delegates would otherwise load different personal instructions.
func TestFrozenDescriptorTakesTheAgentsDocPathFromTheLiveParent(t *testing.T) {
	t.Parallel()
	frozen := SessionConfig{AgentsDocPath: "/old/AGENTS.md"}.toSnapshot()
	got := subagentConfigFromFrozenDescriptor(frozen, SessionConfig{AgentsDocPath: "/hub/AGENTS.md"})
	if got.AgentsDocPath != "/hub/AGENTS.md" {
		t.Fatalf("frozen-descriptor AgentsDocPath = %q, want the live parent's %q (frozen was %q)", got.AgentsDocPath, "/hub/AGENTS.md", "/old/AGENTS.md")
	}
}

// A frozen-descriptor delegate shares the host-local MCP OAuth credential
// store of the process hosting the tree now, just like StateDir: the snapshot
// cannot carry a runtime root, and a direct CLI delegate must not fall back to
// a different store than its parent.
func TestFrozenDescriptorTakesMCPOAuthStoreRootFromTheLiveParent(t *testing.T) {
	t.Parallel()
	frozen := SessionConfig{MCPOAuthStoreRoot: "/old/mcp-oauth"}.toSnapshot()
	got := subagentConfigFromFrozenDescriptor(frozen, SessionConfig{MCPOAuthStoreRoot: "/live/mcp-oauth"})
	if got.MCPOAuthStoreRoot != "/live/mcp-oauth" {
		t.Fatalf("frozen-descriptor MCPOAuthStoreRoot = %q, want the live parent's %q", got.MCPOAuthStoreRoot, "/live/mcp-oauth")
	}
}

// The third path into a child's config, and the one the two rules above do not
// cover: a stable delegate restarted from its committed descriptor, whose
// snapshot names the path that was true when the delegate was frozen. A hub
// whose config root moved between runs would otherwise leave a resumed root
// session and the delegates it restores on different personal instructions.
func TestRestoredDelegateTakesTheAgentsDocPathFromTheLiveParent(t *testing.T) {
	fixture := newColdDelegateFixtureConfigured(t, "", func(descriptor *delegatestore.Descriptor) {
		descriptor.Config.AgentsDocPath = "/old/AGENTS.md"
	})
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()
	root.cfg.AgentsDocPath = "/hub/AGENTS.md"

	reservation, err := root.delegateController.ReserveStart(rootDelegateActor(root.id), fixture.delegateID)
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	started, err := root.delegateController.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	defer func() {
		_, _ = root.delegateController.FailCommittedRestart(started.lease, delegatePermanentStartFailure(errors.New("test complete"), "construction_failed"))
	}()

	sub, _, err := (delegateRuntime{owner: root}).restoreIdle(started)
	if err != nil {
		t.Fatalf("restoreIdle: %v", err)
	}
	defer sub.sess.discardRestoredCandidate()
	if got := sub.sess.cfg.AgentsDocPath; got != "/hub/AGENTS.md" {
		t.Fatalf("restored delegate AgentsDocPath = %q, want the live parent's %q (the descriptor froze %q)", got, "/hub/AGENTS.md", "/old/AGENTS.md")
	}
}

// --export-atif is json:"-" on SessionConfig, so the saved meta cannot carry it
// into a resumed session. A restoring invocation that asks for a trajectory
// must still get one at Close (#4672).
func TestRestoreSessionExportsATIFWhenTheInvocationAsks(t *testing.T) {
	stateDir := t.TempDir()
	sessionID := "02wMz5Txv5aIxgf9yVdd0N"
	now := time.Unix(1700000000, 0).UTC()
	meta := schema.SessionMeta{
		ID:        sessionID,
		ProfileID: "openai",
		Model:     "gpt-5.2",
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}
	transcripttest.SeedTranscript(t, stateDir, meta, schema.NewTurn(schema.TurnUserInput, llm.User("resume me")))

	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai", liveModels: attemptRecordingLiveModels("openai", "gpt-5.2")})
	exportPath := filepath.Join(t.TempDir(), "trajectory.json")
	restored := restoreSession(t, stateDir, meta,
		withRestoreClient(client),
		withRestoreProfile(NewOpenAIProfile("gpt-5.2")),
		withRestoreEnv(execenv.NewLocalExecutionEnvironment(t.TempDir())),
		withRestoreConfig(RestoreSessionConfig{
			ExportATIFPath: exportPath,
			testOnly:       testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
		}),
	)
	restored.Close()
	if _, err := os.Stat(exportPath); err != nil {
		t.Fatalf("restored session wrote no ATIF trajectory: %v", err)
	}
}
