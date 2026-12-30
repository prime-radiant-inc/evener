package agent

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/model"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/naming"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

func userRoleTextMessages(msgs []llm.Message) []string {
	var out []string
	for _, m := range msgs {
		if m.Role != llm.RoleUser {
			continue
		}
		if text := m.Text(); text != "" {
			out = append(out, text)
		}
	}
	return out
}

func hasToolCallNamed(msgs []llm.Message, name string) bool {
	for _, m := range msgs {
		for _, p := range m.Content {
			if p.Kind == llm.ContentToolCall && p.ToolCall != nil && p.ToolCall.Name == name {
				return true
			}
		}
	}
	return false
}

func hasToolResultNamed(msgs []llm.Message, name string) bool {
	for _, m := range msgs {
		for _, p := range m.Content {
			if p.Kind == llm.ContentToolResult && p.ToolResult != nil && p.ToolResult.Name == name {
				return true
			}
		}
	}
	return false
}

func agentNoteCall(note string) llm.ToolCallData {
	args, _ := json.Marshal(map[string]string{"content": note})
	return llm.ToolCallData{ID: "call-1", Name: "notes_agent_set", Arguments: args}
}

func appendAgentNoteRound(t *testing.T, s *Session, note, anchor string) {
	t.Helper()
	call := agentNoteCall(note)
	message := agenttest.ToolCallResponse(call).Message
	if anchor == "" {
		s.appendTurn(schema.TurnAssistant, message)
	} else {
		s.mu.Lock()
		s.history = append(s.history, newResponsesAnchorTurn(anchor, message))
		s.mu.Unlock()
	}
	out := notesToolExec(t.Context(), t, s, call.ID, call.Name, map[string]any{"content": note})
	s.appendTurn(schema.TurnToolResults, llm.ToolResultNamed(call.ID, call.Name, out, false))
}

func newResponsesAnchorTurn(suffix string, message llm.Message) schema.Turn {
	turn := schema.NewTurn(schema.TurnAssistant, message)
	turn.ResponseID = "resp_anchor_" + suffix
	turn.ResponseIDHash = "hash_anchor_" + suffix
	turn.ResponseEndpoint = "responses"
	turn.ResponseStorageScopeFingerprint = "scope_" + suffix
	turn.ResponseRequestFingerprint = "req_fp_" + suffix
	turn.ResponseContextMarker = "cont-ctx-v2"
	return turn
}

func TestAgentNotesAndURLToolsKeepTranscriptRowWhileSuppressingModelSelfEcho(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	workDir := t.TempDir()
	const (
		agentNoteSentinel = "opaque-agent-note-701\nNow: step1\nNext: step2"
		urlSentinel       = "https://opaque-702.test/doc"
		labelSentinel     = "opaque-label-702"
	)

	var s *Session
	c, adapter := agenttest.OpenAIClient(func(_ llm.Request) llm.Response {
		args, _ := json.Marshal(map[string]any{"content": agentNoteSentinel, "intent": "setting agent note"})
		return agenttest.ToolCallResponse(llm.ToolCallData{ID: "call-note-1", Name: "notes_agent_set", Arguments: args})
	}, func(_ llm.Request) llm.Response {
		args, _ := json.Marshal(map[string]any{"url": urlSentinel, "label": labelSentinel, "intent": "adding url"})
		return agenttest.ToolCallResponse(llm.ToolCallData{ID: "call-url-add-2", Name: "urls_add", Arguments: args})
	}, func(req llm.Request) llm.Response {
		var addedID string
		for _, m := range req.Messages {
			for _, p := range m.Content {
				if p.Kind == llm.ContentToolResult && p.ToolResult != nil && p.ToolResult.Name == "urls_add" {
					text, _ := p.ToolResult.Content.(string)
					if urls := s.Meta().SessionURLs; len(urls) == 1 && strings.Contains(text, urls[0].ID) {
						addedID = urls[0].ID
					}
				}
			}
		}
		args, _ := json.Marshal(map[string]any{"id": addedID, "intent": "removing url"})
		return agenttest.ToolCallResponse(llm.ToolCallData{ID: "call-url-rm-3", Name: "urls_remove", Arguments: args})
	}, func(_ llm.Request) llm.Response {
		return agenttest.ToolCallResponse(agenttest.CommunicateCall("call-comm-4", "done"))
	})

	s, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workDir), SessionConfig{StateDir: stateDir})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(s.Close)
	seedNamingState(s, "Test Session", naming.SourceUser)

	if _, err := s.ProcessInput(t.Context(), "start", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	requests := adapter.Requests()
	if len(requests) != 4 {
		t.Fatalf("provider requests = %d, want 4", len(requests))
	}

	// 1. s.history and the persisted transcript must retain all 3 TurnNotesContext turns,
	// and apptranscript.ProjectTurn must project each one to ThreadItemEventKindNotesContext.
	histCopy := residentHistoryCopy(s)
	// A turn past the preserve tail carries a stub between turns, so the
	// projection below reads the history hydrated.
	histCopy = s.hydration.HydrateTurnsBestEffort(s.TranscriptPath(), s.stateDir, histCopy)
	reg := apptranscript.NewToolCallRegistry()
	notesTurnsInHistory := 0
	for i, turn := range histCopy {
		if turn.Kind == schema.TurnToolResults {
			for _, p := range turn.Message.Content {
				if p.ToolResult != nil && p.ToolResult.IsError {
					t.Fatalf("unexpected tool error in turn %d (%s): %v", i, p.ToolResult.Name, p.ToolResult.Content)
				}
			}
		}
		items, _ := apptranscript.ProjectTurnParts("t1", i, turn, reg, nil, nil)
		if turn.Kind == schema.TurnNotesContext {
			notesTurnsInHistory++
			if len(items) != 1 || items[0].EventKind != appwire.ThreadItemEventKindNotesContext {
				t.Fatalf("projected items for TurnNotesContext[%d] = %+v, want one ThreadItemEventKindNotesContext", i, items)
			}
		}
	}
	if notesTurnsInHistory != 3 {
		t.Fatalf("TurnNotesContext count in s.history = %d, want 3; kinds=%v", notesTurnsInHistory, model.ContinuationTurnKinds(histCopy))
	}

	sessionID := s.ID()
	s.Close()
	entries := transcripttest.ReadPersistedEntries(t, stateDir, sessionID)
	notesTurnsInTranscript := 0
	for _, e := range entries {
		if e.Turn.Kind == schema.TurnNotesContext {
			notesTurnsInTranscript++
		}
	}
	if notesTurnsInTranscript != 3 {
		t.Fatalf("TurnNotesContext count in persisted transcript = %d, want 3", notesTurnsInTranscript)
	}

	// 2. Provider requests in rounds 2, 3, and 4 must carry the tool calls/results
	// while omitting the self-echoed <shared-notes> user messages.
	for rIdx := 1; rIdx < len(requests); rIdx++ {
		req := requests[rIdx]
		if agenttest.RequestContainsUserMarker(req, "opaque-agent-note-701") {
			t.Fatalf("round %d request user messages echoed agent note:\n%+v", rIdx+1, req.Messages)
		}
		if agenttest.RequestContainsUserMarker(req, urlSentinel) {
			t.Fatalf("round %d request user messages echoed agent URL:\n%+v", rIdx+1, req.Messages)
		}
	}
	if !hasToolCallNamed(requests[3].Messages, "notes_agent_set") || !hasToolResultNamed(requests[3].Messages, "notes_agent_set") {
		t.Fatalf("round 4 request lost notes_agent_set tool call or result")
	}
}

func TestAgentNotesSelfEchoSuppressedInResponsesDeltaWithPriorHumanNote(t *testing.T) {
	t.Parallel()
	s := newNotesToolSession(t)

	if _, err := s.SetHumanNote("human-seed", "opaque-human-703"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	s.maybeAppendNotesContext()

	s.appendTurn(schema.TurnUserInput, llm.User("go"))

	appendAgentNoteRound(t, s, "opaque-agent-704", "1")
	s.maybeAppendNotesContext()

	hist := residentHistoryCopy(s)

	candidate, decision := model.SelectContinuationAnchor(s.cfg.SystemPromptAsUser, hist)
	if decision.HistoryMode != llm.HistoryModeResponsesDelta {
		t.Fatalf("Continuation decision = %+v, want HistoryModeResponsesDelta", decision)
	}
	for _, dt := range candidate.Delta {
		if dt.Kind == schema.TurnNotesContext {
			t.Fatalf("Responses delta retained self-echo TurnNotesContext in candidate.Delta: %+v", candidate.Delta)
		}
	}
	deltaMsgs := model.ContinuationDeltaMessages([]llm.Message{llm.System("sys")}, candidate.Delta)
	if !hasToolResultNamed(deltaMsgs, "notes_agent_set") {
		t.Fatalf("Responses delta messages lost notes_agent_set tool result: %+v", deltaMsgs)
	}
	if agenttest.RequestContainsUserMarker(llm.Request{Messages: deltaMsgs}, "opaque-agent-704") {
		t.Fatalf("Responses delta messages echoed agent note:\n%+v", deltaMsgs)
	}
}

func TestConcurrentHumanNoteOrURLRemovalDuringAgentNotesRoundReachesModel(t *testing.T) {
	t.Parallel()

	t.Run("human note edit in same window", func(t *testing.T) {
		t.Parallel()
		s := newNotesToolSession(t)

		appendAgentNoteRound(t, s, "opaque-agent-705", "")
		if _, err := s.SetHumanNote("h-concurrent", "opaque-human-705"); err != nil {
			t.Fatalf("SetHumanNote: %v", err)
		}
		s.maybeAppendNotesContext()

		req := llm.Request{Messages: replay.Expand(residentHistoryCopy(s), replay.Scope{})}
		if !agenttest.RequestContainsUserMarker(req, "opaque-human-705") || !agenttest.RequestContainsUserMarker(req, "opaque-agent-705") {
			t.Fatalf("mixed human+agent TurnNotesContext was suppressed from replay.Expand:\n%+v", req.Messages)
		}
	})

	t.Run("human url removal in same window", func(t *testing.T) {
		t.Parallel()
		s := newNotesToolSession(t)

		u1, err := s.addSessionURL("https://opaque-keep-706.test/1", "keep")
		if err != nil {
			t.Fatalf("add u1: %v", err)
		}
		u2, err := s.addSessionURL("https://opaque-drop-706.test/2", "drop")
		if err != nil {
			t.Fatalf("add u2: %v", err)
		}
		s.maybeAppendNotesContext()

		appendAgentNoteRound(t, s, "opaque-agent-706", "706")
		if removed, err := s.RemoveSessionURL("u-concurrent", u2.ID); err != nil || !removed {
			t.Fatalf("RemoveSessionURL = %v, %v; want true, nil", removed, err)
		}
		s.maybeAppendNotesContext()

		hist := residentHistoryCopy(s)
		msgs := replay.Expand(hist, replay.Scope{})
		userMsgs := userRoleTextMessages(msgs)
		if len(userMsgs) != 2 {
			t.Fatalf("user messages in replay.Expand = %d, want 2 (initial projection + human URL removal projection): %+v", len(userMsgs), userMsgs)
		}
		if !strings.Contains(userMsgs[1], u1.ID) || strings.Contains(userMsgs[1], u2.ID) {
			t.Fatalf("second projection = %q, want %s retained and %s removed", userMsgs[1], u1.ID, u2.ID)
		}

		candidate, decision := model.SelectContinuationAnchor(s.cfg.SystemPromptAsUser, hist)
		if decision.HistoryMode != llm.HistoryModeResponsesDelta {
			t.Fatalf("Continuation decision = %+v, want HistoryModeResponsesDelta", decision)
		}
		deltaMsgs := model.ContinuationDeltaMessages([]llm.Message{llm.System("sys")}, candidate.Delta)
		deltaUserMsgs := userRoleTextMessages(deltaMsgs)
		if len(deltaUserMsgs) != 1 || !strings.Contains(deltaUserMsgs[0], u1.ID) || strings.Contains(deltaUserMsgs[0], u2.ID) {
			t.Fatalf("delta user messages = %+v, want human URL removal projection carrying %s without %s", deltaUserMsgs, u1.ID, u2.ID)
		}
	})

	t.Run("human removes sole url in same window under responses delta", func(t *testing.T) {
		t.Parallel()
		s := newNotesToolSession(t)

		sole, err := s.addSessionURL("https://opaque-sole-706b.test/only", "only")
		if err != nil {
			t.Fatalf("add sole: %v", err)
		}
		s.maybeAppendNotesContext()

		appendAgentNoteRound(t, s, "opaque-agent-706b", "706b")
		if removed, err := s.RemoveSessionURL("u-sole", sole.ID); err != nil || !removed {
			t.Fatalf("RemoveSessionURL = %v, %v; want true, nil", removed, err)
		}
		s.maybeAppendNotesContext()

		hist := residentHistoryCopy(s)
		candidate, decision := model.SelectContinuationAnchor(s.cfg.SystemPromptAsUser, hist)
		if decision.HistoryMode != llm.HistoryModeResponsesDelta {
			t.Fatalf("Continuation decision = %+v, want HistoryModeResponsesDelta", decision)
		}
		deltaMsgs := model.ContinuationDeltaMessages([]llm.Message{llm.System("sys")}, candidate.Delta)
		deltaUserMsgs := userRoleTextMessages(deltaMsgs)
		if len(deltaUserMsgs) != 1 || !strings.Contains(deltaUserMsgs[0], "opaque-agent-706b") || strings.Contains(deltaUserMsgs[0], sole.ID) {
			t.Fatalf("delta user messages = %+v, want projection reflecting sole URL removal", deltaUserMsgs)
		}
	})
}

func TestNotesSelfEchoReprojectsAfterCompactionIncludingPreservedTail(t *testing.T) {
	t.Parallel()

	t.Run("compaction after self-echo round", func(t *testing.T) {
		t.Parallel()
		s := newNotesToolSession(t)

		appendAgentNoteRound(t, s, "opaque-agent-707", "")
		s.maybeAppendNotesContext()

		// Before compaction, the self-echo is suppressed.
		preMsgs := replay.Expand(residentHistoryCopy(s), replay.Scope{})
		if agenttest.RequestContainsUserMarker(llm.Request{Messages: preMsgs}, "opaque-agent-707") {
			t.Fatalf("pre-compaction replay.Expand echoed agent note:\n%+v", preMsgs)
		}

		// Compaction folds history into TurnSummary and resets notes projection.
		s.mu.Lock()
		s.history = []schema.Turn{schema.NewTurn(schema.TurnSummary, llm.User("summary"))}
		s.mu.Unlock()
		s.resetNotesProjectionAfterCompaction()

		var timings events.RoundTimings
		prepared, err := s.prepareModelRequestWithError(t.Context(), 0, &timings)
		req := prepared.request
		if err != nil {
			t.Fatalf("prepareModelRequestWithError: %v", err)
		}
		if !agenttest.RequestContainsUserMarker(req, "opaque-agent-707") {
			t.Fatalf("post-compaction request omitted re-projected agent note:\n%+v", req.Messages)
		}
	})

	t.Run("compaction with pre-compaction tool round in PreserveRecentTurns tail", func(t *testing.T) {
		t.Parallel()
		s := newNotesToolSession(t)

		t0 := time.Now().UTC().Add(-2 * time.Minute)
		call := agentNoteCall("opaque-agent-708")
		asst := schema.NewTurn(schema.TurnAssistant, agenttest.ToolCallResponse(call).Message)
		asst.Timestamp = t0
		out := notesToolExec(t.Context(), t, s, call.ID, call.Name, map[string]any{"content": "opaque-agent-708"})
		tr := schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed(call.ID, call.Name, out, false))
		tr.Timestamp = t0.Add(time.Second)
		chk := schema.NewTurn(schema.TurnCheckpoint, llm.User("checkpoint"))
		chk.Timestamp = t0.Add(2 * time.Second)

		// Simulate checkpointFold placing TurnCheckpoint before the preserved tail
		// [asst, tr], followed by resetNotesProjectionAfterCompaction and the
		// post-compaction maybeAppendNotesContext re-projection.
		s.mu.Lock()
		s.history = []schema.Turn{chk, asst, tr}
		s.mu.Unlock()
		s.resetNotesProjectionAfterCompaction()
		s.maybeAppendNotesContext()

		history := residentHistoryCopy(s)
		msgs := replay.Expand(history, replay.Scope{})
		if !agenttest.RequestContainsUserMarker(llm.Request{Messages: msgs}, "opaque-agent-708") {
			t.Fatalf("post-compaction re-projection after preserved tail was suppressed:\n%+v", msgs)
		}

		// Also verify the OriginalOrdinal guard when timestamps are identical.
		sameTime := t0
		ord := uint64(3)
		asstOrd := asst
		asstOrd.Timestamp = sameTime
		asstOrd.OriginalOrdinal = &ord
		trOrd := tr
		trOrd.Timestamp = sameTime
		trOrd.OriginalOrdinal = &ord
		chkOrd := chk
		chkOrd.Timestamp = sameTime
		notesOrd := history[len(history)-1]
		notesOrd.Timestamp = sameTime
		notesOrd.OriginalOrdinal = nil
		ordMsgs := replay.Expand([]schema.Turn{chkOrd, asstOrd, trOrd, notesOrd}, replay.Scope{})
		if !agenttest.RequestContainsUserMarker(llm.Request{Messages: ordMsgs}, "opaque-agent-708") {
			t.Fatalf("OriginalOrdinal guard failed to keep post-compaction re-projection:\n%+v", ordMsgs)
		}
	})
}

func TestNotesSelfEchoSurvivesRestoreAndForkWithoutReprojectingDuplicate(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	live := newNotesSession(t, SessionConfig{StateDir: stateDir})

	live.appendTurn(schema.TurnUserInput, llm.User("start"))
	appendAgentNoteRound(t, live, "opaque-agent-709", "")
	live.maybeAppendNotesContext()
	meta := live.Meta()
	live.Close()

	restored := resumeNotesSession(t, live, meta)

	// Unchanged store after restore must not append a duplicate TurnNotesContext.
	beforeLen := len(residentHistoryCopy(restored))
	restored.maybeAppendNotesContext()
	restoredHist := residentHistoryCopy(restored)
	afterLen := len(restoredHist)
	if afterLen != beforeLen {
		t.Fatalf("restored history length after maybeAppendNotesContext = %d, want %d", afterLen, beforeLen)
	}

	restoredMsgs := replay.Expand(restoredHist, replay.Scope{})
	if !hasToolCallNamed(restoredMsgs, "notes_agent_set") || !hasToolResultNamed(restoredMsgs, "notes_agent_set") {
		t.Fatalf("restored replay.Expand lost notes_agent_set tool call or result")
	}
	if agenttest.RequestContainsUserMarker(llm.Request{Messages: restoredMsgs}, "opaque-agent-709") {
		t.Fatalf("restored replay.Expand echoed self-authored agent note in user message:\n%+v", restoredMsgs)
	}

	// Verify fork_context path (escapeInheritedHistory) suppresses the self-echo too.
	entries := transcripttest.ReadPersistedEntries(t, stateDir, meta.ID)
	forkHist := escapeInheritedHistory(entries)
	forkMsgs := replay.Expand(forkHist, replay.Scope{})
	if !hasToolCallNamed(forkMsgs, "notes_agent_set") || !hasToolResultNamed(forkMsgs, "notes_agent_set") {
		t.Fatalf("forked replay.Expand lost notes_agent_set tool call or result")
	}
	if agenttest.RequestContainsUserMarker(llm.Request{Messages: forkMsgs}, "opaque-agent-709") {
		t.Fatalf("forked replay.Expand echoed self-authored agent note in user message:\n%+v", forkMsgs)
	}
}
