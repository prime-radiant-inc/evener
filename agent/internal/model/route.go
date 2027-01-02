package model

import (
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// Route is one configured route with the byte count of the tool list it puts
// on the wire for one round, measured once when the round was prepared. Every
// admission and estimate the round takes bills that one measurement: a builder
// rewrites a tool schema before sending it, so pricing a route's emission at
// each site re-marshals the same emitted list for the same request.
//
// resolved carries the round's effective context window, which the profile's
// own row need not: an instance window override reaches admission through the
// profile, not the registry.
type Route struct {
	resolved  registry.Resolved
	toolBytes int
}

// PriceRoute measures, once, the byte count of the tool list that res emits
// for req. An override route is priced from the catalog it marshals: the list
// it is handed. Every admission and estimate taken for the same route request
// reuses the answer.
func PriceRoute(res registry.Resolved, req llm.Request, override bool) Route {
	return Route{resolved: res, toolBytes: llm.EffectiveToolsJSONBytes(req, res, override)}
}

// Resolved returns the registry row the route was priced for.
func (r Route) Resolved() registry.Resolved { return r.resolved }

// Estimate returns the local input estimate for req over this route's measured
// tool list.
func (r Route) Estimate(req llm.Request) llm.InputTokenCount {
	return llm.EstimateInputTokensWithToolBytes(r.resolved, req, r.toolBytes)
}

// Admit constrains req to this route's input, output, and total-context
// limits, pricing the tool list measured when the route was priced.
func (r Route) Admit(req llm.Request) (llm.Request, llm.TokenBudget, error) {
	return llm.ApplyTokenBudgetWithToolBytes(req, r.resolved, r.toolBytes)
}

// WithInputEstimate stamps req with its local estimate over this route.
func (r Route) WithInputEstimate(req llm.Request) llm.Request {
	req.InputTokensEstimate = r.Estimate(req).Tokens
	return req
}

// WithFullHistoryInputEstimate stamps both estimates. A request priced for one
// route bills one conversation under either history mode, so the two readings
// are the same number.
func (r Route) WithFullHistoryInputEstimate(req llm.Request) llm.Request {
	req = r.WithInputEstimate(req)
	req.FullHistoryInputTokensEstimate = req.InputTokensEstimate
	return req
}

func previewStarvesThinkingBudget(profile *provider.Profile, req llm.Request, budget llm.TokenBudget) bool {
	if req.UncachedTailMessages <= 0 || !budget.LimitedOutput || req.MaxTokens == nil || *req.MaxTokens > llm.MinimumThinkingBudgetTokens || profile == nil {
		return false
	}
	res := profile.Resolved()
	if res.Protocol != registry.ProtocolAnthropic || req.ReasoningEffort == nil || *req.ReasoningEffort == "" || *req.ReasoningEffort == llm.ReasoningEffortNone {
		return false
	}
	shape := registry.StringValue(res.Caps.ThinkingShape)
	return (shape == "budget" || shape == "budget+effort") && llm.ReasoningBudget(*req.ReasoningEffort) > 0
}

// TryOverlayPendingToolPreviews attempts to overlay unconsumed one-turn tool
// previews onto a built digest request, billing the preview's incremental cost
// on top of the digest request's full-history estimate so a provider-measured
// baseline with too little headroom declines it. When the preview exceeds the
// route's input/context limits or leaves too little output room for Anthropic
// budget thinking, it declines without clearing pendingToolPreviews so a larger
// fallback route can still evaluate the preview.
func TryOverlayPendingToolPreviews(profile *provider.Profile, route Route, baseReq llm.Request, turns []schema.Turn, previews map[string]string) (llm.Request, llm.TokenBudget, bool) {
	overlaidMsgs, uncachedTail := replay.OverlayPendingToolPreviewsMessages(baseReq.Messages, turns, previews)
	if uncachedTail <= 0 {
		return llm.Request{}, llm.TokenBudget{}, false
	}
	cand := baseReq
	cand.Messages = overlaidMsgs
	cand.UncachedTailMessages = uncachedTail
	cand.HistoryMode = llm.HistoryModeFullHistory
	cand.PreviousResponseID = ""
	cand.ConversationID = ""
	cand.Continuation = nil
	cand = route.WithInputEstimate(cand)
	if baseReq.FullHistoryInputTokensEstimate > 0 {
		if baseReq.InputTokensEstimate == 0 {
			baseReq = route.WithInputEstimate(baseReq)
		}
		previewDelta := max(0, cand.InputTokensEstimate-baseReq.InputTokensEstimate)
		cand.FullHistoryInputTokensEstimate = max(baseReq.FullHistoryInputTokensEstimate+previewDelta, cand.InputTokensEstimate)
	} else {
		cand.FullHistoryInputTokensEstimate = cand.InputTokensEstimate
	}
	admitted, ovBudget, err := route.Admit(cand)
	if err != nil || previewStarvesThinkingBudget(profile, admitted, ovBudget) {
		return llm.Request{}, llm.TokenBudget{}, false
	}
	return admitted, ovBudget, true
}
