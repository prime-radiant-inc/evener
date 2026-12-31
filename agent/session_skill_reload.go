package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/skillstate"
	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/llm"
)

// Availability classifications for the complete fallback inventory a
// compaction handoff delivers when its selection authorized no reload.
const (
	// skillAvailabilityPermanent marks a name held only by a frozen role
	// preload: its body lives in the permanent prompt for the prompt's (or
	// frozen delegate's) lifetime and needs no reload.
	skillAvailabilityPermanent = "permanent"
	// skillAvailabilityAlreadyPresent marks a name whose complete current
	// content is already present in the retained tail or was restored by
	// another activation — reusing it needs no new body.
	skillAvailabilityAlreadyPresent = "already_present"
	// skillAvailabilityReloadable marks a name the session can reload by
	// itself: an authorized same-source continuation (regardless of current
	// flags), or an ordinary record whose current controls still admit the
	// compaction reload route.
	skillAvailabilityReloadable = "reloadable"
	// skillAvailabilityRequiresUserActivation marks a hidden but
	// user-invocable skill: current controls block the model's routes, and
	// only a genuine user invocation can restore it.
	skillAvailabilityRequiresUserActivation = "requires_user_activation"
	// skillAvailabilityUnavailable marks a skill whose current controls block
	// every ordinary route, or whose recorded source can no longer be read.
	skillAvailabilityUnavailable = "unavailable"
)

const (
	skillInventoryOpen  = "<skill-inventory>\n"
	skillInventoryClose = "\n</skill-inventory>"
)

// skillInventorySummary classifies every loaded-skill inventory entry from
// current source metadata and actual retained content: authorized
// same-source continuations are reloadable regardless of flags, unauthorized
// hidden-but-user-invocable skills require user activation, skills whose both
// flags block ordinary routes are unavailable, permanently present preloads
// are labeled separately, and content already retained is already present.
// An entry the session cannot load at all (a save-less session's
// gardening-memory) is retained but marked unavailable, never reloadable.
// Both provenances are represented when a name holds preload and ordinary
// state. The full list is kept — one diagnostic is reported per source that
// cannot be read, and nothing is trimmed.
func (s *Session) skillInventorySummary(ctx context.Context) ([]schema.SkillInventorySummary, []skill.Diagnostic) {
	_ = ctx // classification reads disk synchronously; no cancellation seam exists
	type ordinaryRecord struct {
		identity schema.SkillContentIdentity
		metadata schema.OrdinarySkillActivation
	}
	s.mu.Lock()
	names := make([]string, 0, len(s.skillLifecycle.Inventory))
	ordinary := make(map[string]ordinaryRecord, len(s.skillLifecycle.Inventory))
	preload := make(map[string]schema.FrozenSkillPreload, len(s.skillLifecycle.Inventory))
	for name, entry := range s.skillLifecycle.Inventory {
		names = append(names, name)
		if entry.Ordinary != nil {
			ordinary[name] = ordinaryRecord{identity: entry.Ordinary.Identity, metadata: *entry.Ordinary}
		}
		if entry.Preload != nil {
			preload[name] = *entry.Preload
		}
	}
	history := append([]schema.Turn{}, s.history...)
	s.mu.Unlock()
	// The availability answer reads the carriers' skill content, which a stub
	// drops, and an unread carrier would report a skill this session still holds
	// as unavailable.
	history = s.hydration.HydrateTurnsBestEffort(s.TranscriptPath(), s.stateDir, history)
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
			// A frozen preload keeps its permanent-prompt lifetime; compaction
			// never drops its body from the prompt it lives in.
			summary.Availability = skillAvailabilityPermanent
		case skillstate.ContentInTurns(history, record.identity):
			summary.Availability = skillAvailabilityAlreadyPresent
		default:
			summary.Availability = skillAvailabilityUnavailable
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
				// An authorized same-source continuation reloads regardless of
				// the source's current flags.
				summary.Availability = skillAvailabilityReloadable
			case controls.DisableModelInvocation && controls.UserInvocable:
				summary.Availability = skillAvailabilityRequiresUserActivation
			case controls.DisableModelInvocation && !controls.UserInvocable:
				summary.Availability = skillAvailabilityUnavailable
			default:
				summary.Availability = skillAvailabilityReloadable
			}
		}
		// A skill this session cannot follow is never offered as reloadable: a
		// session that loses the memory save tools on resume must not be told to
		// reload gardening-memory through use_skill, which now refuses it.
		if !s.skillAvailableToSession(name) &&
			(summary.Availability == skillAvailabilityReloadable || summary.Availability == skillAvailabilityRequiresUserActivation) {
			summary.Availability = skillAvailabilityUnavailable
		}
		summaries = append(summaries, summary)
	}
	return summaries, diagnostics
}

// skillInventoryDiagnostics maps the discovery pass's diagnostics onto the
// reminder's schema-level records, so the typed turn carries the reason an
// entry classified unavailable — an unreadable or invalid source — instead
// of discarding it.
func skillInventoryDiagnostics(diagnostics []skill.Diagnostic) []schema.SkillInventoryDiagnostic {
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

// prepareCompactedSkillReloads consumes the session's pending compaction
// handoff receipts — every entry still recorded and not yet removed, whatever
// phase Task 8's publication or restart reconciliation left it in. Per the
// operation's own selection it either prepares exact reloads (the recorded
// ordinary source, never a catalog retarget) or reserves the complete typed
// metadata reminder. Preparation failures and reminders are recorded as
// durable typed notification turns here, before any body admission; the
// returned batch carries the successfully prepared reload bodies in selected
// order for the caller's budgeted admission, and the returned outcomes carry
// every reload attempt's typed metadata (failed or pending). A nil batch
// means no receipt awaited consumption. The returned token count is the
// input-token cost of every turn preparation appended (reload failure
// notifications and the fallback reminder); the caller folds it into the
// admission budget so those staged turns count against the same window the
// reload bodies do.
//
// A receipt whose complete reminder cannot fit the remaining window is a
// visible error — the full list is kept, never trimmed. Cancelled receipts
// are terminal records: they authorize nothing, and this scan retires them so
// they cannot accumulate.
func (s *Session) prepareCompactedSkillReloads(ctx context.Context) (*skillstate.Batch, []schema.SkillActivationOutcome, int, error) {
	// A terminal cancellation receipt is a pure retirement record — the save that
	// recorded it already cleared the operation slot — and, carrying no
	// publication identity, it never coalesces. Retire every one this request
	// observes so PendingHandoffs and this scan stay bounded over a long-lived
	// session; a failed retirement save only warns and leaves them for the next
	// request.
	s.retireSkillCompactionCancellations()
	s.mu.Lock()
	handoffs := skillstate.Handoffs(&s.skillLifecycle)
	s.mu.Unlock()
	if len(handoffs) == 0 {
		return nil, nil, 0, nil
	}

	batch := &skillstate.Batch{}
	var outcomes []schema.SkillActivationOutcome
	// stagedTokens is the input-token cost of every notification turn appended
	// below. The caller folds it into the admission budget, because these turns
	// join the same request the body admission is measured against.
	stagedTokens := 0
	// consumedReminders counts the reminder receipts this call consumed, so the
	// lifecycle is saved once at the end when any were.
	consumedReminders := 0
	for _, receipt := range handoffs {
		if err := ctx.Err(); err != nil {
			return nil, nil, 0, err
		}
		if receipt.Phase == skillstate.ReceiptCancelled {
			continue // a cancellation recorded after this snapshot authorizes nothing
		}
		publicationID := receipt.Operation.PublicationID
		switch receipt.Operation.Selection.State {
		case "valid":
			for _, name := range receipt.Operation.Selection.Names {
				if err := ctx.Err(); err != nil {
					return nil, nil, 0, err
				}
				s.mu.Lock()
				invocation, prior := skillstate.ReloadInvocation(&s.skillLifecycle, publicationID, name)
				s.mu.Unlock()
				if prior == nil {
					continue
				}
				prepared, err := s.prepareSkillActivations(ctx, []skillstate.Invocation{invocation})
				if err != nil {
					outcome := schema.SkillActivationOutcome{
						SessionID:    s.id,
						InvocationID: invocation.InvocationID,
						Identity:     prior.Identity,
						Status:       "failed",
						ErrorCode:    skillActivationErrorCode(err),
					}
					notice := sysmsg.Notification(fmt.Sprintf("Skill %q could not be reloaded after compaction: %v", name, err))
					// The explanation is durably recorded before the receipt is
					// consumed. A retry after a failed consumption save re-derives
					// this deterministic invocation, so it must recognize the notice
					// already recorded for it instead of appending a second copy.
					if !s.skillReloadOutcomeRecorded(invocation.InvocationID) {
						if err := s.recordSkillReloadNotification(notice, outcome, nil); err != nil {
							return nil, nil, 0, err
						}
						stagedTokens += skillstate.ReloadTurnTokens(notice)
					}
					outcomes = append(outcomes, outcome)
					continue
				}
				item := prepared.Items[0]
				identity := skillstate.Identity(item)
				activation := skillstate.OrdinaryActivation(item, prior)
				outcome := schema.SkillActivationOutcome{
					SessionID:    s.id,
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
			// Absent or invalid: no reload is authorized. Reserve the complete
			// typed metadata notification — every inventory entry — and never
			// enqueue bodies here.
			summary, diagnostics := s.skillInventorySummary(ctx)
			if len(summary) == 0 {
				// No skill is loaded: the complete reminder is an empty list
				// with nothing to notify. Consume the receipt without a turn
				// rather than appending vacuous history.
				s.mu.Lock()
				skillstate.ConsumeReminder(&s.skillLifecycle, publicationID)
				s.mu.Unlock()
				consumedReminders++
				continue
			}
			s.mu.Lock()
			revision := s.skillLifecycle.Revision
			s.mu.Unlock()
			reminder := schema.SkillReloadReminder{
				Revision:      revision,
				PublicationID: publicationID,
				Selection: schema.SkillReloadSelection{
					State:     receipt.Operation.Selection.State,
					Names:     slices.Clone(receipt.Operation.Selection.Names),
					ErrorCode: receipt.Operation.Selection.ErrorCode,
				},
				Inventory:   summary,
				Diagnostics: skillInventoryDiagnostics(diagnostics),
			}
			content := renderSkillReloadReminder(reminder, s.canInstructTool("use_skill"))
			if !s.skillReloadReminderFits(content) {
				// Keep the full list and fail visibly; never trim older names.
				// Reminders already admitted in this call left with their
				// receipts, so a retry re-appends none of them and spends no
				// more of the very window this check measures.
				return nil, nil, 0, fmt.Errorf("the complete post-compaction skill inventory (%d entries) does not fit the remaining context window", len(summary))
			}
			turn := schema.NewTurn(schema.TurnSystem, llm.User(content))
			turn.SkillState = &schema.SkillTurnState{ReloadReminder: &reminder}
			// The reminder's durable admission is this turn, so append through
			// the durable pair -- transcript write first, live append only on
			// success -- and consume the receipt in that same commit: a
			// receipt whose reminder exists is never visible to a retry, so
			// nothing can deliver the same inventory twice. A failed write
			// must NOT consume the receipt: the handoff stays pending so a
			// retry (or a restart) can still deliver the only reminder for it,
			// instead of recording nothing and forgetting the handoff forever.
			live, persisted := turn, turn
			live.SkillState = live.SkillState.Clone()
			persisted.SkillState = persisted.SkillState.Clone()
			if err := s.appendTurnAfterTranscriptWrite(
				persisted,
				func() error { return s.writeTranscriptSyncedLocked(persisted) },
				func() {
					s.history = append(s.history, live)
					skillstate.ConsumeReminder(&s.skillLifecycle, publicationID)
				},
			); err != nil {
				s.emit(delivery.WarningDataFromError("recording the post-compaction skill reminder failed", err))
				return nil, nil, 0, fmt.Errorf("recording the post-compaction skill reminder: %w", err)
			}
			stagedTokens += skillstate.ReloadTurnTokens(content)
			consumedReminders++
		}
	}
	if consumedReminders > 0 {
		if err := s.persistSkillReloadReminderConsumption(); err != nil {
			return nil, nil, 0, err
		}
	}
	return batch, outcomes, stagedTokens, nil
}

// persistSkillReloadReminderConsumption saves the lifecycle after reminder
// receipts were consumed in memory. A failed save is reported and rolls
// nothing back: the receipt left with its reminder's durable commit, so a
// retry finds no receipt and appends no second reminder, and a restart
// reconciles a snapshot that still holds the receipt from the durable reminder
// turn (skillstate.Reconcile).
func (s *Session) persistSkillReloadReminderConsumption() error {
	if err := s.saveMeta(); err != nil {
		s.emit(delivery.WarningDataFromError("persisting the compaction skill reminder consumption failed", err))
		return err
	}
	return nil
}

// admitCompactedSkillReloads performs the budgeted body admission for a
// prepared reload batch: a NEW explicit activation already outranks the
// reloads because its carrier is part of the current input the caller's
// budget measures; the selected reloads are then admitted in order, each
// against the running total. Complete content already present in the retained
// tail or restored by another activation is reused — never duplicated; an
// over-budget reload fails individually with a typed context_budget outcome
// and never starts a second compaction or model-repair round. After the
// bodies and their obligations are durably recorded, the consumed reload
// receipts are removed by publication identity, disturbing no unrelated
// pending operation. stagedInputTokens is preparation's cost for the turns it
// already appended; it joins the running total here, and every notification
// this admission appends joins it too, so the final total covers the complete
// staged request.
func (s *Session) admitCompactedSkillReloads(ctx context.Context, profile *provider.Profile, budget *llm.TokenBudget, stagedInputTokens int, batch *skillstate.Batch, outcomes []schema.SkillActivationOutcome) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if batch == nil {
		return nil
	}
	window := 0
	if profile != nil {
		window = profile.ContextWindowSize()
	}
	// Fold the turns preparation already appended into the same running total
	// the body admission measures, then reserve — before any body is admitted —
	// the space every notification this admission can still append: each item
	// contributes at most one small typed notice (a reuse notice or a
	// context_budget explanation). Counting the whole remaining allowance in
	// every admission check is what keeps the COMPLETE staged request inside the
	// window: a body is admitted only when its carrier AND the explanations the
	// items after it may still owe both fit, so the rebuild that follows
	// admission can never overflow the window and fail the whole turn after the
	// receipts were already consumed.
	budget.InputTokens += stagedInputTokens
	pendingNotifications := 0
	for _, item := range batch.Items {
		pendingNotifications += skillReloadNotificationReserve(skillstate.Identity(item).Name)
	}
	plan := skillstate.PlanReloads(outcomes)
	for _, item := range batch.Items {
		if err := ctx.Err(); err != nil {
			return err
		}
		identity := skillstate.Identity(item)
		// This item's own notification, if it turns out to need one, is no
		// longer pending: the allowance now covers only the items after it.
		pendingNotifications -= skillReloadNotificationReserve(identity.Name)
		outcome := plan.Stage(item, s.skillContentInLiveHistory(identity), budget, window, pendingNotifications)
		if outcome == nil || s.skillReloadOutcomeRecorded(outcome.InvocationID) {
			continue
		}
		var notice string
		if outcome.Status == "already_present" {
			notice = skillReloadReuseNotification(identity.Name)
		} else {
			notice = skillReloadContextBudgetNotification(identity.Name)
		}
		if err := s.recordSkillReloadNotification(notice, *outcome, nil); err != nil {
			return err
		}
		budget.InputTokens += skillstate.ReloadTurnTokens(notice)
	}
	// The obligations are persisted before their carriers are recorded, exactly
	// like every other activation route; the reverse window (an obligation whose
	// carrier never landed) re-delivers from the recorded source at the next
	// dispatch seam and is the safe one.
	// The receipts are consumed and the obligations admitted only once the
	// metadata recording both is durable, so mutation, save and rollback are
	// one critical section under metaSaveMu: a concurrent autosave must not
	// persist the transient state between a failed save and its restore. The
	// rollback takes back exactly what this admission changed. s.mu is not
	// held while the save runs, so a fold publishing in that window can record
	// a handoff of its own, and both a wholesale pre-admission snapshot and a
	// rollback skipped because the lifecycle moved would lose a receipt.
	if err := func() error {
		s.metaSaveMu.Lock()
		defer s.metaSaveMu.Unlock()
		s.mu.Lock()
		admission := skillstate.AdmitReloads(&s.skillLifecycle, outcomes, plan.Obligations)
		s.mu.Unlock()
		if admission == nil {
			return nil
		}
		err := s.autoSaveMetaLocked()
		if err != nil {
			s.mu.Lock()
			admission.Rollback(&s.skillLifecycle)
			s.mu.Unlock()
		}
		return err
	}(); err != nil {
		s.emit(delivery.WarningDataFromError("persisting the compacted skill reload admission failed", err))
		return err
	}
	for _, carrier := range plan.Carriers {
		// A failed write returns: the obligations are durable, so the body is
		// recoverable from its recorded source at the next dispatch seam, and
		// the caller must not treat the reload as delivered.
		if err := s.recordSkillCarrierDurably(carrier, carrier); err != nil {
			return err
		}
	}
	return nil
}

// skillContentInLiveHistory reports whether the live history carries the
// complete content for identity — the retained-tail reuse check.
func (s *Session) skillContentInLiveHistory(identity schema.SkillContentIdentity) bool {
	turns := s.hydrateResidentTurns(func(schema.Turn) bool { return true })
	return skillstate.ContentInTurns(turns, identity)
}

// recordSkillReloadNotification appends one typed reload notification turn to
// the real history: the model-facing notice plus the causal outcome, and the
// delivery obligation when the notification reserves one.
//
// A non-nil obligation makes this turn a carrier, so the caller must have
// persisted that obligation before calling — every current call site passes
// nil and relies on the body-carrying admission below instead. The turn goes
// through the durable transcript door and its write failure is returned, so a
// caller never consumes a receipt whose explanation the model never received.
func (s *Session) recordSkillReloadNotification(message string, outcome schema.SkillActivationOutcome, obligation *schema.SkillDeliveryObligation) error {
	turn := schema.NewTurn(schema.TurnSystem, llm.UserMachinery(message))
	state := &schema.SkillTurnState{Outcomes: []schema.SkillActivationOutcome{outcome}}
	if obligation != nil {
		state.Obligations = []schema.SkillDeliveryObligation{*obligation}
	}
	turn.SkillState = state
	return s.recordSkillCarrierDurably(turn, turn)
}

// skillReloadOutcomeRecorded reports whether the live history already carries a
// typed outcome for invocationID — the durable record that this reload's
// notification (a failure explanation, a reuse notice, or a context_budget
// explanation) has already been appended. Reload invocation identities are
// deterministic (publication:name) and the notice is written durably BEFORE the
// admission save that consumes its receipt, so a save failure followed by a
// retry re-derives the same identity. Reading it back is what keeps a retry,
// however many times it repeats, from appending the same notification turn
// again and growing the history without bound.
func (s *Session) skillReloadOutcomeRecorded(invocationID string) bool {
	if invocationID == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, turn := range s.history {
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

// skillReloadReuseNotification renders the typed notice recorded when a
// reload's complete content is already present in the retained tail (or was
// restored by another activation), so its body is reused rather than duplicated.
func skillReloadReuseNotification(name string) string {
	return sysmsg.Notification(fmt.Sprintf("Skill %q's complete current instructions are already present in this conversation; its reload reuses them.", name))
}

// skillReloadContextBudgetNotification renders the typed explanation recorded
// when a reload body cannot fit the remaining context window.
func skillReloadContextBudgetNotification(name string) string {
	return sysmsg.Notification(fmt.Sprintf("Skill %q's complete instructions do not fit the remaining context window and were not reloaded after compaction.", name))
}

// skillReloadNotificationReserve bounds the input tokens one admission decision
// can append as a notification: a reuse notice or a context_budget explanation,
// whichever is larger for the skill. Admission reserves this much for every
// item still to be processed, so whatever a later decision appends has space
// even when an earlier body was admitted right up to the window.
func skillReloadNotificationReserve(name string) int {
	return max(skillstate.ReloadTurnTokens(skillReloadReuseNotification(name)), skillstate.ReloadTurnTokens(skillReloadContextBudgetNotification(name)))
}

// renderSkillReloadReminder renders the complete typed inventory as a
// structured document (JSON entries between opaque tags — a machine contract,
// not prose) followed by the remedy guidance for this session's tool surface.
func renderSkillReloadReminder(reminder schema.SkillReloadReminder, canUseSkill bool) string {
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

// skillReloadReminderFits reports whether the complete reminder metadata fits
// the remaining context window, measured with the session's own estimator
// (the context manager's accounting over the retained history and system
// prompt) plus the same safety reserve the dispatch seam holds back. The
// basis deliberately excludes the tool-definition schema the seam counts, so
// the check errs toward refusing rather than trimming.
func (s *Session) skillReloadReminderFits(content string) bool {
	s.mu.Lock()
	window := 0
	if s.profile != nil {
		window = s.profile.ContextWindowSize()
	}
	sys := s.cachedSystemPrompt
	history := append([]schema.Turn{}, s.history...)
	s.mu.Unlock()
	if window <= 0 || s.contextMgr == nil {
		return true
	}
	metrics := s.contextMgr.EstimateUsage(history, len(sys))
	return metrics.Used+skillstate.ReloadTurnTokens(content)+skillstate.ReloadSafetyReserve(window) < window
}
