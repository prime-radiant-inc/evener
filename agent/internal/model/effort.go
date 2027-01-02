package model

import "primeradiant.com/evener/llm"

// defaultReasoningEffort is what a reasoning model runs at when nothing
// configured it and no model data states a better default.
const defaultReasoningEffort = "medium"

// ResolveRequestEffort is the one rule for the effort a request carries, shared
// by the primary and fallback paths:
//
//   - A model that does not reason (catalog, live /models, or providers.toml
//     reasoning=false) never gets an effort, even if one is configured;
//     ClampReasoningEffort would pass it through an empty level list and the
//     provider would 400.
//   - An explicit off ("none") is carried on every reasoning model, never
//     replaced by a default and never clamped into a tier. Which models can
//     be told off, and how it is spelled, is the adapters' call (spec §8.4):
//     they send it where the row's ladder lists an off level and the dialect
//     has a value for one, and omit the control otherwise. Carrying it is
//     also what keeps it distinguishable from "nothing configured", without
//     which a mandatory-thinking row's builder default reads an off as unset
//     and switches thinking back on.
//   - A configured effort is clamped to the model's levels so loop-detector
//     escalation, the --reasoning-effort flag, and the UI selector never send
//     a tier the model rejects.
//   - Nothing configured: the model's own stated default (adaptive Claude runs
//     at high), else medium, clamped. Leaving the field out lets the provider
//     pick, and a gateway-fronted glm-5.3 spent 25k reasoning tokens on one
//     turn that way; mandatory-thinking models reject a reasoning-less
//     request outright.
func ResolveRequestEffort(configured string, supportsReasoning bool, levels []string, modelDefault string) *string {
	if !supportsReasoning {
		return nil
	}
	// Normalize here too: config entry points normalize on the way in, but a
	// value that slipped past them ("None", a stored alias) must still be an
	// off, not an unknown level a provider 400s on.
	effort := llm.NormalizeReasoningEffort(configured)
	if effort == "" {
		effort = modelDefault
	}
	if effort == "" {
		effort = defaultReasoningEffort
	}
	if effort == llm.ReasoningEffortNone {
		// Off, whether the user or the model's data said so, carried as the
		// canonical lowercase "none" whatever the model's ladder holds. The
		// adapters decide the wire: the dialects with a real off value send
		// it for a model whose ladder lists the off level, everything else
		// omits the control. Carrying it rather than returning nil is what
		// keeps a mandatory-thinking row's backstop from reading the off as
		// "nothing configured" and switching thinking back on.
		return &effort
	}
	if llm.ReasoningEffortRank(effort) == 0 && llm.VouchedEffort(effort, levels) == "" {
		// A provider-only level is this model's only when its ladder lists it:
		// one kept from another model runs at this model's default instead of
		// reaching a provider that never advertised it, with or without a
		// ladder on the row. A row with no ladder keeps its fixed tiers, which
		// a budget-shaped provider can still size; an unranked level names no
		// tier to size one from, and OpenRouter rejects it outright.
		effort = llm.NormalizeReasoningEffort(modelDefault)
		if effort == "" {
			effort = defaultReasoningEffort
		}
	}
	v := llm.ClampReasoningEffort(effort, levels)
	return &v
}
