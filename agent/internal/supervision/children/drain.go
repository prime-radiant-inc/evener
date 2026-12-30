package children

import (
	"sync"
	"time"
)

// Drain tracks one parent's direct children. Overlapping drains share grace
// windows. Entry and exit clear those windows, but abandonment stamps survive
// until the delegate revives and never fence a successor generation.
//
// The mutex is a leaf: take no other lock under it. Callers hold it for the
// Locked queries only. All other operations acquire it themselves.
type Drain struct {
	sync.Mutex
	grace     map[string]graceWindow
	abandoned map[string]abandonment
}

type abandonment struct {
	delegateID string
	generation uint64
}

type graceWindow struct {
	delegateID            string
	generation            uint64
	activityAt            time.Time
	secondWindowStartedAt time.Time
}

// DrainRow describes the current run at the time of a drain pass. ActivityAt
// is the latest admitted productive activity, excluding retries and heartbeats.
type DrainRow struct {
	DelegateID  string
	Generation  uint64
	RunOpen     bool
	StopPending bool
	StopAt      time.Time
	ActivityAt  time.Time
}

// GraceResult tells the caller whether to walk a child's subtree this pass.
type GraceResult uint8

const (
	// GraceWalkChild clears any phase and lets the walk continue into the child.
	GraceWalkChild GraceResult = iota
	// GracePending keeps the child outstanding while its second window runs.
	GracePending
	// GraceRestarted clears the phase after progress and skips this walk.
	GraceRestarted
	// GraceAbandoned lets the caller record abandonment for this generation.
	GraceAbandoned
)

// A finished run has a terminal packet to deliver. For an open run, an
// explicit stop fences new activity, so only time since the request counts.
// Without a stop timestamp, use the terminal drain boundary (if any) or the
// latest productive activity, whichever came later.
func (row DrainRow) firstWindowComplete(now, drainStartedAt time.Time, timeout time.Duration) bool {
	if !row.RunOpen {
		return false
	}
	since := row.StopAt
	if since.IsZero() {
		if drainStartedAt.IsZero() {
			return false
		}
		since = drainStartedAt
		if row.ActivityAt.After(since) {
			since = row.ActivityAt
		}
	}
	return !since.IsZero() && !now.Before(since.Add(timeout))
}

// AdvanceGrace arms window two on the first pass that completes window one.
// Abandonment requires a later pass strictly beyond the second deadline and
// continuous stall by the same delegate generation.
func (d *Drain) AdvanceGrace(childID string, row DrainRow, now, drainStartedAt time.Time, timeout time.Duration, turnEndsProcess bool) GraceResult {
	if (!turnEndsProcess && !row.StopPending) || !row.firstWindowComplete(now, drainStartedAt, timeout) {
		d.ClearGrace(childID)
		return GraceWalkChild
	}
	d.Lock()
	phase, armed := d.graceForRowLocked(childID, row)
	d.Unlock()
	if !armed {
		d.recordGrace(childID, row, now)
		return GracePending
	}
	if row.ActivityAt.After(phase.activityAt) {
		d.ClearGrace(childID)
		return GraceRestarted
	}
	if now.After(phase.secondWindowStartedAt.Add(timeout)) {
		d.ClearGrace(childID)
		return GraceAbandoned
	}
	return GracePending
}

func (d *Drain) recordGrace(childID string, row DrainRow, now time.Time) {
	d.Lock()
	defer d.Unlock()
	if d.grace == nil {
		d.grace = make(map[string]graceWindow)
	}
	d.grace[childID] = graceWindow{
		delegateID: row.DelegateID, generation: row.Generation,
		activityAt: row.ActivityAt, secondWindowStartedAt: now,
	}
}

func (d *Drain) graceForRowLocked(childID string, row DrainRow) (graceWindow, bool) {
	phase, ok := d.grace[childID]
	return phase, ok && phase.delegateID == row.DelegateID && phase.generation == row.Generation
}

// GracePendingLocked reports whether the open run owns an armed second window.
func (d *Drain) GracePendingLocked(childID string, row DrainRow) bool {
	_, armed := d.graceForRowLocked(childID, row)
	return row.RunOpen && armed
}

func (d *Drain) ClearGrace(childID string) {
	d.Lock()
	delete(d.grace, childID)
	d.Unlock()
}

// RestartGraceWindows preserves completed first windows after drain progress.
func (d *Drain) RestartGraceWindows(now time.Time) {
	d.Lock()
	for id, phase := range d.grace {
		phase.secondWindowStartedAt = now
		d.grace[id] = phase
	}
	d.Unlock()
}

func (d *Drain) ClearGraceWindows() {
	d.Lock()
	clear(d.grace)
	d.Unlock()
}

// RecordAbandoned reports whether the caller should announce a new stamp.
func (d *Drain) RecordAbandoned(childID, delegateID string, generation uint64) bool {
	d.Lock()
	if d.abandoned == nil {
		d.abandoned = make(map[string]abandonment)
	}
	previous, already := d.abandoned[childID]
	stamp := abandonment{delegateID: delegateID, generation: generation}
	d.abandoned[childID] = stamp
	d.Unlock()
	return !already || previous != stamp
}

// AbandonedAtGenerationLocked matches only the captured child generation.
func (d *Drain) AbandonedAtGenerationLocked(childID string, generation uint64) bool {
	stamp, exists := d.abandoned[childID]
	return exists && stamp.generation == generation
}

func (d *Drain) AbandonedDelegateID(childID string) string {
	d.Lock()
	defer d.Unlock()
	return d.abandoned[childID].delegateID
}

// ClearAbandonedDelegate restores every child of a revived delegate.
func (d *Drain) ClearAbandonedDelegate(delegateID string) {
	d.Lock()
	for id, stamp := range d.abandoned {
		if stamp.delegateID == delegateID {
			delete(d.abandoned, id)
		}
	}
	d.Unlock()
}
