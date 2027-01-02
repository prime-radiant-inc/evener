package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/jobtest"
	"primeradiant.com/evener/agent/internal/bucketref"
	clockpkg "primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// waitSignalLabel is the label the deadline regression's child waits for. It is
// the test's own input, so the parent can look for it in the child's output
// without reading production copy.
const waitSignalLabel = "sentinel-waitsignal-7f3a"

// waitSignalDeadlineHelperEnv marks the re-exec'd child of
// TestWaitForTestSignalReportsBeforeTheBinaryDeadline, so the parent never
// re-enters the guard and the child never recurses.
const waitSignalDeadlineHelperEnv = "EVENER_WAIT_SIGNAL_DEADLINE_HELPER"

// onSessionEventKD drives the jobManager's session-event entry point with a kind
// and data, wrapping them in a SessionEvent envelope the way Session.emit does.
// Tests that need to set provenance on the event build a full events.SessionEvent
// literal and call jm.onSessionEvent directly instead.
func onSessionEventKD(jm *jobManager, kind events.EventKind, data events.EventData) {
	jm.onSessionEvent(events.SessionEvent{Kind: kind, SessionID: jm.sessionID, Data: data})
}

// drainAndAccept advances watch delivery the way the live loop does: one drain
// pass (delegate targets deliver + caller pendings re-token) followed by one
// notification accept (caller tokens render by key and settle). Use it in
// Session-based tests to drive a full delivery cycle; pure-jm tests assert on
// pending state instead (the new observable contract at the jobManager level).
func drainAndAccept(t *testing.T, s *Session) {
	t.Helper()
	if err := s.drainPendingWatchSends(context.Background()); err != nil {
		t.Fatalf("drain: %v", err)
	}
	_ = s.acceptNotificationInput(context.Background(), "") // ok to no-op on empty queue
}

// installWatchBelowValidation installs a watch directly into jm.watches the way
// configureWatch does AFTER newWatchConfig succeeds, but WITHOUT the validation
// layer (target/send checks and the feedback-loop guard). It exists so tests can
// exercise the live firing+delivery path (onSessionEvent -> recordWatchSendsAnd
// Kick) for caller-self watch shapes that the create-path guard now rejects.
// newWatchConfig itself runs no loop guard, so this install is legal below
// validation. The install sequence mirrors configureWatch: build cfg, lock,
// initProgressStop, assign, unlock, startProgressTimer (the timer no-ops for
// events-only configs where progressIntervalMS == 0).
func installWatchBelowValidation(t *testing.T, jm *jobManager, a watch.Request) {
	t.Helper()
	if a.Send != nil {
		a.Send.To = strings.TrimSpace(a.Send.To)
	}
	cfg, err := newWatchConfig(a, jm.now(), "")
	if err != nil {
		t.Fatalf("newWatchConfig(%+v): %v", a, err)
	}
	sendTo := ""
	if a.Send != nil {
		sendTo = a.Send.To
	}
	key := watchKey{VisibleSessionID: jm.sessionID, Target: a.Target, SendTo: sendTo}
	jm.mu.Lock()
	stop := cfg.initProgressStop()
	jm.watches.Put(key, cfg)
	jm.mu.Unlock()
	jm.startProgressTimer(key, cfg, stop)
}

// waitForTestSignal waits for ch to close, failing with label if it does not.
func waitForTestSignal(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()
	testwait.Receive(t, label, ch)
}

// Regression for #6788. The guard must report its own label before the test
// binary's deadline; with a fixed 30s it lost to a nearer deadline and the
// failure arrived as the runtime's goroutine dump instead.
//
// The deadline is the real one: a re-exec'd child of this binary runs under
// -test.timeout=5s and calls the helper on a channel that never closes. Before
// the fix the guard outlived the deadline, so the child died in the timeout
// panic and printed no label; after it the guard gives up halfway there, at
// 2.5s, and the child reports the label through t.Fatalf.
//
// The child's exit status says how it ended, so the diagnosis never rests on
// the runtime's own wording. A test binary exits 1 when a test fails through
// the framework, which is the guard's t.Fatalf; a panic, the deadline's
// included, exits 2, and so does a TestMain that cannot set up. An error that
// carries no exit status at all means no test binary ran.
func TestWaitForTestSignalReportsBeforeTheBinaryDeadline(t *testing.T) {
	t.Parallel()
	if os.Getenv(waitSignalDeadlineHelperEnv) == "1" {
		waitForTestSignal(t, make(chan struct{}), waitSignalLabel)
		t.Fatal("the guard returned on a channel that never closes")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestWaitForTestSignalReportsBeforeTheBinaryDeadline$", "-test.timeout=5s")
	cmd.Env = append(os.Environ(), waitSignalDeadlineHelperEnv+"=1")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("a guard that never sees its signal passed its test\n%s", out)
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Fatalf("the child test binary did not run: %v\n%s", err, out)
	}
	if code := exit.ExitCode(); code != 1 {
		t.Fatalf("the child ended with exit status %d, not a failed test: the guard lost to the binary's deadline, or the binary never reached the test\n%s", code, out)
	}
	if !strings.Contains(string(out), waitSignalLabel) {
		t.Fatalf("the child failed its test without reporting the guard's label %q\n%s", waitSignalLabel, out)
	}
}

// awaitSignalLabel is the label the awaitSignal deadline regression's child
// waits for. It is the test's own input, so the parent can look for it in the
// child's output without reading production copy.
const awaitSignalLabel = "sentinel-awaitsignal-7f3a"

// awaitSignalDeadlineHelperEnv marks the re-exec'd child of
// TestAwaitSignalReportsBeforeTheBinaryDeadline, so the parent never re-enters
// the guard and the child never recurses.
const awaitSignalDeadlineHelperEnv = "EVENER_AWAIT_SIGNAL_DEADLINE_HELPER"

// Regression for #6811. awaitSignal reports with Errorf, because scripted steps
// call it from provider goroutines, so the child's test fails through the
// framework at 2.5s and exits 1. With the old fixed 30s guard the child died on
// the 5s binary deadline instead: exit 2 and a goroutine dump, no label.
func TestAwaitSignalReportsBeforeTheBinaryDeadline(t *testing.T) {
	t.Parallel()
	if os.Getenv(awaitSignalDeadlineHelperEnv) == "1" {
		awaitSignal(t, make(chan struct{}), awaitSignalLabel)
		t.Fatal("the guard returned on a channel that never closes")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestAwaitSignalReportsBeforeTheBinaryDeadline$", "-test.timeout=5s")
	cmd.Env = append(os.Environ(), awaitSignalDeadlineHelperEnv+"=1")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("a guard that never sees its signal passed its test\n%s", out)
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Fatalf("the child test binary did not run: %v\n%s", err, out)
	}
	if code := exit.ExitCode(); code != 1 {
		t.Fatalf("the child ended with exit status %d, not a failed test: the guard lost to the binary's deadline, or the binary never reached the test\n%s", code, out)
	}
	if !strings.Contains(string(out), awaitSignalLabel) {
		t.Fatalf("the child failed its test without reporting the guard's label %q\n%s", awaitSignalLabel, out)
	}
}

func loadWatchSendRecord(t *testing.T, jm *jobManager) jobstore.WatchSendRecord {
	t.Helper()
	return jobstore.FoldWatchSends(loadJobStoreEvents(t, jm))
}

func restoredWatchSendPendingEvents(sessionID, watchedJobID, sendTo string, now time.Time) []jobstore.Event {
	return []jobstore.Event{{
		Kind: jobstore.EventWatchSendPending,
		TS:   now,
		WatchSend: &jobstore.WatchSendState{
			Key: jobstore.WatchSendKey{
				VisibleSessionID:        sessionID,
				WatchTarget:             watchedJobID,
				ResolvedWatchedIdentity: watchedJobID,
				ResolvedSendTo:          sendTo,
				WatchGeneration:         "watch_restore_generation",
			},
			DeliveryID:      "delivery_restore_pending",
			UpdateSeq:       1,
			Frame:           "restored observe\n\ndelivery_id: delivery_restore_pending",
			TriggerIdentity: watchedJobID,
			TriggerReason:   "output_match: ready",
			CreatedAt:       now,
			UpdatedAt:       now,
		},
	}}
}

func loadJobStoreEvents(t *testing.T, jm *jobManager) []jobstore.Event {
	t.Helper()
	b, err := os.ReadFile(jm.dir + "/jobs.jsonl")
	if err != nil {
		t.Fatalf("read jobs.jsonl: %v", err)
	}
	var events []jobstore.Event
	for line := range strings.SplitSeq(strings.TrimSpace(string(b)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var e jobstore.Event
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("parse event %q: %v", line, err)
		}
		events = append(events, e)
	}
	return events
}

func installCallerSendWatchWithPending(t *testing.T, jm *jobManager) *watchConfig {
	t.Helper()
	// This is the feedback-loop shape (caller target, communicate,
	// send.to=caller) that configureWatch now rejects (TestValidateWatchDeliveryLoop
	// asserts the rejection). Install below validation to exercise the caller-send
	// pending/busy-delivery mechanics this helper's callers depend on.
	installWatchBelowValidation(t, jm, watch.Request{
		Target: watch.Caller,
		Events: []string{"communicate"},
		Send:   &watch.Send{To: watch.Caller},
	})
	onSessionEventKD(jm, events.EventCommunicate, nil)
	key := watchKey{
		VisibleSessionID: jm.sessionID,
		Target:           watch.Caller,
		SendTo:           watch.Caller,
	}
	cfg := jm.watches.Get(key)
	if cfg == nil {
		t.Fatal("installCallerSendWatchWithPending: watch config not found")
	}
	if len(cfg.pendingOrder) == 0 {
		t.Fatal("installCallerSendWatchWithPending: no pending send after busy delivery")
	}
	return cfg
}

// installCallerSendWatchWithCurrentFrame installs a caller-send watch, drives it
// to updateSeq 2 (one busy fire creates pending @1, a second coalesces to @2),
// then stamps a deterministic Frame on the single pending entry so render-by-key
// assertions can match exact frame text. Returns the cfg, the pending key, and
// the pending entry's DeliveryID.
func installCallerSendWatchWithCurrentFrame(t *testing.T, jm *jobManager, frame string) (*watchConfig, jobstore.WatchSendKey, string) {
	t.Helper()
	cfg := installCallerSendWatchWithPending(t, jm)
	onSessionEventKD(jm, events.EventCommunicate, nil) // bump updateSeq 1 -> 2
	jm.mu.Lock()
	defer jm.mu.Unlock()
	if len(cfg.pendingOrder) != 1 {
		t.Fatalf("want exactly one pending entry, got %d", len(cfg.pendingOrder))
	}
	key := cfg.pendingOrder[0]
	state := cfg.pending[key]
	if state == nil {
		t.Fatal("pending entry missing for key")
	}
	if state.UpdateSeq != 2 {
		t.Fatalf("pending updateSeq = %d, want 2 after two fires", state.UpdateSeq)
	}
	state.Frame = frame
	return cfg, key, state.DeliveryID
}

// The v2 re-route this section once tested — the parent's drain re-tokening a
// child's caller-targeted pending onto the parent's rail — is deleted in T15.
// Its replacement, TestDrainDoesNotReRouteChildCallerPendings, lives in
// job_delegate_drivedown_test.go and pins the new behavior: a mid-owner caller
// send renders in the mid's own drive turn, never on the parent's rail.

// terminalShellWithOutput creates a shell job, writes output to it, finalizes it
// completed, and returns the (now store-only) job_id. After finalize the job has
// been removed from jm.runs, so a watch attached afterward must resolve its
// terminal status from the store and scan retained output via readOutput.
func terminalShellWithOutput(t *testing.T, jm *jobManager, output string) string {
	t.Helper()
	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	if output != "" {
		if _, err := jm.appendJobOutput(rec.JobID, runningJobByID(t, jm, rec.JobID).Output, []byte(output)); err != nil {
			t.Fatalf("append output: %v", err)
		}
	}
	code := 0
	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	jm.mu.Lock()
	stillRunning := jm.runs.Get(rec.JobID) != nil
	jm.mu.Unlock()
	if stillRunning {
		t.Fatalf("job %q still in jm.runs after finalize; terminal catch-up tests assume store-only", rec.JobID)
	}
	return rec.JobID
}

// TestTerminalCatchupNoSendFiresNotification covers spec §7.1 "Terminal target":
// an output_match-only watch on a terminal job whose retained output already
// contains a match performs a one-shot catch-up — fires exactly one notification,
// installs no live watch, and reports terminal_catchup with the terminal status.
func onlyWatchConfigForTest(t *testing.T, jm *jobManager) *watchConfig {
	t.Helper()
	jm.mu.Lock()
	defer jm.mu.Unlock()
	if jm.watches.Len() != 1 {
		t.Fatalf("watch count = %d, want 1", jm.watches.Len())
	}
	for cfg := range jm.watches.Values() {
		return cfg
	}
	panic("unreachable")
}

func TestConfigureWatchRequiresCondition(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	_, err := jm.configureWatch(watch.Request{Target: "caller"})
	if err == nil {
		t.Fatal("a watch with no condition and clear=false must error")
	}
}

func TestConfigureWatchRejectsNegativeProgressInterval(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	_, err := jm.configureWatch(watch.Request{Target: "caller", ProgressIntervalMS: -1})
	if err == nil {
		t.Fatal("negative progress interval must error")
	}
	if !strings.Contains(err.Error(), "progress_interval_ms must be non-negative") {
		t.Fatalf("error = %v, want progress_interval_ms validation", err)
	}
}

func TestConfigureWatchClampsProgressInterval(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	t.Cleanup(func() { _ = jm.close() })
	res, err := jm.configureWatch(watch.Request{Target: "caller", ProgressIntervalMS: 10})
	if err != nil {
		t.Fatalf("configure: %v", err)
	}
	if res.ProgressIntervalMS != watch.MinProgressIntervalMS {
		t.Fatalf("progress interval = %d, want %d", res.ProgressIntervalMS, watch.MinProgressIntervalMS)
	}
}

func TestConfigureWatchTargetNotFound(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	_, err := jm.configureWatch(watch.Request{Target: "job_does_not_exist", OutputMatch: "ready"})
	if err == nil {
		t.Fatal("an unknown concrete job target must error (target_not_found)")
	}
}

func TestConfigureWatchRejectsForwardedNestedTarget(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	startedAt := jm.now()
	if err := jm.appendEvent(jobstore.Event{
		Kind:             jobstore.EventJobStarted,
		TS:               startedAt,
		JobID:            "job_nested",
		Type:             jobstore.JobShell,
		Status:           jobstore.StatusRunning,
		OwnerSessionID:   "CHILD",
		VisibleToSession: jm.sessionID,
		ParentJobID:      "job_parent_shell",
		StartedAt:        &startedAt,
	}); err != nil {
		t.Fatalf("append nested start: %v", err)
	}

	_, err := jm.configureWatch(watch.Request{Target: "job_nested", OutputMatch: "ready"})
	if err == nil || !strings.Contains(err.Error(), "target_not_watchable") {
		t.Fatalf("error = %v, want target_not_watchable", err)
	}
	if jm.watchCount() != 0 {
		t.Fatalf("watch count = %d, want 0", jm.watchCount())
	}
}

// TestTerminalCatchupRejectsForwardedNestedTarget guards the cross-session watch
// boundary for terminal catch-up: validateWatchTarget rejects a nested-owned job
// with target_not_watchable (the owning session must attach the watch), but it
// checks terminality BEFORE ownership, so a terminal nested-owned job surfaces as
// target_terminal. terminalWatchTargetStatus must mirror the ownership rejection
// so catch-up does NOT scan or fire on a job the caller is forbidden to watch.
func TestTerminalCatchupRejectsForwardedNestedTarget(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	startedAt := jm.now()
	if err := jm.appendEvent(jobstore.Event{
		Kind:             jobstore.EventJobStarted,
		TS:               startedAt,
		JobID:            "job_nested",
		Type:             jobstore.JobShell,
		Status:           jobstore.StatusRunning,
		OwnerSessionID:   "CHILD",
		VisibleToSession: jm.sessionID,
		ParentJobID:      "job_parent_shell",
		StartedAt:        &startedAt,
	}); err != nil {
		t.Fatalf("append nested start: %v", err)
	}
	endedAt := jm.now()
	if err := jm.appendEvent(jobstore.Event{
		Kind:    jobstore.EventJobFinished,
		TS:      endedAt,
		JobID:   "job_nested",
		Status:  jobstore.StatusCompleted,
		Reason:  "exit_zero",
		EndedAt: &endedAt,
	}); err != nil {
		t.Fatalf("append nested finish: %v", err)
	}

	// The ownership rejection must hold even though the record is terminal: a
	// nested-owned target is not catch-up-eligible.
	if _, _, terminal, err := jm.terminalWatchTargetStatus("job_nested"); err != nil || terminal {
		t.Fatalf("terminalWatchTargetStatus(nested-owned terminal) = terminal:%v err:%v, want terminal:false", terminal, err)
	}

	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }
	res, err := jm.configureWatch(watch.Request{Target: "job_nested", OutputMatch: "ready"})
	if err == nil {
		t.Fatalf("nested-owned terminal output_match must error, got result %+v", res)
	}
	if res.TerminalCatchup || res.Fired {
		t.Fatalf("nested-owned terminal target must not catch-up: %+v", res)
	}
	if len(notified) != 0 {
		t.Fatalf("nested-owned terminal target must enqueue nothing; got %+v", notified)
	}

	progRes, progErr := jm.configureWatch(watch.Request{Target: "job_nested", ProgressIntervalMS: 5000})
	if progErr == nil || !strings.HasPrefix(progErr.Error(), "target_terminal:") {
		t.Fatalf("nested-owned terminal progress watch = (%+v, %v), want target_terminal", progRes, progErr)
	}
	if progRes.TerminalCatchup || progRes.Fired || jm.watchCount() != 0 {
		t.Fatalf("nested-owned terminal progress watch must not catch-up or install watch: %+v", progRes)
	}
	if len(notified) != 0 {
		t.Fatalf("nested-owned terminal progress watch must enqueue nothing; got %+v", notified)
	}
}

func TestConfigureWatchSendToMissingDelegateFailsTargetNotFound(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	_, err := jm.configureWatch(watch.Request{
		Target: "caller",
		Events: []string{"job.notification"},
		Send:   &watch.Send{To: "dlg_missing_delegate"},
	})

	if err == nil || !strings.Contains(err.Error(), "target_not_found") {
		t.Fatalf("error = %v, want target_not_found", err)
	}
	if jm.watchCount() != 0 {
		t.Fatalf("watch count = %d, want 0", jm.watchCount())
	}
}

func TestConfigureWatchRejectsUnknownEventKinds(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	_, err := jm.configureWatch(watch.Request{Target: "caller", Events: []string{"assistant.mesage"}})

	if err == nil || !strings.Contains(err.Error(), "unknown event kind") {
		t.Fatalf("error = %v, want unknown event kind", err)
	}
	if jm.watchCount() != 0 {
		t.Fatalf("watch count = %d, want 0", jm.watchCount())
	}
}

// A single watch's own payload is bounded, not only how many watches a manager
// holds. The events list and the two trigger strings are copied into every
// projection of the watch - the diagnostics facet, the page rows, the hub's
// navigation summary, the SPA payload - and each projection clones them, so an
// unbounded argument here is an unbounded payload everywhere.
func TestConfigureWatchRejectsOversizedArguments(t *testing.T) {
	t.Parallel()
	tooManyEvents := make([]string, watch.MaxEvents+1)
	for i := range tooManyEvents {
		tooManyEvents[i] = "communicate"
	}
	oversized := strings.Repeat("x", watch.MaxConditionChars+1)

	jm := newTestJM(t)
	rec, err := jm.createShell(createShellOpts{Command: "oversized-args"})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, jm, rec.JobID) })

	for _, tc := range []struct {
		name string
		args watch.Request
		want string
	}{
		{
			name: "too many events",
			args: watch.Request{Target: "caller", Events: tooManyEvents},
			want: "events names at most",
		},
		{
			name: "oversized output_match",
			args: watch.Request{Target: rec.JobID, OutputMatch: oversized},
			want: "output_match must be at most",
		},
		{
			name: "oversized event_filter tool name",
			args: watch.Request{
				Target:      "caller",
				Events:      []string{"assistant.tool"},
				EventFilter: &watch.EventFilter{ToolName: oversized},
			},
			want: "tool_name must be at most",
		},
		{
			// The name alone is inside the bound, but the hub renders the filter as
			// ONE label with the status beside it, and that label is what it bounds.
			name: "event_filter whose rendered label exceeds the bound",
			args: watch.Request{
				Target: "caller",
				Events: []string{"assistant.tool"},
				EventFilter: &watch.EventFilter{
					ToolName: strings.Repeat("x", watch.MaxConditionChars-2),
					Status:   "error",
				},
			},
			want: "event_filter must render to at most",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := jm.configureWatch(tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
	if jm.watchCount() != 0 {
		t.Fatalf("watch count = %d, want 0 after every oversized argument was refused", jm.watchCount())
	}

	// The bound counts runes, like every other "...Chars" bound here, so a
	// multibyte condition longer in bytes than the bound but shorter in runes is
	// legal and must be accepted.
	multibyte := strings.Repeat("é", watch.MaxConditionChars-1)
	if len(multibyte) <= watch.MaxConditionChars {
		t.Fatalf("test setup: multibyte condition is %d bytes, want more than %d", len(multibyte), watch.MaxConditionChars)
	}
	if _, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: multibyte}); err != nil {
		t.Fatalf("a %d-rune output_match inside the bound was refused: %v", watch.MaxConditionChars-1, err)
	}
	if jm.watchCount() != 1 {
		t.Fatalf("watch count = %d, want the multibyte condition to arm one watch", jm.watchCount())
	}

	// The rendered bound is exact: the decoration around the name and status is
	// inside it, and it is measured with the same function that renders the wire
	// label, so the two cannot drift apart.
	const decoration = len("tool_name=, status=ok")
	fits := &watch.EventFilter{ToolName: strings.Repeat("x", watch.MaxConditionChars-decoration), Status: "ok"}
	if rendered := len([]rune(watch.EventFilterSummary(fits))); rendered != watch.MaxConditionChars {
		t.Fatalf("test setup: rendered filter is %d runes, want exactly %d", rendered, watch.MaxConditionChars)
	}
	if _, err := jm.configureWatch(watch.Request{Target: "caller", Events: []string{"assistant.tool"}, EventFilter: fits}); err != nil {
		t.Fatalf("a filter rendering to exactly %d runes was refused: %v", watch.MaxConditionChars, err)
	}
	over := &watch.EventFilter{ToolName: strings.Repeat("x", watch.MaxConditionChars-decoration+1), Status: "ok"}
	if _, err := jm.configureWatch(watch.Request{Target: "caller", Events: []string{"assistant.tool"}, EventFilter: over}); err == nil || !strings.Contains(err.Error(), "event_filter must render to at most") {
		t.Fatalf("one rune past the rendered bound: error = %v, want event_filter must render to at most", err)
	}
	if jm.watchCount() != 2 {
		t.Fatalf("watch count = %d, want 2: the filter on the bound armed, the one past it did not", jm.watchCount())
	}
}

// Duplicate event names collapse. Matching is by kind, so a repeated name adds
// nothing but payload to every projection of the watch.
func TestConfigureWatchCollapsesDuplicateEventNames(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	res, err := jm.configureWatch(watch.Request{
		Target: "caller",
		Events: []string{"communicate", "assistant.tool", "communicate"},
	})
	if err != nil {
		t.Fatalf("configureWatch: %v", err)
	}
	want := []string{"assistant.tool", "communicate"}
	if !slices.Equal(res.Events, want) {
		t.Fatalf("configured events = %q, want %q", res.Events, want)
	}
	rows := jm.visibleWatchConfigSnapshots(jm.sessionID)
	if len(rows) != 1 {
		t.Fatalf("rows = %+v, want exactly one", rows)
	}
	if got := rows[0].Events; !slices.Equal(got, want) {
		t.Fatalf("snapshot events = %q, want %q", got, want)
	}
}

func TestConfigureWatchRejectsAssistantMessageEvent(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	_, err := jm.configureWatch(watch.Request{Target: "caller", Events: []string{"assistant.message"}})

	if err == nil || !strings.Contains(err.Error(), "assistant.message is not watchable") {
		t.Fatalf("error = %v, want assistant.message guidance", err)
	}
	if !strings.Contains(err.Error(), "use communicate") {
		t.Fatalf("error = %v, want communicate guidance", err)
	}
	if jm.watchCount() != 0 {
		t.Fatalf("watch count = %d, want 0", jm.watchCount())
	}
}

func TestConfigureWatchRejectsImpossibleConcreteJobEventWatches(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, err := jm.createShell(createShellOpts{Command: "watched"})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, jm, rec.JobID) })

	for _, tc := range []struct {
		name   string
		events []string
		filter *watch.EventFilter
		wants  []string
	}{
		{"assistant tool", []string{"assistant.tool"}, nil, []string{"assistant.tool", "concrete shell job"}},
		{"communicate", []string{"communicate"}, nil, []string{"communicate", "concrete shell job"}},
		{"assistant tool filter", []string{"assistant.tool"}, &watch.EventFilter{ToolName: "read_file"}, []string{"assistant.tool", "concrete shell job"}},
		{"terminal notification", []string{"job.notification"}, nil, []string{"automatic", "end its turn"}},
		{"wildcard", []string{"*"}, nil, []string{"*", "automatic", "output_match"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := jm.configureWatch(watch.Request{Operation: "create", Source: rec.JobID, Target: rec.JobID, Events: tc.events, EventFilter: tc.filter})
			if err == nil {
				t.Fatal("configureWatch succeeded, want impossible concrete-job event rejection")
			}
			for _, want := range tc.wants {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error = %q, want %q", err, want)
				}
			}
		})
	}
}

func TestJobWatchAliasTargetWithoutContextFailsTargetNotFound(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		target string
	}{
		{name: "main alias", target: "main"},
		{name: "watched without context", target: "watched"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jm := newTestJM(t)

			_, err := jm.configureWatch(watch.Request{Target: tc.target})

			if err == nil || !strings.Contains(err.Error(), "target_not_found") {
				t.Fatalf("error = %v, want target_not_found", err)
			}
			if jm.watchCount() != 0 {
				t.Fatalf("watch count = %d, want 0", jm.watchCount())
			}
		})
	}
}

func TestConfigureWatchRejectsOutputMatchOnSessionTargets(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	for _, target := range []string{"caller", "*"} {
		t.Run(target, func(t *testing.T) {
			_, err := jm.configureWatch(watch.Request{Target: target, OutputMatch: "ready"})
			if err == nil {
				t.Fatal("session target output_match watch must error")
			}
			if !strings.Contains(err.Error(), "output_match watches concrete job output") {
				t.Fatalf("error = %v, want output_match concrete-target validation", err)
			}
		})
	}
}

func TestConfigureWatchOutputMatchOnCallerCommunicateGivesRepairShape(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	_, err := jm.configureWatch(watch.Request{Target: "caller", OutputMatch: "APPROVAL_REQUEST", Events: []string{"communicate"}})

	if err == nil {
		t.Fatal("caller communicate output_match watch must error")
	}
	if !strings.Contains(err.Error(), `source="parent"`) ||
		!strings.Contains(err.Error(), `events ["communicate"]`) ||
		!strings.Contains(err.Error(), "`communicate` (`next=\"send_and_end_turn\"`)") {
		t.Fatalf("error = %v, want communicate repair shape", err)
	}
}

func TestJobWatchSendToMainAliasFailsTargetNotFound(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, _ := jm.createShell(createShellOpts{Command: "x"})

	_, err := jm.configureWatch(watch.Request{
		Target:      rec.JobID,
		OutputMatch: "ready",
		Send:        &watch.Send{To: "main"},
	})

	if err == nil || !strings.Contains(err.Error(), "target_not_found") {
		t.Fatalf("error = %v, want target_not_found", err)
	}
	if jm.watchCount() != 0 {
		t.Fatalf("watch count = %d, want 0", jm.watchCount())
	}
}

func TestJobWatchSendToKnownShellJobFailsJobIDGuidance(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	watched, _ := jm.createShell(createShellOpts{Command: "watched"})
	observer, _ := jm.createShell(createShellOpts{Command: "observer"})

	_, err := jm.configureWatch(watch.Request{
		Target:      watched.JobID,
		OutputMatch: "ready",
		Send:        &watch.Send{To: observer.JobID},
	})

	if err == nil || !strings.Contains(err.Error(), "job_id is a job/turn handle") {
		t.Fatalf("error = %v, want job_id guidance", err)
	}
	if jm.watchCount() != 0 {
		t.Fatalf("watch count = %d, want 0", jm.watchCount())
	}
}

func TestJobWatchSendToWatchedFailsV1TargetValidation(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	watched, _ := jm.createShell(createShellOpts{Command: "watched"})

	_, err := jm.configureWatch(watch.Request{
		Target:      watched.JobID,
		OutputMatch: "ready",
		Send:        &watch.Send{To: "watched"},
	})

	if err == nil || !strings.Contains(err.Error(), "watched is not a v1 delivery target") {
		t.Fatalf("error = %v, want watched alias rejection", err)
	}
	if jm.watchCount() != 0 {
		t.Fatalf("watch count = %d, want 0", jm.watchCount())
	}
}

func TestConfigureWatchRejectsTerminalizingConcreteJob(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, _ := jm.createShell(createShellOpts{Command: "x"})

	jm.mu.Lock()
	run := jm.runs.Get(rec.JobID)
	run.Finalize = &job.FinalizeAttempt{Done: make(chan struct{})}
	jm.mu.Unlock()

	_, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"})
	if err == nil {
		t.Fatal("a terminalizing concrete job must not accept new watches")
	}
	if !strings.Contains(err.Error(), "target_terminal") {
		t.Fatalf("error = %v, want target_terminal", err)
	}
	if jm.watchCount() != 0 {
		t.Fatalf("terminalizing job watch was registered; count = %d", jm.watchCount())
	}
}

func TestJobWatchRejectsConcreteJobWithoutRunningRuntime(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, _ := jm.createShell(createShellOpts{Command: "x"})

	jm.mu.Lock()
	jm.runs.Remove(rec.JobID)
	jm.mu.Unlock()

	_, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"})
	if err == nil {
		t.Fatal("a concrete job without a running runtime must not accept new watches")
	}
	if !strings.Contains(err.Error(), "target_not_found") {
		t.Fatalf("error = %v, want target_not_found", err)
	}
	if jm.watchCount() != 0 {
		t.Fatalf("inert concrete job watch was registered; count = %d", jm.watchCount())
	}
}

func TestConfigureWatchIdempotentAndReplace(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	first, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"})
	if err != nil {
		t.Fatalf("configure: %v", err)
	}
	if first.ReplacedExisting {
		t.Error("first watch must not report replaced_existing")
	}

	same, _ := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"})
	if same.ReplacedExisting {
		t.Error("identical re-config must be idempotent, not a replacement")
	}

	diff, _ := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "blocked"})
	if !diff.ReplacedExisting {
		t.Error("changed config on the same key must report replaced_existing")
	}
}

func TestClearWatchRemovesIt(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	res, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"})
	if err != nil {
		t.Fatalf("configure: %v", err)
	}
	if _, err := jm.clearWatchByID(res.WatchID); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if jm.watchCount() != 0 {
		t.Errorf("clear must remove the watch; count = %d", jm.watchCount())
	}
}

func TestConfigureWatchRejectsUnsupportedEventFilterShapes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args watch.Request
		want string
	}{
		{
			name: "without_events",
			args: watch.Request{Target: watch.Caller, EventFilter: &watch.EventFilter{ToolName: "read_file"}},
			want: "event_filter requires events naming assistant.tool",
		},
		{
			name: "wrong_event",
			args: watch.Request{Target: watch.Caller, Events: []string{"communicate"}, EventFilter: &watch.EventFilter{ToolName: "read_file"}},
			want: `source="parent"`,
		},
		{
			name: "wildcard_event",
			args: watch.Request{Target: watch.Caller, Events: []string{"*"}, EventFilter: &watch.EventFilter{Status: "ok"}},
			want: `event_filter matches assistant.tool events`,
		},
		{
			name: "bad_status",
			args: watch.Request{Target: watch.Caller, Events: []string{"assistant.tool"}, EventFilter: &watch.EventFilter{Status: "pending"}},
			want: `event_filter.status must be "ok" or "error"`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			jm := newTestJM(t)
			_, err := jm.configureWatch(tc.args)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
			if jm.watchCount() != 0 {
				t.Fatalf("watch count = %d, want 0", jm.watchCount())
			}
		})
	}
}

func TestConfigureWatchRejectsSessionEventWatchWithProgress(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	_, err := jm.configureWatch(watch.Request{
		Target:             watch.Caller,
		ProgressIntervalMS: watch.MinProgressIntervalMS,
		Events:             []string{"assistant.tool"},
		EventFilter: &watch.EventFilter{
			ToolName: "read_file",
			Status:   "ok",
		},
		ReceiverSessionID:  "child_session",
		ReceiverDelegateID: "dlg_child",
	})
	if err == nil {
		t.Fatal("session event watch with periodic progress must fail")
	}
	if !strings.Contains(err.Error(), "session event watches use events/event_filter/every") {
		t.Fatalf("error = %v, want session event/progress mode guidance", err)
	}
}

func TestConfigureWatchRejectsEveryWithMultipleEvents(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	_, err := jm.configureWatch(watch.Request{
		Target: "caller",
		Events: []string{"communicate", "job.notification"},
		Every:  2,
	})
	if err == nil || !strings.Contains(err.Error(), "every requires events naming exactly one kind") {
		t.Fatalf("error = %v, want every requires events naming exactly one kind", err)
	}
	if jm.watchCount() != 0 {
		t.Fatalf("watch count = %d, want 0", jm.watchCount())
	}

	// every>1 with zero events should also fail (no event to throttle).
	_, err = jm.configureWatch(watch.Request{Target: "caller", Every: 2})
	if err == nil || !strings.Contains(err.Error(), "every with no events has nothing to fire on") {
		t.Fatalf("bare every with no events: error = %v, want every with no events has nothing to fire on", err)
	}

	// every:1 reads as unset, so bare every:1 is a watch with no condition.
	_, err = jm.configureWatch(watch.Request{Target: "caller", Every: 1})
	if err == nil || !strings.Contains(err.Error(), "nothing to watch") {
		t.Fatalf("bare every:1: error = %v, want nothing to watch", err)
	}
}

// A negative every is not the same request as an absent one: it asks for a
// throttle the daemon cannot honour. Accepting it and installing an unthrottled
// watch delivers every matching event to a caller who asked for one in N, and
// because the single-kind rule was gated on every>0, it also slipped a throttle
// past the shapes that rule exists to refuse.
func TestConfigureWatchRejectsNegativeEvery(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	for _, events := range [][]string{{"communicate"}, {"communicate", "job.notification"}, {"*"}} {
		_, err := jm.configureWatch(watch.Request{Target: "caller", Events: events, Every: -3})
		if err == nil || !strings.Contains(err.Error(), "every must be a positive count") {
			t.Fatalf("events %v with every:-3: error = %v, want every must be a positive count", events, err)
		}
		if jm.watchCount() != 0 {
			t.Fatalf("events %v: watch count = %d, want 0 after a negative every was refused", events, jm.watchCount())
		}
	}
}

// every:1 is the semantic default (fire on each occurrence), so it must read as
// unset rather than trip the single-kind requirement — models legitimately send
// every:1 alongside multiple event kinds.
func TestConfigureWatchEveryOneReadsAsUnset(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, err := jm.createShell(createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, jm, rec.JobID) })
	res, err := jm.configureWatch(watch.Request{
		Target: rec.JobID,
		Events: []string{"communicate", "job.notification"},
		Every:  1,
		Send:   &watch.Send{To: watch.Caller},
	})
	if err != nil {
		t.Fatalf("every:1 with multiple event kinds must be accepted as the default gate: %v", err)
	}
	if !res.Watching {
		t.Fatalf("result = %+v, want watching", res)
	}

	observed, _ := jm.observeWatchByID(res.WatchID)
	if observed == nil {
		t.Fatal("watch must be installed")
	}
	if observed.TriggerEvery != 0 {
		t.Fatalf("triggerEvery = %d, want 0 (every:1 reads as unset)", observed.TriggerEvery)
	}
}

func TestConfigureWatchEveryOneAllowsWildcardEvents(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, err := jm.createShell(createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, jm, rec.JobID) })
	_, err = jm.configureWatch(watch.Request{
		Target: rec.JobID,
		Events: []string{"*"},
		Every:  1,
		Send:   &watch.Send{To: watch.Caller},
	})
	if err != nil {
		t.Fatalf("every:1 with wildcard events must be accepted as the default gate: %v", err)
	}
	if jm.watchCount() != 1 {
		t.Fatalf("watch count = %d, want 1", jm.watchCount())
	}
}

func TestConfigureWatchRejectsEveryWithWildcardEvent(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	_, err := jm.configureWatch(watch.Request{
		Target: "caller",
		Events: []string{"*"},
		Every:  3,
	})
	if err == nil || !strings.Contains(err.Error(), "concrete event kind") {
		t.Fatalf("error = %v, want rejection naming concrete event kind requirement", err)
	}
	if jm.watchCount() != 0 {
		t.Fatalf("watch count = %d, want 0", jm.watchCount())
	}
}

func TestJobManagerCloseDurablyClearsActiveWatches(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	res, err := jm.configureWatch(watch.Request{Target: "caller", ProgressIntervalMS: watch.MinProgressIntervalMS})
	if err != nil {
		t.Fatalf("configure: %v", err)
	}

	if err := jm.closeRuntimeState(context.Background()); err != nil {
		t.Fatalf("close runtime state: %v", err)
	}
	t.Cleanup(func() { _ = jm.closeStoreOnly() })

	watches, err := jm.store.LoadWatches()
	if err != nil {
		t.Fatalf("load watches: %v", err)
	}
	w := watches[res.WatchID]
	if w == nil {
		t.Fatalf("watch %q missing from durable registry", res.WatchID)
	}
	if w.Active {
		t.Fatalf("watch = %+v, want inactive after close", w)
	}
	if w.EndReason != "job_manager_closed" {
		t.Fatalf("end reason = %q, want job_manager_closed", w.EndReason)
	}
}

func TestClearWatchOnTerminalTargetIsIdempotent(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.enqueue = func(delivery.JobNotification) {}
	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	watchRes, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"})
	if err != nil {
		t.Fatalf("install watch: %v", err)
	}
	code := 0
	jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code)

	// The concrete watch auto-removed on terminal: clearing its watch_id
	// repeatedly must be an idempotent no-op success, not
	// target_terminal.
	res, err := jm.clearWatchByID(watchRes.WatchID)
	if err != nil {
		t.Fatalf("clear on terminal target: %v", err)
	}
	if res.Watching {
		t.Fatalf("clear result Watching = true, want false")
	}
	res2, err := jm.clearWatchByID(watchRes.WatchID)
	if err != nil {
		t.Fatalf("second clear on terminal target: %v", err)
	}
	if res2.Watching {
		t.Fatalf("second clear result Watching = true, want false")
	}
}

func TestWatchHistoryRecordsReplacement(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.enqueue = func(delivery.JobNotification) {}
	rec, _ := jm.createShell(createShellOpts{Command: "sleep 30"})
	t.Cleanup(func() { finishRunningTestJob(t, jm, rec.JobID) })

	if _, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"}); err != nil {
		t.Fatalf("install: %v", err)
	}
	active := jm.liveWatchSummaries()
	if len(active) != 1 || active[0].ID == "" {
		t.Fatalf("active watch must carry a non-empty id, got %+v", active)
	}
	firstID := active[0].ID

	if _, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"}); err != nil {
		t.Fatalf("idempotent reconfigure: %v", err)
	}
	if again := jm.liveWatchSummaries(); again[0].ID != firstID {
		t.Fatalf("idempotent re-configure changed id: %s -> %s", firstID, again[0].ID)
	}

	if _, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "done"}); err != nil {
		t.Fatalf("replace: %v", err)
	}
	if active = jm.liveWatchSummaries(); active[0].ID == firstID {
		t.Fatalf("replacement must assign a new id, still %s", firstID)
	}
	hist := jm.recentWatchSummaries()
	if len(hist) != 1 || hist[0].ID != firstID || hist[0].EndReason != "replaced" {
		t.Fatalf("recent_watches = %+v, want one replaced entry with id %s", hist, firstID)
	}
	watches, err := jm.store.LoadWatches()
	if err != nil {
		t.Fatalf("LoadWatches: %v", err)
	}
	if old := watches[firstID]; old == nil || old.Active || old.EndReason != "replaced" {
		t.Fatalf("durable old watch %s = %+v, want inactive replaced", firstID, old)
	}
	newID := active[0].ID
	if current := watches[newID]; current == nil || !current.Active {
		t.Fatalf("durable current watch %s = %+v, want active", newID, current)
	}
}

func TestWatchIdempotentReconfigureWithDetachedPendingDoesNotRegisterNewWatch(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.enqueue = func(delivery.JobNotification) {}
	rec, _ := jm.createShell(createShellOpts{Command: "sleep 30"})
	t.Cleanup(func() { finishRunningTestJob(t, jm, rec.JobID) })

	args := watch.Request{
		Target:      rec.JobID,
		OutputMatch: "ready",
		Send:        &watch.Send{To: watch.Caller},
	}
	res, err := jm.configureWatch(args)
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	firstID := res.WatchID

	key := watchKey{VisibleSessionID: jm.sessionID, Target: rec.JobID, SendTo: watch.Caller}
	jm.mu.Lock()
	existing := jm.watches.Get(key)
	if existing == nil {
		jm.mu.Unlock()
		t.Fatal("installed watch not found")
	}
	pendingKey := jobstore.WatchSendKey{
		VisibleSessionID:        jm.sessionID,
		WatchTarget:             rec.JobID,
		ResolvedWatchedIdentity: rec.JobID,
		ResolvedSendTo:          watch.Caller,
		WatchGeneration:         jobstore.NewWatchGeneration(),
	}
	detached := &watchConfig{
		target:     rec.JobID,
		send:       &watch.Send{To: watch.Caller},
		generation: pendingKey.WatchGeneration,
		pending: map[jobstore.WatchSendKey]*jobstore.WatchSendState{
			pendingKey: {
				Key:           pendingKey,
				DeliveryID:    "watch_delivery_detached",
				UpdateSeq:     1,
				Frame:         "observe",
				TriggerReason: "output_match: ready",
			},
		},
		pendingOrder: []jobstore.WatchSendKey{pendingKey},
	}
	jm.watches.MarkDetached(detached)
	jm.mu.Unlock()

	again, err := jm.configureWatch(args)
	if err != nil {
		t.Fatalf("idempotent reconfigure: %v", err)
	}
	if again.WatchID != firstID {
		t.Fatalf("idempotent reconfigure changed watch id: %s -> %s", firstID, again.WatchID)
	}
	watches, err := jm.store.LoadWatches()
	if err != nil {
		t.Fatalf("LoadWatches: %v", err)
	}
	if len(watches) != 1 {
		t.Fatalf("durable watches = %+v, want exactly one active watch", watches)
	}
	if current := watches[firstID]; current == nil || !current.Active {
		t.Fatalf("durable watch %s = %+v, want active", firstID, current)
	}
}

func TestWatchHistoryRecordsTerminalAutoRemoval(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.enqueue = func(delivery.JobNotification) {}
	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	res, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"})
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	code := 0
	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	if jm.watchCount() != 0 {
		t.Fatalf("watch should auto-remove on terminal, count=%d", jm.watchCount())
	}
	hist := jm.recentWatchSummaries()
	if len(hist) != 1 || hist[0].EndReason != "auto_removed_terminal" || hist[0].Source != rec.JobID {
		t.Fatalf("recent_watches = %+v, want one auto_removed_terminal entry", hist)
	}
	watches, err := jm.store.LoadWatches()
	if err != nil {
		t.Fatalf("LoadWatches: %v", err)
	}
	if w := watches[res.WatchID]; w == nil || w.Active || w.EndReason != "auto_removed_terminal" {
		t.Fatalf("durable watch %s = %+v, want inactive auto_removed_terminal", res.WatchID, w)
	}
}

func TestTerminalWatchAutoRemovalAppendFailureKeepsWatchReachable(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.enqueue = func(delivery.JobNotification) {}
	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	res, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"})
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	key := watchKey{VisibleSessionID: jm.sessionID, Target: rec.JobID}
	jm.mu.Lock()
	cfg := jm.watches.Get(key)
	jm.mu.Unlock()
	if cfg == nil {
		t.Fatal("watch config missing before terminal finalize")
	}

	realAppendEvents := jm.appendEvents
	appendErr := errors.New("append watch clear failed")
	jm.appendEvents = func(events []jobstore.Event) error {
		for _, event := range events {
			if event.Kind == jobstore.EventWatchCleared {
				return appendErr
			}
		}
		if realAppendEvents != nil {
			return realAppendEvents(events)
		}
		for _, event := range events {
			if err := jm.appendEvent(event); err != nil {
				return err
			}
		}
		return nil
	}

	code := 0
	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code); !errors.Is(err, appendErr) {
		t.Fatalf("finalize error = %v, want append failure", err)
	}
	jm.mu.Lock()
	currentCfg := jm.watches.Get(key)
	jm.mu.Unlock()
	stillReachable := currentCfg == cfg
	if !stillReachable {
		t.Fatal("watch config was detached before clear event became durable")
	}
	if jm.watchCount() != 1 {
		t.Fatalf("watch count after failed clear append = %d, want 1", jm.watchCount())
	}
	watches, err := jm.store.LoadWatches()
	if err != nil {
		t.Fatalf("LoadWatches: %v", err)
	}
	if w := watches[res.WatchID]; w == nil || !w.Active {
		t.Fatalf("durable watch %s = %+v, want still active after failed clear append", res.WatchID, w)
	}
	if hist := jm.recentWatchSummaries(); len(hist) != 0 {
		t.Fatalf("recent_watches after failed clear append = %+v, want empty", hist)
	}

	jm.appendEvents = realAppendEvents
	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("retry finalize: %v", err)
	}
	if jm.watchCount() != 0 {
		t.Fatalf("watch count after retry = %d, want 0", jm.watchCount())
	}
}

func TestKeptSyncTerminalWatchAppendFailureKeepsRetryState(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.enqueue = func(delivery.JobNotification) {}
	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	if _, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"}); err != nil {
		t.Fatalf("install: %v", err)
	}
	jm.mu.Lock()
	run := jm.runs.Get(rec.JobID)
	key := watchKey{VisibleSessionID: jm.sessionID, Target: rec.JobID}
	cfg := jm.watches.Get(key)
	jm.mu.Unlock()
	if run == nil || cfg == nil {
		t.Fatalf("setup run=%v cfg=%v, want both present", run != nil, cfg != nil)
	}

	realAppendEvent := jm.appendEvent
	finishedAppends := 0
	jm.appendEvent = func(event jobstore.Event) error {
		if event.Kind == jobstore.EventJobFinished {
			finishedAppends++
		}
		return realAppendEvent(event)
	}
	realAppendEvents := jm.appendEvents
	appendErr := errors.New("append watch clear failed")
	jm.appendEvents = func(events []jobstore.Event) error {
		for _, event := range events {
			if event.Kind == jobstore.EventWatchCleared {
				return appendErr
			}
		}
		if realAppendEvents != nil {
			return realAppendEvents(events)
		}
		for _, event := range events {
			if err := jm.appendEvent(event); err != nil {
				return err
			}
		}
		return nil
	}

	code := 0
	if err := jm.finalizeKeptSync(run, jobstore.StatusCompleted, "exit_zero", &code); !errors.Is(err, appendErr) {
		t.Fatalf("finalizeKeptSync error = %v, want append failure", err)
	}
	jm.mu.Lock()
	cur := jm.runs.Get(rec.JobID)
	stillRunning := cur == run
	currentCfg := jm.watches.Get(key)
	stillWatching := currentCfg == cfg
	jm.mu.Unlock()
	if !stillRunning {
		t.Fatal("kept-sync run was removed before watch clear became durable")
	}
	if !stillWatching {
		t.Fatal("watch config was detached before watch clear became durable")
	}

	jm.appendEvents = realAppendEvents
	if err := jm.finalizeKeptSync(run, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("retry finalizeKeptSync: %v", err)
	}
	if finishedAppends != 1 {
		t.Fatalf("job_finished appends = %d, want one durable terminal across retry", finishedAppends)
	}
	remaining, _, _ := jm.recordForRead(rec.JobID)
	running := remaining != nil
	watching := jm.watchCount() != 0
	if running || watching {
		t.Fatalf("retry left running=%v watching=%v, want both removed", running, watching)
	}
}

func TestKeptSyncRetryDoesNotArmOwnerNotification(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }
	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	if _, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"}); err != nil {
		t.Fatalf("install: %v", err)
	}
	run, _, _ := jm.recordForRead(rec.JobID)
	if run == nil {
		t.Fatal("running job missing")
	}

	realAppendEvents := jm.appendEvents
	appendErr := errors.New("append watch clear failed")
	failed := false
	jm.appendEvents = func(events []jobstore.Event) error {
		for _, event := range events {
			if event.Kind == jobstore.EventWatchCleared && !failed {
				failed = true
				return appendErr
			}
		}
		return realAppendEvents(events)
	}

	code := 0
	jm.keptSyncFinalization(run, jobstore.StatusCompleted, "exit_zero", &code).UntilDurable(jm.clock)
	if !failed {
		t.Fatal("test did not exercise the kept-sync retry path")
	}
	// The retried finalize produces exactly ONE watch notification: the
	// never-fired end notice (this watch's "ready" can never match a job that
	// completed with zero output — kata y0re). One, not two, is the retry
	// half of the contract: the failed first attempt must not double the
	// notice. Owner-notification arming stays at zero either way, which is
	// what this test's name promises.
	if len(notified) != 1 {
		t.Fatalf("kept-sync retry enqueued %d notifications, want exactly the one end notice: %+v", len(notified), notified)
	}
	if notified[0].JobType != "watch" || !strings.HasPrefix(notified[0].Reason, "watch ended: ") {
		t.Fatalf("kept-sync retry's one notification is not the watch end notice: %+v", notified[0])
	}
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Kind == jobstore.EventJobNotificationPending {
			t.Fatalf("kept-sync retry armed owner notification: %+v", event)
		}
	}
	if pending := loadWatchSendRecord(t, jm).Pending; len(pending) != 0 {
		t.Fatalf("pending watch sends = %+v, want none", pending)
	}
	remaining, _, _ := jm.recordForRead(rec.JobID)
	if remaining != nil {
		t.Fatal("kept-sync retry left job running")
	}
}

func TestKeptSyncTerminalWatchAppendFailureDefersNotification(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }
	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	if _, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"}); err != nil {
		t.Fatalf("install: %v", err)
	}
	run, _, _ := jm.recordForRead(rec.JobID)
	if run == nil {
		t.Fatal("running job missing")
	}
	// Non-matching output: the watch ends without ever having fired, so the one
	// notification at stake is the teardown frame the durable clear gates.
	if _, err := jm.appendJobOutput(rec.JobID, run.Output, []byte("still working")); err != nil {
		t.Fatalf("append output: %v", err)
	}

	realAppendEvents := jm.appendEvents
	appendErr := errors.New("append watch clear failed")
	failed := false
	jm.appendEvents = func(events []jobstore.Event) error {
		for _, event := range events {
			if event.Kind == jobstore.EventWatchCleared && !failed {
				failed = true
				return appendErr
			}
		}
		return realAppendEvents(events)
	}

	code := 0
	if err := jm.finalizeKeptSync(run, jobstore.StatusCompleted, "exit_zero", &code); !errors.Is(err, appendErr) {
		t.Fatalf("finalizeKeptSync error = %v, want append failure", err)
	}
	if len(notified) != 0 {
		t.Fatalf("failed durable clear emitted notifications: %+v", notified)
	}

	jm.appendEvents = realAppendEvents
	if err := jm.finalizeKeptSync(run, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("retry finalizeKeptSync: %v", err)
	}
	if len(notified) != 1 || !strings.Contains(notified[0].Reason, "condition never matched") {
		t.Fatalf("notifications = %+v, want one watch-ended-unfired teardown frame after the retry", notified)
	}
}

func TestWatchHistoryRecordsClear(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.enqueue = func(delivery.JobNotification) {}
	rec, _ := jm.createShell(createShellOpts{Command: "sleep 30"})
	t.Cleanup(func() { finishRunningTestJob(t, jm, rec.JobID) })
	res, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"})
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	if _, err := jm.clearWatchByID(res.WatchID); err != nil {
		t.Fatalf("clear: %v", err)
	}
	hist := jm.recentWatchSummaries()
	if len(hist) != 1 || hist[0].EndReason != "cleared" {
		t.Fatalf("recent_watches = %+v, want one cleared entry", hist)
	}
}

func TestWatchHistoryCountsTerminalFlushDeliveries(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.enqueue = func(delivery.JobNotification) {}
	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	if _, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"}); err != nil {
		t.Fatalf("install: %v", err)
	}
	// An unterminated final line matches as its bytes arrive — the byte-window
	// scanner never waits for a terminator — and that fire must be counted in
	// recent_watches after the job goes terminal.
	run, _, _ := jm.recordForRead(rec.JobID)
	if _, err := jm.appendJobOutput(rec.JobID, run.Output, []byte("server ready")); err != nil {
		t.Fatalf("append: %v", err)
	}
	code := 0
	jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code)

	hist := jm.recentWatchSummaries()
	if len(hist) != 1 || hist[0].EndReason != "auto_removed_terminal" {
		t.Fatalf("recent_watches = %+v, want one auto_removed_terminal entry", hist)
	}
	if hist[0].Deliveries < 1 {
		t.Fatalf("recent_watches deliveries = %d, want >=1 (terminal-flush match counted)", hist[0].Deliveries)
	}
}

// A parent observer's invalid watch configuration is rejected, and the repair
// error names the watcher's own result tool so a session that renamed it is not
// sent to a tool it does not have.
func TestWatchRepairErrorsNameTheResultTool(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		resultTool string
	}{
		{"default", ""},
		{"renamed", "respond"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jm := newTestJM(t)

			_, outputMatchErr := jm.configureWatch(watch.Request{Target: "caller", OutputMatch: "APPROVAL_REQUEST", Events: []string{"communicate"}, ResultTool: tc.resultTool})
			if outputMatchErr == nil {
				t.Fatal("an output_match on a parent observer watch was accepted")
			}
			eventFilterErr := watch.ValidateEvents(watch.Request{Events: []string{"communicate"}, EventFilter: &watch.EventFilter{}, ResultTool: tc.resultTool})
			if eventFilterErr == nil {
				t.Fatal("an event_filter on a parent observer watch was accepted")
			}

			// Name the tool the session actually has: the renamed case must not
			// mention the default one at all.
			wantTool := "communicate"
			if tc.resultTool != "" {
				wantTool = tc.resultTool
			}
			if !strings.HasPrefix(outputMatchErr.Error(), "invalid_request:") {
				t.Fatalf("output_match error = %v, want invalid_request", outputMatchErr)
			}
			if !strings.HasPrefix(eventFilterErr.Error(), "invalid_request:") {
				t.Fatalf("event_filter error = %v, want invalid_request", eventFilterErr)
			}
			if !strings.Contains(outputMatchErr.Error(), "`"+wantTool+"` (`next=\"send_and_end_turn\"`)") {
				t.Fatalf("output_match repair does not name %q: %s", wantTool, outputMatchErr)
			}
			if !strings.Contains(eventFilterErr.Error(), "`"+wantTool+"` (`next=\"send_and_end_turn\"`)") {
				t.Fatalf("event_filter repair does not name %q: %s", wantTool, eventFilterErr)
			}
			if tc.resultTool != "" {
				if strings.Contains(outputMatchErr.Error(), "`communicate`") {
					t.Fatalf("output_match repair mentions default tool despite rename: %s", outputMatchErr)
				}
				if strings.Contains(eventFilterErr.Error(), "`communicate`") {
					t.Fatalf("event_filter repair mentions default tool despite rename: %s", eventFilterErr)
				}
			}
		})
	}
}

// A watch config owns its own copy of the mutable arguments it was built
// from: a caller that edits its request afterwards changes nothing about the
// installed watch.
func TestNewWatchConfigDoesNotAliasTheRequest(t *testing.T) {
	args := watch.Request{
		Target:      "job_config",
		OutputMatch: "ready",
		Events:      []string{"assistant.tool"},
		Every:       2,
		EventFilter: &watch.EventFilter{ToolName: "read_file", Status: "ok"},
		Send:        &watch.Send{To: "dlg_config"},
	}
	cfg, err := newWatchConfig(args, time.Unix(1, 0).UTC(), "")
	if err != nil {
		t.Fatalf("newWatchConfig: %v", err)
	}
	if cfg.send == args.Send || cfg.eventFilter == args.EventFilter {
		t.Fatalf("config shares its send or filter with the request: %+v", cfg)
	}
	args.Send.To = "mutated"
	args.EventFilter.ToolName = "mutated"
	args.Events[0] = "job.notification"
	if cfg.send.To != "dlg_config" || cfg.eventFilter.ToolName != "read_file" || cfg.events[0] != "assistant.tool" {
		t.Fatalf("config changed after the request was edited: send=%+v filter=%+v events=%v", cfg.send, cfg.eventFilter, cfg.events)
	}
}

// An output_match pattern that does not compile is refused as a bad request
// before any watch exists.
func TestNewWatchConfigRefusesAnOutputMatchThatDoesNotCompile(t *testing.T) {
	_, err := newWatchConfig(watch.Request{Target: "job_config", OutputMatch: "("}, time.Unix(1, 0).UTC(), "")
	if err == nil || !strings.HasPrefix(err.Error(), "invalid_request:") {
		t.Fatalf("error = %v, want an invalid_request error", err)
	}
}

// Configuring a watch whose output_match does not compile fails the install
// without leaving a watch behind.
func TestConfigureWatchRefusesAnOutputMatchThatDoesNotCompile(t *testing.T) {
	jm := newOutputWatchManager(t)
	rec := createJobWithOutput(t, jm, "output\n")
	_, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "("})
	if err == nil || !strings.HasPrefix(err.Error(), "invalid_request:") {
		t.Fatalf("error = %v, want an invalid_request error", err)
	}
	if count := jm.watchCount(); count != 0 {
		t.Fatalf("refused install left %d watches", count)
	}
}

// A job running in this manager is a watchable target until its runtime marks
// it terminal or finalizing; each state is refused as target_terminal, and
// only a terminal job is eligible for catch-up.
func TestWatchTargetStateOfARunningJob(t *testing.T) {
	jm := newOutputWatchManager(t)
	rec, err := jm.createShell(createShellOpts{Command: "watch target fixture"})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	if err := jm.validateWatchTarget(rec.JobID); err != nil {
		t.Fatalf("running target refused: %v", err)
	}
	if status, _, terminal, err := jm.terminalWatchTargetStatus(rec.JobID); err != nil || terminal || status != "" {
		t.Fatalf("running target status = (%q, %v, %v)", status, terminal, err)
	}

	// A store record that already reads finished does not make a job the
	// runtime still holds as running eligible for catch-up: its output is
	// still settling.
	finished := time.Unix(2, 0).UTC()
	if err := jm.appendEvent(jobstore.Event{
		Kind: jobstore.EventJobFinished, TS: finished, JobID: rec.JobID,
		Status: jobstore.StatusCompleted, EndedAt: &finished,
	}); err != nil {
		t.Fatalf("journal finish: %v", err)
	}
	if status, _, terminal, err := jm.terminalWatchTargetStatus(rec.JobID); err != nil || terminal || status != "" {
		t.Fatalf("running job with a finished store record: status = (%q, %v, %v), want not eligible", status, terminal, err)
	}

	jm.mu.Lock()
	run := jm.runs.Get(rec.JobID)
	run.Terminal = &job.TerminalJob{Status: jobstore.StatusCompleted}
	jm.mu.Unlock()
	if err := jm.validateWatchTarget(rec.JobID); err == nil || !strings.HasPrefix(err.Error(), "target_terminal:") {
		t.Fatalf("terminal runtime target error = %v, want target_terminal", err)
	}
	if status, _, terminal, err := jm.terminalWatchTargetStatus(rec.JobID); err != nil || !terminal || status != jobstore.StatusCompleted {
		t.Fatalf("terminal runtime target status = (%q, %v, %v)", status, terminal, err)
	}

	jm.mu.Lock()
	run.Terminal = nil
	run.Finalize = &job.FinalizeAttempt{Done: make(chan struct{})}
	jm.mu.Unlock()
	if err := jm.validateWatchTarget(rec.JobID); err == nil || !strings.HasPrefix(err.Error(), "target_terminal:") {
		t.Fatalf("finalizing target error = %v, want target_terminal", err)
	}
	if status, _, terminal, err := jm.terminalWatchTargetStatus(rec.JobID); err != nil || terminal || status != "" {
		t.Fatalf("finalizing target status = (%q, %v, %v), want not eligible for catch-up", status, terminal, err)
	}
}

// A store that cannot be read fails target validation and terminal lookup
// with the store's error. It is not reported as a missing target.
func TestWatchTargetChecksReportAnUnreadableStore(t *testing.T) {
	jm := newOutputWatchManager(t)
	if err := jm.closeStoreOnly(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	err := jm.validateWatchTarget("job_missing")
	if err == nil || errors.Is(err, watch.ErrTargetNotFound) {
		t.Fatalf("validateWatchTarget error = %v, want the store failure", err)
	}
	if _, _, terminal, err := jm.terminalWatchTargetStatus("job_missing"); err == nil || terminal {
		t.Fatalf("terminalWatchTargetStatus = terminal %v err %v, want the store failure", terminal, err)
	}
}

// A watched job's causal provenance is a private copy of what the store
// holds. Session targets, unknown jobs, and an unreadable store have none.
func TestJobProvenanceForWatch(t *testing.T) {
	jm := newOutputWatchManager(t)
	now := time.Unix(1, 0).UTC()
	stored := provenance.WithWatch(nil, "ancestor", "g0", "d0", jm.sessionID, "job_provenance")
	if err := jm.appendEvent(jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: now, JobID: "job_provenance", Type: jobstore.JobShell,
		OwnerSessionID: jm.sessionID, VisibleToSession: jm.sessionID, StartedAt: &now, Provenance: stored,
	}); err != nil {
		t.Fatalf("seed job: %v", err)
	}

	if got := jobProvenanceForWatch(jm, watch.Caller); got != nil {
		t.Fatalf("session target provenance = %+v, want none", got)
	}
	got := jobProvenanceForWatch(jm, "job_provenance")
	if got == nil || got == stored {
		t.Fatalf("stored job provenance = %p (store copy %p), want a distinct copy", got, stored)
	}
	if got := jobProvenanceForWatch(jm, "job_unknown"); got != nil {
		t.Fatalf("unknown job provenance = %+v, want none", got)
	}

	if err := jm.closeStoreOnly(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	if got := jobProvenanceForWatch(jm, "job_provenance"); got != nil {
		t.Fatalf("provenance from an unreadable store = %+v, want none", got)
	}
}

// configureWatch rejects an empty target before any normalization.
func TestS1Cov_configureWatch_EmptyTarget(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	if res, err := jm.configureWatch(watch.Request{Target: ""}); err == nil || res.Watching || jm.watchCount() != 0 {
		t.Fatalf("configure empty target = (%+v, %v), live watches = %d", res, err, jm.watchCount())
	}
}

func TestS1Cov_validateWatchTarget_CorruptLog(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	now := jm.now()
	if err := jm.appendEvent(jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: now, JobID: "job_seed",
		Type: jobstore.JobShell, OwnerSessionID: jm.sessionID, StartedAt: &now,
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	s1cov_corruptJobLog(t, filepath.Join(jm.dir, "jobs.jsonl"))
	if err := jm.validateWatchTarget("job_absent"); err == nil {
		t.Fatal("corrupt log must fail target validation")
	}
}

func TestS1Cov_terminalWatchTargetStatus(t *testing.T) {
	t.Parallel()
	t.Run("session_target", func(t *testing.T) {
		jm := newTestJM(t)
		status, _, terminal, err := jm.terminalWatchTargetStatus(watch.Caller)
		if err != nil || terminal || status != "" {
			t.Fatalf("session target = %q/%v/%v, want empty/false/nil", status, terminal, err)
		}
	})
	t.Run("running_store_record_not_terminal", func(t *testing.T) {
		jm := newTestJM(t)
		now := jm.now()
		if err := jm.appendEvent(jobstore.Event{
			Kind: jobstore.EventJobStarted, TS: now, JobID: "job_run",
			Type: jobstore.JobShell, OwnerSessionID: jm.sessionID, StartedAt: &now,
		}); err != nil {
			t.Fatalf("seed: %v", err)
		}
		status, _, terminal, err := jm.terminalWatchTargetStatus("job_run")
		if err != nil || terminal || status != "" {
			t.Fatalf("running record = %q/%v/%v, want empty/false/nil", status, terminal, err)
		}
	})
	t.Run("corrupt_log", func(t *testing.T) {
		jm := newTestJM(t)
		now := jm.now()
		if err := jm.appendEvent(jobstore.Event{
			Kind: jobstore.EventJobStarted, TS: now, JobID: "job_x",
			Type: jobstore.JobShell, OwnerSessionID: jm.sessionID, StartedAt: &now,
		}); err != nil {
			t.Fatalf("seed: %v", err)
		}
		s1cov_corruptJobLog(t, filepath.Join(jm.dir, "jobs.jsonl"))
		if _, _, _, err := jm.terminalWatchTargetStatus("job_absent"); err == nil {
			t.Fatal("corrupt log must error")
		}
	})
}

// A watch request on a store that has been closed fails with the store's own
// error, whether the request names a job that was never recorded or a job
// whose recorded state would have allowed a catch-up, and installs nothing.
func TestConfigureWatchOnAClosedStoreFailsWithTheStoreFault(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	if err := jm.closeStoreOnly(); err != nil {
		t.Fatal(err)
	}

	res, err := jm.configureWatch(watch.Request{Target: "job_missing", OutputMatch: "ready"})
	if !errors.Is(err, jobstore.ErrStoreClosed) {
		t.Fatalf("configureWatch = (%+v, %v), want ErrStoreClosed", res, err)
	}
	if res.Watching || res.Fired || jm.watchCount() != 0 {
		t.Fatalf("result = %+v with %d live watches, want nothing installed", res, jm.watchCount())
	}
}

// A job that is recorded as running but has no live run cannot be watched. If
// the store is lost between the first check and the one made under the lock,
// the request fails with the store's error and installs nothing.
func TestConfigureWatchReportsAStoreLostBeforeTheTargetIsRevalidated(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	journalJob(t, jm, "job_revalidate", jm.sessionID, "", jm.now())

	_, err := jm.configureWatchWithHooks(
		watch.Request{Target: "job_revalidate", Events: []string{"job.notification"}},
		watchConfigureHooks{beforeTargetRevalidate: func(string) {
			if closeErr := jm.closeStoreOnly(); closeErr != nil {
				t.Errorf("close store: %v", closeErr)
			}
		}},
	)
	if !errors.Is(err, jobstore.ErrStoreClosed) {
		t.Fatalf("configureWatch error = %v, want ErrStoreClosed", err)
	}
	if jm.watchCount() != 0 {
		t.Fatalf("live watches = %d, want none", jm.watchCount())
	}
}

// Replacing a watch is one durable step. When it cannot be written the old
// watch stays installed and unchanged, and the same request succeeds once the
// store accepts writes again.
func TestConfigureWatchReplacementThatCannotBeWrittenKeepsTheOldWatch(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	first, err := jm.configureWatch(watch.Request{Target: watch.Caller, Events: []string{"job.notification"}})
	if err != nil {
		t.Fatal(err)
	}
	fault := errors.New("replacement append fault")
	realAppendEvents := jm.appendEvents
	jm.appendEvents = func([]jobstore.Event) error { return fault }

	replacement := watch.Request{Target: watch.Caller, Events: []string{"communicate"}}
	if _, err := jm.configureWatch(replacement); !errors.Is(err, fault) {
		t.Fatalf("configureWatch error = %v, want the append fault", err)
	}
	live := inspectLiveWatches(t, jm)
	if len(live) != 1 || live[0] != first.WatchID {
		t.Fatalf("live watches = %v, want only the original %q", live, first.WatchID)
	}

	jm.appendEvents = realAppendEvents
	res, err := jm.configureWatch(replacement)
	if err != nil || !res.ReplacedExisting || res.WatchID == first.WatchID {
		t.Fatalf("configureWatch after the fault = (%+v, %v), want the replacement installed", res, err)
	}
}

func newRunningWatchTarget(t *testing.T) (*jobManager, watch.Request, watchKey) {
	t.Helper()
	jm := newTestJM(t)
	rec, err := jm.createShell(createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, jm, rec.JobID) })
	args := watch.Request{Target: rec.JobID, OutputMatch: "ready", Send: &watch.Send{To: watch.Caller}}
	key := watchKey{VisibleSessionID: jm.sessionID, Target: rec.JobID, SendTo: watch.Caller}
	return jm, args, key
}

// While a watch install tears down the residue of an earlier watch on its key,
// another installer can take the key. The first call then returns the watch that
// won instead of overwriting it.
func TestConfigureWatchReturnsTheWatchInstalledWhileItToreDownResidue(t *testing.T) {
	t.Parallel()
	jm, args, key := newRunningWatchTarget(t)
	w2watch_seedDetachedPending(t, jm, "w_old", key.Target, key.SendTo)
	winner, err := newWatchConfig(watch.Request{Target: key.Target, OutputMatch: "other", Send: &watch.Send{To: key.SendTo}}, jm.now(), "")
	if err != nil {
		t.Fatal(err)
	}
	res, err := jm.configureWatchWithHooks(args, watchConfigureHooks{afterDetachedTeardown: func(key watchKey) {
		jm.mu.Lock()
		jm.watches.Put(key, winner)
		jm.mu.Unlock()
	}})
	if err != nil {
		t.Fatalf("configureWatch: %v", err)
	}
	if res.WatchID != winner.watchID {
		t.Fatalf("returned watch %q, want the one installed meanwhile %q", res.WatchID, winner.watchID)
	}
	jm.mu.Lock()
	live := jm.watches.Get(key)
	jm.mu.Unlock()
	if live != winner {
		t.Fatalf("watch at the key = %v, want the winner left in place", live)
	}
}

// inspectLiveWatches returns the ids of the manager's live watches.
func inspectLiveWatches(t *testing.T, jm *jobManager) []string {
	t.Helper()
	rows := jm.watchStatusSnapshots()
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.cfg.ID)
	}
	return ids
}

// Installing a watch on a running job writes the registration durably. When the
// store is gone the install fails with the store's error and no watch is left
// live, including for the receiver-internal sends a parent installs for a
// delegate.
func TestConfigureWatchOnARunningJobWithAClosedStoreInstallsNothing(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, err := jm.createShell(createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		jm.mu.Lock()
		jm.runs.Remove(rec.JobID)
		jm.mu.Unlock()
	})
	if err := jm.closeStoreOnly(); err != nil {
		t.Fatal(err)
	}

	_, err = jm.configureWatch(watch.Request{
		Target:               rec.JobID,
		Events:               []string{"job.notification"},
		Send:                 &watch.Send{To: "dlg_observer"},
		ReceiverSendInternal: true,
		ReceiverSessionID:    "S-observer",
	})
	if !errors.Is(err, jobstore.ErrStoreClosed) {
		t.Fatalf("configureWatch error = %v, want ErrStoreClosed", err)
	}
	if jm.watchCount() != 0 {
		t.Fatalf("live watches = %d, want none", jm.watchCount())
	}
}

func TestS1Cov_configureWatch_RegisterAppendFailure(t *testing.T) {
	t.Parallel()
	checkWatchRegistrationFailure(t, watch.Caller)
}

func TestW2Watch_configureWatchRegisteredAppendError(t *testing.T) {
	t.Parallel()
	checkWatchRegistrationFailure(t, "*")
}

func checkWatchRegistrationFailure(t *testing.T, target string) {
	t.Helper()
	jm := newTestJM(t)
	t.Cleanup(func() { closeJobJournal(t, jm.store) })
	fault := errors.New("injected watch-registered append failure")
	w2watch_failAppendEventsOnKind(jm, jobstore.EventWatchRegistered, fault)
	res, err := jm.configureWatch(watch.Request{Target: target, Events: []string{"job.notification"}})
	if !errors.Is(err, fault) {
		t.Fatalf("configureWatch error = %v, want registration failure", err)
	}
	if installed := jm.watchCount(); res.Watching || res.Fired || installed != 0 {
		t.Fatalf("failed registration returned %+v with %d live watches", res, installed)
	}
	if records, err := jm.store.LoadWatches(); err != nil || len(records) != 0 {
		t.Fatalf("durable watches after failed registration = (%+v, %v), want none", records, err)
	}
}

// An output_match-only watch on a non-running target must load the store to
// decide terminal catch-up eligibility. When that load fails (corrupt log), the
// store error propagates out of configureWatch rather than being swallowed.
func TestW2Watch_configureWatchOutputMatchStoreLoadError(t *testing.T) {
	t.Parallel()
	jm := newWatchManagerWithCorruptJournal(t)

	_, err := jm.configureWatch(watch.Request{Target: "job_absent", OutputMatch: "ready"})
	if _, ok := errors.AsType[*json.SyntaxError](err); !ok {
		t.Fatalf("configureWatch error = %v, want the journal parse failure", err)
	}
}

// An output_match-only watch on an already-terminal target is served as a
// one-shot catch-up, but a bad send target must still be rejected: the terminal
// branch re-validates the send target and returns its error.
func TestW2Watch_configureWatchTerminalCatchupRejectsBadSendTarget(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jobID := terminalShellWithOutput(t, jm, "ready\n")

	_, err := jm.configureWatch(watch.Request{
		Target:      jobID,
		OutputMatch: "ready",
		Send:        &watch.Send{To: "job_not_a_delegate"},
	})
	if err == nil {
		t.Fatal("terminal catch-up with a job_ send target succeeded, want send-target rejection")
	}
}

// A new watch must drain pending frames on its key before registration.
func TestW2Watch_configureWatchNewWithDetachedAppendError(t *testing.T) {
	t.Parallel()
	jm, args, key := newRunningWatchTarget(t)
	w2watch_seedDetachedPending(t, jm, "w_old", key.Target, key.SendTo)

	// The new-watch detached drain writes its dropped tombstones one at a time via
	// appendEvent, so fault that seam rather than the batch seam.
	attempts := failAppendN(jm, jobstore.EventWatchSendDropped, 1)
	if _, err := jm.configureWatch(args); err == nil || attempts.Load() != 1 {
		t.Fatalf("install error = %v after %d drop attempts, want the first drop to fail", err, attempts.Load())
	}

	if jm.watchCount() != 0 {
		t.Fatal("watch registered despite the detached snapshot append failure")
	}
}

// An idempotent reconfigure must leave the original watch live if the drain fails.
func TestW2Watch_configureWatchEqualWithDetachedAppendError(t *testing.T) {
	t.Parallel()
	jm, args, key := newRunningWatchTarget(t)
	res, err := jm.configureWatch(args)
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	firstID := res.WatchID

	w2watch_seedDetachedPending(t, jm, "w_old", key.Target, key.SendTo)

	appendErr := errors.New("equal-path detached drain append failed")
	w2watch_failAppendEventsOnKind(jm, jobstore.EventWatchSendDropped, appendErr)

	if _, err := jm.configureWatch(args); !errors.Is(err, appendErr) {
		t.Fatalf("idempotent reconfigure error = %v, want the drain append failure", err)
	}

	observed, _ := jm.observeWatchByID(firstID)
	if observed == nil {
		t.Fatalf("existing watch changed after failed drain: %+v (want %s intact)", observed, firstID)
	}
}

func seedLiveWatchRowsLocked(jm *jobManager, configs ...*watchConfig) {
	for _, cfg := range configs {
		key := watchKey{Target: cfg.target, ReceiverSessionID: cfg.receiverSessionID, ReceiverDelegateID: cfg.receiverDelegateID}
		jm.watches.Put(key, cfg)
	}
}

func checkLiveWatchPairFirst(t *testing.T, got watch.ListResult, wantCount int) {
	t.Helper()
	if got.Count != wantCount || len(got.Watches) != wantCount {
		t.Fatalf("watch count = %d, want %d (%+v)", got.Count, wantCount, got.Watches)
	}
	a, b := got.Watches[0], got.Watches[1]
	if a.WatchID != "wa" || b.WatchID != "wb" || !a.Watching || !b.Watching {
		t.Fatalf("want live watches wa then wb, got %+v", got.Watches)
	}
}

// watchListToolResultForReceiverShapes enumerates only the live, terminal-flush, and
// historical watches that belong to the given receiver, skipping non-matching
// ones, and orders the live set by source then watch id.
func TestS1Cov_watchListToolResultForReceiverShapes(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	const rsID, rdID = "RS", "RD"

	// Empty receiver session id yields an empty result before any scan.
	if got := jm.watchListToolResultForReceiverShapes("", ""); got.Count != 0 || len(got.Watches) != 0 || len(got.RecentWatches) != 0 {
		t.Fatalf("empty receiver → %+v, want empty", got)
	}

	jm.mu.Lock()
	seedLiveWatchRowsLocked(jm,
		&watchConfig{watchID: "wa", sourcePublic: "aaa", target: "job_a", receiverSessionID: rsID, receiverDelegateID: rdID},
		&watchConfig{watchID: "wb", sourcePublic: "bbb", target: "job_b", receiverSessionID: rsID, receiverDelegateID: rdID},
		&watchConfig{watchID: "wo", sourcePublic: "ccc", target: "job_c", receiverSessionID: "OTHER", receiverDelegateID: rdID},
	)

	// terminalFlush: a matching detached config (distinct watchID) is appended;
	// a non-matching one and one whose watchID is already active are skipped.
	flushMatch := &watchConfig{watchID: "wf", sourcePublic: "zzz", target: "job_f", receiverSessionID: rsID, receiverDelegateID: rdID}
	flushDup := &watchConfig{watchID: "wa", sourcePublic: "aaa", target: "job_a", receiverSessionID: rsID, receiverDelegateID: rdID}
	flushOther := &watchConfig{watchID: "wx", sourcePublic: "yyy", target: "job_x", receiverSessionID: "OTHER", receiverDelegateID: rdID}
	jm.watches.MarkDetached(flushMatch)
	jm.watches.MarkDetached(flushDup)
	jm.watches.MarkDetached(flushOther)

	// watchHistory: one matching, one not.
	jm.watchHistory = []watchHistoryEntry{
		{id: "hm", source: "hist", target: "job_h", receiverSessionID: rsID, receiverDelegateID: rdID, endReason: "cleared", endedAt: time.Unix(2000, 0)},
		{id: "ho", source: "hist", target: "job_o", receiverSessionID: "OTHER", receiverDelegateID: rdID, endReason: "cleared", endedAt: time.Unix(2000, 0)},
	}
	jm.mu.Unlock()

	got := jm.watchListToolResultForReceiverShapes(rsID, rdID)
	checkLiveWatchPairFirst(t, got, 3)
	if got.Watches[0].Source != "aaa" || got.Watches[1].Source != "bbb" || got.Watches[2].Source != "zzz" {
		t.Fatalf("receiver watches not ordered by source: %+v", got.Watches)
	}
	if got.Watches[2].WatchID != "wf" || got.Watches[2].Watching {
		t.Fatalf("want both receiver watches followed by the detached watch: %+v", got.Watches)
	}
	if len(got.RecentWatches) != 1 || got.RecentWatches[0].WatchID != "hm" {
		t.Fatalf("receiver history = %+v, want only hm", got.RecentWatches)
	}
}

// watchListToolResult enumerates the session-visible live watches, then the
// detached (terminal-flush) configs whose watch id is not already active, then
// the visible history — ordered by source then watch id. A config whose
// receiverSessionID differs from the manager's own session is invisible and is
// skipped in every rail.
func TestW2Watch_watchListToolResultVisibleToSession(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	jm.mu.Lock()
	seedLiveWatchRowsLocked(jm,
		&watchConfig{watchID: "wa", sourcePublic: "same", target: "job_a"},
		&watchConfig{watchID: "wb", sourcePublic: "same", target: "job_b"},
		&watchConfig{watchID: "wh", sourcePublic: "aaa", target: "job_h", receiverSessionID: "OTHER"},
	)

	// terminalFlush: a visible detached config with a fresh watch id is included;
	// one whose watch id is already active is skipped; one with an empty watch id
	// is skipped; one owned by another session is skipped by visibility.
	flushFresh := &watchConfig{watchID: "wf", sourcePublic: "zzz", target: "job_f"}
	flushDup := &watchConfig{watchID: "wa", sourcePublic: "same", target: "job_a"}
	flushBlank := &watchConfig{watchID: "", sourcePublic: "blank", target: "job_x"}
	flushHidden := &watchConfig{watchID: "wy", sourcePublic: "yyy", target: "job_y", receiverSessionID: "OTHER"}
	jm.watches.MarkDetached(flushFresh)
	jm.watches.MarkDetached(flushDup)
	jm.watches.MarkDetached(flushBlank)
	jm.watches.MarkDetached(flushHidden)

	jm.watchHistory = []watchHistoryEntry{
		{id: "hv", source: "hist", target: "job_hv", endReason: "cleared", endedAt: time.Unix(2000, 0)},
		{id: "ho", source: "hist", target: "job_ho", receiverSessionID: "OTHER", endReason: "cleared", endedAt: time.Unix(2000, 0)},
	}
	jm.mu.Unlock()

	if got := jm.watchListToolResultForReceiverShapes("", ""); got.Count != 0 || len(got.Watches) != 0 || len(got.RecentWatches) != 0 {
		t.Fatalf("empty receiver included session watches: %+v", got)
	}
	got := jm.watchListToolResult()
	checkLiveWatchPairFirst(t, got, 3)
	if got.Watches[2].Source != "zzz" || got.Watches[2].WatchID != "wf" || got.Watches[2].Watching {
		t.Fatalf("detached config not ordered last by source: %+v", got.Watches)
	}
	if len(got.RecentWatches) != 1 || got.RecentWatches[0].WatchID != "hv" {
		t.Fatalf("session history = %+v, want only hv", got.RecentWatches)
	}
}

// Two receiver watches that share a source must tie-break on watch id.
func TestW2Watch_watchListToolResultForReceiverShapesWatchIDTieBreak(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	const rsID, rdID = "RS", "RD"

	jm.mu.Lock()
	seedLiveWatchRowsLocked(jm,
		&watchConfig{watchID: "wa", sourcePublic: "same", target: "job_a", receiverSessionID: rsID, receiverDelegateID: rdID},
		&watchConfig{watchID: "wb", sourcePublic: "same", target: "job_b", receiverSessionID: rsID, receiverDelegateID: rdID},
	)
	jm.mu.Unlock()

	got := jm.watchListToolResultForReceiverShapes(rsID, rdID)
	checkLiveWatchPairFirst(t, got, 2)
}

func TestLiveWatchSummariesForReceiver(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// Empty args → nil.
	if got := jm.liveWatchSummariesForReceiver("", ""); got != nil {
		t.Fatalf("empty receiver args should return nil, got %+v", got)
	}
	if got := jm.liveWatchSummariesForReceiver("sess", ""); got != nil {
		t.Fatalf("empty delegate id should return nil, got %+v", got)
	}

	// Install a watch with a receiver session/delegate.
	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, jm, rec.JobID) })
	res, err := jm.configureWatch(watch.Request{
		Target:             rec.JobID,
		Events:             []string{"assistant.tool"},
		ReceiverSessionID:  "recv_session",
		ReceiverDelegateID: "dlg_recv",
	})
	if err != nil {
		t.Fatalf("configureWatch: %v", err)
	}

	// Matching receiver returns one entry.
	entries := jm.liveWatchSummariesForReceiver("recv_session", "dlg_recv")
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want 1: %+v", len(entries), entries)
	}
	if entries[0].ID == "" || entries[0].ID != res.WatchID {
		t.Fatalf("receiver summary id = %q, want installed watch %q", entries[0].ID, res.WatchID)
	}

	// Non-matching receiver returns zero entries.
	entries = jm.liveWatchSummariesForReceiver("other_session", "dlg_other")
	if len(entries) != 0 {
		t.Fatalf("non-matching entries = %d, want 0: %+v", len(entries), entries)
	}
}

// The durable registry row names who RECEIVES a watch, not just who owns it. A
// receiver watch installs on the OWNER's manager, so owner and visible session
// are both the owner; without the receiver identity nothing in jobs.jsonl can
// tell a cross-session receiver watch from the owner's own watch, and an
// operator reading "no receiver session on this watch" learns nothing — it reads
// the same for a correctly installed parent-source watch and a broken one.
func TestWatchRegistryRowCarriesReceiverIdentity(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, err := jm.createShell(createShellOpts{Command: "go test ./..."})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	if _, err := jm.configureWatch(watch.Request{
		Target:             rec.JobID,
		OutputMatch:        "(FAIL|ok  |PASS)",
		ReceiverSessionID:  "S-observer",
		ReceiverDelegateID: "dlg_obs",
		ReceiverNotify:     func(delivery.JobNotification) {},
	}); err != nil {
		t.Fatalf("install receiver watch: %v", err)
	}

	log, err := os.ReadFile(jm.dir + "/jobs.jsonl")
	if err != nil {
		t.Fatalf("read jobs.jsonl: %v", err)
	}
	for _, want := range []string{`"receiver_session_id":"S-observer"`, `"receiver_delegate_id":"dlg_obs"`} {
		if !strings.Contains(string(log), want) {
			t.Errorf("durable watch registry row missing %s; got:\n%s", want, log)
		}
	}
}

// The folded registry — what evener-doctor and the restore paths read — carries
// the receiver through, so nobody has to re-parse the config snapshot to answer
// "who is watching this".
func TestFoldedWatchRecordCarriesReceiverIdentity(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, err := jm.createShell(createShellOpts{Command: "go test ./..."})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	res, err := jm.configureWatch(watch.Request{
		Target:            rec.JobID,
		OutputMatch:       "(FAIL|ok  |PASS)",
		ReceiverSessionID: "S-observer",
		ReceiverNotify:    func(delivery.JobNotification) {},
	})
	if err != nil {
		t.Fatalf("install receiver watch: %v", err)
	}

	watches, err := jm.store.LoadWatches()
	if err != nil {
		t.Fatalf("load watches: %v", err)
	}
	w := watches[res.WatchID]
	if w == nil {
		t.Fatalf("watch %q missing from the durable registry", res.WatchID)
	}
	if w.ReceiverSessionID != "S-observer" || w.ReceiverDelegateID != "" {
		t.Errorf("folded receiver = %q/%q, want S-observer and no delegate", w.ReceiverSessionID, w.ReceiverDelegateID)
	}
	if w.OwnerSessionID != jm.sessionID || w.VisibleSessionID != jm.sessionID {
		t.Errorf("folded owner/visible = %q/%q, want the owning manager on both — the reason the receiver field is needed", w.OwnerSessionID, w.VisibleSessionID)
	}
}

// An owner's own watch has no receiver, and its row must stay exactly as it was:
// both fields omitempty, so an existing jobs.jsonl folds unchanged.
func TestWatchRegistryRowOmitsReceiverForOwnerWatch(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, err := jm.createShell(createShellOpts{Command: "go test ./..."})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	res, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "(FAIL|ok  |PASS)"})
	if err != nil {
		t.Fatalf("install watch: %v", err)
	}

	log, err := os.ReadFile(jm.dir + "/jobs.jsonl")
	if err != nil {
		t.Fatalf("read jobs.jsonl: %v", err)
	}
	if strings.Contains(string(log), "receiver_") {
		t.Errorf("owner watch row carries a receiver field; got:\n%s", log)
	}
	watches, err := jm.store.LoadWatches()
	if err != nil {
		t.Fatalf("load watches: %v", err)
	}
	w := watches[res.WatchID]
	if w == nil {
		t.Fatalf("watch %q missing from the durable registry", res.WatchID)
	}
	if w.ReceiverSessionID != "" || w.ReceiverDelegateID != "" {
		t.Errorf("owner watch receiver = %q/%q, want both empty", w.ReceiverSessionID, w.ReceiverDelegateID)
	}
}

// FuzzWatchPendingStateProgram keeps the generic pending-state target on the
// registered stable watch path after retirement of loose delegate receivers.
func FuzzWatchPendingStateProgram(f *testing.F) {
	f.Add(byte(0))
	f.Add(byte(1))
	f.Fuzz(func(t *testing.T, variant byte) {
		fixture := newStableWatchRuntimeFixture(t, nil)
		onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{
			Message: fmt.Sprintf("pending-%d", variant),
		})

		pending := fixture.sourceJM.pendingWatchSendDeliveries()
		if len(pending) != 1 {
			t.Fatalf("stable pending deliveries = %d, want 1", len(pending))
		}
		state := pending[0].state
		if !state.StableReceiver || state.SourceDelegateID != "dlg_source" || state.SourceDelegateGeneration != 1 {
			t.Fatalf("stable pending identity = %#v", state)
		}
	})
}

func newWatchManagerWithCorruptJournal(t *testing.T) *jobManager {
	t.Helper()
	jm := newTestJM(t)
	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatal(err)
	}
	// Release the shell output without appending to the damaged journal.
	run, _, _ := jm.recordForRead(rec.JobID)
	output := run.Output
	t.Cleanup(func() { closeJobJournal(t, jm.store) })
	t.Cleanup(func() {
		if err := output.Close(); err != nil {
			t.Error(err)
		}
	})
	s1cov_corruptJobLog(t, filepath.Join(jm.dir, "jobs.jsonl"))
	return jm
}

// w2watch_seedDetachedPending installs a detached (terminal-flush) watch config
// holding one caller-facing pending watch-send for target/sendTo. This is the
// residue a torn-down watch leaves behind, and the shape configureWatch and
// clearWatchByIDMatching must drain when a new config or a clear lands on the
// same key.
func w2watch_seedDetachedPending(t *testing.T, jm *jobManager, watchID, target, sendTo string) *watchConfig {
	t.Helper()
	pendingKey := jobstore.WatchSendKey{
		VisibleSessionID:        jm.sessionID,
		WatchTarget:             target,
		ResolvedWatchedIdentity: target,
		ResolvedSendTo:          sendTo,
		WatchGeneration:         jobstore.NewWatchGeneration(),
	}
	detached := &watchConfig{
		watchID:    watchID,
		target:     target,
		send:       &watch.Send{To: sendTo},
		generation: pendingKey.WatchGeneration,
		pending: map[jobstore.WatchSendKey]*jobstore.WatchSendState{
			pendingKey: {
				Key:           pendingKey,
				DeliveryID:    "watch_delivery_" + watchID,
				UpdateSeq:     1,
				Frame:         "observe",
				TriggerReason: "output_match: ready",
			},
		},
		pendingOrder: []jobstore.WatchSendKey{pendingKey},
	}
	jm.mu.Lock()
	jm.watches.MarkDetached(detached)
	jm.mu.Unlock()
	return detached
}

func w2watch_failAppendEventsOnKind(jm *jobManager, kind jobstore.EventKind, err error) {
	prev := jm.appendEvents
	jm.appendEvents = func(events []jobstore.Event) error {
		for _, e := range events {
			if e.Kind == kind {
				return err
			}
		}
		return prev(events)
	}
}

func crashJobManager(t *testing.T, jm *jobManager) {
	t.Helper()
	if err := jm.closeStoreOnly(); err != nil {
		t.Fatalf("close crashed job store: %v", err)
	}
}

func restartJobManager(t *testing.T, stateDir, sessionID string, enqueue func(delivery.JobNotification)) *jobManager {
	t.Helper()
	jm, err := newJobManagerNoSync(stateDir, sessionID, enqueue)
	if err != nil {
		t.Fatalf("restart job manager: %v", err)
	}
	jm.notifySystem = func(_ string, message string) bool {
		if enqueue != nil {
			enqueue(delivery.JobNotification{Kind: delivery.JobNotificationKindWatch, Status: delivery.JobNotificationEventWatch, Reason: message})
		}
		return true
	}
	freezeClock(jm)
	t.Cleanup(func() { _ = jm.close() })
	if err := jm.reconcileLostJobs(); err != nil {
		t.Fatalf("reconcile lost jobs: %v", err)
	}
	if err := jm.noticeUnrestoredWatchEnds(); err != nil {
		t.Fatalf("notice unrestored watch ends: %v", err)
	}
	return jm
}

// onHubObservation feeds a watch an observation as the bound serving
// generation would, on behalf of the hub watch tests.
func (jm *jobManager) onHubObservation(watchID string, update appwire.SessionWatchUpdate) error {
	return jm.onHubObservationLookup(watchID, update, false, nil)
}

func newActivitySession(t *testing.T, missingDoc string) *Session {
	t.Helper()
	return newSession(t, withConfig(SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		AgentsDocPath:    filepath.Join(t.TempDir(), missingDoc),
	}))
}

func requireSessionActivityInvalidation(t *testing.T, stream <-chan events.SessionEvent, target, owner string, resource appwire.SessionActivityResource) {
	t.Helper()
	for {
		select {
		case event := <-stream:
			if payload, ok := event.Data.(events.SessionActivityChangedData); ok && payload.ThreadID == target && payload.SessionID == owner && slices.Contains(payload.Resources, resource) {
				if payload.Ref != bucketref.RefFor("", target) || event.SessionID == "" {
					t.Fatalf("invalid bridge routing: %+v", event)
				}
				return
			}
		default:
			t.Fatalf("missing %s invalidation target=%s owner=%s", resource, target, owner)
		}
	}
}

// dropSessionActivityIndexCache evicts this root's cached session-activity
// index so a retained read must reconstruct the journals from scratch. The
// key shape must stay in sync with the acquire sites in session_activity.go
// and session_activity_events.go.
func dropSessionActivityIndexCache(stateDir, rootID string) {
	key := stateDir + "\x00" + rootID
	sessionActivityIndexes.Lock()
	if cached := sessionActivityIndexes.entries[key]; cached != nil {
		delete(sessionActivityIndexes.entries, key)
		sessionActivityIndexes.order.Remove(cached.element)
	}
	sessionActivityIndexes.Unlock()
}

func liveAndRetainedDelegatePages(t *testing.T, s *Session) []appwire.SessionDelegatesResponse {
	t.Helper()
	params := appwire.SessionActivityListParams{Ref: bucketref.RefFor("", s.ID())}
	live, err := s.ListActivityDelegates(t.Context(), params)
	if err != nil {
		t.Fatal(err)
	}
	// Drop only this test's disposable index to prove a fresh journal replay.
	dropSessionActivityIndexCache(s.stateDir, s.ID())
	retained, err := LoadSessionActivityDelegates(t.Context(), s.stateDir, s.ID(), params)
	if err != nil {
		t.Fatal(err)
	}
	return []appwire.SessionDelegatesResponse{live, retained}
}

func newSessionActivityChildJournal(t *testing.T, s *Session, delegateID string, at time.Time) (string, *jobstore.Store) {
	t.Helper()
	return newSessionActivityNestedJournal(t, s, delegateID, "", at)
}

// newSessionActivityNestedJournal admits delegateID under parentID, or under the
// root when parentID is empty, and opens its session's job journal.
func newSessionActivityNestedJournal(t *testing.T, s *Session, delegateID, parentID string, at time.Time) (string, *jobstore.Store) {
	t.Helper()
	descriptor := stableToolDescriptor(s, delegateID, parentID)
	controller := s.delegateController
	controller.mu.Lock()
	_, err := controller.appendLocked(delegatestore.Event{Kind: delegatestore.EventDelegateCreated, DelegateID: delegateID, TS: at, Created: &delegatestore.DelegateCreated{Descriptor: descriptor}})
	controller.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	dir := jobsDir(s.stateDir, descriptor.ChildSessionID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := jobstore.Open(filepath.Join(dir, "jobs.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	return descriptor.ChildSessionID, store
}

// realDelegateTree is a root session whose one delegate (parent) spawned one
// delegate of its own (grandchild), both run to completion: three sessions
// deep, built by the real delegate runtime. descendantEvents, when set, sees
// every event the tree's subagent sessions emit, as the daemon's AppWire
// bridge does.
type realDelegateTree struct {
	s                   *Session
	c                   *delegateTreeController
	parent              delegateResult
	parentRuntime       *Session
	grandchildID        string
	grandchildSessionID string
	grandchildRuntime   *Session
}

func newRealDelegateTree(t *testing.T, descendantEvents func(events.SessionEvent)) realDelegateTree {
	t.Helper()
	workspace := t.TempDir()
	s := newSession(t, withDir(workspace), withConfig(SessionConfig{StateDir: t.TempDir(), MaxSubagentDepth: 2, ForceRealIO: true, testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, sandboxProber: bwrapCapableProber(workspace), disableDelegateIdleRelease: true}}), withSteps(
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "spawn-grandchild", Name: "delegate", Arguments: json.RawMessage(`{"prompt":"grandchild activity task"}`), Type: "function"})
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("grandchild done") },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("parent done") },
	))
	if descendantEvents != nil {
		s.SetDescendantEventFunc(descendantEvents)
	}
	one := 1
	parent := s.createDelegate(t.Context(), delegateArgs{Task: "spawn one grandchild", DelegationAllowance: &one})
	if parent.Err != nil {
		t.Fatal(parent.Err)
	}
	sub := s.subagents.get(parent.ChildSessionID)
	if sub == nil {
		t.Fatal("parent runtime not created")
	}
	sub.mu.Lock()
	done := sub.done
	sub.mu.Unlock()
	testwait.Receive(t, "the scripted parent to finish", done)
	c := s.delegateController
	c.mu.Lock()
	parentRuntime := c.live[parent.DelegateID].runtime
	var grandchildID, grandchildSessionID string
	for id, aggregate := range c.durable {
		if aggregate.Descriptor.ParentDelegateID == parent.DelegateID {
			grandchildID = id
			grandchildSessionID = aggregate.Descriptor.ChildSessionID
		}
	}
	grandchildRuntime := c.live[grandchildID].runtime
	c.mu.Unlock()
	if grandchildID == "" || parentRuntime == nil || grandchildRuntime == nil {
		t.Fatal("script did not create a real two-level delegate graph")
	}
	childSub := parentRuntime.subagents.get(grandchildSessionID)
	childSub.mu.Lock()
	childDone := childSub.done
	childSub.mu.Unlock()
	testwait.Receive(t, "the scripted grandchild to finish", childDone)
	return realDelegateTree{s: s, c: c, parent: parent, parentRuntime: parentRuntime, grandchildID: grandchildID, grandchildSessionID: grandchildSessionID, grandchildRuntime: grandchildRuntime}
}

// releaseMiddle releases the settled middle subagent's runtime, and its
// grandchild's with it, through the real idle-release path.
func (tree realDelegateTree) releaseMiddle(t *testing.T) {
	t.Helper()
	claim := claimSettledIdleSubtree(t, tree.c, tree.parent.DelegateID, tree.parentRuntime, tree.grandchildRuntime)
	if err := tree.c.AbortRuntimeReclamation(claim); err != nil {
		t.Fatal(err)
	}
	if !tree.parentRuntime.releaseIdleRuntimeAfterFinalize() {
		t.Fatal("real idle subtree release refused")
	}
}

// TestConditionWatchNote_AcceptedAndSummarised proves a note is the watch's own
// prose payload rather than a timer field: an output_match create carries one,
// and list and inspect both label the watch with it.
func TestConditionWatchNote_AcceptedAndSummarised(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	res, err := jm.configureWatch(watch.Request{Operation: "create", Target: rec.JobID, OutputMatch: "ready", Note: "why I care"})
	if err != nil {
		t.Fatalf("configure: %v", err)
	}
	if res.Note != "why I care" {
		t.Fatalf("create result note = %q, want %q", res.Note, "why I care")
	}
	live := jm.liveWatchSummaries()
	if len(live) != 1 || !strings.Contains(live[0].Condition, "note: why I care") {
		t.Fatalf("list condition = %+v, want it to carry the note", live)
	}
	inspect := jm.inspectWatchByID(res.WatchID)
	if !strings.Contains(inspect.Condition, "note: why I care") {
		t.Fatalf("inspect condition = %q, want it to carry the note", inspect.Condition)
	}
}

// TestConditionWatchNote_RidesTheFiredNotification proves the note reaches the
// model the same way a timer note does: on the notification the match enqueues,
// rendered in the block body.
func TestConditionWatchNote_RidesTheFiredNotification(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	if _, err := jm.configureWatch(watch.Request{Operation: "create", Target: rec.JobID, OutputMatch: "ready", Note: "deploy gate"}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	jm.feedJobOutputWithProvenance(rec.JobID, []byte("server ready\n"), 13, nil)
	if len(notified) != 1 {
		t.Fatalf("match must fire once; got %d: %+v", len(notified), notified)
	}
	if notified[0].Note != "deploy gate" {
		t.Fatalf("notification note = %q, want %q", notified[0].Note, "deploy gate")
	}
	block := delivery.FormatJobNotificationBlock(notified[0], delivery.NotificationExcerpt{}, delivery.TranscriptReaderAbsent)
	if !strings.Contains(block, "Note: deploy gate") {
		t.Fatalf("block lacks the note:\n%s", block)
	}
}

// TestConditionWatchNote_LiteralEntityTextSurvivesTheBodyCodec proves the
// watch-note lane uses the central "&"-first body encoder and the client's
// single two-entity decode inverts it exactly. A note
// literally containing "&lt;" rides the wire as "&amp;lt;" — unambiguous
// with a literal "<" (which rides as "&lt;"). Decoding "&amp;lt;" once
// restores the literal "&lt;" text, never "<".
func TestConditionWatchNote_LiteralEntityTextSurvivesTheBodyCodec(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	const note = `watch for &lt;tag&gt; &amp; &quot;q&quot;`
	if _, err := jm.configureWatch(watch.Request{Operation: "create", Target: rec.JobID, OutputMatch: "ready", Note: note}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	jm.feedJobOutputWithProvenance(rec.JobID, []byte("server ready\n"), 13, nil)
	if len(notified) != 1 {
		t.Fatalf("match must fire once; got %d: %+v", len(notified), notified)
	}
	block := delivery.FormatJobNotificationBlock(notified[0], delivery.NotificationExcerpt{}, delivery.TranscriptReaderAbsent)
	// The literal "&lt;" must ride double-escaped ("&amp;lt;"): a single decode
	// then restores the literal text instead of collapsing it to "<".
	if !strings.Contains(block, "Note: watch for &amp;lt;tag&amp;gt; &amp;amp; &amp;quot;q&amp;quot;") {
		t.Fatalf("note literal entity text must ride &amp;-first escaped:\n%s", block)
	}
	if strings.Contains(block, "Note: watch for &lt;tag") {
		t.Fatalf("literal &lt; must not ride single-escaped (ambiguous with a literal <):\n%s", block)
	}
}

// TestSessionConditionWatchNote_RidesTheFiredNotification covers the
// session-target rail, whose watch block is rendered by its own branch.
func TestSessionConditionWatchNote_RidesTheFiredNotification(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	installWatchBelowValidation(t, jm, watch.Request{Target: "caller", Events: []string{"communicate"}, Note: "tool audit"})
	onSessionEventKD(jm, events.EventCommunicate, nil)

	if len(notified) != 1 {
		t.Fatalf("event must fire once; got %d: %+v", len(notified), notified)
	}
	if notified[0].Note != "tool audit" {
		t.Fatalf("notification note = %q, want %q", notified[0].Note, "tool audit")
	}
	block := delivery.FormatJobNotificationBlock(notified[0], delivery.NotificationExcerpt{}, delivery.TranscriptReaderAbsent)
	if !strings.Contains(block, "Watch event triggered:") || !strings.Contains(block, "Note: tool audit") {
		t.Fatalf("session watch block lacks the note:\n%s", block)
	}
}

// TestStableReceiverWatchNote_RidesTheDurableFrame covers the stable-receiver
// rail (source="parent" / source="dlg_..."), whose fire is delivered as a watch
// frame rather than a rendered notification body. The note has to travel in the
// frame itself, because the frame is the whole payload the receiver reads.
func TestStableReceiverWatchNote_RidesTheDurableFrame(t *testing.T) {
	fixture := newStableWatchRuntimeBase(t, nil)
	if _, err := jobWatchToolWithContext(context.Background(), fixture.root, map[string]any{
		"operation": "create",
		"source":    "dlg_source",
		"events":    []any{"communicate"},
		"note":      "watching for the handoff",
	}, 4096); err != nil {
		t.Fatalf("create noted stable delegate watch: %v", err)
	}

	onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "handoff"})

	frame := fixture.requireOnePending(t).state.Frame
	if !strings.Contains(frame, "note: watching for the handoff") {
		t.Fatalf("stable-receiver frame lacks the note:\n%s", frame)
	}
}

func newTimerTestJM(t *testing.T) (*jobManager, *agenttest.FakeClock, chan delivery.JobNotification) {
	t.Helper()
	got := make(chan delivery.JobNotification, 64)
	jm, err := newJobManagerNoSync(t.TempDir(), jobtest.OwnerSessionID, func(n delivery.JobNotification) { got <- n })
	if err != nil {
		t.Fatalf("newJobManager: %v", err)
	}
	clk := agenttest.NewFakeClockAt(time.Unix(1_700_000_000, 0))
	jm.clock = clk
	t.Cleanup(func() { jm.close() })
	return jm, clk, got
}

func recvNotification(t *testing.T, got chan delivery.JobNotification) delivery.JobNotification {
	t.Helper()
	select {
	case n := <-got:
		return n
	case <-time.After(5 * time.Second):
		t.Fatal("no notification delivered")
		return delivery.JobNotification{}
	}
}

func TestRepeatTimer_FiresEveryIntervalWithNote(t *testing.T) {
	t.Parallel()
	jm, clk, got := newTimerTestJM(t)
	res, err := jm.configureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", RepeatSeconds: 60, Note: "check the deploy"})
	if err != nil {
		t.Fatal(err)
	}
	clk.BlockUntil(1)
	for i := 1; i <= 3; i++ {
		clk.Advance(60 * time.Second)
		n := recvNotification(t, got)
		if !n.IsWatch() || n.Reason != "repeat" || n.WatchID != res.WatchID || n.Note != "check the deploy" || n.IntervalSeconds != 60 || n.Fires != 1 || n.Terminal {
			t.Fatalf("tick %d = %+v", i, n)
		}
		if proven, completed := jm.observeWatchCount(res.WatchID); !proven || completed {
			t.Fatalf("repeat after tick %d: proven=%t completed=%t, want active", i, proven, completed)
		}
	}
	observed, _ := jm.observeWatchByID(res.WatchID)
	if observed == nil {
		t.Fatalf("repeat timer %s left the live set", res.WatchID)
	}
	if observed.Accounting.Deliveries() != 3 {
		t.Fatalf("deliveries = %d, want 3", observed.Accounting.Deliveries())
	}
}

func TestOneShotTimer_FiresOnceAndEndsWithReasonFired(t *testing.T) {
	t.Parallel()
	jm, clk, got := newTimerTestJM(t)
	res, err := jm.configureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", AfterSeconds: 600, Note: "job_x should be done"})
	if err != nil {
		t.Fatal(err)
	}
	clk.BlockUntil(1)
	clk.Advance(600 * time.Second)
	n := recvNotification(t, got)
	if n.Reason != "after" || !n.Terminal || n.IntervalSeconds != 600 || n.Note != "job_x should be done" {
		t.Fatalf("one-shot notification = %+v", n)
	}
	if managerWatchActive(jm, res.WatchID) {
		t.Fatal("one-shot must end after firing")
	}
	clk.Advance(600 * time.Second)
	select {
	case extra := <-got:
		t.Fatalf("one-shot fired twice: %+v", extra)
	case <-time.After(200 * time.Millisecond):
	}
	recent := jm.recentWatchSummaries()
	found := false
	for _, r := range recent {
		if r.ID == res.WatchID && r.EndReason == "fired" && r.Deliveries == 1 {
			found = true
		}
	}
	if !found {
		t.Fatalf("history lacks a fired row with deliveries 1: %+v", recent)
	}
}

func TestOneShotTimer_ClearBeforeDeadlineLeavesNoTimer(t *testing.T) {
	t.Parallel()
	jm, clk, got := newTimerTestJM(t)
	res, err := jm.configureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", AfterSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	clk.BlockUntil(1)
	if _, err := jm.clearWatchByID(res.WatchID); err != nil {
		t.Fatal(err)
	}
	clk.Advance(120 * time.Second)
	select {
	case n := <-got:
		t.Fatalf("cleared one-shot fired: %+v", n)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestPeriodicTicks_NeverEndTheWatch(t *testing.T) {
	t.Parallel()
	jm, clk, got := newTimerTestJM(t)
	res, err := jm.configureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", RepeatSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	clk.BlockUntil(1)
	for range 55 {
		clk.Advance(60 * time.Second)
		recvNotification(t, got)
	}
	if !managerWatchActive(jm, res.WatchID) {
		t.Fatal("a timer must survive any number of ticks")
	}
}

// TestUnfiredWatchExcuseFollowsConditionFires pins which counter excuses a
// watched job from the undisposed-background-job announcement: "this watch has
// not matched yet". A watch with a progress interval keeps delivering forever,
// so keying the excuse on deliveries would excuse it permanently once it had
// fired.
func TestUnfiredWatchExcuseFollowsConditionFires(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	const jobID = "job_unfired_excuse"
	key := watchKey{VisibleSessionID: jm.sessionID, Target: jobID}
	cfg := &watchConfig{target: jobID}
	jm.mu.Lock()
	jm.watches.Put(key, cfg)
	jm.mu.Unlock()

	if !jm.hasLiveUnfiredWatchOnTarget(jobID) {
		t.Fatal("a watch that has never matched must excuse its target")
	}

	// Fired once, then ticked many times: no longer unfired, so not an excuse.
	jm.mu.Lock()
	cfg.accounting = watchAccounting(60)
	cfg.accounting.Match()
	jm.mu.Unlock()
	if jm.hasLiveUnfiredWatchOnTarget(jobID) {
		t.Fatalf("a watch with %d tick deliveries and one match still excused its target", cfg.accounting.Deliveries())
	}
}

// TestOneShotTimer_FailedTeardownWarnsThroughTheSession pins where a one-shot's
// failed durable teardown is reported. The job manager's warning convention is
// jm.emit, which reaches the session and the hub; stderr reaches neither. The
// fire itself is still delivered — the teardown failure does not swallow it.
func TestOneShotTimer_FailedTeardownWarnsThroughTheSession(t *testing.T) {
	t.Parallel()
	jm, clk, got := newTimerTestJM(t)
	var mu sync.Mutex
	var warnings []events.WarningData
	jm.emit = func(kind events.EventKind, data events.EventData, _ *provenance.Causal) {
		if kind != events.EventWarning {
			return
		}
		w, ok := data.(events.WarningData)
		if !ok {
			return
		}
		mu.Lock()
		warnings = append(warnings, w)
		mu.Unlock()
	}
	res, err := jm.configureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", AfterSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	realAppendEvents := jm.appendEvents
	teardownErr := errors.New("one-shot teardown append failed")
	jm.appendEvents = func(evs []jobstore.Event) error {
		for _, ev := range evs {
			if ev.Kind == jobstore.EventWatchCleared {
				return teardownErr
			}
		}
		return realAppendEvents(evs)
	}

	clk.BlockUntil(1)
	clk.Advance(60 * time.Second)
	if n := recvNotification(t, got); n.Reason != "after" {
		t.Fatalf("one-shot fire = %+v, want the fire delivered despite the failed teardown", n)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(warnings) != 1 {
		t.Fatalf("warnings = %+v, want exactly one", warnings)
	}
	if !strings.Contains(warnings[0].Message, res.WatchID) || !strings.Contains(warnings[0].Message, teardownErr.Error()) {
		t.Fatalf("warning message = %q, want the watch id and the store error", warnings[0].Message)
	}
}

// TestOneShotTimer_FailedTeardownRetriesOnTheNextTick pins the ghost-timer case.
// A one-shot whose durable teardown does not persist stays registered, so its
// ticker must stay armed and retry the end on the next tick; stopping the ticker
// would leave a live watch nothing can ever end. The retry is an end, not a
// second fire — the model hears about the timer exactly once.
func TestOneShotTimer_FailedTeardownRetriesOnTheNextTick(t *testing.T) {
	t.Parallel()
	jm, clk, got := newTimerTestJM(t)
	res, err := jm.configureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", AfterSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	teardownFails := true
	realAppendEvents := jm.appendEvents
	jm.appendEvents = func(evs []jobstore.Event) error {
		mu.Lock()
		fails := teardownFails
		mu.Unlock()
		for _, ev := range evs {
			if fails && ev.Kind == jobstore.EventWatchCleared {
				return errors.New("one-shot teardown append failed")
			}
		}
		return realAppendEvents(evs)
	}

	clk.BlockUntil(1)
	clk.Advance(60 * time.Second)
	if n := recvNotification(t, got); n.Reason != "after" {
		t.Fatalf("one-shot fire = %+v, want the single fire delivered", n)
	}
	if !managerWatchActive(jm, res.WatchID) {
		t.Fatal("a teardown that did not persist still dropped the one-shot from the live set")
	}
	if proven, completed := jm.observeWatchCount(res.WatchID); !proven || !completed {
		t.Fatalf("one-shot awaiting teardown: proven=%t completed=%t, want completed", proven, completed)
	}

	mu.Lock()
	teardownFails = false
	mu.Unlock()
	clk.Advance(60 * time.Second)
	// The retry runs on the tick this Advance just fired, so no further
	// fake time is needed for the watch to leave the live set.
	testwait.Until(t, "the retried one-shot teardown to end the watch", func() bool {
		return !managerWatchActive(jm, res.WatchID)
	})
	select {
	case extra := <-got:
		t.Fatalf("the retry tick delivered a second notification: %+v", extra)
	default:
	}
	recent := jm.recentWatchSummaries()
	found := false
	for _, r := range recent {
		if r.ID == res.WatchID && r.EndReason == "fired" && r.Deliveries == 1 {
			found = true
		}
	}
	if !found {
		t.Fatalf("history lacks a fired row with deliveries 1: %+v", recent)
	}
}

func TestConfigureWatch_TimersCoexistAsSeparateWatches(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	a, err := jm.configureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", RepeatSeconds: 300, Note: "a"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := jm.configureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", RepeatSeconds: 300, Note: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if a.WatchID == b.WatchID || b.ReplacedExisting {
		t.Fatalf("identical timer creates must be two watches: %+v %+v", a, b)
	}
	ev, err := jm.configureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", Events: []string{"assistant.tool"}})
	if err != nil {
		t.Fatal(err)
	}
	live := jm.watchCount()
	if live != 3 || ev.ReplacedExisting {
		t.Fatalf("timers must not collide with a self event watch: live=%d ev=%+v", live, ev)
	}
}

func TestConfigureWatch_TimerCapIsEightPerManager(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	for i := range maxLiveTimers {
		if _, err := jm.configureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", RepeatSeconds: 60}); err != nil {
			t.Fatalf("timer %d: %v", i+1, err)
		}
	}
	_, err := jm.configureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", RepeatSeconds: 60})
	if err == nil || !strings.Contains(err.Error(), "too many timers (8 live); clear one first") {
		t.Fatalf("ninth timer: err = %v", err)
	}
}

func TestConfigureWatch_ConcurrentCreatesAtTheCapAdmitExactlyOne(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	for range maxLiveTimers - 1 {
		if _, err := jm.configureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", RepeatSeconds: 60}); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Go(func() {
			_, errs[i] = jm.configureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", RepeatSeconds: 60})
		})
	}
	wg.Wait()
	failures := 0
	for _, err := range errs {
		if err != nil {
			failures++
		}
	}
	if failures != 1 {
		t.Fatalf("exactly one of two concurrent creates at the cap may succeed; failures=%d errs=%v", failures, errs)
	}
}

func TestConfigureWatch_TimerCreateDoesNotSweepOtherWatches(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	if _, err := jm.configureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", Events: []string{"assistant.tool"}}); err != nil {
		t.Fatal(err)
	}
	res, err := jm.configureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", AfterSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	if res.ReplacedExisting {
		t.Fatal("a timer create must never report replacing the self event watch")
	}
}

// TestConfigureWatch_TimerConfigCarriesItsSlotAndFields pins the one-id rule: a
// timer's key Slot, its config slot and watchID, and the id the caller sees are
// all the same value. It also pins the timer fields the config carries and the
// two config-side key predicates that compare the slot.
func TestConfigureWatch_TimerConfigCarriesItsSlotAndFields(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	repeating, err := jm.configureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", RepeatSeconds: 300, Note: "n"})
	if err != nil {
		t.Fatal(err)
	}
	oneShot, err := jm.configureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", AfterSeconds: 600})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		watchID string
		oneShot bool
		seconds int
		note    string
	}{
		{"repeat_seconds", repeating.WatchID, false, 300, "n"},
		{"after_seconds", oneShot.WatchID, true, 600, ""},
	} {
		// Everything the assertions read is gathered under jm.mu, so the
		// assertions themselves never touch shared state.
		var got struct {
			found              bool
			keySlot            string
			slot               string
			watchID            string
			timer              bool
			oneShot            bool
			timerSeconds       int
			progressIntervalMS int
			note               string
			matchesOwnKey      bool
			matchesSlotlessKey bool
			sendKeyMatches     bool
			slotlessSendKey    bool
		}
		jm.mu.Lock()
		for key, cfg := range jm.watches.All() {
			if cfg.watchID != tc.watchID {
				continue
			}
			slotless := key
			slotless.Slot = ""
			pending := jobstore.WatchSendKey{VisibleSessionID: key.VisibleSessionID, WatchTarget: key.Target}
			got.found = true
			got.keySlot = key.Slot
			got.slot = cfg.slot
			got.watchID = cfg.watchID
			got.timer = cfg.timer
			got.oneShot = cfg.oneShot
			got.timerSeconds = cfg.timerSeconds
			got.progressIntervalMS = cfg.progressIntervalMS
			got.note = cfg.note
			got.matchesOwnKey = watchConfigMatchesWatchKey(cfg, key)
			got.matchesSlotlessKey = watchConfigMatchesWatchKey(cfg, slotless)
			got.sendKeyMatches = watchSendKeyMatchesWatchKey(pending, key)
			got.slotlessSendKey = watchSendKeyMatchesWatchKey(pending, slotless)
		}
		jm.mu.Unlock()
		if !got.found {
			t.Fatalf("%s: no installed watch with id %q", tc.name, tc.watchID)
		}
		if got.keySlot != got.slot || got.slot != got.watchID || got.watchID != tc.watchID {
			t.Errorf("%s: one id expected; key.Slot=%q cfg.slot=%q cfg.watchID=%q result=%q",
				tc.name, got.keySlot, got.slot, got.watchID, tc.watchID)
		}
		if !got.timer {
			t.Errorf("%s: cfg.timer = false", tc.name)
		}
		if got.oneShot != tc.oneShot {
			t.Errorf("%s: cfg.oneShot = %v, want %v", tc.name, got.oneShot, tc.oneShot)
		}
		if got.timerSeconds != tc.seconds {
			t.Errorf("%s: cfg.timerSeconds = %d, want %d", tc.name, got.timerSeconds, tc.seconds)
		}
		if got.progressIntervalMS != tc.seconds*1000 {
			t.Errorf("%s: cfg.progressIntervalMS = %d, want %d", tc.name, got.progressIntervalMS, tc.seconds*1000)
		}
		if got.note != tc.note {
			t.Errorf("%s: cfg.note = %q, want %q", tc.name, got.note, tc.note)
		}
		if !got.matchesOwnKey {
			t.Errorf("%s: a timer config must match its own key", tc.name)
		}
		if got.matchesSlotlessKey {
			t.Errorf("%s: a timer config must not match the same key without its slot", tc.name)
		}
		if got.sendKeyMatches {
			t.Errorf("%s: a durable send key must never match a slotted key", tc.name)
		}
		if !got.slotlessSendKey {
			t.Errorf("%s: the same send key must still match the slot-less key", tc.name)
		}
	}
}

// watchIDMintFunc is the generator call a timer create allocates its id from.
const watchIDMintFunc = "NewWatchID"

// watchCreateValidators are the checks a create must pass before it is entitled
// to an id. validateWatchRequest runs them; configureWatchWithHooks must call
// it before the mint.
var watchCreateValidators = []string{"validateWatchTarget", "ValidateEvents", "ValidateTrigger"}

const (
	watchCreateOrchestrator   = "configureWatchWithHooks"
	watchCreateValidationStep = "validateWatchRequest"
)

// watchConfigFuncCalls parses watch_config.go and returns, for the named
// function, the position of every call it makes keyed by callee (first call
// wins) plus the positions of the calls to mintFunc.
func watchConfigFuncCalls(t *testing.T, fset *token.FileSet, file *ast.File, name, mintFunc string) (first map[string]token.Pos, mints []token.Pos) {
	t.Helper()
	var body *ast.FuncDecl
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == name {
			body = fn
		}
	}
	if body == nil {
		t.Fatalf("%s is gone from watch_config.go: this guard now checks nothing", name)
	}
	first = map[string]token.Pos{}
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		callee := calleeName(call.Fun)
		if callee == mintFunc {
			mints = append(mints, call.Pos())
		}
		if _, seen := first[callee]; !seen {
			first[callee] = call.Pos()
		}
		return true
	})
	return first, mints
}

// TestConfigureWatch_TimerIDIsMintedAfterValidation is a source scan, not a
// behavior test, because a burned watch id leaves nothing to observe: the ids
// are random UUIDv7 values from a stateless generator, so a create that mints
// one and is then rejected moves no counter and opens no gap that a later
// create's id would show. What CAN be checked is where the mint sits in
// configureWatchWithHooks — after the validation step that runs every check
// able to reject a create, so no rejected path reaches it, and the one id still
// threads into both the key and the config.
func TestConfigureWatch_TimerIDIsMintedAfterValidation(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "watch_config.go", nil, 0)
	if err != nil {
		t.Fatalf("parse watch_config.go: %v", err)
	}
	calls, mints := watchConfigFuncCalls(t, fset, file, watchCreateOrchestrator, watchIDMintFunc)
	if len(mints) != 1 {
		t.Fatalf("%s calls %s %d times, want exactly one mint for the timer slot", watchCreateOrchestrator, watchIDMintFunc, len(mints))
	}
	stepPos, ok := calls[watchCreateValidationStep]
	if !ok {
		t.Fatalf("%s no longer calls %s: this guard now checks nothing", watchCreateOrchestrator, watchCreateValidationStep)
	}
	if mints[0] < stepPos {
		t.Errorf("%s is minted at %s, before %s at %s: a create rejected by a check burns an id",
			watchIDMintFunc, fset.Position(mints[0]), watchCreateValidationStep, fset.Position(stepPos))
	}
	stepCalls, stepMints := watchConfigFuncCalls(t, fset, file, watchCreateValidationStep, watchIDMintFunc)
	if len(stepMints) != 0 {
		t.Errorf("%s mints an id: only %s may, after validation", watchCreateValidationStep, watchCreateOrchestrator)
	}
	for _, validator := range watchCreateValidators {
		if _, ok := stepCalls[validator]; !ok {
			t.Fatalf("%s no longer calls %s: this guard now checks nothing", watchCreateValidationStep, validator)
		}
	}
}

// calleeName is the bare function name of a call: f(...) and x.f(...) both
// report "f".
func calleeName(fun ast.Expr) string {
	switch node := fun.(type) {
	case *ast.Ident:
		return node.Name
	case *ast.SelectorExpr:
		return node.Sel.Name
	}
	return ""
}

// TestWatchConfigSnapshot_CarriesTimerModeAndNote pins the durable config
// snapshot inspect and history read back: the derived interval alone cannot say
// whether the timer fires once or repeats, or what it was for.
func TestWatchConfigSnapshot_CarriesTimerModeAndNote(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	for _, tc := range []struct {
		name          string
		args          watch.Request
		afterSeconds  int
		repeatSeconds int
		note          string
	}{
		{"one_shot", watch.Request{Operation: "create", Source: "self", Target: "caller", AfterSeconds: 600, Note: "wake me"}, 600, 0, "wake me"},
		{"repeating", watch.Request{Operation: "create", Source: "self", Target: "caller", RepeatSeconds: 300}, 0, 300, ""},
	} {
		res, err := jm.configureWatch(tc.args)
		if err != nil {
			t.Fatalf("%s: configure: %v", tc.name, err)
		}
		jm.mu.Lock()
		var snapshot *jobstore.WatchConfigSnapshot
		for cfg := range jm.watches.Values() {
			if cfg.watchID == res.WatchID {
				snapshot = watchConfigSnapshot(cfg)
			}
		}
		jm.mu.Unlock()
		if snapshot == nil {
			t.Fatalf("%s: no installed watch with id %q", tc.name, res.WatchID)
		}
		if snapshot.AfterSeconds != tc.afterSeconds || snapshot.RepeatSeconds != tc.repeatSeconds || snapshot.Note != tc.note {
			t.Errorf("%s: snapshot after_seconds=%d repeat_seconds=%d note=%q, want %d/%d/%q",
				tc.name, snapshot.AfterSeconds, snapshot.RepeatSeconds, snapshot.Note, tc.afterSeconds, tc.repeatSeconds, tc.note)
		}
	}
}

type waitStartedClock struct {
	clockpkg.Clock
	started chan<- struct{}
}

func (c waitStartedClock) NewTimer(d time.Duration) clockpkg.Timer {
	c.started <- struct{}{}
	return c.Clock.NewTimer(d)
}

// TestCovWaitForJobDone covers waitForJobDone.
// It synchronizes on timer creation to prove the wait begins before completion.
func TestCovWaitForJobDone(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// Job not in running — returns true immediately (already done).
	if !jm.waitForJobDone(context.Background(), "job_nonexistent", time.Second) {
		t.Fatal("non-existent job should return true (already done)")
	}

	// Create a running job and start the wait while it is still running.
	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	jobID := rec.JobID
	started := make(chan struct{}, 1)
	jm.clock = waitStartedClock{Clock: jm.clock, started: started}
	result := make(chan bool, 1)
	go func() {
		result <- jm.waitForJobDone(context.Background(), jobID, 5*time.Second)
	}()
	<-started
	select {
	case got := <-result:
		t.Fatalf("wait returned %v before job completion", got)
	default:
	}

	code := 0
	if err := jm.finalize(jobID, jobstore.StatusCompleted, "done", &code); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	if got := <-result; !got {
		t.Fatal("wait should return true when the running job completes")
	}
}
