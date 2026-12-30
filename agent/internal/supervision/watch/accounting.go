package watch

import (
	"slices"
	"time"
)

const (
	// The activity timeline is a display aid, not a scheduling input or audit log.
	deliveryTimeCap = 32
	backstopFires   = 60
	backstopWindow  = time.Hour
)

// Accounting belongs to one installed watch, including its outstanding sends.
// Its zero value starts a fresh watch. The live manager serializes access.
type Accounting struct {
	matches       int
	deliveries    int
	deliveryTimes []time.Time

	// Only delivered conditions count toward the hourly backstop. A send
	// counts at settlement, so retries keep the same notice and count.
	recentDeliveries    []time.Time
	lastBackstopNotice  time.Time
	conditionFrames     map[string]struct{}
	backstopNoticeFrame string
	backstopNoticeCount int
}

// Match records a satisfied condition, independent of coalescing or delivery.
func (a *Accounting) Match() { a.matches++ }

func (a *Accounting) Matches() int    { return a.matches }
func (a *Accounting) Deliveries() int { return a.deliveries }

// CountDelivery includes progress ticks and teardown notices. The manager
// marks receiver activity between counting and stamping under the same lock.
func (a *Accounting) CountDelivery() { a.deliveries++ }

func (a *Accounting) StampDelivery(now time.Time) {
	if len(a.deliveryTimes) == deliveryTimeCap {
		copy(a.deliveryTimes, a.deliveryTimes[1:])
		a.deliveryTimes[deliveryTimeCap-1] = now
		return
	}
	a.deliveryTimes = append(a.deliveryTimes, now)
}

// Projection detaches the timeline before the next delivery shifts it in place.
func (a *Accounting) Projection() Accounting {
	return Accounting{matches: a.matches, deliveries: a.deliveries, deliveryTimes: slices.Clone(a.deliveryTimes)}
}

func (a *Accounting) HasDeliveryTime() bool { return len(a.deliveryTimes) != 0 }

// DeliveryTimes formats the timeline oldest first. An empty timeline stays
// nil so it is omitted from watch status.
func (a *Accounting) DeliveryTimes() []string {
	if !a.HasDeliveryTime() {
		return nil
	}
	out := make([]string, 0, len(a.deliveryTimes))
	for _, at := range a.deliveryTimes {
		out = append(out, at.Format(time.RFC3339Nano))
	}
	return out
}

func (a *Accounting) expire(now time.Time) {
	cutoff := now.Add(-backstopWindow)
	stale := 0
	for stale < len(a.recentDeliveries) && !a.recentDeliveries[stale].After(cutoff) {
		stale++
	}
	a.recentDeliveries = slices.Delete(a.recentDeliveries, 0, stale)
}

func (a *Accounting) recordCondition(now time.Time) {
	a.expire(now)
	a.recentDeliveries = append(a.recentDeliveries, now)
}

func (a *Accounting) due(count int, now time.Time) bool {
	return count > backstopFires && (a.lastBackstopNotice.IsZero() || now.Sub(a.lastBackstopNotice) >= backstopWindow)
}

// Notify records a no-send delivery. The notice decision uses the instant
// just before delivery; the rolling window uses the delivery instant.
func (a *Accounting) Notify(decision, delivered time.Time) int {
	a.recordCondition(delivered)
	count := len(a.recentDeliveries)
	if !a.due(count, decision) {
		return 0
	}
	a.lastBackstopNotice = decision
	return count
}

// TrackFrame drops superseded markers before recording a new match. A frame
// may still settle while held by a claim or retry outside the pending set.
func (a *Accounting) TrackFrame(id string, canSettle func(string) bool) {
	if a.conditionFrames == nil {
		a.conditionFrames = make(map[string]struct{})
	}
	a.retainFrames(canSettle)
	a.conditionFrames[id] = struct{}{}
}

func (a *Accounting) DiscardFrame(id string) { delete(a.conditionFrames, id) }

func (a *Accounting) retainFrames(keep func(string) bool) {
	for id := range a.conditionFrames {
		if !keep(id) {
			a.DiscardFrame(id)
		}
	}
}

// FrameNotice reserves the notice for one frame in the batch. Only a new
// candidate samples the manager's clock; retries render the reserved count.
func (a *Accounting) FrameNotice(id string, now func() time.Time) int {
	if a.backstopNoticeFrame != "" {
		if a.backstopNoticeFrame == id {
			return a.backstopNoticeCount
		}
		if _, held := a.conditionFrames[a.backstopNoticeFrame]; held {
			return 0
		}
	}
	if _, condition := a.conditionFrames[id]; !condition {
		return 0
	}
	at := now()
	a.expire(at)
	count := len(a.recentDeliveries) + 1
	if !a.due(count, at) {
		return 0
	}
	a.backstopNoticeFrame, a.backstopNoticeCount = id, count
	return count
}

// SettleFrame counts the delivery, then stamps its notice if it carried one.
// After settlement only markers for still-pending frames remain.
func (a *Accounting) SettleFrame(id string, now func() time.Time, pending func(string) bool) {
	if _, condition := a.conditionFrames[id]; condition {
		a.recordCondition(now())
		if a.backstopNoticeFrame == id {
			a.lastBackstopNotice = now()
			a.backstopNoticeFrame, a.backstopNoticeCount = "", 0
		}
	}
	a.retainFrames(pending)
}
