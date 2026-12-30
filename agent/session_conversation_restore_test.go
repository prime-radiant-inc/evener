package agent

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

func restoreConversationSession(t *testing.T, dir string, meta schema.SessionMeta, client *llm.Client) *Session {
	t.Helper()
	profile := withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2"))
	restored, err := RestoreSessionFromMetaWithConfig(client, profile, execenv.NewLocalExecutionEnvironment(dir), meta, RestoreSessionConfig{StateDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	return restored
}

func TestConversationProvenance_RestoreContinuesCanonicalLineage(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	response := func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(communicateCall("first-output", "first result"))
	}
	first := newSession(t, withConfig(minimalTestSessionConfig(t)), withStateDir(dir), withSteps(response))
	sendOneUserInput(t, first, "restore-original-713")
	entries := transcripttest.ReadPersistedEntries(t, dir, first.ID())
	var original *schema.ConversationOutputProvenance
	for _, entry := range entries {
		if entry.Turn.Kind == schema.TurnCommunicate {
			original = entry.Turn.ConversationProvenance
		}
	}
	if original == nil {
		t.Fatal("original durable output has no provenance")
	}
	first.Close()
	meta := loadMetaForTest(t, first)
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
		if !agenttest.RequestContainsUserMarker(req, "restore-original-713") || !agenttest.RequestContainsUserMarker(req, "restore-new-923") {
			t.Fatal("restore request lost input history")
		}
		return agenttest.ToolCallResponse(communicateCall("restored-output", "restored result"))
	}))
	restored := restoreConversationSession(t, dir, meta, client)
	defer restored.Close()
	sendOneUserInput(t, restored, "restore-new-923")
	entries = transcripttest.ReadPersistedEntries(t, dir, first.ID())
	found := false
	for _, entry := range entries {
		if p := entry.Turn.ConversationProvenance; entry.Turn.Kind == schema.TurnAssistant && p != nil && p.RequestID != original.RequestID {
			found = true
			if p.RunGeneration <= original.RunGeneration {
				t.Errorf("restore reused run generation: old=%d new=%d", original.RunGeneration, p.RunGeneration)
			}
			node := entry.Turn.ConversationFrontier
			if node == nil || node.BaseID != original.FrontierID || len(node.AddedInputs) != 1 {
				t.Errorf("restore rewrote cumulative frontier instead of extending canonical lineage: %+v", node)
			}
		}
	}
	if !found {
		t.Fatal("restored provider output was not durably committed")
	}
}

func TestConversationProvenance_InvalidRestoreIsUnknown(t *testing.T) {
	for _, node := range []*schema.ConversationFrontier{
		{ID: "f", BaseID: "missing"},
		{ID: "f", BaseID: "f"},
		{ID: "f", RemovedInputs: []string{"absent"}},
		{ID: "f", AddedInputs: []string{"a", "a"}},
	} {
		s := &Session{id: "owner"}
		s.restoreConversation(slices.All([]transcript.Entry{{Turn: schema.Turn{Kind: schema.TurnAssistant, ConversationFrontier: node, ConversationProvenance: &schema.ConversationOutputProvenance{Version: 1, InstanceID: "owner", RunGeneration: 1, RequestID: "req", FrontierID: "f"}}}}))
		if state := s.ConversationProvenance(); state.Authoritative {
			t.Errorf("corrupt canonical lineage restored as authoritative: %+v", node)
		}
	}
}

func TestConversationProvenance_EffectiveFoldCoverage(t *testing.T) {
	valid := schema.Turn{Kind: schema.TurnSummary, ConversationCoverageRef: "summary", ConversationFrontier: &schema.ConversationFrontier{ID: "summary", AddedInputs: []string{"input"}}}
	t.Run("superseded intermediate marker", func(t *testing.T) {
		s := &Session{id: "owner", history: []schema.Turn{valid}}
		s.restoreConversation(slices.All([]transcript.Entry{{Turn: schema.Turn{Kind: schema.TurnCheckpoint}}, {Turn: valid}}))
		s.stageConversationInputs(s.history)
		if state := s.ConversationProvenance(); !state.Authoritative || len(s.conversation.preparedInputs) != 1 {
			t.Fatalf("superseded checkpoint poisoned valid effective summary: %+v", state)
		}
	})
	for _, ref := range []string{"", "missing"} {
		t.Run("effective ref="+ref, func(t *testing.T) {
			s := &Session{id: "owner", history: []schema.Turn{{Kind: schema.TurnSummary, ConversationCoverageRef: ref}}}
			s.restoreConversation(slices.All([]transcript.Entry{{Turn: valid}}))
			s.stageConversationInputs(s.history)
			if state := s.ConversationProvenance(); state.Authoritative {
				t.Fatalf("effective summary with missing coverage synthesized known-empty: %+v", state)
			}
		})
	}
}

func TestConversationProvenance_RealFoldPreservesCoveredInputs(t *testing.T) {
	t.Parallel()
	s := newScriptedSummaryCompactSession(t, "conversation-fold-cheap", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nOriginal request remains relevant.\n[END SUMMARY]")}
	}, withConfig(minimalTestSessionConfig(t)), withStateDir(t.TempDir()))
	s.client.Register(newFakeAdapter("openai", func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(communicateCall("before-fold", "before fold"))
	}))
	sendOneUserInput(t, s, "original-fold-input-612")
	s.mu.Lock()
	original := slices.Clone(s.conversation.inputs)
	s.mu.Unlock()
	if len(original) != 1 {
		t.Fatalf("original consumed inputs = %v", original)
	}
	forceRealRoundSummaryFold(t, s, 0.5, 0.85)
	var rt events.RoundTimings
	if _, err := s.prepareModelRequestWithError(context.Background(), 2, &rt); err != nil {
		t.Fatal(err)
	}
	entries := transcripttest.ReadPersistedEntries(t, s.stateDir, s.ID())
	marker := false
	for _, e := range entries {
		if e.Turn.Kind == schema.TurnSummary {
			marker = true
		}
	}
	if !marker {
		t.Fatal("real summarizer did not commit a summary")
	}
	s.mu.Lock()
	coverage := slices.Clone(s.conversation.preparedInputs)
	s.mu.Unlock()
	if !slices.Equal(coverage, original) {
		t.Fatalf("actual post-fold request lost original input coverage: got=%v want=%v", coverage, original)
	}
}

func TestConversationProvenance_FoldThenRestorePreservesEligibility(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := newScriptedSummaryCompactSession(t, "conversation-restored-fold", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nFour original requests remain relevant.\n[END SUMMARY]")}
	}, withConfig(minimalTestSessionConfig(t)), withStateDir(dir))
	response := func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(communicateCall("fold-result", "result"))
	}
	s.client.Register(newFakeAdapter("openai", agenttest.RepeatSteps(response, 4)...))
	for i := range 4 {
		sendOneUserInput(t, s, fmt.Sprintf("actual-fold-input-%d", i))
	}
	original := s.ConversationProvenance().AdmittedInputs
	if len(original) != 4 {
		t.Fatalf("real admissions=%v", original)
	}
	s.elicitNoteFn = func(context.Context, []schema.Turn) (string, error) { return "", nil }
	s.contextMgr.CheckpointThreshold = 2
	s.contextMgr.SummarizeThreshold = 0.5
	s.contextMgr.PreserveRecentTurns = 0
	forcePressureAbove(t, s, 0.92)
	var timings events.RoundTimings
	if _, err := s.prepareModelRequestWithError(context.Background(), 5, &timings); err != nil {
		t.Fatal(err)
	}
	marker := false
	for _, entry := range transcripttest.ReadPersistedEntries(t, dir, s.ID()) {
		marker = marker || entry.Turn.Kind == schema.TurnSummary
	}
	if !marker {
		t.Fatal("real admitted history was not summarized")
	}
	s.Close()
	meta := loadMetaForTest(t, s)
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", response))
	restored := restoreConversationSession(t, dir, meta, client)
	defer restored.Close()
	sendOneUserInput(t, restored, "post-fold-restore-input")
	state := restored.ConversationProvenance()
	ids, ok := appwire.ResolveConversationFrontier(state, state.ConsumedFrontierID)
	if !ok || len(ids) != 5 {
		t.Fatalf("restored actual request lost summarized coverage: state=%+v ids=%v", state, ids)
	}
	for _, id := range original {
		if !slices.Contains(ids, id) {
			t.Fatalf("restored request lost original admission %s", id)
		}
	}
	var output *appwire.ConversationOutputProvenance
	for index, entry := range transcripttest.ReadPersistedEntries(t, dir, s.ID()) {
		if item, ok := apptranscript.CommunicateItem(entry.Turn.TurnID, index, entry.Turn); ok {
			output = item.ConversationProvenance
		}
	}
	if !appwire.ConversationOutputEligible(state, output) {
		t.Fatal("restored committed communicate was not eligible after consuming all inputs")
	}
}
