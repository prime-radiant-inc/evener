package agent

import (
	"context"
	"errors"
	"time"

	"primeradiant.com/evener/agent/events"
)

// compactionAnswerBound is how long a request waits for the outcome, from its
// arrival. Every client gives up on a request after 30 seconds, and the hub
// between does not say so: an outcome answered later reaches nobody. The rest is
// for the way there and back.
const compactionAnswerBound = 25 * time.Second

// requestedCompaction is a compaction a client asked for. It is work of the
// session: requests wait for it, and none of them owns it.
type requestedCompaction struct {
	cancel context.CancelFunc
	// left tells that a request stopped waiting before the outcome, so that no
	// answer will tell its client of a failure; guarded by the session's mu.
	left bool
	// err is the outcome, readable once done is closed.
	err  error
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

// RequestCompaction compacts for a client. It returns the outcome when there is
// one within compactionAnswerBound, and otherwise nil: the compaction is accepted
// and goes on, and a failure of it is published. A request that finds a requested
// compaction running joins it, so a session has at most one. ctx and the bound
// end only the wait: the compaction goes on until it is done or fails, a Stop
// ends it, or the session closes.
func (s *Session) RequestCompaction(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	bound := s.sclock().NewTimer(compactionAnswerBound)
	defer bound.Stop()
	compaction, err := s.joinRequestedCompaction()
	if err != nil {
		return err
	}
	if waiting := s.cfg.testOnly.compactionRequestWaiting; waiting != nil {
		waiting()
	}
	select {
	case <-compaction.done:
		return compaction.err
	case <-ctx.Done():
		s.leaveRequestedCompaction(compaction)
		return ctx.Err()
	case <-bound.C():
		if s.leaveRequestedCompaction(compaction) {
			return nil
		}
		<-compaction.done
		return compaction.err
	}
}

// leaveRequestedCompaction stops a request's wait. It reports false when the
// compaction has settled whom its outcome reaches: the answer owes it then.
func (s *Session) leaveRequestedCompaction(compaction *requestedCompaction) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.requestedCompaction != compaction {
		return false
	}
	compaction.left = true
	return true
}

// joinRequestedCompaction returns the running requested compaction, starting it
// when there is none.
func (s *Session) joinRequestedCompaction() (*requestedCompaction, error) {
	// The lease outlives the request, whose own ends with its handler: the
	// process stays resident until the compaction is over.
	release, err := s.beginRetirementMutation("turn")
	if err != nil {
		return nil, err
	}
	// Read before mu, which it takes itself.
	refusal := s.compactionRefusal()
	s.mu.Lock()
	if running := s.requestedCompaction; running != nil {
		s.mu.Unlock()
		release()
		return running, nil
	}
	if s.closingOrClosedLocked() {
		refusal = errors.New("session is closed")
	}
	if refusal != nil {
		s.mu.Unlock()
		release()
		return nil, refusal
	}
	ctx, cancel := context.WithCancel(s.sessionContext())
	compaction := &requestedCompaction{cancel: cancel, done: make(chan struct{})}
	s.requestedCompaction = compaction
	report := s.compactionRunning
	s.sendersWG.Add(1) // under mu and gated on closing, so Close joins it
	s.mu.Unlock()
	go func() {
		defer s.sendersWG.Done()
		defer cancel()
		if report != nil {
			report(true)
		}
		compaction.err = s.compact(ctx)
		if report != nil {
			report(false)
		}
		s.mu.Lock()
		// Only now can the next one start, so the reports of two never cross.
		s.requestedCompaction = nil
		publish := compaction.err != nil && compaction.left && ctx.Err() == nil
		s.mu.Unlock()
		if publish {
			s.emit(events.WarningData{Message: compaction.err.Error()})
		}
		release()
		close(compaction.done)
	}()
	return compaction, nil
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
