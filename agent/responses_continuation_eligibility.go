package agent

import (
	"errors"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// responsesContinuationState owns one session's rejected Responses
// continuation routes. The session keeps its mu lock around the disabled map.
type responsesContinuationState struct {
	disabled map[responsesContinuationDisabledKey]bool
}

func (c *responsesContinuationState) reject(key responsesContinuationDisabledKey) {
	if c.disabled == nil {
		c.disabled = map[responsesContinuationDisabledKey]bool{}
	}
	c.disabled[key] = true
}

func (c *responsesContinuationState) rejected(key responsesContinuationDisabledKey) bool {
	return c.disabled[key]
}

// responsesContinuationPlanningAllowed reports whether the configured mode and
// projection permit a continuation plan.
func responsesContinuationPlanningAllowed(configured string, heldDropped bool) bool {
	if heldDropped {
		return false
	}
	return llm.ResponsesContinuationMode(strings.TrimSpace(configured)) == llm.ResponsesContinuationAuto
}

func responsesContinuationRegistryHasEnabledSupport(registry map[llm.ResponsesEndpointFamily]llm.ResponsesContinuationSupport) bool {
	for _, support := range registry {
		if support.Enabled {
			return true
		}
	}
	return false
}

func responsesContinuationPlanDecision(registry map[llm.ResponsesEndpointFamily]llm.ResponsesContinuationSupport, req llm.Request, plan llm.ResponsesContinuationPlan) (llm.ResponsesContinuationSupport, llm.ResponsesContinuationDecision) {
	support := llm.ResponsesContinuationSupportFor(registry, plan.EndpointFamily)
	return support, llm.DecideResponsesContinuationForRequest(llm.ResponsesContinuationAuto, support, req)
}

func responsesContinuationStorageOverrideNeeded(plan llm.ResponsesContinuationPlan, support llm.ResponsesContinuationSupport) bool {
	return !plan.ContinuationStorageAllowed &&
		support.StorageShapeProven &&
		plan.StoragePolicyLabel == llm.ResponsesStoragePolicyPublicOpenAINoStore
}

func responsesContinuationHistoryStillCurrent(historyTurns []schema.Turn, override func(responsesContinuationHistoryReservation, []schema.Turn) bool) bool {
	reservation := reserveResponsesContinuationHistoryBase(historyTurns)
	current := responsesContinuationHistoryBaseStillCurrent(reservation, historyTurns)
	if override != nil {
		current = override(reservation, historyTurns)
	}
	return current
}

func responsesContinuationCandidateMatchesPlan(candidate responsesContinuationAnchorCandidate, plan llm.ResponsesContinuationPlan) bool {
	return strings.TrimSpace(candidate.Turn.ResponseID) != "" &&
		candidate.Turn.ResponseRequestFingerprint == plan.RequestFingerprint &&
		candidate.Turn.ResponseStorageScopeFingerprint == plan.StorageScopeFingerprint &&
		candidate.Turn.ResponseContextMarker == responseContextMarkerV2
}

type responsesContinuationDisabledKey struct {
	Provider                string
	Model                   string
	EndpointFamily          string
	StorageScopeFingerprint string
	StoragePolicyLabel      string
	Stream                  bool
}

func responsesContinuationDisabledKeyForPlan(req llm.Request, plan llm.ResponsesContinuationPlan, stream bool) responsesContinuationDisabledKey {
	return responsesContinuationDisabledKey{
		Provider:                strings.TrimSpace(req.Provider),
		Model:                   strings.TrimSpace(req.Model),
		EndpointFamily:          strings.TrimSpace(string(plan.EndpointFamily)),
		StorageScopeFingerprint: strings.TrimSpace(plan.StorageScopeFingerprint),
		StoragePolicyLabel:      strings.TrimSpace(plan.StoragePolicyLabel),
		Stream:                  stream,
	}
}

func responsesContinuationDisabledKeyForMetadata(req llm.Request, meta *llm.ContinuationMetadata, stream bool) responsesContinuationDisabledKey {
	if meta == nil {
		return responsesContinuationDisabledKey{}
	}
	return responsesContinuationDisabledKey{
		Provider:                strings.TrimSpace(req.Provider),
		Model:                   strings.TrimSpace(req.Model),
		EndpointFamily:          strings.TrimSpace(meta.EndpointFamily),
		StorageScopeFingerprint: strings.TrimSpace(meta.StorageScopeFingerprint),
		StoragePolicyLabel:      strings.TrimSpace(meta.StoragePolicyLabel),
		Stream:                  stream,
	}
}

func responsesContinuationDisabledKeyForRequest(req llm.Request, stream bool) (responsesContinuationDisabledKey, bool) {
	key := responsesContinuationDisabledKeyForMetadata(req, req.Continuation, stream)
	if key.Provider == "" || key.Model == "" || key.EndpointFamily == "" ||
		key.StorageScopeFingerprint == "" || key.StoragePolicyLabel == "" {
		return responsesContinuationDisabledKey{}, false
	}
	return key, true
}

func shouldRetryResponsesContinuationAsFullHistory(req llm.Request, err error) bool {
	if req.HistoryMode != llm.HistoryModeResponsesDelta {
		return false
	}
	if strings.TrimSpace(req.PreviousResponseID) == "" {
		return false
	}
	// An unhealthy verdict settles the round from any group (spec: component 2),
	// and the recovery re-call is another full retry group against the endpoint
	// RetryStream just indicted. Checked before the llm.Error match because the
	// verdict unwraps to its last attempt error, so an anchor-missing attempt
	// error would otherwise be read straight through the verdict.
	if _, ok := errors.AsType[*llm.ProviderUnhealthyError](err); ok {
		return false
	}
	var llmErr llm.Error
	if !errors.As(err, &llmErr) {
		return false
	}
	code := strings.ToLower(strings.TrimSpace(llmErr.ErrorCode()))
	if code == "previous_response_not_found" {
		return true
	}
	message := strings.ToLower(strings.TrimSpace(llmErr.Error()))
	return (strings.Contains(message, "previous_response") && strings.Contains(message, "not found")) ||
		(strings.Contains(message, "previous response") && (strings.Contains(message, "not found") || strings.Contains(message, "expired")))
}

func responsesContinuationMetadata(plan llm.ResponsesContinuationPlan, boundary string) *llm.ContinuationMetadata {
	return &llm.ContinuationMetadata{
		EndpointFamily:          string(plan.EndpointFamily),
		RequestFingerprint:      plan.RequestFingerprint,
		ContextMarker:           responseContextMarkerV2,
		ContextBoundary:         boundary,
		StoragePolicyLabel:      plan.StoragePolicyLabel,
		StorageScopeFingerprint: plan.StorageScopeFingerprint,
	}
}

// responsesContinuationFullHistoryRequestForPlan builds the full-history
// request carrying the plan's identity under the current context marker.
func responsesContinuationFullHistoryRequestForPlan(req llm.Request, plan llm.ResponsesContinuationPlan, boundary string) llm.Request {
	req, _ = llm.ApplyResponsesContinuationStoreOverride(req, plan.StoragePolicyLabel)
	req.HistoryMode = llm.HistoryModeFullHistory
	req.Continuation = responsesContinuationMetadata(plan, boundary)
	return req
}

// responsesContinuationRequestForPlan builds the request a plan earns: a delta
// from the matching anchor with the full history retained for a rejected-anchor
// retry, or full history carrying the plan's identity. Session projects live
// media and prices the result.
func responsesContinuationRequestForPlan(cfg SessionConfig, req llm.Request, plan llm.ResponsesContinuationPlan, historyTurns []schema.Turn, boundary string) (llm.Request, []llm.Message, []schema.Turn) {
	candidate, anchorDecision := selectResponsesContinuationAnchorCandidate(cfg, historyTurns)
	if anchorDecision.HistoryMode == llm.HistoryModeResponsesDelta && responsesContinuationCandidateMatchesPlan(candidate, plan) {
		fullHistory := append([]llm.Message(nil), req.Messages...)
		req, _ = llm.ApplyResponsesContinuationStoreOverride(req, plan.StoragePolicyLabel)
		req.HistoryMode = llm.HistoryModeResponsesDelta
		req.PreviousResponseID = strings.TrimSpace(candidate.Turn.ResponseID)
		req.Messages = responsesContinuationDeltaMessages(req.Messages, candidate.Delta)
		req.Continuation = responsesContinuationMetadata(plan, boundary)
		req.Continuation.PreviousResponseIDHash = candidate.Turn.ResponseIDHash
		req.Continuation.AnchorTurnIndex = candidate.TurnIndex
		req.Continuation.DeltaTurnCount = len(candidate.Delta)
		req.Continuation.DeltaTurnKinds = responsesContinuationTurnKinds(candidate.Delta)
		return req, fullHistory, candidate.Delta
	}
	return responsesContinuationFullHistoryRequestForPlan(req, plan, boundary), nil, nil
}

// responsesContinuationFullHistoryFallbackRequest rebuilds the delta request as
// the full history the round kept for it, for the one retry a rejected anchor
// earns. route is priced for the request it builds: both its history and its
// tool list change with the rebuild.
func responsesContinuationFullHistoryFallbackRequest(route roundRoute, req llm.Request, fullHistory []llm.Message) llm.Request {
	fallbackReq := req
	fallbackReq.HistoryMode = llm.HistoryModeFullHistoryFallback
	fallbackReq.Messages = append([]llm.Message(nil), fullHistory...)
	fallbackReq.MaxTokens = nil
	fallbackReq.InputTokensEstimate = 0
	fallbackReq.PreviousResponseID = ""
	fallbackReq.ConversationID = ""
	fallbackReq.Continuation = nil
	return route.withFullHistoryInputEstimate(fallbackReq)
}

// responsesContinuationModelFallbackRequest un-anchors a request for a
// different model. A continuation delta can be relabeled as full history only
// when the round retained that full history; otherwise it refuses construction.
// The returned request carries res's identity and the round's full history,
// unpriced: a fallback that projects the messages for its own target would
// waste an estimate taken here, so the caller prices it once, after those
// projections.
func responsesContinuationModelFallbackRequest(res registry.Resolved, req llm.Request, fullHistory []llm.Message) (llm.Request, bool) {
	if req.HistoryMode == llm.HistoryModeResponsesDelta && len(fullHistory) == 0 {
		return llm.Request{}, false
	}
	fallbackReq := req
	// The request now belongs to the fallback's row, so it carries that row's
	// identity before anything prices it: the estimator reads the names a request
	// carries alongside the resolved row, and the primary's names would decide a
	// media family or a name-based thinking rule the fallback never speaks.
	fallbackReq.Provider = res.Instance
	fallbackReq.Model = res.ModelID
	fallbackReq.HistoryMode = llm.HistoryModeFullHistory
	if len(fullHistory) > 0 {
		fallbackReq.Messages = append([]llm.Message(nil), fullHistory...)
	}
	fallbackReq.MaxTokens = nil
	// Both shadows describe the primary's request, so neither may ride a request
	// rebuilt for another row: the caller stamps its own.
	fallbackReq.InputTokensEstimate = 0
	fallbackReq.FullHistoryInputTokensEstimate = 0
	fallbackReq.PreviousResponseID = ""
	fallbackReq.ConversationID = ""
	fallbackReq.Continuation = nil
	return fallbackReq, true
}

// responseContextMarkerV2 gates Responses continuation anchor eligibility. The
// marker is stamped on each turn the continuation-aware schema writes, and a
// turn is an anchor only when it carries this exact value. It is bumped
// whenever replay's projection of a stored turn changes: an anchor's text never
// reaches a delta request, so a prefix written before the change could hold
// model text the current replay escapes, and a turn the earlier version stamped
// must send full history once — where the projection lands — before a turn this
// version stamped anchors a delta again.
const responseContextMarkerV2 = "cont-ctx-v2"

type responsesContinuationAnchorCandidate struct {
	TurnIndex int
	Turn      schema.Turn
	Delta     []schema.Turn
}

type responsesContinuationHistoryReservation struct {
	TurnCount int
	LastKind  schema.TurnKind
	LastStamp time.Time
}

func selectResponsesContinuationAnchorCandidate(cfg SessionConfig, history []schema.Turn) (responsesContinuationAnchorCandidate, llm.ResponsesContinuationDecision) {
	if cfg.SystemPromptAsUser {
		return responsesContinuationAnchorCandidate{}, llm.ResponsesContinuationDecision{
			HistoryMode: llm.HistoryModeFullHistory,
			Reason:      "continuation_system_prompt_as_user",
		}
	}

	boundaryIndex := latestContextBoundaryIndex(history)
	activeStart := boundaryIndex + 1
	anchorIndex := -1
	for i := len(history) - 1; i >= activeStart; i-- {
		if history[i].Kind == schema.TurnAssistant {
			anchorIndex = i
			break
		}
	}
	if anchorIndex < 0 {
		return responsesContinuationAnchorCandidate{}, llm.ResponsesContinuationDecision{
			HistoryMode: llm.HistoryModeFullHistory,
			Reason:      "continuation_no_active_anchor",
		}
	}

	anchor := history[anchorIndex]
	if !turnHasResponsesContinuationMetadata(anchor) {
		return responsesContinuationAnchorCandidate{}, llm.ResponsesContinuationDecision{
			HistoryMode: llm.HistoryModeFullHistory,
			Reason:      "continuation_anchor_metadata_missing",
		}
	}
	if responsesContinuationAnchorBoundaryStale(anchor, history, boundaryIndex) {
		return responsesContinuationAnchorCandidate{}, llm.ResponsesContinuationDecision{
			HistoryMode: llm.HistoryModeFullHistory,
			Reason:      "continuation_anchor_boundary_stale",
		}
	}

	delta := responsesContinuationDeltaTurns(history, anchorIndex+1)
	if len(delta) == 0 {
		return responsesContinuationAnchorCandidate{}, llm.ResponsesContinuationDecision{
			HistoryMode: llm.HistoryModeFullHistory,
			Reason:      "continuation_delta_empty",
		}
	}
	if reason := responsesContinuationDeltaIneligibleReason(anchor, delta); reason != "" {
		return responsesContinuationAnchorCandidate{}, llm.ResponsesContinuationDecision{
			HistoryMode: llm.HistoryModeFullHistory,
			Reason:      reason,
		}
	}
	if responsesContinuationAnchorRewritten(anchor) {
		return responsesContinuationAnchorCandidate{}, llm.ResponsesContinuationDecision{
			HistoryMode: llm.HistoryModeFullHistory,
			Reason:      "continuation_anchor_frame_escaped",
		}
	}

	return responsesContinuationAnchorCandidate{
		TurnIndex: anchorIndex,
		Turn:      anchor,
		Delta:     delta,
	}, llm.ResponsesContinuationDecision{
		HistoryMode: llm.HistoryModeResponsesDelta,
		Reason:      "continuation_anchor_candidate",
	}
}

func responsesContinuationDeltaTurns(history []schema.Turn, start int) []schema.Turn {
	if start >= len(history) {
		return nil
	}
	tail := history[start:]
	for i := start; i < len(history); i++ {
		if history[i].Kind == schema.TurnNotesContext && isNotesSelfEchoTurn(history, i) {
			filtered := make([]schema.Turn, 0, len(tail)-1)
			filtered = append(filtered, history[start:i]...)
			for j := i + 1; j < len(history); j++ {
				if history[j].Kind == schema.TurnNotesContext && isNotesSelfEchoTurn(history, j) {
					continue
				}
				filtered = append(filtered, history[j])
			}
			return attentionTransparentTurns(filtered)
		}
	}
	return attentionTransparentTurns(tail)
}

func responsesContinuationDeltaIneligibleReason(anchor schema.Turn, delta []schema.Turn) string {
	anchorToolCallIDs := responsesContinuationToolCallIDs(anchor.Message)
	for _, turn := range delta {
		if turn.Kind.TranscriptOnly() {
			continue // never on the wire, so nothing a continuation must carry
		}
		switch {
		case turn.Kind == schema.TurnUserInput || turn.Kind.HarnessContext():
			// Conversation and harness context are eligible as they stand;
			// the unsafe-content check below still applies.
		case turn.Kind == schema.TurnToolResults || turn.Kind == schema.TurnTool:
			if reason := responsesContinuationToolResultsIneligibleReason(turn.Message, anchorToolCallIDs); reason != "" {
				return reason
			}
		default:
			return "continuation_delta_unsupported_turn_kind"
		}
		if responsesContinuationMessageHasUnsafeDeltaContent(turn.Message) {
			return "continuation_delta_unsafe_content"
		}
	}
	return ""
}

func responsesContinuationToolCallIDs(msg llm.Message) map[string]struct{} {
	ids := map[string]struct{}{}
	for _, part := range msg.Content {
		if part.Kind != llm.ContentToolCall || part.ToolCall == nil {
			continue
		}
		id := strings.TrimSpace(part.ToolCall.ID)
		if id != "" {
			ids[id] = struct{}{}
		}
	}
	return ids
}

// responsesContinuationAnchorRewritten reports whether replay would rewrite the
// anchor's assistant text. A delta names the anchor with previous_response_id
// and sends only the turns after it, so the anchor's text never reaches the
// request: a rewrite applied to the local copy would leave the provider's
// stored assistant output — a fabricated answers frame included — in front of
// the model. An anchor replay rewrites is therefore not a delta anchor, and the
// request falls back to full history, where the rewrite lands.
func responsesContinuationAnchorRewritten(anchor schema.Turn) bool {
	return escapeTurnFrames(anchor, anchor.Message).Text() != anchor.Message.Text()
}

func responsesContinuationToolResultsIneligibleReason(msg llm.Message, anchorToolCallIDs map[string]struct{}) string {
	for _, part := range msg.Content {
		if part.Kind != llm.ContentToolResult || part.ToolResult == nil {
			continue
		}
		if len(part.ToolResult.ImageData) > 0 || strings.TrimSpace(part.ToolResult.ImageMediaType) != "" {
			return "continuation_delta_unsafe_content"
		}
		callID := strings.TrimSpace(part.ToolResult.ToolCallID)
		if callID == "" {
			return "continuation_delta_orphaned_tool_result"
		}
		if _, ok := anchorToolCallIDs[callID]; !ok {
			return "continuation_delta_orphaned_tool_result"
		}
	}
	return ""
}

func responsesContinuationMessageHasUnsafeDeltaContent(msg llm.Message) bool {
	for _, part := range msg.Content {
		switch part.Kind {
		case llm.ContentText:
		case llm.ContentToolResult:
		default:
			return true
		}
	}
	return false
}

func reserveResponsesContinuationHistoryBase(history []schema.Turn) responsesContinuationHistoryReservation {
	reservation := responsesContinuationHistoryReservation{TurnCount: len(history)}
	if len(history) == 0 {
		return reservation
	}
	last := history[len(history)-1]
	reservation.LastKind = last.Kind
	reservation.LastStamp = last.Timestamp
	return reservation
}

func responsesContinuationHistoryBaseStillCurrent(reservation responsesContinuationHistoryReservation, history []schema.Turn) bool {
	if reservation.TurnCount != len(history) {
		return false
	}
	if len(history) == 0 {
		return reservation.LastKind == "" && reservation.LastStamp.IsZero()
	}
	last := history[len(history)-1]
	return reservation.LastKind == last.Kind && reservation.LastStamp.Equal(last.Timestamp)
}

func latestContextBoundaryIndex(history []schema.Turn) int {
	for i := range slices.Backward(history) {
		switch history[i].Kind {
		case schema.TurnCheckpoint, schema.TurnSummary:
			return i
		}
	}
	return -1
}

// contextBoundaryNone names the boundary a request was planned against when
// history held no checkpoint or summary. A turn with an empty name predates the
// field, so it is never checked against the current boundary: older sessions
// keep anchoring as they did.
const contextBoundaryNone = "none"

// contextBoundaryIdentity names one context boundary turn. Its kind and
// timestamp identify it: a fold's new checkpoint or summary always has a later
// timestamp, while a rewrite that moves the same boundary to another index
// keeps its name.
func contextBoundaryIdentity(boundary schema.Turn) string {
	return string(boundary.Kind) + "@" + boundary.Timestamp.UTC().Format(time.RFC3339Nano)
}

// responsesContinuationBoundaryIdentity names the active context boundary in
// history, or contextBoundaryNone when there is none.
func responsesContinuationBoundaryIdentity(history []schema.Turn) string {
	idx := latestContextBoundaryIndex(history)
	if idx < 0 {
		return contextBoundaryNone
	}
	return contextBoundaryIdentity(history[idx])
}

// responsesContinuationAnchorBoundaryStale reports whether anchor was planned
// against a different context boundary than history now holds. A response that
// landed after a fold published a new boundary was planned against the old (or
// absent) one, so its provider context lacks the new checkpoint and it must not
// anchor a delta that would omit it (#6734).
func responsesContinuationAnchorBoundaryStale(anchor schema.Turn, history []schema.Turn, boundaryIndex int) bool {
	planned := strings.TrimSpace(anchor.ResponseContextBoundary)
	if planned == "" {
		return false
	}
	current := contextBoundaryNone
	if boundaryIndex >= 0 {
		current = contextBoundaryIdentity(history[boundaryIndex])
	}
	return planned != current
}

func turnHasResponsesContinuationMetadata(turn schema.Turn) bool {
	return strings.TrimSpace(turn.ResponseID) != "" &&
		strings.TrimSpace(turn.ResponseIDHash) != "" &&
		strings.TrimSpace(turn.ResponseEndpoint) != "" &&
		strings.TrimSpace(turn.ResponseStorageScopeFingerprint) != "" &&
		strings.TrimSpace(turn.ResponseRequestFingerprint) != "" &&
		strings.TrimSpace(turn.ResponseContextMarker) == responseContextMarkerV2
}
