package skillstate

import (
	"slices"

	"primeradiant.com/evener/agent/schema"
)

// ledger operates on the lifecycle's pending handoffs in
// delivery order. Live callers hold the session lock; replay owns its snapshot outright.
type ledger []schema.SkillCompactionReceipt

func receipts(lifecycle *schema.SkillLifecycleSnapshot) *ledger {
	return (*ledger)(&lifecycle.PendingHandoffs)
}

// Terminal cancellations have no publication ID and never coalesce.
func (l ledger) index(publicationID string) int {
	if publicationID == "" {
		return -1
	}
	return slices.IndexFunc(l, func(handoff schema.SkillCompactionReceipt) bool {
		return handoff.Operation.PublicationID == publicationID
	})
}

// record keeps one handoff per publication. Replaying a newer receipt for
// that publication updates its original slot without changing delivery order.
func (l *ledger) record(receipt schema.SkillCompactionReceipt) {
	receipt.Operation.Selection.Names = slices.Clone(receipt.Operation.Selection.Names)
	if i := l.index(receipt.Operation.PublicationID); i >= 0 {
		(*l)[i] = receipt
		return
	}
	*l = append(*l, receipt)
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
// RetireCancellations (an empty id in publications names none of them), and
// the cycle's operation slot (PendingCompaction) is never touched, so a
// concurrent newer pending operation is undisturbed. The return reports the
// receipts it took out in ascending position order, so a caller whose
// durability step then fails can put back exactly those, where they were, and
// nothing else.
func (l *ledger) consume(publications map[string]bool) []removedHandoff {
	if len(publications) == 0 || len(*l) == 0 {
		return nil
	}
	kept := (*l)[:0]
	var removed []removedHandoff
	for at, handoff := range *l {
		if id := handoff.Operation.PublicationID; id != "" && publications[id] {
			removed = append(removed, removedHandoff{at: at, receipt: handoff})
			continue
		}
		kept = append(kept, handoff)
	}
	*l = kept
	return removed
}

// restore puts back receipts a consumption removed and whose durability step
// then failed, each at the position it held, disturbing nothing that arrived
// while that step ran. Slice order is delivery order, so a receipt appended
// instead would be delivered after handoffs published later than it. The held
// positions are still valid: while the step ran without the session lock, other goroutines
// could only append (a fold claiming its publication) or update an entry in
// place (coalescing, the delivery flip) — every removal runs on the round
// loop, which is the caller.
func (l *ledger) restore(removed []removedHandoff) {
	for _, handoff := range removed {
		if l.index(handoff.receipt.Operation.PublicationID) >= 0 {
			continue
		}
		at := min(handoff.at, len(*l))
		*l = slices.Insert(*l, at, handoff.receipt)
	}
}

// RetireCancellations removes every terminal cancellation receipt from the
// pending handoffs. A cancellation receipt authorizes nothing — the same save
// that recorded it already cleared the operation slot it retired — and,
// carrying no publication identity, it never coalesces with a later receipt.
// Leaving it pending therefore grows the persisted snapshot (cloned on every
// autosave) and every per-request scan by one per cancellation for the
// session's lifetime. The return reports whether anything was removed.
func RetireCancellations(lifecycle *schema.SkillLifecycleSnapshot) bool {
	l := receipts(lifecycle)
	before := len(*l)
	*l = slices.DeleteFunc(*l, func(handoff schema.SkillCompactionReceipt) bool {
		return handoff.Phase == ReceiptCancelled
	})
	if len(*l) == before {
		return false
	}
	lifecycle.Revision++
	return true
}

// markDelivered advances the coalesced receipt for publicationID to delivered,
// disturbing no other entry.
func (l ledger) markDelivered(publicationID string) {
	if i := l.index(publicationID); i >= 0 {
		l[i].Phase = receiptDelivered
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
func (l ledger) consumedPublications(outcomes []schema.SkillActivationOutcome, inventory map[string]schema.SkillInventoryEntry) map[string]bool {
	seen := make(map[string]bool, len(outcomes))
	for _, outcome := range outcomes {
		seen[outcome.InvocationID] = true
	}
	publications := map[string]bool{}
	for _, handoff := range l {
		if handoff.Operation.PublicationID == "" || handoff.Phase == ReceiptCancelled {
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

// Handoffs returns a detached copy of the pending receipts in delivery order,
// with each receipt carrying its own selection names.
func Handoffs(lifecycle *schema.SkillLifecycleSnapshot) []schema.SkillCompactionReceipt {
	l := lifecycle.PendingHandoffs
	out := make([]schema.SkillCompactionReceipt, len(l))
	for i, handoff := range l {
		handoff.Operation.Selection.Names = slices.Clone(handoff.Operation.Selection.Names)
		out[i] = handoff
	}
	return out
}

// ConsumeReminder retires the handoff whose reminder was just
// admitted (or needed no turn), so neither a retry nor a restart can deliver
// the same inventory notification twice.
func ConsumeReminder(lifecycle *schema.SkillLifecycleSnapshot, publicationID string) {
	if len(receipts(lifecycle).consume(map[string]bool{publicationID: true})) > 0 {
		lifecycle.Revision++
	}
}

// ReloadAdmission keeps only this attempt's changes. A fold can claim a new
// publication while the caller saves the metadata without its session lock.
type ReloadAdmission struct {
	removed []removedHandoff
	added   []schema.SkillDeliveryObligation
}

// AdmitReloads exchanges processed receipts for delivery obligations. A nil
// admission means the caller has nothing to persist.
func AdmitReloads(lifecycle *schema.SkillLifecycleSnapshot, outcomes []schema.SkillActivationOutcome, obligations []schema.SkillDeliveryObligation) *ReloadAdmission {
	ledger := receipts(lifecycle)
	removed := ledger.consume(ledger.consumedPublications(outcomes, lifecycle.Inventory))
	if len(removed) == 0 && len(obligations) == 0 {
		return nil
	}
	AddObligations(lifecycle, obligations)
	return &ReloadAdmission{removed: removed, added: obligations}
}

func (a *ReloadAdmission) Rollback(lifecycle *schema.SkillLifecycleSnapshot) {
	receipts(lifecycle).restore(a.removed)
	RollbackObligations(lifecycle, a.added)
}
