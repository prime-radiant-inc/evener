package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/envctx"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/transcriptindex"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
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

// A restored meta.json is untrusted input: a pre-normalization file may carry
// a mixed-case level or disable alias (canonicalized), and a corrupted or
// retired level falls back to unset — resuming with the default beats
// bricking the session or letting garbage reach a provider. A level the
// restored model itself advertises is none of those: the provider takes what
// its own ladder lists, so it survives the sanitize.
func TestRestoreSession_SanitizesReasoningEffort(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		persisted  string
		levels     []string // when set, the restored model advertises exactly these levels
		wantEffort string   // "" means no reasoning control reaches the request
	}{
		// A disable alias canonicalizes to the off level; a level survives
		// its casing; garbage is dropped and the session takes the default
		// every unconfigured session gets (medium, on gpt-5.2's ladder).
		{name: "disable alias canonicalizes to the off level", persisted: "OFF", wantEffort: "none"},
		{name: "mixed-case level canonicalizes", persisted: "High", wantEffort: "high"},
		{name: "garbage falls back to the default", persisted: "ultra", wantEffort: "medium"},
		// A provider-only level survives when the restored model's ladder
		// lists it (gpt-6.3-astra's "persistent"), and still falls back on a
		// model that does not.
		{name: "a level the restored model advertises survives", persisted: "persistent", levels: []string{"persistent", "low", "medium", "high"}, wantEffort: "persistent"},
		{name: "a provider-only level on a model without it falls back", persisted: "persistent", wantEffort: "medium"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			c := llm.NewClient()
			f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("done") })
			c.Register(f)

			meta := schema.SessionMeta{
				// Unpersisted sessions of one process share a state root, and each
				// removes its own work dir when it closes.
				ID:        identifier.MustNewSessionID(),
				ProfileID: "openai",
				Model:     "gpt-5.2",
				Config:    schema.ConfigSnapshot{ReasoningEffort: tc.persisted},
			}
			profile := NewOpenAIProfile("gpt-5.2")
			if tc.levels != nil {
				profile = withEffortLevels(profile, tc.levels...)
			}
			sess, err := RestoreSessionFromMetaWithConfig(c, withTestSessionNamer(c, profile), execenv.NewLocalExecutionEnvironment(dir), meta, RestoreSessionConfig{})
			if err != nil {
				t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
			}
			defer sess.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if _, err := sess.ProcessInput(ctx, "hello", nil); err != nil {
				t.Fatal(err)
			}
			sess.Close()

			reqs := f.Requests()
			if len(reqs) == 0 {
				t.Fatal("no requests recorded")
			}
			got := ""
			if reqs[0].ReasoningEffort != nil {
				got = *reqs[0].ReasoningEffort
			}
			if got != tc.wantEffort {
				t.Fatalf("ReasoningEffort = %q, want %q", got, tc.wantEffort)
			}
		})
	}
}

// The saved effort is judged against the restored model's ladder as the
// launcher's live listing resolved it, so a level only that listing
// advertises survives a restart instead of being cleared.
func TestRestoreSession_KeepsEffortTheLiveListingAdvertises(t *testing.T) {
	t.Parallel()
	const protocolID = "test-proto-agent-restore-live-effort-ladder"
	stagedCodexProtocol(protocolID)
	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(map[string]registry.Provider{
			"codex-plan": {Base: "openai-codex", Protocol: protocolID},
		}),
	)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	client := llm.NewClient(llm.WithRegistry(r))
	for _, inst := range r.Instances() {
		if inst.Name != "codex-plan" {
			client.Register(&fakeAdapter{name: inst.Name})
		}
	}
	profile, err := provider.Resolve(r, "codex-plan/gpt-6-astra")
	if err != nil {
		t.Fatalf("profile: %v", err)
	}
	// The launcher's listing applied a ladder the catalog row lacks.
	r.ApplyLive("codex-plan", []registry.Model{{ID: "gpt-6-astra", Caps: registry.Caps{EffortValues: []string{"persistent", "low", "medium", "high"}}}})
	res, err := r.Resolve("codex-plan/gpt-6-astra")
	if err != nil {
		t.Fatalf("resolve row: %v", err)
	}
	meta := schema.SessionMeta{
		ID:        identifier.MustNewSessionID(),
		ProfileID: "codex-plan",
		Model:     "gpt-reserve",
		Config:    schema.ConfigSnapshot{ReasoningEffort: "persistent"},
	}
	sess, err := RestoreSessionFromMetaWithConfig(client, withTestSessionNamer(client, profile), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{
		StartupModelListing: &StartupModelListing{
			Instance: "codex-plan",
			Listing:  llm.ModelListing{Live: true, Usable: true, Models: []registry.Resolved{res}},
		},
		ResolveProfile: func(ref string) (*provider.Profile, error) {
			return provider.Resolve(r, ref)
		},
	})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer sess.Close()
	if got := sess.ReasoningEffort(); got != "persistent" {
		t.Fatalf("restored reasoning effort = %q, want the level the live listing advertises", got)
	}
}

// A saved level only the live listing advertises outlives a failed listing
// lookup: the catalog row that stands in cannot rule it out, so the choice is
// kept for the next healthy start (requests run at the model's default
// meanwhile) instead of being cleared and persisted for good.
func TestRestoreSession_KeepsAnUnverifiedEffortWhenTheListingLookupFails(t *testing.T) {
	t.Parallel()
	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(map[string]registry.Provider{
			"codex-plan": {Base: "openai-codex"},
		}),
	)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	client := llm.NewClient(llm.WithRegistry(r))
	for _, inst := range r.Instances() {
		adapter := &fakeAdapter{name: inst.Name}
		if inst.Name == "codex-plan" {
			// The instance's listing lookup fails transiently, so restore
			// continues on the catalog row, which cannot judge the saved level.
			adapter.liveModels = func(context.Context) ([]registry.Model, error) {
				return nil, errors.New("listing unavailable")
			}
		}
		client.Register(adapter)
	}
	profile, err := provider.Resolve(r, "codex-plan/gpt-6-astra")
	if err != nil {
		t.Fatalf("profile: %v", err)
	}
	meta := schema.SessionMeta{
		ID:        identifier.MustNewSessionID(),
		ProfileID: "codex-plan",
		Model:     "gpt-6-astra",
		Config:    schema.ConfigSnapshot{ReasoningEffort: "persistent"},
	}
	sess, err := RestoreSessionFromMetaWithConfig(client, withTestSessionNamer(client, profile), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{
		ResolveProfile: func(ref string) (*provider.Profile, error) {
			return provider.Resolve(r, ref)
		},
	})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer sess.Close()
	if got := sess.ReasoningEffort(); got != "persistent" {
		t.Fatalf("restored reasoning effort = %q, want the saved level kept for the next healthy listing", got)
	}
}

// TestRestoreSessionWithModelChange_RevalidatesFallbacksPerEntry pins the
// resume-with-a-different-model fallback contract: the saved list was
// validated against a model the session no longer runs, so the same
// per-entry revalidation a mid-session switch applies runs before the
// all-or-nothing startup check — compatible entries stay, incompatible ones
// drop, and a valid pick no longer strands the session. An ordinary resume
// (the persisted model unchanged) keeps the strict all-or-nothing validation.
func TestRestoreSessionWithModelChange_RevalidatesFallbacksPerEntry(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()

	changed := schema.SessionMeta{
		ID:        "01RESTOREMODELFB0000001",
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Config: schema.ConfigSnapshot{
			ModelFallbacks: []string{"openai/gpt-4o-mini", "anthropic/claude-haiku-test"},
		},
	}
	restored, err := RestoreSessionFromMetaWithConfig(c, withTestSessionNamer(c, newAnthropicProfile("claude-pick")), execenv.NewLocalExecutionEnvironment(t.TempDir()), changed, RestoreSessionConfig{})
	if err != nil {
		t.Fatalf("restore with an explicit model change: %v", err)
	}
	defer restored.Close()
	if got := restored.cfg.ModelFallbacks; len(got) != 1 || got[0] != "anthropic/claude-haiku-test" {
		t.Fatalf("restored model_fallbacks = %v, want only the compatible anthropic/claude-haiku-test", got)
	}
	if got := restored.lastDroppedModelFallbacks; len(got) != 1 || got[0] != "openai/gpt-4o-mini" {
		t.Fatalf("dropped fallbacks = %v, want the incompatible openai/gpt-4o-mini surfaced in the session diagnostics", got)
	}

	ordinary := schema.SessionMeta{
		ID:        "01RESTOREMODELFB0000002",
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Config: schema.ConfigSnapshot{
			ModelFallbacks: []string{"anthropic/claude-haiku-test"},
		},
	}
	if _, err := RestoreSessionFromMetaWithConfig(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(t.TempDir()), ordinary, RestoreSessionConfig{}); err == nil {
		t.Fatal("ordinary restore accepted a cross-surface fallback, want the strict all-or-nothing validation")
	}
}

// TestRestoreWithModelChangeRefusesUnlistedPick pins that an explicit pick on
// a resume faces the same live-listing membership judgment the live setter
// applies: a model that resolves in the catalog but is absent from the
// instance's usable live listing must refuse the restore before the session
// starts. The hub's launch preflight cannot catch this shape — judging a
// command-backed credential's live listing would run the credential command
// in the hub process — so the restore is the refusal point.
func TestRestoreWithModelChangeRefusesUnlistedPick(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	// The instance's live listing carries the persisted model but not the pick.
	client.Register(newFakeEnumerableAdapter("openai", "gpt-5.2"))
	meta := schema.SessionMeta{
		ID:        "01PICKLIVEMEMBERSHIP001",
		ProfileID: "openai",
		Model:     "gpt-5.2",
		TurnCount: 1,
	}
	_, err := RestoreSessionFromMetaWithConfig(
		client,
		withTestSessionNamer(client, NewOpenAIProfile("gpt-9.9-unlisted")),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		meta,
		RestoreSessionConfig{},
	)
	if err == nil {
		t.Fatal("restore accepted a picked model the instance's live listing does not carry, want the pick refused before the session starts")
	}
}

// TestRestoreWithSelectedSavedModelRefusesUnlistedPick pins the picker's
// re-selection shape: the web picker submits its row even when it equals the
// saved model, so an explicit selection runs the membership judgment on the
// identity it selected — the instance's usable live listing may have dropped
// a model the static catalog still offers. An ordinary resume that supplies
// no model keeps the fail-open form.
func TestRestoreWithSelectedSavedModelRefusesUnlistedPick(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	// The instance's usable live listing no longer carries the saved model.
	client.Register(newFakeEnumerableAdapter("openai", "gpt-5.5"))
	meta := schema.SessionMeta{
		ID:        "01PICKSAVEDMODELUNLIST01",
		ProfileID: "openai",
		Model:     "gpt-5.2",
		TurnCount: 1,
	}
	_, err := RestoreSessionFromMetaWithConfig(
		client,
		withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		meta,
		RestoreSessionConfig{SelectedModel: true},
	)
	if err == nil {
		t.Fatal("re-selecting the saved model accepted a pick the instance's live listing no longer carries, want the restore refused")
	}
	relived, err := RestoreSessionFromMetaWithConfig(
		client,
		withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		meta,
		RestoreSessionConfig{},
	)
	if err != nil {
		t.Fatalf("ordinary resume without a model was refused: %v", err)
	}
	relived.Close()
}

// TestRestorePersistsModelChangeBeforeAck pins that the picked model reaches
// meta.json during the restore itself: the fold acknowledges the pick when
// the resumed daemon reports ready, so a daemon that exits before the next
// periodic save must not leave the acknowledged choice reverted on the next
// resume. The live setter's switch already flushes meta on commit
// (applyModelSwitch); the restore earns the same durability.
func TestRestorePersistsModelChangeBeforeAck(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	client := llm.NewClient()
	meta := schema.SessionMeta{
		ID:        "01PICKPERSISTBEFOREACK01",
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Name:      "Prior session",
		TurnCount: 1,
	}
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatalf("seed the dead daemon's meta: %v", err)
	}
	history := []schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.User("prior task"))}
	transcripttest.SeedTranscript(t, stateDir, meta, history...)
	restored, err := RestoreSessionFromMetaWithConfig(
		client,
		withTestSessionNamer(client, NewOpenAIProfile("gpt-5.5-picked")),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		meta,
		RestoreSessionConfig{StateDir: stateDir},
	)
	if err != nil {
		t.Fatalf("restore on the picked model: %v", err)
	}
	defer restored.Close()
	// The daemon dies before any periodic save or a graceful close's flush:
	// the ack must not depend on either. What is on disk right now is what a
	// subsequent resume would read.
	persisted, err := schema.LoadSessionMeta(stateDir, meta.ID)
	if err != nil {
		t.Fatalf("reload meta after the exit: %v", err)
	}
	if persisted.Model != "gpt-5.5-picked" {
		t.Fatalf("persisted model after the exit = %q, want the acknowledged pick gpt-5.5-picked", persisted.Model)
	}
	// The next resume lands on the pick instead of silently reverting it.
	relived, err := RestoreSessionFromMetaWithConfig(
		client,
		withTestSessionNamer(client, NewOpenAIProfile(persisted.Model)),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		persisted,
		RestoreSessionConfig{StateDir: stateDir},
	)
	if err != nil {
		t.Fatalf("resume after the exit: %v", err)
	}
	defer relived.Close()
	if relived.profile.Model() != "gpt-5.5-picked" {
		t.Fatalf("resumed model = %q, want the acknowledged pick", relived.profile.Model())
	}
}

// TestRestoreMeasurementSeedsOnlyForTheSavedTarget drives the resume path the
// contextmgr tests only split up: a restored session seeds the saved input count
// when it resumes on the target that produced it, and drops it when the resume
// switches models.
func TestRestoreMeasurementSeedsOnlyForTheSavedTarget(t *testing.T) {
	const saved = 5000
	for _, tc := range []struct {
		name       string
		resume     string
		wantSeeded bool
	}{
		{name: "same target", resume: "gpt-5.2", wantSeeded: true},
		{name: "different model", resume: "gpt-5.2-mini", wantSeeded: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			sess := newSession(t, withStateDir(stateDir), withSteps(func(llm.Request) llm.Response {
				resp := agenttest.FinalResponse("done")
				resp.Usage.InputTokens = saved
				return resp
			}))
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if _, err := sess.ProcessInput(ctx, "hi", nil); err != nil {
				t.Fatalf("ProcessInput: %v", err)
			}
			meta := sess.Meta()
			if meta.LastInputTokens != saved {
				t.Fatalf("meta LastInputTokens = %d, want %d", meta.LastInputTokens, saved)
			}
			if meta.LastInputMeasuredLen == nil || meta.LastInputAnchor == "" || meta.LastInputTarget == "" {
				t.Fatalf("meta did not persist the measurement prefix: len=%v anchor=%q target=%q", meta.LastInputMeasuredLen, meta.LastInputAnchor, meta.LastInputTarget)
			}
			sess.Close()

			client := llm.NewClient()
			client.Register(newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("again") }))
			restored, err := RestoreSessionFromMetaWithConfig(client, withTestSessionNamer(client, NewOpenAIProfile(tc.resume)), execenv.NewLocalExecutionEnvironment(stateDir), meta, RestoreSessionConfig{
				StateDir: stateDir,
				testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
			})
			if err != nil {
				t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
			}
			defer restored.Close()

			metrics, _ := restored.ContextStatus()
			if tc.wantSeeded {
				if metrics.Used <= saved {
					t.Fatalf("ContextStatus after restore = %d, want more than the saved %d: the reply appended after the measured prefix was not priced on top of it", metrics.Used, saved)
				}
				if metrics.Used > saved+64 {
					t.Fatalf("ContextStatus after restore = %d, want at most %d: the restored history was re-estimated on top of the saved count", metrics.Used, saved+64)
				}
				return
			}
			if metrics.Used >= saved {
				t.Fatalf("ContextStatus after a model switch = %d, want less than the old target's saved %d: a count from another model was inherited", metrics.Used, saved)
			}
		})
	}
}

// A recovery rerun runs a crashed input again under its TurnID without
// recording its user input again, so only the transcript's reopen marker
// separates its rounds from the crashed attempt. A failed rerun without a
// pending ask rests idle both live and after restore.
func TestRestoreRerunAfterStopBlockRestsIdle(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// The first attempt offers a visible reply; a Stop hook
	// sends the input on, and the process dies with the next round in flight.
	inSecondRound := make(chan struct{})
	var calls atomic.Int32
	first := newSessionScriptAdapter("openai")
	first.otherwise = func(ctx context.Context, req llm.Request) (llm.Response, error) {
		if len(req.Tools) == 0 {
			// The session namer, not the turn.
			return llm.Response{Message: llm.Assistant("a name")}, nil
		}
		if calls.Add(1) == 1 {
			return quietYieldResponse("blocked", `{"content":"which?"}`), nil
		}
		close(inSecondRound)
		<-ctx.Done()
		return llm.Response{}, ctx.Err()
	}
	c := llm.NewClient()
	c.Register(first)
	crashed, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	stop := hooks.NewRunner(nil, "")
	stop.Add(plugin.HookStop, plugin.RegisteredHook{Matcher: "*", Type: "command", Command: `printf '%s' '{"decision":"block","reason":"keep going"}'`, Timeout: 5})
	crashed.hookRunner = stop
	started, err := crashed.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "cm-crashed",
		Input:            []appwire.InputItem{{Type: "text", Text: "merge it?"}},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	go func() { _, _, _ = crashed.ProcessClientMutationStart(ctx, nil) }()
	select {
	case <-inSecondRound:
	case <-ctx.Done():
		t.Fatal("the first attempt never reached its second round")
	}
	// The crash image: the state directory as the dying process left it.
	crashDir := filepath.Join(t.TempDir(), "crashed")
	copyCrashImage(t, dir, crashDir)
	cancel()
	crashed.Close()

	// The restarted process reruns the input; the rerun fails before
	// accepting any communicate.
	failing := newSessionScriptAdapter("openai")
	failing.otherwise = func(context.Context, llm.Request) (llm.Response, error) {
		return llm.Response{}, errors.New("provider unavailable")
	}
	rerun := restoreReopenSession(t, crashDir, crashed.ID(), failing)
	runCtx, runCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer runCancel()
	if _, ran, _ := rerun.ProcessClientMutationStart(runCtx, nil); !ran {
		t.Fatal("the restored process did not rerun the crashed input")
	}
	if got := rerun.State(); got != SessionIdle {
		t.Fatalf("live state after the failed rerun = %q, want idle", got)
	}
	reopened := slices.ContainsFunc(transcriptTurnsOf(t, rerun), func(turn schema.Turn) bool {
		return turn.Kind == schema.TurnReopen && turn.TurnID == started.Turn.ID
	})
	if !reopened {
		t.Fatal("the rerun recorded no reopen marker for the crashed turn")
	}
	rerun.Close()

	again := restoreReopenSession(t, crashDir, crashed.ID(), newSessionScriptAdapter("openai"))
	if got := again.State(); got != SessionIdle {
		t.Fatalf("restored state = %q, want idle: the latest attempt accepted no communicate", got)
	}
}

// A call cut off with its process has no result in the transcript, and the
// rerun of its turn goes on to other rounds. The person and the model must
// keep the same account of it, then and after every later restart: the history
// clients read says interrupted, and every model request answers the call with
// a failure.
func TestACallCutOffByACrashStaysInterruptedAfterItsTurnRunsAgain(t *testing.T) {
	t.Parallel()
	const callID = "cut-off-call"
	dir := t.TempDir()
	toolRunning := make(chan struct{})
	releaseTool := make(chan struct{})
	first := newSessionScriptAdapter("openai")
	first.otherwise = func(_ context.Context, req llm.Request) (llm.Response, error) {
		if len(req.Tools) == 0 {
			// The session namer, not the turn.
			return llm.Response{Message: llm.Assistant("a name")}, nil
		}
		return agenttest.ToolCallResponse(llm.ToolCallData{ID: callID, Name: "hold", Arguments: []byte(`{}`), Type: "function"}), nil
	}
	c := llm.NewClient()
	c.Register(first)
	crashed, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if err := crashed.reg.Register(tool.RegisteredTool{
		Definition: llm.ToolDefinition{Name: "hold", Description: "holds its call open", Parameters: map[string]any{"type": "object", "properties": map[string]any{}}},
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			close(toolRunning)
			<-releaseTool
			return "too late", nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := crashed.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "cm-cut-off",
		Input:            []appwire.InputItem{{Type: "text", Text: "run the tool"}},
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	go func() { _, _, _ = crashed.ProcessClientMutationStart(ctx, nil) }()
	select {
	case <-toolRunning:
	case <-ctx.Done():
		t.Fatal("the tool never ran")
	}
	// The crash image: the state directory as the dying process left it.
	crashDir := filepath.Join(t.TempDir(), "crashed")
	copyCrashImage(t, dir, crashDir)
	cancel()
	close(releaseTool)
	crashed.Close()

	for i, accept := range []string{"", "cm-after-a-later-restart"} {
		var requests [][]llm.Message
		answering := newSessionScriptAdapter("openai")
		answering.otherwise = func(_ context.Context, req llm.Request) (llm.Response, error) {
			if len(req.Tools) == 0 {
				return llm.Response{Message: llm.Assistant("a name")}, nil
			}
			requests = append(requests, slices.Clone(req.Messages))
			return agenttest.CommunicateResponse(true, "done"), nil
		}
		restored := restoreReopenSession(t, crashDir, crashed.ID(), answering)
		if accept != "" {
			if _, err := restored.AcceptClientMutationStart(appwire.TurnStartParams{
				ClientMutationID: accept,
				Input:            []appwire.InputItem{{Type: "text", Text: "go on"}},
			}); err != nil {
				t.Fatal(err)
			}
		}
		if _, ran, err := restored.ProcessClientMutationStart(context.Background(), nil); !ran || err != nil {
			t.Fatalf("restart %d ran = %v, %v, want its turn run", i+1, ran, err)
		}
		restored.Close()

		if len(requests) == 0 {
			t.Fatalf("restart %d made no model request", i+1)
		}
		for _, messages := range requests {
			answers := 0
			for _, message := range messages {
				for _, part := range message.Content {
					if part.ToolResult != nil && part.ToolResult.ToolCallID == callID {
						answers++
						if !part.ToolResult.IsError {
							t.Errorf("restart %d told the model the cut-off call succeeded: %+v", i+1, part.ToolResult)
						}
					}
				}
			}
			if answers != 1 {
				t.Errorf("restart %d answered the cut-off call %d times in a model request, want once", i+1, answers)
			}
		}
		var statuses []string
		for _, item := range indexedItems(t, crashDir, crashed.ID()) {
			if item.CallID == callID {
				statuses = append(statuses, item.Status)
			}
		}
		if !slices.Equal(statuses, []string{appwire.TurnStatusInterrupted}) {
			t.Errorf("after restart %d clients read the cut-off call as %v, want one interrupted", i+1, statuses)
		}
	}
}

// A turn that runs again records the results its cut-off round misses, for
// every tool. Wherever the daemon dies while the turn runs again, the next one
// ends up in the same place: one result for each call, in the transcript and in
// every model request, and a call cut off once reads interrupted from then on.
func TestAReopenedTurnRecordsTheResultsItsCrashCutOff(t *testing.T) {
	const more, end = schema.CommunicateNextSendAndContinue, schema.CommunicateNextSendAndEndTurn
	shell := func(id string) llm.ToolCallData {
		return llm.ToolCallData{ID: id, Name: "shell", Arguments: []byte(`{"command":"true"}`), Type: "function"}
	}
	for name, tc := range map[string]struct {
		round     []llm.ToolCallData
		cut       func(schema.Turn) bool
		delivered map[string]bool
		unknown   []string
	}{
		"a command": {
			round: []llm.ToolCallData{shell("c1")}, cut: recordedKind(schema.TurnAssistant),
			unknown: []string{"c1"},
		},
		"an answer not yet delivered": {
			round: []llm.ToolCallData{sayCall("c1", "the answer", end)}, cut: recordedKind(schema.TurnAssistant),
			unknown: []string{"c1"},
		},
		"a command beside a delivered message": {
			round: []llm.ToolCallData{sayCall("c1", "working on it", more), shell("c2")}, cut: recordedMessage("c1"),
			delivered: map[string]bool{"c1": true}, unknown: []string{"c2"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, adapter := newExecutionSession(t)
			image := crashImageAt(t, s, tc.cut)
			adapter.Script(toolRound(tc.round...))
			acceptStart(t, s, "cm-cut-off")
			if err := runAcceptedInput(s); err != nil {
				t.Fatal(err)
			}
			id := s.ID()
			s.Close()

			// finish restores a crash image and runs its turn to the end, over
			// one more round than the answer. It returns an image of the state
			// after each entry it recorded.
			finish := func(t *testing.T, image string, crashAgain bool) (images []string) {
				t.Helper()
				finishing := newSessionScriptAdapter("openai")
				finishing.otherwise = func(_ context.Context, req llm.Request) (llm.Response, error) {
					if len(req.Tools) == 0 {
						return llm.Response{Message: llm.Assistant("a name")}, nil
					}
					calls := requireOneAnswerPerCall(t, req.Messages)
					next := end
					if calls == len(tc.round) {
						next = more
					}
					return agenttest.ToolCallResponse(sayCall(fmt.Sprintf("c%d", calls+1), "a message", next)), nil
				}
				restored := restoreReopenSession(t, image, id, finishing)
				if crashAgain {
					dir := t.TempDir()
					restored.SetTranscriptRecordedFunc(func(transcript.Record) {
						images = append(images, filepath.Join(dir, fmt.Sprintf("after-%d", len(images)+1)))
						copyCrashImage(t, restored.stateDir, images[len(images)-1])
					})
				}
				if err := runAcceptedInput(restored); err != nil {
					t.Fatal(err)
				}
				turns := transcriptTurnsOf(t, restored)
				restored.Close()

				requireToolOutcomes(t, turns, tc.delivered, tc.unknown)
				messages := make([]llm.Message, 0, len(turns))
				for _, turn := range turns {
					messages = append(messages, turn.Message)
				}
				requireOneAnswerPerCall(t, messages)
				if got := completionsOf(turns, firstInputTurn(t, turns)); !slices.Equal(got, []schema.TurnCompletionStatus{schema.TurnCompleted}) {
					t.Errorf("completions of the cut-off turn = %v, want one completed", got)
				}
				for _, item := range indexedItems(t, image, id) {
					if item.ToolName == "shell" && item.Status != appwire.TurnStatusInterrupted {
						t.Errorf("clients read the cut-off command as %q, want interrupted", item.Status)
					}
				}
				return images
			}
			images := finish(t, image, true)
			if len(images) == 0 {
				t.Fatal("the turn recorded nothing when it ran again")
			}
			for i, image := range images {
				t.Run(fmt.Sprintf("dies again after entry %d", i+1), func(t *testing.T) { finish(t, image, false) })
			}
		})
	}
}

// requireOneAnswerPerCall checks that messages hold exactly one result for each
// tool call in them, and returns the number of calls.
func requireOneAnswerPerCall(t *testing.T, messages []llm.Message) int {
	t.Helper()
	calls, answers := []string{}, map[string]int{}
	for _, message := range messages {
		for _, call := range conversation.AssistantToolCalls(message) {
			calls = append(calls, call.ID)
		}
		for _, part := range message.Content {
			if part.ToolResult != nil {
				answers[part.ToolResult.ToolCallID]++
			}
		}
	}
	for _, id := range calls {
		if answers[id] != 1 {
			t.Errorf("call %s has %d results, want one", id, answers[id])
		}
	}
	return len(calls)
}

// indexedItems reads the newest items of a saved session through the
// transcript index, the way a history read does.
func indexedItems(t *testing.T, stateDir, id string) []appwire.ThreadItem {
	t.Helper()
	index, err := transcriptindex.Open(schema.SessionTranscriptPath(stateDir, id), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = index.Close() }()
	window, err := index.Latest(appwire.TranscriptItemPageLimit)
	if err != nil {
		t.Fatal(err)
	}
	items := make([]appwire.ThreadItem, 0, len(window.Candidates))
	for _, candidate := range window.Candidates {
		items = append(items, candidate.Item)
	}
	return items
}

func restoreReopenSession(t *testing.T, dir, id string, adapter *sessionScriptAdapter) *Session {
	t.Helper()
	meta, err := schema.LoadSessionMeta(dir, id)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	c := llm.NewClient()
	c.Register(adapter)
	restored, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta, RestoreSessionConfig{
		StateDir:       dir,
		LLMRetryPolicy: &llm.RetryPolicy{MaxRetries: 0},
		LLMSleep:       func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	t.Cleanup(restored.Close)
	return restored
}
