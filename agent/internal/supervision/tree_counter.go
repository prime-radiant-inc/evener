package supervision

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
)

// DefaultMaxConcurrentDelegateTurns is the default tree-wide cap on
// concurrently running delegate turns, configurable per root session.
const DefaultMaxConcurrentDelegateTurns = 50

// DefaultMaxConcurrentDriveTurns caps concurrently running drive-down
// notification turns tree-wide. Drives budget separately from spawns so
// notification maintenance can never starve user fan-out (and vice versa).
const DefaultMaxConcurrentDriveTurns = 8

// ErrTreeAtCapacity matches a spawn or resume denied by the tree-wide limit.
var ErrTreeAtCapacity = errors.New("tree_at_capacity")

// treeCapacityError is the formatted spawn/resume failure at tree capacity.
// It carries the live cap and the job/drive occupancy split so the error names
// the configured limit and what is holding it, rather than a hardcoded one.
// jobs counts holders of spawn-budget slots; drives counts drive turns in
// flight on the separate drive budget (sourced from driveCounter, since drive
// turns no longer hold spawn-budget slots).
type treeCapacityError struct {
	cap    int64
	jobs   int64
	drives int64
}

func (e *treeCapacityError) Error() string {
	return fmt.Sprintf("tree_at_capacity: %d delegate turn slots in use across this session tree (%d delegate jobs, %d drive turns). "+
		"Wait for completions to free slots, job_stop work you no longer need, or narrow your fan-out and retry.", e.cap, e.jobs, e.drives)
}

// Is lets errors.Is(err, ErrTreeAtCapacity) match the formatted error.
func (e *treeCapacityError) Is(target error) bool { return target == ErrTreeAtCapacity }

// SlotKind identifies what holds a tree-counter slot: a running delegate job
// turn (spawn/resume) or a drive-down notification turn. The split exists for
// diagnostics: a saturated tree with zero running jobs is visibly drive-held.
type SlotKind int

const (
	JobSlot SlotKind = iota
	DriveSlot
)

// TreeCounter is one turn budget shared by all descendants of a root session.
// The root creates separate counters for delegate jobs and notification drives.
type TreeCounter struct {
	n      atomic.Int64
	jobs   atomic.Int64
	drives atomic.Int64
	limit  int64

	// freedMu guards freed, which is closed at the next release so a turn
	// waiting to take a slot back (driveTurn.retakeSlot) wakes on it instead
	// of polling.
	freedMu sync.Mutex
	freed   chan struct{}
}

// NewTreeCounter uses the default delegate limit when limit is nonpositive.
func NewTreeCounter(limit int64) *TreeCounter {
	if limit <= 0 {
		limit = DefaultMaxConcurrentDelegateTurns
	}
	return &TreeCounter{limit: limit}
}

// Reserve atomically claims a slot attributed to kind, or returns nil, false
// when the tree is already at capacity.
func (c *TreeCounter) Reserve(kind SlotKind) (*TreeReservation, bool) {
	for {
		cur := c.n.Load()
		if cur >= c.limit {
			return nil, false
		}
		if c.n.CompareAndSwap(cur, cur+1) {
			c.kindCounter(kind).Add(1)
			return &TreeReservation{counter: c, kind: kind}, true
		}
	}
}

// TreeReservation is a single tree-counter slot held by a running delegate turn.
type TreeReservation struct {
	counter  *TreeCounter
	kind     SlotKind
	released atomic.Bool
}

// Release returns a slot at most once, even when teardown paths race.
func (r *TreeReservation) Release() {
	if r == nil {
		return
	}
	if r.released.CompareAndSwap(false, true) {
		r.counter.releaseKind(r.kind)
	}
}

// releaseKind decrements the counter and its per-kind tally, returning a slot
// to the tree budget. Both floors clamp at zero so a stray double release
// cannot drive occupancy negative.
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

// NextRelease returns a channel closed at the next release. Read it before
// a reserve attempt, so a release between a refused reserve and the wait is
// not missed.
func (c *TreeCounter) NextRelease() <-chan struct{} {
	c.freedMu.Lock()
	defer c.freedMu.Unlock()
	if c.freed == nil {
		c.freed = make(chan struct{})
	}
	return c.freed
}

func (c *TreeCounter) kindCounter(kind SlotKind) *atomic.Int64 {
	if kind == DriveSlot {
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

// treeCapacityErrorFor reads the separate drive budget so that a saturated
// drive counter remains visible even when no delegate jobs are running.
func (c *TreeCounter) treeCapacityErrorFor(drive *TreeCounter) error {
	_, jobs, _, limit := c.Occupancy()
	var drives int64
	if drive != nil {
		drives, _, _, _ = drive.Occupancy()
	}
	return &treeCapacityError{cap: limit, jobs: jobs, drives: drives}
}
