package agent

import (
	"context"
	"errors"

	"primeradiant.com/evener/agent/events"
)

// requestedCompaction is a compaction a client asked for. It is work of the
// session: requests start it or join it, and none of them waits for its end.
type requestedCompaction struct {
	cancel context.CancelFunc
	// done is closed once nothing of the compaction runs.
	done chan struct{}
}

// SetCompactionRunningFunc installs a callback that learns when a requested
// compaction starts and when it is over. serve wires it to Server.SetCompacting.
// Install it before the session takes requests.
func (s *Session) SetCompactionRunningFunc(fn func(running bool)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.compactionRunning = fn
}

// RequestCompaction starts a compaction for a client, or joins the requested one
// that runs, so a session has at most one. It returns why it cannot start, and
// otherwise nil at once. The compaction goes on until it is done or fails, a Stop
// ends it, or the session closes. A failure is published as a warning; one that
// was ended publishes nothing.
func (s *Session) RequestCompaction() error {
	// The lease outlives the request, whose own ends with its handler: the
	// process stays resident until the compaction is over.
	release, err := s.beginRetirementMutation("turn")
	if err != nil {
		return err
	}
	// Read before mu, which it takes itself.
	refusal := s.compactionRefusal()
	s.mu.Lock()
	switch {
	case s.closingOrClosedLocked():
		refusal = errors.New("session is closed")
	case s.requestedCompaction != nil:
		refusal = nil
	}
	if refusal != nil || s.requestedCompaction != nil {
		s.mu.Unlock()
		release()
		return refusal
	}
	ctx, cancel := context.WithCancel(s.sessionContext())
	compaction := &requestedCompaction{cancel: cancel, done: make(chan struct{})}
	s.requestedCompaction = compaction
	report := s.compactionRunning
	s.sendersWG.Add(1) // under mu and gated on closing, so Close joins it
	s.mu.Unlock()
	if report != nil {
		// Before the answer, so the client that asked finds the work it can stop.
		report(true)
	}
	go func() {
		defer s.sendersWG.Done()
		defer cancel()
		err := s.compact(ctx)
		if report != nil {
			report(false)
		}
		s.mu.Lock()
		// Only now can the next one start, so the reports of two never cross.
		s.requestedCompaction = nil
		s.mu.Unlock()
		if err != nil && ctx.Err() == nil {
			s.emit(events.WarningData{Message: err.Error()})
		}
		release()
		close(compaction.done)
	}()
	return nil
}

// compactionRequested reports a requested compaction that is not over.
func (s *Session) compactionRequested() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requestedCompaction != nil
}

// stopRequestedCompaction ends the running requested compaction, if any, and
// returns once nothing of it runs.
func (s *Session) stopRequestedCompaction() {
	s.mu.Lock()
	compaction := s.requestedCompaction
	s.mu.Unlock()
	if compaction != nil {
		compaction.cancel()
		<-compaction.done
	}
}
