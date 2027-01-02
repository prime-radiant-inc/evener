package skillstate

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/llm"
)

// Availability classifications for the complete fallback inventory a
// compaction handoff delivers when its selection authorized no reload.
const (
	AvailabilityPermanent              = "permanent"
	AvailabilityAlreadyPresent         = "already_present"
	AvailabilityReloadable             = "reloadable"
	AvailabilityRequiresUserActivation = "requires_user_activation"
	AvailabilityUnavailable            = "unavailable"
)

const (
	skillInventoryOpen  = "<skill-inventory>\n"
	skillInventoryClose = "\n</skill-inventory>"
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

// ClassifyInventory classifies a snapshotted inventory from current source
// metadata and hydrated retained content. Must be called without holding the
// session lock.
func ClassifyInventory(host Host, inventory map[string]schema.SkillInventoryEntry, available map[string]bool, history []schema.Turn) ([]schema.SkillInventorySummary, []skill.Diagnostic) {
	names := make([]string, 0, len(inventory))
	for name := range inventory {
		names = append(names, name)
	}
	history = host.HydrateHistory(history)
	slices.Sort(names)
	summaries := make([]schema.SkillInventorySummary, 0, len(names))
	var diagnostics []skill.Diagnostic
	for _, name := range names {
		entry := inventory[name]
		hasOrdinary := entry.Ordinary != nil
		hasPreload := entry.Preload != nil
		if !hasOrdinary && !hasPreload {
			continue
		}
		summary := schema.SkillInventorySummary{
			Name:        name,
			HasOrdinary: hasOrdinary,
			HasPreload:  hasPreload,
		}
		if hasOrdinary {
			summary.Description = entry.Ordinary.Description
		} else {
			summary.Description = entry.Preload.Description
		}
		switch {
		case !hasOrdinary:
			summary.Availability = AvailabilityPermanent
		case ContentInTurns(history, entry.Ordinary.Identity):
			summary.Availability = AvailabilityAlreadyPresent
		default:
			summary.Availability = AvailabilityUnavailable
			identity := entry.Ordinary.Identity
			if identity.Name == "" || identity.DeclaredName == "" || identity.Source == "" {
				diagnostics = append(diagnostics, skill.Diagnostic{
					Category: "invalid_metadata",
					Name:     name,
					Source:   identity.Source,
					Message:  "recorded activation lacks the declared identity needed to reopen its source",
				})
				break
			}
			loaded, loadDiagnostics, err := skill.Load(skill.Descriptor{
				CatalogName: identity.Name,
				Meta:        skill.SkillMeta{Name: identity.DeclaredName, SkillFile: identity.Source, Dir: filepath.Dir(identity.Source)},
			})
			diagnostics = append(diagnostics, loadDiagnostics...)
			if err != nil {
				break
			}
			controls := loaded.Descriptor.Controls
			switch {
			case entry.Ordinary.UserAuthorized:
				summary.Availability = AvailabilityReloadable
			case controls.DisableModelInvocation && controls.UserInvocable:
				summary.Availability = AvailabilityRequiresUserActivation
			case controls.DisableModelInvocation && !controls.UserInvocable:
				summary.Availability = AvailabilityUnavailable
			default:
				summary.Availability = AvailabilityReloadable
			}
		}
		if !available[name] &&
			(summary.Availability == AvailabilityReloadable || summary.Availability == AvailabilityRequiresUserActivation) {
			summary.Availability = AvailabilityUnavailable
		}
		summaries = append(summaries, summary)
	}
	return summaries, diagnostics
}

// InventoryDiagnostics maps discovery diagnostics onto reminder schema records.
func InventoryDiagnostics(diagnostics []skill.Diagnostic) []schema.SkillInventoryDiagnostic {
	if len(diagnostics) == 0 {
		return nil
	}
	out := make([]schema.SkillInventoryDiagnostic, 0, len(diagnostics))
	for _, diagnostic := range diagnostics {
		out = append(out, schema.SkillInventoryDiagnostic{
			Category: diagnostic.Category,
			Name:     diagnostic.Name,
			Source:   diagnostic.Source,
			Message:  diagnostic.Message,
		})
	}
	return out
}

// BuildReloadReminder constructs the typed reminder and its durable carrier
// turn, returning an error when the full inventory does not fit the window.
func BuildReloadReminder(host Host, revision uint64, receipt schema.SkillCompactionReceipt, summary []schema.SkillInventorySummary, diagnostics []skill.Diagnostic, canUseSkill bool) (schema.Turn, string, error) {
	reminder := schema.SkillReloadReminder{
		Revision:      revision,
		PublicationID: receipt.Operation.PublicationID,
		Selection: schema.SkillReloadSelection{
			State:     receipt.Operation.Selection.State,
			Names:     slices.Clone(receipt.Operation.Selection.Names),
			ErrorCode: receipt.Operation.Selection.ErrorCode,
		},
		Inventory:   summary,
		Diagnostics: InventoryDiagnostics(diagnostics),
	}
	content := RenderReloadReminder(reminder, canUseSkill)
	if !host.ReminderFits(content) {
		return schema.Turn{}, "", fmt.Errorf("the complete post-compaction skill inventory (%d entries) does not fit the remaining context window", len(summary))
	}
	turn := schema.NewTurn(schema.TurnSystem, llm.User(content))
	turn.SkillState = &schema.SkillTurnState{ReloadReminder: &reminder}
	return turn, content, nil
}

// RecordReloadNotification appends one typed reload notification turn to the
// real history through the durable transcript door.
func (r *Runtime) RecordReloadNotification(host Host, message string, outcome schema.SkillActivationOutcome, obligation *schema.SkillDeliveryObligation) error {
	turn := schema.NewTurn(schema.TurnSystem, llm.UserMachinery(message))
	state := &schema.SkillTurnState{Outcomes: []schema.SkillActivationOutcome{outcome}}
	if obligation != nil {
		state.Obligations = []schema.SkillDeliveryObligation{*obligation}
	}
	turn.SkillState = state
	return r.RecordCarrierDurably(host, turn, turn)
}

// OutcomeRecorded reports whether turns already carries a typed outcome for
// invocationID.
func OutcomeRecorded(turns []schema.Turn, invocationID string) bool {
	if invocationID == "" {
		return false
	}
	for _, turn := range turns {
		state := turn.SkillState
		if state == nil {
			continue
		}
		for _, outcome := range state.Outcomes {
			if outcome.InvocationID == invocationID {
				return true
			}
		}
	}
	return false
}

// ReuseNotification renders the typed notice recorded when a reload's complete
// content is already present in the retained tail.
func ReuseNotification(name string) string {
	return sysmsg.Notification(fmt.Sprintf("Skill %q's complete current instructions are already present in this conversation; its reload reuses them.", name))
}

// ContextBudgetNotification renders the typed notice recorded when a reload
// body cannot fit the remaining context window.
func ContextBudgetNotification(name string) string {
	return sysmsg.Notification(fmt.Sprintf("Skill %q's complete instructions do not fit the remaining context window and were not reloaded after compaction.", name))
}

// NotificationReserve bounds the input tokens one admission decision can
// append as a notification: a reuse notice or a context_budget explanation,
// whichever is larger for the skill.
func NotificationReserve(name string) int {
	return max(ReloadTurnTokens(ReuseNotification(name)), ReloadTurnTokens(ContextBudgetNotification(name)))
}

// RenderReloadReminder renders the complete typed inventory as a structured
// document followed by the remedy guidance for this session's tool surface.
func RenderReloadReminder(reminder schema.SkillReloadReminder, canUseSkill bool) string {
	encoded, _ := json.Marshal(reminder.Inventory)
	var b strings.Builder
	b.WriteString(skillInventoryOpen)
	b.Write(encoded)
	b.WriteString(skillInventoryClose)
	if canUseSkill {
		b.WriteString("\nCompaction may have dropped the instruction bodies of the skills listed above. ")
		b.WriteString("Availability marks what can happen now: already_present bodies need nothing; reloadable skills can be restored by invoking use_skill with their exact name; ")
		b.WriteString("requires_user_activation skills need a genuine user invocation; unavailable skills cannot be reloaded through any ordinary route; ")
		b.WriteString("permanent preloads keep their place in the system prompt. Re-invoke the ones you still need.")
		return b.String()
	}
	b.WriteString("\nCompaction may have dropped the instruction bodies of the skills listed above. ")
	b.WriteString("This session has no use_skill tool, so tracked activation cannot be restored from here: already_present bodies need nothing, and for the rest the untracked fallback is reading the skill's SKILL.md file directly with the file-reading tools. ")
	b.WriteString("A raw file read is not a tracked activation — it restores the text to the conversation only.")
	return b.String()
}
