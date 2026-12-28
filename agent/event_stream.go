package agent

import (
	"context"
	"sync"

	"primeradiant.com/evener/agent/events"
)

// eventStream serializes registration and close against publishers. The read
// lock spans each send, including a wait for the authoritative consumer.
type eventStream struct {
	mu     sync.RWMutex
	queue  chan events.SessionEvent
	closed bool
	// Only consumeLossless sets this: a full channel with no reader must drop.
	authoritativeConsumer      bool
	testOnlyBlockedSendEntered func()
}

func newEventStream(buffer int) eventStream {
	return eventStream{queue: make(chan events.SessionEvent, buffer)}
}

func (s *eventStream) close() {
	s.mu.Lock()
	s.closed = true
	close(s.queue)
	s.mu.Unlock()
}

func (s *eventStream) hasConsumer() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.authoritativeConsumer
}

func (s *eventStream) consumeLossless(consume func(events.SessionEvent), onDrained func()) {
	if onDrained == nil {
		panic("agent: ConsumeEventsLossless requires an onDrained callback; pass func() {} if nothing needs tearing down")
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		onDrained()
		return
	}
	if s.authoritativeConsumer {
		s.mu.Unlock()
		panic("agent: session already has an authoritative event consumer")
	}
	s.authoritativeConsumer = true
	s.mu.Unlock()

	go func() {
		defer onDrained()
		for ev := range s.queue {
			consume(ev)
		}
	}()
}

// send reports open and delivered separately: a full best-effort queue can
// drop an event while its synchronous descendant route is still live.
func (s *eventStream) send(ctx, lifetime context.Context, deadline *closeDeadline, ev events.SessionEvent) (open, delivered bool) {
	closeSignal := deadline.done()
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return false, false
	}

	// Until close publishes a budget, the session lifetime must release a
	// blocked emitter: daemon shutdown joins the input loop before Close.
	// Once published, that budget supersedes the lifetime but never the
	// caller's own bound (e.g. a delegate drain's share of the cascade).
	budget := deadline.current()
	callerDone := ctx.Done()
	var budgetDone, lifetimeDone <-chan struct{}
	if budget != nil {
		budgetDone = budget.Done()
	} else {
		lifetimeDone = lifetime.Done()
	}
	select {
	case s.queue <- ev:
		return true, true
	default:
		if !s.authoritativeConsumer {
			return true, false
		}
	}
	if observe := s.testOnlyBlockedSendEntered; observe != nil {
		observe()
	}
	select {
	case s.queue <- ev:
		return true, true
	case <-callerDone:
	case <-budgetDone:
	case <-closeSignal:
	case <-lifetimeDone:
		// Close publishes before canceling the lifetime. An emitter already
		// waiting at publication still gets the remaining shutdown budget.
		if published := deadline.current(); published != nil {
			if observe := s.testOnlyBlockedSendEntered; observe != nil {
				observe()
			}
			select {
			case s.queue <- ev:
				return true, true
			case <-callerDone:
			case <-published.Done():
			case <-closeSignal:
			}
		}
	}
	return true, false
}
