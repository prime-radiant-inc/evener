package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testwait"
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

func closeBudgetWarnings(captured []events.SessionEvent) []events.WarningData {
	want := diagnostic.CloseBudgetInfo()
	var warnings []events.WarningData
	for _, warning := range warningEvents(captured) {
		if warning.Source == string(want.Source) && warning.Title == want.Title {
			warnings = append(warnings, warning)
		}
	}
	return warnings
}

// closeWithExpiredBudgetAndHeldJoins closes sess with a budget that expired
// spentBy ago while all three event-stream joins are held, returning the
// close-budget warnings the close emitted.
func closeWithExpiredBudgetAndHeldJoins(t *testing.T, sess *Session, spentBy time.Duration) []events.WarningData {
	t.Helper()
	eventsDone := captureSessionEvents(sess)

	// Hold all three event-stream joins so an already-spent budget abandons
	// every phase deterministically.
	sess.toolEventsWG.Add(1)
	sess.sendersWG.Add(1)
	sess.frontierEmitterWG.Add(1)
	t.Cleanup(func() {
		sess.toolEventsWG.Done()
		sess.sendersWG.Done()
		sess.frontierEmitterWG.Done()
	})

	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-spentBy))
	defer cancel()
	sess.close(ctx, closeOptions{})

	return closeBudgetWarnings(<-eventsDone)
}

// expireCloseAndReadCloseBudgetWarning closes sess with an already-spent
// close budget while all three event-stream joins are held, then returns the
// single close-budget warning the close produced.
func expireCloseAndReadCloseBudgetWarning(t *testing.T, sess *Session) events.WarningData {
	t.Helper()
	warnings := closeWithExpiredBudgetAndHeldJoins(t, sess, 100*time.Millisecond)
	if len(warnings) != 1 {
		t.Fatalf("close-budget warnings = %d, want exactly one: %+v", len(warnings), warnings)
	}
	return warnings[0]
}

func closeBudgetWarningTimestamp(t *testing.T, message string) time.Time {
	t.Helper()
	_, rest, found := strings.Cut(message, " at ")
	if !found {
		t.Fatalf("warning message %q has no timestamp", message)
	}
	stamp, _, found := strings.Cut(rest, ": ")
	if !found {
		t.Fatalf("warning message %q has no timestamp separator", message)
	}
	parsed, err := time.Parse(time.RFC3339, stamp)
	if err != nil {
		t.Fatalf("warning timestamp %q: %v", stamp, err)
	}
	return parsed
}

func TestJoinWithinCloseBudgetReportsWhetherJoinCompleted(t *testing.T) {
	t.Parallel()
	completed := make(chan struct{})
	close(completed)
	if ok := (&Session{}).joinWithinCloseBudget(context.Background(), completed); !ok {
		t.Fatal("joinWithinCloseBudget reported an abandoned join for a completed WaitGroup")
	}

	expired, cancel := context.WithCancel(context.Background())
	cancel()
	if ok := (&Session{}).joinWithinCloseBudget(expired, completed); !ok {
		t.Fatal("joinWithinCloseBudget let a spent budget beat a ready completion signal")
	}
	pending := make(chan struct{})
	if ok := (&Session{}).joinWithinCloseBudget(expired, pending); ok {
		t.Fatal("joinWithinCloseBudget reported completion under a spent budget")
	}
}

// An expired close budget that abandons several joins produces one actionable
// warning, not one card per join. The warning names the session, timestamp,
// and abandoned close phases; it points at the session event log, and is
// written to that log after the transcript has closed.
func TestCloseBudgetWarningIsOneActionableSessionLogEntry(t *testing.T) {
	t.Parallel()
	stateDir := realTempDirForTest(t)
	sess := newSession(t, withStateDir(stateDir))
	before := time.Now().UTC().Add(-time.Second)
	warning := expireCloseAndReadCloseBudgetWarning(t, sess)
	after := time.Now().UTC().Add(time.Second)

	if !strings.Contains(warning.Message, sess.ID()) {
		t.Fatalf("warning message %q does not name session %q", warning.Message, sess.ID())
	}
	if !strings.Contains(warning.Message, "late events may be dropped") {
		t.Fatalf("warning message %q does not say late events may be dropped", warning.Message)
	}
	stamp := closeBudgetWarningTimestamp(t, warning.Message)
	if stamp.Before(before) || stamp.After(after) {
		t.Fatalf("warning timestamp %s outside [%s, %s]", stamp, before, after)
	}
	for _, phase := range []string{"in-flight tool events", "detached event emitters", "recorded execution emitter"} {
		if !strings.Contains(warning.Message, phase) {
			t.Fatalf("warning message %q does not name close phase %q", warning.Message, phase)
		}
	}
	if warning.Title != "Session close budget expired" {
		t.Fatalf("warning title = %q, want Session close budget expired", warning.Title)
	}
	if warning.Source != string(diagnostic.CloseBudgetInfo().Source) {
		t.Fatalf("warning source = %q, want %q", warning.Source, diagnostic.CloseBudgetInfo().Source)
	}
	if warning.Code != events.WarningCodeSessionCloseBudget {
		t.Fatalf("warning code = %q, want %q", warning.Code, events.WarningCodeSessionCloseBudget)
	}
	if !strings.HasPrefix(warning.Hint, diagnostic.CloseBudgetInfo().Hint) {
		t.Fatalf("warning hint %q does not start with neutral close-budget guidance %q", warning.Hint, diagnostic.CloseBudgetInfo().Hint)
	}
	logPath := schema.SessionLogPath(stateDir, sess.ID())
	if !strings.Contains(warning.Hint, "was written to the session log at "+logPath+".") {
		t.Fatalf("warning hint %q does not point at session log %q", warning.Hint, logPath)
	}

	log := mustNewSessionLog(t, logPath)
	entries := log.Entries()
	if len(entries) == 0 {
		t.Fatalf("session log %s has no entries", logPath)
	}
	found := false
	for _, entry := range entries {
		if entry.Summary != warning.Message {
			continue
		}
		found = true
		if entry.Kind != "advisory" || entry.Action != "session_close_budget" || entry.Outcome != "failure" {
			t.Fatalf("close warning entry = %+v, want advisory/session_close_budget/failure", entry)
		}
		if !slices.Contains(entry.Failures, warning.Message) {
			t.Fatalf("close warning entry failures = %v, want %q", entry.Failures, warning.Message)
		}
		break
	}
	if !found {
		t.Fatalf("session log %s has no entry carrying %q: %+v", logPath, warning.Message, entries)
	}
}

// Exercise the real close event-stream path with earlier joins complete and
// the final join still held: one warning names only that abandoned phase and
// persists one advisory entry.
func TestCloseBudgetWarningNamesSingleAbandonedPhase(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sess := newSession(t, withStateDir(stateDir))
	eventsDone := captureSessionEvents(sess)
	sess.frontierEmitterWG.Add(1)
	t.Cleanup(sess.frontierEmitterWG.Done)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	sess.close(ctx, closeOptions{})

	warnings := closeBudgetWarnings(<-eventsDone)
	if len(warnings) != 1 {
		t.Fatalf("close-budget warnings = %d, want exactly one: %+v", len(warnings), warnings)
	}
	warning := warnings[0]
	if !strings.Contains(warning.Message, "stopped waiting for recorded execution emitter;") {
		t.Fatalf("single-phase message = %q, want only recorded execution emitter", warning.Message)
	}
	if strings.Contains(warning.Message, "in-flight tool events") || strings.Contains(warning.Message, "detached event emitters") {
		t.Fatalf("single-phase message = %q names phases that were not abandoned", warning.Message)
	}
	log := mustNewSessionLog(t, schema.SessionLogPath(stateDir, sess.ID()))
	entries := log.Entries()
	if len(entries) != 1 {
		t.Fatalf("session log entries = %d, want one: %+v", len(entries), entries)
	}
	if entries[0].Action != "session_close_budget" || entries[0].Summary != warning.Message {
		t.Fatalf("session log entry = %+v, want session_close_budget carrying the warning", entries[0])
	}
}

// When every join completes, no close-budget warning is emitted.
func TestCloseWithoutAbandonedJoinsEmitsNoCloseBudgetWarning(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withStateDir(t.TempDir()))
	eventsDone := captureSessionEvents(sess)

	sess.Close()

	if warnings := closeBudgetWarnings(<-eventsDone); len(warnings) != 0 {
		t.Fatalf("close with completed joins emitted close-budget warnings: %+v", warnings)
	}
}

// Teardown can spend the close budget before closeEventStream observes the
// joins. Groups that already drained must not be reported abandoned.
func TestDrainedEventJoinsAreNotAbandonedWhenTeardownSpendsBudget(t *testing.T) {
	budget := shortenCloseCascadeBudget(t, 50*time.Millisecond)
	sess := newSession(t, withStateDir(t.TempDir()))
	eventsDone := captureSessionEvents(sess)
	sess.cfg.testOnly.closeAfterDisposeSweepJoin = func() { time.Sleep(2 * budget) }

	sess.Close()

	if warnings := closeBudgetWarnings(<-eventsDone); len(warnings) != 0 {
		t.Fatalf("drained event joins reported abandoned after teardown spent budget: %+v", warnings)
	}
}

// A failed session-log write must not make the card claim the warning is
// written to the log: the warning still emits, says no entry was written, and
// carries the sanitized write failure.
func TestCloseBudgetWarningSurfacesSessionLogWriteFailure(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sess := newSession(t, withStateDir(stateDir))
	logPath := schema.SessionLogPath(stateDir, sess.ID())
	if err := os.MkdirAll(logPath, 0o755); err != nil {
		t.Fatalf("make session log path a directory: %v", err)
	}

	warning := expireCloseAndReadCloseBudgetWarning(t, sess)
	if !strings.HasPrefix(warning.Hint, diagnostic.CloseBudgetInfo().Hint) {
		t.Fatalf("Hint = %q, does not start with neutral close-budget guidance", warning.Hint)
	}
	if !strings.Contains(warning.Hint, "has no session log entry") {
		t.Fatalf("Hint = %q, want an honest not-written statement", warning.Hint)
	}
	if strings.Contains(warning.Hint, "was written to the session log at") {
		t.Fatalf("Hint = %q claims the failed log write succeeded", warning.Hint)
	}
	if !strings.Contains(warning.Hint, "The session log write failed: ") {
		t.Fatalf("Hint = %q does not surface the write failure", warning.Hint)
	}
	if strings.ContainsAny(warning.Hint, "\r\n\t") {
		t.Fatalf("Hint = %q carries raw control characters", warning.Hint)
	}
}

// A session without a state directory has nowhere to write the log: the hint
// must say so rather than claiming an entry exists.
func TestCloseBudgetWarningWithoutStateDirIsHonest(t *testing.T) {
	t.Parallel()
	sess := newSession(t)

	warning := expireCloseAndReadCloseBudgetWarning(t, sess)
	if !strings.HasPrefix(warning.Hint, diagnostic.CloseBudgetInfo().Hint) {
		t.Fatalf("Hint = %q, does not start with neutral close-budget guidance", warning.Hint)
	}
	if !strings.Contains(warning.Hint, "has no session log entry") {
		t.Fatalf("Hint = %q, want an honest not-written statement", warning.Hint)
	}
	if strings.Contains(warning.Hint, "was written to the session log at") {
		t.Fatalf("Hint = %q claims a log entry for a session with no state directory", warning.Hint)
	}
	if !strings.Contains(warning.Hint, "session has no state directory") {
		t.Fatalf("Hint = %q does not say why no log entry was written", warning.Hint)
	}
}

func TestAppendSessionLogWithinGraceBoundsStalledWrite(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	start := time.Now()
	err := appendSessionLogWithinGrace(start.Add(20*time.Millisecond), func() error {
		<-release
		return nil
	})
	if !errors.Is(err, errSessionLogAppendTimeout) {
		t.Fatalf("stalled append error = %v, want errSessionLogAppendTimeout", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("stalled append held close for %s, want it bounded near grace", elapsed)
	}

	sentinel := errors.New("write failed")
	if got := appendSessionLogWithinGrace(time.Now().Add(time.Second), func() error { return sentinel }); !errors.Is(got, sentinel) {
		t.Fatalf("append error = %v, want %v", got, sentinel)
	}
}

func TestAppendSessionLogWithinGracePastSharedCutoffIsSkipped(t *testing.T) {
	t.Parallel()
	called := false
	err := appendSessionLogWithinGrace(time.Now().Add(-time.Millisecond), func() error {
		called = true
		return nil
	})
	if !errors.Is(err, errSessionLogAppendSkipped) {
		t.Fatalf("past-cutoff append error = %v, want errSessionLogAppendSkipped", err)
	}
	if errors.Is(err, errSessionLogAppendTimeout) {
		t.Fatalf("past-cutoff append error = %v, want skipped rather than unconfirmed timeout", err)
	}
	if called {
		t.Fatal("past-cutoff append started work instead of reporting the append skipped")
	}
}

// Once an inherited close deadline plus the one-second grace cutoff has
// passed, a close warning reports that the append was skipped rather than
// claiming an unconfirmed entry or a written log entry.
func TestCloseBudgetWarningSkippedAfterSharedCutoff(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sess := newSession(t, withStateDir(stateDir))

	warnings := closeWithExpiredBudgetAndHeldJoins(t, sess, 2*time.Second)
	if len(warnings) != 1 {
		t.Fatalf("close-budget warnings = %d, want one: %+v", len(warnings), warnings)
	}
	logPath := schema.SessionLogPath(stateDir, sess.ID())
	hint := warnings[0].Hint
	if !strings.Contains(hint, "skipped because its grace period had already elapsed") || !strings.Contains(hint, "no entry was written") {
		t.Fatalf("Hint = %q, want skipped-append guidance explaining no entry was written", hint)
	}
	if strings.Contains(hint, "unconfirmed") || strings.Contains(hint, "check the session log") || strings.Contains(hint, "was written to the session log at") {
		t.Fatalf("Hint = %q sends the reader looking for an entry that cannot appear", hint)
	}
	if entries := mustNewSessionLog(t, logPath).Entries(); len(entries) != 0 {
		t.Fatalf("session log entries = %+v, want none after shared cutoff passed", entries)
	}
}

func TestCloseBudgetWarningHintDistinguishesTimeout(t *testing.T) {
	t.Parallel()
	const path = "/state/sessions/sess.log.jsonl"
	hint := closeBudgetWarningHint(path, fmt.Errorf("append session log: %w", errSessionLogAppendTimeout))
	if !strings.Contains(hint, "unconfirmed at the deadline") || !strings.Contains(hint, "check the session log at "+path) {
		t.Fatalf("timeout hint = %q, want unconfirmed-at-deadline guidance pointing at %q", hint, path)
	}
	if strings.Contains(hint, "write failed") || strings.Contains(hint, "has no session log entry") {
		t.Fatalf("timeout hint = %q claims the append failed or did not write an entry", hint)
	}
	skippedHint := closeBudgetWarningHint(path, fmt.Errorf("append session log: %w", errSessionLogAppendSkipped))
	if !strings.Contains(skippedHint, "skipped because its grace period had already elapsed") || !strings.Contains(skippedHint, "no entry was written") {
		t.Fatalf("skipped hint = %q, want skipped-append explanation", skippedHint)
	}
	if strings.Contains(skippedHint, "unconfirmed") || strings.Contains(skippedHint, "check the session log") {
		t.Fatalf("skipped hint = %q looks for an entry that cannot appear", skippedHint)
	}
}

// An interrupted turn's SESSION_END states the session's wire state, the same
// one a resting session reports, so a server that takes its state from the
// session's events alone shows work still waiting to run (a job notification
// that arrived during the turn) as active rather than idle.
func TestInterruptedSessionEndCarriesTheWireState(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	started := make(chan struct{}, 1)
	c.Register(newFakeAdapter("openai", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "1", Name: "slow", Arguments: json.RawMessage(`{}`)}},
		}}}
	}))
	sess := newSession(t, withClient(c), withDir(t.TempDir()), withConfig(SessionConfig{}))
	_ = sess.reg.Register(tool.RegisteredTool{
		Definition: llm.ToolDefinition{Name: "slow", Description: "Wait for cancellation."},
		Exec: func(ctx context.Context, _ execenv.ExecutionEnvironment, _ map[string]any) (any, error) {
			sess.enqueueJobNotification(delivery.JobNotification{JobID: "job_during_turn"})
			started <- struct{}{}
			<-ctx.Done()
			return "", ctx.Err()
		},
	})
	evs, mu, done := collectEvents(sess)
	outer, cancelOuter := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelOuter()
	turnCtx, cancelTurn := context.WithCancel(outer)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_, _ = sess.ProcessInput(turnCtx, "run", nil)
	}()
	select {
	case <-started:
	case <-outer.Done():
		t.Fatal("the tool never started")
	}
	cancelTurn()
	<-finished
	want := sess.WireState()
	sess.Close()
	<-done
	mu.Lock()
	defer mu.Unlock()
	for _, ev := range *evs {
		if d, ok := ev.Data.(events.SessionEndData); ok && d.Interrupted {
			if d.State != want || want != string(SessionProcessing) {
				t.Fatalf("interrupted SESSION_END state = %q, wire state %q; want both active with a notification waiting", d.State, want)
			}
			return
		}
	}
	t.Fatal("no interrupted SESSION_END")
}

// runningStartTurn accepts a turn/start, claims it, and incorporates its
// transcript, leaving the session in the state a turn that is actually running
// has: a durable ActiveTurnID and an incorporated pending execution that only
// completeClientMutationTurnWithState can settle.
func runningStartTurn(t *testing.T, sess *Session, clientMutationID, text string) string {
	t.Helper()
	started, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: clientMutationID,
		Input:            []appwire.InputItem{{Type: "text", Text: text}},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationStart(%q): %v", clientMutationID, err)
	}
	openAcceptedStart(t, sess)
	return started.Turn.ID
}

// openAcceptedStart claims the next accepted start and records its message.
func openAcceptedStart(t *testing.T, sess *Session) {
	t.Helper()
	claimed, ok, err := sess.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claimClientMutationStart: claimed=%#v ok=%v err=%v", claimed, ok, err)
	}
	if err := sess.acceptUserInput(
		withQueuedClientMutation(context.Background(), claimed),
		claimed.Text,
		claimed.Images,
		nil,
		false,
	); err != nil {
		t.Fatalf("incorporate start %q: %v", claimed.ClientMutationID, err)
	}
}

// TestInterruptStopsATurnItCannotName is Task 1's between-turn gap: the drain
// loop settled turn 1 (clearing the durable name) while a queued message keeps
// the session running, so no id any client holds names the turn that is over.
// Stop has to work anyway -- the user can see the session working.
func TestInterruptStopsATurnItCannotName(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()

	runningStartTurn(t, sess, "start-gap-turn-one", "first message")
	if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "queue-gap-follow-up",
		Input:            []appwire.InputItem{{Type: "text", Text: "second message"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	if err := sess.completeClientMutationTurn("start-gap-turn-one"); err != nil {
		t.Fatalf("completeClientMutationTurn: %v", err)
	}

	if got := sess.clientMutations.Snapshot().ActiveTurnID; got != "" {
		t.Fatalf("durable ActiveTurnID after the first turn settled = %q, want empty", got)
	}
	if got := sess.WireState(); got != string(SessionProcessing) {
		t.Fatalf("WireState in the gap = %q, want %q", got, SessionProcessing)
	}

	scopedCancels := 0
	response, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "interrupt-gap-session-scoped",
	}, func() { scopedCancels++ })
	if err != nil {
		t.Fatalf("interrupt in the gap: %v", err)
	}
	if scopedCancels != 1 {
		t.Fatalf("interrupt cancelled %d times, want 1", scopedCancels)
	}
	if response.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("interrupt disposition = %q, want applied", response.Receipt.Disposition)
	}
	snapshot := sess.clientMutations.Snapshot()
	if snapshot.InterruptFence != nil {
		t.Fatalf("interrupt left a fence: %#v", snapshot.InterruptFence)
	}
	record := snapshot.Journal["interrupt-gap-session-scoped"]
	if record.OperationState != mutationstore.OperationTerminal ||
		record.ExecutionState != "interrupted" {
		t.Fatalf("interrupt record = %#v", record)
	}
}

// TestInterruptFenceRecordsTheTurnItCancelled pins the half of the
// design that keeps admission.FinalizeInterrupt unchanged: the client does
// not supply a target, so the fence takes the id the durable store is holding
// and terminalizes exactly that turn's pending execution.
func TestInterruptFenceRecordsTheTurnItCancelled(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()

	turnID := runningStartTurn(t, sess, "start-named-turn", "running message")

	cancels := 0
	response, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "interrupt-named-session-scoped",
	}, func() { cancels++ })
	if err != nil {
		t.Fatalf("interrupt: %v", err)
	}
	if cancels != 1 {
		t.Fatalf("interrupt cancelled %d times, want 1", cancels)
	}
	if response.Receipt.TurnID != turnID {
		t.Fatalf("interrupt receipt turn = %q, want %q", response.Receipt.TurnID, turnID)
	}
	snapshot := sess.clientMutations.Snapshot()
	if snapshot.ActiveTurnID != "" || snapshot.InterruptFence != nil {
		t.Fatalf("post-interrupt state: active=%q fence=%#v", snapshot.ActiveTurnID, snapshot.InterruptFence)
	}
	target := snapshot.Journal["start-named-turn"]
	if target.OperationState != mutationstore.OperationTerminal || target.ExecutionState != "interrupted" {
		t.Fatalf("interrupted target record = %#v", target)
	}
	if _, pending := snapshot.PendingExecutions["start-named-turn"]; pending {
		t.Fatal("interrupted target remained a pending execution")
	}
}

// TestInterruptStopsAClaimedTurnBeforeTheSessionIsProcessing is kata vewa: the
// pre-turn window, which every turn passes through and in which Stop was
// refused.
//
// A turn/start is accepted and claimed -- the durable snapshot names the turn --
// and the daemon reports the thread active, so the composer draws a working
// session and offers Stop. The session itself has not entered SessionProcessing
// yet: it is still doing pre-turn work (slash-command expansion, which runs an
// inline shell span, is the widest instance). So WireState() reports a settled
// session, and a Stop pressed against a session the user can see working was
// rejected with "session is not processing".
//
// The precondition's own comment claimed it sampled "the fact the wire
// publishes as the thread's status". It did not: the daemon reports active off
// its own `processing` flag, which it holds across the whole of an input rather
// than only the model round, while this sampled the SESSION's state. The two
// disagree for the whole of pre-turn work.
//
// The rule this encodes: Stop is available whenever the session is not
// quiesced. A claimed turn is work in progress even before the model round
// starts, and cancelling it is exactly what the user asked for.
func TestInterruptStopsAClaimedTurnBeforeTheSessionIsProcessing(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()

	if _, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "start-claimed-not-yet-processing",
		Input:            []appwire.InputItem{{Type: "text", Text: "/park"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	claimed, ok, err := sess.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claimClientMutationStart: claimed=%#v ok=%v err=%v", claimed, ok, err)
	}

	// The window's two defining facts. Guarded so a change in either one turns
	// this into a visible premise failure rather than a silent pass.
	if got := sess.WireState(); got == string(SessionProcessing) {
		t.Fatalf("session WireState = %q: pre-turn work is over, so this test is no longer in the window it names", got)
	}
	claimedTurn := sess.clientMutations.Snapshot().ActiveTurnID
	if claimedTurn == "" {
		t.Fatal("no durable turn was claimed, so the daemon would not be publishing an active status here and there is nothing for Stop to cancel")
	}

	cancels := 0
	response, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "interrupt-claimed-not-yet-processing",
	}, func() { cancels++ })
	if err != nil {
		t.Fatalf("Stop during pre-turn work on claimed turn %s: %v", claimedTurn, err)
	}
	if cancels != 1 {
		t.Fatalf("Stop during pre-turn work cancelled %d times, want 1", cancels)
	}
	if response.Receipt.TurnID != claimedTurn {
		t.Fatalf("Stop receipt turn = %q, want the claimed turn %q", response.Receipt.TurnID, claimedTurn)
	}
}

// TestInterruptIsRefusedOnASettledSession keeps the escape hatch
// from being a blanket bypass: with nothing running there is nothing to stop,
// and an accepted interrupt would clear a turn identity out from under whatever
// claims it next.
func TestInterruptIsRefusedOnASettledSession(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()

	if got := sess.WireState(); got == string(SessionProcessing) {
		t.Fatalf("fresh session WireState = %q, want a settled state", got)
	}
	cancels := 0
	_, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "interrupt-settled-session-scoped",
	}, func() { cancels++ })
	if err == nil || !strings.Contains(err.Error(), "session is not processing") {
		t.Fatalf("interrupt on a settled session = %v, want session is not processing", err)
	}
	if cancels != 0 {
		t.Fatalf("refused interrupt cancelled %d times, want 0", cancels)
	}
	if fence := sess.clientMutations.Snapshot().InterruptFence; fence != nil {
		t.Fatalf("refused interrupt left a fence: %#v", fence)
	}
}

// TestInterruptRetryStopsNothingTwice is the property the rejected
// "just make expectedTurnId optional" shape could not hold. A retry of the same
// clientMutationId must replay the first interrupt's receipt, not cancel
// whatever turn happens to be running when the retry lands.
func TestInterruptRetryStopsNothingTwice(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()

	firstTurn := runningStartTurn(t, sess, "start-idempotence-one", "first message")
	interrupt := appwire.TurnInterruptParams{
		ClientMutationID: "interrupt-idempotence",
	}
	cancels := 0
	first, err := sess.InterruptClientMutation(context.Background(), interrupt, func() { cancels++ })
	if err != nil {
		t.Fatalf("first interrupt: %v", err)
	}
	if first.Receipt.TurnID != firstTurn {
		t.Fatalf("first interrupt receipt turn = %q, want %q", first.Receipt.TurnID, firstTurn)
	}

	secondTurn := runningStartTurn(t, sess, "start-idempotence-two", "second message")

	retry, err := sess.InterruptClientMutation(context.Background(), interrupt, func() { cancels++ })
	if err != nil {
		t.Fatalf("retried interrupt: %v", err)
	}
	if cancels != 1 {
		t.Fatalf("retried interrupt cancelled %d times, want 1", cancels)
	}
	if retry.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("retry disposition = %q, want replayed", retry.Receipt.Disposition)
	}
	if retry.Receipt.TurnID != firstTurn {
		t.Fatalf("retry receipt turn = %q, want the interrupted turn %q", retry.Receipt.TurnID, firstTurn)
	}
	snapshot := sess.clientMutations.Snapshot()
	if snapshot.ActiveTurnID != secondTurn {
		t.Fatalf("ActiveTurnID after the retry = %q, want the untouched second turn %q", snapshot.ActiveTurnID, secondTurn)
	}
	if snapshot.InterruptFence != nil {
		t.Fatalf("retry re-armed an interrupt fence: %#v", snapshot.InterruptFence)
	}
	survivor := snapshot.Journal["start-idempotence-two"]
	if survivor.OperationState == mutationstore.OperationTerminal {
		t.Fatalf("retry terminalized the second turn: %#v", survivor)
	}
}

// A mutation-named turn's interrupt marker is that turn's last record, so it
// must name the turn it cut short. The turn releases its durable name while it
// unwinds, before the outer loop appends the marker; without carrying the name
// across that release, activeTurnOwner answers for a turn that is already over
// and the marker is written with no owner.
func TestInterruptMarkerOfMutationNamedTurnCarriesTheTurn(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{})
	var once sync.Once
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	adapter := &agenttest.ScriptedAdapter{
		Provider: "openai",
		Responder: func(req llm.Request) llm.Response {
			once.Do(func() { close(entered) })
			<-ctx.Done()
			return llm.Response{Message: llm.Assistant("never")}
		},
	}
	client := llm.NewClient()
	client.Register(adapter)
	sess := newSession(t, withClient(client), withConfig(SessionConfig{
		StateDir: t.TempDir(),
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
		},
	}))
	defer sess.Close()
	drainSessionEvents(sess)
	if err := sess.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	queueOneMutation(t, sess, "cm-interrupt-marker", "interrupt me")

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _, _ = sess.ProcessPendingUserInput(ctx, nil)
	}()
	testwait.Receive(t, "the turn to reach the model", entered)
	cancel()
	testwait.Receive(t, "the interrupted turn to return", done)

	data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(sess.stateDir, sess.id), "")
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}
	owner := ""
	for _, entry := range data.Entries {
		if entry.Turn.Kind == schema.TurnUserInput {
			owner = entry.Turn.StableTurnID
		}
	}
	if owner == "" {
		t.Fatal("test setup: the turn wrote no named user input to belong to")
	}
	markers := 0
	for _, entry := range data.Entries {
		if entry.Turn.Kind != schema.TurnSteering || entry.Turn.SteeringKind != events.SteeringKindInterrupted {
			continue
		}
		markers++
		if entry.Turn.OwningTurnID != owner {
			t.Fatalf("the interrupt marker entry is owned by %q, want the turn it interrupted %q", entry.Turn.OwningTurnID, owner)
		}
	}
	if markers != 1 {
		t.Fatalf("interrupt markers in the transcript = %d, want 1", markers)
	}
}

// A Stop that finds no running turn is told apart from every other refused
// Stop, also when the journal replays the refusal.
func TestInterruptRefusalNamesTheMissingTurn(t *testing.T) {
	store, err := NewHeadlessClientMutationStore(t.TempDir(), identifier.MustNewSessionID(), HeadlessClientMutationConfig{})
	if err != nil {
		t.Fatal(err)
	}
	refusal := func(id string, err error) appwire.ErrorInfo {
		t.Helper()
		wire, ok := errors.AsType[appwire.WireError](err)
		data, _ := appwire.DecodedErrorData(wire.Data)
		if !ok || data.ClientMutationID != id || data.MutationOutcome != appwire.MutationOutcomeNotAccepted ||
			data.RetryDisposition != appwire.RetryDispositionNone {
			t.Fatalf("error = %#v, want %s refused", err, id)
		}
		return data.EvenerErrorInfo
	}
	info := func(id string, sample HeadlessInterruptSample) appwire.ErrorInfo {
		t.Helper()
		_, err := store.InterruptTurn(appwire.TurnInterruptParams{ClientMutationID: id}, sample)
		return refusal(id, err)
	}
	session := newQueuePersistTestSession(t, t.TempDir())
	defer session.Close()
	for range 2 {
		if got := info("idle", HeadlessInterruptSample{}); got != appwire.ErrorTurnNotRunning {
			t.Errorf("idle harness session: info = %s", got)
		}
		_, err := session.InterruptClientMutation(t.Context(), appwire.TurnInterruptParams{ClientMutationID: "idle"}, func() {
			t.Error("a Stop of an idle session canceled something")
		})
		if got := refusal("idle", err); got != appwire.ErrorTurnNotRunning {
			t.Errorf("idle session: info = %s", got)
		}
	}
	second := false
	_, err = store.InterruptTurn(appwire.TurnInterruptParams{ClientMutationID: "first"}, HeadlessInterruptSample{
		Running: true, SessionProcessing: true, ExecutionRunning: true, ExecutionTurnID: "turn",
		CancelAndWait: func() {
			second = true
			if got := info("second", HeadlessInterruptSample{Running: true}); got == appwire.ErrorTurnNotRunning {
				t.Errorf("Stop beside a pending one: info = %s", got)
			}
		},
	})
	if err != nil || !second {
		t.Fatalf("first Stop: %v, second sent: %v", err, second)
	}
}
