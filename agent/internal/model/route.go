package model

import (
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
