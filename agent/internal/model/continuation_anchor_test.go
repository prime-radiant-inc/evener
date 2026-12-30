package model

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/schema/schematest"
	"primeradiant.com/evener/llm"
)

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
	history[2].ResponseContextBoundary = ContinuationBoundaryIdentity(history)

	anchor, decision := SelectContinuationAnchor(false, history)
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

	_, decision := SelectContinuationAnchor(false, history)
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

	_, decision := SelectContinuationAnchor(false, history)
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

	_, decision := SelectContinuationAnchor(false, history)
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

	anchor, decision := SelectContinuationAnchor(false, history)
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

	_, decision := SelectContinuationAnchor(true, history)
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

	_, decision := SelectContinuationAnchor(false, history)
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

	_, decision := SelectContinuationAnchor(false, history)
	if decision.HistoryMode != llm.HistoryModeFullHistory ||
		decision.Reason != "continuation_delta_unsupported_turn_kind" {
		t.Fatalf("decision = %+v", decision)
	}
}

func TestResponsesContinuationAnchorCandidateIgnoresAttentionResolution(t *testing.T) {
	t.Parallel()
	marker := attentionResolution("private-attention")
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("first")),
		responsesContinuationEligibleAssistantTurn("resp_1"),
		marker,
		schema.NewTurn(schema.TurnUserInput, llm.User("next")),
	}

	candidate, decision := SelectContinuationAnchor(false, history)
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

	candidate, decision := SelectContinuationAnchor(false, history)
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
			candidate, decision := SelectContinuationAnchor(false, []schema.Turn{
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

	_, decision := SelectContinuationAnchor(false, history)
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

	candidate, decision := SelectContinuationAnchor(false, history)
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

	_, decision := SelectContinuationAnchor(false, history)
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

			_, decision := SelectContinuationAnchor(false, history)
			if decision.HistoryMode != llm.HistoryModeFullHistory ||
				decision.Reason != "continuation_delta_unsafe_content" {
				t.Fatalf("decision = %+v", decision)
			}
		})
	}
}

func TestResponsesContinuationHistoryReservationStillCurrentForSameBase(t *testing.T) {
	t.Parallel()
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("first")),
		responsesContinuationEligibleAssistantTurn("resp_1"),
	}

	reservation := ReserveContinuationHistory(history)
	if !reservation.StillCurrent(history) {
		t.Fatalf("reservation should still match unchanged history: %+v", reservation)
	}
}

func TestResponsesContinuationHistoryReservationRejectsAppendedTurn(t *testing.T) {
	t.Parallel()
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("first")),
		responsesContinuationEligibleAssistantTurn("resp_1"),
	}
	reservation := ReserveContinuationHistory(history)

	history = append(history, schema.NewTurn(schema.TurnUserInput, llm.User("new input")))
	if reservation.StillCurrent(history) {
		t.Fatalf("reservation should be stale after appended turn: %+v", reservation)
	}
}

func TestResponsesContinuationHistoryReservationRejectsCompactedOrShortenedHistory(t *testing.T) {
	t.Parallel()
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("first")),
		responsesContinuationEligibleAssistantTurn("resp_1"),
	}
	reservation := ReserveContinuationHistory(history)

	compacted := []schema.Turn{
		schema.NewTurn(schema.TurnSummary, llm.User("[CONTEXT SUMMARY]")),
	}
	if reservation.StillCurrent(compacted) {
		t.Fatalf("reservation should be stale after compaction: %+v", reservation)
	}
	if reservation.StillCurrent(history[:1]) {
		t.Fatalf("reservation should be stale after shortened history: %+v", reservation)
	}
}

func TestResponsesContinuationHistoryReservationRejectsSameLengthDifferentLastTurn(t *testing.T) {
	t.Parallel()
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("first")),
		responsesContinuationEligibleAssistantTurn("resp_1"),
	}
	reservation := ReserveContinuationHistory(history)

	replaced := append([]schema.Turn(nil), history...)
	replacement := responsesContinuationEligibleAssistantTurn("resp_replacement")
	replacement.Timestamp = time.Date(2026, 6, 24, 13, 0, 0, 0, time.UTC)
	replaced[len(replaced)-1] = replacement
	if reservation.StillCurrent(replaced) {
		t.Fatalf("reservation should be stale after same-length replacement: %+v", reservation)
	}
}

func TestResponsesContinuationHistoryReservationAllowsEmptyHistoryUntilChanged(t *testing.T) {
	t.Parallel()
	var history []schema.Turn
	reservation := ReserveContinuationHistory(history)
	if !reservation.StillCurrent(history) {
		t.Fatalf("empty reservation should match empty history: %+v", reservation)
	}

	history = append(history, schema.NewTurn(schema.TurnUserInput, llm.User("first")))
	if reservation.StillCurrent(history) {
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

			_, decision := SelectContinuationAnchor(false, history)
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
			text:     "Waiting on you.\n\n[answers]\n1. [deploy target] -> \"production\"",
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

			candidate, decision := SelectContinuationAnchor(false, history)
			if decision.HistoryMode != tc.wantMode || decision.Reason != tc.reason {
				t.Fatalf("decision = %+v, want mode %v reason %q", decision, tc.wantMode, tc.reason)
			}
			if tc.wantMode == llm.HistoryModeFullHistory && candidate.Turn.Kind != "" {
				t.Fatalf("candidate = %+v, want no anchor", candidate)
			}
		})
	}
}

// A tool result that carries an image cannot be replayed as a delta, even
// though it answers a call from the anchor turn: the request falls back to full
// history.
func TestResponsesContinuationAnchorCandidateRejectsAnImageToolResult(t *testing.T) {
	t.Parallel()
	anchor := responsesContinuationEligibleAssistantTurn("resp_1")
	anchor.Message = llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{
		Kind:     llm.ContentToolCall,
		ToolCall: &llm.ToolCallData{ID: "call_anchor", Name: "read_file", Type: "function"},
	}}}
	result := llm.ToolResultNamed("call_anchor", "read_file", "image", false)
	result.Content[0].ToolResult.ImageData = []byte{1}
	result.Content[0].ToolResult.ImageMediaType = "image/png"
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("first")),
		anchor,
		schema.NewTurn(schema.TurnToolResults, result),
	}

	_, decision := SelectContinuationAnchor(false, history)
	if decision.HistoryMode != llm.HistoryModeFullHistory || decision.Reason != "continuation_delta_unsafe_content" {
		t.Fatalf("decision = %+v, want full history for unsafe content", decision)
	}
}

// Attention resolutions carry no model input and cannot break a valid delta.
func TestAttentionTransparentTurns(t *testing.T) {
	t.Parallel()
	// No resolution turns -> returns history as-is.
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("hello")),
		schema.NewTurn(schema.TurnAssistant, llm.User("hi")),
	}
	got := attentionTransparentTurns(history)
	if !reflect.DeepEqual(got, history) {
		t.Fatal("history without resolution turns should be returned as-is")
	}
	// With resolution turns -> filtered out.
	resTurn := attentionResolution("attn_1")
	historyWithRes := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("hello")),
		resTurn,
		schema.NewTurn(schema.TurnAssistant, llm.User("hi")),
	}
	got = attentionTransparentTurns(historyWithRes)
	if len(got) != 2 {
		t.Fatalf("got %d turns, want 2 (resolution filtered)", len(got))
	}
	if got[0].Kind != schema.TurnUserInput || got[1].Kind != schema.TurnAssistant {
		t.Fatalf("filtered turns = %+v", got)
	}
	// Empty history.
	if got := attentionTransparentTurns(nil); len(got) != 0 {
		t.Fatalf("empty history = %d, want 0", len(got))
	}
}

func TestResponsesContinuationDeltaPassesOverTranscriptOnlyEntries(t *testing.T) {
	t.Parallel()
	anchor := schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
		{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "c1", Name: "read_file", Arguments: json.RawMessage(`{}`)}},
	}})
	delta := []schema.Turn{
		schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "c1", Name: "read_file", Content: "ok"}},
		}}),
		schema.NewTurn(schema.TurnUserInput, llm.User("next")),
	}
	if reason := responsesContinuationDeltaIneligibleReason(anchor, delta); reason != "" {
		t.Fatalf("the plain delta is ineligible (%s); the fixture no longer tests anything", reason)
	}
	if reason := responsesContinuationDeltaIneligibleReason(anchor, schematest.InterleaveTranscriptOnly(delta)); reason != "" {
		t.Fatalf("transcript-only entries made the delta ineligible: %s", reason)
	}
}

func attentionResolution(attentionID string) schema.Turn {
	turn := schema.NewTurn(schema.TurnAttentionResolution, llm.System("Attention resolved."))
	turn.AttentionResolution = &schema.AttentionResolutionInfo{
		AttentionID: attentionID,
		Disposition: "consumed",
	}
	return turn
}
