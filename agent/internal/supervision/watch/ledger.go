// Package watch owns watch requests, event decisions and presentation.
// Its process-local ledger tracks watch-send delivery: which
// deliveries an executor holds a claim on, which a newer frame superseded,
// which the receiver already took or transcribed, which delivered markers are
// still owed a settlement retry, and the delegate receipts that fence each
// stable frame's receiver until the frame settles.
//
// The ledger keeps facts and decides transitions only. It takes no lock of its
// own: the owning job manager serializes every call under its lock, and runs
// the effects a transition hands back (completing a receipt with the delegate
// controller, waking the drain, counting a delivery, writing the delivered
// record) outside that lock.
package watch

import (
	"slices"

	"primeradiant.com/evener/agent/internal/jobstore"
)

// Settlement is a stable watch frame the receiver took whose delivered record
// is still owed: the frame's durable state, the watch config it belongs to,
// and whether its attention still needs arming before it is acknowledged.
type Settlement[C any] struct {
	Config C
	State  jobstore.WatchSendState
	// Unarmed marks a frame whose attention arm failed: the retry arms it
	// before acknowledging it.
	Unarmed bool
}

// Ledger is the watch-send delivery ledger. C is the owner's watch config
// and R its delegate receipt handle; the ledger stores both without reading
// them, and R's zero value means no receipt. The zero value is ready for use.
type Ledger[C, R any] struct {
	// receipts holds the delegate receipt of each stable frame from its
	// enqueue until the frame is delivered, dropped or retired.
	receipts map[string]R
	// delivering holds the delivery IDs an executor holds a process-local
	// claim on. The executor claims the id before touching the store and
	// releases it on every exit, so two executors (the ancestor drain and the
	// child turn-boundary flush) cannot both deliver one send and race a
	// re-appended pending behind its own Delivered marker.
	delivering map[string]struct{}
	// superseded holds the claimed delivery IDs a coalesced frame replaced
	// mid-delivery. A mark lives until its claim is released.
	superseded map[string]struct{}
	// delivered holds the delivery IDs that settled delivered; it is the
	// oracle the runaway fuse consults so a coalesced-away predecessor cannot
	// count as delivered.
	delivered map[string]struct{}
	// transcribed holds, per caller-frame delivery ID already in the
	// receiver's transcript, the count of its failed settle retries.
	transcribed map[string]int
	// unsettled holds the stable frames the receiver took whose
	// acknowledgement failed, until the frame settles or its receipt is
	// released.
	unsettled map[string]Settlement[C]
	// retries holds the settlements owed after the receiver's attention is
	// durable but the delivered record failed to append. They are process-only:
	// the watch journal and receiver transcript remain the durable
	// authorities, and a restart reconstructs the handoff from their history.
	retries map[string]Settlement[C]
	// retrying reports whether an executor holds the retry batch. Other
	// executors must wait for that batch before visiting current cursors, so
	// one source acknowledgement is charged once.
	retrying bool
}

// Claim takes process-local ownership of a delivery ID and reports whether
// this caller owns it. An empty ID is owned by everyone.
func (l *Ledger[C, R]) Claim(deliveryID string) bool {
	if deliveryID == "" {
		return true
	}
	if _, held := l.delivering[deliveryID]; held {
		return false
	}
	if l.delivering == nil {
		l.delivering = make(map[string]struct{})
	}
	l.delivering[deliveryID] = struct{}{}
	return true
}

// Claimed reports whether an executor holds deliveryID.
func (l *Ledger[C, R]) Claimed(deliveryID string) bool {
	_, claimed := l.delivering[deliveryID]
	return claimed
}

// ReleaseClaim hands a superseded frame to the settlement retry. The caller
// kicks a new retry or releases a receipt no retry needs after unlocking.
func (l *Ledger[C, R]) ReleaseClaim(deliveryID string) (kickRetry, releaseReceipt bool) {
	delete(l.delivering, deliveryID)
	_, superseded := l.superseded[deliveryID]
	delete(l.superseded, deliveryID)
	if !superseded {
		return false, false
	}
	kickRetry = l.HandUnsettledToRetry(deliveryID)
	return kickRetry, !l.HasRetry(deliveryID)
}

// ReplacePending retires the predecessor when a coalesced frame is published.
// A claim or a settlement retry keeps the receipt. Otherwise the caller can
// release it after unlocking and must count a transcribed frame now: the
// receiver already has it and its stale token can no longer settle it.
func (l *Ledger[C, R]) ReplacePending(deliveryID string) (countDelivery, releaseReceipt bool) {
	if l.Claimed(deliveryID) {
		if l.superseded == nil {
			l.superseded = make(map[string]struct{})
		}
		l.superseded[deliveryID] = struct{}{}
		return false, false
	}
	if l.HandUnsettledToRetry(deliveryID) {
		return false, false
	}
	if l.Transcribed(deliveryID) {
		l.MarkDelivered(deliveryID)
		return true, true
	}
	return false, true
}

// SupersededClaim reports whether a coalesced frame replaced the claimed
// deliveryID.
func (l *Ledger[C, R]) SupersededClaim(deliveryID string) bool {
	_, superseded := l.superseded[deliveryID]
	return superseded
}

// Held reports whether anything can still settle deliveryID: a delivery
// claim, an unsettled frame the receiver took, or a settlement retry. An
// enqueue receipt is deliberately not a hold: every stable frame holds one
// before anything delivers it, so it is no evidence the frame will settle.
func (l *Ledger[C, R]) Held(deliveryID string) bool {
	if _, delivering := l.delivering[deliveryID]; delivering {
		return true
	}
	if _, unsettled := l.unsettled[deliveryID]; unsettled {
		return true
	}
	_, retrying := l.retries[deliveryID]
	return retrying
}

// MarkDelivered records that deliveryID settled delivered and forgets its
// transcription, since only the delivered record was outstanding. An empty ID
// marks nothing.
func (l *Ledger[C, R]) MarkDelivered(deliveryID string) {
	if deliveryID == "" {
		return
	}
	if l.delivered == nil {
		l.delivered = make(map[string]struct{})
	}
	l.delivered[deliveryID] = struct{}{}
	delete(l.transcribed, deliveryID)
}

// Delivered reports whether deliveryID settled delivered.
func (l *Ledger[C, R]) Delivered(deliveryID string) bool {
	_, delivered := l.delivered[deliveryID]
	return delivered
}

// NoteTranscribed records that the caller frame deliveryID reached the
// receiver's transcript, so a settle that fails afterwards is retried without
// rendering the frame again. Repeating the note keeps the retry count.
func (l *Ledger[C, R]) NoteTranscribed(deliveryID string) {
	if deliveryID == "" {
		return
	}
	if l.transcribed == nil {
		l.transcribed = make(map[string]int)
	}
	if _, ok := l.transcribed[deliveryID]; !ok {
		l.transcribed[deliveryID] = 0
	}
}

// Transcribed reports whether the caller frame deliveryID is already in the
// receiver's transcript with its delivered record outstanding.
func (l *Ledger[C, R]) Transcribed(deliveryID string) bool {
	_, ok := l.transcribed[deliveryID]
	return ok
}

// NoteTranscribedSettleFailure counts a failed settle of transcribed
// deliveryID and returns the failure count so the caller can bound its
// retries.
func (l *Ledger[C, R]) NoteTranscribedSettleFailure(deliveryID string) int {
	if l.transcribed == nil {
		l.transcribed = make(map[string]int)
	}
	l.transcribed[deliveryID]++
	return l.transcribed[deliveryID]
}

// RememberReceipt holds the receipt of the stable frame deliveryID.
func (l *Ledger[C, R]) RememberReceipt(deliveryID string, receipt R) {
	if l.receipts == nil {
		l.receipts = make(map[string]R)
	}
	l.receipts[deliveryID] = receipt
}

// Receipt returns the receipt held for deliveryID, or R's zero value.
func (l *Ledger[C, R]) Receipt(deliveryID string) R {
	return l.receipts[deliveryID]
}

// HasReceipts reports whether any stable frame still holds a receipt.
func (l *Ledger[C, R]) HasReceipts() bool {
	return len(l.receipts) != 0
}

// ReleaseReceipt forgets the receipt of deliveryID, which is settled, dropped
// or retired, and the unsettled note that no longer needs a retry. It returns
// the released receipt for the caller to complete, or R's zero value.
func (l *Ledger[C, R]) ReleaseReceipt(deliveryID string) R {
	receipt := l.receipts[deliveryID]
	delete(l.receipts, deliveryID)
	delete(l.unsettled, deliveryID)
	return receipt
}

// NoteUnsettled records that the receiver took the stable frame but its
// acknowledgement failed. A frame whose receipt is gone was retired meanwhile,
// so nothing would ever clear its note.
func (l *Ledger[C, R]) NoteUnsettled(settlement Settlement[C]) {
	if _, held := l.receipts[settlement.State.DeliveryID]; !held {
		return
	}
	if l.unsettled == nil {
		l.unsettled = make(map[string]Settlement[C])
	}
	l.unsettled[settlement.State.DeliveryID] = settlement
}

// Unsettled reports whether the receiver took deliveryID and its
// acknowledgement is outstanding.
func (l *Ledger[C, R]) Unsettled(deliveryID string) bool {
	_, unsettled := l.unsettled[deliveryID]
	return unsettled
}

// HandUnsettledToRetry moves an unsettled frame to the settlement retry,
// which keeps its receipt until it acknowledges, and reports whether
// deliveryID had an unsettled note.
func (l *Ledger[C, R]) HandUnsettledToRetry(deliveryID string) bool {
	unsettled, accepted := l.unsettled[deliveryID]
	if !accepted {
		return false
	}
	delete(l.unsettled, deliveryID)
	l.RememberRetry(unsettled)
	return true
}

// RememberRetry queues a settlement for the settlement retry pass.
func (l *Ledger[C, R]) RememberRetry(settlement Settlement[C]) {
	if l.retries == nil {
		l.retries = make(map[string]Settlement[C])
	}
	l.retries[settlement.State.DeliveryID] = settlement
}

// ForgetRetry drops the retry for a settlement that has since settled; a
// retry for another update sequence of the same delivery is left alone.
func (l *Ledger[C, R]) ForgetRetry(state jobstore.WatchSendState) {
	retry, ok := l.retries[state.DeliveryID]
	if ok && retry.State.UpdateSeq == state.UpdateSeq {
		delete(l.retries, state.DeliveryID)
	}
}

// HasRetry reports whether a settlement retry is queued for deliveryID.
func (l *Ledger[C, R]) HasRetry(deliveryID string) bool {
	_, retrying := l.retries[deliveryID]
	return retrying
}

// ClaimRetries gives the caller exclusive ownership of the settlement retry
// batch, ordered so the oldest frame settles first, and reports whether the
// caller owns it. A caller that does not own the batch must wait for the one
// that does before visiting current cursors, so a source acknowledgement is
// charged once.
func (l *Ledger[C, R]) ClaimRetries() (batch []Settlement[C], owned bool) {
	if l.retrying {
		return nil, false
	}
	batch = l.retryBatch()
	if len(batch) != 0 {
		l.retrying = true
	}
	return batch, true
}

// NextRetryBatch returns the retries queued since the last batch and reports
// whether the owned batch has more to settle. An empty retry set ends the
// batch and releases its ownership.
func (l *Ledger[C, R]) NextRetryBatch() (batch []Settlement[C], more bool) {
	if len(l.retries) == 0 {
		l.retrying = false
		return nil, false
	}
	return l.retryBatch(), true
}

// FinishRetry releases ownership of the settlement retry batch.
func (l *Ledger[C, R]) FinishRetry() {
	l.retrying = false
}

// HasPendingRetries reports whether a settlement retry is queued or a retry
// batch is owned.
func (l *Ledger[C, R]) HasPendingRetries() bool {
	return len(l.retries) != 0 || l.retrying
}

func (l *Ledger[C, R]) retryBatch() []Settlement[C] {
	batch := make([]Settlement[C], 0, len(l.retries))
	for _, settlement := range l.retries {
		batch = append(batch, settlement)
	}
	slices.SortFunc(batch, func(a, b Settlement[C]) int {
		return CompareState(&a.State, &b.State)
	})
	return batch
}
