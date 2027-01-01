package agent

import (
	"sync/atomic"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/transcript"
)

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
	return s.announcements.Snapshot()
}

// transcriptFrontierBinding belongs to one runtime, not its durable session ID.
// The closures are fixed before attach and retain the server's registration
// identity across reclamation, replacement and duplicate teardown.
type transcriptFrontierBinding struct {
	register func(func() events.ExecutionFrontier)
	publish  func(string)
	release  func()
}

// registerTranscriptFrontier runs outside Session.mu before attach flushes any
// held records. Reopens reinstall the writer hook without registering again.
func (s *Session) registerTranscriptFrontier() {
	if register := s.transcriptFrontier.register; register != nil {
		register(s.LatestExecutionFrontier)
	}
}

// releaseTranscriptFrontier retires this runtime's registration through the
// closures it was bound with. A replacement runtime registers anew.
func (s *Session) releaseTranscriptFrontier() {
	if release := s.transcriptFrontier.release; release != nil {
		release()
	}
}

// installTranscriptRecordedLocked preserves the internal listener across every
// external callback replacement and writer attach. Callers hold s.mu.
func (s *Session) installTranscriptRecordedLocked() {
	if s.transcript == nil {
		return
	}
	wake, started := s.announcements.EnableWake(!s.closing && (s.stream.queue != nil || s.descendantEvent != nil))
	if started {
		s.frontierEmitterWG.Add(1)
		go s.emitRecordedExecutions(wake)
	}
	external := s.transcriptRecorded
	s.transcript.OnRecorded(func(rec transcript.Record) {
		execution, deferred := s.announcements.Stamp(&rec)
		if external != nil {
			external(rec)
		}
		// external staged the record. Only now may the emitter announce it: a
		// buffered earlier wake drains pending, so an ID queued before staging
		// could be emitted for a turn the history cannot read yet.
		// Deferred records wait for their publication handoff.
		if execution && s.announcements.Queue(wake, rec.Turn.TurnID, deferred) {
			s.announceFrontier(wake, rec.Turn.TurnID)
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
	conversation.SignalExecutionWake(wake)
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
			s.announcements.Stop()
		}
		pending, stopped, held := s.announcements.Drain()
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
	s.announcements.Stop()
	s.cancelFunc()
	s.frontierEmitterWG.Wait()
}
