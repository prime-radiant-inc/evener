package agent

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/model"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// Path 4 of #6734: a Responses full-history request planned before /compact
// publishes a new boundary lands with the boundary it was planned against. It
// must not anchor a delta that would omit the newly installed checkpoint.
func TestResponsesContinuationRejectsAPreFoldInFlightResponse(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(&agenttest.FakeAdapter{
		Provider: "openai",
		PlanResponsesContinuationFunc: func(req llm.Request) (llm.ResponsesContinuationPlan, error) {
			return phase4DIContinuationPlan(req), nil
		},
	})
	sess := newPhase9ContinuationSession(t, t.TempDir(), client)
	t.Cleanup(sess.Close)
	preFold := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("before the fold")),
		phase9MatchingAnchor("resp_in_flight"),
	}
	req := llm.Request{
		Provider: "openai",
		Model:    "gpt-5.4",
		Messages: []llm.Message{llm.System("system"), llm.User("in flight")},
	}
	planned, _, _ := sess.planResponsesContinuation(context.Background(), sess.currentProfile(), sess.priceRoundRoute(sess.currentProfile(), req), req, preFold, false, false)
	if planned.Continuation == nil {
		t.Fatalf("planned request carries no continuation metadata: %+v", planned)
	}
	if got := planned.Continuation.ContextBoundary; got != contextBoundaryNone {
		t.Fatalf("planned against a history with no boundary; recorded %q", got)
	}

	// The folded response lands after /compact installed a summary.
	landed := phase9MatchingAnchor("resp_in_flight")
	landed.ResponseContextBoundary = planned.Continuation.ContextBoundary
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("before the fold")),
		phase9MatchingAnchor("resp_older"),
		schema.NewTurn(schema.TurnSummary, llm.User("[CONTEXT SUMMARY]\nfresh checkpoint")),
		schema.NewTurn(schema.TurnUserInput, llm.User("after the fold")),
		landed,
		schema.NewTurn(schema.TurnUserInput, llm.User("next")),
	}
	_, decision := selectResponsesContinuationAnchorCandidate(SessionConfig{}, history)
	if decision.HistoryMode != llm.HistoryModeFullHistory || decision.Reason != "continuation_anchor_boundary_stale" {
		t.Fatalf("decision = %+v, want full history from a stale boundary", decision)
	}
}

// A response planned against the boundary history still holds anchors a delta,
// so the new check costs one full-history request, not the continuation.
func TestResponsesContinuationAcceptsAnAnchorFromTheCurrentBoundary(t *testing.T) {
	t.Parallel()
	history := []schema.Turn{
		schema.NewTurn(schema.TurnSummary, llm.User("[CONTEXT SUMMARY]\ncurrent")),
		schema.NewTurn(schema.TurnUserInput, llm.User("after")),
		responsesContinuationEligibleAssistantTurn("resp_current"),
		schema.NewTurn(schema.TurnUserInput, llm.User("next")),
	}
	history[2].ResponseContextBoundary = responsesContinuationBoundaryIdentity(history)

	anchor, decision := selectResponsesContinuationAnchorCandidate(SessionConfig{}, history)
	if decision.HistoryMode != llm.HistoryModeResponsesDelta || anchor.TurnIndex != 2 {
		t.Fatalf("decision = %+v anchor = %+v, want the current-boundary anchor", decision, anchor)
	}
}

func TestResponsesContinuationAnchorCandidateRequiresMetadata(t *testing.T) {
	t.Parallel()
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("first")),
		responsesContinuationEligibleAssistantTurn("resp_1"),
		schema.NewTurn(schema.TurnUserInput, llm.User("next")),
	}
	history[1].ResponseContextMarker = ""

	_, decision := selectResponsesContinuationAnchorCandidate(SessionConfig{}, history)
	if decision.HistoryMode != llm.HistoryModeFullHistory ||
		decision.Reason != "continuation_anchor_metadata_missing" {
		t.Fatalf("decision = %+v", decision)
	}
}

func TestResponsesContinuationAnchorCandidateUsesLatestContextBoundary(t *testing.T) {
	t.Parallel()
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("before")),
		responsesContinuationEligibleAssistantTurn("resp_before"),
		schema.NewTurn(schema.TurnCheckpoint, llm.User("[CONTEXT CHECKPOINT]")),
		schema.NewTurn(schema.TurnUserInput, llm.User("after")),
	}

	_, decision := selectResponsesContinuationAnchorCandidate(SessionConfig{}, history)
	if decision.HistoryMode != llm.HistoryModeFullHistory ||
		decision.Reason != "continuation_no_active_anchor" {
		t.Fatalf("decision = %+v", decision)
	}
}

func TestResponsesContinuationAnchorCandidateTreatsSummaryAsBoundary(t *testing.T) {
	t.Parallel()
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("before")),
		responsesContinuationEligibleAssistantTurn("resp_before"),
		schema.NewTurn(schema.TurnSummary, llm.User("[CONTEXT SUMMARY]")),
		schema.NewTurn(schema.TurnUserInput, llm.User("after")),
	}

	_, decision := selectResponsesContinuationAnchorCandidate(SessionConfig{}, history)
	if decision.HistoryMode != llm.HistoryModeFullHistory ||
		decision.Reason != "continuation_no_active_anchor" {
		t.Fatalf("decision = %+v", decision)
	}
}

func TestResponsesContinuationAnchorCandidateSelectsLatestActiveAssistant(t *testing.T) {
	t.Parallel()
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("before")),
		responsesContinuationEligibleAssistantTurn("resp_before"),
		schema.NewTurn(schema.TurnCheckpoint, llm.User("[CONTEXT CHECKPOINT]")),
		schema.NewTurn(schema.TurnUserInput, llm.User("after")),
		responsesContinuationEligibleAssistantTurn("resp_after"),
		schema.NewTurn(schema.TurnUserInput, llm.User("delta")),
	}

	anchor, decision := selectResponsesContinuationAnchorCandidate(SessionConfig{}, history)
	if decision.HistoryMode != llm.HistoryModeResponsesDelta ||
		decision.Reason != "continuation_anchor_candidate" {
		t.Fatalf("decision = %+v", decision)
	}
	if anchor.TurnIndex != 4 || anchor.Turn.ResponseID != "resp_after" {
		t.Fatalf("anchor = %+v", anchor)
	}
	if len(anchor.Delta) != 1 || anchor.Delta[0].Message.Text() != "delta" {
		t.Fatalf("delta = %+v", anchor.Delta)
	}
}

func TestResponsesContinuationAnchorCandidateSystemPromptAsUserUsesFullHistory(t *testing.T) {
	t.Parallel()
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("first")),
		responsesContinuationEligibleAssistantTurn("resp_1"),
		schema.NewTurn(schema.TurnUserInput, llm.User("next")),
	}

	_, decision := selectResponsesContinuationAnchorCandidate(SessionConfig{SystemPromptAsUser: true}, history)
	if decision.HistoryMode != llm.HistoryModeFullHistory ||
		decision.Reason != "continuation_system_prompt_as_user" {
		t.Fatalf("decision = %+v", decision)
	}
}

func TestResponsesContinuationAnchorCandidateRejectsEmptyDelta(t *testing.T) {
	t.Parallel()
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("first")),
		responsesContinuationEligibleAssistantTurn("resp_1"),
	}

	_, decision := selectResponsesContinuationAnchorCandidate(SessionConfig{}, history)
	if decision.HistoryMode != llm.HistoryModeFullHistory ||
		decision.Reason != "continuation_delta_empty" {
		t.Fatalf("decision = %+v", decision)
	}
}

func TestResponsesContinuationAnchorCandidateRejectsUnsupportedDeltaTurnKind(t *testing.T) {
	t.Parallel()
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("first")),
		responsesContinuationEligibleAssistantTurn("resp_1"),
		schema.NewTurn(schema.TurnSteering, llm.User("steer")),
	}

	_, decision := selectResponsesContinuationAnchorCandidate(SessionConfig{}, history)
	if decision.HistoryMode != llm.HistoryModeFullHistory ||
		decision.Reason != "continuation_delta_unsupported_turn_kind" {
		t.Fatalf("decision = %+v", decision)
	}
}

func TestResponsesContinuationAnchorCandidateIgnoresAttentionResolution(t *testing.T) {
	t.Parallel()
	marker := delegateAttentionResolutionTurn("private-attention", delegateAttentionConsumed)
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("first")),
		responsesContinuationEligibleAssistantTurn("resp_1"),
		marker,
		schema.NewTurn(schema.TurnUserInput, llm.User("next")),
	}

	candidate, decision := selectResponsesContinuationAnchorCandidate(SessionConfig{}, history)
	if decision.HistoryMode != llm.HistoryModeResponsesDelta || decision.Reason != "continuation_anchor_candidate" {
		t.Fatalf("decision = %+v", decision)
	}
	if len(candidate.Delta) != 1 || candidate.Delta[0].Kind != schema.TurnUserInput {
		t.Fatalf("provider delta retained private resolution marker: %+v", candidate.Delta)
	}
}

func TestResponsesContinuationAnchorCandidateAllowsEnvironmentDelta(t *testing.T) {
	t.Parallel()
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("first")),
		responsesContinuationEligibleAssistantTurn("resp_1"),
		schema.NewTurn(schema.TurnEnvironment, llm.User("<environment_context>\ncwd: \"/w\"\n</environment_context>")),
		schema.NewTurn(schema.TurnUserInput, llm.User("next")),
	}

	candidate, decision := selectResponsesContinuationAnchorCandidate(SessionConfig{}, history)
	if decision.HistoryMode != llm.HistoryModeResponsesDelta ||
		decision.Reason != "continuation_anchor_candidate" {
		t.Fatalf("decision = %+v", decision)
	}
	if len(candidate.Delta) != 2 || candidate.Delta[0].Kind != schema.TurnEnvironment {
		t.Fatalf("delta = %+v", candidate.Delta)
	}
}

func TestResponsesContinuationMemoryDelta(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		message    llm.Message
		wantMode   llm.HistoryMode
		wantReason string
	}{
		{"text", llm.User("opaque-memory-delta-3730"), llm.HistoryModeResponsesDelta, "continuation_anchor_candidate"},
		{"image", llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{{Kind: llm.ContentImage, Image: &llm.ImageData{URL: "https://example.test/image.png"}}}}, llm.HistoryModeFullHistory, "continuation_delta_unsafe_content"},
		{"thinking", llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "opaque-thinking-3730"}}}}, llm.HistoryModeFullHistory, "continuation_delta_unsafe_content"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate, decision := selectResponsesContinuationAnchorCandidate(SessionConfig{}, []schema.Turn{
				responsesContinuationEligibleAssistantTurn("resp_memory"),
				schema.NewTurn(schema.TurnMemoryContext, tc.message),
			})
			if decision.HistoryMode != tc.wantMode || decision.Reason != tc.wantReason {
				t.Fatalf("decision=%+v, want %s/%s", decision, tc.wantMode, tc.wantReason)
			}
			if tc.wantMode == llm.HistoryModeResponsesDelta && (len(candidate.Delta) != 1 || candidate.Delta[0].Kind != schema.TurnMemoryContext || candidate.Delta[0].Message.Text() != "opaque-memory-delta-3730") {
				t.Fatalf("selected delta lost memory: %+v", candidate.Delta)
			}
		})
	}
}

func TestResponsesContinuationAnchorCandidateRejectsUnsafeEnvironmentDeltaContent(t *testing.T) {
	t.Parallel()
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("first")),
		responsesContinuationEligibleAssistantTurn("resp_1"),
		schema.NewTurn(schema.TurnEnvironment, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{
			{Kind: llm.ContentImage, Image: &llm.ImageData{URL: "https://example.test/image.png"}},
		}}),
	}

	_, decision := selectResponsesContinuationAnchorCandidate(SessionConfig{}, history)
	if decision.HistoryMode != llm.HistoryModeFullHistory ||
		decision.Reason != "continuation_delta_unsafe_content" {
		t.Fatalf("decision = %+v", decision)
	}
}

func TestResponsesContinuationAnchorCandidateAllowsLinkedToolResultDelta(t *testing.T) {
	t.Parallel()
	anchor := responsesContinuationEligibleAssistantTurn("resp_1")
	anchor.Message = llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{
		Kind: llm.ContentToolCall,
		ToolCall: &llm.ToolCallData{
			ID:   "call_anchor",
			Name: "shell",
			Type: "function",
		},
	}}}
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("first")),
		anchor,
		schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("call_anchor", "shell", "ok", false)),
	}

	candidate, decision := selectResponsesContinuationAnchorCandidate(SessionConfig{}, history)
	if decision.HistoryMode != llm.HistoryModeResponsesDelta ||
		decision.Reason != "continuation_anchor_candidate" {
		t.Fatalf("decision = %+v", decision)
	}
	if len(candidate.Delta) != 1 || candidate.Delta[0].Kind != schema.TurnToolResults {
		t.Fatalf("candidate = %+v", candidate)
	}
}

func TestResponsesContinuationAnchorCandidateRejectsOrphanedToolResultDelta(t *testing.T) {
	t.Parallel()
	anchor := responsesContinuationEligibleAssistantTurn("resp_1")
	anchor.Message = llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{
		Kind: llm.ContentToolCall,
		ToolCall: &llm.ToolCallData{
			ID:   "call_anchor",
			Name: "shell",
			Type: "function",
		},
	}}}
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("first")),
		anchor,
		schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("call_other", "shell", "ok", false)),
	}

	_, decision := selectResponsesContinuationAnchorCandidate(SessionConfig{}, history)
	if decision.HistoryMode != llm.HistoryModeFullHistory ||
		decision.Reason != "continuation_delta_orphaned_tool_result" {
		t.Fatalf("decision = %+v", decision)
	}
}

func TestResponsesContinuationAnchorCandidateRejectsUnsafeDeltaContent(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		part llm.ContentPart
	}{
		{
			name: "image",
			part: llm.ContentPart{Kind: llm.ContentImage, Image: &llm.ImageData{URL: "https://example.test/image.png"}},
		},
		{
			name: "thinking",
			part: llm.ContentPart{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "hidden"}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			history := []schema.Turn{
				schema.NewTurn(schema.TurnUserInput, llm.User("first")),
				responsesContinuationEligibleAssistantTurn("resp_1"),
				schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{tc.part}}),
			}

			_, decision := selectResponsesContinuationAnchorCandidate(SessionConfig{}, history)
			if decision.HistoryMode != llm.HistoryModeFullHistory ||
				decision.Reason != "continuation_delta_unsafe_content" {
				t.Fatalf("decision = %+v", decision)
			}
		})
	}
}

func TestResponsesContinuationAnchorCandidateUsesRestoredActiveBoundary(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stateDir := t.TempDir()
	client := llm.NewClient()
	meta := schema.SessionMeta{
		ID:        "01JRESPONSES4B",
		ProfileID: "openai",
		Model:     "gpt-5.4",
		Config:    schema.ConfigSnapshot{MaxToolRoundsPerInput: 200},
		EnvInfo:   schema.EnvironmentInfo{WorkingDir: dir},
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}

	restoredHistory := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("pre-restore user")),
		responsesContinuationEligibleAssistantTurn("resp_before_restore_boundary"),
		schema.NewTurn(schema.TurnSummary, llm.User("[CONTEXT SUMMARY]\nrestored state")),
		schema.NewTurn(schema.TurnUserInput, llm.User("post-restore user")),
	}
	transcripttest.SeedTranscript(t, stateDir, meta, restoredHistory...)

	sess, err := RestoreSessionFromMetaWithConfig(
		client,
		NewOpenAIProfile("gpt-5.4"),
		execenv.NewLocalExecutionEnvironment(dir),
		meta,
		RestoreSessionConfig{
			StateDir: stateDir,
		},
	)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer sess.Close()

	_, decision := selectResponsesContinuationAnchorCandidate(sess.cfg, sess.history)
	if decision.HistoryMode != llm.HistoryModeFullHistory ||
		decision.Reason != "continuation_no_active_anchor" {
		t.Fatalf("decision = %+v", decision)
	}
}

func TestResponsesContinuationHistoryReservationStillCurrentForSameBase(t *testing.T) {
	t.Parallel()
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("first")),
		responsesContinuationEligibleAssistantTurn("resp_1"),
	}

	reservation := reserveResponsesContinuationHistoryBase(history)
	if !responsesContinuationHistoryBaseStillCurrent(reservation, history) {
		t.Fatalf("reservation should still match unchanged history: %+v", reservation)
	}
}

func TestResponsesContinuationHistoryReservationRejectsAppendedTurn(t *testing.T) {
	t.Parallel()
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("first")),
		responsesContinuationEligibleAssistantTurn("resp_1"),
	}
	reservation := reserveResponsesContinuationHistoryBase(history)

	history = append(history, schema.NewTurn(schema.TurnUserInput, llm.User("new input")))
	if responsesContinuationHistoryBaseStillCurrent(reservation, history) {
		t.Fatalf("reservation should be stale after appended turn: %+v", reservation)
	}
}

func TestResponsesContinuationHistoryReservationRejectsCompactedOrShortenedHistory(t *testing.T) {
	t.Parallel()
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("first")),
		responsesContinuationEligibleAssistantTurn("resp_1"),
	}
	reservation := reserveResponsesContinuationHistoryBase(history)

	compacted := []schema.Turn{
		schema.NewTurn(schema.TurnSummary, llm.User("[CONTEXT SUMMARY]")),
	}
	if responsesContinuationHistoryBaseStillCurrent(reservation, compacted) {
		t.Fatalf("reservation should be stale after compaction: %+v", reservation)
	}
	if responsesContinuationHistoryBaseStillCurrent(reservation, history[:1]) {
		t.Fatalf("reservation should be stale after shortened history: %+v", reservation)
	}
}

func TestResponsesContinuationHistoryReservationRejectsSameLengthDifferentLastTurn(t *testing.T) {
	t.Parallel()
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("first")),
		responsesContinuationEligibleAssistantTurn("resp_1"),
	}
	reservation := reserveResponsesContinuationHistoryBase(history)

	replaced := append([]schema.Turn(nil), history...)
	replacement := responsesContinuationEligibleAssistantTurn("resp_replacement")
	replacement.Timestamp = time.Date(2026, 6, 24, 13, 0, 0, 0, time.UTC)
	replaced[len(replaced)-1] = replacement
	if responsesContinuationHistoryBaseStillCurrent(reservation, replaced) {
		t.Fatalf("reservation should be stale after same-length replacement: %+v", reservation)
	}
}

func TestResponsesContinuationHistoryReservationAllowsEmptyHistoryUntilChanged(t *testing.T) {
	t.Parallel()
	var history []schema.Turn
	reservation := reserveResponsesContinuationHistoryBase(history)
	if !responsesContinuationHistoryBaseStillCurrent(reservation, history) {
		t.Fatalf("empty reservation should match empty history: %+v", reservation)
	}

	history = append(history, schema.NewTurn(schema.TurnUserInput, llm.User("first")))
	if responsesContinuationHistoryBaseStillCurrent(reservation, history) {
		t.Fatalf("empty reservation should be stale after appended turn: %+v", reservation)
	}
}

func responsesContinuationEligibleAssistantTurn(responseID string) schema.Turn {
	turn := schema.NewTurn(schema.TurnAssistant, llm.Assistant("assistant"))
	turn.Timestamp = time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
	turn.ResponseID = responseID
	turn.ResponseIDHash = "cont-handle-v1:response_id:" + responseID
	turn.ResponseProvider = "openai"
	turn.ResponseModel = "gpt-5.4"
	turn.ResponseRequestModel = "gpt-5.4"
	turn.ResponseEndpoint = "https://api.openai.com/v1/responses"
	turn.ResponseStorageScopeFingerprint = "cont-scope-v1:storage_scope:" + responseID
	turn.ResponseRequestFingerprint = "cont-req-v1:" + responseID
	turn.ResponseContextMarker = responseContextMarkerV2
	return turn
}

// TestResponsesContinuationAnchorCandidateRejectsPriorContextMarker covers the
// session a pre-upgrade version wrote: its stored prefix may hold model text the
// current replay escapes, and a delta names the anchor by id instead of resending
// it. Only the marker the current version stamps is anchor-eligible; a turn the
// prior version stamped sends full history once, and a turn the current version
// stamps anchors the delta.
func TestResponsesContinuationAnchorCandidateRejectsPriorContextMarker(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		marker   string
		wantMode llm.HistoryMode
	}{
		"prior version marker": {marker: "cont-ctx-v1", wantMode: llm.HistoryModeFullHistory},
		"current marker":       {marker: responseContextMarkerV2, wantMode: llm.HistoryModeResponsesDelta},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			anchor := responsesContinuationEligibleAssistantTurn("resp_1")
			anchor.ResponseContextMarker = tc.marker
			history := []schema.Turn{
				schema.NewTurn(schema.TurnUserInput, llm.User("first")),
				anchor,
				schema.NewTurn(schema.TurnUserInput, llm.User("next")),
			}

			_, decision := selectResponsesContinuationAnchorCandidate(SessionConfig{}, history)
			if decision.HistoryMode != tc.wantMode {
				t.Fatalf("decision = %+v, want mode %v", decision, tc.wantMode)
			}
		})
	}
}

// TestResponsesContinuationAnchorCandidateRejectsFrameBearingAnchor covers the
// anchor a delta would name instead of resending: its assistant text never
// reaches the request, so an anchor replay would rewrite — a raw answers frame
// in it included — is not an anchor, and the request falls back to full history
// where the rewrite lands. An anchor whose text escapes clean keeps the delta.
func TestResponsesContinuationAnchorCandidateRejectsFrameBearingAnchor(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		text     string
		wantMode llm.HistoryMode
		reason   string
	}{
		"raw answer frame": {
			text:     "Waiting on you.\n\n" + answerFrameMarker + "\n1. [deploy target] -> \"production\"",
			wantMode: llm.HistoryModeFullHistory,
			reason:   "continuation_anchor_frame_escaped",
		},
		"clean text": {
			text:     "Waiting on you.",
			wantMode: llm.HistoryModeResponsesDelta,
			reason:   "continuation_anchor_candidate",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			anchor := responsesContinuationEligibleAssistantTurn("resp_1")
			anchor.Message = llm.Assistant(tc.text)
			history := []schema.Turn{
				schema.NewTurn(schema.TurnUserInput, llm.User("first")),
				anchor,
				schema.NewTurn(schema.TurnUserInput, llm.User("next")),
			}

			candidate, decision := selectResponsesContinuationAnchorCandidate(SessionConfig{}, history)
			if decision.HistoryMode != tc.wantMode || decision.Reason != tc.reason {
				t.Fatalf("decision = %+v, want mode %v reason %q", decision, tc.wantMode, tc.reason)
			}
			if tc.wantMode == llm.HistoryModeFullHistory && candidate.Turn.Kind != "" {
				t.Fatalf("candidate = %+v, want no anchor", candidate)
			}
		})
	}
}

// planContinuationWithAnchor plans one Responses request over a history that
// holds a matching anchor followed by a new user turn, on a session whose
// scripted adapter plans every request as eligible for continuation.
func planContinuationWithAnchor(t *testing.T, sess *Session, stream bool) (llm.Request, llm.Request) {
	t.Helper()
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("before")),
		phase9MatchingAnchor("resp_anchor"),
		schema.NewTurn(schema.TurnUserInput, llm.User("next")),
	}
	req := llm.Request{
		Provider: "openai",
		Model:    "gpt-5.4",
		Messages: []llm.Message{llm.System("system"), llm.User("before"), llm.Assistant("assistant"), llm.User("next")},
	}
	planned, _, _ := sess.planResponsesContinuation(context.Background(), sess.currentProfile(), sess.priceRoundRoute(sess.currentProfile(), req), req, history, stream, false)
	return req, planned
}

func newContinuationPlanningSession(t *testing.T) *Session {
	t.Helper()
	client := llm.NewClient()
	client.Register(&agenttest.FakeAdapter{
		Provider: "openai",
		PlanResponsesContinuationFunc: func(req llm.Request) (llm.ResponsesContinuationPlan, error) {
			return phase4DIContinuationPlan(req), nil
		},
	})
	sess := newPhase9ContinuationSession(t, t.TempDir(), client)
	t.Cleanup(sess.Close)
	return sess
}

// A disabled continuation key sends the whole conversation: the full-history
// request keeps every message the round built and names no anchor, while the
// same plan on the other stream mode still continues from the anchor.
func TestResponsesContinuationDisabledKeyKeepsEveryMessageInFullHistory(t *testing.T) {
	t.Parallel()
	sess := newContinuationPlanningSession(t)
	req, delta := planContinuationWithAnchor(t, sess, false)
	if delta.HistoryMode != llm.HistoryModeResponsesDelta || delta.PreviousResponseID != "resp_anchor" {
		t.Fatalf("fresh plan = mode %q previous %q, want a delta from the anchor", delta.HistoryMode, delta.PreviousResponseID)
	}
	if len(delta.Messages) >= len(req.Messages) {
		t.Fatalf("delta carries %d messages of %d, want only the turns after the anchor", len(delta.Messages), len(req.Messages))
	}

	sess.disableResponsesContinuationForRequest(delta, false)
	_, full := planContinuationWithAnchor(t, sess, false)
	if full.HistoryMode != llm.HistoryModeFullHistory || full.PreviousResponseID != "" {
		t.Fatalf("disabled plan = mode %q previous %q, want full history without an anchor", full.HistoryMode, full.PreviousResponseID)
	}
	if len(full.Messages) != len(req.Messages) {
		t.Fatalf("disabled plan carries %d messages, want all %d", len(full.Messages), len(req.Messages))
	}
	if full.Continuation == nil || full.Continuation.PreviousResponseIDHash != "" || full.Continuation.ContextMarker != responseContextMarkerV2 {
		t.Fatalf("disabled plan continuation = %+v, want current-marker metadata with no previous response", full.Continuation)
	}

	_, streamed := planContinuationWithAnchor(t, sess, true)
	if streamed.HistoryMode != llm.HistoryModeResponsesDelta {
		t.Fatalf("streaming plan mode = %q, want the disabled key to apply only to the non-streaming mode", streamed.HistoryMode)
	}
}

// A request that lacks any part of the continuation identity cannot be keyed,
// so disabling it records nothing and the next plan still continues.
func TestResponsesContinuationDisableIgnoresRequestsWithIncompleteIdentity(t *testing.T) {
	t.Parallel()
	sess := newContinuationPlanningSession(t)
	_, delta := planContinuationWithAnchor(t, sess, false)
	for name, req := range map[string]llm.Request{
		"no continuation metadata": {Provider: "openai", Model: "gpt-5.4"},
		"no storage scope": func() llm.Request {
			r := delta
			meta := *delta.Continuation
			meta.StorageScopeFingerprint = ""
			r.Continuation = &meta
			return r
		}(),
		"no model": func() llm.Request {
			r := delta
			r.Model = ""
			return r
		}(),
	} {
		sess.disableResponsesContinuationForRequest(req, false)
		if _, planned := planContinuationWithAnchor(t, sess, false); planned.HistoryMode != llm.HistoryModeResponsesDelta {
			t.Fatalf("%s: plan mode = %q after disabling an unkeyable request, want the delta untouched", name, planned.HistoryMode)
		}
		if got := len(sess.responsesContinuation.disabled); got != 0 {
			t.Fatalf("%s: %d disabled entries recorded for an unkeyable request, want none", name, got)
		}
	}
	sess.disableResponsesContinuationForRequest(delta, false)
	if got := len(sess.responsesContinuation.disabled); got != 1 {
		t.Fatalf("disabled entries = %d after disabling a keyable request, want 1", got)
	}
}

// Without an enabled support entry the plan skips the provider call and sends
// the request unchanged as full history.
func TestResponsesContinuationWithoutEnabledSupportUsesFullHistory(t *testing.T) {
	t.Parallel()
	var planCalls atomic.Int32
	client := llm.NewClient()
	client.Register(&agenttest.FakeAdapter{
		Provider: "openai",
		PlanResponsesContinuationFunc: func(req llm.Request) (llm.ResponsesContinuationPlan, error) {
			planCalls.Add(1)
			return phase4DIContinuationPlan(req), nil
		},
	})
	sess := newPhase9ContinuationSession(t, t.TempDir(), client)
	t.Cleanup(sess.Close)
	sess.cfg.testOnly.responsesContinuationSupportRegistry = map[llm.ResponsesEndpointFamily]llm.ResponsesContinuationSupport{}
	req, planned := planContinuationWithAnchor(t, sess, false)
	if planned.HistoryMode != llm.HistoryModeFullHistory || planned.PreviousResponseID != "" || planned.Continuation != nil {
		t.Fatalf("plan = mode %q previous %q continuation %+v, want plain full history", planned.HistoryMode, planned.PreviousResponseID, planned.Continuation)
	}
	if len(planned.Messages) != len(req.Messages) {
		t.Fatalf("plan carries %d messages, want all %d", len(planned.Messages), len(req.Messages))
	}
	if got := planCalls.Load(); got != 0 {
		t.Fatalf("provider was asked to plan %d times, want none without enabled support", got)
	}
}

// Each reason the provider cannot continue falls back to full history with the
// whole conversation and no anchor: a planning failure, an endpoint family the
// registry does not enable, a plan that forbids storage, and a history that
// changed while the plan was being made.
func TestResponsesContinuationPlanFallsBackToFullHistory(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		plan  func(llm.Request) (llm.ResponsesContinuationPlan, error)
		stale bool
	}{
		{name: "plan failure", plan: func(llm.Request) (llm.ResponsesContinuationPlan, error) {
			return llm.ResponsesContinuationPlan{}, errors.New("plan failure")
		}},
		{name: "endpoint family not enabled", plan: func(req llm.Request) (llm.ResponsesContinuationPlan, error) {
			plan := phase4DIContinuationPlan(req)
			plan.EndpointFamily = llm.ResponsesEndpointFamilyOpenAICodex
			return plan, nil
		}},
		{name: "storage not allowed", plan: func(req llm.Request) (llm.ResponsesContinuationPlan, error) {
			plan := phase4DIContinuationPlan(req)
			plan.ContinuationStorageAllowed = false
			plan.StoragePolicyLabel = llm.ResponsesStoragePolicyPublicOpenAIStore
			return plan, nil
		}},
		{name: "history changed during planning", plan: func(req llm.Request) (llm.ResponsesContinuationPlan, error) {
			return phase4DIContinuationPlan(req), nil
		}, stale: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := llm.NewClient()
			client.Register(&agenttest.FakeAdapter{Provider: "openai", PlanResponsesContinuationFunc: tc.plan})
			sess := newPhase9ContinuationSession(t, t.TempDir(), client)
			t.Cleanup(sess.Close)
			if tc.stale {
				sess.cfg.testOnly.responsesContinuationHistoryCurrentFunc = func(responsesContinuationHistoryReservation, []schema.Turn) bool { return false }
			}
			req, planned := planContinuationWithAnchor(t, sess, false)
			if planned.HistoryMode != llm.HistoryModeFullHistory || planned.PreviousResponseID != "" {
				t.Fatalf("plan = mode %q previous %q, want full history without an anchor", planned.HistoryMode, planned.PreviousResponseID)
			}
			if len(planned.Messages) != len(req.Messages) {
				t.Fatalf("plan carries %d messages, want all %d", len(planned.Messages), len(req.Messages))
			}
		})
	}
}

// The full-history request for a plan carries the plan's identity under the
// current context marker and keeps the request's messages whole.
func TestResponsesContinuationFullHistoryRequestForPlanCarriesPlanIdentity(t *testing.T) {
	t.Parallel()
	req := llm.Request{
		Provider:           "openai",
		Model:              "gpt-5.4",
		HistoryMode:        llm.HistoryModeResponsesDelta,
		PreviousResponseID: "resp_anchor",
		Messages:           []llm.Message{llm.User("one"), llm.User("two")},
	}
	plan := phase4DIContinuationPlan(req)
	got := responsesContinuationFullHistoryRequestForPlan(req, plan, contextBoundaryNone)
	if got.HistoryMode != llm.HistoryModeFullHistory || len(got.Messages) != 2 {
		t.Fatalf("request = mode %q with %d messages, want full history with both messages", got.HistoryMode, len(got.Messages))
	}
	meta := got.Continuation
	if meta == nil || meta.EndpointFamily != string(plan.EndpointFamily) || meta.RequestFingerprint != plan.RequestFingerprint ||
		meta.StorageScopeFingerprint != plan.StorageScopeFingerprint || meta.StoragePolicyLabel != plan.StoragePolicyLabel ||
		meta.ContextMarker != responseContextMarkerV2 || meta.ContextBoundary != contextBoundaryNone {
		t.Fatalf("continuation = %+v, want the plan's identity under the current context marker", meta)
	}
}

// A route's rejected continuation stays scoped to that session, route and
// stream; a different model, storage scope, stream, or session keeps its own
// eligibility.
func TestResponsesContinuationStateScopesRejectionToRouteAndSession(t *testing.T) {
	t.Parallel()
	req := llm.Request{
		Provider:           "openai",
		Model:              "gpt-5.4",
		HistoryMode:        llm.HistoryModeResponsesDelta,
		PreviousResponseID: "resp_anchor",
		Continuation: &llm.ContinuationMetadata{
			EndpointFamily:          string(llm.ResponsesEndpointFamilyOpenAIPublic),
			StorageScopeFingerprint: "cont-scope-v1:phase4d",
			StoragePolicyLabel:      llm.ResponsesStoragePolicyPublicOpenAIStore,
		},
	}
	plan := phase4DIContinuationPlan(req)
	state := &responsesContinuationState{}
	key, ok := responsesContinuationDisabledKeyForRequest(req, false)
	if !ok {
		t.Fatal("a completed continuation identity produced no rejection key")
	}
	state.reject(key)

	rejected := func(req llm.Request, plan llm.ResponsesContinuationPlan, stream bool) bool {
		return state.rejected(responsesContinuationDisabledKeyForPlan(req, plan, stream))
	}
	if !rejected(req, plan, false) {
		t.Fatal("the rejected route and stream must use full history")
	}
	if rejected(req, plan, true) {
		t.Fatal("a different stream mode was disabled by the rejection")
	}
	otherModel := req
	otherModel.Model = "gpt-5.4-mini"
	if rejected(otherModel, plan, false) {
		t.Fatal("a different model route was disabled by the rejection")
	}
	otherScope := plan
	otherScope.StorageScopeFingerprint = "cont-scope-v1:another-scope"
	if rejected(req, otherScope, false) {
		t.Fatal("a different storage scope was disabled by the rejection")
	}
	fresh := &responsesContinuationState{}
	if fresh.rejected(responsesContinuationDisabledKeyForPlan(req, plan, false)) {
		t.Fatal("a new session inherited another session's rejection")
	}
	unkeyable := req
	unkeyable.Continuation = nil
	if _, ok := responsesContinuationDisabledKeyForRequest(unkeyable, false); ok {
		t.Fatal("a request without continuation identity produced a rejection key")
	}
}

// A rejected delta asks for a full-history retry and both retry and model
// fallback rebuilds drop the anchor; a model fallback without retained full
// history cannot rebuild a delta.
func TestResponsesContinuationStateRetriesRejectedAnchorAsFullHistory(t *testing.T) {
	t.Parallel()
	anchorMissing := llm.ErrorFromHTTPStatus("openai", 404, "Previous response not found", map[string]any{
		"error": map[string]any{
			"code":    "previous_response_not_found",
			"message": "Previous response not found",
			"type":    "invalid_request_error",
		},
	}, nil)
	delta := continuationRecoveryRequest()
	if !shouldRetryResponsesContinuationAsFullHistory(delta, anchorMissing) {
		t.Fatal("a rejected delta anchor must earn a full-history retry")
	}
	fullHistory := phase8FullHistory()
	retry := responsesContinuationFullHistoryFallbackRequest(
		model.PriceRoute(registry.Resolved{Instance: "openai", ModelID: "primary"}, delta, false),
		delta,
		fullHistory,
	)
	if retry.HistoryMode != llm.HistoryModeFullHistoryFallback || retry.PreviousResponseID != "" ||
		retry.ConversationID != "" || retry.Continuation != nil {
		t.Fatalf("retry = mode %q previous %q conversation %q continuation %+v, want unanchored full-history fallback",
			retry.HistoryMode, retry.PreviousResponseID, retry.ConversationID, retry.Continuation)
	}
	if len(retry.Messages) != len(fullHistory) || retry.Messages[0].Text() != fullHistory[0].Text() {
		t.Fatalf("retry messages = %+v, want the retained full history", retry.Messages)
	}
	fallback, ok := responsesContinuationModelFallbackRequest(registry.Resolved{Instance: "openai", ModelID: "fallback"}, delta, fullHistory)
	if !ok || fallback.HistoryMode != llm.HistoryModeFullHistory || fallback.PreviousResponseID != "" || fallback.Continuation != nil {
		t.Fatalf("model fallback = %+v ok=%v, want unanchored full history", fallback, ok)
	}
	if _, ok := responsesContinuationModelFallbackRequest(registry.Resolved{Instance: "openai", ModelID: "fallback"}, delta, nil); ok {
		t.Fatal("a delta without retained full history must refuse a model fallback rebuild")
	}
}

// A matching plan builds the delta request from the anchor while preserving
// the full history and shared plan identity; a mismatched plan builds full
// history with every message intact and the same plan identity.
func TestResponsesContinuationRequestForPlanChoosesDeltaOrFullHistory(t *testing.T) {
	t.Parallel()
	anchor := phase9MatchingAnchor("resp_plan_anchor")
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("before")),
		anchor,
		schema.NewTurn(schema.TurnUserInput, llm.User("next")),
	}
	req := llm.Request{
		Provider: "openai",
		Model:    "gpt-5.4",
		Messages: []llm.Message{
			llm.System("system"),
			llm.User("before"),
			llm.Assistant("assistant"),
			llm.User("next"),
		},
	}
	plan := phase4DIContinuationPlan(req)

	delta, fullHistory, deltaTurns := responsesContinuationRequestForPlan(SessionConfig{}, req, plan, history, contextBoundaryNone)
	if delta.HistoryMode != llm.HistoryModeResponsesDelta || delta.PreviousResponseID != "resp_plan_anchor" {
		t.Fatalf("delta = mode %q previous %q, want the anchor's delta", delta.HistoryMode, delta.PreviousResponseID)
	}
	if len(delta.Messages) != 2 || delta.Messages[0].Text() != "system" || delta.Messages[1].Text() != "next" {
		t.Fatalf("delta messages = %+v, want leading system prompt and the turn after the anchor", delta.Messages)
	}
	if len(fullHistory) != len(req.Messages) || fullHistory[3].Text() != "next" {
		t.Fatalf("fullHistory = %+v, want the original request messages", fullHistory)
	}
	if len(deltaTurns) != 1 || deltaTurns[0].Message.Text() != "next" {
		t.Fatalf("deltaTurns = %+v, want the turn after the anchor", deltaTurns)
	}
	meta := delta.Continuation
	if meta == nil || meta.EndpointFamily != string(plan.EndpointFamily) || meta.RequestFingerprint != plan.RequestFingerprint ||
		meta.StorageScopeFingerprint != plan.StorageScopeFingerprint || meta.StoragePolicyLabel != plan.StoragePolicyLabel ||
		meta.ContextMarker != responseContextMarkerV2 || meta.ContextBoundary != contextBoundaryNone ||
		meta.PreviousResponseIDHash != anchor.ResponseIDHash || meta.AnchorTurnIndex != 1 ||
		meta.DeltaTurnCount != 1 || len(meta.DeltaTurnKinds) != 1 || meta.DeltaTurnKinds[0] != string(schema.TurnUserInput) {
		t.Fatalf("delta continuation = %+v, want shared plan identity and anchor metadata", meta)
	}

	mismatchedPlan := phase4DIContinuationPlan(req)
	mismatchedPlan.RequestFingerprint = "cont-req-v1:other"
	full, fullReplay, fullTurns := responsesContinuationRequestForPlan(SessionConfig{}, req, mismatchedPlan, history, contextBoundaryNone)
	if full.HistoryMode != llm.HistoryModeFullHistory || full.PreviousResponseID != "" {
		t.Fatalf("full = mode %q previous %q, want full history without an anchor", full.HistoryMode, full.PreviousResponseID)
	}
	if len(full.Messages) != len(req.Messages) || full.Messages[3].Text() != "next" {
		t.Fatalf("full messages = %+v, want all original messages", full.Messages)
	}
	if fullReplay != nil || fullTurns != nil {
		t.Fatalf("full replay = history %v turns %v, want no delta replay", fullReplay, fullTurns)
	}
	fullMeta := full.Continuation
	if fullMeta == nil || fullMeta.EndpointFamily != string(mismatchedPlan.EndpointFamily) ||
		fullMeta.RequestFingerprint != mismatchedPlan.RequestFingerprint ||
		fullMeta.StorageScopeFingerprint != mismatchedPlan.StorageScopeFingerprint ||
		fullMeta.StoragePolicyLabel != mismatchedPlan.StoragePolicyLabel ||
		fullMeta.ContextMarker != responseContextMarkerV2 || fullMeta.ContextBoundary != contextBoundaryNone ||
		fullMeta.PreviousResponseIDHash != "" || fullMeta.AnchorTurnIndex != 0 ||
		fullMeta.DeltaTurnCount != 0 || len(fullMeta.DeltaTurnKinds) != 0 {
		t.Fatalf("full continuation = %+v, want shared plan identity without anchor metadata", fullMeta)
	}
}
