// Package skillstate owns transitions on the durable skill lifecycle.
// Callers serialize access to the schema snapshot and publish effects.
package skillstate

import (
	"fmt"
	"slices"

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
// the current compaction cycle, or nil when none is outstanding.
func (r *Runtime) PendingCompactionSnapshot(host Host) *schema.SkillCompactionOperation {
	host.Lock()
	defer host.Unlock()
	if r.lifecycle.PendingCompaction == nil {
		return nil
	}
	op := *r.lifecycle.PendingCompaction
	op.Selection.Names = slices.Clone(op.Selection.Names)
	return &op
}

// CapturableAutomaticCompaction returns a detached copy of the pending
// AUTOMATIC operation the per-request fold may claim.
func (r *Runtime) CapturableAutomaticCompaction(host Host) *schema.SkillCompactionOperation {
	host.Lock()
	defer host.Unlock()
	op := r.lifecycle.PendingCompaction
	if op == nil || op.Origin != OriginAutomatic || op.Phase != PhasePending {
		return nil
	}
	captured := *op
	captured.Selection.Names = slices.Clone(op.Selection.Names)
	return &captured
}

func emitCompactionCancelNotice(host Host, op schema.SkillCompactionOperation, reason string) {
	lostSelection := ""
	if op.Selection.State != "absent" {
		lostSelection = fmt.Sprintf("; its reload selection (%s) was discarded", op.Selection.State)
	}
	host.EmitWarningMessage(fmt.Sprintf("compaction intent retired (generation %d, origin %s, reason %s)%s — retiring the intent does not undo any compaction that already ran",
		op.Generation, op.Origin, reason, lostSelection))
}

// CancelCompaction retires the pending compaction operation with the given
// generation for the given reason, emits the visible retirement notice, and
// persists the cancellation.
func (r *Runtime) CancelCompaction(host Host, generation uint64, reason string) error {
	host.Lock()
	cancelled := CancelCompaction(&r.lifecycle, host.SessionID(), generation, reason)
	host.Unlock()
	if cancelled == nil {
		return nil
	}
	emitCompactionCancelNotice(host, *cancelled, reason)
	if err := host.SaveMeta(); err != nil {
		host.EmitWarning("persisting compaction cancellation failed", err)
		return err
	}
	return nil
}

// RequestCompaction records the compact tool's intent as a generation-owned
// compaction operation, atomically with the note it carries.
func (r *Runtime) RequestCompaction(host Host, note, instructions string, selection schema.SkillReloadSelection) (uint64, error) {
	clearOnly := note == "" && instructions == "" && selection.State == "absent"
	host.Lock()
	noteGen := host.PinnedNoteGenLocked()
	gen, cancelled, err := RequestCompaction(&r.lifecycle, host.SessionID(), noteGen, clearOnly, instructions, selection)
	if err != nil {
		host.Unlock()
		return 0, err
	}
	if clearOnly {
		host.SetPinnedNoteLocked(note, noteGen+1)
	} else {
		host.SetPinnedNoteLocked(note, r.lifecycle.PendingCompaction.NoteGeneration)
		host.SetForceCompactLocked(true, instructions)
	}
	host.Unlock()
	if cancelled != nil {
		emitCompactionCancelNotice(host, *cancelled, CancelSupersededNote)
	}
	if clearOnly {
		if err := host.SaveMeta(); err != nil {
			if cancelled != nil {
				return 0, &CompactionSaveError{Generation: cancelled.Generation, Reason: CancelSaveFailed, Err: err}
			}
			host.EmitWarning("persisting compaction note clear failed", err)
			return 0, fmt.Errorf("persisting compaction note clear failed: %w", err)
		}
		return 0, nil
	}
	if err := host.SaveMeta(); err != nil {
		host.Lock()
		host.SetForceCompactLocked(false, "")
		host.Unlock()
		_ = r.CancelCompaction(host, gen, CancelSaveFailed)
		return gen, &CompactionSaveError{Generation: gen, Reason: CancelSaveFailed, Err: err}
	}
	return gen, nil
}

// AcceptAutomatic records an elicited compaction response as a pending
// automatic operation, atomically with the note it pinned.
func (r *Runtime) AcceptAutomatic(host Host, capturedNoteGen uint64, note string, selection schema.SkillReloadSelection) (bool, error) {
	host.Lock()
	gen, accepted := AcceptAutomatic(&r.lifecycle, host.PinnedNoteGenLocked(), capturedNoteGen, selection)
	if !accepted {
		host.Unlock()
		return false, nil
	}
	host.SetPinnedNoteLocked(note, r.lifecycle.PendingCompaction.NoteGeneration)
	host.Unlock()
	if err := host.SaveMeta(); err != nil {
		_ = r.CancelCompaction(host, gen, CancelSaveFailed)
		return false, &CompactionSaveError{Generation: gen, Reason: CancelSaveFailed, Err: err}
	}
	return true, nil
}

// RetireCancellations retires the terminal cancellation receipts and persists
// the result.
func (r *Runtime) RetireCancellations(host Host) {
	host.Lock()
	removed := RetireCancellations(&r.lifecycle)
	host.Unlock()
	if !removed {
		return
	}
	if err := host.SaveMeta(); err != nil {
		host.EmitWarning("retiring compaction cancellation receipts failed", err)
	}
}

// CompletePublication finishes a winning fold's compaction handoff and
// persists the result.
func (r *Runtime) CompletePublication(host Host, receipt *schema.SkillCompactionReceipt) {
	if receipt == nil {
		return
	}
	host.Lock()
	CompletePublication(&r.lifecycle, *receipt)
	host.Unlock()
	if err := host.SaveMeta(); err != nil {
		host.EmitWarning("persisting the published compaction handoff failed", err)
	}
}

// ResumeCompaction restores a persisted compaction operation's transient
// runtime side effects after a restart.
func (r *Runtime) ResumeCompaction(host Host) {
	host.Lock()
	defer host.Unlock()
	op := r.lifecycle.PendingCompaction
	if op == nil || op.Phase != PhasePending || op.Origin != OriginForced {
		return
	}
	host.SetForceCompactLocked(true, op.Instructions)
}
