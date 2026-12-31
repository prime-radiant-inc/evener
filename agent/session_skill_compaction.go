package agent

import (
	"context"
	"fmt"
	"slices"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/skillstate"
	"primeradiant.com/evener/agent/schema"
)

// skillCompactionSaveError is the typed outcome of an accepted compaction
// operation whose metadata save failed. It retains the failed operation's
// generation and retirement reason; the request is retryable because the
// operation was retired from memory, leaving the cycle free.
type skillCompactionSaveError struct {
	Generation uint64
	Reason     string
	Err        error
}

func (e *skillCompactionSaveError) Error() string {
	return fmt.Sprintf("compaction operation %d not durable (%s): %v", e.Generation, e.Reason, e.Err)
}

func (e *skillCompactionSaveError) Unwrap() error { return e.Err }

// pendingSkillCompactionSnapshot returns a detached copy of the operation
// owning the current compaction cycle, or nil when none is outstanding
// (either phase counts: an undelivered published operation still owns the
// cycle's elicitation latch).
func (s *Session) pendingSkillCompactionSnapshot() *schema.SkillCompactionOperation {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.skillLifecycle.PendingCompaction == nil {
		return nil
	}
	op := *s.skillLifecycle.PendingCompaction
	op.Selection.Names = slices.Clone(op.Selection.Names)
	return &op
}

// skillCompactionCancelNotice emits the visible retirement notice. It names
// the operation's generation, origin, and discarded selection, and never
// claims no other compaction occurred.
func (s *Session) skillCompactionCancelNotice(op schema.SkillCompactionOperation, reason string) {
	lostSelection := ""
	if op.Selection.State != "absent" {
		lostSelection = fmt.Sprintf("; its reload selection (%s) was discarded", op.Selection.State)
	}
	s.emit(events.WarningData{
		Message: fmt.Sprintf("compaction intent retired (generation %d, origin %s, reason %s)%s — retiring the intent does not undo any compaction that already ran",
			op.Generation, op.Origin, reason, lostSelection),
	})
}

// cancelSkillCompaction retires the pending compaction operation with the
// given generation for the given reason, emits the visible retirement notice,
// and persists the cancellation. Cancelling a missing or generation-mismatched
// operation is a no-op. A failed persistence save is reported (and warned)
// rather than silently dropped, so a restart can reconcile the stale record.
func (s *Session) cancelSkillCompaction(ctx context.Context, generation uint64, reason string) error {
	_ = ctx
	s.mu.Lock()
	cancelled := skillstate.CancelCompaction(&s.skillLifecycle, s.id, generation, reason)
	s.mu.Unlock()
	if cancelled == nil {
		return nil
	}
	s.skillCompactionCancelNotice(*cancelled, reason)
	if err := s.saveMeta(); err != nil {
		s.emit(delivery.WarningDataFromError("persisting compaction cancellation failed", err))
		return err
	}
	return nil
}

// requestSkillCompaction records the compact tool's intent as a generation-
// owned compaction operation, atomically with the note it carries.
//
// An empty note with no instructions and an absent selection is the explicit
// clear: it clears the pinned note without requesting a compaction and
// returns generation 0, cancelling only the pending AUTOMATIC operation the
// cleared note generation was associated with — a forced operation (and its
// round-tail trigger) survives a clear.
//
// Otherwise the request mints the next operation generation, stores the note
// and its owning operation, arms the transient round-tail trigger, and
// persists the transition. A request over an existing FORCED operation, or any
// operation already in delivery, is rejected without mutating note,
// selection, or operation; a request over a pending AUTOMATIC operation
// supersedes it (the replacement retires the automatic acceptance with
// superseded_note). A failed metadata save retires the just-created operation
// (save_failed) together with its round trigger and returns a typed
// *skillCompactionSaveError — an unsaved success is never exposed, and the
// slot is left free so the caller can retry.
func (s *Session) requestSkillCompaction(ctx context.Context, note, instructions string, selection schema.SkillReloadSelection) (uint64, error) {
	clearOnly := note == "" && instructions == "" && selection.State == "absent"
	s.mu.Lock()
	gen, cancelled, err := skillstate.RequestCompaction(&s.skillLifecycle, s.id, s.pinnedNoteGen, clearOnly, instructions, selection)
	if err != nil {
		s.mu.Unlock()
		return 0, err
	}
	s.pinnedNoteText = note
	if clearOnly {
		s.pinnedNoteGen++
	} else {
		s.pinnedNoteGen = s.skillLifecycle.PendingCompaction.NoteGeneration
		// The round-tail trigger is transient; the persisted operation is the
		// durable instruction owner the tail reads.
		s.forceRequested = true
		s.pendingInstructions = instructions
	}
	s.mu.Unlock()
	if cancelled != nil {
		s.skillCompactionCancelNotice(*cancelled, skillstate.CancelSupersededNote)
	}
	if clearOnly {
		// The clear mutates the durable pinned note even when it cancels no
		// operation (the note's operation already retired but a fold has not
		// consumed the note yet): without this save the stale note reappears
		// after a restart.
		if err := s.saveMeta(); err != nil {
			if cancelled != nil {
				return 0, &skillCompactionSaveError{Generation: cancelled.Generation, Reason: skillstate.CancelSaveFailed, Err: err}
			}
			s.emit(delivery.WarningDataFromError("persisting compaction note clear failed", err))
			return 0, fmt.Errorf("persisting compaction note clear failed: %w", err)
		}
		return 0, nil
	}
	if err := s.saveMeta(); err != nil {
		// Retire the operation and its trigger: no dispatch may treat an
		// unsaved intent as durable, and the caller must be able to retry.
		s.mu.Lock()
		s.forceRequested = false
		s.pendingInstructions = ""
		s.mu.Unlock()
		_ = s.cancelSkillCompaction(ctx, gen, skillstate.CancelSaveFailed)
		return gen, &skillCompactionSaveError{Generation: gen, Reason: skillstate.CancelSaveFailed, Err: err}
	}
	return gen, nil
}

// acceptAutomaticSkillCompaction records an elicited compaction response as a
// pending automatic operation, atomically with the note it pinned. The guard
// is the brief's exact rule: the acceptance is rejected (false, nil) when the
// note generation changed since the caller captured it BEFORE the elicitor
// call, or when any operation already owns the cycle. Because a rejected
// acceptance stores nothing, the guard is also the first-wins rule for the
// selection: a later elicitation can never overwrite a concrete selection the
// cycle already owns.
//
// On a failed metadata save the operation is retired (save_failed) and a
// typed *skillCompactionSaveError is returned with accepted=false; the
// elicited note text itself stays pinned in memory, the same best-effort
// pinning a successful elicitation had before this persistence existed.
func (s *Session) acceptAutomaticSkillCompaction(ctx context.Context, capturedNoteGen uint64, note string, selection schema.SkillReloadSelection) (bool, error) {
	s.mu.Lock()
	gen, accepted := skillstate.AcceptAutomatic(&s.skillLifecycle, s.pinnedNoteGen, capturedNoteGen, selection)
	if !accepted {
		s.mu.Unlock()
		return false, nil
	}
	s.pinnedNoteText = note
	s.pinnedNoteGen = s.skillLifecycle.PendingCompaction.NoteGeneration
	s.mu.Unlock()
	if err := s.saveMeta(); err != nil {
		_ = s.cancelSkillCompaction(ctx, gen, skillstate.CancelSaveFailed)
		return false, &skillCompactionSaveError{Generation: gen, Reason: skillstate.CancelSaveFailed, Err: err}
	}
	return true, nil
}

// retireSkillCompactionCancellations retires the terminal cancellation receipts
// and persists the result. A failed save is only warned: the in-memory list is
// already retired, so the persisted snapshot keeps the records only until the
// next successful save (which persists the retired list) or a restart, after
// which the next request retires them again.
func (s *Session) retireSkillCompactionCancellations() {
	s.mu.Lock()
	removed := skillstate.RetireCancellations(&s.skillLifecycle)
	s.mu.Unlock()
	if !removed {
		return
	}
	if err := s.saveMeta(); err != nil {
		s.emit(delivery.WarningDataFromError("retiring compaction cancellation receipts failed", err))
	}
}

// capturableAutomaticCompaction returns a detached copy of the pending
// AUTOMATIC operation the per-request fold may claim — the operation this
// round's elicitation accepted (or an earlier round deferred). It returns nil
// for a forced operation (only its requesting round-tail dispatch captures
// it) and for anything not pending: an unrelated fold must never adopt an
// intent its caller did not capture, and a published operation is
// delivery-only.
func (s *Session) capturableAutomaticCompaction() *schema.SkillCompactionOperation {
	s.mu.Lock()
	defer s.mu.Unlock()
	op := s.skillLifecycle.PendingCompaction
	if op == nil || op.Origin != skillstate.OriginAutomatic || op.Phase != skillstate.PhasePending {
		return nil
	}
	captured := *op
	captured.Selection.Names = slices.Clone(op.Selection.Names)
	return &captured
}

// commitSkillCompactionPublication completes a winning fold's compaction
// handoff after its receipt and markers are durably committed and its events
// flushed — or, when a staged copy write withheld the fold's markers (see
// publishFoldTransaction), after the retract that took them back out, in
// which case the receipt persists in metadata alone: the claimed operation's
// delivery finishes — the cycle's slot
// clears and its reload selection is consumed, so the cycle reopens for a
// fresh intent — the handoff receipt's phase advances to delivered, and
// the metadata save persists the result. A reminder receipt (no operation
// claimed) persists the handoff alone. A failed save is warned, not fatal:
// the durable transcript receipt lets a restart reconcile the stale snapshot
// (the withheld case relies on the snapshot's own R19 completion instead —
// the transcript carries nothing for it to replay).
//
// Losing folds never reach this: they run none of the publication's commits.
func (s *Session) commitSkillCompactionPublication(commit *foldCommit) {
	if commit == nil || commit.receipt == nil {
		return
	}
	s.mu.Lock()
	skillstate.CompletePublication(&s.skillLifecycle, *commit.receipt)
	s.mu.Unlock()
	if err := s.saveMeta(); err != nil {
		s.emit(delivery.WarningDataFromError("persisting the published compaction handoff failed", err))
	}
}

// resumeSkillCompaction restores a persisted compaction operation's runtime
// side effects after a restart. Restart is not cancellation:
//
//   - a pending FORCED operation re-arms the transient round-tail trigger from
//     the operation's own instructions, so the next round tail dispatches the
//     fold the crash interrupted;
//   - a pending AUTOMATIC operation needs no action: its restored record is
//     itself the elicitation latch, and it waits for normal pressure;
//   - a published operation is delivery-only — no re-arm, no cancellation;
//   - missing legacy lifecycle metadata resumes with fresh state and no
//     history backfill.
func (s *Session) resumeSkillCompaction(ctx context.Context) error {
	_ = ctx // resume is pure memory; fold-outcome handling lives in the publication transaction
	s.mu.Lock()
	defer s.mu.Unlock()
	op := s.skillLifecycle.PendingCompaction
	if op == nil || op.Phase != skillstate.PhasePending || op.Origin != skillstate.OriginForced {
		return nil
	}
	s.forceRequested = true
	s.pendingInstructions = op.Instructions
	return nil
}
