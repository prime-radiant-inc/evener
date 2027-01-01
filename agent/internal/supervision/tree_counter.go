package supervision

import (
	"sync"
	"sync/atomic"
)

// SlotKind identifies what holds a tree-counter slot: a running delegate job
// turn (spawn/resume) or a drive-down notification turn. The split exists for
// diagnostics: a saturated tree with zero running jobs is visibly drive-held.
type SlotKind int

const (
	SlotKindJob SlotKind = iota
	SlotKindDrive
)

// TreeCounter is a tree-wide running count of active delegate turns. It is
// created once by the root session and handed down through spawnConfig so
// every session in the tree shares the same atomic counter.
//
// The cap is configured per root session. Reserve and Release are called by
// the paths that create or terminate running delegate turns.
type TreeCounter struct {
	n      atomic.Int64
	jobs   atomic.Int64
	drives atomic.Int64
	limit  int64

	// freedMu guards freed, which is closed at the next release so a turn
	// waiting to retake a slot wakes on it instead of polling.
	freedMu sync.Mutex
	freed   chan struct{}
}

// NewTreeCounter returns a TreeCounter with the given cap. Callers pass the
// resolved cap; Session admission owns non-positive config defaults.
func NewTreeCounter(limit int64) *TreeCounter {
	return &TreeCounter{limit: limit}
}

// Reserve atomically increments the counter if below cap, attributing the
// slot to kind. It returns nil when the tree is already at capacity; otherwise
// the returned reservation returns the slot at most once.
func (c *TreeCounter) Reserve(kind SlotKind) *TreeReservation {
	for {
		cur := c.n.Load()
		if cur >= c.limit {
			return nil
		}
		if c.n.CompareAndSwap(cur, cur+1) {
			c.kindCounter(kind).Add(1)
			return &TreeReservation{counter: c, kind: kind}
		}
	}
}

// releaseKind decrements the counter and its per-kind tally, returning a slot
// to the tree budget. Both floors clamp at zero so a stray double release
// cannot drive occupancy negative. The freed channel closes after the counts
// drop, so a waiter that wakes observes the returned slot.
func (c *TreeCounter) releaseKind(kind SlotKind) {
	decClamped(&c.n)
	decClamped(c.kindCounter(kind))
	c.freedMu.Lock()
	if c.freed != nil {
		close(c.freed)
		c.freed = nil
	}
	c.freedMu.Unlock()
}

// NextRelease returns a channel closed at the next release. Read it before a
// reserve attempt, so a release between a refused reserve and the wait is not
// missed.
func (c *TreeCounter) NextRelease() <-chan struct{} {
	c.freedMu.Lock()
	defer c.freedMu.Unlock()
	if c.freed == nil {
		c.freed = make(chan struct{})
	}
	return c.freed
}

func (c *TreeCounter) kindCounter(kind SlotKind) *atomic.Int64 {
	if kind == SlotKindDrive {
		return &c.drives
	}
	return &c.jobs
}

func decClamped(v *atomic.Int64) {
	for {
		cur := v.Load()
		if cur <= 0 {
			return
		}
		if v.CompareAndSwap(cur, cur-1) {
			return
		}
	}
}

// Occupancy reports the current slot usage split by holder kind plus the cap.
// Reads are approximate under concurrent reserve/release; the tuple is
// diagnostic, not authoritative.
func (c *TreeCounter) Occupancy() (total, jobs, drives, limit int64) {
	return c.n.Load(), c.jobs.Load(), c.drives.Load(), c.limit
}

// TreeReservation is a single tree-counter slot held by a running delegate
// turn. Release is once-only so a slot is never returned twice even when
// multiple teardown paths (finalize, abandon, abandon-all) race on the same
// run.
type TreeReservation struct {
	counter  *TreeCounter
	kind     SlotKind
	released atomic.Bool
}

// Release returns the reservation's slot to its counter at most once. A nil
// reservation releases nothing.
func (r *TreeReservation) Release() {
	if r == nil {
		return
	}
	if r.released.CompareAndSwap(false, true) {
		r.counter.releaseKind(r.kind)
	}
}
