package agent

import (
	"context"
	"errors"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

// closeParkBudget bounds the wait for the closing goroutine to reach its first
// lock acquisition. It is a resource bound on a failing run: the goroutine is
// started and then does nothing but take that lock, so a healthy run converges
// in microseconds.
const closeParkBudget = 10 * time.Second

// TestCloseWaitsForResponseSideEffectsMuWithoutHoldingSessionMu pins the lock
// order Close takes its two flags under (session_lifecycle.go:
// responseSideEffectsMu, THEN mu), which is what keeps a wedged emitter from
// becoming a three-party cycle.
//
// The pieces, and why the order is load-bearing rather than stylistic:
//
//   - An emitter whose buffer is full waits inside responseSideEffectsMu — that
//     is the deliberate shape of the tool side-effect bundle plus a lossless feed
//     (session_events.go's sendEvent, session_tools.go's chunk loop).
//   - The daemon's authoritative consumer samples the session on its drain
//     goroutine, and Session.mu is the one lock that contract lets it take
//     (session_envelope_sampling.go).
//   - So anything that holds s.mu while WAITING on responseSideEffectsMu closes
//     the loop: the sampler cannot get s.mu, the drain stops, the buffer stays
//     full, and the emitter never releases responseSideEffectsMu. Close is the
//     one function in the package that takes both, so Close is where the loop
//     would be closed.
//
// With the order as written, Close waits holding NOTHING, s.mu stays available,
// the drain keeps moving, and the emitter finishes. The test asserts exactly
// that: while a stand-in emitter holds responseSideEffectsMu and Close is parked,
// a sample still returns.
func TestCloseWaitsForResponseSideEffectsMuWithoutHoldingSessionMu(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)

	// Stand in for the wedged emitter. A real one is blocked on the channel send
	// inside this same critical section; what matters to Close is only that the
	// lock is held by someone who is not going to give it back yet.
	sess.responseSideEffectsMu.Lock()
	releaseEmitter := releaseOnce(sess.responseSideEffectsMu.Unlock)
	defer releaseEmitter()

	closed := make(chan struct{})
	go func() {
		defer close(closed)
		sess.Close()
	}()

	if !awaitParkedOnAMutexIn(t, "agent.(*Session).close") {
		return
	}

	// Meta is the consumer's sample here because it takes s.mu and nothing else.
	// If Close were holding s.mu while it waits, this never returns.
	sampled := make(chan struct{}, 1)
	go func() {
		sess.Meta()
		sampled <- struct{}{}
	}()
	select {
	case <-sampled:
	case <-time.After(samplerBudget):
		t.Errorf("a sample blocked on Session.mu for %s while Close waited for "+
			"responseSideEffectsMu: Close is holding s.mu across that wait, which makes a wedged "+
			"emitter unrecoverable — the consumer that would drain it cannot sample, so it stops "+
			"draining and the emitter never gets its buffer back. Take responseSideEffectsMu "+
			"BEFORE mu in Session.close.\n\n%s", samplerBudget, goroutineDump())
		return
	}

	releaseEmitter()
	select {
	case <-closed:
	case <-time.After(closeParkBudget):
		t.Fatalf("Close did not return within %s of the emitter releasing responseSideEffectsMu", closeParkBudget)
	}
}

// TestSession_Close_NoRaceWithConcurrentEmit covers the PRI-1939 residual: a
// caller-owned goroutine emitting (e.g. Enqueue's EventQueueChanged, or the
// ProcessInput loop) concurrently with Close() closing the events channel. The
// session cannot join caller-owned goroutines, so before the fix emit() relied
// on a defer-recover() to swallow the resulting send-on-closed-channel — a real
// DATA RACE the detector flags. After the fix, emit and close are mutually
// excluded by eventStream.mu, so the send never races the close and recover() is gone.
// This hammers emit() directly (the mechanism under test) for a reliable repro.
func TestSession_Close_NoRaceWithConcurrentEmit(t *testing.T) {
	if !raceDetectorEnabled {
		t.Skip("race-detector stress test; run with -race")
	}
	t.Parallel()
	for range 20 {
		dir := t.TempDir()
		c := llm.NewClient()
		c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("done") }))
		sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		var wg sync.WaitGroup
		wg.Go(func() {
			for range 200 {
				sess.emit(events.WarningData{Message: "concurrent"})
			}
		})
		// Close concurrently with the caller-owned emits.
		sess.Close()
		wg.Wait()
	}
}

// releaseOnce wraps an unlock so the deferred safety release is a no-op after
// the test has already released.
func releaseOnce(unlock func()) func() {
	done := false
	return func() {
		if done {
			return
		}
		done = true
		unlock()
	}
}

// awaitParkedOnAMutexIn waits until a goroutine STARTED BY THIS TEST is blocked
// on a mutex inside the named function, and reports whether it got there.
//
// Matching on the test's own "created by" frame as well as the function is what
// keeps this from reading some other test's leaked goroutine and declaring
// victory before the interesting one has even started.
func awaitParkedOnAMutexIn(t *testing.T, function string) bool {
	t.Helper()
	createdBy := "created by primeradiant.com/evener/agent." + t.Name()
	deadline := time.Now().Add(closeParkBudget)
	for {
		for g := range strings.SplitSeq(goroutineDump(), "\n\ngoroutine ") {
			if strings.Contains(g, function) &&
				strings.Contains(g, "sync.(*Mutex).Lock") &&
				strings.Contains(g, createdBy) {
				return true
			}
		}
		if time.Now().After(deadline) {
			t.Errorf("no goroutine this test started reached a mutex inside %s within %s; "+
				"the ordering this test exists to pin was never exercised.\n\n%s",
				function, closeParkBudget, goroutineDump())
			return false
		}
		runtime.Gosched()
	}
}

// transcriptAcceptsWrites probes the attached transcript with a synced append,
// which reports a closed writer instead of dropping the write silently.
func transcriptAcceptsWrites(t *testing.T, s *Session) bool {
	t.Helper()
	_, err := s.attachedTranscript().Record(schema.NewTurn(schema.TurnUserInput, llm.User("probe")), transcript.RecordOptions{Door: transcript.DoorSynced})
	if err != nil && !errors.Is(err, transcript.ErrWriterClosed) {
		t.Fatalf("probe append: %v", err)
	}
	return err == nil
}

// releaseObservation is what a caller can see of one release pass: the events
// that reached the stream in order, the settled flags, and the returned error.
type releaseObservation struct {
	kinds             []events.SessionEvent
	state             SessionState
	closing           bool
	sessionEndLatched bool
	err               error
}

func observeRelease(t *testing.T, s *Session, options closeOptions, policy runtimeReleasePolicy) releaseObservation {
	t.Helper()
	eventsDone := captureSessionEvents(s)
	err := s.releaseRuntime(context.Background(), options, policy)
	kinds := <-eventsDone // returns only once the stream is closed
	s.mu.Lock()
	defer s.mu.Unlock()
	return releaseObservation{kinds: kinds, state: s.state, closing: s.closing, sessionEndLatched: s.sessionEndEmitted, err: err}
}

// TestReleaseRuntimePolicyOutcomes pins the observable result of the single
// teardown pass under each policy: whether the terminal boundary is announced,
// where it lands in the stream, the final state, and that the stream always
// closes.
func TestReleaseRuntimePolicyOutcomes(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name          string
		policy        runtimeReleasePolicy
		options       closeOptions
		alreadyEnded  bool
		wantEnd       int
		wantClosedSet bool
	}{
		{name: "terminal announces session end", policy: releaseTerminal, options: closeOptions{cleanupEnv: true}, wantEnd: 1, wantClosedSet: true},
		{name: "terminal after an end already emitted stays silent", policy: releaseTerminal, options: closeOptions{cleanupEnv: true}, alreadyEnded: true, wantEnd: 0, wantClosedSet: true},
		{name: "forced terminal re-announces", policy: releaseTerminal, options: closeOptions{cleanupEnv: true, forceTerminal: true}, alreadyEnded: true, wantEnd: 1, wantClosedSet: true},
		{name: "child close without env cleanup", policy: releaseTerminal, options: closeOptions{}, wantEnd: 1, wantClosedSet: true},
		{name: "retirement announces nothing and keeps state", policy: releaseRetirement, options: closeOptions{}, wantEnd: 0, wantClosedSet: false},
		{name: "retirement with env cleanup", policy: releaseRetirement, options: closeOptions{cleanupEnv: true}, wantEnd: 0, wantClosedSet: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newQueuePersistTestSession(t, t.TempDir())
			if tc.alreadyEnded {
				s.mu.Lock()
				s.sessionEndEmitted = true
				s.mu.Unlock()
			}
			before := s.State()
			got := observeRelease(t, s, tc.options, tc.policy)
			if got.err != nil {
				t.Fatalf("release error: %v", got.err)
			}
			if n := countKind(got.kinds, events.EventSessionEnd); n != tc.wantEnd {
				t.Fatalf("session end events = %d, want %d (kinds %v)", n, tc.wantEnd, got.kinds)
			}
			if tc.wantEnd == 1 && got.kinds[len(got.kinds)-1].Kind != events.EventSessionEnd {
				t.Fatalf("session end is not the last event: %v", got.kinds)
			}
			if !got.closing {
				t.Fatal("closing flag not set")
			}
			if !got.sessionEndLatched {
				t.Fatal("session end latch not set")
			}
			if transcriptAcceptsWrites(t, s) {
				t.Fatal("transcript still open after release")
			}
			if tc.wantClosedSet && got.state != SessionClosed {
				t.Fatalf("state = %s, want closed", got.state)
			}
			if !tc.wantClosedSet && got.state != before {
				t.Fatalf("retirement changed state %s -> %s", before, got.state)
			}
		})
	}
}

// TestTerminalCloseStillRunsSessionEndHookAndAnnounces pins releaseTerminal
// against the residency-only capacity and idle releases: an explicit close
// keeps its terminal contract, emitting session_closed and running the
// SessionEnd hook.
func TestTerminalCloseStillRunsSessionEndHookAndAnnounces(t *testing.T) {
	t.Parallel()
	runtime := newQueuePersistTestSession(t, t.TempDir())
	marker := installSessionEndMarkerHook(t, runtime)

	got := observeRelease(t, runtime, closeOptions{cleanupEnv: true}, releaseTerminal)
	if got.err != nil {
		t.Fatalf("terminal close error: %v", got.err)
	}
	if n := countKind(got.kinds, events.EventSessionEnd); n != 1 {
		t.Fatalf("terminal close emitted %d session end event(s), want 1: %v", n, got.kinds)
	}
	closed := false
	for _, ev := range got.kinds {
		if d, ok := ev.Data.(events.SessionEndData); ev.Kind == events.EventSessionEnd && ok && d.Reason == "session_closed" {
			closed = true
		}
	}
	if !closed {
		t.Fatalf("terminal close did not emit the session_closed boundary: %v", got.kinds)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("terminal close did not run the SessionEnd hook: %v", err)
	}
	if got.state != SessionClosed {
		t.Fatalf("terminal close state = %s, want closed", got.state)
	}
}

// TestRetirementReleaseTranscriptFaultKeepsTranscriptOpen pins the order
// between the transcript close and everything after it: a fault at the
// transcript-close boundary surfaces as the release error, the transcript is
// left open for the caller, and the stream still closes. A terminal pass
// never consults the fault.
func TestRetirementReleaseTranscriptFaultKeepsTranscriptOpen(t *testing.T) {
	injected := errors.New("injected transcript close fault")
	restore := setRetirementReleaseFault(func(point string) error {
		if point == "transcript_close" {
			return injected
		}
		return nil
	})
	t.Cleanup(restore)

	retired := newQueuePersistTestSession(t, t.TempDir())
	got := observeRelease(t, retired, closeOptions{}, releaseRetirement)
	if !errors.Is(got.err, injected) {
		t.Fatalf("release error = %v, want the injected fault", got.err)
	}
	if !transcriptAcceptsWrites(t, retired) {
		t.Fatal("transcript was closed despite the fault")
	}

	terminal := newQueuePersistTestSession(t, t.TempDir())
	got = observeRelease(t, terminal, closeOptions{cleanupEnv: true}, releaseTerminal)
	if got.err != nil {
		t.Fatalf("terminal close consulted the retirement fault: %v", got.err)
	}
	if transcriptAcceptsWrites(t, terminal) {
		t.Fatal("terminal close under fault left the transcript open")
	}
	if countKind(got.kinds, events.EventSessionEnd) != 1 {
		t.Fatalf("terminal close under fault lost its session end: %v", got.kinds)
	}
}
