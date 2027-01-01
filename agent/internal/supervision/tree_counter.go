package supervision

import (
	"sync"
	"sync/atomic"
)

// TreeCounter owns a tree-wide resident reservation count for drive-down
// notification turns, its release wake signal, and its occupancy. The root
// session creates it and hands it down through spawnConfig so every session
// in the tree shares the same atomic counter. The delegate controller owns
// job-turn admission and attention-drive admission separately.
type TreeCounter struct {
	n     atomic.Int64
	limit int64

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

// Reserve atomically increments the counter if below cap. It returns nil when
// the tree is already at capacity; otherwise the returned reservation returns
// the slot at most once.
func (c *TreeCounter) Reserve() *TreeReservation {
	for {
		cur := c.n.Load()
		if cur >= c.limit {
			return nil
		}
		if c.n.CompareAndSwap(cur, cur+1) {
			return &TreeReservation{counter: c}
		}
	}
}

// release decrements the counter, returning a slot to the tree budget. The
// floor clamps at zero so a stray double release cannot drive occupancy
// negative. The freed channel closes after the count drops, so a waiter that
// wakes observes the returned slot.
func (c *TreeCounter) release() {
	decClamped(&c.n)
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

// Occupancy reports the current resident count plus the cap. Reads are
// approximate under concurrent reserve/release; the tuple is diagnostic, not
// authoritative.
func (c *TreeCounter) Occupancy() (inUse, limit int64) {
	return c.n.Load(), c.limit
}

// TreeReservation is a single resident drive-turn reservation. Release is
// once-only so a slot is never returned twice even when multiple teardown
// paths (finalize, abandon, abandon-all) race on the same run.
type TreeReservation struct {
	counter  *TreeCounter
	released atomic.Bool
}

// Release returns the reservation's slot to its counter at most once. A nil
// reservation releases nothing.
func (r *TreeReservation) Release() {
	if r == nil {
		return
	}
	if r.released.CompareAndSwap(false, true) {
		r.counter.release()
	}
}
