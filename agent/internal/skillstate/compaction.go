// Package skillstate owns transitions on the durable skill lifecycle.
// Callers serialize access to the schema snapshot and publish effects.
package skillstate

import (
	"fmt"
	"slices"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
)

// Origins and phases of a schema.SkillCompactionOperation.
const (
	OriginForced    = "forced"    // the compact_context tool
	OriginAutomatic = "automatic" // note-elicitation acceptance
	PhasePending    = "pending"
	phasePublished  = "published"
)

// Cancellation reasons accepted by CancelCompaction.
const (
	// CancelSupersededNote retires the pending automatic
	// operation associated with a note an explicit clear or replacement
	// retired. Clearing or replacing a note never cancels a forced operation.
	CancelSupersededNote = "superseded_note"
	// CancelForcedNotPublished retires a forced operation whose
	// owning fold never published — issued only by the fold driver's retry
	// exhaustion, on exactly the generation its requesting caller captured.
	CancelForcedNotPublished = "forced_not_published"
	// CancelSaveFailed retires an accepted operation whose
	// metadata save failed, so no later autosave can expose an unsaved
	// success and no dispatch treats the intent as durable.
	CancelSaveFailed = "save_failed"
)

// Phases of a schema.SkillCompactionReceipt.
const (
	// receiptPublished marks a receipt whose winning fold
	// publication claimed its operation and committed the receipt to the
	// durable transcript.
	receiptPublished = "published"
	// receiptDelivered marks a completed handoff: the claimed
	// operation left the cycle's slot and its reload selection was consumed.
	receiptDelivered = "delivered"
	// ReceiptCancelled marks a terminal cancellation recorded
	// before any publication claimed the operation.
	ReceiptCancelled = "cancelled"
)

// reminderNoOperation is the reason a real compaction's receipt
// carries when no operation was captured by its fold: the publication adopted
// no operation and no reload selection.
const reminderNoOperation = "no_captured_operation"

// CancelCompaction retires the pending operation with the given
// generation, together with the reload-selection slot that operation owned,
// and records the terminal cancellation as a typed receipt in the same
// lifecycle snapshot. A missing or generation-mismatched slot is left
// untouched. The returned copy is detached, nil when
// nothing was cancelled.
func CancelCompaction(lifecycle *schema.SkillLifecycleSnapshot, sessionID string, generation uint64, reason string) *schema.SkillCompactionOperation {
	op := lifecycle.PendingCompaction
	if op == nil || op.Generation != generation {
		return nil
	}
	lifecycle.PendingCompaction = nil
	lifecycle.Revision++
	cancelled := *op
	cancelled.Selection.Names = slices.Clone(op.Selection.Names)
	receipts(lifecycle).record(schema.SkillCompactionReceipt{
		Revision:  lifecycle.Revision,
		SessionID: sessionID,
		Operation: cancelled,
		Phase:     ReceiptCancelled,
		Reason:    reason,
	})
	return &cancelled
}

// RequestCompaction accepts a forced operation or a note clear. Clearing a
// note can retire its automatic operation, never a forced or published one.
func RequestCompaction(lifecycle *schema.SkillLifecycleSnapshot, sessionID string, noteGen uint64, clearOnly bool, instructions string, selection schema.SkillReloadSelection) (generation uint64, cancelled *schema.SkillCompactionOperation, err error) {
	existing := lifecycle.PendingCompaction
	if clearOnly {
		if existing != nil && existing.Origin == OriginAutomatic && existing.Phase == PhasePending {
			cancelled = CancelCompaction(lifecycle, sessionID, existing.Generation, CancelSupersededNote)
		}
		return 0, cancelled, nil
	}
	if existing != nil {
		switch {
		case existing.Phase == phasePublished:
			return 0, nil, fmt.Errorf("compaction operation %d (%s) is still being delivered", existing.Generation, existing.Origin)
		case existing.Origin == OriginForced:
			return 0, nil, fmt.Errorf("a forced compaction operation is already pending (generation %d)", existing.Generation)
		}
		cancelled = CancelCompaction(lifecycle, sessionID, existing.Generation, CancelSupersededNote)
	}
	return beginCompaction(lifecycle, OriginForced, noteGen, instructions, selection), cancelled, nil
}

// AcceptAutomatic rejects an elicitation if the pinned note changed while
// it ran or an operation already owns the cycle's selection.
func AcceptAutomatic(lifecycle *schema.SkillLifecycleSnapshot, noteGen, capturedNoteGen uint64, selection schema.SkillReloadSelection) (uint64, bool) {
	if noteGen != capturedNoteGen || lifecycle.PendingCompaction != nil {
		return 0, false
	}
	return beginCompaction(lifecycle, OriginAutomatic, noteGen, "", selection), true
}

func beginCompaction(lifecycle *schema.SkillLifecycleSnapshot, origin string, noteGen uint64, instructions string, selection schema.SkillReloadSelection) uint64 {
	lifecycle.NextOperationGen++
	selection.Names = slices.Clone(selection.Names)
	lifecycle.PendingCompaction = &schema.SkillCompactionOperation{
		Generation:     lifecycle.NextOperationGen,
		Origin:         origin,
		Instructions:   instructions,
		NoteGeneration: noteGen + 1,
		Selection:      selection,
		Phase:          PhasePending,
	}
	lifecycle.Revision++
	return lifecycle.NextOperationGen
}

// Claim records a winning fold under the publication lock. Only an exact
// generation match may adopt the operation's selection. Any other real
// compaction gets a reminder handoff of its own.
func Claim(lifecycle *schema.SkillLifecycleSnapshot, sessionID string, captured *schema.SkillCompactionOperation, actualCompaction bool) *schema.SkillCompactionReceipt {
	if !actualCompaction {
		return nil
	}
	// The persisted revision is unique per publication across restarts, even
	// when the memory-only history revision starts over.
	lifecycle.Revision++
	id := fmt.Sprintf("fold-%d", lifecycle.Revision)
	receipt := &schema.SkillCompactionReceipt{Revision: lifecycle.Revision, SessionID: sessionID, Phase: receiptPublished}
	pending := lifecycle.PendingCompaction
	if pending != nil && captured != nil && pending.Generation == captured.Generation && pending.NoteGeneration == captured.NoteGeneration {
		pending.Phase = phasePublished
		pending.PublicationID = id
		receipt.Operation = *pending
		receipt.Operation.Selection.Names = slices.Clone(pending.Selection.Names)
	} else {
		receipt.Operation.PublicationID = id
		receipt.Reason = reminderNoOperation
	}
	receipts(lifecycle).record(*receipt)
	return receipt
}

// CompletePublication releases only the operation the publication claimed.
func CompletePublication(lifecycle *schema.SkillLifecycleSnapshot, receipt schema.SkillCompactionReceipt) {
	if receipt.Phase != receiptPublished || receipt.Operation.Generation == 0 {
		return
	}
	op := lifecycle.PendingCompaction
	if op != nil && op.Phase == phasePublished && op.Generation == receipt.Operation.Generation {
		lifecycle.PendingCompaction = nil
		receipts(lifecycle).markDelivered(receipt.Operation.PublicationID)
	}
}

// PendingCompactionSnapshot returns a detached copy of the operation owning
// the current compaction cycle, or nil when none is outstanding. Caller holds
// the session lock.
func (r *Runtime) PendingCompactionSnapshot() *schema.SkillCompactionOperation {
	if r.lifecycle.PendingCompaction == nil {
		return nil
	}
	op := *r.lifecycle.PendingCompaction
	op.Selection.Names = slices.Clone(op.Selection.Names)
	return &op
}

// CapturableAutomaticCompaction returns a detached copy of the pending
// AUTOMATIC operation the per-request fold may claim. Caller holds the session lock.
func (r *Runtime) CapturableAutomaticCompaction() *schema.SkillCompactionOperation {
	op := r.lifecycle.PendingCompaction
	if op == nil || op.Origin != OriginAutomatic || op.Phase != PhasePending {
		return nil
	}
	captured := *op
	captured.Selection.Names = slices.Clone(op.Selection.Names)
	return &captured
}

// EmitCompactionCancelNotice publishes the visible retirement notice for a
// cancelled compaction operation.
func EmitCompactionCancelNotice(host Host, op schema.SkillCompactionOperation, reason string) {
	lostSelection := ""
	if op.Selection.State != "absent" {
		lostSelection = fmt.Sprintf("; its reload selection (%s) was discarded", op.Selection.State)
	}
	host.Emit(events.WarningData{
		Message: fmt.Sprintf("compaction intent retired (generation %d, origin %s, reason %s)%s — retiring the intent does not undo any compaction that already ran",
			op.Generation, op.Origin, reason, lostSelection),
	})
}
