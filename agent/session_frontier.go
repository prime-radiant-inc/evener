package agent

import (
	"context"
	"sync/atomic"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
)

// executionAnnouncements owns the recorded execution frontier and the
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
type executionAnnouncements struct {
	// mu is a leaf: the append hook never acquires Session.mu or emits while
	// holding it. Sampling takes Session.mu before this leaf.
	mu tracedMutex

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

// enableWake allocates the coalescing wake channel when the session has an
// event sink. It reports whether a new channel was created, so the caller
// starts the emitter once; a session without a sink queues no announcements.
func (a *executionAnnouncements) enableWake(sink bool) (chan struct{}, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.wake != nil || !sink {
		return a.wake, false
	}
	a.wake = make(chan struct{}, 1)
	return a.wake, true
}

// snapshot samples the commit-time frontier pair under the leaf lock.
func (a *executionAnnouncements) snapshot() events.ExecutionFrontier {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.committed
}

// seed consumes the constructor's validated view. A committed stamp always
// wins, including a queued stamp whose event has not been emitted. Reopens
// only reinstall the dispatcher and never seed again.
func (a *executionAnnouncements) seed(entries *transcript.Entries) {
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

// stamp advances the commit-time frontier pair. The stamp is visible to
// LatestExecutionTurnID and to descendant install before the record becomes
// readable or announced.
func (a *executionAnnouncements) stamp(turnID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.committed = events.ExecutionFrontier{TurnID: turnID, Sequence: a.committed.Sequence + 1}
}

// queue places a committed execution in the queue its readability allows while
// the writer hook's installation still carries its wake channel. A readable
// record enters pending and reports that an announcement is owed; a deferred
// record waits behind the publication handoff. A stopped emitter or a hook
// installed without a wake channel queues nothing, even after a later sink
// creates one.
func (a *executionAnnouncements) queue(wake chan struct{}, turnID string, deferred bool) bool {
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

// advanceReadable moves deferred executions into pending when the publication
// handoff proves their history readable. It returns the wake channel and newest
// pending turn ID when an announcement is owed; for a deferred record this is
// its only announcement, and for one the hook already announced it is a
// redundant re-wake that the emitter's pending drain absorbs.
func (a *executionAnnouncements) advanceReadable() (chan struct{}, string, bool) {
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

// drain consumes pending turn IDs once startup has released announcements.
// held reports that startup still holds publication, and stopped reports that
// the emitter must return after emitting what was consumed.
func (a *executionAnnouncements) drain() (pending []string, stopped, held bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.startupPending {
		return nil, a.stopped, true
	}
	pending = a.pending
	a.pending = nil
	return pending, a.stopped, false
}

// releaseStartup ends the construction-time publication hold after SessionStart
// enters the stream. The guard and the session context are both checked under
// the leaf, so a constructor cancelled while waiting on the leaf drops held
// announcements instead of releasing them. Re-waking preserves commits whose
// earlier wake the worker already consumed while publication was held.
func (a *executionAnnouncements) releaseStartup(ctx context.Context, published bool) {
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
	a.signalWake()
}

// stop ends publication. A runtime stop moves deferred executions into pending
// so the emitter drains what was already recorded before it returns; a
// construction-time stop drops held announcements.
func (a *executionAnnouncements) stop() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.stopped = true
	if a.startupPending {
		a.pending = nil
	} else {
		a.pending = append(a.pending, a.deferred...)
	}
	a.deferred = nil
	a.signalWake()
}

// signalWake coalesces one emitter wake without blocking. Stop and startup
// transitions signal it under the leaf; only the observation callback runs
// outside the lock.
func (a *executionAnnouncements) signalWake() {
	if a.wake == nil {
		return
	}
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

// ObserveExecutionFrontierWake is the observation seam for the recorded
// execution announcement (#6816): it runs on the recording goroutine at the
// frontier wake, after the announced entry became readable and before the
// emitter can emit it, with the newest announced turn. Tests store it to prove
// a subscriber's history read already returns that turn; nil in production. An
// atomic pointer keeps the read race-free against a test storing or clearing
// it, the same convention as observeDelegateStopWait.
var ObserveExecutionFrontierWake atomic.Pointer[func(sessionID, turnID string)]

// LatestExecutionTurnID is the newest recorded execution, including an entry
// whose durability is still owed. Completion never clears the recorded frontier.
func (s *Session) LatestExecutionTurnID() string {
	return s.LatestExecutionFrontier().TurnID
}

// LatestExecutionFrontier samples the turn and its sequence under the same leaf.
// Only descendant installation consumes the sequence. Like envelope sampling,
// this takes Session.mu then the leaf, never an append or attention lock.
func (s *Session) LatestExecutionFrontier() events.ExecutionFrontier {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.announcements.snapshot()
}

// installTranscriptRecordedLocked preserves the internal listener across every
// external callback replacement and writer attach. Callers hold s.mu.
func (s *Session) installTranscriptRecordedLocked() {
	if s.transcript == nil {
		return
	}
	wake, started := s.announcements.enableWake(!s.closing && (s.stream.queue != nil || s.descendantEvent != nil))
	if started {
		s.frontierEmitterWG.Add(1)
		go s.emitRecordedExecutions(wake)
	}
	external := s.transcriptRecorded
	s.transcript.OnRecorded(func(rec transcript.Record) {
		execution := rec.Recorded && rec.Turn.OriginalOrdinal == nil && rec.Turn.TurnKind == schema.TurnSpanExecution
		deferred := false
		if execution {
			// Once the history has paired, a record that carries conversation
			// provenance or a frontier delta is fenced behind the producer's
			// publication handoff, which advances the readable boundary only
			// when the complete snapshot arrives. Such a record is announced
			// from that handoff (publishTranscriptLocked), never from here.
			deferred = rec.Turn.ConversationFrontier != nil || rec.Turn.ConversationProvenance != nil
			// The commit-time stamp is visible to LatestExecutionTurnID and to
			// descendant install before the record is readable.
			s.announcements.stamp(rec.Turn.TurnID)
		}
		if external != nil {
			external(rec)
		}
		// external staged the record. Only now may the emitter announce it: a
		// buffered earlier wake drains pending, so an ID queued before staging
		// could be emitted for a turn the history cannot read yet.
		// Deferred records wait for their publication handoff.
		if execution {
			if s.announcements.queue(wake, rec.Turn.TurnID, deferred) {
				s.announceFrontier(wake, rec.Turn.TurnID)
			}
		}
	})
}

// announceFrontier reports the wake to the test seam and signals the
// recorded-execution emitter. The caller passes the turn the wake covers and
// the wake channel it sampled while queuing the readable announcement.
func (s *Session) announceFrontier(wake chan struct{}, turnID string) {
	if observe := ObserveExecutionFrontierWake.Load(); observe != nil {
		(*observe)(s.id, turnID)
	}
	select {
	case wake <- struct{}{}:
	default:
	}
}

// emitRecordedExecutions takes no append lock and releases the leaf before
// emit, which acquires Session.mu. Close joins the lifetime worker at the
// event-stream boundary under the ordinary shared close budget.
func (s *Session) emitRecordedExecutions(wake chan struct{}) {
	defer s.frontierEmitterWG.Done()
	done := s.sessionContext().Done()
	for {
		select {
		case <-wake:
		case <-done:
			s.announcements.stop()
		}
		pending, stopped, held := s.announcements.drain()
		if held {
			if stopped {
				return
			}
			continue
		}
		for _, id := range pending {
			s.emit(events.ExecutionFirstRecordedData{TurnID: id})
		}
		if stopped {
			return
		}
	}
}

// Failed constructors own the pre-start worker: none of its held signals may
// escape, and its lifetime ends before the constructor releases its binding.
func (s *Session) abortFrontierStartup() {
	s.announcements.stop()
	s.cancelFunc()
	s.frontierEmitterWG.Wait()
}
