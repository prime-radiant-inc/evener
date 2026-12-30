package model

import (
	"errors"
	"strings"

	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// ContinuationState owns one session's rejected Responses
// continuation routes. The session keeps its mu lock around the disabled map.
type ContinuationState map[ContinuationKey]bool

func (c *ContinuationState) Reject(key ContinuationKey) {
	if *c == nil {
		*c = make(ContinuationState)
	}
	(*c)[key] = true
}

func (c ContinuationState) Rejected(key ContinuationKey) bool {
	return c[key]
}

// ContinuationPlanningAllowed reports whether the configured mode and
// projection permit a continuation plan.
func ContinuationPlanningAllowed(configured string, heldDropped bool) bool {
	if heldDropped {
		return false
	}
	return llm.ResponsesContinuationMode(strings.TrimSpace(configured)) == llm.ResponsesContinuationAuto
}

func ContinuationRegistryHasEnabledSupport(registry map[llm.ResponsesEndpointFamily]llm.ResponsesContinuationSupport) bool {
	for _, support := range registry {
		if support.Enabled {
			return true
		}
	}
	return false
}

// ContinuationPlanDecision proposes a stored request only when the provider
// must replan. The caller keeps the original until the provider allows storage.
func ContinuationPlanDecision(registry map[llm.ResponsesEndpointFamily]llm.ResponsesContinuationSupport, req llm.Request, plan llm.ResponsesContinuationPlan) (llm.ResponsesContinuationDecision, *llm.Request) {
	support := llm.ResponsesContinuationSupportFor(registry, plan.EndpointFamily)
	decision := llm.DecideResponsesContinuationForRequest(llm.ResponsesContinuationAuto, support, req)
	if decision.HistoryMode == llm.HistoryModeResponsesDelta && !plan.ContinuationStorageAllowed &&
		support.StorageShapeProven && plan.StoragePolicyLabel == llm.ResponsesStoragePolicyPublicOpenAINoStore {
		stored, _ := llm.ApplyResponsesContinuationStoreOverride(req, llm.ResponsesStoragePolicyPublicOpenAIStore)
		return decision, &stored
	}
	return decision, nil
}

func responsesContinuationCandidateMatchesPlan(candidate ContinuationAnchor, plan llm.ResponsesContinuationPlan) bool {
	return strings.TrimSpace(candidate.Turn.ResponseID) != "" &&
		candidate.Turn.ResponseRequestFingerprint == plan.RequestFingerprint &&
		candidate.Turn.ResponseStorageScopeFingerprint == plan.StorageScopeFingerprint &&
		candidate.Turn.ResponseContextMarker == responseContextMarkerV2
}

type ContinuationKey struct {
	Provider                string
	Model                   string
	EndpointFamily          string
	StorageScopeFingerprint string
	StoragePolicyLabel      string
	Stream                  bool
}

func ContinuationKeyForPlan(req llm.Request, plan llm.ResponsesContinuationPlan, stream bool) ContinuationKey {
	return continuationKeyForMetadata(req, responsesContinuationMetadata(plan, ""), stream)
}

func continuationKeyForMetadata(req llm.Request, meta *llm.ContinuationMetadata, stream bool) ContinuationKey {
	if meta == nil {
		return ContinuationKey{}
	}
	return ContinuationKey{
		Provider:                strings.TrimSpace(req.Provider),
		Model:                   strings.TrimSpace(req.Model),
		EndpointFamily:          strings.TrimSpace(meta.EndpointFamily),
		StorageScopeFingerprint: strings.TrimSpace(meta.StorageScopeFingerprint),
		StoragePolicyLabel:      strings.TrimSpace(meta.StoragePolicyLabel),
		Stream:                  stream,
	}
}

func ContinuationKeyForRequest(req llm.Request, stream bool) (ContinuationKey, bool) {
	key := continuationKeyForMetadata(req, req.Continuation, stream)
	if key.Provider == "" || key.Model == "" || key.EndpointFamily == "" ||
		key.StorageScopeFingerprint == "" || key.StoragePolicyLabel == "" {
		return ContinuationKey{}, false
	}
	return key, true
}

func ShouldRetryContinuationAsFullHistory(req llm.Request, err error) bool {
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

// ContinuationFullHistoryRequest builds the full-history
// request carrying the plan's identity under the current context marker.
func ContinuationFullHistoryRequest(req llm.Request, plan llm.ResponsesContinuationPlan, boundary string) llm.Request {
	req, _ = llm.ApplyResponsesContinuationStoreOverride(req, plan.StoragePolicyLabel)
	req.HistoryMode = llm.HistoryModeFullHistory
	req.Continuation = responsesContinuationMetadata(plan, boundary)
	return req
}

// ContinuationRequest builds the request a plan earns: a delta
// from the matching anchor with the full history retained for a rejected-anchor
// retry, or full history carrying the plan's identity. Session projects live
// media and prices the result.
func ContinuationRequest(systemPromptAsUser bool, req llm.Request, plan llm.ResponsesContinuationPlan, historyTurns []schema.Turn, boundary string) (llm.Request, []llm.Message, []schema.Turn) {
	candidate, anchorDecision := SelectContinuationAnchor(systemPromptAsUser, historyTurns)
	if anchorDecision.HistoryMode == llm.HistoryModeResponsesDelta && responsesContinuationCandidateMatchesPlan(candidate, plan) {
		fullHistory := append([]llm.Message(nil), req.Messages...)
		req, _ = llm.ApplyResponsesContinuationStoreOverride(req, plan.StoragePolicyLabel)
		req.HistoryMode = llm.HistoryModeResponsesDelta
		req.PreviousResponseID = strings.TrimSpace(candidate.Turn.ResponseID)
		req.Messages = ContinuationDeltaMessages(req.Messages, candidate.Delta)
		req.Continuation = responsesContinuationMetadata(plan, boundary)
		req.Continuation.PreviousResponseIDHash = candidate.Turn.ResponseIDHash
		req.Continuation.AnchorTurnIndex = candidate.TurnIndex
		req.Continuation.DeltaTurnCount = len(candidate.Delta)
		req.Continuation.DeltaTurnKinds = ContinuationTurnKinds(candidate.Delta)
		return req, fullHistory, candidate.Delta
	}
	return ContinuationFullHistoryRequest(req, plan, boundary), nil, nil
}

// ContinuationFullHistoryFallback rebuilds the delta request as
// the full history the round kept for it, for the one retry a rejected anchor
// earns. route is priced for the request it builds: both its history and its
// tool list change with the rebuild.
func ContinuationFullHistoryFallback(route Route, req llm.Request, fullHistory []llm.Message) llm.Request {
	fallbackReq := req
	fallbackReq.HistoryMode = llm.HistoryModeFullHistoryFallback
	fallbackReq.Messages = append([]llm.Message(nil), fullHistory...)
	fallbackReq.MaxTokens = nil
	fallbackReq.InputTokensEstimate = 0
	fallbackReq.PreviousResponseID = ""
	fallbackReq.ConversationID = ""
	fallbackReq.Continuation = nil
	return route.WithFullHistoryInputEstimate(fallbackReq)
}

// ContinuationModelFallback un-anchors a request for a
// different model. A continuation delta can be relabeled as full history only
// when the round retained that full history; otherwise it refuses construction.
// The returned request carries res's identity and the round's full history,
// unpriced: a fallback that projects the messages for its own target would
// waste an estimate taken here, so the caller prices it once, after those
// projections.
func ContinuationModelFallback(res registry.Resolved, req llm.Request, fullHistory []llm.Message) (llm.Request, bool) {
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

func ContinuationDeltaMessages(base []llm.Message, deltaTurns []schema.Turn) []llm.Message {
	messages := make([]llm.Message, 0, len(base)+len(deltaTurns))
	for _, msg := range base {
		if msg.Role != llm.RoleSystem && msg.Role != llm.RoleDeveloper {
			break
		}
		messages = append(messages, msg)
	}
	// Responses-continuation delta path (openai target): the Responses builder
	// keeps its own reasoning guard, and SelectContinuationAnchor
	// already filtered self-echo TurnNotesContext turns against the full history.
	messages = append(messages, replay.Expand(deltaTurns, replay.Scope{NotesSelfEchoFiltered: true})...)
	return messages
}

func ContinuationTurnKinds(turns []schema.Turn) []string {
	kinds := make([]string, 0, len(turns))
	for _, turn := range turns {
		kinds = append(kinds, string(turn.Kind))
	}
	return kinds
}
