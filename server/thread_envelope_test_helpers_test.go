package server

import (
	"sync"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// stubThreadEnvelopeSource is a test's stand-in for the live session behind the
// thread envelope. It is the production seam (ThreadEnvelopeSource), not a mock
// of anything internal: cmd/evener installs one over agent.Session, and a test
// installs this one, so both go through the same sampler and the same store.
//
// Zero value reports the same thing a daemon with nothing to say reports.
//
// The server samples its source from several goroutines at once, so the call
// counts are atomic. A test that changes any other field does so while nothing
// samples.
type stubThreadEnvelopeSource struct {
	contextPressure        float64
	contextMetrics         ContextMetrics
	detailedStatus         DetailedStatus
	queue                  appwire.QueueState
	pendingMutations       []appwire.PendingMutation
	tasks                  *appwire.TaskAggregate
	taskCalls              atomic.Int32
	metaCalls              atomic.Int32
	workMillis             int64
	usage                  *appwire.EvenerUsage
	turnStartedAt          int64
	failedToolCalls        int
	failuresMeasured       bool
	askPending             bool
	pendingAsk             *appwire.PendingAskState
	awaitingAnswer         bool
	awaitingAnswerTurnID   string
	question               *appwire.PendingQuestion
	failure                *appwire.ThreadFailure
	escalations            []appwire.SandboxEscalationRequested
	reasoningEffort        string
	reasoningLevels        []string
	supportsReason         bool
	defaultReasoningEffort string
	visionModel            string
	meta                   schema.SessionMeta
	// parkOnMeta runs at the start of SessionMeta(), the last facet
	// refreshFacets samples. Parking there holds a fully-populated sample open.
	parkOnMeta func()
	// parkAfterMeta runs after SessionMeta has copied its return value, allowing a
	// test to hold an old goal sample in flight while a direct carrier commits.
	parkAfterMeta func()
}

func (s *stubThreadEnvelopeSource) LatestExecutionTurnID() string { return "" }

func (s *stubThreadEnvelopeSource) ContextStatus() (ContextMetrics, float64) {
	return s.contextMetrics, s.contextPressure
}
func (s *stubThreadEnvelopeSource) DetailedStatus() DetailedStatus { return s.detailedStatus }
func (s *stubThreadEnvelopeSource) TaskAggregate() *appwire.TaskAggregate {
	s.taskCalls.Add(1)
	return s.tasks
}

// PendingQuestion reports question when a test set one. A test that sets only
// askPending gets a question with no text, which is still a pending ask: the
// thread's AskPending is the question's presence.
func (s *stubThreadEnvelopeSource) PendingQuestion() *appwire.PendingQuestion {
	if s.question != nil {
		return s.question
	}
	if s.askPending {
		return &appwire.PendingQuestion{Count: 1}
	}
	return nil
}

func (s *stubThreadEnvelopeSource) PendingAskSnapshot() (*appwire.PendingQuestion, *appwire.PendingAskState) {
	return s.PendingQuestion(), s.pendingAsk
}

func (s *stubThreadEnvelopeSource) AwaitingAnswerState() (bool, string) {
	return s.awaitingAnswer, s.awaitingAnswerTurnID
}

func (s *stubThreadEnvelopeSource) SessionMeta() schema.SessionMeta {
	s.metaCalls.Add(1)
	if s.parkOnMeta != nil {
		s.parkOnMeta()
	}
	meta := s.meta
	if s.parkAfterMeta != nil {
		s.parkAfterMeta()
	}
	return meta
}

func (s *stubThreadEnvelopeSource) ClientMutationProjectionSnapshot() (appwire.QueueState, []appwire.PendingMutation, uint64) {
	return s.queue, s.pendingMutations, 0
}

func (s *stubThreadEnvelopeSource) WorkMetrics() (int64, *appwire.EvenerUsage, int64) {
	return s.workMillis, s.usage, s.turnStartedAt
}

func (s *stubThreadEnvelopeSource) FailedToolCalls() (int, bool) {
	return s.failedToolCalls, s.failuresMeasured
}

func (s *stubThreadEnvelopeSource) RestingFailure() *appwire.ThreadFailure { return s.failure }

func (s *stubThreadEnvelopeSource) PendingEscalations() []appwire.SandboxEscalationRequested {
	return append([]appwire.SandboxEscalationRequested(nil), s.escalations...)
}

func (s *stubThreadEnvelopeSource) ReasoningInfo() (string, []string, bool, string) {
	return s.reasoningEffort, s.reasoningLevels, s.supportsReason, s.defaultReasoningEffort
}

func (s *stubThreadEnvelopeSource) VisionModel() string { return s.visionModel }

// publishEnvelope installs src as the server's envelope source and seeds every
// facet from it, which is what serve.go does at session install.
func publishEnvelope(srv *Server, src *stubThreadEnvelopeSource) *stubThreadEnvelopeSource {
	srv.SetThreadEnvelopeSource(src)
	srv.RefreshThreadEnvelope()
	return src
}

// envelopeSourceFor returns the server's installed stub source, installing an
// empty one first if the test has not. Use it to mutate a value and re-seed,
// mirroring a session whose state moved.
func envelopeSourceFor(srv *Server) *stubThreadEnvelopeSource {
	srv.mu.RLock()
	existing, _ := srv.appEnvelopeSource.(*stubThreadEnvelopeSource)
	srv.mu.RUnlock()
	if existing != nil {
		return existing
	}
	return publishEnvelope(srv, &stubThreadEnvelopeSource{})
}

// setEnvelope mutates the server's envelope source and re-seeds every facet.
func setEnvelope(srv *Server, mutate func(*stubThreadEnvelopeSource)) {
	src := envelopeSourceFor(srv)
	mutate(src)
	srv.RefreshThreadEnvelope()
}

// sessionQueueEnvelopeSource is a stub whose QUEUE facet comes from a real
// agent.Session, for the tests that drive queue mutations through the session's
// own durable client-mutation path and then read them back off the wire.
//
// Only the queue facet is session-backed. The rest stay stub values, so a test
// that asserts on the queue cannot accidentally depend on live session state it
// never set up.
type sessionQueueEnvelopeSource struct {
	stubThreadEnvelopeSource
	sess *agent.Session
}

func (s *sessionQueueEnvelopeSource) ClientMutationProjectionSnapshot() (appwire.QueueState, []appwire.PendingMutation, uint64) {
	return s.sess.ClientMutationProjectionSnapshot()
}

// publishSessionQueueEnvelope installs sess as the queue facet's source and
// seeds it. Call refreshEnvelope after mutating the session's queue: the bridge
// does that on QUEUE_CHANGED in production, and a test that drives the session
// directly has to stand in for it.
func publishSessionQueueEnvelope(srv *Server, sess *agent.Session) {
	srv.SetThreadEnvelopeSource(&sessionQueueEnvelopeSource{sess: sess})
	srv.RefreshThreadEnvelope()
}

// publishFailureCount publishes a measured running failure count, standing in
// for the bridge's refresh of the failures facet. The bridge does this BEFORE
// the commit that projects the event announcing the change, so a test that
// publishes before driving its event reproduces the production ordering.
func publishFailureCount(srv *Server, count int) {
	setEnvelope(srv, func(e *stubThreadEnvelopeSource) {
		e.failedToolCalls = count
		e.failuresMeasured = true
	})
}

// parkEnvelopeSample arms a sample-park callback, runs run on its own
// goroutine, and returns once the callback parks. Calling release resumes the
// sample and waits for run to finish.
func parkEnvelopeSample(t *testing.T, arm func(func()), run func()) (release func()) {
	t.Helper()
	parked := make(chan struct{})
	resume := make(chan struct{})
	var once sync.Once
	arm(func() {
		once.Do(func() {
			close(parked)
			<-resume
		})
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		run()
	}()
	<-parked
	var resumeOnce sync.Once
	return func() {
		resumeOnce.Do(func() { close(resume) })
		<-done
	}
}

// parkTurnEndedCheckpoint parks the envelope sample a TURN_ENDED bridge
// refresh takes for sessionID.
func parkTurnEndedCheckpoint(t *testing.T, srv *Server, sessionID string, arm func(func())) (release func()) {
	t.Helper()
	return parkEnvelopeSample(t, arm, func() {
		BridgeEvent(srv, events.SessionEvent{Kind: events.EventTurnEnded, SessionID: sessionID}, nil)
	})
}
