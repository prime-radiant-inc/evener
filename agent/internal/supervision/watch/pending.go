package watch

import (
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/provenance"
)

// PendingQueue is a borrowed view of one watch's cursors and pending frames.
// The manager holds its lock while the ledger reads it. No plan retains it.
type PendingQueue struct {
	WatchID string
	Frames  map[jobstore.WatchSendKey]*jobstore.WatchSendState
	Order   []jobstore.WatchSendKey
	Settled map[jobstore.WatchSendKey]uint64
	Limit   int
}

// PendingPlan holds the exact frame to persist and publish. The caller must
// release ReservedDelivery after publication or on any earlier failure.
type PendingPlan struct {
	State            jobstore.WatchSendState
	ReservedDelivery string
	Evictions        []jobstore.Event
}

// PlanPending rejects stale sends and coalesces a replacement without changing
// the published frame. Only roster updates supply a revision, including zero.
func (l *Ledger[C, R]) PlanPending(queue PendingQueue, state jobstore.WatchSendState, rosterRevision *uint64, now time.Time) (PendingPlan, bool) {
	if settled, ok := queue.Settled[state.Key]; ok && state.UpdateSeq <= settled {
		return PendingPlan{}, false
	}
	var plan PendingPlan
	projected := len(queue.Frames)
	if existing := queue.Frames[state.Key]; existing != nil {
		if state.UpdateSeq < existing.UpdateSeq {
			return PendingPlan{}, false
		}
		if rosterRevision != nil {
			state.Frame, state.TriggerReason = MergeRosterFrames(existing.Frame, state.Frame, *rosterRevision)
		}
		state.CoalescedCount = existing.CoalescedCount + 1
		state.CreatedAt = existing.CreatedAt

		// Dead fires consume bounded ancestry and can evict delivered priors.
		// Claim the predecessor across the journal write and refold so no drain
		// delivers it after we prune it. Keep the published copy intact in case
		// persistence fails. A receipt alone is not evidence of delivery.
		prior := existing.Provenance
		id := existing.DeliveryID
		if id != "" && !l.Delivered(id) && !l.Transcribed(id) && !l.Held(id) && l.Claim(id) {
			plan.ReservedDelivery = id
			prior = provenance.Clone(prior)
			provenance.DropSupersededDelivery(prior, id)
		}
		// Disjoint delivered priors can cross the runaway threshold together,
		// even across generations of the same watch.
		state.Provenance = provenance.Union(prior, state.Provenance)
		depth := provenance.SelfInfluenceDepth(state.Provenance, queue.WatchID, "", l.Delivered)
		state.SelfInfluenceDepth = max(state.SelfInfluenceDepth, depth)
	} else {
		projected++
	}
	if state.CreatedAt.IsZero() {
		state.CreatedAt = now
	}
	state.UpdatedAt = now
	plan.State = state
	for _, key := range queue.Order {
		if projected <= queue.Limit {
			break
		}
		if evicted := queue.Frames[key]; evicted != nil {
			terminal := *evicted
			terminal.DiagnosticReason = "pending cap exceeded"
			plan.Evictions = append(plan.Evictions, jobstore.Event{
				Kind: jobstore.EventWatchSendEvicted, TS: now, WatchSend: &terminal,
			})
			projected--
		}
	}
	return plan, true
}

// Events is one journal group, in fold order. The evictions also name the
// runtime slots to retire after the append succeeds.
func (p PendingPlan) Events(teardown []jobstore.Event) []jobstore.Event {
	state := p.State
	group := make([]jobstore.Event, 0, 1+len(teardown)+len(p.Evictions))
	group = append(group, jobstore.Event{Kind: jobstore.EventWatchSendPending, TS: state.UpdatedAt, WatchSend: &state})
	group = append(group, teardown...)
	return append(group, p.Evictions...)
}
