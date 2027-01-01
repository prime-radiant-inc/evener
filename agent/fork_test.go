package agent

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/envctx"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/llm"
)

func legacyManagerParent(t *testing.T, stateDir, marker, input string) (id, prompt string, baseline envctx.Snapshot) {
	t.Helper()
	parent := newSession(t, withStateDir(stateDir), withConfig(SessionConfig{
		MaxSubagentDepth: 2, Manager: true, ForceRealIO: true,
		UserInstructionOverride: marker,
		testOnly:                testConfig{skipGitSnapshot: true, noSyncJobStore: true},
	}))
	defer parent.Close()
	parent.appendTurn(schema.TurnUserInput, llm.User(input))
	return parent.ID(), parent.cachedSystemPrompt, parent.Meta().LaunchEnvBaseline
}

func TestUnrestoredLegacyManagerForkAsideDiscardsParentPrompt(t *testing.T) {
	t.Parallel()
	const parentMarker = "LEGACY_MANAGER_ANCESTOR_MARKER_7f12"
	stateDir := t.TempDir()
	parentID, parentPrompt, parentBaseline := legacyManagerParent(t, stateDir, parentMarker, "fork me")

	// Create an ordinary fork from the Manager, then plant the pre-#6959 legacy
	// shape on disk and leave it UNRESTORED (LaunchSystemPrompt == "").
	legacyForkID, err := ForkSession(stateDir, parentID, 1, "legacy fork", "")
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	rewriteLegacyForkHeader(t, stateDir, legacyForkID, parentPrompt)
	legacyMeta, err := schema.LoadSessionMeta(stateDir, legacyForkID)
	if err != nil {
		t.Fatalf("LoadSessionMeta(legacyFork): %v", err)
	}
	staleBaseline := parentBaseline
	staleBaseline.Model = "legacy-unrestored-manager-model"
	legacyMeta.LaunchSystemPrompt = ""
	legacyMeta.LaunchEnvBaseline = staleBaseline
	if err := schema.SaveSessionMeta(stateDir, legacyMeta); err != nil {
		t.Fatalf("SaveSessionMeta(legacyFork): %v", err)
	}

	// Open an aside (--resume-with matching config) from the unrestored legacy fork.
	asideCfg := legacyMeta.Config.Clone()
	asideID, err := AsideSessionWithConfig(stateDir, legacyForkID, asideCfg)
	if err != nil {
		t.Fatalf("AsideSessionWithConfig: %v", err)
	}
	if hdr := sessionHeader(t, stateDir, asideID); hdr.SystemPrompt != "" {
		t.Fatalf("aside of unrestored legacy manager fork copied header prompt %q, want empty", hdr.SystemPrompt)
	}
	asideMeta, err := schema.LoadSessionMeta(stateDir, asideID)
	if err != nil {
		t.Fatalf("LoadSessionMeta(aside): %v", err)
	}
	if asideMeta.LaunchEnvBaseline != (envctx.Snapshot{}) {
		t.Fatalf("aside baseline = %+v, want zero snapshot", asideMeta.LaunchEnvBaseline)
	}

	restored := restorePromptState(t, stateDir, asideMeta, t.TempDir())
	if restored.cachedSystemPrompt == parentPrompt || restored.Meta().LaunchSystemPrompt != restored.cachedSystemPrompt {
		t.Fatalf("restored aside kept parent Manager prompt or failed to persist LaunchSystemPrompt:\n%s", restored.cachedSystemPrompt)
	}
}

func TestRecoveredForkChildRejectsPreRecoveryDescendantHeader(t *testing.T) {
	t.Parallel()
	const managerMarker = "RECOVERED_ANCESTOR_MANAGER_MARKER_5e21"
	stateDir := t.TempDir()
	managerID, managerPrompt, _ := legacyManagerParent(t, stateDir, managerMarker, "fork 1")

	// Fork1 was created from Manager before #6959, then Fork2 was forked from Fork1
	// before #6959 (both headers copied managerPrompt, both LaunchSystemPrompt == "").
	fork1ID, err := ForkSession(stateDir, managerID, 1, "fork1", "")
	if err != nil {
		t.Fatalf("ForkSession(fork1): %v", err)
	}
	rewriteLegacyForkHeader(t, stateDir, fork1ID, managerPrompt)
	fork2ID, err := ForkSession(stateDir, fork1ID, 1, "fork2", "")
	if err != nil {
		t.Fatalf("ForkSession(fork2): %v", err)
	}
	rewriteLegacyForkHeader(t, stateDir, fork2ID, managerPrompt)

	// Resume Fork1 on the new build: it recovers and persists its non-Manager LaunchSystemPrompt.
	fork1Meta, err := schema.LoadSessionMeta(stateDir, fork1ID)
	if err != nil {
		t.Fatalf("LoadSessionMeta(fork1): %v", err)
	}
	restoredFork1 := restorePromptState(t, stateDir, fork1Meta, t.TempDir())
	fork1Prompt := restoredFork1.cachedSystemPrompt
	if fork1Prompt == managerPrompt || restoredFork1.Meta().LaunchSystemPrompt != fork1Prompt {
		t.Fatalf("fork1 did not recover its own non-Manager prompt")
	}
	restoredFork1.Close()

	// Later resume Fork2 (saved pre-recovery with managerPrompt in its header):
	// Fork2 must compare against Fork1's recovered LaunchSystemPrompt and recover too.
	fork2Meta, err := schema.LoadSessionMeta(stateDir, fork2ID)
	if err != nil {
		t.Fatalf("LoadSessionMeta(fork2): %v", err)
	}
	restoredFork2 := restorePromptState(t, stateDir, fork2Meta, t.TempDir())
	if restoredFork2.cachedSystemPrompt == managerPrompt {
		t.Fatalf("fork2 kept stale Manager prompt from pre-recovery header instead of recovering:\n%s", restoredFork2.cachedSystemPrompt)
	}
	if restoredFork2.Meta().LaunchSystemPrompt != restoredFork2.cachedSystemPrompt {
		t.Fatalf("fork2 did not persist recovered LaunchSystemPrompt")
	}
}

func TestForkSession_RestorePreservesAcceptedInputBudget(t *testing.T) {
	t.Parallel()
	stateDir, parentID := transcripttest.BuildParentSession(t)
	parentMeta, err := schema.LoadSessionMeta(stateDir, parentID)
	if err != nil {
		t.Fatalf("LoadSessionMeta(parent): %v", err)
	}
	parentMeta.Config = (SessionConfig{MaxTurns: 7}).toSnapshot()
	if err := schema.SaveSessionMeta(stateDir, parentMeta); err != nil {
		t.Fatalf("SaveSessionMeta(parent): %v", err)
	}

	childID, err := ForkSession(stateDir, parentID, 3, "second task, edited", "")
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	childMeta, err := schema.LoadSessionMeta(stateDir, childID)
	if err != nil {
		t.Fatalf("LoadSessionMeta(child): %v", err)
	}
	if childMeta.AcceptedInputTurns != 2 {
		t.Fatalf("child accepted input turns = %d, want 2", childMeta.AcceptedInputTurns)
	}

	adapter := &agenttest.ScriptedAdapter{
		Provider: "openai",
		Responder: func(llm.Request) llm.Response {
			return agenttest.CommunicateResponse(true, "done")
		},
	}
	client := llm.NewClient()
	client.Register(adapter)
	restored := restoreBudgetSession(t, client, childMeta, stateDir)

	restored.mu.Lock()
	acceptedAtRestore := restored.turns
	restored.mu.Unlock()
	if acceptedAtRestore != 2 {
		t.Fatalf("restored accepted input turns = %d, want 2", acceptedAtRestore)
	}
	rootWarning := expectedBudgetWarning(t, 7, acceptedAtRestore, false)
	if got := countBudgetSteering(budgetHistory(restored), rootWarning); got != 0 {
		t.Fatalf("warning count before first restored input = %d, want 0", got)
	}

	for i := range 5 {
		if _, err := restored.ProcessInput(context.Background(), "continued input", nil); err != nil {
			t.Fatalf("ProcessInput(%d): %v", i+1, err)
		}
		if i == 0 {
			requests := adapter.Requests()
			if len(requests) != 1 || !requestHasExactUserMessage(requests[0], rootWarning) {
				t.Fatalf("first restored request missing five-turn warning: %+v", requests)
			}
		}
	}
	if got := countBudgetSteering(budgetHistory(restored), rootWarning); got != 1 {
		t.Fatalf("warning count after budget use = %d, want 1", got)
	}
	restored.mu.Lock()
	acceptedAtLimit := restored.turns
	restored.mu.Unlock()
	if acceptedAtLimit != 7 {
		t.Fatalf("accepted input turns at limit = %d, want 7", acceptedAtLimit)
	}

	out, err := restored.ProcessInput(context.Background(), "over budget", nil)
	if out != "" {
		t.Fatalf("over-budget output = %q, want empty", out)
	}
	requireBudgetExhaustion(t, err, exhaustedBudgetTurns, 7, false)
	if got := len(adapter.Requests()); got != 5 {
		t.Fatalf("model requests after rejected input = %d, want 5", got)
	}
}

func sessionHeader(t *testing.T, stateDir, id string) transcript.Header {
	t.Helper()
	hdr, _, _, err := transcriptview.ReadTranscript(t.Context(), schema.SessionTranscriptPath(stateDir, id), stateDir)
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscript(%s): %v", id, err)
	}
	return hdr
}

// rewriteLegacyForkHeader rewrites an existing transcript header on disk to
// simulate a pre-#6959 fork whose header copied parentHeader.SystemPrompt
// unconditionally while meta.LaunchSystemPrompt remained empty.
func rewriteLegacyForkHeader(t *testing.T, stateDir, childID string, legacyPrompt string) {
	t.Helper()
	tpath := schema.SessionTranscriptPath(stateDir, childID)
	hdr, entries, _, err := transcriptview.ReadTranscript(t.Context(), tpath, stateDir)
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscript(%s): %v", childID, err)
	}
	hdr.SystemPrompt = legacyPrompt
	if err := os.Remove(tpath); err != nil {
		t.Fatalf("remove transcript: %v", err)
	}
	tw, err := transcript.NewWriter(tpath, hdr)
	if err != nil {
		t.Fatalf("transcript.NewWriter: %v", err)
	}
	for _, entry := range entries {
		if _, err := tw.Record(entry.Turn, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatalf("Record: %v", err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestLegacyMismatchedForkRestoreDiscardsParentPromptAndPersistsChildPrompt(t *testing.T) {
	t.Parallel()
	const parentMarker = "LEGACY_PARENT_PROMPT_MARKER_41a8"
	const childMarker = "LEGACY_CHILD_PROMPT_MARKER_9c3e"

	for _, tc := range []struct {
		name       string
		makeParent func(t *testing.T, stateDir string) (parentID, parentPrompt string, parentBaseline envctx.Snapshot)
		makeChild  func(t *testing.T, stateDir, parentID string) string
		checkChild func(t *testing.T, parentPrompt, childPrompt string)
	}{
		{
			name: "manager",
			makeParent: func(t *testing.T, stateDir string) (string, string, envctx.Snapshot) {
				return legacyManagerParent(t, stateDir, parentMarker, "fork me")
			},
			makeChild: func(t *testing.T, stateDir, parentID string) string {
				childID, err := ForkSession(stateDir, parentID, 1, "forked from manager", "")
				if err != nil {
					t.Fatalf("ForkSession: %v", err)
				}
				return childID
			},
			checkChild: func(t *testing.T, parentPrompt, childPrompt string) {
				if childPrompt == parentPrompt {
					t.Fatalf("restored manager fork kept parent Manager prompt verbatim:\n%s", childPrompt)
				}
			},
		},
		{
			name: "resume-with-plugins-and-agent-changed",
			makeParent: func(t *testing.T, stateDir string) (string, string, envctx.Snapshot) {
				parent := newSession(t, withStateDir(stateDir), withConfig(SessionConfig{
					MaxSubagentDepth: 2, ForceRealIO: true,
					AgentName:               "default",
					PluginDirs:              []string{"/plugins/old"},
					UserInstructionOverride: parentMarker,
					testOnly:                testConfig{skipGitSnapshot: true, noSyncJobStore: true},
				}))
				parent.appendTurn(schema.TurnUserInput, llm.User("aside me"))
				pID, prompt, base := parent.ID(), parent.cachedSystemPrompt, parent.Meta().LaunchEnvBaseline
				parent.Close()
				return pID, prompt, base
			},
			makeChild: func(t *testing.T, stateDir, parentID string) string {
				cfg := (SessionConfig{
					MaxSubagentDepth:        2,
					AgentName:               "other-agent",
					PluginDirs:              []string{"/plugins/fresh"},
					UserInstructionOverride: childMarker,
				}).toSnapshot()
				childID, err := AsideSessionWithConfig(stateDir, parentID, cfg)
				if err != nil {
					t.Fatalf("AsideSessionWithConfig: %v", err)
				}
				return childID
			},
			checkChild: func(t *testing.T, _, childPrompt string) {
				if strings.Contains(childPrompt, parentMarker) || !strings.Contains(childPrompt, childMarker) {
					t.Fatalf("restored --resume-with fork kept parent prompt instead of child prompt:\n%s", childPrompt)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			parentID, parentPrompt, parentBaseline := tc.makeParent(t, stateDir)
			childID := tc.makeChild(t, stateDir, parentID)

			// Plant the pre-#6959 legacy shape on disk: parent's prompt in child header,
			// empty LaunchSystemPrompt, and parent's LaunchEnvBaseline (with a marker model
			// to prove a mismatched parent baseline is ignored on recovery).
			rewriteLegacyForkHeader(t, stateDir, childID, parentPrompt)
			childMeta, err := schema.LoadSessionMeta(stateDir, childID)
			if err != nil {
				t.Fatalf("LoadSessionMeta(child): %v", err)
			}
			staleBaseline := parentBaseline
			staleBaseline.Model = "legacy-mismatched-parent-model"
			childMeta.LaunchSystemPrompt = ""
			childMeta.LaunchEnvBaseline = staleBaseline
			if err := schema.SaveSessionMeta(stateDir, childMeta); err != nil {
				t.Fatalf("SaveSessionMeta(child): %v", err)
			}

			// First restore: discards legacy parent header, renders child's own prompt,
			// persists LaunchSystemPrompt, and seeds child's own LaunchEnvBaseline.
			restored := restorePromptState(t, stateDir, childMeta, t.TempDir())
			childPrompt := restored.cachedSystemPrompt
			tc.checkChild(t, parentPrompt, childPrompt)
			if !restored.systemPromptFrozen {
				t.Fatal("recovered child prompt is not frozen")
			}
			savedMeta := restored.Meta()
			if savedMeta.LaunchSystemPrompt != childPrompt {
				t.Fatalf("LaunchSystemPrompt = %q, want %q", savedMeta.LaunchSystemPrompt, childPrompt)
			}
			if savedMeta.LaunchEnvBaseline.Model == staleBaseline.Model || savedMeta.LaunchEnvBaseline.Model == "" {
				t.Fatalf("LaunchEnvBaseline.Model = %q, want child's own baseline (not stale %q)", savedMeta.LaunchEnvBaseline.Model, staleBaseline.Model)
			}
			restored.Close()

			// Second restore: LaunchSystemPrompt is authoritative over the legacy header
			// that remains on disk, and stays frozen.
			reloadedMeta, err := schema.LoadSessionMeta(stateDir, childID)
			if err != nil {
				t.Fatalf("LoadSessionMeta(reloaded): %v", err)
			}
			restored2 := restorePromptState(t, stateDir, reloadedMeta, t.TempDir())
			if restored2.cachedSystemPrompt != childPrompt || !restored2.systemPromptFrozen {
				t.Fatalf("second restore did not freeze recovered child prompt verbatim:\ngot:\n%s\nwant:\n%s", restored2.cachedSystemPrompt, childPrompt)
			}
			if restored2.Meta().LaunchSystemPrompt != childPrompt {
				t.Fatalf("second restore cleared LaunchSystemPrompt: got %q, want %q", restored2.Meta().LaunchSystemPrompt, childPrompt)
			}
			restored2.Close()

			// Forking the recovered child inherits the recovered child prompt (from
			// LaunchSystemPrompt), NOT the legacy parent prompt still in child's header.
			grandchildID, err := ForkSession(stateDir, childID, 1, "grandchild", "")
			if err != nil {
				t.Fatalf("ForkSession(grandchild): %v", err)
			}
			if hdr := sessionHeader(t, stateDir, grandchildID); hdr.SystemPrompt != childPrompt {
				t.Fatalf("grandchild header prompt = %q, want recovered child prompt %q", hdr.SystemPrompt, childPrompt)
			}
			grandchildMeta, err := schema.LoadSessionMeta(stateDir, grandchildID)
			if err != nil {
				t.Fatalf("LoadSessionMeta(grandchild): %v", err)
			}
			if grandchildMeta.LaunchEnvBaseline != savedMeta.LaunchEnvBaseline {
				t.Fatalf("grandchild baseline = %+v, want %+v", grandchildMeta.LaunchEnvBaseline, savedMeta.LaunchEnvBaseline)
			}
		})
	}
}

// A cross-provider fork regenerates its launch system prompt for the target
// provider on restore instead of keeping the parent's provider-specific prompt
// (including its surface project doc files).
func TestCrossProviderForkRegeneratesProviderPromptOnRestore(t *testing.T) {
	t.Parallel()
	const claudeDocSentinel = "ANTHROPIC_CLAUDE_DOC_SENTINEL_7a2c"
	const agentsDocSentinel = "SHARED_AGENTS_DOC_SENTINEL_4b19"
	stateDir := t.TempDir()
	workDir := t.TempDir()
	writeTestFile(t, filepath.Join(workDir, "AGENTS.md"), agentsDocSentinel)
	writeTestFile(t, filepath.Join(workDir, "CLAUDE.md"), claudeDocSentinel)

	parentClient := llm.NewClient()
	parentClient.Register(&fakeAdapter{name: "openai"})
	parent, err := NewSession(parentClient, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workDir), SessionConfig{
		StateDir:    stateDir,
		ForceRealIO: true,
		testOnly:    testConfig{skipGitSnapshot: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	parent.appendTurn(schema.TurnUserInput, llm.User("start"))
	parentID, parentPrompt := parent.ID(), parent.cachedSystemPrompt
	parent.Close()
	if strings.Contains(parentPrompt, claudeDocSentinel) {
		t.Fatalf("setup: OpenAI parent prompt unexpectedly included CLAUDE.md sentinel")
	}

	childID, err := ForkSession(stateDir, parentID, 1, "continue on anthropic", "", WithForkModel("anthropic", "claude-opus-4-5"))
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	if hdr := sessionHeader(t, stateDir, childID); hdr.SystemPrompt != "" {
		t.Fatalf("cross-provider child header inherited SystemPrompt, want empty for regenerate on restore")
	}
	childMeta, err := schema.LoadSessionMeta(stateDir, childID)
	if err != nil {
		t.Fatalf("LoadSessionMeta(child): %v", err)
	}
	if childMeta.LaunchEnvBaseline != (envctx.Snapshot{}) {
		t.Fatalf("cross-provider child LaunchEnvBaseline = %+v, want zero", childMeta.LaunchEnvBaseline)
	}

	anthropicProfile, err := provider.Resolve(provider.EmbeddedRegistry(), "anthropic/claude-opus-4-5")
	if err != nil {
		t.Fatalf("provider.Resolve(anthropic): %v", err)
	}
	childClient := llm.NewClient()
	childClient.Register(&fakeAdapter{name: "anthropic"})
	restored, err := RestoreSessionFromMetaWithConfig(
		childClient,
		anthropicProfile,
		execenv.NewLocalExecutionEnvironment(workDir),
		childMeta,
		RestoreSessionConfig{
			StateDir: stateDir,
			testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true},
		},
	)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer restored.Close()

	if !restored.systemPromptFrozen || restored.cachedSystemPrompt == parentPrompt {
		t.Fatalf("restored cross-provider fork did not render a fresh frozen prompt (frozen=%t)", restored.systemPromptFrozen)
	}
	if !strings.Contains(restored.cachedSystemPrompt, claudeDocSentinel) || !strings.Contains(restored.cachedSystemPrompt, agentsDocSentinel) {
		t.Fatalf("restored Anthropic fork prompt did not load CLAUDE.md + AGENTS.md:\n%s", restored.cachedSystemPrompt)
	}
	if saved := restored.Meta(); saved.LaunchSystemPrompt != restored.cachedSystemPrompt {
		t.Fatalf("restored child meta LaunchSystemPrompt did not persist regenerated prompt")
	}
}

// restoreSavedSession restores a session from its files on disk, with a model
// that answers every request and records it.
func restoreSavedSession(t *testing.T, stateDir, id string) (*Session, *agenttest.ScriptedAdapter) {
	t.Helper()
	meta, err := schema.LoadSessionMeta(stateDir, id)
	if err != nil {
		t.Fatalf("load session meta: %v", err)
	}
	adapter := &agenttest.ScriptedAdapter{Provider: "openai", Responder: func(llm.Request) llm.Response { return agenttest.FinalResponse("done") }}
	client := llm.NewClient()
	client.Register(adapter)
	sess, err := RestoreSessionFromMeta(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(stateDir), meta, stateDir)
	if err != nil {
		t.Fatalf("restore session: %v", err)
	}
	t.Cleanup(sess.Close)
	return sess, adapter
}

// appendSavedTurn appends a turn to a session's transcript while no session
// runs it.
func appendSavedTurn(t *testing.T, stateDir, id string, turn schema.Turn) {
	t.Helper()
	writer, _, err := transcript.OpenWriterForSession(schema.SessionTranscriptPath(stateDir, id), id)
	if err != nil {
		t.Fatalf("open transcript: %v", err)
	}
	if _, err := writer.Record(turn, transcript.RecordOptions{Door: transcript.DoorDurable}); err != nil {
		t.Fatalf("append turn: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close transcript: %v", err)
	}
}

// Attention a copied prefix still owes belongs to the source session: it wakes
// the source and never the copy. The copy's model reads it with the person's
// next message, and attention the copy is owed itself wakes it as usual.
func TestCopiedSessionLeavesInheritedAttentionToItsSource(t *testing.T) {
	t.Parallel()
	const reportID = "delegate:dlg_source/delivery/1"
	const reportText = `<delegate-notification delegate_id="dlg_source" kind="report">SOURCE_REPORT</delegate-notification>`

	for name, tc := range map[string]struct {
		after []schema.Turn // recorded behind the report before the copy is taken
		copy  func(stateDir, sourceID string) (string, error)
	}{
		"aside": {
			copy: func(stateDir, sourceID string) (string, error) { return AsideSession(stateDir, sourceID) },
		},
		"aside after a compaction": {
			after: []schema.Turn{schema.NewTurn(schema.TurnSummary, llm.User("[CONTEXT SUMMARY]\nearlier work\n[END SUMMARY]"))},
			copy:  func(stateDir, sourceID string) (string, error) { return AsideSession(stateDir, sourceID) },
		},
		"edit fork": {
			after: []schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.User("third task"))},
			copy: func(stateDir, sourceID string) (string, error) {
				id, _, err := ForkSessionAtUserTurn(stateDir, sourceID, 6, "")
				return id, err
			},
		},
		"copy of a copy": {
			copy: func(stateDir, sourceID string) (string, error) {
				id, err := AsideSession(stateDir, sourceID)
				if err != nil {
					return "", err
				}
				return AsideSession(stateDir, id)
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			stateDir, sourceID := transcripttest.BuildParentSession(t)
			report := schema.NewTurn(schema.TurnSteering, llm.User(reportText))
			report.AttentionID = reportID
			for _, turn := range append([]schema.Turn{report}, tc.after...) {
				appendSavedTurn(t, stateDir, sourceID, turn)
			}
			copyID, err := tc.copy(stateDir, sourceID)
			if err != nil {
				t.Fatalf("copy session: %v", err)
			}

			source, _ := restoreSavedSession(t, stateDir, sourceID)
			if wake, _, pending := attentionRailState(source); !wake || pending != 1 {
				t.Errorf("restarted source: wake %t with %d pending, want its report to wake it", wake, pending)
			}

			copied, adapter := restoreSavedSession(t, stateDir, copyID)
			if wake, _, pending := attentionRailState(copied); wake || pending != 0 || copied.sessionWorkPending() {
				t.Errorf("restored copy: wake %t with %d pending, want nothing to start a turn", wake, pending)
			}
			if _, err := copied.ProcessInput(t.Context(), "a question of my own", nil); err != nil {
				t.Fatalf("process the person's message: %v", err)
			}
			if !slices.ContainsFunc(adapter.Requests(), func(req llm.Request) bool {
				carries := func(text string) bool {
					return slices.ContainsFunc(req.Messages, func(m llm.Message) bool { return strings.Contains(m.Text(), text) })
				}
				return carries("SOURCE_REPORT") && carries("a question of my own")
			}) {
				t.Error("no request carried the inherited report together with the person's message")
			}

			armOneRootAttention(t, copied, "dlg_own", "delegate:dlg_own/delivery/1")
			if wake, _, pending := attentionRailState(copied); !wake || pending != 1 {
				t.Errorf("copy's own report: wake %t with %d pending, want it to wake the copy", wake, pending)
			}
			copied.Close()
			restarted, _ := restoreSavedSession(t, stateDir, copyID)
			if wake, _, pending := attentionRailState(restarted); !wake || pending != 1 {
				t.Errorf("restarted copy: wake %t with %d pending, want its own report alone to wake it", wake, pending)
			}
		})
	}
}
