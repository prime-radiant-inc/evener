package model

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/schema/schematest"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

func TestResponsesContinuationPlanStorageOverride(t *testing.T) {
	t.Parallel()
	registry := llm.DefaultResponsesContinuationSupportRegistry()
	plan := continuationPlan()
	req := llm.Request{Store: new(bool)}
	if _, stored := ContinuationPlanDecision(registry, req, plan); stored != nil {
		t.Fatal("a plan that already allows storage should not need a second provider call")
	}
	plan.ContinuationStorageAllowed = false
	plan.StoragePolicyLabel = llm.ResponsesStoragePolicyPublicOpenAINoStore
	decision, stored := ContinuationPlanDecision(registry, req, plan)
	if decision.HistoryMode != llm.HistoryModeResponsesDelta || stored == nil || stored.Store == nil || !*stored.Store || *req.Store {
		t.Fatal("eligible public plan must propose storage on a separate request")
	}
	req.ConversationID = "existing"
	if _, stored := ContinuationPlanDecision(registry, req, plan); stored != nil {
		t.Fatal("an ineligible request must not ask to replan with storage")
	}
	req.ConversationID = ""
	support := registry[plan.EndpointFamily]
	support.StorageShapeProven = false
	registry[plan.EndpointFamily] = support
	if _, stored := ContinuationPlanDecision(registry, req, plan); stored != nil {
		t.Fatal("an unproven storage shape must not request storage")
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
	plan := continuationPlan()
	got := ContinuationFullHistoryRequest(req, plan, contextBoundaryNone)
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
	plan := continuationPlan()
	var state ContinuationState
	key, ok := ContinuationKeyForRequest(req, false)
	if !ok {
		t.Fatal("a completed continuation identity produced no rejection key")
	}
	state.Reject(key)

	rejected := func(req llm.Request, plan llm.ResponsesContinuationPlan, stream bool) bool {
		return state.Rejected(ContinuationKeyForPlan(req, plan, stream))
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
	var fresh ContinuationState
	if fresh.Rejected(ContinuationKeyForPlan(req, plan, false)) {
		t.Fatal("a new session inherited another session's rejection")
	}
	unkeyable := req
	unkeyable.Continuation = nil
	if _, ok := ContinuationKeyForRequest(unkeyable, false); ok {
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
	if !ShouldRetryContinuationAsFullHistory(delta, anchorMissing) {
		t.Fatal("a rejected delta anchor must earn a full-history retry")
	}
	fullHistory := []llm.Message{llm.User("PHASE8_FULL_HISTORY_MARKER"), llm.Assistant("prior assistant")}
	retry := ContinuationFullHistoryFallback(
		PriceRoute(registry.Resolved{Instance: "openai", ModelID: "primary"}, delta, false),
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
	fallback, ok := ContinuationModelFallback(registry.Resolved{Instance: "openai", ModelID: "fallback"}, delta, fullHistory)
	if !ok || fallback.HistoryMode != llm.HistoryModeFullHistory || fallback.PreviousResponseID != "" || fallback.Continuation != nil {
		t.Fatalf("model fallback = %+v ok=%v, want unanchored full history", fallback, ok)
	}
	if _, ok := ContinuationModelFallback(registry.Resolved{Instance: "openai", ModelID: "fallback"}, delta, nil); ok {
		t.Fatal("a delta without retained full history must refuse a model fallback rebuild")
	}
}

// A matching plan builds the delta request from the anchor while preserving
// the full history and shared plan identity; a mismatched plan builds full
// history with every message intact and the same plan identity.
func TestResponsesContinuationRequestForPlanChoosesDeltaOrFullHistory(t *testing.T) {
	t.Parallel()
	plan := continuationPlan()
	anchor := responsesContinuationEligibleAssistantTurn("resp_plan_anchor")
	anchor.ResponseIDHash = "cont-handle-v1:response_id:phase9"
	anchor.ResponseRequestFingerprint = plan.RequestFingerprint
	anchor.ResponseStorageScopeFingerprint = plan.StorageScopeFingerprint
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

	delta, fullHistory, deltaTurns := ContinuationRequest(false, req, plan, history, contextBoundaryNone)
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

	mismatchedPlan := plan
	mismatchedPlan.RequestFingerprint = "cont-req-v1:other"
	full, fullReplay, fullTurns := ContinuationRequest(false, req, mismatchedPlan, history, contextBoundaryNone)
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

// A continuation delta keeps only the leading system and developer messages of
// the full request, then every message the delta turns expand to.
func TestResponsesContinuationDeltaMessagesKeepLeadingInstructionsAndEveryDeltaTurn(t *testing.T) {
	t.Parallel()
	base := []llm.Message{llm.System("system"), llm.Developer("developer"), llm.User("old")}
	turns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("input")),
		schema.NewTurn(schema.TurnSteering, llm.User("steer")),
		schema.NewTurn(schema.TurnToolResults, llm.Message{Content: []llm.ContentPart{
			{Kind: llm.ContentText, Text: "ignored"},
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call", Name: "read_file", Content: "output"}},
		}}),
	}
	got := ContinuationDeltaMessages(base, turns)
	if len(got) != 5 || got[0].Role != llm.RoleSystem || got[1].Role != llm.RoleDeveloper || got[2].Text() != "input" || got[3].Text() != "steer" || got[4].Role != llm.RoleTool {
		t.Fatalf("delta messages = %#v, want system, developer, input, steer, tool result", got)
	}
	if kinds := ContinuationTurnKinds(turns); !slices.Equal(kinds, []string{string(schema.TurnUserInput), string(schema.TurnSteering), string(schema.TurnToolResults)}) {
		t.Fatalf("turn kinds = %v, want one per delta turn in order", kinds)
	}
}

func TestSessionAnchorTokenBudgetRecoveryClearsPrimaryAllocation(t *testing.T) {
	t.Parallel()
	primary := new(131_072)
	req := llm.Request{
		Provider:           "budget-gw",
		Model:              "test",
		Messages:           []llm.Message{llm.User("delta")},
		MaxTokens:          primary,
		HistoryMode:        llm.HistoryModeResponsesDelta,
		PreviousResponseID: "resp-anchor",
	}
	fullHistory := []llm.Message{llm.User(strings.Repeat("history ", 100))}
	fallback := ContinuationFullHistoryFallback(
		PriceRoute(registry.Resolved{Instance: "budget-gw", ModelID: "test"}, req, false), req, fullHistory)
	if fallback.MaxTokens != nil {
		t.Fatalf("anchor recovery MaxTokens = %d, want cleared before re-budgeting", *fallback.MaxTokens)
	}
}

func continuationRecoveryRequest() llm.Request {
	return llm.Request{
		Provider:           "openai",
		Model:              "primary",
		Messages:           []llm.Message{llm.User("delta")},
		HistoryMode:        llm.HistoryModeResponsesDelta,
		PreviousResponseID: "resp_anchor",
	}
}

// TestShouldRetryResponsesContinuationAsFullHistory_UnhealthyVerdict pins the
// unwrap leak at the predicate's own errors.As site: ProviderUnhealthyError
// unwraps to its last attempt error, so an anchor-missing attempt error stays
// visible through the verdict. The verdict is a decision about the provider's
// transport, not about the anchor, and must not be read as one.
func TestShouldRetryResponsesContinuationAsFullHistory_UnhealthyVerdict(t *testing.T) {
	t.Parallel()
	anchorMissing := llm.ErrorFromHTTPStatus("openai", 404, "previous_response resp_anchor not found", nil, nil)
	req := continuationRecoveryRequest()

	if !ShouldRetryContinuationAsFullHistory(req, anchorMissing) {
		t.Fatalf("bare anchor-missing error must still trigger continuation recovery")
	}
	verdict := &llm.ProviderUnhealthyError{Shape: "stall", Attempts: 4, Elapsed: 2 * time.Minute, LastErr: anchorMissing}
	if ShouldRetryContinuationAsFullHistory(req, verdict) {
		t.Fatalf("unhealthy verdict wrapping %v must not trigger continuation recovery", anchorMissing)
	}
}

// A request that is not a delta from an anchor has no continuation to recover,
// and an error that is not a provider error names no missing anchor, so none of
// them earns the full-history retry.
func TestContinuationRecovery_SkippedWhenThePreconditionsDoNotHold(t *testing.T) {
	t.Parallel()
	anchorMissing := llm.ErrorFromHTTPStatus("openai", 404, "previous_response resp_anchor not found", nil, nil)
	notADelta := continuationRecoveryRequest()
	notADelta.HistoryMode = llm.HistoryModeFullHistory
	noAnchor := continuationRecoveryRequest()
	noAnchor.PreviousResponseID = "  "
	for _, tc := range []struct {
		name string
		req  llm.Request
		err  error
	}{
		{"full-history request", notADelta, anchorMissing},
		{"delta without an anchor", noAnchor, anchorMissing},
		{"non-provider error", continuationRecoveryRequest(), errors.New("plain")},
		{"nil error", continuationRecoveryRequest(), nil},
	} {
		if ShouldRetryContinuationAsFullHistory(tc.req, tc.err) {
			t.Errorf("%s: continuation recovery fired", tc.name)
		}
	}
}

// The plan and matching anchor share request and storage scope fingerprints.
func continuationPlan() llm.ResponsesContinuationPlan {
	return llm.ResponsesContinuationPlan{
		EndpointFamily:             llm.ResponsesEndpointFamilyOpenAIPublic,
		RequestFingerprint:         "cont-req-v1:phase4d",
		StorageScopeFingerprint:    "cont-scope-v1:phase4d",
		StoragePolicyLabel:         llm.ResponsesStoragePolicyPublicOpenAIStore,
		ContinuationStorageAllowed: true,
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
