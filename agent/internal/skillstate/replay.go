package skillstate

import (
	"iter"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
)

// Reconcile repairs a snapshot whose last metadata save predates a durable
// transcript write. The caller supplies all entries, including those before
// the resume anchor. Only newer receipts from this session may advance an
// operation, and only for the matching generation. A selection never replaces
// the inventory or obligations that may have changed since its capture.
func Reconcile(entries iter.Seq2[int, transcript.Entry], snapshot *schema.SkillLifecycleSnapshot, sessionID string) {
	if snapshot == nil {
		return
	}
	for _, entry := range entries {
		state := entry.Turn.SkillState
		if state == nil || state.Compaction == nil {
			continue
		}
		receipt := *state.Compaction
		if receipt.SessionID != sessionID {
			continue // only this session's own receipts reconcile into its snapshot
		}
		if receipt.Revision <= snapshot.Revision {
			continue // the snapshot already covers this receipt's lifecycle revision
		}
		applySkillCompactionReceipt(snapshot, receipt)
	}
	// An autosave between claim and completion can persist a published slot
	// at the receipt's own revision. The pass above skips that receipt. Finish
	// the slot even when the transcript carries no marker for this publication.
	if op := snapshot.PendingCompaction; op != nil && op.Phase == phasePublished {
		snapshot.PendingCompaction = nil
		for i := range snapshot.PendingHandoffs {
			if snapshot.PendingHandoffs[i].Operation.PublicationID == op.PublicationID {
				snapshot.PendingHandoffs[i].Phase = receiptDelivered
			}
		}
	}
	// A durable ReloadReminder turn is the handoff's admission: the live path
	// removes the handoff right after that turn's transcript write, so a crash
	// or failed save in between leaves a snapshot whose handoff would repeat the
	// reminder on the next prepare. The durable turn is the authority, so
	// consume the handoff it names. The live consumption removes by publication
	// identity, and a publication's identity is never reused, so this can only
	// retire the handoff that reminder already satisfied.
	deliveredReminders := map[string]bool{}
	for _, entry := range entries {
		if state := entry.Turn.SkillState; state != nil && state.ReloadReminder != nil {
			if id := state.ReloadReminder.PublicationID; id != "" {
				deliveredReminders[id] = true
			}
		}
	}
	if len(deliveredReminders) != 0 {
		kept := snapshot.PendingHandoffs[:0]
		for _, handoff := range snapshot.PendingHandoffs {
			if deliveredReminders[handoff.Operation.PublicationID] {
				continue
			}
			kept = append(kept, handoff)
		}
		snapshot.PendingHandoffs = kept
	}
	reconcileSkillDeliveryNotifications(entries, snapshot, sessionID)
}

// reconcileSkillDeliveryNotifications applies the typed delivery outcomes the
// durable transcript already records to the snapshot's pending obligations. It
// is the delivery half of the same crash / failed-save reconciliation as the
// compaction receipts above: prepareSkillDelivery appends its notification turn
// through the durable transcript door BEFORE it finalizes or identity-corrects
// the matching obligation in the live snapshot, so a snapshot staler than the
// transcript must adopt the transition the durable turn records. A failed
// outcome finalizes its obligation — the explanation turn is its delivery — and
// a delivered outcome adopts the corrected identity the turn carries, so the
// next dispatch revalidates against the bytes it actually delivered instead of
// re-deriving a second change notice. Without this a restart re-processed the
// same missing or changed skill and appended the same notification twice.
//
// Outcomes from another session are ignored. Invocation identities are unique
// per invocation within a session, so a matching outcome can only describe the
// same obligation; every unrelated pending obligation is left untouched. The
// LAST outcome recorded for an identity wins, because the transcript is
// chronological: a later carrier (a retry that finally reloaded the repaired
// source) supersedes an earlier failure notice for the same invocation, while
// an earlier pending carrier never erases the notification that follows it.
func reconcileSkillDeliveryNotifications(entries iter.Seq2[int, transcript.Entry], snapshot *schema.SkillLifecycleSnapshot, sessionID string) {
	if snapshot == nil || len(snapshot.Obligations) == 0 {
		return
	}
	byInvocation := make(map[string]schema.SkillActivationOutcome)
	for _, entry := range entries {
		state := entry.Turn.SkillState
		if state == nil {
			continue
		}
		for _, outcome := range state.Outcomes {
			if outcome.InvocationID == "" {
				continue
			}
			if outcome.SessionID != "" && outcome.SessionID != sessionID {
				continue
			}
			byInvocation[outcome.InvocationID] = outcome
		}
	}
	if len(byInvocation) == 0 {
		return
	}
	kept := snapshot.Obligations[:0]
	for _, obligation := range snapshot.Obligations {
		outcome, ok := byInvocation[obligation.InvocationID]
		if !ok {
			kept = append(kept, obligation)
			continue
		}
		switch outcome.Status {
		case "failed":
			continue
		case "delivered":
			if outcome.Identity.Name != "" {
				obligation.Identity = outcome.Identity
			}
		}
		kept = append(kept, obligation)
	}
	snapshot.Obligations = kept
}

// applySkillCompactionReceipt advances a stale snapshot by one newer typed
// receipt, generation-matched so it can never attach a cancelled or claimed
// operation's outcome to a different fold's intent.
func applySkillCompactionReceipt(snapshot *schema.SkillLifecycleSnapshot, receipt schema.SkillCompactionReceipt) {
	snapshot.Revision = receipt.Revision
	if receipt.Operation.Generation != 0 && snapshot.PendingCompaction != nil &&
		snapshot.PendingCompaction.Generation == receipt.Operation.Generation {
		switch receipt.Phase {
		case receiptDelivered:
			// The handoff completed: the operation must not be repeated —
			// clear the cycle's slot and its consumed selection.
			snapshot.PendingCompaction = nil
		case receiptPublished:
			// A crash after publication but before the delivery save must
			// leave the same handoff as a completed live publication.
			snapshot.PendingCompaction = nil
			receipt.Phase = receiptDelivered
		case ReceiptCancelled:
			// The retirement predates any metadata write that could have
			// recorded it: redo it, and only for its own generation.
			snapshot.PendingCompaction = nil
		}
	}
	receipts(snapshot).record(receipt)
}

// SelectionCoverage tracks invocations already admitted, settled or retried.
type SelectionCoverage map[string]bool

func CoveredSelections(lifecycle *schema.SkillLifecycleSnapshot) SelectionCoverage {
	covered := SelectionCoverage{}
	for _, obligation := range lifecycle.Obligations {
		covered[obligation.InvocationID] = true
	}
	for _, entry := range lifecycle.Inventory {
		if entry.Ordinary != nil && entry.Ordinary.InvocationID != "" {
			covered[entry.Ordinary.InvocationID] = true
		}
	}
	return covered
}

// IncludeTranscript accounts for carriers before and after the resume anchor.
func (covered SelectionCoverage) IncludeTranscript(entries iter.Seq2[int, transcript.Entry]) {
	for _, entry := range entries {
		state := entry.Turn.SkillState
		if state == nil {
			continue
		}
		for _, outcome := range state.Outcomes {
			covered[outcome.InvocationID] = true
		}
		for _, obligation := range state.Obligations {
			covered[obligation.InvocationID] = true
		}
	}
}

// Missing returns the uncovered invocations of one atomic input group.
func (covered SelectionCoverage) Missing(turn *schema.Turn) []Invocation {
	if turn.SkillState == nil || turn.SkillState.Input == nil {
		return nil
	}
	input := turn.SkillState.Input
	var invocations []Invocation
	for _, prepared := range input.Prepared {
		if prepared.InvocationID == "" || covered[prepared.InvocationID] {
			continue
		}
		// One re-drive per invocation identity, even if a duplicated
		// record repeats it. The recorded identity pins the exact source
		// the preparation resolved: a name that now resolves elsewhere
		// (a same-name source change during the admission-loss window)
		// fails visibly here rather than silently retargeting.
		covered[prepared.InvocationID] = true
		source := prepared.Identity
		invocations = append(invocations, Invocation{
			Name:             prepared.Name,
			Route:            prepared.Route,
			InvocationID:     prepared.InvocationID,
			ClientMutationID: turn.ClientMutationID,
			AtomicGroupID:    input.AtomicGroupID,
			Source:           &source,
		})
	}
	return invocations
}
