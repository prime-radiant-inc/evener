package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	"primeradiant.com/evener/agent/internal/clock"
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
//     (status.go).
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

// signalBlockingAdapter blocks a model call until the turn's context is
// cancelled, letting a test deliver cancellation at a known mid-turn point.
type signalBlockingAdapter struct {
	entered chan struct{}
	once    sync.Once
}

func newSignalBlockingAdapter() *signalBlockingAdapter {
	return &signalBlockingAdapter{entered: make(chan struct{})}
}

func (a *signalBlockingAdapter) Name() string { return "openai" }

func (a *signalBlockingAdapter) Complete(ctx context.Context, _ llm.Request) (llm.Response, error) {
	a.once.Do(func() { close(a.entered) })
	<-ctx.Done()
	return llm.Response{}, ctx.Err()
}

func (a *signalBlockingAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

type signalPreserveFixture struct {
	dir         string
	session     *Session
	adapter     *signalBlockingAdapter
	cancelSig   context.CancelFunc
	runCtx      context.Context
	started     appwire.TurnStartResponse
	mutationID  string
	processDone chan struct{}
	processErr  chan error
}

func newSignalPreserveFixture(t *testing.T) *signalPreserveFixture {
	t.Helper()
	dir := t.TempDir()
	signalCtx, cancelSig := context.WithCancel(context.Background())
	runCtx, cancelRun := context.WithCancel(signalCtx)
	runCtx = WithSignalShutdown(runCtx, signalCtx)
	cfg := minimalTestSessionConfig(t)
	cfg.LifetimeContext = runCtx
	cfg.AgentsDocPath = filepath.Join(t.TempDir(), "missing-AGENTS.md")
	adapter := newSignalBlockingAdapter()
	session := newSession(t, withConfig(cfg), withStateDir(dir), withDir(dir), withAdapter(adapter))
	f := &signalPreserveFixture{
		dir:         dir,
		session:     session,
		adapter:     adapter,
		cancelSig:   cancelSig,
		runCtx:      runCtx,
		mutationID:  "signal-turn",
		processDone: make(chan struct{}),
		processErr:  make(chan error, 1),
	}
	t.Cleanup(func() {
		cancelSig()
		cancelRun()
	})
	started, err := session.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: f.mutationID,
		Input:            []appwire.InputItem{{Type: "text", Text: "continue after restart"}},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	f.started = started
	return f
}

func (f *signalPreserveFixture) startTurn(turnCtx context.Context, t *testing.T) {
	t.Helper()
	go func() {
		defer close(f.processDone)
		_, ran, err := f.session.ProcessClientMutationStart(turnCtx, nil)
		if err == nil && !ran {
			err = errors.New("turn did not run")
		}
		f.processErr <- err
	}()
	testwait.Receive(t, "the model request to reach the provider", f.adapter.entered)
}

// TestSignalShutdownPreservesInterruptedClientTurnForRestore pins the
// supervisor-signal death class: the cancelled turn's durable client-mutation
// execution stays pending, leaves its transcript execution open, and is
// reclaimed by the replacement daemon from the ordinary restore path. The
// reclaimed turn completes normally and no longer blocks idle retirement.
func TestSignalShutdownPreservesInterruptedClientTurnForRestore(t *testing.T) {
	t.Parallel()
	f := newSignalPreserveFixture(t)
	f.startTurn(f.runCtx, t)
	f.cancelSig()
	err := testwait.Receive(t, "the cancelled turn to return", f.processErr)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled turn error = %v, want context.Canceled", err)
	}

	snapshot := f.session.clientMutations.Snapshot()
	pending, ok := snapshot.PendingExecutions[f.mutationID]
	if !ok {
		t.Fatalf("signal-cancelled turn was finalized instead of preserved: %+v", snapshot)
	}
	if pending.TurnID != f.started.Turn.ID || pending.Method != mutationstore.MethodStart || pending.ExecutionState != "incorporated" {
		t.Fatalf("preserved pending = %+v, want the in-flight turn %q incorporated", pending, f.started.Turn.ID)
	}
	if snapshot.ActiveTurnID != f.started.Turn.ID {
		t.Fatalf("ActiveTurnID = %q, want the preserved turn %q", snapshot.ActiveTurnID, f.started.Turn.ID)
	}
	record := snapshot.Journal[f.mutationID]
	if record.OperationState == mutationstore.OperationTerminal {
		t.Fatalf("journal record was finalized: %+v", record)
	}

	f.session.CloseForShutdown()
	_, entries, _, err := transcriptview.ReadTranscript(context.Background(), schema.SessionTranscriptPath(f.dir, f.session.ID()), f.dir)
	if err != nil {
		t.Fatalf("read transcript after shutdown: %v", err)
	}
	if !transcript.ExecutionTurns(slices.All(entries))[f.started.Turn.ID] {
		t.Fatal("preserved turn's transcript execution was closed at shutdown")
	}
	for _, entry := range entries {
		turn := entry.Turn
		if turn.TurnID == f.started.Turn.ID && turn.Kind == schema.TurnCompletion {
			t.Fatalf("preserved turn recorded a completion at shutdown: %+v", turn)
		}
		if turn.Kind == schema.TurnSteering && turn.OwningTurnID == f.started.Turn.ID {
			t.Fatalf("preserved turn recorded an interrupt steering marker at shutdown: %+v", turn)
		}
	}

	meta, err := schema.LoadSessionMeta(f.dir, f.session.ID())
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", func(llm.Request) llm.Response {
		return agenttest.FinalResponse("reclaimed")
	}))
	registerTestSessionNamer(client)
	profile := withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2"))
	restored, err := RestoreSessionFromMetaWithConfig(client, profile, execenv.NewLocalExecutionEnvironment(f.dir), meta, RestoreSessionConfig{
		StateDir: f.dir,
		testOnly: sharingHostProbe(testConfig{skipGitSnapshot: true}),
	})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	t.Cleanup(restored.Close)
	if got := restored.admission.RecoveredTurnID(); got != f.started.Turn.ID {
		t.Fatalf("recoveredTurnID = %q, want %q", got, f.started.Turn.ID)
	}
	if runnableID, runnable := restored.runnableClientMutationStartTurnID(); !runnable || runnableID != f.started.Turn.ID {
		t.Fatalf("runnable preserved turn = %q/%v, want %q runnable", runnableID, runnable, f.started.Turn.ID)
	}
	_, ran, err := restored.ProcessClientMutationStart(context.Background(), nil)
	if err != nil || !ran {
		t.Fatalf("reclaim ran %v err %v, want preserved turn %q to run", ran, err, f.started.Turn.ID)
	}
	settled := restored.clientMutations.Snapshot()
	if len(settled.PendingExecutions) != 0 || settled.ActiveTurnID != "" {
		t.Fatalf("reclaimed turn did not settle: %+v", settled)
	}
	record = settled.Journal[f.mutationID]
	if record.OperationState != mutationstore.OperationTerminal {
		t.Fatalf("reclaimed journal record = %+v, want terminal", record)
	}
	_, entries, _, err = transcriptview.ReadTranscript(context.Background(), schema.SessionTranscriptPath(f.dir, restored.ID()), f.dir)
	if err != nil {
		t.Fatalf("read transcript after reclaim: %v", err)
	}
	if transcript.ExecutionTurns(slices.All(entries))[f.started.Turn.ID] {
		t.Fatalf("reclaimed turn %q is still open after completion", f.started.Turn.ID)
	}
	if restored.clientMutations.RetirementInputPending() {
		t.Fatal("completed reclaimed turn still blocks idle retirement")
	}
	controller, err := NewRetirementController(0, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	if err := controller.AttachRoot(restored); err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
	claim, state, err := controller.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("idle retirement after reclaimed turn = claim %v err %v snapshot %+v", claim, err, state)
	}
	_ = controller.Abort(claim, "prepare_failed")
}

// TestExplicitStopStillFinalizesUnderSignalMarkedContext pins the other side of
// the split: an explicit Stop's own cancellation settles the turn and its
// interrupt fence even though the daemon carries the signal-shutdown marker.
func TestExplicitStopStillFinalizesUnderSignalMarkedContext(t *testing.T) {
	t.Parallel()
	f := newSignalPreserveFixture(t)
	turnCtx, cancelTurn := context.WithCancel(f.runCtx)
	defer cancelTurn()
	f.startTurn(turnCtx, t)
	var cancelOnce sync.Once
	_, stopErr := f.session.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "explicit-stop",
	}, func() {
		cancelOnce.Do(func() {
			cancelTurn()
			<-f.processDone
		})
	})
	if stopErr != nil {
		t.Fatalf("InterruptClientMutation: %v", stopErr)
	}
	err := testwait.Receive(t, "the stopped turn to return", f.processErr)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("stopped turn returned %v, want context.Canceled", err)
	}
	snapshot := f.session.clientMutations.Snapshot()
	if len(snapshot.PendingExecutions) != 0 || snapshot.ActiveTurnID != "" || snapshot.InterruptFence != nil {
		t.Fatalf("explicit Stop left durable work unsettled: %+v", snapshot)
	}
	record := snapshot.Journal[f.mutationID]
	if record.OperationState != mutationstore.OperationTerminal || record.ExecutionState != "interrupted" {
		t.Fatalf("explicit Stop record = %+v, want terminal interrupted", record)
	}
}

// newDisposeCloseTestSession builds a minimal session for the dispose-vs-close
// protocol tests (spec §P1 test 15). It runs no turn; only the lifecycle
// concurrency primitives are exercised.
func newDisposeCloseTestSession(t *testing.T) *Session {
	t.Helper()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("done") }))
	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	return sess
}

// closeJoinArrivalWindow bounds how long a broken Close may take to walk past an
// in-flight dispose/sweep and reach the post-join seam. With either Wait()
// deleted, Close reaches the seam in microseconds on this minimal session (no
// delegates, no subagents, no env teardown before the seam), so this leaves
// well over two orders of magnitude of margin against goroutine scheduling
// jitter. It is dead time only on the green path: a correct Close parks at the
// join and never reaches the seam while the work is held, so phase 1 always
// waits the full window before phase 2 releases the work. The bound is a
// tripwire only — the synchronization mechanism is the seam channel, not time
// (kata 0t1y: "Close has not returned yet" is unfalsifiable when Close blocks
// on a join, so the join is observed from inside the closing goroutine at the
// point immediately after both Wait() calls return).
const closeJoinArrivalWindow = time.Second

// closeJoinHangGuard is the generous tripwire ceiling on the phases that await
// a real completion signal (the seam channel, the dispose/sweep release, or
// Close's return). Every step here is in-process with no I/O, so these only
// fire on a genuine hang, never on scheduler contention under a loaded suite.
// It is a tripwire only — the synchronization mechanism is the seam channel,
// not time (docs/developing-evener/testing.md Flakes and Timeouts; kata 0t1y).
const closeJoinHangGuard = 30 * time.Second

// TestSession_Close_JoinsInFlightDispose is spec test 15(a): an in-flight
// dispose op admitted before Close (holding disposeWG) must block Close()'s
// drain until it releases. Close cancels the turn ctx, then joins, then drains.
//
// The proof is a POSITIVE observation taken on the closing goroutine at the
// closeAfterDisposeSweepJoin seam — the point in Close() immediately AFTER
// disposeWG.Wait() and sweepWG.Wait() have returned — not by watching Close
// fail to return. "Close has not returned yet" is unfalsifiable here (kata
// 0t1y): Close's post-join teardown (tree stop, drain, env cleanup) takes
// nonzero time, so a test that only checks Close has not returned at the
// instant the dispose holder observes the ctx cancel stays green with the join
// deleted — Close simply proceeds through the missing Wait and returns a few
// microseconds later. Observing Close at the post-join seam, with the dispose
// demonstrably still in flight, turns the red/green question into a positive
// fact: a Close that reached the seam before the dispose released walked past
// the join.
func TestSession_Close_JoinsInFlightDispose(t *testing.T) {
	t.Parallel()
	sess := newDisposeCloseTestSession(t)

	releaseDispose := make(chan struct{})
	disposeReleased := make(chan struct{})
	// seamArrived is buffered so the seam never blocks Close; seamRelease is
	// what holds Close at the seam long enough for the test to assert ordering.
	seamArrived := make(chan struct{}, 1)
	seamRelease := make(chan struct{})
	sess.cfg.testOnly.closeAfterDisposeSweepJoin = func() {
		select {
		case seamArrived <- struct{}{}:
		default:
		}
		<-seamRelease
	}

	// Admit an in-flight dispose op and hold it on releaseDispose so it cannot
	// release disposeWG until the test decides. beginDispose's Add happens
	// before Close()'s Wait (the goroutine starts after the admission).
	started := make(chan struct{})
	admitted := make(chan bool, 1)
	go func() {
		ok := sess.beginDispose()
		admitted <- ok
		close(started)
		if !ok {
			return
		}
		<-releaseDispose
		sess.endDispose()
		close(disposeReleased)
	}()
	<-started
	if !<-admitted {
		t.Fatal("beginDispose refused admission before closing")
	}

	closeDone := make(chan struct{})
	go func() {
		sess.Close()
		close(closeDone)
	}()

	// Phase 1 (red detection): if disposeWG.Wait() were deleted, Close would
	// proceed to the seam while the dispose is still held. A seam arrival here
	// is the failure; the bound is a tripwire only.
	select {
	case <-seamArrived:
		close(seamRelease)
		<-closeDone
		t.Fatal("Close passed the dispose/sweep join while an in-flight dispose was still held (disposeWG.Wait() missing or ineffective)")
	case <-time.After(closeJoinArrivalWindow):
		// Correct: Close is parked at disposeWG.Wait() and has not reached the seam.
	}

	// Phase 2 (positive confirmation): release the dispose. Close's join
	// returns and Close reaches the seam, where the dispose is now
	// demonstrably done.
	close(releaseDispose)
	select {
	case <-seamArrived:
		// Correct: Close reached the post-join seam after the dispose released.
	case <-time.After(closeJoinHangGuard):
		close(seamRelease)
		t.Fatal("Close never reached the post-dispose/sweep join after the in-flight dispose released")
	}
	// The dispose released strictly before Close reached the seam (it is what
	// unblocked the join), so confirm that ordering.
	select {
	case <-disposeReleased:
	case <-time.After(closeJoinHangGuard):
		close(seamRelease)
		t.Fatal("in-flight dispose never released its WaitGroup admission")
	}
	close(seamRelease)

	select {
	case <-closeDone:
		// Correct: once the join drained, Close proceeded through teardown.
	case <-time.After(closeJoinHangGuard):
		t.Fatal("Close did not return after the in-flight dispose released and the join completed")
	}
}

// TestSession_Close_JoinsInFlightSweep is spec test 15(a) for the sweep join:
// an in-flight P3 open-pass residue sweep (holding sweepWG) must block
// Close()'s drain until it releases. Same 0t1y positive-observation pattern
// as the dispose test, observing at the post-join seam so deleting
// sweepWG.Wait() reliably turns this red. The sweep is registered directly on
// sweepWG (mirroring fireOpenLaneResidueSweep's Add idiom) so the Add happens
// before Close()'s Wait without the full timer/local-env machinery; only the
// join's behavior is under test, not the sweep's git work.
func TestSession_Close_JoinsInFlightSweep(t *testing.T) {
	t.Parallel()
	sess := newDisposeCloseTestSession(t)

	releaseSweep := make(chan struct{})
	sweepReleased := make(chan struct{})
	seamArrived := make(chan struct{}, 1)
	seamRelease := make(chan struct{})
	sess.cfg.testOnly.closeAfterDisposeSweepJoin = func() {
		select {
		case seamArrived <- struct{}{}:
		default:
		}
		<-seamRelease
	}

	// Register an in-flight sweep on sweepWG and hold it on releaseSweep. The
	// Add happens before Close()'s Wait because Close starts after this.
	sess.sweepWG.Add(1)
	go func() {
		<-releaseSweep
		sess.sweepWG.Done()
		close(sweepReleased)
	}()

	closeDone := make(chan struct{})
	go func() {
		sess.Close()
		close(closeDone)
	}()

	// Phase 1 (red detection): if sweepWG.Wait() were deleted, Close would
	// proceed to the seam while the sweep is still held.
	select {
	case <-seamArrived:
		close(seamRelease)
		<-closeDone
		t.Fatal("Close passed the dispose/sweep join while an in-flight sweep was still held (sweepWG.Wait() missing or ineffective)")
	case <-time.After(closeJoinArrivalWindow):
		// Correct: Close is parked at sweepWG.Wait() and has not reached the seam.
	}

	// Phase 2 (positive confirmation): release the sweep; Close reaches the seam.
	close(releaseSweep)
	select {
	case <-seamArrived:
		// Correct: Close reached the post-join seam after the sweep released.
	case <-time.After(closeJoinHangGuard):
		close(seamRelease)
		t.Fatal("Close never reached the post-dispose/sweep join after the in-flight sweep released")
	}
	select {
	case <-sweepReleased:
	case <-time.After(closeJoinHangGuard):
		close(seamRelease)
		t.Fatal("in-flight sweep never released its WaitGroup admission")
	}
	close(seamRelease)

	select {
	case <-closeDone:
	case <-time.After(closeJoinHangGuard):
		t.Fatal("Close did not return after the in-flight sweep released and the join completed")
	}
}

// TestSession_beginDispose_RefusedAfterClosing is spec test 15(b): once close
// has set `closing`, no new dispose op may be admitted.
func TestSession_beginDispose_RefusedAfterClosing(t *testing.T) {
	t.Parallel()
	sess := newDisposeCloseTestSession(t)
	sess.Close()
	if sess.beginDispose() {
		t.Fatal("beginDispose admitted a dispose op after the session closed")
	}
}

// TestSession_Close_ConcurrentCallsSafe is spec test 15(d): overlapping Close()
// calls remain safe (closeOnce) even with the restructured set-flag → cancel →
// join → drain preamble.
func TestSession_Close_ConcurrentCallsSafe(t *testing.T) {
	t.Parallel()
	sess := newDisposeCloseTestSession(t)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			sess.Close()
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(closeJoinHangGuard):
		t.Fatal("concurrent Close() calls deadlocked")
	}
}

// TestTurnEndsProcessReachesChildSessions: children are built from the
// parent's own toSnapshot (delegate_runtime describe, subagents' frozen
// descriptor), so the flag has to ride the snapshot to reach them. Its json
// tag alone is inert — SessionConfig persists through ConfigSnapshot, not
// directly. A delegate of a one-shot run dies with the same process, so it
// needs the same answer.
func TestTurnEndsProcessReachesChildSessions(t *testing.T) {
	t.Parallel()
	parent := SessionConfig{TurnEndsProcess: true}
	child := configFromSnapshot(parent.toSnapshot().Clone())
	if !child.TurnEndsProcess {
		t.Error("TurnEndsProcess did not survive the parent->child snapshot: a delegate of a one-shot run would not know its process dies with the turn")
	}
}

// TestRestoreTakesTurnEndsProcessFromTheRestoringProcess: whether the process
// outlives the turn belongs to whoever is restoring the session, not to the
// session on disk. The same session id resumed by one-shot `evener run` dies
// with its turn; resumed by the daemon it does not. So restore REPLACES the
// persisted value rather than inheriting it — otherwise a run-created session
// resumed under serve would treat background jobs as dying with the turn.
func TestRestoreTakesTurnEndsProcessFromTheRestoringProcess(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		persisted bool
		restorer  bool
	}{
		{name: "serve resuming a one-shot session", persisted: true, restorer: false},
		{name: "one-shot resuming a serve session", persisted: false, restorer: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := llm.NewClient()
			client.Register(&fakeAdapter{name: "openai"})
			meta := schema.SessionMeta{
				ID:        "01KTURNENDSPROCESS000000000",
				ProfileID: "openai",
				Model:     "gpt-5.2",
				Config:    schema.ConfigSnapshot{TurnEndsProcess: tt.persisted, NonInteractive: true},
			}
			sess, err := RestoreSessionFromMetaWithConfig(
				client,
				NewOpenAIProfile("gpt-5.2"),
				execenv.NewLocalExecutionEnvironment(t.TempDir()),
				meta,
				RestoreSessionConfig{StateDir: t.TempDir(), TurnEndsProcess: tt.restorer},
			)
			if err != nil {
				t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
			}
			t.Cleanup(sess.Close)
			if got := sess.cfg.TurnEndsProcess; got != tt.restorer {
				t.Fatalf("restored TurnEndsProcess = %v, want the restoring process's %v (persisted was %v)", got, tt.restorer, tt.persisted)
			}
		})
	}
}

// TestAskResponderAttachedIsLiveOnly: a responder belongs to the process that
// attached it, not to the session. The flag offers ask_user in this process,
// never reaches the snapshot, and leaves the persisted NonInteractive as the
// session set it, so a resumed session is exactly what a plain run saves.
func TestAskResponderAttachedIsLiveOnly(t *testing.T) {
	t.Parallel()
	cfg := SessionConfig{NonInteractive: true, AskResponderAttached: true}
	if cfg.noOneToAsk() {
		t.Error("a session with a responder attached reports nobody to ask")
	}
	snap := cfg.toSnapshot()
	if !snap.NonInteractive {
		t.Error("attaching a responder changed the persisted NonInteractive")
	}
	if configFromSnapshot(snap.Clone()).AskResponderAttached {
		t.Error("AskResponderAttached survived the snapshot; a resume would think a responder is attached")
	}
	if !(&SessionConfig{NonInteractive: true}).noOneToAsk() {
		t.Error("a non-interactive session with no responder reports someone to ask")
	}
}

// TestRestoreKeepsPersistedNonInteractive: restore takes NonInteractive from
// the snapshot whoever restores, so a serve-created interactive session
// resumed once by one-shot `evener run` is still interactive under serve.
func TestRestoreKeepsPersistedNonInteractive(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		persisted bool
		oneShot   bool
		want      bool
	}{
		{name: "one-shot resuming an interactive session", persisted: false, oneShot: true, want: false},
		{name: "one-shot resuming a non-interactive session", persisted: true, oneShot: true, want: true},
		{name: "serve resuming an interactive session", persisted: false, oneShot: false, want: false},
		{name: "serve resuming a non-interactive session", persisted: true, oneShot: false, want: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := llm.NewClient()
			client.Register(&fakeAdapter{name: "openai"})
			meta := schema.SessionMeta{
				ID:        "01KONESHOTNONINTERACTIVE000",
				ProfileID: "openai",
				Model:     "gpt-5.2",
				Config:    schema.ConfigSnapshot{NonInteractive: tt.persisted},
			}
			sess, err := RestoreSessionFromMetaWithConfig(
				client,
				NewOpenAIProfile("gpt-5.2"),
				execenv.NewLocalExecutionEnvironment(t.TempDir()),
				meta,
				RestoreSessionConfig{StateDir: t.TempDir(), TurnEndsProcess: tt.oneShot},
			)
			if err != nil {
				t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
			}
			t.Cleanup(sess.Close)
			if got := sess.cfg.NonInteractive; got != tt.want {
				t.Fatalf("restored NonInteractive = %v, want %v (persisted %v, one-shot restorer %v)", got, tt.want, tt.persisted, tt.oneShot)
			}
		})
	}
}

// TestFrozenDescriptorTakesTurnEndsProcessFromTheLiveParent pins the third
// path, which the drain-guidance attempt missed: a stable delegate restarted
// from its frozen descriptor. The descriptor's snapshot answers "what was this
// delegate asked to be"; process lifetime belongs to the process now hosting
// it. A descriptor frozen during a one-shot run and restarted under serve must
// not carry true into the daemon, nor false the other way.
func TestFrozenDescriptorTakesTurnEndsProcessFromTheLiveParent(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		frozen bool
		parent bool
	}{
		{name: "one-shot descriptor restarted under serve", frozen: true, parent: false},
		{name: "serve descriptor restarted under one-shot", frozen: false, parent: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			frozenConfig := SessionConfig{TurnEndsProcess: tt.frozen, NonInteractive: true}.toSnapshot()
			parentCfg := SessionConfig{TurnEndsProcess: tt.parent}
			got := subagentConfigFromFrozenDescriptor(frozenConfig, parentCfg)
			if got.TurnEndsProcess != tt.parent {
				t.Fatalf("frozen-descriptor TurnEndsProcess = %v, want the live parent's %v (frozen was %v)", got.TurnEndsProcess, tt.parent, tt.frozen)
			}
			if !got.NonInteractive {
				t.Fatal("frozen-descriptor merge dropped a descriptor-scoped field; the helper must still start from the snapshot")
			}
		})
	}
}

func TestFrozenDescriptorTakesLifetimeContextFromLiveParent(t *testing.T) {
	t.Parallel()
	owner, cancelOwner := context.WithCancel(context.Background())
	got := subagentConfigFromFrozenDescriptor(
		SessionConfig{NonInteractive: true}.toSnapshot(),
		SessionConfig{LifetimeContext: owner},
	)
	if got.LifetimeContext == nil {
		t.Fatal("frozen delegate dropped the live parent's lifetime context")
	}
	cancelOwner()
	select {
	case <-got.LifetimeContext.Done():
	default:
		t.Fatal("frozen delegate lifetime outlived the live parent")
	}
}

// One-shot sessions (TurnEndsProcess) drop the tools whose only reader is a
// later session. The prompt sections and the advertised tool list read the
// registry, so this test checks all three views agree.
func TestOneShotOmitsCeremonyTools(t *testing.T) {
	t.Parallel()
	ceremonyTools := oneShotCeremonyToolNames

	t.Run("one-shot omits notes and URL tools", func(t *testing.T) {
		t.Parallel()
		s := newSession(t, withConfig(SessionConfig{
			TurnEndsProcess: true,
			AgentsDocPath:   filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
		}))
		advertised := toolNameSetFromDefinitions(s.ToolDefinitions())
		for _, name := range ceremonyTools {
			if s.reg.Get(name) != nil {
				t.Errorf("registry still has %q under TurnEndsProcess=true", name)
			}
			if advertised[name] {
				t.Errorf("advertised tools still include %q under TurnEndsProcess=true", name)
			}
		}
		if s.reg.Get("manage_worktree") == nil {
			t.Error("registry omitted manage_worktree under TurnEndsProcess=true")
		}
		if !advertised["manage_worktree"] {
			t.Error("advertised tools omitted manage_worktree under TurnEndsProcess=true")
		}

		data, _ := s.buildPromptData(s.env)
		for _, name := range ceremonyTools {
			if data.HasTool(name) {
				t.Errorf("promptData.HasTool(%q) = true under TurnEndsProcess=true", name)
			}
		}
		if !data.HasTool("manage_worktree") {
			t.Error("promptData.HasTool(\"manage_worktree\") = false under TurnEndsProcess=true")
		}

		prompt, warning, _ := s.renderSystemPrompt(s.env)
		if warning != "" {
			t.Fatalf("renderSystemPrompt: %s", warning)
		}
		if strings.Contains(prompt, "\n## Session links\n") {
			t.Error("prompt renders ## Session links although no URL tool is callable")
		}
		body := operationalPromptBody(t, prompt)
		if strings.Contains(body, "|---|---|") {
			t.Errorf("operational prompt renders a table with no rows:\n%s", body)
		}
		if strings.Contains(body, "notes_agent_set") {
			t.Errorf("operational prompt mentions omitted tool notes_agent_set:\n%s", body)
		}
		if strings.Contains(prompt, "\n## Memory\n") {
			t.Error("prompt renders ## Memory when memory is unconfigured")
		}
	})

	t.Run("one-shot keeps memory finishing guidance when memory saves are enabled", func(t *testing.T) {
		t.Parallel()
		withoutMemory := newSession(t, withConfig(SessionConfig{
			TurnEndsProcess: true,
			AgentsDocPath:   filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
		}))
		withoutPrompt, warning, _ := withoutMemory.renderSystemPrompt(withoutMemory.env)
		if warning != "" {
			t.Fatalf("renderSystemPrompt (no memory): %s", warning)
		}
		withoutBody := operationalPromptBody(t, withoutPrompt)

		s := newSession(t, withConfig(SessionConfig{
			TurnEndsProcess: true,
			MemoryStateRoot: t.TempDir(),
			MemoryProjectID: "oneshot-ceremony",
			AgentsDocPath:   filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
		}))
		data, _ := s.buildPromptData(s.env)
		if !data.MemorySaves {
			t.Fatal("fixture precondition: MemorySaves = false, want true")
		}
		prompt, warning, _ := s.renderSystemPrompt(s.env)
		if warning != "" {
			t.Fatalf("renderSystemPrompt: %s", warning)
		}
		body := operationalPromptBody(t, prompt)
		if !strings.Contains(prompt, "\n## Memory\n") {
			t.Error("prompt omitted ## Memory although MemorySaves=true")
		}
		if strings.Contains(body, "notes_agent_set") {
			t.Errorf("operational prompt mentions omitted tool notes_agent_set:\n%s", body)
		}
		if body == withoutBody {
			t.Errorf("operational prompt did not add memory-save guidance when MemorySaves=true:\n%s", body)
		}
	})

	t.Run("persistent session keeps notes and URL tools", func(t *testing.T) {
		t.Parallel()
		s := newSession(t, withConfig(SessionConfig{
			TurnEndsProcess: false,
			AgentsDocPath:   filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
		}))
		advertised := toolNameSetFromDefinitions(s.ToolDefinitions())
		for _, name := range ceremonyTools {
			if s.reg.Get(name) == nil {
				t.Errorf("registry missing %q under TurnEndsProcess=false", name)
			}
			if !advertised[name] {
				t.Errorf("advertised tools missing %q under TurnEndsProcess=false", name)
			}
		}
		prompt, warning, _ := s.renderSystemPrompt(s.env)
		if warning != "" {
			t.Fatalf("renderSystemPrompt: %s", warning)
		}
		if !strings.Contains(prompt, "\n## Session links\n") {
			t.Error("prompt missing ## Session links under TurnEndsProcess=false")
		}
		body := operationalPromptBody(t, prompt)
		if !strings.Contains(body, "notes_agent_set") {
			t.Errorf("operational prompt missing notes_agent_set guidance under TurnEndsProcess=false:\n%s", body)
		}
	})
}

// The whiteboard guidance must teach the call's real shape. An aside like
// `(Now: done)` reads like a field name, and models reach for {Now: ...} /
// {text} / {notes} objects the schema rejects.
func TestOperationalPromptTeachesWhiteboardShape(t *testing.T) {
	t.Parallel()
	s := newSession(t, withConfig(SessionConfig{
		TurnEndsProcess: false,
		AgentsDocPath:   filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	}))
	prompt, warning, _ := s.renderSystemPrompt(s.env)
	if warning != "" {
		t.Fatalf("renderSystemPrompt: %s", warning)
	}
	body := operationalPromptBody(t, prompt)
	if !strings.Contains(body, "notes_agent_set") {
		t.Fatalf("operational prompt missing notes_agent_set guidance:\n%s", body)
	}
	if !strings.Contains(body, "single `content` string") {
		t.Errorf("whiteboard guidance must teach the single `note` string shape, got:\n%s", body)
	}
	if strings.Contains(body, "Now: done") {
		t.Errorf("whiteboard guidance still teaches the `Now: done` aside that reads like a field name, got:\n%s", body)
	}
}

// A one-shot session keeps manage_worktree, whose handler resolves the
// repository on every call. The launch snapshot must resolve symlinks too so a
// --dir symlink into a checkout reports IsGitRepo=true and renders <git> and git guidance.
func TestOneShotWorktreeToolFollowsResolvedCheckout(t *testing.T) {
	t.Parallel()

	repoDir := t.TempDir()
	initGitRepo(t, repoDir)
	subDir := filepath.Join(repoDir, "nested", "workspace")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	link := filepath.Join(t.TempDir(), "link-into-checkout")
	if err := os.Symlink(subDir, link); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	oneShot := func(t *testing.T, dir string, snapshot bool) *Session {
		t.Helper()
		opts := []sessionOpt{
			withDir(dir),
			withConfig(SessionConfig{
				TurnEndsProcess: true,
				AgentsDocPath:   filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
			}),
		}
		if snapshot {
			opts = append(opts, withEnvironmentSnapshot())
		}
		return newSession(t, opts...)
	}

	repoBody := operationalPromptBody(t, renderPromptChecked(t, oneShot(t, repoDir, true)))
	nonRepoBody := operationalPromptBody(t, renderPromptChecked(t, oneShot(t, t.TempDir(), true)))

	t.Run("symlink into a checkout keeps manage_worktree", func(t *testing.T) {
		t.Parallel()
		s := oneShot(t, link, false)
		if s.envInfo.IsGitRepo {
			t.Fatal("fixture precondition: the lexical launch snapshot claims a repository, so this case cannot prove symlink resolution")
		}
		if s.reg.Get("manage_worktree") == nil {
			t.Fatal("manage_worktree omitted although the working directory resolves into a checkout through a symlink")
		}
		if !toolNameSetFromDefinitions(s.ToolDefinitions())["manage_worktree"] {
			t.Fatal("advertised tools omit manage_worktree although the directory resolves into a checkout")
		}
	})

	t.Run("confirmed non-repository keeps manage_worktree and renders Safety", func(t *testing.T) {
		t.Parallel()
		s := oneShot(t, t.TempDir(), true)
		if s.envInfo.IsGitRepo {
			t.Fatal("non-repository directory reported IsGitRepo=true")
		}
		if s.reg.Get("manage_worktree") == nil {
			t.Fatal("manage_worktree omitted although its handler would serve a task that runs git init")
		}
		if !toolNameSetFromDefinitions(s.ToolDefinitions())["manage_worktree"] {
			t.Fatal("advertised tools omit manage_worktree in a confirmed non-repository")
		}
		data, _ := s.buildPromptData(s.env)
		if data.IsGitRepo {
			t.Fatal("promptData.IsGitRepo = true for a non-repository directory")
		}
		prompt := renderPromptChecked(t, s)
		if strings.Contains(prompt, "<git>") {
			t.Error("prompt renders <git> in a confirmed non-repository")
		}
		if got := operationalPromptBody(t, prompt); got == repoBody {
			t.Errorf("non-repository operational prompt matched repository prompt:\n%s", got)
		}
	})

	t.Run("symlinked --dir into a checkout reports a repository", func(t *testing.T) {
		t.Parallel()
		s := oneShot(t, link, true)
		if !s.envInfo.IsGitRepo {
			t.Fatal("launch snapshot missed the checkout behind the symlinked --dir")
		}
		if s.reg.Get("manage_worktree") == nil {
			t.Fatal("manage_worktree omitted although the working directory resolves into a checkout")
		}
		data, _ := s.buildPromptData(s.env)
		if !data.IsGitRepo {
			t.Fatal("promptData.IsGitRepo = false for a symlinked --dir into a checkout")
		}
		prompt := renderPromptChecked(t, s)
		if !strings.Contains(prompt, "<git>") || !strings.Contains(prompt, "</git>") {
			t.Error("prompt is missing <git> although the directory resolves into a checkout")
		}
		linkBody := operationalPromptBody(t, prompt)
		if linkBody != repoBody {
			t.Errorf("symlinked checkout operational prompt differed from real checkout:\nlink:\n%s\nrepo:\n%s", linkBody, repoBody)
		}
		if linkBody == nonRepoBody {
			t.Errorf("symlinked checkout operational prompt omitted git guidance:\n%s", linkBody)
		}
	})

	t.Run("real checkout keeps manage_worktree and Git and safety", func(t *testing.T) {
		t.Parallel()
		s := oneShot(t, repoDir, true)
		if !s.envInfo.IsGitRepo {
			t.Fatal("fixture precondition: launch snapshot did not detect the repository")
		}
		if s.reg.Get("manage_worktree") == nil {
			t.Fatal("manage_worktree omitted inside a real checkout")
		}
		prompt := renderPromptChecked(t, s)
		if !strings.Contains(prompt, "<git>") || !strings.Contains(prompt, "</git>") {
			t.Error("prompt is missing <git> inside a real checkout")
		}
		if got := operationalPromptBody(t, prompt); got == nonRepoBody {
			t.Errorf("real checkout operational prompt omitted git guidance:\n%s", got)
		}
	})

	t.Run("persistent session keeps manage_worktree outside a repository", func(t *testing.T) {
		t.Parallel()
		s := newSession(t, withDir(t.TempDir()), withConfig(SessionConfig{
			TurnEndsProcess: false,
			AgentsDocPath:   filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
		}))
		if s.reg.Get("manage_worktree") == nil {
			t.Fatal("manage_worktree omitted under TurnEndsProcess=false")
		}
	})
}

// manage_worktree spends nothing on a directory that is not a repository, and
// its handler resolves git on each call. A task in a fresh directory can run
// git init and then use it, and a resumed one-shot session can retire the
// isolated delegate lanes its saved run left behind.
func TestOneShotKeepsWorktreeToolOutsideCheckout(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	launched := newSession(t, withDir(stateDir), withSteps(repeatFinalResponse(4, "ok")...), withConfig(SessionConfig{
		StateDir:        stateDir,
		TurnEndsProcess: true,
		AgentsDocPath:   filepath.Join(stateDir, "AGENTS.md"),
		testOnly:        testConfig{skipGitSnapshot: true, noSyncJobStore: true},
	}))
	if launched.reg.Get("manage_worktree") == nil {
		t.Fatal("fresh one-shot session outside a checkout omitted manage_worktree, so git init could not lead to a worktree")
	}
	sendOneUserInput(t, launched, "start")
	id := launched.ID()
	launched.Close()

	resumed := restoreQueuePersistTestSessionWith(t, stateDir, id, RestoreSessionConfig{
		TurnEndsProcess: true,
		testOnly:        launched.cfg.testOnly,
	})
	t.Cleanup(resumed.Close)
	if resumed.reg.Get("manage_worktree") == nil {
		t.Fatal("resumed one-shot session dropped manage_worktree, so its saved delegate lanes cannot be unlocked or disposed")
	}
}

// One-shot roots and one-shot subagents have no session link list and must omit
// ## Session links entirely, while persistent roots and persistent subagents
// keep their respective ## Session links sections.
func TestOneShotSessionLinksHeadingOmitted(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name            string
		isSubagent      bool
		turnEndsProcess bool
		wantHeading     bool
	}{
		{"one-shot root", false, true, false},
		{"one-shot subagent", true, true, false},
		{"persistent root", false, false, true},
		{"persistent subagent", true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			parent := newSession(t, withDir(t.TempDir()), withConfig(SessionConfig{
				TurnEndsProcess:  tc.turnEndsProcess,
				MaxSubagentDepth: 2,
				StateDir:         t.TempDir(),
				AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
				testOnly:         testConfig{skipGitSnapshot: true, noSyncJobStore: true},
			}))
			target := parent
			if tc.isSubagent {
				prepared := prepareStableChild(t, parent, delegateArgs{Task: "task"})
				target = prepared.sub.sess
				t.Cleanup(target.Close)
			}
			data, _ := target.buildPromptData(target.env)
			checkPromptInput(t, "IsSubagent", data.IsSubagent, tc.isSubagent)
			checkPromptInput(t, "TurnEndsProcess", data.TurnEndsProcess, tc.turnEndsProcess)

			prompt, warning, _ := target.renderSystemPrompt(target.env)
			if warning != "" {
				t.Fatalf("renderSystemPrompt: %s", warning)
			}
			gotHeading := strings.Contains(prompt, "\n## Session links\n")
			if gotHeading != tc.wantHeading {
				t.Errorf("prompt contains ## Session links = %v, want %v", gotHeading, tc.wantHeading)
			}
		})
	}
}

func sendAndSettleDelegate(t *testing.T, owner *Session, delegateID, message string) delegateSendOutcome {
	t.Helper()
	outcome := (delegateRuntime{owner: owner}).send(context.Background(), delegateID, message, 60_000)
	settleSendDelivery(t, owner, outcome)
	return outcome
}

func repeatFakeStep(n int, fn func(llm.Request) llm.Response) []func(llm.Request) llm.Response {
	out := make([]func(llm.Request) llm.Response, n)
	for i := range out {
		out[i] = fn
	}
	return out
}

func hasUserPromptSubstring(msgs []llm.Message, substr string) bool {
	for _, m := range msgs {
		if m.Role != llm.RoleUser {
			continue
		}
		for _, p := range m.Content {
			if p.Kind == llm.ContentText && strings.Contains(p.Text, substr) {
				return true
			}
		}
	}
	return false
}

func TestOneShotDefaultDelegateRegainsNotesOnPersistentResume(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		agentType string
	}{
		{name: "implicit default", agentType: ""},
		{name: "explicit default", agentType: "default"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			workspace := t.TempDir()
			stateDir := realTempDirForTest(t)
			agentsDoc := filepath.Join(t.TempDir(), "no-personal-AGENTS.md")
			testOnly := testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true, sandboxProber: bwrapCapableProber(workspace), disableDelegateIdleRelease: true}

			var mu sync.Mutex
			oneShotToolsBySession := map[string]map[string]bool{}
			oneShotClient := llm.NewClient()
			oneShotClient.Register(newFakeAdapter("openai", repeatFakeStep(16, func(req llm.Request) llm.Response {
				mu.Lock()
				oneShotToolsBySession[req.SessionID] = toolNameSetFromDefinitions(req.Tools)
				mu.Unlock()
				return agenttest.FinalResponse("oneshot child done")
			})...))
			oneShotProfile := withTestSessionNamer(oneShotClient, NewOpenAIProfile("gpt-5.2"))

			root, err := NewSession(oneShotClient, oneShotProfile, execenv.NewLocalExecutionEnvironment(workspace), SessionConfig{
				StateDir:         stateDir,
				MaxSubagentDepth: 2,
				ForceRealIO:      true,
				AgentsDocPath:    agentsDoc,
				TurnEndsProcess:  true,
				testOnly:         testOnly,
			})
			if err != nil {
				t.Fatalf("NewSession: %v", err)
			}
			created := root.createDelegate(context.Background(), delegateArgs{
				Task:                "initial oneshot work",
				AgentType:           tc.agentType,
				DelegationAllowance: new(0),
			})
			if created.Err != nil {
				t.Fatalf("createDelegate: %v", created.Err)
			}
			awaitTreeQuiesced(t, root)

			mu.Lock()
			oneShotChildReqTools := oneShotToolsBySession[created.ChildSessionID]
			mu.Unlock()
			for _, omitted := range oneShotCeremonyToolNames {
				if oneShotChildReqTools[omitted] {
					t.Errorf("one-shot delegate request advertised %q while TurnEndsProcess=true", omitted)
				}
			}
			child := root.getSub(created.ChildSessionID)
			if child == nil || child.sess == nil {
				t.Fatalf("missing child session %q", created.ChildSessionID)
			}
			for _, omitted := range oneShotCeremonyToolNames {
				if child.sess.reg.Get(omitted) != nil {
					t.Errorf("one-shot delegate registry retained %q while TurnEndsProcess=true", omitted)
				}
			}
			desc := delegateAggregateSnapshot(t, root.delegateController, created.DelegateID).Descriptor
			for _, omitted := range oneShotCeremonyToolNames {
				if hasString(desc.ToolNameCeiling, omitted) {
					t.Errorf("one-shot delegate descriptor.ToolNameCeiling included %q: %v", omitted, desc.ToolNameCeiling)
				}
			}

			meta := root.Meta()
			if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
				t.Fatalf("SaveSessionMeta: %v", err)
			}
			root.Close()

			const noteSentinel = "whiteboard-sentinel-7621"
			var (
				resumedTools      map[string]bool
				sawNotesSetResult bool
				sawNotesReadBody  string
			)
			resumeClient := llm.NewClient()
			resumeClient.Register(newFakeAdapter("openai", repeatFakeStep(8, func(req llm.Request) llm.Response {
				mu.Lock()
				if resumedTools == nil {
					resumedTools = toolNameSetFromDefinitions(req.Tools)
				}
				mu.Unlock()
				var sawNotesReadResult bool
				for _, m := range req.Messages {
					for _, p := range m.Content {
						if p.Kind != llm.ContentToolResult || p.ToolResult == nil {
							continue
						}
						switch p.ToolResult.Name {
						case "notes_agent_set":
							if p.ToolResult.IsError {
								t.Errorf("notes_agent_set failed on resumed delegate: %v", p.ToolResult.Content)
							}
							sawNotesSetResult = true
						case "notes_read":
							sawNotesReadResult = true
							if p.ToolResult.IsError {
								t.Errorf("notes_read failed on resumed delegate: %v", p.ToolResult.Content)
							}
							sawNotesReadBody, _ = p.ToolResult.Content.(string)
						}
					}
				}
				if !sawNotesSetResult {
					args, _ := json.Marshal(map[string]any{"content": noteSentinel, "intent": "record delegate whiteboard status"})
					return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{
						Kind:     llm.ContentToolCall,
						ToolCall: &llm.ToolCallData{ID: "call-notes-set", Name: "notes_agent_set", Arguments: args},
					}}}}
				}
				if !sawNotesReadResult {
					args, _ := json.Marshal(map[string]any{"intent": "verify delegate whiteboard status"})
					return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{
						Kind:     llm.ContentToolCall,
						ToolCall: &llm.ToolCallData{ID: "call-notes-read", Name: "notes_read", Arguments: args},
					}}}}
				}
				return agenttest.FinalResponse("resumed persistent child done")
			})...))
			resumeProfile := withTestSessionNamer(resumeClient, NewOpenAIProfile("gpt-5.2"))

			resumedRoot, err := RestoreSessionFromMetaWithConfig(resumeClient, resumeProfile, execenv.NewLocalExecutionEnvironment(workspace), meta, RestoreSessionConfig{
				StateDir:        stateDir,
				ForceRealIO:     true,
				AgentsDocPath:   agentsDoc,
				TurnEndsProcess: false,
				testOnly:        testOnly,
			})
			if err != nil {
				t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
			}
			t.Cleanup(resumedRoot.Close)
			for _, rootTool := range oneShotCeremonyToolNames {
				if resumedRoot.reg.Get(rootTool) == nil {
					t.Fatalf("resumed persistent root missing %q", rootTool)
				}
			}

			outcome := sendAndSettleDelegate(t, resumedRoot, created.DelegateID, "continue in persistent mode")
			if outcome.result.Err != nil {
				t.Fatalf("delegate_send on persistent resume: %v", outcome.result.Err)
			}
			if outcome.result.Status != "completed" {
				t.Fatalf("delegate_send status = %q, want completed (reason=%q)", outcome.result.Status, outcome.result.Reason)
			}
			for _, want := range []string{"notes_agent_set", "notes_read"} {
				if !resumedTools[want] {
					t.Errorf("resumed persistent default delegate request omitted %q", want)
				}
			}
			for _, forbidden := range []string{"urls_add", "urls_remove", "ask_user"} {
				if resumedTools[forbidden] {
					t.Errorf("resumed persistent default delegate unexpectedly gained protected tool %q", forbidden)
				}
			}
			if !sawNotesSetResult || !strings.Contains(sawNotesReadBody, noteSentinel) {
				t.Errorf("resumed delegate whiteboard update/read failed: set=%v read=%q", sawNotesSetResult, sawNotesReadBody)
			}
			resumedChild := resumedRoot.getSub(created.ChildSessionID)
			if resumedChild == nil || resumedChild.sess == nil {
				t.Fatalf("missing resumed child session %q", created.ChildSessionID)
			}
			if got := resumedChild.sess.Meta().AgentNote; got != noteSentinel {
				t.Errorf("resumed delegate persisted AgentNote = %q, want %q", got, noteSentinel)
			}
		})
	}

	t.Run("one-shot resume keeps notes tools omitted", func(t *testing.T) {
		t.Parallel()
		workspace := t.TempDir()
		stateDir := realTempDirForTest(t)
		agentsDoc := filepath.Join(t.TempDir(), "no-personal-AGENTS.md")
		testOnly := testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true, sandboxProber: bwrapCapableProber(workspace), disableDelegateIdleRelease: true}

		client := llm.NewClient()
		var mu sync.Mutex
		toolsSeen := map[string]bool{}
		client.Register(newFakeAdapter("openai", repeatFakeStep(16, func(req llm.Request) llm.Response {
			mu.Lock()
			toolsSeen = toolNameSetFromDefinitions(req.Tools)
			mu.Unlock()
			return agenttest.FinalResponse("done")
		})...))
		profile := withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2"))
		root, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(workspace), SessionConfig{
			StateDir:         stateDir,
			MaxSubagentDepth: 2,
			ForceRealIO:      true,
			AgentsDocPath:    agentsDoc,
			TurnEndsProcess:  true,
			testOnly:         testOnly,
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		created := root.createDelegate(context.Background(), delegateArgs{Task: "oneshot", DelegationAllowance: new(0)})
		if created.Err != nil {
			t.Fatalf("createDelegate: %v", created.Err)
		}
		awaitTreeQuiesced(t, root)
		meta := root.Meta()
		if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
			t.Fatalf("SaveSessionMeta: %v", err)
		}
		root.Close()

		resumedRoot, err := RestoreSessionFromMetaWithConfig(client, profile, execenv.NewLocalExecutionEnvironment(workspace), meta, RestoreSessionConfig{
			StateDir:        stateDir,
			ForceRealIO:     true,
			AgentsDocPath:   agentsDoc,
			TurnEndsProcess: true,
			testOnly:        testOnly,
		})
		if err != nil {
			t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
		}
		t.Cleanup(resumedRoot.Close)

		outcome := sendAndSettleDelegate(t, resumedRoot, created.DelegateID, "continue one-shot")
		if outcome.result.Err != nil {
			t.Fatalf("delegate_send: %v", outcome.result.Err)
		}
		mu.Lock()
		got := toolsSeen
		mu.Unlock()
		for _, omitted := range oneShotCeremonyToolNames {
			if got[omitted] {
				t.Errorf("one-shot resumed default delegate exposed %q", omitted)
			}
		}
	})

	t.Run("nested default grandchild regains notes tools on persistent resume", func(t *testing.T) {
		t.Parallel()
		workspace := t.TempDir()
		stateDir := realTempDirForTest(t)
		agentsDoc := filepath.Join(t.TempDir(), "no-personal-AGENTS.md")
		testOnly := testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true, sandboxProber: bwrapCapableProber(workspace), disableDelegateIdleRelease: true}

		var mu sync.Mutex
		var grandchildDelegateID, grandchildSessionID string
		var grandchildResumedTools map[string]bool
		var oneShotGrandchildReqTools map[string]bool
		childSpawned := false
		childResumedGrandchild := false
		client := llm.NewClient()
		client.Register(newFakeAdapter("openai", repeatFakeStep(32, func(req llm.Request) llm.Response {
			mu.Lock()
			gid := grandchildDelegateID
			gsid := grandchildSessionID
			resumed := childResumedGrandchild
			mu.Unlock()
			if hasUserPromptSubstring(req.Messages, "coordinator child") || hasUserPromptSubstring(req.Messages, "resume child and grandchild") {
				for _, m := range req.Messages {
					for _, p := range m.Content {
						if p.Kind == llm.ContentToolResult && p.ToolResult != nil && p.ToolResult.Name == "delegate" {
							var out struct {
								DelegateID     string `json:"delegate_id"`
								ChildSessionID string `json:"child_session_id"`
							}
							if text, _ := p.ToolResult.Content.(string); json.Unmarshal([]byte(text), &out) == nil && out.DelegateID != "" {
								mu.Lock()
								grandchildDelegateID = out.DelegateID
								grandchildSessionID = out.ChildSessionID
								gid = out.DelegateID
								gsid = out.ChildSessionID
								mu.Unlock()
							}
						}
					}
				}
				mu.Lock()
				alreadySpawned := childSpawned
				if !alreadySpawned {
					childSpawned = true
				}
				mu.Unlock()
				if !alreadySpawned {
					args, _ := json.Marshal(map[string]any{
						"prompt":               "nested default grandchild",
						"agent_type":           "default",
						"delegation_allowance": 0,
						"intent":               "spawn nested default grandchild",
					})
					return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{
						Kind:     llm.ContentToolCall,
						ToolCall: &llm.ToolCallData{ID: "call-nested-delegate", Name: "delegate", Arguments: args},
					}}}}
				}
				if gid != "" && !resumed && hasUserPromptSubstring(req.Messages, "resume child and grandchild") {
					mu.Lock()
					childResumedGrandchild = true
					mu.Unlock()
					args, _ := json.Marshal(map[string]any{
						"to":          gid,
						"content":     "continue grandchild in persistent mode",
						"max_wait_ms": 60_000,
						"intent":      "resume grandchild in persistent mode",
					})
					return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{
						Kind:     llm.ContentToolCall,
						ToolCall: &llm.ToolCallData{ID: "call-nested-send", Name: "delegate_send", Arguments: args},
					}}}}
				}
			}
			if hasUserPromptSubstring(req.Messages, "nested default grandchild") && (gsid == "" || req.SessionID == gsid) {
				mu.Lock()
				if !resumed {
					oneShotGrandchildReqTools = toolNameSetFromDefinitions(req.Tools)
				} else {
					grandchildResumedTools = toolNameSetFromDefinitions(req.Tools)
				}
				mu.Unlock()
			}
			return agenttest.FinalResponse("done")
		})...))
		profile := withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2"))
		root, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(workspace), SessionConfig{
			StateDir:         stateDir,
			MaxSubagentDepth: 3,
			ForceRealIO:      true,
			AgentsDocPath:    agentsDoc,
			TurnEndsProcess:  true,
			testOnly:         testOnly,
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		childRes := root.createDelegate(context.Background(), delegateArgs{
			Task:                "coordinator child",
			AgentType:           "default",
			DelegationAllowance: new(1),
		})
		if childRes.Err != nil {
			t.Fatalf("create child: %v", childRes.Err)
		}
		awaitTreeQuiesced(t, root)
		mu.Lock()
		gDelegate := grandchildDelegateID
		gotOneShotGrandchild := oneShotGrandchildReqTools
		mu.Unlock()
		if gDelegate == "" {
			t.Fatal("child did not create nested default grandchild during one-shot run")
		}
		for _, omitted := range oneShotCeremonyToolNames {
			if gotOneShotGrandchild[omitted] {
				t.Errorf("one-shot default grandchild retained %q", omitted)
			}
		}

		meta := root.Meta()
		if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
			t.Fatalf("SaveSessionMeta: %v", err)
		}
		root.Close()

		resumedRoot, err := RestoreSessionFromMetaWithConfig(client, profile, execenv.NewLocalExecutionEnvironment(workspace), meta, RestoreSessionConfig{
			StateDir:        stateDir,
			ForceRealIO:     true,
			AgentsDocPath:   agentsDoc,
			TurnEndsProcess: false,
			testOnly:        testOnly,
		})
		if err != nil {
			t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
		}
		t.Cleanup(resumedRoot.Close)

		childSend := sendAndSettleDelegate(t, resumedRoot, childRes.DelegateID, "resume child and grandchild")
		if childSend.result.Err != nil {
			t.Fatalf("resume child: %v", childSend.result.Err)
		}
		awaitTreeQuiesced(t, resumedRoot)
		mu.Lock()
		gotTools := grandchildResumedTools
		mu.Unlock()
		if len(gotTools) == 0 {
			t.Fatal("grandchild never ran on persistent resume")
		}
		for _, want := range []string{"notes_agent_set", "notes_read"} {
			if !gotTools[want] {
				t.Errorf("resumed persistent default grandchild omitted %q", want)
			}
		}
	})
}

func TestOneShotDelegatePersistentResumePreservesRestrictions(t *testing.T) {
	t.Parallel()

	resumeRestoredChildTools := func(t *testing.T, configureRoot func(*SessionConfig), spawn func(*Session) (delegateID, childID string)) map[string]bool {
		t.Helper()
		workspace := t.TempDir()
		stateDir := realTempDirForTest(t)
		agentsDoc := filepath.Join(t.TempDir(), "no-personal-AGENTS.md")
		testOnly := testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true, sandboxProber: bwrapCapableProber(workspace), disableDelegateIdleRelease: true}

		client := llm.NewClient()
		var mu sync.Mutex
		toolsBySession := map[string]map[string]bool{}
		client.Register(newFakeAdapter("openai", repeatFakeStep(16, func(req llm.Request) llm.Response {
			mu.Lock()
			toolsBySession[req.SessionID] = toolNameSetFromDefinitions(req.Tools)
			mu.Unlock()
			return agenttest.FinalResponse("done")
		})...))
		profile := withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2"))
		cfg := SessionConfig{
			StateDir:         stateDir,
			MaxSubagentDepth: 3,
			ForceRealIO:      true,
			AgentsDocPath:    agentsDoc,
			TurnEndsProcess:  true,
			testOnly:         testOnly,
		}
		if configureRoot != nil {
			configureRoot(&cfg)
		}
		root, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(workspace), cfg)
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		delegateID, childID := spawn(root)
		meta := root.Meta()
		if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
			t.Fatalf("SaveSessionMeta: %v", err)
		}
		root.Close()

		resumedRoot, err := RestoreSessionFromMetaWithConfig(client, profile, execenv.NewLocalExecutionEnvironment(workspace), meta, RestoreSessionConfig{
			StateDir:        stateDir,
			ForceRealIO:     true,
			AgentsDocPath:   agentsDoc,
			TurnEndsProcess: false,
			testOnly:        testOnly,
		})
		if err != nil {
			t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
		}
		t.Cleanup(resumedRoot.Close)
		mu.Lock()
		delete(toolsBySession, childID)
		mu.Unlock()

		outcome := sendAndSettleDelegate(t, resumedRoot, delegateID, "continue after resume")
		if outcome.result.Err != nil {
			t.Fatalf("delegate_send: %v", outcome.result.Err)
		}
		mu.Lock()
		defer mu.Unlock()
		return toolsBySession[childID]
	}

	for _, role := range []string{"explorer", "subagent"} {
		t.Run("role "+role+" keeps notes tools excluded", func(t *testing.T) {
			t.Parallel()
			got := resumeRestoredChildTools(t, nil, func(root *Session) (string, string) {
				res := root.createDelegate(context.Background(), delegateArgs{
					Task:                "role task",
					AgentType:           role,
					DelegationAllowance: new(0),
				})
				if res.Err != nil {
					t.Fatalf("createDelegate(%s): %v", role, res.Err)
				}
				awaitTreeQuiesced(t, root)
				return res.DelegateID, res.ChildSessionID
			})
			for _, forbidden := range []string{"notes_agent_set", "notes_read"} {
				if got[forbidden] {
					t.Errorf("%s role unexpectedly gained %q on persistent resume", role, forbidden)
				}
			}
		})
	}

	t.Run("parent deniedToolNames preserves explicit notes_agent_set exclusion", func(t *testing.T) {
		t.Parallel()
		got := resumeRestoredChildTools(t, func(cfg *SessionConfig) {
			cfg.spawn.deniedToolNames = []string{"notes_agent_set"}
		}, func(root *Session) (string, string) {
			res := root.createDelegate(context.Background(), delegateArgs{
				Task:                "parent denied notes_agent_set",
				AgentType:           "default",
				DelegationAllowance: new(0),
			})
			if res.Err != nil {
				t.Fatalf("createDelegate: %v", res.Err)
			}
			awaitTreeQuiesced(t, root)
			return res.DelegateID, res.ChildSessionID
		})
		if got["notes_agent_set"] {
			t.Error("default delegate gained parent-denied notes_agent_set on persistent resume")
		}
		if !got["notes_read"] {
			t.Error("default delegate failed to regain non-denied notes_read on persistent resume")
		}
	})

	t.Run("parent allowedToolNames preserves notes exclusion", func(t *testing.T) {
		t.Parallel()
		got := resumeRestoredChildTools(t, func(cfg *SessionConfig) {
			cfg.spawn.allowedToolNames = []string{"read_file", "delegate", "communicate"}
		}, func(root *Session) (string, string) {
			res := root.createDelegate(context.Background(), delegateArgs{
				Task:                "parent restricted allowlist",
				AgentType:           "default",
				DelegationAllowance: new(0),
			})
			if res.Err != nil {
				t.Fatalf("createDelegate: %v", res.Err)
			}
			awaitTreeQuiesced(t, root)
			return res.DelegateID, res.ChildSessionID
		})
		for _, forbidden := range []string{"notes_agent_set", "notes_read"} {
			if got[forbidden] {
				t.Errorf("default delegate under restricted allowedToolNames gained %q on persistent resume", forbidden)
			}
		}
	})

	t.Run("parent toolNameCeiling preserves notes exclusion", func(t *testing.T) {
		t.Parallel()
		got := resumeRestoredChildTools(t, func(cfg *SessionConfig) {
			cfg.spawn.toolNameCeiling = []string{"read_file", "delegate", "communicate"}
		}, func(root *Session) (string, string) {
			res := root.createDelegate(context.Background(), delegateArgs{
				Task:                "parent restricted ceiling",
				AgentType:           "default",
				DelegationAllowance: new(0),
			})
			if res.Err != nil {
				t.Fatalf("createDelegate: %v", res.Err)
			}
			awaitTreeQuiesced(t, root)
			return res.DelegateID, res.ChildSessionID
		})
		for _, forbidden := range []string{"notes_agent_set", "notes_read"} {
			if got[forbidden] {
				t.Errorf("default delegate under restricted toolNameCeiling gained %q on persistent resume", forbidden)
			}
		}
	})

	t.Run("subagent parent spawning default grandchild preserves parent tool restriction", func(t *testing.T) {
		t.Parallel()
		workspace := t.TempDir()
		stateDir := realTempDirForTest(t)
		agentsDoc := filepath.Join(t.TempDir(), "no-personal-AGENTS.md")
		testOnly := testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true, sandboxProber: bwrapCapableProber(workspace), disableDelegateIdleRelease: true}

		client := llm.NewClient()
		var mu sync.Mutex
		toolsBySession := map[string]map[string]bool{}
		var grandchildDelegateID, grandchildSessionID string
		parentSpawned := false
		parentResumedGrandchild := false
		client.Register(newFakeAdapter("openai", repeatFakeStep(32, func(req llm.Request) llm.Response {
			mu.Lock()
			toolsBySession[req.SessionID] = toolNameSetFromDefinitions(req.Tools)
			gid := grandchildDelegateID
			resumed := parentResumedGrandchild
			mu.Unlock()
			if hasUserPromptSubstring(req.Messages, "restricted parent") || hasUserPromptSubstring(req.Messages, "resume parent and grandchild") {
				for _, m := range req.Messages {
					for _, p := range m.Content {
						if p.Kind == llm.ContentToolResult && p.ToolResult != nil && p.ToolResult.Name == "delegate" {
							var out struct {
								DelegateID     string `json:"delegate_id"`
								ChildSessionID string `json:"child_session_id"`
							}
							if text, _ := p.ToolResult.Content.(string); json.Unmarshal([]byte(text), &out) == nil && out.DelegateID != "" {
								mu.Lock()
								grandchildDelegateID = out.DelegateID
								grandchildSessionID = out.ChildSessionID
								gid = out.DelegateID
								mu.Unlock()
							}
						}
					}
				}
				mu.Lock()
				alreadySpawned := parentSpawned
				if !alreadySpawned {
					parentSpawned = true
				}
				mu.Unlock()
				if !alreadySpawned {
					args, _ := json.Marshal(map[string]any{
						"prompt":               "default grandchild",
						"agent_type":           "default",
						"delegation_allowance": 0,
						"intent":               "spawn default grandchild",
					})
					return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{
						Kind:     llm.ContentToolCall,
						ToolCall: &llm.ToolCallData{ID: "call-sub-nested-delegate", Name: "delegate", Arguments: args},
					}}}}
				}
				if gid != "" && !resumed && hasUserPromptSubstring(req.Messages, "resume parent and grandchild") {
					mu.Lock()
					parentResumedGrandchild = true
					mu.Unlock()
					args, _ := json.Marshal(map[string]any{
						"to":          gid,
						"content":     "continue grandchild in persistent mode",
						"max_wait_ms": 60_000,
						"intent":      "resume grandchild in persistent mode",
					})
					return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{
						Kind:     llm.ContentToolCall,
						ToolCall: &llm.ToolCallData{ID: "call-sub-nested-send", Name: "delegate_send", Arguments: args},
					}}}}
				}
			}
			return agenttest.FinalResponse("done")
		})...))
		profile := withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2"))
		root, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(workspace), SessionConfig{
			StateDir:         stateDir,
			MaxSubagentDepth: 3,
			ForceRealIO:      true,
			AgentsDocPath:    agentsDoc,
			TurnEndsProcess:  true,
			testOnly:         testOnly,
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		parentRes := root.createDelegate(context.Background(), delegateArgs{
			Task:                "restricted parent",
			AgentType:           "subagent",
			DelegationAllowance: new(1),
		})
		if parentRes.Err != nil {
			t.Fatalf("create subagent parent: %v", parentRes.Err)
		}
		awaitTreeQuiesced(t, root)
		mu.Lock()
		gID := grandchildDelegateID
		gsID := grandchildSessionID
		mu.Unlock()
		if gID == "" || gsID == "" {
			t.Fatal("subagent parent did not spawn default grandchild")
		}

		meta := root.Meta()
		if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
			t.Fatalf("SaveSessionMeta: %v", err)
		}
		root.Close()

		resumedRoot, err := RestoreSessionFromMetaWithConfig(client, profile, execenv.NewLocalExecutionEnvironment(workspace), meta, RestoreSessionConfig{
			StateDir:        stateDir,
			ForceRealIO:     true,
			AgentsDocPath:   agentsDoc,
			TurnEndsProcess: false,
			testOnly:        testOnly,
		})
		if err != nil {
			t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
		}
		t.Cleanup(resumedRoot.Close)

		mu.Lock()
		delete(toolsBySession, gsID)
		mu.Unlock()
		if send := sendAndSettleDelegate(t, resumedRoot, parentRes.DelegateID, "resume parent and grandchild"); send.result.Err != nil {
			t.Fatalf("resume subagent parent: %v", send.result.Err)
		}
		awaitTreeQuiesced(t, resumedRoot)
		mu.Lock()
		got := toolsBySession[gsID]
		mu.Unlock()
		if len(got) == 0 {
			t.Fatal("default grandchild did not run on persistent resume")
		}
		for _, forbidden := range []string{"notes_agent_set", "notes_read"} {
			if got[forbidden] {
				t.Errorf("default grandchild of subagent parent unexpectedly gained %q on persistent resume", forbidden)
			}
		}
	})
}
