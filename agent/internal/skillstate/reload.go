package skillstate

import (
	"context"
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

// InventorySummary classifies every loaded-skill inventory entry from current
// source metadata and actual retained content.
func (r *Runtime) InventorySummary(ctx context.Context, host Host) ([]schema.SkillInventorySummary, []skill.Diagnostic) {
	_ = ctx
	type ordinaryRecord struct {
		identity schema.SkillContentIdentity
		metadata schema.OrdinarySkillActivation
	}
	host.Lock()
	names := make([]string, 0, len(r.lifecycle.Inventory))
	ordinary := make(map[string]ordinaryRecord, len(r.lifecycle.Inventory))
	preload := make(map[string]schema.FrozenSkillPreload, len(r.lifecycle.Inventory))
	for name, entry := range r.lifecycle.Inventory {
		names = append(names, name)
		if entry.Ordinary != nil {
			ordinary[name] = ordinaryRecord{identity: entry.Ordinary.Identity, metadata: *entry.Ordinary}
		}
		if entry.Preload != nil {
			preload[name] = *entry.Preload
		}
	}
	host.Unlock()
	history := host.HydrateHistory(host.HistoryCopy())
	slices.Sort(names)
	summaries := make([]schema.SkillInventorySummary, 0, len(names))
	var diagnostics []skill.Diagnostic
	for _, name := range names {
		record, hasOrdinary := ordinary[name]
		preloadRecord, hasPreload := preload[name]
		if !hasOrdinary && !hasPreload {
			continue
		}
		summary := schema.SkillInventorySummary{
			Name:        name,
			HasOrdinary: hasOrdinary,
			HasPreload:  hasPreload,
		}
		if hasOrdinary {
			summary.Description = record.metadata.Description
		} else {
			summary.Description = preloadRecord.Description
		}
		switch {
		case !hasOrdinary:
			summary.Availability = AvailabilityPermanent
		case ContentInTurns(history, record.identity):
			summary.Availability = AvailabilityAlreadyPresent
		default:
			summary.Availability = AvailabilityUnavailable
			identity := record.identity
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
			case record.metadata.UserAuthorized:
				summary.Availability = AvailabilityReloadable
			case controls.DisableModelInvocation && controls.UserInvocable:
				summary.Availability = AvailabilityRequiresUserActivation
			case controls.DisableModelInvocation && !controls.UserInvocable:
				summary.Availability = AvailabilityUnavailable
			default:
				summary.Availability = AvailabilityReloadable
			}
		}
		if !host.SkillAvailable(name) &&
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

// PrepareCompactedReloads consumes pending compaction handoff receipts.
func (r *Runtime) PrepareCompactedReloads(ctx context.Context, host Host) (*Batch, []schema.SkillActivationOutcome, int, error) {
	r.RetireCancellations(host)
	host.Lock()
	handoffs := Handoffs(&r.lifecycle)
	host.Unlock()
	if len(handoffs) == 0 {
		return nil, nil, 0, nil
	}
	sessionID := host.SessionID()
	batch := &Batch{}
	var outcomes []schema.SkillActivationOutcome
	stagedTokens := 0
	consumedReminders := 0
	for _, receipt := range handoffs {
		if err := ctx.Err(); err != nil {
			return nil, nil, 0, err
		}
		if receipt.Phase == ReceiptCancelled {
			continue
		}
		publicationID := receipt.Operation.PublicationID
		switch receipt.Operation.Selection.State {
		case "valid":
			for _, name := range receipt.Operation.Selection.Names {
				if err := ctx.Err(); err != nil {
					return nil, nil, 0, err
				}
				host.Lock()
				invocation, prior := ReloadInvocation(&r.lifecycle, publicationID, name)
				host.Unlock()
				if prior == nil {
					continue
				}
				prepared, err := r.PrepareActivations(ctx, host, []Invocation{invocation})
				if err != nil {
					outcome := schema.SkillActivationOutcome{
						SessionID:    sessionID,
						InvocationID: invocation.InvocationID,
						Identity:     prior.Identity,
						Status:       "failed",
						ErrorCode:    ActivationErrorCode(err),
					}
					notice := sysmsg.Notification(fmt.Sprintf("Skill %q could not be reloaded after compaction: %v", name, err))
					if !r.OutcomeRecorded(host, invocation.InvocationID) {
						if err := r.RecordReloadNotification(host, notice, outcome, nil); err != nil {
							return nil, nil, 0, err
						}
						stagedTokens += ReloadTurnTokens(notice)
					}
					outcomes = append(outcomes, outcome)
					continue
				}
				item := prepared.Items[0]
				identity := Identity(item)
				activation := OrdinaryActivation(item, prior)
				outcome := schema.SkillActivationOutcome{
					SessionID:    sessionID,
					InvocationID: invocation.InvocationID,
					Identity:     identity,
					Activation:   &activation,
					Status:       "pending",
				}
				previousIdentity := prior.Identity
				previousControls := prior.Controls
				outcome.PreviousIdentity = &previousIdentity
				outcome.PreviousControls = &previousControls
				batch.Items = append(batch.Items, item)
				outcomes = append(outcomes, outcome)
			}
		default:
			summary, diagnostics := r.InventorySummary(ctx, host)
			if len(summary) == 0 {
				host.Lock()
				ConsumeReminder(&r.lifecycle, publicationID)
				host.Unlock()
				consumedReminders++
				continue
			}
			host.Lock()
			revision := r.lifecycle.Revision
			host.Unlock()
			reminder := schema.SkillReloadReminder{
				Revision:      revision,
				PublicationID: publicationID,
				Selection: schema.SkillReloadSelection{
					State:     receipt.Operation.Selection.State,
					Names:     slices.Clone(receipt.Operation.Selection.Names),
					ErrorCode: receipt.Operation.Selection.ErrorCode,
				},
				Inventory:   summary,
				Diagnostics: InventoryDiagnostics(diagnostics),
			}
			content := RenderReloadReminder(reminder, host.CanUseSkillTool())
			if !host.ReminderFits(content) {
				return nil, nil, 0, fmt.Errorf("the complete post-compaction skill inventory (%d entries) does not fit the remaining context window", len(summary))
			}
			turn := schema.NewTurn(schema.TurnSystem, llm.User(content))
			turn.SkillState = &schema.SkillTurnState{ReloadReminder: &reminder}
			live, persisted := turn, turn
			live.SkillState = live.SkillState.Clone()
			persisted.SkillState = persisted.SkillState.Clone()
			if err := host.AppendTurnDurably(live, persisted, func() {
				ConsumeReminder(&r.lifecycle, publicationID)
			}); err != nil {
				host.EmitWarning("recording the post-compaction skill reminder failed", err)
				return nil, nil, 0, fmt.Errorf("recording the post-compaction skill reminder: %w", err)
			}
			stagedTokens += ReloadTurnTokens(content)
			consumedReminders++
		}
	}
	if consumedReminders > 0 {
		if err := host.SaveMeta(); err != nil {
			host.EmitWarning("persisting the compaction skill reminder consumption failed", err)
			return nil, nil, 0, err
		}
	}
	return batch, outcomes, stagedTokens, nil
}

// AdmitCompactedReloads performs the budgeted body admission for a prepared
// reload batch.
func (r *Runtime) AdmitCompactedReloads(ctx context.Context, host Host, window int, budget *llm.TokenBudget, stagedInputTokens int, batch *Batch, outcomes []schema.SkillActivationOutcome) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if batch == nil {
		return nil
	}
	budget.InputTokens += stagedInputTokens
	pendingNotifications := 0
	for _, item := range batch.Items {
		pendingNotifications += NotificationReserve(Identity(item).Name)
	}
	plan := PlanReloads(outcomes)
	for _, item := range batch.Items {
		if err := ctx.Err(); err != nil {
			return err
		}
		identity := Identity(item)
		pendingNotifications -= NotificationReserve(identity.Name)
		outcome := plan.Stage(item, r.ContentInLiveHistory(host, identity), budget, window, pendingNotifications)
		if outcome == nil || r.OutcomeRecorded(host, outcome.InvocationID) {
			continue
		}
		var notice string
		if outcome.Status == "already_present" {
			notice = ReuseNotification(identity.Name)
		} else {
			notice = contextBudgetNotification(identity.Name)
		}
		if err := r.RecordReloadNotification(host, notice, *outcome, nil); err != nil {
			return err
		}
		budget.InputTokens += ReloadTurnTokens(notice)
	}
	var admission *ReloadAdmission
	if err := host.SaveMetaAtomically(
		func() bool {
			admission = AdmitReloads(&r.lifecycle, outcomes, plan.Obligations)
			return admission != nil
		},
		func() {
			admission.Rollback(&r.lifecycle)
		},
	); err != nil {
		host.EmitWarning("persisting the compacted skill reload admission failed", err)
		return err
	}
	for _, carrier := range plan.Carriers {
		if err := r.RecordCarrierDurably(host, carrier, carrier); err != nil {
			return err
		}
	}
	return nil
}

// ContentInLiveHistory reports whether the live history carries the complete
// content for identity.
func (r *Runtime) ContentInLiveHistory(host Host, identity schema.SkillContentIdentity) bool {
	return ContentInTurns(host.HydrateResidentHistory(), identity)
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

// OutcomeRecorded reports whether the live history already carries a typed
// outcome for invocationID.
func (r *Runtime) OutcomeRecorded(host Host, invocationID string) bool {
	if invocationID == "" {
		return false
	}
	for _, turn := range host.HistoryCopy() {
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

func contextBudgetNotification(name string) string {
	return sysmsg.Notification(fmt.Sprintf("Skill %q's complete instructions do not fit the remaining context window and were not reloaded after compaction.", name))
}

// NotificationReserve bounds the input tokens one admission decision can
// append as a notification: a reuse notice or a context_budget explanation,
// whichever is larger for the skill.
func NotificationReserve(name string) int {
	return max(ReloadTurnTokens(ReuseNotification(name)), ReloadTurnTokens(contextBudgetNotification(name)))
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
