package agent

import (
	"context"
	"fmt"
	"slices"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
)

// Origins and phases of a schema.SkillCompactionOperation.
const (
	skillCompactionOriginForced    = "forced"    // the compact_context tool
	skillCompactionOriginAutomatic = "automatic" // note-elicitation acceptance
	skillCompactionPhasePending    = "pending"
	skillCompactionPhasePublished  = "published"
)

// Cancellation reasons accepted by cancelSkillCompaction.
const (
	// skillCompactionCancelSupersededNote retires the pending automatic
	// operation associated with a note an explicit clear or replacement
	// retired. Clearing or replacing a note never cancels a forced operation.
	skillCompactionCancelSupersededNote = "superseded_note"
	// skillCompactionCancelForcedNotPublished retires a forced operation whose
	// owning fold never published — issued only by the fold driver's retry
	// exhaustion, on exactly the generation its requesting caller captured.
	skillCompactionCancelForcedNotPublished = "forced_not_published"
	// skillCompactionCancelSaveFailed retires an accepted operation whose
	// metadata save failed, so no later autosave can expose an unsaved
	// success and no dispatch treats the intent as durable.
	skillCompactionCancelSaveFailed = "save_failed"
)

// Phases of a schema.SkillCompactionReceipt.
const (
	// skillCompactionReceiptPublished marks a receipt whose winning fold
	// publication claimed its operation and committed the receipt to the
	// durable transcript.
	skillCompactionReceiptPublished = "published"
	// skillCompactionReceiptDelivered marks a completed handoff: the claimed
	// operation left the cycle's slot and its reload selection was consumed.
	skillCompactionReceiptDelivered = "delivered"
	// skillCompactionReceiptCancelled marks a terminal cancellation recorded
	// before any publication claimed the operation.
	skillCompactionReceiptCancelled = "cancelled"
)

// skillCompactionReminderNoOperation is the reason a real compaction's receipt
// carries when no operation was captured by its fold: the publication adopted
// no operation and no reload selection.
const skillCompactionReminderNoOperation = "no_captured_operation"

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

// cancelSkillCompactionLocked retires the pending operation with the given
// generation, together with the reload-selection slot that operation owned,
// and records the terminal cancellation as a typed receipt in the same
// lifecycle snapshot. A missing or generation-mismatched slot is left
// untouched. Callers hold s.mu; the returned copy is detached, nil when
// nothing was cancelled.
func (s *Session) cancelSkillCompactionLocked(generation uint64, reason string) *schema.SkillCompactionOperation {
	op := s.skillLifecycle.PendingCompaction
	if op == nil || op.Generation != generation {
		return nil
	}
	s.skillLifecycle.PendingCompaction = nil
	s.skillLifecycle.Revision++
	cancelled := *op
	cancelled.Selection.Names = slices.Clone(op.Selection.Names)
	s.skillReceipts.record(schema.SkillCompactionReceipt{
		Revision:  s.skillLifecycle.Revision,
		SessionID: s.id,
		Operation: cancelled,
		Phase:     skillCompactionReceiptCancelled,
		Reason:    reason,
	})
	return &cancelled
}

// cancelSkillCompaction retires the pending compaction operation with the
// given generation for the given reason, emits the visible retirement notice,
// and persists the cancellation. Cancelling a missing or generation-mismatched
// operation is a no-op. A failed persistence save is reported (and warned)
// rather than silently dropped, so a restart can reconcile the stale record.
func (s *Session) cancelSkillCompaction(ctx context.Context, generation uint64, reason string) error {
	_ = ctx
	s.mu.Lock()
	cancelled := s.cancelSkillCompactionLocked(generation, reason)
	s.mu.Unlock()
	if cancelled == nil {
		return nil
	}
	s.skillCompactionCancelNotice(*cancelled, reason)
	if err := s.saveMeta(); err != nil {
		s.emit(warningDataFromError("persisting compaction cancellation failed", err))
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
	existing := s.skillLifecycle.PendingCompaction
	if existing != nil && !clearOnly {
		switch {
		case existing.Phase == skillCompactionPhasePublished:
			// Delivery owns the slot until it completes; a new intent must wait.
			s.mu.Unlock()
			return 0, fmt.Errorf("compaction operation %d (%s) is still being delivered", existing.Generation, existing.Origin)
		case existing.Origin == skillCompactionOriginForced:
			// Distinct intents are never silently clobbered; nothing is mutated.
			s.mu.Unlock()
			return 0, fmt.Errorf("a forced compaction operation is already pending (generation %d)", existing.Generation)
		}
		// A pending automatic operation is superseded by this explicit request.
	}
	if clearOnly {
		s.pinnedNoteText = ""
		s.pinnedNoteGen++
		var cancelled *schema.SkillCompactionOperation
		if existing != nil && existing.Origin == skillCompactionOriginAutomatic && existing.Phase == skillCompactionPhasePending {
			// Clearing a note cancels only its associated automatic operation.
			cancelled = s.cancelSkillCompactionLocked(existing.Generation, skillCompactionCancelSupersededNote)
		}
		s.mu.Unlock()
		if cancelled != nil {
			s.skillCompactionCancelNotice(*cancelled, skillCompactionCancelSupersededNote)
		}
		// The clear mutates the durable pinned note even when it cancels no
		// operation (the note's operation already retired but a fold has not
		// consumed the note yet): without this save the stale note reappears
		// after a restart.
		if err := s.saveMeta(); err != nil {
			if cancelled != nil {
				return 0, &skillCompactionSaveError{Generation: cancelled.Generation, Reason: skillCompactionCancelSaveFailed, Err: err}
			}
			s.emit(warningDataFromError("persisting compaction note clear failed", err))
			return 0, fmt.Errorf("persisting compaction note clear failed: %w", err)
		}
		return 0, nil
	}
	gen := s.skillLifecycle.NextOperationGen + 1
	s.skillLifecycle.NextOperationGen = gen
	var superseded *schema.SkillCompactionOperation
	if existing != nil {
		// The replacing note supersedes the pending automatic acceptance.
		superseded = s.cancelSkillCompactionLocked(existing.Generation, skillCompactionCancelSupersededNote)
	}
	s.pinnedNoteText = note
	s.pinnedNoteGen++
	op := &schema.SkillCompactionOperation{
		Generation:     gen,
		Origin:         skillCompactionOriginForced,
		Instructions:   instructions,
		NoteGeneration: s.pinnedNoteGen,
		Selection:      schema.SkillReloadSelection{State: selection.State, Names: slices.Clone(selection.Names), ErrorCode: selection.ErrorCode},
		Phase:          skillCompactionPhasePending,
	}
	s.skillLifecycle.PendingCompaction = op
	s.skillLifecycle.Revision++
	// The round-tail trigger is transient; the persisted operation is the
	// durable instruction owner the tail reads.
	s.forceRequested = true
	s.pendingInstructions = instructions
	s.mu.Unlock()
	if superseded != nil {
		s.skillCompactionCancelNotice(*superseded, skillCompactionCancelSupersededNote)
	}
	if err := s.saveMeta(); err != nil {
		// Retire the operation and its trigger: no dispatch may treat an
		// unsaved intent as durable, and the caller must be able to retry.
		s.mu.Lock()
		s.forceRequested = false
		s.pendingInstructions = ""
		s.mu.Unlock()
		_ = s.cancelSkillCompaction(ctx, gen, skillCompactionCancelSaveFailed)
		return gen, &skillCompactionSaveError{Generation: gen, Reason: skillCompactionCancelSaveFailed, Err: err}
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
	if s.pinnedNoteGen != capturedNoteGen || s.skillLifecycle.PendingCompaction != nil {
		s.mu.Unlock()
		return false, nil
	}
	gen := s.skillLifecycle.NextOperationGen + 1
	s.skillLifecycle.NextOperationGen = gen
	s.pinnedNoteText = note
	s.pinnedNoteGen++
	op := &schema.SkillCompactionOperation{
		Generation:     gen,
		Origin:         skillCompactionOriginAutomatic,
		NoteGeneration: s.pinnedNoteGen,
		Selection:      schema.SkillReloadSelection{State: selection.State, Names: slices.Clone(selection.Names), ErrorCode: selection.ErrorCode},
		Phase:          skillCompactionPhasePending,
	}
	s.skillLifecycle.PendingCompaction = op
	s.skillLifecycle.Revision++
	s.mu.Unlock()
	if err := s.saveMeta(); err != nil {
		_ = s.cancelSkillCompaction(ctx, gen, skillCompactionCancelSaveFailed)
		return false, &skillCompactionSaveError{Generation: gen, Reason: skillCompactionCancelSaveFailed, Err: err}
	}
	return true, nil
}

// skillReloadReceiptLedger is the ordered ledger of pending compaction handoff
// receipts: slice order is delivery order. A publication's checkpoint and
// summary phases coalesce in place by publication identity with the newer
// receipt winning; identity-less terminal cancellation receipts never
// coalesce, so each retired generation keeps its own record. The ledger holds
// no lock: Session guards it with s.mu and owns its persistence and save
// transaction.
type skillReloadReceiptLedger struct {
	pending []schema.SkillCompactionReceipt
}

// index locates the pending handoff for publicationID, or -1. Each publication
// keeps exactly one handoff, and the newer receipt for it always wins: a later
// record replaces the entry, and a restore of an older receipt yields to the
// entry already there. Receipts without a publication identity (terminal
// cancellations) never coalesce — each retired generation keeps its own
// record — so an empty id matches nothing.
func (l *skillReloadReceiptLedger) index(publicationID string) int {
	if publicationID == "" {
		return -1
	}
	return slices.IndexFunc(l.pending, func(handoff schema.SkillCompactionReceipt) bool {
		return handoff.Operation.PublicationID == publicationID
	})
}

// record appends receipt to the ledger, coalescing by publication identity
// rather than list position: a later receipt for the same winning publication
// (the summary phase following its checkpoint phase, say) replaces that
// publication's earlier entry in place.
func (l *skillReloadReceiptLedger) record(receipt schema.SkillCompactionReceipt) {
	receipt.Operation.Selection.Names = slices.Clone(receipt.Operation.Selection.Names)
	if i := l.index(receipt.Operation.PublicationID); i >= 0 {
		l.pending[i] = receipt
		return
	}
	l.pending = append(l.pending, receipt)
}

// removedHandoff is a pending handoff a consumption took out, with the
// position it held, so a consumption whose durability step fails can put it
// back where it was.
type removedHandoff struct {
	at      int
	receipt schema.SkillCompactionReceipt
}

// consume removes the pending handoff receipts identified by publication
// identity — the consumption that prevents repeat delivery after a handoff's
// reload or reminder was durably admitted. Only the named publications are
// removed: identity-less terminal cancellations are retired separately by
// retireCancellations (an empty id in publications names none of them), and
// the cycle's operation slot (PendingCompaction) is never touched, so a
// concurrent newer pending operation is undisturbed. The return reports the
// receipts it took out in ascending position order, so a caller whose
// durability step then fails can put back exactly those, where they were, and
// nothing else.
func (l *skillReloadReceiptLedger) consume(publications map[string]bool) []removedHandoff {
	if len(publications) == 0 || len(l.pending) == 0 {
		return nil
	}
	kept := l.pending[:0]
	var removed []removedHandoff
	for at, handoff := range l.pending {
		if id := handoff.Operation.PublicationID; id != "" && publications[id] {
			removed = append(removed, removedHandoff{at: at, receipt: handoff})
			continue
		}
		kept = append(kept, handoff)
	}
	l.pending = kept
	return removed
}

// restore puts back receipts a consumption removed and whose durability step
// then failed, each at the position it held, disturbing nothing that arrived
// while that step ran. Slice order is delivery order, so a receipt appended
// instead would be delivered after handoffs published later than it. The held
// positions are still valid: while the step ran without s.mu, other goroutines
// could only append (a fold claiming its publication) or update an entry in
// place (coalescing, the delivery flip) — every removal runs on the round
// loop, which is the caller.
func (l *skillReloadReceiptLedger) restore(removed []removedHandoff) {
	for _, handoff := range removed {
		if l.index(handoff.receipt.Operation.PublicationID) >= 0 {
			continue
		}
		at := min(handoff.at, len(l.pending))
		l.pending = slices.Insert(l.pending, at, handoff.receipt)
	}
}

// retireCancellations removes every terminal cancellation receipt from the
// pending handoffs. A cancellation receipt authorizes nothing — the same save
// that recorded it already cleared the operation slot it retired — and,
// carrying no publication identity, it never coalesces with a later receipt.
// Leaving it pending therefore grows the persisted snapshot (cloned on every
// autosave) and every per-request scan by one per cancellation for the
// session's lifetime. The return reports whether anything was removed.
func (l *skillReloadReceiptLedger) retireCancellations() bool {
	if len(l.pending) == 0 {
		return false
	}
	kept := l.pending[:0]
	removed := false
	for _, handoff := range l.pending {
		if handoff.Phase == skillCompactionReceiptCancelled {
			removed = true
			continue
		}
		kept = append(kept, handoff)
	}
	l.pending = kept
	return removed
}

// markDelivered advances the coalesced receipt for publicationID to delivered,
// disturbing no other entry.
func (l *skillReloadReceiptLedger) markDelivered(publicationID string) {
	if i := l.index(publicationID); i >= 0 {
		l.pending[i].Phase = skillCompactionReceiptDelivered
	}
}

// consumedPublications derives the publication identities whose
// valid-selection receipts a preparation fully processed: every selected name
// either has no ordinary record (a preload-only no-op) or produced a typed
// outcome under the publication's invocation identity — including the typed
// invalid_metadata outcome a legacy record with no complete identity now
// produces. A name with no outcome at all would leave the receipt pending for
// a later round. Receipts that appeared after the preparation snapshot stay
// for the next round, and absent/invalid receipts were already consumed with
// their reminders.
func (l *skillReloadReceiptLedger) consumedPublications(outcomes []schema.SkillActivationOutcome, inventory map[string]schema.SkillInventoryEntry) map[string]bool {
	seen := make(map[string]bool, len(outcomes))
	for _, outcome := range outcomes {
		seen[outcome.InvocationID] = true
	}
	publications := map[string]bool{}
	for _, handoff := range l.pending {
		if handoff.Operation.PublicationID == "" || handoff.Phase == skillCompactionReceiptCancelled {
			continue
		}
		if handoff.Operation.Selection.State != "valid" {
			continue // reminder receipts were consumed with their recorded notification
		}
		consumed := true
		for _, name := range handoff.Operation.Selection.Names {
			if inventory[name].Ordinary == nil {
				continue // preload-only names are no-ops
			}
			if !seen[handoff.Operation.PublicationID+":"+name] {
				consumed = false
				break
			}
		}
		if consumed {
			publications[handoff.Operation.PublicationID] = true
		}
	}
	return publications
}

// snapshot returns a detached copy of the pending receipts in delivery order,
// with each receipt carrying its own selection names.
func (l *skillReloadReceiptLedger) snapshot() []schema.SkillCompactionReceipt {
	out := make([]schema.SkillCompactionReceipt, len(l.pending))
	for i, handoff := range l.pending {
		handoff.Operation.Selection.Names = slices.Clone(handoff.Operation.Selection.Names)
		out[i] = handoff
	}
	return out
}

// reset replaces the pending receipts with a persisted snapshot's already
// detached receipts and takes ownership of the slice and each receipt's
// selection names. Callers must pass receipts no other owner will mutate.
func (l *skillReloadReceiptLedger) reset(receipts []schema.SkillCompactionReceipt) {
	l.pending = receipts
}

// skillLifecycleSnapshotLocked returns the persisted lifecycle view with the
// receipt ledger's pending handoffs materialized into it. Callers hold s.mu.
func (s *Session) skillLifecycleSnapshotLocked() schema.SkillLifecycleSnapshot {
	snapshot := s.skillLifecycle.Clone()
	snapshot.PendingHandoffs = s.skillReceipts.snapshot()
	return snapshot
}

// retireSkillCompactionCancellations retires the terminal cancellation receipts
// and persists the result. A failed save is only warned: the in-memory list is
// already retired, so the persisted snapshot keeps the records only until the
// next successful save (which persists the retired list) or a restart, after
// which the next request retires them again.
func (s *Session) retireSkillCompactionCancellations() {
	s.mu.Lock()
	removed := s.skillReceipts.retireCancellations()
	if removed {
		s.skillLifecycle.Revision++
	}
	s.mu.Unlock()
	if !removed {
		return
	}
	if err := s.saveMeta(); err != nil {
		s.emit(warningDataFromError("retiring compaction cancellation receipts failed", err))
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
	if op == nil || op.Origin != skillCompactionOriginAutomatic || op.Phase != skillCompactionPhasePending {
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
	receipt := *commit.receipt
	s.mu.Lock()
	if receipt.Phase == skillCompactionReceiptPublished && receipt.Operation.Generation != 0 {
		if op := s.skillLifecycle.PendingCompaction; op != nil && op.Phase == skillCompactionPhasePublished &&
			op.Generation == receipt.Operation.Generation {
			// The winning publication carried the handoff itself — the note
			// steering in the fold result and the receipt on its checkpoint or
			// summary turn — so the delivery completes here and the cycle's
			// slot reopens.
			s.skillLifecycle.PendingCompaction = nil
			receipt.Phase = skillCompactionReceiptDelivered
			s.skillReceipts.markDelivered(receipt.Operation.PublicationID)
		}
	}
	s.mu.Unlock()
	if err := s.saveMeta(); err != nil {
		s.emit(warningDataFromError("persisting the published compaction handoff failed", err))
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
	if op == nil || op.Phase != skillCompactionPhasePending || op.Origin != skillCompactionOriginForced {
		return nil
	}
	s.forceRequested = true
	s.pendingInstructions = op.Instructions
	return nil
}
