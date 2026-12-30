package conversation

import (
	"context"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/locktrace"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
)

// ExecutionAnnouncements owns the recorded execution frontier and the
// first-record announcements derived from it: the commit-time stamp readers
// sample, the readable and publication-fenced turn queues, and the wake,
// drain and startup state that releases queued turn IDs to the emitter.
//
// The commit stamp advances as soon as a record commits, before the record is
// readable or announced. A record whose history is already readable enters
// pending; one fenced behind a pending publication waits in deferred until the
// publication handoff advances the readable boundary. Startup holds every
// announcement until SessionStart reaches the stream; shutdown and failed
// startup stop publication.
//
// mu is a leaf: the recorded listener takes only this lock, releases it before
// any callback or emit, and never acquires Session.mu. Sampling takes
// Session.mu then this leaf. Session owns the writer hook, event publication,
// the emitter goroutine, shutdown and joins; this owner owns their queue, wake
// and publication state.
type ExecutionAnnouncements struct {
	mu locktrace.Mutex

	// committed is the newest recorded execution's turn ID and process-local
	// sequence. Only descendant installation consumes the sequence; event JSON
	// and wire responses never carry it.
	committed events.ExecutionFrontier

	// wake signals the emitter. The buffered channel coalesces repeated wakes
	// into one pending drain.
	wake chan struct{}

	// pending holds committed execution turn IDs whose history is readable and
	// that the emitter has not consumed yet, in commit order.
	pending []string

	// deferred holds committed execution turn IDs fenced behind a pending
	// publication handoff. They enter pending only when that handoff advances
	// the readable boundary, so a buffered wake cannot emit a turn the history
	// cannot read yet.
	deferred []string

	// stopped records that the emitter must not publish again.
	stopped bool

	// startupPending holds construction-time announcements until SessionStart
	// reaches the stream. Only constructors arm it; bare sessions and runtime
	// writes never do.
	startupPending bool
}

// NewExecutionAnnouncements holds publication until SessionStart. The zero
// value publishes without a start event for bare sessions.
func NewExecutionAnnouncements() ExecutionAnnouncements {
	return ExecutionAnnouncements{startupPending: true}
}

// LockIdentity lets the session name this leaf on its tree's tracer before use.
func (a *ExecutionAnnouncements) LockIdentity() *locktrace.Identity {
	return &a.mu.Identity
}

// EnableWake allocates the coalescing wake channel when the session has an
// event sink. It reports whether a new channel was created, so the caller
// starts the emitter once; a session without a sink queues no announcements.
func (a *ExecutionAnnouncements) EnableWake(sink bool) (chan struct{}, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.wake != nil || !sink {
		return a.wake, false
	}
	a.wake = make(chan struct{}, 1)
	return a.wake, true
}

// Snapshot samples the commit-time frontier pair under the leaf lock.
func (a *ExecutionAnnouncements) Snapshot() events.ExecutionFrontier {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.committed
}

// Seed consumes the constructor's validated view. A committed stamp always
// wins, including a queued stamp whose event has not been emitted. Reopens
// only reinstall the dispatcher and never seed again.
func (a *ExecutionAnnouncements) Seed(entries *transcript.Entries) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.committed.TurnID != "" || len(a.pending) != 0 {
		return
	}
	for _, entry := range entries.Backward() {
		turn := entry.Turn
		if turn.OriginalOrdinal == nil && turn.TurnKind == schema.TurnSpanExecution {
			a.committed = events.ExecutionFrontier{TurnID: turn.TurnID, Sequence: a.committed.Sequence + 1}
			return
		}
	}
}

// Stamp advances the commit-time frontier before the writer stages the record.
// It reports whether to queue an execution after staging and whether its
// announcement must wait for the producer's complete history snapshot.
func (a *ExecutionAnnouncements) Stamp(rec *transcript.Record) (execution, deferred bool) {
	if !rec.Recorded || rec.Turn.OriginalOrdinal != nil || rec.Turn.TurnKind != schema.TurnSpanExecution {
		return false, false
	}
	deferred = rec.Turn.ConversationFrontier != nil || rec.Turn.ConversationProvenance != nil
	a.mu.Lock()
	defer a.mu.Unlock()
	a.committed = events.ExecutionFrontier{TurnID: rec.Turn.TurnID, Sequence: a.committed.Sequence + 1}
	return true, deferred
}

// Queue places a committed execution in the queue its readability allows while
// the writer hook's installation still carries its wake channel. A readable
// record enters pending and reports that an announcement is owed; a deferred
// record waits behind the publication handoff. A stopped emitter or a hook
// installed without a wake channel queues nothing, even after a later sink
// creates one.
func (a *ExecutionAnnouncements) Queue(wake chan struct{}, turnID string, deferred bool) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.stopped || wake == nil {
		return false
	}
	if deferred {
		a.deferred = append(a.deferred, turnID)
		return false
	}
	a.pending = append(a.pending, turnID)
	return true
}

// AdvanceReadable moves deferred executions into pending when the publication
// handoff proves their history readable. It returns the wake channel and newest
// pending turn ID when an announcement is owed; for a deferred record this is
// its only announcement, and for one the hook already announced it is a
// redundant re-wake that the emitter's pending drain absorbs.
func (a *ExecutionAnnouncements) AdvanceReadable() (chan struct{}, string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.deferred) > 0 {
		a.pending = append(a.pending, a.deferred...)
		a.deferred = nil
	}
	if a.stopped || len(a.pending) == 0 || a.wake == nil {
		return nil, "", false
	}
	return a.wake, a.pending[len(a.pending)-1], true
}

// Drain consumes pending turn IDs once startup has released announcements.
// held reports that startup still holds publication, and stopped reports that
// the emitter must return after emitting what was consumed.
func (a *ExecutionAnnouncements) Drain() (pending []string, stopped, held bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.startupPending {
		return nil, a.stopped, true
	}
	pending = a.pending
	a.pending = nil
	return pending, a.stopped, false
}

// ReleaseStartup ends the construction-time publication hold after SessionStart
// enters the stream. The guard and the session context are both checked under
// the leaf, so a constructor cancelled while waiting on the leaf drops held
// announcements instead of releasing them. Re-waking preserves commits whose
// earlier wake the worker already consumed while publication was held.
func (a *ExecutionAnnouncements) ReleaseStartup(ctx context.Context, published bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.startupPending || a.stopped {
		return
	}
	if !published || ctx.Err() != nil {
		a.stopped = true
		a.pending = nil
		a.deferred = nil
	} else {
		a.startupPending = false
	}
	SignalExecutionWake(a.wake)
}

// Stop ends publication. A runtime stop moves deferred executions into pending
// so the emitter drains what was already recorded before it returns; a
// construction-time stop drops held announcements.
func (a *ExecutionAnnouncements) Stop() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.stopped = true
	if a.startupPending {
		a.pending = nil
	} else {
		a.pending = append(a.pending, a.deferred...)
	}
	a.deferred = nil
	SignalExecutionWake(a.wake)
}

// SignalExecutionWake requests a drain. A nil channel means no emitter;
// a full one already promises a drain.
func SignalExecutionWake(wake chan<- struct{}) {
	select {
	case wake <- struct{}{}:
	default:
	}
}
