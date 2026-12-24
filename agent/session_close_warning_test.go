package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
)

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

// expireCloseAndReadCloseBudgetWarning closes sess with an already-spent
// close budget while all three event-stream joins are held, then returns the
// single close-budget warning the close produced.
func expireCloseAndReadCloseBudgetWarning(t *testing.T, sess *Session) events.WarningData {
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

	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-100*time.Millisecond))
	defer cancel()
	sess.close(ctx, closeOptions{})

	warnings := closeBudgetWarnings(<-eventsDone)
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

	// TRIPWIRE: this deadline is the close budget under test; teardown is
	// in-process and fast, and the second only lets the held final join reach
	// the budget rather than bounding scheduler speed.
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
	eventsDone := captureSessionEvents(sess)
	sess.toolEventsWG.Add(1)
	sess.sendersWG.Add(1)
	sess.frontierEmitterWG.Add(1)
	t.Cleanup(func() {
		sess.toolEventsWG.Done()
		sess.sendersWG.Done()
		sess.frontierEmitterWG.Done()
	})
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-2*time.Second))
	defer cancel()
	sess.close(ctx, closeOptions{})

	warnings := closeBudgetWarnings(<-eventsDone)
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
