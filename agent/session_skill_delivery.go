package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/skillstate"
	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// skillTurnStateForToolRound builds the round's typed skill state from the
// calls' effective use_skill arguments and the results' tool-state side
// channels and typed errors. A call that named a companion doc is not an
// activation even when an outer hook refused it before dispatch, so it
// projects no outcome. A failed or output-shaped execution records a failed
// outcome and never an obligation: failed output shaping cannot leave a
// pending-success inventory record.
func (s *Session) skillTurnStateForToolRound(calls []llm.ToolCallData, results []tool.ExecResult) *schema.SkillTurnState {
	var state *schema.SkillTurnState
	for i, res := range results {
		if res.ToolName != "use_skill" {
			continue
		}
		call := matchToolCallByID(calls, i, res.CallID)
		// Effective arguments: a PreToolUse updatedInput rewrite once dispatch
		// recorded it, else the call's own bytes (a call denied before dispatch
		// records none).
		if useSkillCallHasDoc(s.dispatchedToolArguments(call)) {
			continue
		}
		var recorded skillToolState
		if len(res.ToolState) > 0 {
			if err := json.Unmarshal(res.ToolState, &recorded); err != nil {
				continue
			}
		}
		if !res.IsError {
			if recorded.Outcome.InvocationID == "" {
				continue
			}
			if state == nil {
				state = &schema.SkillTurnState{}
			}
			state.Outcomes = append(state.Outcomes, recorded.Outcome)
			if recorded.Obligation != nil {
				state.Obligations = append(state.Obligations, *recorded.Obligation)
			}
			continue
		}
		// A companion-doc read is not an activation: its failure must not
		// project a failed skill outcome into the turn.
		if _, isDoc := errors.AsType[*skillDocError](res.Err); isDoc {
			continue
		}
		// Failure: shape the typed outcome from the tool-state identity when
		// present, else from the typed activation error riding res.Err.
		outcome := recorded.Outcome
		if outcome.InvocationID == "" {
			if activationErr, ok := errors.AsType[*skillActivationError](res.Err); ok {
				outcome.InvocationID = activationErr.Invocation.InvocationID
				outcome.ToolCallID = activationErr.Invocation.ToolCallID
				outcome.ClientMutationID = activationErr.Invocation.ClientMutationID
				outcome.Identity = schema.SkillContentIdentity{Name: activationErr.Invocation.Name}
			} else {
				outcome.ToolCallID = res.CallID
			}
		}
		outcome.SessionID = s.id
		outcome.Status = "failed"
		outcome.ErrorCode = skillToolErrorCode(res.Err)
		if state == nil {
			state = &schema.SkillTurnState{}
		}
		state.Outcomes = append(state.Outcomes, outcome)
	}
	return state
}

func matchToolCallByID(calls []llm.ToolCallData, idx int, callID string) llm.ToolCallData {
	if idx < len(calls) && (callID == "" || calls[idx].ID == callID) {
		return calls[idx]
	}
	if callID != "" {
		for _, c := range calls {
			if c.ID == callID {
				return c
			}
		}
	}
	return llm.ToolCallData{}
}

// useSkillCallHasDoc reports whether a use_skill call's effective arguments
// named a companion doc, which routes the call to the doc reader rather than
// activation.
func useSkillCallHasDoc(raw []byte) bool {
	var args struct {
		Doc string `json:"doc"`
	}
	return len(raw) > 0 && json.Unmarshal(raw, &args) == nil && args.Doc != ""
}

// skillToolErrorCode maps a use_skill execution failure to its typed outcome
// code: the registry's complete-or-fail shaping, else the typed activation
// failure, else a generic metadata failure.
func skillToolErrorCode(err error) string {
	if errors.Is(err, tool.ErrCompleteOutputExceedsLimit) {
		return "output_limit"
	}
	return skillActivationErrorCode(err)
}

// persistSkillToolObligations records the round's new delivery obligations in
// the lifecycle snapshot and saves it before a retry or restart can lose them.
// A save failure is surfaced to the caller AND rolled back out of the live
// snapshot, so memory and the durable snapshot agree — both lack the
// obligations — and nothing half-admits. That rollback is what lets the caller
// refuse to publish a carrier for obligations that were not persisted.
func (s *Session) persistSkillToolObligations(state *schema.SkillTurnState) error {
	if state == nil || len(state.Obligations) == 0 {
		return nil
	}
	s.mu.Lock()
	skillstate.AddObligations(&s.skillLifecycle, state.Obligations)
	s.mu.Unlock()
	if err := s.saveMeta(); err != nil {
		s.mu.Lock()
		skillstate.RollbackObligations(&s.skillLifecycle, state.Obligations)
		s.mu.Unlock()
		s.emit(delivery.WarningDataFromError("saving skill delivery obligations failed", err))
		return err
	}
	return nil
}

// recordSkillCarrierDurably records one skill carrier turn — the turn whose
// SkillState carries the complete instructions a delivery obligation protects,
// or the typed explanation the model is owed — through the durable transcript
// door. The write is fsynced BEFORE the turn joins the live history, and a
// failed write leaves the history untouched and returns the error, so callers
// keep their obligations and receipts pending instead of advancing as if the
// body had been recorded. recordTurn's non-durable, error-swallowing append is
// the wrong door here: this turn may be the only copy of a skill's complete
// instructions.
func (s *Session) recordSkillCarrierDurably(live, persisted schema.Turn) error {
	live.SkillState = live.SkillState.Clone()
	persisted.SkillState = persisted.SkillState.Clone()
	err := s.appendTurnAfterTranscriptWrite(
		persisted,
		func() error { return s.writeTranscriptSyncedLocked(persisted) },
		func() { s.history = append(s.history, live) },
	)
	if err != nil {
		s.emit(delivery.WarningDataFromError("recording a skill carrier turn failed", err))
	}
	return err
}

// recordSkillDeliveryNotification appends one typed activation notification to
// the real history: the model-facing carrier content plus the causal outcome
// and obligation, linked to the original invocation. Continuation
// re-expansion sees it because it is an ordinary recorded turn. A failed
// outcome finalizes its obligation here, so no caller can leave a durably
// explained denial pending for a duplicate retry.
func (s *Session) recordSkillDeliveryNotification(message llm.Message, outcome schema.SkillActivationOutcome, obligation schema.SkillDeliveryObligation) error {
	turn := schema.NewTurn(schema.TurnSystem, message)
	turn.SkillState = &schema.SkillTurnState{
		Outcomes:    []schema.SkillActivationOutcome{outcome},
		Obligations: []schema.SkillDeliveryObligation{obligation},
	}
	if err := s.recordSkillCarrierDurably(turn, turn); err != nil {
		return err
	}
	if outcome.Status == "failed" {
		s.mu.Lock()
		skillstate.FinalizeFailure(&s.skillLifecycle, obligation.InvocationID)
		s.mu.Unlock()
	}
	return nil
}

// skillDeliveryFailureOutcome shapes the typed failed outcome for a pending
// obligation whose delivery cannot complete. It carries the obligation's
// recorded identity so the terminal record names exactly which bytes were not
// delivered.
func skillDeliveryFailureOutcome(sessionID string, obligation schema.SkillDeliveryObligation, cause error) schema.SkillActivationOutcome {
	return schema.SkillActivationOutcome{
		SessionID:        sessionID,
		InvocationID:     obligation.InvocationID,
		ToolCallID:       obligation.ToolCallID,
		ClientMutationID: obligation.ClientMutationID,
		Identity:         obligation.Identity,
		Status:           "failed",
		ErrorCode:        skillActivationErrorCode(cause),
	}
}

// skillDeliveryMessage builds the model-facing carrier for a skill's
// complete content. A non-empty note (the changed-on-disk explanation)
// prefixes the body inside one machinery-flagged part: the carrier is a
// TurnSystem notification the user never typed, and a single part keeps the
// wire text byte-identical to the former note+"\n\n"+body concatenation on
// every adapter — including ones that join separate text parts with a
// separator (chatcompletions' textFromParts).
func skillDeliveryMessage(note, body string) llm.Message {
	if note == "" {
		return llm.User(body)
	}
	return llm.UserMachinery(note + "\n\n" + body)
}

// prepareSkillDelivery revalidates every pending delivery obligation against
// the actual outgoing request. Before accepting retained content it rechecks
// the session's current skill availability: a skill this session can no longer
// follow (a --disable-memory resume, a delegate, a removed save tool) is denied
// with the same typed policy_denied failure a fresh activation produces, and
// its obligation is finalized. Otherwise an obligation whose complete content
// is still present is left for the dispatch-seam commit. One whose carrier left
// the shape (fold, projection, restore) is reloaded from its recorded source
// under the invocation's route policy and re-admitted through a typed causal
// activation notification appended to the real history; the caller rebuilds
// the request when commit.AppendedNotifications is set. A reload failure
// records an explicit failed outcome and finalizes the obligation — never a
// false delivery — and its explanation is an appended notification too, so
// the model hears it in the dispatch that finalizes the obligation. It never
// starts another compact/reload cycle.
func (s *Session) prepareSkillDelivery(ctx context.Context, profile *provider.Profile, turns []schema.Turn, req llm.Request) (llm.Request, skillstate.DeliveryCommit, error) {
	_ = profile
	_ = turns
	s.mu.Lock()
	if len(s.skillLifecycle.Obligations) == 0 {
		commit := skillstate.DeliveryCommit{Revision: s.skillLifecycle.Revision}
		s.mu.Unlock()
		return req, commit, nil
	}
	obligations := append([]schema.SkillDeliveryObligation(nil), s.skillLifecycle.Obligations...)
	s.mu.Unlock()

	commit := skillstate.DeliveryCommit{}
	for _, obligation := range obligations {
		if err := ctx.Err(); err != nil {
			return req, commit, err
		}
		available := s.skillAvailableToSession(obligation.Identity.Name)
		if available && skillstate.ContentPresent(req, obligation.Identity) {
			continue
		}
		source := obligation.Identity
		invocation := skillstate.Invocation{
			Name:             obligation.Identity.Name,
			Route:            obligation.Route,
			InvocationID:     obligation.InvocationID,
			ToolCallID:       obligation.ToolCallID,
			ClientMutationID: obligation.ClientMutationID,
			AtomicGroupID:    obligation.AtomicGroupID,
			Source:           &source,
		}
		if !available {
			// Retained content does not prove the session can still follow the
			// skill. Deny before the dispatch plan can accept the body as a
			// success, and let the same notification door carry the typed
			// explanation into this dispatch.
			cause := unavailableSkillActivationError(invocation, obligation.Identity.Name)
			if err := s.recordSkillDeliveryNotification(
				llm.UserMachinery(sysmsg.Notification(fmt.Sprintf("%v", cause))),
				skillDeliveryFailureOutcome(s.id, obligation, cause), obligation); err != nil {
				return req, commit, err
			}
			commit.AppendedNotifications = true
			continue
		}
		batch, err := s.prepareSkillActivations(ctx, []skillstate.Invocation{invocation})
		if err != nil {
			if err := s.recordSkillDeliveryNotification(
				llm.UserMachinery(sysmsg.Notification(fmt.Sprintf("Skill %q is no longer available from %s: %v", obligation.Identity.Name, obligation.Identity.Source, err))),
				skillDeliveryFailureOutcome(s.id, obligation, err), obligation); err != nil {
				return req, commit, err
			}
			commit.AppendedNotifications = true
			continue
		}
		item := batch.Items[0]
		newIdentity := skillstate.Identity(item)
		s.mu.Lock()
		prior := s.skillLifecycle.Inventory[obligation.Identity.Name].Ordinary
		s.mu.Unlock()
		activation := skillstate.OrdinaryActivation(item, prior)
		outcome := schema.SkillActivationOutcome{
			SessionID:        s.id,
			InvocationID:     obligation.InvocationID,
			ToolCallID:       obligation.ToolCallID,
			ClientMutationID: obligation.ClientMutationID,
			Identity:         newIdentity,
			Activation:       &activation,
			Status:           "delivered",
		}
		content := item.Rendered.Content
		var note string
		if newIdentity != obligation.Identity {
			// Changed disk content is reported explicitly; this notification
			// supersedes the earlier provisional outcome, so it records the
			// identity and controls the model last saw alongside the new ones.
			previousIdentity := obligation.Identity
			outcome.PreviousIdentity = &previousIdentity
			if prior != nil {
				previousControls := prior.Controls
				outcome.PreviousControls = &previousControls
			}
			note = sysmsg.Notification(fmt.Sprintf("Skill %q changed on disk since its earlier activation; the complete current instructions follow.", obligation.Identity.Name))
		}
		corrected := obligation
		corrected.Identity = newIdentity
		if err := s.recordSkillDeliveryNotification(skillDeliveryMessage(note, content), outcome, corrected); err != nil {
			// The body was not durably recorded, so the obligation must keep the
			// identity the dispatch still has to satisfy; the next attempt
			// re-prepares and re-records it.
			return req, commit, err
		}
		// Carry the corrected identity forward so the final admission checks
		// the bytes this dispatch actually delivers.
		s.mu.Lock()
		skillstate.CorrectIdentity(&s.skillLifecycle, corrected)
		s.mu.Unlock()
		commit.AppendedNotifications = true
	}
	if commit.AppendedNotifications {
		// Obligation identity corrections and failure finalizations must be
		// durable before a retry or restart can lose them.
		if err := s.saveMeta(); err != nil {
			s.emit(delivery.WarningDataFromError("saving skill delivery state failed", err))
			return req, commit, err
		}
	}
	s.mu.Lock()
	commit.Revision = s.skillLifecycle.Revision
	s.mu.Unlock()
	return req, commit, nil
}

// planSkillDeliveryCommit builds the final-admission transaction for the
// actual dispatch shape. Every pending obligation's complete content must be
// present; a missing body is a visible failure, never a silent truncation.
func (s *Session) planSkillDeliveryCommit(req llm.Request) (skillstate.DeliveryCommit, error) {
	s.mu.Lock()
	obligations := append([]schema.SkillDeliveryObligation(nil), s.skillLifecycle.Obligations...)
	revision := s.skillLifecycle.Revision
	s.mu.Unlock()
	commit := skillstate.DeliveryCommit{Revision: revision}
	for _, obligation := range obligations {
		if !skillstate.ContentPresent(req, obligation.Identity) {
			return commit, fmt.Errorf("skill %q complete instructions are not present in the dispatching request", obligation.Identity.Name)
		}
		s.mu.Lock()
		prior := s.skillLifecycle.Inventory[obligation.Identity.Name].Ordinary
		s.mu.Unlock()
		if activation := commit.PlanDelivery(s.id, obligation, prior); activation != nil {
			s.mu.Lock()
			skillstate.RefreshMetadata(activation, s.skills)
			s.mu.Unlock()
		}
	}
	return commit, nil
}

// commitSkillDelivery admits the whole explicit group atomically against the
// lifecycle revision: it updates the inventory, clears the satisfied
// obligations, persists the result, and publishes EventSkillActivated only for
// genuinely new bodies. A stale revision returns false so the caller
// revalidates; persisted delivery represents complete admission, not proof of
// a successful network response.
func (s *Session) commitSkillDelivery(ctx context.Context, commit skillstate.DeliveryCommit) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if len(commit.Outcomes) == 0 {
		return true, nil
	}
	s.mu.Lock()
	admission := commit.Apply(&s.skillLifecycle)
	s.mu.Unlock()
	if admission == nil {
		return false, nil
	}
	if err := s.saveMeta(); err != nil {
		s.mu.Lock()
		admission.Rollback(&s.skillLifecycle)
		s.mu.Unlock()
		s.emit(delivery.WarningDataFromError("saving skill delivery admission failed", err))
		return true, err
	}
	for _, name := range admission.NewBodies {
		s.emit(events.SkillActivatedData{Name: name})
	}
	return true, nil
}

// finalizeSkillDelivery is the final dispatch seam: immediately before the
// client dispatch it revalidates the resulting request shape against every
// pending obligation and commits the admission. A stale lifecycle revision
// revalidates once; a missing protected body fails the dispatch visibly.
func (s *Session) finalizeSkillDelivery(ctx context.Context, req llm.Request) error {
	s.mu.Lock()
	pending := len(s.skillLifecycle.Obligations) > 0
	s.mu.Unlock()
	if !pending {
		return nil
	}
	for revalidation := 0; ; revalidation++ {
		commit, err := s.planSkillDeliveryCommit(req)
		if err != nil {
			return err
		}
		ok, err := s.commitSkillDelivery(ctx, commit)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		if revalidation >= 1 {
			return errors.New("skill delivery admission conflicted with a concurrent lifecycle change")
		}
	}
}
