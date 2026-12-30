package skillstate

import (
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// ReloadInvocation pins the exact source and the deterministic publication
// identity. A preload alone needs no reload. An incomplete ordinary record
// still gets a typed preparation failure so its receipt can be consumed.
func ReloadInvocation(lifecycle *schema.SkillLifecycleSnapshot, publicationID, name string) (Invocation, *schema.OrdinarySkillActivation) {
	ordinary := lifecycle.Inventory[name].Ordinary
	if ordinary == nil {
		return Invocation{}, nil
	}
	prior := *ordinary
	source := prior.Identity
	return Invocation{
		Name:         name,
		Route:        "compaction_reload",
		InvocationID: publicationID + ":" + name,
		Source:       &source,
	}, &prior
}

// ReloadPlan stages complete carriers until their obligations are durable.
// Notices join the request as the caller records them, before the next item.
type ReloadPlan struct {
	Obligations []schema.SkillDeliveryObligation
	Carriers    []schema.Turn
	staged      map[schema.SkillContentIdentity]bool
	outcomes    map[string]*schema.SkillActivationOutcome
}

func PlanReloads(outcomes []schema.SkillActivationOutcome) *ReloadPlan {
	plan := &ReloadPlan{
		staged:   make(map[schema.SkillContentIdentity]bool),
		outcomes: make(map[string]*schema.SkillActivationOutcome, len(outcomes)),
	}
	for i := range outcomes {
		plan.outcomes[outcomes[i].InvocationID] = &outcomes[i]
	}
	return plan
}

// Stage charges a body only once, reserving space for every later notice.
// A returned outcome needs a reuse or budget notice instead of a carrier.
func (p *ReloadPlan) Stage(item Prepared, retained bool, budget *llm.TokenBudget, window, pendingNotifications int) *schema.SkillActivationOutcome {
	identity := Identity(item)
	obligation := schema.SkillDeliveryObligation{
		InvocationID: item.Invocation.InvocationID,
		Identity:     identity,
		Route:        item.Invocation.Route,
	}
	outcome := p.outcomes[item.Invocation.InvocationID]
	if retained || p.staged[identity] {
		// Reuse skips the body, but dispatch must still validate the obligation.
		p.Obligations = append(p.Obligations, obligation)
		if outcome != nil {
			outcome.Status = "already_present"
		}
		return outcome
	}
	bodyTokens := ReloadTurnTokens(item.Rendered.Content)
	// The extra token covers per-message rounding at the dispatch seam.
	if window > 0 && budget.InputTokens+pendingNotifications+bodyTokens+1 >= window {
		if outcome != nil {
			outcome.Status = "failed"
			outcome.ErrorCode = "context_budget"
		}
		return outcome
	}
	budget.InputTokens += bodyTokens
	if outcome != nil {
		carrier := schema.NewTurn(schema.TurnSystem, llm.User(item.Rendered.Content))
		carrier.SkillState = &schema.SkillTurnState{
			Outcomes:    []schema.SkillActivationOutcome{*outcome},
			Obligations: []schema.SkillDeliveryObligation{obligation},
		}
		p.Carriers = append(p.Carriers, carrier)
		p.staged[identity] = true
	}
	p.Obligations = append(p.Obligations, obligation)
	return nil
}

// ReloadTurnTokens estimates the input tokens one recorded reload
// notification or reminder turn contributes to the request. Every turn this
// route appends is a single user-role text message, so the same estimator the
// body admission already uses applies unchanged.
func ReloadTurnTokens(content string) int {
	return llm.EstimateMessagesInputTokens([]llm.Message{llm.User(content)}).Tokens
}

// ReloadSafetyReserve mirrors llm's unexported token safety reserve:
// max(1024, window rounded up to a percent), so the reminder check holds back
// the same headroom the dispatch seam's admission does.
func ReloadSafetyReserve(window int) int {
	percent := window / 100
	if window%100 != 0 {
		percent++
	}
	if percent < 1024 {
		return 1024
	}
	return percent
}
