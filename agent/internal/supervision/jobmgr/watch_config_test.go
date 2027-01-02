package jobmgr

import (
	"bytes"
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
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/jobtest"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	tooldefs "primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// --- moved from job_watch_test.go ---

const waitSignalLabel = "sentinel-waitsignal-7f3a"

// waitSignalDeadlineHelperEnv marks the re-exec'd child of
// TestWaitForTestSignalReportsBeforeTheBinaryDeadline, so the parent never
// re-enters the guard and the child never recurses.
const waitSignalDeadlineHelperEnv = "EVENER_WAIT_SIGNAL_DEADLINE_HELPER"

// installWatchBelowValidation installs a watch directly into jm.watches the way
// configureWatch does AFTER newWatchConfig succeeds, but WITHOUT the validation
// layer (target/send checks and the feedback-loop guard). It exists so tests can
// exercise the live firing+delivery path (onSessionEvent -> recordWatchSendsAnd
// Kick) for caller-self watch shapes that the create-path guard now rejects.
// newWatchConfig itself runs no loop guard, so this install is legal below
// validation. The install sequence mirrors configureWatch: build cfg, lock,
// initProgressStop, assign, unlock, startProgressTimer (the timer no-ops for
// events-only configs where progressIntervalMS == 0).
func installWatchBelowValidation(t *testing.T, jm *Manager, a watch.Request) {
	t.Helper()
	if a.Send != nil {
		a.Send.To = strings.TrimSpace(a.Send.To)
	}
	cfg, err := newWatchConfig(a, jm.Now(), "")
	if err != nil {
		t.Fatalf("newWatchConfig(%+v): %v", a, err)
	}
	sendTo := ""
	if a.Send != nil {
		sendTo = a.Send.To
	}
	key := watchKey{VisibleSessionID: jm.SessionID(), Target: a.Target, SendTo: sendTo}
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

func loadWatchSendRecord(t *testing.T, jm *Manager) jobstore.WatchSendRecord {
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

// installCallerSendWatchWithCurrentFrame installs a caller-send watch, drives it
// to updateSeq 2 (one busy fire creates pending @1, a second coalesces to @2),
// then stamps a deterministic Frame on the single pending entry so render-by-key
// assertions can match exact frame text. Returns the cfg, the pending key, and
// the pending entry's DeliveryID.
func installCallerSendWatchWithCurrentFrame(t *testing.T, jm *Manager, frame string) (*watchConfig, jobstore.WatchSendKey, string) {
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

// terminalShellWithOutput creates a shell job, writes output to it, finalizes it
// completed, and returns the (now store-only) job_id. After finalize the job has
// been removed from jm.runs, so a watch attached afterward must resolve its
// terminal status from the store and scan retained output via readOutput.
func terminalShellWithOutput(t *testing.T, jm *Manager, output string) string {
	t.Helper()
	rec, err := createTestShell(jm, createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	if output != "" {
		if _, err := jm.AppendJobOutput(rec.JobID, runningJobByID(t, jm, rec.JobID).Output, []byte(output)); err != nil {
			t.Fatalf("append output: %v", err)
		}
	}
	code := 0
	if err := jm.Finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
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
func onlyWatchConfigForTest(t *testing.T, jm *Manager) *watchConfig {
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
	_, err := jm.ConfigureWatch(watch.Request{Target: "caller"})
	if err == nil {
		t.Fatal("a watch with no condition and clear=false must error")
	}
}

func TestConfigureWatchRejectsNegativeProgressInterval(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	_, err := jm.ConfigureWatch(watch.Request{Target: "caller", ProgressIntervalMS: -1})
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
	t.Cleanup(func() { _ = jm.Close() })
	res, err := jm.ConfigureWatch(watch.Request{Target: "caller", ProgressIntervalMS: 10})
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
	_, err := jm.ConfigureWatch(watch.Request{Target: "job_does_not_exist", OutputMatch: "ready"})
	if err == nil {
		t.Fatal("an unknown concrete job target must error (target_not_found)")
	}
}

func TestConfigureWatchRejectsForwardedNestedTarget(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	startedAt := jm.Now()
	if err := jm.appendEvent(jobstore.Event{
		Kind:             jobstore.EventJobStarted,
		TS:               startedAt,
		JobID:            "job_nested",
		Type:             jobstore.JobShell,
		Status:           jobstore.StatusRunning,
		OwnerSessionID:   "CHILD",
		VisibleToSession: jm.SessionID(),
		ParentJobID:      "job_parent_shell",
		StartedAt:        &startedAt,
	}); err != nil {
		t.Fatalf("append nested start: %v", err)
	}

	_, err := jm.ConfigureWatch(watch.Request{Target: "job_nested", OutputMatch: "ready"})
	if err == nil || !strings.Contains(err.Error(), "target_not_watchable") {
		t.Fatalf("error = %v, want target_not_watchable", err)
	}
	if jm.WatchCount() != 0 {
		t.Fatalf("watch count = %d, want 0", jm.WatchCount())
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
	startedAt := jm.Now()
	if err := jm.appendEvent(jobstore.Event{
		Kind:             jobstore.EventJobStarted,
		TS:               startedAt,
		JobID:            "job_nested",
		Type:             jobstore.JobShell,
		Status:           jobstore.StatusRunning,
		OwnerSessionID:   "CHILD",
		VisibleToSession: jm.SessionID(),
		ParentJobID:      "job_parent_shell",
		StartedAt:        &startedAt,
	}); err != nil {
		t.Fatalf("append nested start: %v", err)
	}
	endedAt := jm.Now()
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
	res, err := jm.ConfigureWatch(watch.Request{Target: "job_nested", OutputMatch: "ready"})
	if err == nil {
		t.Fatalf("nested-owned terminal output_match must error, got result %+v", res)
	}
	if res.TerminalCatchup || res.Fired {
		t.Fatalf("nested-owned terminal target must not catch-up: %+v", res)
	}
	if len(notified) != 0 {
		t.Fatalf("nested-owned terminal target must enqueue nothing; got %+v", notified)
	}

	progRes, progErr := jm.ConfigureWatch(watch.Request{Target: "job_nested", ProgressIntervalMS: 5000})
	if progErr == nil || !strings.HasPrefix(progErr.Error(), "target_terminal:") {
		t.Fatalf("nested-owned terminal progress watch = (%+v, %v), want target_terminal", progRes, progErr)
	}
	if progRes.TerminalCatchup || progRes.Fired || jm.WatchCount() != 0 {
		t.Fatalf("nested-owned terminal progress watch must not catch-up or install watch: %+v", progRes)
	}
	if len(notified) != 0 {
		t.Fatalf("nested-owned terminal progress watch must enqueue nothing; got %+v", notified)
	}
}

func TestConfigureWatchSendToMissingDelegateFailsTargetNotFound(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	_, err := jm.ConfigureWatch(watch.Request{
		Target: "caller",
		Events: []string{"job.notification"},
		Send:   &watch.Send{To: "dlg_missing_delegate"},
	})

	if err == nil || !strings.Contains(err.Error(), "target_not_found") {
		t.Fatalf("error = %v, want target_not_found", err)
	}
	if jm.WatchCount() != 0 {
		t.Fatalf("watch count = %d, want 0", jm.WatchCount())
	}
}

func TestConfigureWatchRejectsUnknownEventKinds(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	_, err := jm.ConfigureWatch(watch.Request{Target: "caller", Events: []string{"assistant.mesage"}})

	if err == nil || !strings.Contains(err.Error(), "unknown event kind") {
		t.Fatalf("error = %v, want unknown event kind", err)
	}
	if jm.WatchCount() != 0 {
		t.Fatalf("watch count = %d, want 0", jm.WatchCount())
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
	rec, err := createTestShell(jm, createShellOpts{Command: "oversized-args"})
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
			if _, err := jm.ConfigureWatch(tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
	if jm.WatchCount() != 0 {
		t.Fatalf("watch count = %d, want 0 after every oversized argument was refused", jm.WatchCount())
	}

	// The bound counts runes, like every other "...Chars" bound here, so a
	// multibyte condition longer in bytes than the bound but shorter in runes is
	// legal and must be accepted.
	multibyte := strings.Repeat("é", watch.MaxConditionChars-1)
	if len(multibyte) <= watch.MaxConditionChars {
		t.Fatalf("test setup: multibyte condition is %d bytes, want more than %d", len(multibyte), watch.MaxConditionChars)
	}
	if _, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: multibyte}); err != nil {
		t.Fatalf("a %d-rune output_match inside the bound was refused: %v", watch.MaxConditionChars-1, err)
	}
	if jm.WatchCount() != 1 {
		t.Fatalf("watch count = %d, want the multibyte condition to arm one watch", jm.WatchCount())
	}

	// The rendered bound is exact: the decoration around the name and status is
	// inside it, and it is measured with the same function that renders the wire
	// label, so the two cannot drift apart.
	const decoration = len("tool_name=, status=ok")
	fits := &watch.EventFilter{ToolName: strings.Repeat("x", watch.MaxConditionChars-decoration), Status: "ok"}
	if rendered := len([]rune(watch.EventFilterSummary(fits))); rendered != watch.MaxConditionChars {
		t.Fatalf("test setup: rendered filter is %d runes, want exactly %d", rendered, watch.MaxConditionChars)
	}
	if _, err := jm.ConfigureWatch(watch.Request{Target: "caller", Events: []string{"assistant.tool"}, EventFilter: fits}); err != nil {
		t.Fatalf("a filter rendering to exactly %d runes was refused: %v", watch.MaxConditionChars, err)
	}
	over := &watch.EventFilter{ToolName: strings.Repeat("x", watch.MaxConditionChars-decoration+1), Status: "ok"}
	if _, err := jm.ConfigureWatch(watch.Request{Target: "caller", Events: []string{"assistant.tool"}, EventFilter: over}); err == nil || !strings.Contains(err.Error(), "event_filter must render to at most") {
		t.Fatalf("one rune past the rendered bound: error = %v, want event_filter must render to at most", err)
	}
	if jm.WatchCount() != 2 {
		t.Fatalf("watch count = %d, want 2: the filter on the bound armed, the one past it did not", jm.WatchCount())
	}
}

// Duplicate event names collapse. Matching is by kind, so a repeated name adds
// nothing but payload to every projection of the watch.
func TestConfigureWatchCollapsesDuplicateEventNames(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	res, err := jm.ConfigureWatch(watch.Request{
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
	rows := jm.VisibleWatchConfigSnapshots(jm.SessionID())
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

	_, err := jm.ConfigureWatch(watch.Request{Target: "caller", Events: []string{"assistant.message"}})

	if err == nil || !strings.Contains(err.Error(), "assistant.message is not watchable") {
		t.Fatalf("error = %v, want assistant.message guidance", err)
	}
	if !strings.Contains(err.Error(), "use communicate") {
		t.Fatalf("error = %v, want communicate guidance", err)
	}
	if jm.WatchCount() != 0 {
		t.Fatalf("watch count = %d, want 0", jm.WatchCount())
	}
}

func TestConfigureWatchRejectsImpossibleConcreteJobEventWatches(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, err := createTestShell(jm, createShellOpts{Command: "watched"})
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
			_, err := jm.ConfigureWatch(watch.Request{Operation: "create", Source: rec.JobID, Target: rec.JobID, Events: tc.events, EventFilter: tc.filter})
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

			_, err := jm.ConfigureWatch(watch.Request{Target: tc.target})

			if err == nil || !strings.Contains(err.Error(), "target_not_found") {
				t.Fatalf("error = %v, want target_not_found", err)
			}
			if jm.WatchCount() != 0 {
				t.Fatalf("watch count = %d, want 0", jm.WatchCount())
			}
		})
	}
}

func TestConfigureWatchRejectsOutputMatchOnSessionTargets(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	for _, target := range []string{"caller", "*"} {
		t.Run(target, func(t *testing.T) {
			_, err := jm.ConfigureWatch(watch.Request{Target: target, OutputMatch: "ready"})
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

	_, err := jm.ConfigureWatch(watch.Request{Target: "caller", OutputMatch: "APPROVAL_REQUEST", Events: []string{"communicate"}})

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
	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})

	_, err := jm.ConfigureWatch(watch.Request{
		Target:      rec.JobID,
		OutputMatch: "ready",
		Send:        &watch.Send{To: "main"},
	})

	if err == nil || !strings.Contains(err.Error(), "target_not_found") {
		t.Fatalf("error = %v, want target_not_found", err)
	}
	if jm.WatchCount() != 0 {
		t.Fatalf("watch count = %d, want 0", jm.WatchCount())
	}
}

func TestJobWatchSendToKnownShellJobFailsJobIDGuidance(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	watched, _ := createTestShell(jm, createShellOpts{Command: "watched"})
	observer, _ := createTestShell(jm, createShellOpts{Command: "observer"})

	_, err := jm.ConfigureWatch(watch.Request{
		Target:      watched.JobID,
		OutputMatch: "ready",
		Send:        &watch.Send{To: observer.JobID},
	})

	if err == nil || !strings.Contains(err.Error(), "job_id is a job/turn handle") {
		t.Fatalf("error = %v, want job_id guidance", err)
	}
	if jm.WatchCount() != 0 {
		t.Fatalf("watch count = %d, want 0", jm.WatchCount())
	}
}

func TestJobWatchSendToWatchedFailsV1TargetValidation(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	watched, _ := createTestShell(jm, createShellOpts{Command: "watched"})

	_, err := jm.ConfigureWatch(watch.Request{
		Target:      watched.JobID,
		OutputMatch: "ready",
		Send:        &watch.Send{To: "watched"},
	})

	if err == nil || !strings.Contains(err.Error(), "watched is not a v1 delivery target") {
		t.Fatalf("error = %v, want watched alias rejection", err)
	}
	if jm.WatchCount() != 0 {
		t.Fatalf("watch count = %d, want 0", jm.WatchCount())
	}
}

func TestConfigureWatchRejectsTerminalizingConcreteJob(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})

	jm.mu.Lock()
	run := jm.runs.Get(rec.JobID)
	run.Finalize = &job.FinalizeAttempt{Done: make(chan struct{})}
	jm.mu.Unlock()

	_, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"})
	if err == nil {
		t.Fatal("a terminalizing concrete job must not accept new watches")
	}
	if !strings.Contains(err.Error(), "target_terminal") {
		t.Fatalf("error = %v, want target_terminal", err)
	}
	if jm.WatchCount() != 0 {
		t.Fatalf("terminalizing job watch was registered; count = %d", jm.WatchCount())
	}
}

func TestJobWatchRejectsConcreteJobWithoutRunningRuntime(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})

	jm.mu.Lock()
	jm.runs.Remove(rec.JobID)
	jm.mu.Unlock()

	_, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"})
	if err == nil {
		t.Fatal("a concrete job without a running runtime must not accept new watches")
	}
	if !strings.Contains(err.Error(), "target_not_found") {
		t.Fatalf("error = %v, want target_not_found", err)
	}
	if jm.WatchCount() != 0 {
		t.Fatalf("inert concrete job watch was registered; count = %d", jm.WatchCount())
	}
}

func TestConfigureWatchIdempotentAndReplace(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	first, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"})
	if err != nil {
		t.Fatalf("configure: %v", err)
	}
	if first.ReplacedExisting {
		t.Error("first watch must not report replaced_existing")
	}

	same, _ := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"})
	if same.ReplacedExisting {
		t.Error("identical re-config must be idempotent, not a replacement")
	}

	diff, _ := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "blocked"})
	if !diff.ReplacedExisting {
		t.Error("changed config on the same key must report replaced_existing")
	}
}

func TestClearWatchRemovesIt(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	res, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"})
	if err != nil {
		t.Fatalf("configure: %v", err)
	}
	if _, err := jm.ClearWatchByID(res.WatchID); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if jm.WatchCount() != 0 {
		t.Errorf("clear must remove the watch; count = %d", jm.WatchCount())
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
			_, err := jm.ConfigureWatch(tc.args)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
			if jm.WatchCount() != 0 {
				t.Fatalf("watch count = %d, want 0", jm.WatchCount())
			}
		})
	}
}

func TestConfigureWatchRejectsSessionEventWatchWithProgress(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	_, err := jm.ConfigureWatch(watch.Request{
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

	_, err := jm.ConfigureWatch(watch.Request{
		Target: "caller",
		Events: []string{"communicate", "job.notification"},
		Every:  2,
	})
	if err == nil || !strings.Contains(err.Error(), "every requires events naming exactly one kind") {
		t.Fatalf("error = %v, want every requires events naming exactly one kind", err)
	}
	if jm.WatchCount() != 0 {
		t.Fatalf("watch count = %d, want 0", jm.WatchCount())
	}

	// every>1 with zero events should also fail (no event to throttle).
	_, err = jm.ConfigureWatch(watch.Request{Target: "caller", Every: 2})
	if err == nil || !strings.Contains(err.Error(), "every with no events has nothing to fire on") {
		t.Fatalf("bare every with no events: error = %v, want every with no events has nothing to fire on", err)
	}

	// every:1 reads as unset, so bare every:1 is a watch with no condition.
	_, err = jm.ConfigureWatch(watch.Request{Target: "caller", Every: 1})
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
		_, err := jm.ConfigureWatch(watch.Request{Target: "caller", Events: events, Every: -3})
		if err == nil || !strings.Contains(err.Error(), "every must be a positive count") {
			t.Fatalf("events %v with every:-3: error = %v, want every must be a positive count", events, err)
		}
		if jm.WatchCount() != 0 {
			t.Fatalf("events %v: watch count = %d, want 0 after a negative every was refused", events, jm.WatchCount())
		}
	}
}

// every:1 is the semantic default (fire on each occurrence), so it must read as
// unset rather than trip the single-kind requirement — models legitimately send
// every:1 alongside multiple event kinds.
func TestConfigureWatchEveryOneReadsAsUnset(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, err := createTestShell(jm, createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, jm, rec.JobID) })
	res, err := jm.ConfigureWatch(watch.Request{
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

	observed, _ := jm.ObserveWatchByID(res.WatchID)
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
	rec, err := createTestShell(jm, createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, jm, rec.JobID) })
	_, err = jm.ConfigureWatch(watch.Request{
		Target: rec.JobID,
		Events: []string{"*"},
		Every:  1,
		Send:   &watch.Send{To: watch.Caller},
	})
	if err != nil {
		t.Fatalf("every:1 with wildcard events must be accepted as the default gate: %v", err)
	}
	if jm.WatchCount() != 1 {
		t.Fatalf("watch count = %d, want 1", jm.WatchCount())
	}
}

func TestConfigureWatchRejectsEveryWithWildcardEvent(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	_, err := jm.ConfigureWatch(watch.Request{
		Target: "caller",
		Events: []string{"*"},
		Every:  3,
	})
	if err == nil || !strings.Contains(err.Error(), "concrete event kind") {
		t.Fatalf("error = %v, want rejection naming concrete event kind requirement", err)
	}
	if jm.WatchCount() != 0 {
		t.Fatalf("watch count = %d, want 0", jm.WatchCount())
	}
}

func TestJobManagerCloseDurablyClearsActiveWatches(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	res, err := jm.ConfigureWatch(watch.Request{Target: "caller", ProgressIntervalMS: watch.MinProgressIntervalMS})
	if err != nil {
		t.Fatalf("configure: %v", err)
	}

	if err := jm.CloseRuntimeState(context.Background()); err != nil {
		t.Fatalf("close runtime state: %v", err)
	}
	t.Cleanup(func() { _ = jm.CloseStoreOnly() })

	watches, err := jm.Store().LoadWatches()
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
	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	watchRes, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"})
	if err != nil {
		t.Fatalf("install watch: %v", err)
	}
	code := 0
	jm.Finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code)

	// The concrete watch auto-removed on terminal: clearing its watch_id
	// repeatedly must be an idempotent no-op success, not
	// target_terminal.
	res, err := jm.ClearWatchByID(watchRes.WatchID)
	if err != nil {
		t.Fatalf("clear on terminal target: %v", err)
	}
	if res.Watching {
		t.Fatalf("clear result Watching = true, want false")
	}
	res2, err := jm.ClearWatchByID(watchRes.WatchID)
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
	rec, _ := createTestShell(jm, createShellOpts{Command: "sleep 30"})
	t.Cleanup(func() { finishRunningTestJob(t, jm, rec.JobID) })

	if _, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"}); err != nil {
		t.Fatalf("install: %v", err)
	}
	active := jm.LiveWatchSummaries()
	if len(active) != 1 || active[0].ID == "" {
		t.Fatalf("active watch must carry a non-empty id, got %+v", active)
	}
	firstID := active[0].ID

	if _, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"}); err != nil {
		t.Fatalf("idempotent reconfigure: %v", err)
	}
	if again := jm.LiveWatchSummaries(); again[0].ID != firstID {
		t.Fatalf("idempotent re-configure changed id: %s -> %s", firstID, again[0].ID)
	}

	if _, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "done"}); err != nil {
		t.Fatalf("replace: %v", err)
	}
	if active = jm.LiveWatchSummaries(); active[0].ID == firstID {
		t.Fatalf("replacement must assign a new id, still %s", firstID)
	}
	hist := jm.RecentWatchSummaries()
	if len(hist) != 1 || hist[0].ID != firstID || hist[0].EndReason != "replaced" {
		t.Fatalf("recent_watches = %+v, want one replaced entry with id %s", hist, firstID)
	}
	watches, err := jm.Store().LoadWatches()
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
	rec, _ := createTestShell(jm, createShellOpts{Command: "sleep 30"})
	t.Cleanup(func() { finishRunningTestJob(t, jm, rec.JobID) })

	args := watch.Request{
		Target:      rec.JobID,
		OutputMatch: "ready",
		Send:        &watch.Send{To: watch.Caller},
	}
	res, err := jm.ConfigureWatch(args)
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	firstID := res.WatchID

	key := watchKey{VisibleSessionID: jm.SessionID(), Target: rec.JobID, SendTo: watch.Caller}
	jm.mu.Lock()
	existing := jm.watches.Get(key)
	if existing == nil {
		jm.mu.Unlock()
		t.Fatal("installed watch not found")
	}
	pendingKey := jobstore.WatchSendKey{
		VisibleSessionID:        jm.SessionID(),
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

	again, err := jm.ConfigureWatch(args)
	if err != nil {
		t.Fatalf("idempotent reconfigure: %v", err)
	}
	if again.WatchID != firstID {
		t.Fatalf("idempotent reconfigure changed watch id: %s -> %s", firstID, again.WatchID)
	}
	watches, err := jm.Store().LoadWatches()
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
	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	res, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"})
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	code := 0
	if err := jm.Finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	if jm.WatchCount() != 0 {
		t.Fatalf("watch should auto-remove on terminal, count=%d", jm.WatchCount())
	}
	hist := jm.RecentWatchSummaries()
	if len(hist) != 1 || hist[0].EndReason != "auto_removed_terminal" || hist[0].Source != rec.JobID {
		t.Fatalf("recent_watches = %+v, want one auto_removed_terminal entry", hist)
	}
	watches, err := jm.Store().LoadWatches()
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
	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	res, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"})
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	key := watchKey{VisibleSessionID: jm.SessionID(), Target: rec.JobID}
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
	if err := jm.Finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code); !errors.Is(err, appendErr) {
		t.Fatalf("finalize error = %v, want append failure", err)
	}
	jm.mu.Lock()
	currentCfg := jm.watches.Get(key)
	jm.mu.Unlock()
	stillReachable := currentCfg == cfg
	if !stillReachable {
		t.Fatal("watch config was detached before clear event became durable")
	}
	if jm.WatchCount() != 1 {
		t.Fatalf("watch count after failed clear append = %d, want 1", jm.WatchCount())
	}
	watches, err := jm.Store().LoadWatches()
	if err != nil {
		t.Fatalf("LoadWatches: %v", err)
	}
	if w := watches[res.WatchID]; w == nil || !w.Active {
		t.Fatalf("durable watch %s = %+v, want still active after failed clear append", res.WatchID, w)
	}
	if hist := jm.RecentWatchSummaries(); len(hist) != 0 {
		t.Fatalf("recent_watches after failed clear append = %+v, want empty", hist)
	}

	jm.appendEvents = realAppendEvents
	if err := jm.Finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("retry finalize: %v", err)
	}
	if jm.WatchCount() != 0 {
		t.Fatalf("watch count after retry = %d, want 0", jm.WatchCount())
	}
}

func TestKeptSyncTerminalWatchAppendFailureKeepsRetryState(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.enqueue = func(delivery.JobNotification) {}
	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	if _, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"}); err != nil {
		t.Fatalf("install: %v", err)
	}
	jm.mu.Lock()
	run := jm.runs.Get(rec.JobID)
	key := watchKey{VisibleSessionID: jm.SessionID(), Target: rec.JobID}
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
	if err := jm.FinalizeKeptSync(run, jobstore.StatusCompleted, "exit_zero", &code); !errors.Is(err, appendErr) {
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
	if err := jm.FinalizeKeptSync(run, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("retry finalizeKeptSync: %v", err)
	}
	if finishedAppends != 1 {
		t.Fatalf("job_finished appends = %d, want one durable terminal across retry", finishedAppends)
	}
	remaining, _, _ := jm.RecordForRead(rec.JobID)
	running := remaining != nil
	watching := jm.WatchCount() != 0
	if running || watching {
		t.Fatalf("retry left running=%v watching=%v, want both removed", running, watching)
	}
}

func TestKeptSyncRetryDoesNotArmOwnerNotification(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }
	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	if _, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"}); err != nil {
		t.Fatalf("install: %v", err)
	}
	run, _, _ := jm.RecordForRead(rec.JobID)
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
	jm.KeptSyncFinalization(run, jobstore.StatusCompleted, "exit_zero", &code).UntilDurable(jm.Clock())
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
	remaining, _, _ := jm.RecordForRead(rec.JobID)
	if remaining != nil {
		t.Fatal("kept-sync retry left job running")
	}
}

func TestKeptSyncTerminalWatchAppendFailureDefersNotification(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }
	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	if _, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"}); err != nil {
		t.Fatalf("install: %v", err)
	}
	run, _, _ := jm.RecordForRead(rec.JobID)
	if run == nil {
		t.Fatal("running job missing")
	}
	// Non-matching output: the watch ends without ever having fired, so the one
	// notification at stake is the teardown frame the durable clear gates.
	if _, err := jm.AppendJobOutput(rec.JobID, run.Output, []byte("still working")); err != nil {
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
	if err := jm.FinalizeKeptSync(run, jobstore.StatusCompleted, "exit_zero", &code); !errors.Is(err, appendErr) {
		t.Fatalf("finalizeKeptSync error = %v, want append failure", err)
	}
	if len(notified) != 0 {
		t.Fatalf("failed durable clear emitted notifications: %+v", notified)
	}

	jm.appendEvents = realAppendEvents
	if err := jm.FinalizeKeptSync(run, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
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
	rec, _ := createTestShell(jm, createShellOpts{Command: "sleep 30"})
	t.Cleanup(func() { finishRunningTestJob(t, jm, rec.JobID) })
	res, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"})
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	if _, err := jm.ClearWatchByID(res.WatchID); err != nil {
		t.Fatalf("clear: %v", err)
	}
	hist := jm.RecentWatchSummaries()
	if len(hist) != 1 || hist[0].EndReason != "cleared" {
		t.Fatalf("recent_watches = %+v, want one cleared entry", hist)
	}
}

func TestWatchHistoryCountsTerminalFlushDeliveries(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.enqueue = func(delivery.JobNotification) {}
	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	if _, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"}); err != nil {
		t.Fatalf("install: %v", err)
	}
	// An unterminated final line matches as its bytes arrive — the byte-window
	// scanner never waits for a terminator — and that fire must be counted in
	// recent_watches after the job goes terminal.
	run, _, _ := jm.RecordForRead(rec.JobID)
	if _, err := jm.AppendJobOutput(rec.JobID, run.Output, []byte("server ready")); err != nil {
		t.Fatalf("append: %v", err)
	}
	code := 0
	jm.Finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code)

	hist := jm.RecentWatchSummaries()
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

			_, outputMatchErr := jm.ConfigureWatch(watch.Request{Target: "caller", OutputMatch: "APPROVAL_REQUEST", Events: []string{"communicate"}, ResultTool: tc.resultTool})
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
	_, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "("})
	if err == nil || !strings.HasPrefix(err.Error(), "invalid_request:") {
		t.Fatalf("error = %v, want an invalid_request error", err)
	}
	if count := jm.WatchCount(); count != 0 {
		t.Fatalf("refused install left %d watches", count)
	}
}

// A job running in this manager is a watchable target until its runtime marks
// it terminal or finalizing; each state is refused as target_terminal, and
// only a terminal job is eligible for catch-up.
func TestWatchTargetStateOfARunningJob(t *testing.T) {
	jm := newOutputWatchManager(t)
	rec, err := createTestShell(jm, createShellOpts{Command: "watch target fixture"})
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
	if err := jm.CloseStoreOnly(); err != nil {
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

// configureWatch rejects an empty target before any normalization.
func TestS1Cov_configureWatch_EmptyTarget(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	if res, err := jm.ConfigureWatch(watch.Request{Target: ""}); err == nil || res.Watching || jm.WatchCount() != 0 {
		t.Fatalf("configure empty target = (%+v, %v), live watches = %d", res, err, jm.WatchCount())
	}
}

func TestS1Cov_validateWatchTarget_CorruptLog(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	now := jm.Now()
	if err := jm.appendEvent(jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: now, JobID: "job_seed",
		Type: jobstore.JobShell, OwnerSessionID: jm.SessionID(), StartedAt: &now,
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	s1cov_corruptJobLog(t, filepath.Join(jm.Dir(), "jobs.jsonl"))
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
		now := jm.Now()
		if err := jm.appendEvent(jobstore.Event{
			Kind: jobstore.EventJobStarted, TS: now, JobID: "job_run",
			Type: jobstore.JobShell, OwnerSessionID: jm.SessionID(), StartedAt: &now,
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
		now := jm.Now()
		if err := jm.appendEvent(jobstore.Event{
			Kind: jobstore.EventJobStarted, TS: now, JobID: "job_x",
			Type: jobstore.JobShell, OwnerSessionID: jm.SessionID(), StartedAt: &now,
		}); err != nil {
			t.Fatalf("seed: %v", err)
		}
		s1cov_corruptJobLog(t, filepath.Join(jm.Dir(), "jobs.jsonl"))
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
	if err := jm.CloseStoreOnly(); err != nil {
		t.Fatal(err)
	}

	res, err := jm.ConfigureWatch(watch.Request{Target: "job_missing", OutputMatch: "ready"})
	if !errors.Is(err, jobstore.ErrStoreClosed) {
		t.Fatalf("configureWatch = (%+v, %v), want ErrStoreClosed", res, err)
	}
	if res.Watching || res.Fired || jm.WatchCount() != 0 {
		t.Fatalf("result = %+v with %d live watches, want nothing installed", res, jm.WatchCount())
	}
}

// A job that is recorded as running but has no live run cannot be watched. If
// the store is lost between the first check and the one made under the lock,
// the request fails with the store's error and installs nothing.
func TestConfigureWatchReportsAStoreLostBeforeTheTargetIsRevalidated(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	journalJob(t, jm, "job_revalidate", jm.SessionID(), "", jm.Now())

	_, err := jm.configureWatchWithHooks(
		watch.Request{Target: "job_revalidate", Events: []string{"job.notification"}},
		watchConfigureHooks{beforeTargetRevalidate: func(string) {
			if closeErr := jm.CloseStoreOnly(); closeErr != nil {
				t.Errorf("close store: %v", closeErr)
			}
		}},
	)
	if !errors.Is(err, jobstore.ErrStoreClosed) {
		t.Fatalf("configureWatch error = %v, want ErrStoreClosed", err)
	}
	if jm.WatchCount() != 0 {
		t.Fatalf("live watches = %d, want none", jm.WatchCount())
	}
}

// Replacing a watch is one durable step. When it cannot be written the old
// watch stays installed and unchanged, and the same request succeeds once the
// store accepts writes again.
func TestConfigureWatchReplacementThatCannotBeWrittenKeepsTheOldWatch(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	first, err := jm.ConfigureWatch(watch.Request{Target: watch.Caller, Events: []string{"job.notification"}})
	if err != nil {
		t.Fatal(err)
	}
	fault := errors.New("replacement append fault")
	realAppendEvents := jm.appendEvents
	jm.appendEvents = func([]jobstore.Event) error { return fault }

	replacement := watch.Request{Target: watch.Caller, Events: []string{"communicate"}}
	if _, err := jm.ConfigureWatch(replacement); !errors.Is(err, fault) {
		t.Fatalf("configureWatch error = %v, want the append fault", err)
	}
	live := inspectLiveWatches(t, jm)
	if len(live) != 1 || live[0] != first.WatchID {
		t.Fatalf("live watches = %v, want only the original %q", live, first.WatchID)
	}

	jm.appendEvents = realAppendEvents
	res, err := jm.ConfigureWatch(replacement)
	if err != nil || !res.ReplacedExisting || res.WatchID == first.WatchID {
		t.Fatalf("configureWatch after the fault = (%+v, %v), want the replacement installed", res, err)
	}
}

func newRunningWatchTarget(t *testing.T) (*Manager, watch.Request, watchKey) {
	t.Helper()
	jm := newTestJM(t)
	rec, err := createTestShell(jm, createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, jm, rec.JobID) })
	args := watch.Request{Target: rec.JobID, OutputMatch: "ready", Send: &watch.Send{To: watch.Caller}}
	key := watchKey{VisibleSessionID: jm.SessionID(), Target: rec.JobID, SendTo: watch.Caller}
	return jm, args, key
}

// While a watch install tears down the residue of an earlier watch on its key,
// another installer can take the key. The first call then returns the watch that
// won instead of overwriting it.
func TestConfigureWatchReturnsTheWatchInstalledWhileItToreDownResidue(t *testing.T) {
	t.Parallel()
	jm, args, key := newRunningWatchTarget(t)
	w2watch_seedDetachedPending(t, jm, "w_old", key.Target, key.SendTo)
	winner, err := newWatchConfig(watch.Request{Target: key.Target, OutputMatch: "other", Send: &watch.Send{To: key.SendTo}}, jm.Now(), "")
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
func inspectLiveWatches(t *testing.T, jm *Manager) []string {
	t.Helper()
	rows := jm.WatchStatusSnapshots()
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.Cfg.ID)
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
	rec, err := createTestShell(jm, createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		jm.mu.Lock()
		jm.runs.Remove(rec.JobID)
		jm.mu.Unlock()
	})
	if err := jm.CloseStoreOnly(); err != nil {
		t.Fatal(err)
	}

	_, err = jm.ConfigureWatch(watch.Request{
		Target:               rec.JobID,
		Events:               []string{"job.notification"},
		Send:                 &watch.Send{To: "dlg_observer"},
		ReceiverSendInternal: true,
		ReceiverSessionID:    "S-observer",
	})
	if !errors.Is(err, jobstore.ErrStoreClosed) {
		t.Fatalf("configureWatch error = %v, want ErrStoreClosed", err)
	}
	if jm.WatchCount() != 0 {
		t.Fatalf("live watches = %d, want none", jm.WatchCount())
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
	t.Cleanup(func() { closeJobJournal(t, jm.Store()) })
	fault := errors.New("injected watch-registered append failure")
	w2watch_failAppendEventsOnKind(jm, jobstore.EventWatchRegistered, fault)
	res, err := jm.ConfigureWatch(watch.Request{Target: target, Events: []string{"job.notification"}})
	if !errors.Is(err, fault) {
		t.Fatalf("configureWatch error = %v, want registration failure", err)
	}
	if installed := jm.WatchCount(); res.Watching || res.Fired || installed != 0 {
		t.Fatalf("failed registration returned %+v with %d live watches", res, installed)
	}
	if records, err := jm.Store().LoadWatches(); err != nil || len(records) != 0 {
		t.Fatalf("durable watches after failed registration = (%+v, %v), want none", records, err)
	}
}

// An output_match-only watch on a non-running target must load the store to
// decide terminal catch-up eligibility. When that load fails (corrupt log), the
// store error propagates out of configureWatch rather than being swallowed.
func TestW2Watch_configureWatchOutputMatchStoreLoadError(t *testing.T) {
	t.Parallel()
	jm := newWatchManagerWithCorruptJournal(t)

	_, err := jm.ConfigureWatch(watch.Request{Target: "job_absent", OutputMatch: "ready"})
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

	_, err := jm.ConfigureWatch(watch.Request{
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
	if _, err := jm.ConfigureWatch(args); err == nil || attempts.Load() != 1 {
		t.Fatalf("install error = %v after %d drop attempts, want the first drop to fail", err, attempts.Load())
	}

	if jm.WatchCount() != 0 {
		t.Fatal("watch registered despite the detached snapshot append failure")
	}
}

// An idempotent reconfigure must leave the original watch live if the drain fails.
func TestW2Watch_configureWatchEqualWithDetachedAppendError(t *testing.T) {
	t.Parallel()
	jm, args, key := newRunningWatchTarget(t)
	res, err := jm.ConfigureWatch(args)
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	firstID := res.WatchID

	w2watch_seedDetachedPending(t, jm, "w_old", key.Target, key.SendTo)

	appendErr := errors.New("equal-path detached drain append failed")
	w2watch_failAppendEventsOnKind(jm, jobstore.EventWatchSendDropped, appendErr)

	if _, err := jm.ConfigureWatch(args); !errors.Is(err, appendErr) {
		t.Fatalf("idempotent reconfigure error = %v, want the drain append failure", err)
	}

	observed, _ := jm.ObserveWatchByID(firstID)
	if observed == nil {
		t.Fatalf("existing watch changed after failed drain: %+v (want %s intact)", observed, firstID)
	}
}

func seedLiveWatchRowsLocked(jm *Manager, configs ...*watchConfig) {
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
	if got := jm.WatchListToolResultForReceiverShapes("", ""); got.Count != 0 || len(got.Watches) != 0 || len(got.RecentWatches) != 0 {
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

	got := jm.WatchListToolResultForReceiverShapes(rsID, rdID)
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

	if got := jm.WatchListToolResultForReceiverShapes("", ""); got.Count != 0 || len(got.Watches) != 0 || len(got.RecentWatches) != 0 {
		t.Fatalf("empty receiver included session watches: %+v", got)
	}
	got := jm.WatchListToolResult()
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

	got := jm.WatchListToolResultForReceiverShapes(rsID, rdID)
	checkLiveWatchPairFirst(t, got, 2)
}

func TestLiveWatchSummariesForReceiver(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// Empty args → nil.
	if got := jm.LiveWatchSummariesForReceiver("", ""); got != nil {
		t.Fatalf("empty receiver args should return nil, got %+v", got)
	}
	if got := jm.LiveWatchSummariesForReceiver("sess", ""); got != nil {
		t.Fatalf("empty delegate id should return nil, got %+v", got)
	}

	// Install a watch with a receiver session/delegate.
	rec, err := createTestShell(jm, createShellOpts{Command: "x"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, jm, rec.JobID) })
	res, err := jm.ConfigureWatch(watch.Request{
		Target:             rec.JobID,
		Events:             []string{"assistant.tool"},
		ReceiverSessionID:  "recv_session",
		ReceiverDelegateID: "dlg_recv",
	})
	if err != nil {
		t.Fatalf("configureWatch: %v", err)
	}

	// Matching receiver returns one entry.
	entries := jm.LiveWatchSummariesForReceiver("recv_session", "dlg_recv")
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want 1: %+v", len(entries), entries)
	}
	if entries[0].ID == "" || entries[0].ID != res.WatchID {
		t.Fatalf("receiver summary id = %q, want installed watch %q", entries[0].ID, res.WatchID)
	}

	// Non-matching receiver returns zero entries.
	entries = jm.LiveWatchSummariesForReceiver("other_session", "dlg_other")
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
	rec, err := createTestShell(jm, createShellOpts{Command: "go test ./..."})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	if _, err := jm.ConfigureWatch(watch.Request{
		Target:             rec.JobID,
		OutputMatch:        "(FAIL|ok  |PASS)",
		ReceiverSessionID:  "S-observer",
		ReceiverDelegateID: "dlg_obs",
		ReceiverNotify:     func(delivery.JobNotification) {},
	}); err != nil {
		t.Fatalf("install receiver watch: %v", err)
	}

	log, err := os.ReadFile(jm.Dir() + "/jobs.jsonl")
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
	rec, err := createTestShell(jm, createShellOpts{Command: "go test ./..."})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	res, err := jm.ConfigureWatch(watch.Request{
		Target:            rec.JobID,
		OutputMatch:       "(FAIL|ok  |PASS)",
		ReceiverSessionID: "S-observer",
		ReceiverNotify:    func(delivery.JobNotification) {},
	})
	if err != nil {
		t.Fatalf("install receiver watch: %v", err)
	}

	watches, err := jm.Store().LoadWatches()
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
	if w.OwnerSessionID != jm.SessionID() || w.VisibleSessionID != jm.SessionID() {
		t.Errorf("folded owner/visible = %q/%q, want the owning manager on both — the reason the receiver field is needed", w.OwnerSessionID, w.VisibleSessionID)
	}
}

// An owner's own watch has no receiver, and its row must stay exactly as it was:
// both fields omitempty, so an existing jobs.jsonl folds unchanged.
func TestWatchRegistryRowOmitsReceiverForOwnerWatch(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, err := createTestShell(jm, createShellOpts{Command: "go test ./..."})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	res, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "(FAIL|ok  |PASS)"})
	if err != nil {
		t.Fatalf("install watch: %v", err)
	}

	log, err := os.ReadFile(jm.Dir() + "/jobs.jsonl")
	if err != nil {
		t.Fatalf("read jobs.jsonl: %v", err)
	}
	if strings.Contains(string(log), "receiver_") {
		t.Errorf("owner watch row carries a receiver field; got:\n%s", log)
	}
	watches, err := jm.Store().LoadWatches()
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
func TestRepeatTimer_FiresEveryIntervalWithNote(t *testing.T) {
	t.Parallel()
	jm, clk, got := newTimerTestJM(t)
	res, err := jm.ConfigureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", RepeatSeconds: 60, Note: "check the deploy"})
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
		if proven, completed := jm.ObserveWatchCount(res.WatchID); !proven || completed {
			t.Fatalf("repeat after tick %d: proven=%t completed=%t, want active", i, proven, completed)
		}
	}
	observed, _ := jm.ObserveWatchByID(res.WatchID)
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
	res, err := jm.ConfigureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", AfterSeconds: 600, Note: "job_x should be done"})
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
	recent := jm.RecentWatchSummaries()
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
	res, err := jm.ConfigureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", AfterSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	clk.BlockUntil(1)
	if _, err := jm.ClearWatchByID(res.WatchID); err != nil {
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
	res, err := jm.ConfigureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", RepeatSeconds: 60})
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
	key := watchKey{VisibleSessionID: jm.SessionID(), Target: jobID}
	cfg := &watchConfig{target: jobID}
	jm.mu.Lock()
	jm.watches.Put(key, cfg)
	jm.mu.Unlock()

	if !jm.HasLiveUnfiredWatchOnTarget(jobID) {
		t.Fatal("a watch that has never matched must excuse its target")
	}

	// Fired once, then ticked many times: no longer unfired, so not an excuse.
	jm.mu.Lock()
	cfg.accounting = watchAccounting(60)
	cfg.accounting.Match()
	jm.mu.Unlock()
	if jm.HasLiveUnfiredWatchOnTarget(jobID) {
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
	res, err := jm.ConfigureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", AfterSeconds: 60})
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
	res, err := jm.ConfigureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", AfterSeconds: 60})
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
	if proven, completed := jm.ObserveWatchCount(res.WatchID); !proven || !completed {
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
	recent := jm.RecentWatchSummaries()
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
	a, err := jm.ConfigureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", RepeatSeconds: 300, Note: "a"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := jm.ConfigureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", RepeatSeconds: 300, Note: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if a.WatchID == b.WatchID || b.ReplacedExisting {
		t.Fatalf("identical timer creates must be two watches: %+v %+v", a, b)
	}
	ev, err := jm.ConfigureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", Events: []string{"assistant.tool"}})
	if err != nil {
		t.Fatal(err)
	}
	live := jm.WatchCount()
	if live != 3 || ev.ReplacedExisting {
		t.Fatalf("timers must not collide with a self event watch: live=%d ev=%+v", live, ev)
	}
}

func TestConfigureWatch_TimerCapIsEightPerManager(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	for i := range maxLiveTimers {
		if _, err := jm.ConfigureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", RepeatSeconds: 60}); err != nil {
			t.Fatalf("timer %d: %v", i+1, err)
		}
	}
	_, err := jm.ConfigureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", RepeatSeconds: 60})
	if err == nil || !strings.Contains(err.Error(), "too many timers (8 live); clear one first") {
		t.Fatalf("ninth timer: err = %v", err)
	}
}

func TestConfigureWatch_ConcurrentCreatesAtTheCapAdmitExactlyOne(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	for range maxLiveTimers - 1 {
		if _, err := jm.ConfigureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", RepeatSeconds: 60}); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Go(func() {
			_, errs[i] = jm.ConfigureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", RepeatSeconds: 60})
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
	if _, err := jm.ConfigureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", Events: []string{"assistant.tool"}}); err != nil {
		t.Fatal(err)
	}
	res, err := jm.ConfigureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", AfterSeconds: 60})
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
	repeating, err := jm.ConfigureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", RepeatSeconds: 300, Note: "n"})
	if err != nil {
		t.Fatal(err)
	}
	oneShot, err := jm.ConfigureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", AfterSeconds: 600})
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

// --- moved from job_watch_events_test.go ---

func TestEventWatchFiresAndNotifiesCaller(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	installWatchBelowValidation(t, jm, watch.Request{Target: "caller", Events: []string{"communicate"}})
	onSessionEventKD(jm, events.EventCommunicate, nil)

	if len(notified) != 1 {
		t.Fatalf("a communicate event must notify the caller once, got %d", len(notified))
	}
	if notified[0].JobID != "" {
		t.Fatalf("session event notification job_id = %q, want empty", notified[0].JobID)
	}
}

func TestEventWatchFiltersAssistantToolByNameAndStatus(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	installWatchBelowValidation(t, jm, watch.Request{
		Target: watch.Caller,
		Events: []string{"assistant.tool"},
		EventFilter: &watch.EventFilter{
			ToolName: "read_file",
			Status:   "ok",
		},
	})
	onSessionEventKD(jm, events.EventToolCallEnd, events.ToolCallEndData{ToolName: "job_list", Output: "{}"})
	onSessionEventKD(jm, events.EventToolCallEnd, events.ToolCallEndData{ToolName: "read_file", Error: "failed"})
	if len(notified) != 0 {
		t.Fatalf("non-matching tool events fired watch: %+v", notified)
	}

	onSessionEventKD(jm, events.EventToolCallEnd, events.ToolCallEndData{ToolName: "read_file", Output: "ok"})
	if len(notified) != 1 {
		t.Fatalf("matching assistant.tool event fired %d notifications, want 1", len(notified))
	}
}

func TestWildcardEventWatchOnlyFiresSupportedEvents(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	installWatchBelowValidation(t, jm, watch.Request{Target: "caller", Events: []string{"*"}})
	onSessionEventKD(jm, events.EventSteeringInjected, events.SteeringInjectedData{Text: "internal"})
	if len(notified) != 0 {
		t.Fatalf("internal event fired wildcard watch: %+v", notified)
	}

	onSessionEventKD(jm, events.EventAssistantTextEnd, nil)
	if len(notified) != 0 {
		t.Fatalf("assistant text event fired wildcard watch after assistant.message removal: %+v", notified)
	}

	onSessionEventKD(jm, events.EventCommunicate, nil)
	if len(notified) != 1 {
		t.Fatalf("supported event fires = %d, want 1", len(notified))
	}
}

func TestWildcardJobEventWatchNotifiesConcreteJob(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	if _, err := jm.ConfigureWatch(watch.Request{Target: "*", Events: []string{"job.notification"}}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	onSessionEventKD(jm, events.EventJobFinished, events.JobFinishedData{JobID: "job_worker", JobType: "delegate", Status: "completed"})

	if len(notified) != 1 {
		t.Fatalf("job.notification event must notify the caller once, got %d", len(notified))
	}
	if notified[0].JobID != "job_worker" {
		t.Fatalf("job event notification job_id = %q, want concrete triggering job", notified[0].JobID)
	}
}

// TestSelfWatchJobFinishedIdentifiesOwnJobConcurrently is kata 673k: a
// self-target ("caller") job.notification watch with two jobs running
// concurrently must deliver a JOB_FINISHED notification that carries the
// concrete completed job's own job_id/job_type/status/transcript_ref — never
// job_id="" and never another job's identity — so no job_list/job_status
// round-trip is needed to disambiguate which job finished.
func TestSelfWatchJobFinishedIdentifiesOwnJobConcurrently(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	first, err := createTestShell(jm, createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatalf("create first shell: %v", err)
	}
	second, err := createTestShell(jm, createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatalf("create second shell: %v", err)
	}
	t.Cleanup(func() {
		finishRunningTestJob(t, jm, first.JobID)
		finishRunningTestJob(t, jm, second.JobID)
	})

	installWatchBelowValidation(t, jm, watch.Request{Target: "caller", Events: []string{"job.notification"}})

	onSessionEventKD(jm, events.EventJobFinished, events.JobFinishedData{
		JobID:         first.JobID,
		JobType:       "shell",
		Status:        "completed",
		TranscriptRef: "job:" + first.JobID,
	})
	onSessionEventKD(jm, events.EventJobFinished, events.JobFinishedData{
		JobID:         second.JobID,
		JobType:       "shell",
		Status:        "failed",
		TranscriptRef: "job:" + second.JobID,
	})

	if len(notified) != 2 {
		t.Fatalf("job.notification events must notify the self watch twice, got %d", len(notified))
	}

	byJobID := map[string]delivery.JobNotification{}
	for _, n := range notified {
		byJobID[n.JobID] = n
	}

	n1, ok := byJobID[first.JobID]
	if !ok {
		t.Fatalf("no notification carries job_id %q (notifications: %+v)", first.JobID, notified)
	}
	if n1.JobType != "shell" || n1.Status != "completed" || n1.TranscriptRef != "job:"+first.JobID {
		t.Fatalf("first job notification = %+v, want job_type=shell status=completed transcript_ref=job:%s", n1, first.JobID)
	}

	n2, ok := byJobID[second.JobID]
	if !ok {
		t.Fatalf("no notification carries job_id %q (notifications: %+v)", second.JobID, notified)
	}
	if n2.JobType != "shell" || n2.Status != "failed" || n2.TranscriptRef != "job:"+second.JobID {
		t.Fatalf("second job notification = %+v, want job_type=shell status=failed transcript_ref=job:%s", n2, second.JobID)
	}
}

func TestConcreteJobEventWatchIgnoresOtherJobsBeforeEveryCount(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	watched, err := createTestShell(jm, createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatalf("create watched shell: %v", err)
	}
	other, err := createTestShell(jm, createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatalf("create other shell: %v", err)
	}
	t.Cleanup(func() {
		finishRunningTestJob(t, jm, watched.JobID)
		finishRunningTestJob(t, jm, other.JobID)
	})

	if _, err := jm.ConfigureWatch(watch.Request{
		Target: watched.JobID,
		Events: []string{"job.notification"},
		Every:  2,
	}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	cfg := onlyWatchConfigForTest(t, jm)

	onSessionEventKD(jm, events.EventJobFinished, events.JobFinishedData{JobID: other.JobID, JobType: "shell", Status: "completed"})
	if cfg.eventCount != 0 {
		t.Fatalf("unrelated job eventCount = %d, want 0", cfg.eventCount)
	}
	if len(notified) != 0 {
		t.Fatalf("unrelated job event notified: %+v", notified)
	}

	onSessionEventKD(jm, events.EventJobFinished, events.JobFinishedData{JobID: watched.JobID, JobType: "shell", Status: "completed"})
	if cfg.eventCount != 1 {
		t.Fatalf("first watched job eventCount = %d, want 1", cfg.eventCount)
	}
	if len(notified) != 0 {
		t.Fatalf("first watched event with every=2 notified: %+v", notified)
	}

	onSessionEventKD(jm, events.EventJobFinished, events.JobFinishedData{JobID: watched.JobID, JobType: "shell", Status: "failed"})
	if len(notified) != 1 {
		t.Fatalf("second watched event notifications = %d, want 1", len(notified))
	}
	if notified[0].JobID != watched.JobID {
		t.Fatalf("notification job_id = %q, want %q", notified[0].JobID, watched.JobID)
	}
}

func TestReceiverWatchNotificationWithoutCallbackDoesNotNotifyOwner(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, err := createTestShell(jm, createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, jm, rec.JobID) })

	if _, err := jm.ConfigureWatch(watch.Request{
		Source:            rec.JobID,
		Target:            rec.JobID,
		ReceiverSessionID: "ROOT",
		OutputMatch:       "READY",
	}); err != nil {
		t.Fatalf("configure receiver watch: %v", err)
	}

	feedJob(jm, rec.JobID, []byte("server READY\n"))
	if len(notified) != 0 {
		t.Fatalf("owner notifications = %+v, want no fallback delivery", notified)
	}
}

func TestEventWatchTriggerEveryNth(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var fires int
	jm.enqueue = func(delivery.JobNotification) { fires++ }

	installWatchBelowValidation(t, jm, watch.Request{
		Target: "caller",
		Events: []string{"communicate"},
		Every:  3,
	})
	for range 7 {
		onSessionEventKD(jm, events.EventCommunicate, nil)
	}
	if fires != 2 {
		t.Errorf("every=3 over 7 events should fire twice, got %d", fires)
	}
}

func TestEventWatchIgnoresUnwatchedKind(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var fires int
	jm.enqueue = func(delivery.JobNotification) { fires++ }
	installWatchBelowValidation(t, jm, watch.Request{Target: "caller", Events: []string{"communicate"}})
	onSessionEventKD(jm, events.EventToolCallEnd, nil)
	if fires != 0 {
		t.Errorf("an unwatched event kind must not fire; fires = %d", fires)
	}
}

func TestConcreteJobEventWatchSendsFrame(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	_, err := jm.ConfigureWatch(watch.Request{
		Target: rec.JobID,
		Events: []string{"assistant.tool"},
		Note:   "observe",
		Send:   &watch.Send{To: watch.Caller},
	})
	if err != nil {
		t.Fatalf("configure: %v", err)
	}
	onSessionEventKD(jm, events.EventToolCallEnd, nil)

	// Observation records the send as pending (frame snapshot included); delivery
	// is the loop-owned drain's job.
	pending := loadWatchSendRecord(t, jm).Pending
	if len(pending) != 1 {
		t.Fatalf("concrete job event watch must record one pending send, got %d", len(pending))
	}
	var state *jobstore.WatchSendState
	for _, p := range pending {
		state = p
	}
	if state.Key.ResolvedSendTo != watch.Caller {
		t.Fatalf("pending target = %q, want caller", state.Key.ResolvedSendTo)
	}
	if state.Key.WatchID == "" {
		t.Fatalf("pending watch_id is empty: %+v", state.Key)
	}
	if !strings.Contains(state.Frame, "observe") ||
		!strings.Contains(state.Frame, rec.JobID) ||
		!strings.Contains(state.Frame, "event: TOOL_CALL_END") {
		t.Fatalf("pending frame = %q, want configured note, job id, and trigger", state.Frame)
	}
}

func TestOutputMatchWatchFiresOnAppendedBytes(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	if _, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "(?i)ready"}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	run, _, _ := jm.RecordForRead(rec.JobID)
	if _, err := jm.AppendJobOutput(rec.JobID, run.Output, []byte("booting\nserver READY\n")); err != nil {
		t.Fatalf("append: %v", err)
	}

	if len(notified) != 1 {
		t.Fatalf("output_match must fire once on the matching appended line, got %d", len(notified))
	}
}

// TestOutputMatchHonorsScanOffsetThroughFeedPath proves the end offset threaded
// from the store reaches FeedAt in the matcher's lifetime-byte space: a chunk
// landing entirely below an attach-time scan offset must not fire, while a later
// chunk above it must. A stale matcher-local counter (the old Feed wrapper)
// would start at 0, sit below the scan offset, and silently drop both.
func TestOutputMatchHonorsScanOffsetThroughFeedPath(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	if _, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "(?i)ready"}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	cfg := jm.watches.Get(watchKey{VisibleSessionID: jm.SessionID(), Target: rec.JobID, SendTo: ""})
	if cfg == nil || cfg.outputMatcher == nil {
		t.Fatal("output_match watch not installed")
	}

	// Mark the first 100 lifetime bytes as covered by an attach-time scan.
	const scanOffset = 100
	cfg.outputMatcher.SetScanOffset(scanOffset)

	// A chunk whose end offset is at or below the scan offset is already covered:
	// it must not fire.
	below := []byte("server ready\n")
	jm.FeedJobOutputWithProvenance(rec.JobID, below, scanOffset, nil)
	if len(notified) != 0 {
		t.Fatalf("a chunk ending at the scan offset must not fire; got %d", len(notified))
	}

	// A later chunk whose end offset is past the scan offset must fire.
	above := []byte("server ready\n")
	jm.FeedJobOutputWithProvenance(rec.JobID, above, scanOffset+int64(len(above)), nil)
	if len(notified) != 1 {
		t.Fatalf("a post-scan chunk must fire once; got %d", len(notified))
	}
}

// TestOutputMatchEndToEndOffsetThreadsFromStore reproduces the T2 attach flow that
// the store-derived end offset exists to make correct: a running job's output store
// already holds bytes the matcher was never fed (the watch did not exist while they
// were produced), attach sets the scan offset to that lifetime length, and live
// output is then appended via the real appendJobOutput -> feedJobOutputWithProvenance path.
//
// The byte counts are chosen so the two feed strategies diverge: the matcher-local
// 0-based counter the old Feed wrapper maintained would compute an end offset at or
// below the scan offset for the first live chunk and SILENTLY DISCARD it, never
// firing on live output; the store's lifetime Len() is already past the scan offset,
// so the production FeedAt path fires. Reverting feedJobOutputWithProvenance's FeedAt(chunk,
// endOffset) call to Feed(chunk) makes this test fail at the "first live chunk must
// fire" assertion.
func TestOutputMatchEndToEndOffsetThreadsFromStore(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	run, _, _ := jm.RecordForRead(rec.JobID)
	output := run.Output

	// Pre-watch output: 100 lifetime bytes the matcher never sees. appendJobOutput
	// feeds only installed watches, and none exists yet, so the store advances while
	// any future matcher's internal counter stays at 0 -- the exact pre-attach state.
	preExisting := bytes.Repeat([]byte("x"), 100)
	if _, err := jm.AppendJobOutput(rec.JobID, output, preExisting); err != nil {
		t.Fatalf("pre-watch append: %v", err)
	}
	if got := output.Len(); got != 100 {
		t.Fatalf("store lifetime length after pre-watch append = %d, want 100", got)
	}
	if len(notified) != 0 {
		t.Fatalf("pre-watch output must not fire (no watch installed); got %d", len(notified))
	}

	// Attach: install the watch (its matcher's feedOffset starts at 0, having seen
	// none of the 100 pre-existing bytes) and set the scan offset to the current
	// lifetime length, marking those 100 bytes as already covered.
	if _, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "(?i)ready"}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	cfg := jm.watches.Get(watchKey{VisibleSessionID: jm.SessionID(), Target: rec.JobID, SendTo: ""})
	if cfg == nil || cfg.outputMatcher == nil {
		t.Fatal("output_match watch not installed")
	}
	const scanOffset = 100
	if output.Len() != scanOffset {
		t.Fatalf("scan offset must equal current lifetime length; Len()=%d, scanOffset=%d", output.Len(), scanOffset)
	}
	cfg.outputMatcher.SetScanOffset(scanOffset)

	// First live chunk (13 bytes). Its store lifetime end is 113 > scanOffset, so
	// FeedAt fires. The stale 0-based counter would put its end at 13 <= scanOffset
	// and discard it -- this assertion is what catches a Feed regression.
	live := []byte("server READY\n")
	if len(live) > scanOffset {
		t.Fatalf("test setup: live chunk (%d bytes) must be <= scanOffset (%d) so a stale 0-based counter would wrongly discard it", len(live), scanOffset)
	}
	if _, err := jm.AppendJobOutput(rec.JobID, output, live); err != nil {
		t.Fatalf("live append: %v", err)
	}
	if len(notified) != 1 {
		t.Fatalf("first live chunk past the scan offset must fire once via the real path; got %d", len(notified))
	}

	// A second live chunk fires again, confirming the offset keeps advancing with
	// the store across successive appends.
	if _, err := jm.AppendJobOutput(rec.JobID, output, []byte("still READY\n")); err != nil {
		t.Fatalf("second live append: %v", err)
	}
	if len(notified) != 2 {
		t.Fatalf("second live chunk must fire again; got %d total", len(notified))
	}
}

// TestOutputMatchDropsOnEndOffsetRegression confirms the monotonicity guard: a
// chunk whose end offset regresses versus the last seen offset for the job is
// dropped (no match) and raises exactly one warning notification.
func TestOutputMatchDropsOnEndOffsetRegression(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	if _, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "(?i)ready"}); err != nil {
		t.Fatalf("configure: %v", err)
	}

	// First feed at offset 200 fires and arms the last-seen offset.
	jm.FeedJobOutputWithProvenance(rec.JobID, []byte("server ready\n"), 200, nil)
	if len(notified) != 1 {
		t.Fatalf("first feed must fire once; got %d", len(notified))
	}
	notified = notified[:0]

	// A regressed end offset (100 < 200) must drop the chunk before the matcher
	// and raise exactly one warning notification.
	jm.FeedJobOutputWithProvenance(rec.JobID, []byte("server ready\n"), 100, nil)
	if len(notified) != 1 {
		t.Fatalf("a regressed feed must enqueue exactly one warning; got %d: %+v", len(notified), notified)
	}
	if !strings.Contains(notified[0].Reason, "offset") {
		t.Fatalf("regression warning reason = %q, want it to mention the offset regression", notified[0].Reason)
	}
}

// TestAttachScanFiresOnceForAlreadyPrintedToken proves the level-trigger: a
// watch attached to a running job whose retained output ALREADY contains the
// pattern on several lines fires exactly once at attach (not once per matching
// line), the fire carries the LAST matching line, and the create result reports
// fired=true (spec §7.1 "Running target" + "Attach-scan fire cardinality").
func TestAttachScanFiresOnceForAlreadyPrintedToken(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	// Three matching lines retained BEFORE the watch is configured. No watch exists,
	// so appendJobOutput advances the store but fires nothing.
	run, _, _ := jm.RecordForRead(rec.JobID)
	if _, err := jm.AppendJobOutput(rec.JobID, run.Output, []byte("ready\nready\nready\n")); err != nil {
		t.Fatalf("pre-watch append: %v", err)
	}
	if len(notified) != 0 {
		t.Fatalf("pre-watch output must not fire (no watch installed); got %d", len(notified))
	}

	res, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"})
	if err != nil {
		t.Fatalf("configure: %v", err)
	}
	if !res.Fired {
		t.Fatal("create result must report fired=true when retained output already matches")
	}
	if len(notified) != 1 {
		t.Fatalf("attach scan must fire exactly once regardless of matching-line count; got %d", len(notified))
	}
	if notified[0].Reason != "output_match: ready" {
		t.Fatalf("attach fire reason = %q, want \"output_match: ready\" (the last matching line)", notified[0].Reason)
	}
}

// TestAttachScanSendArmFiresOnce is the send-arm counterpart: a sidecar watch
// (send.to=delegate) attached to a running job with already-printed output
// records exactly one pending send whose trigger carries the last matching line,
// and the create result reports fired=true.
func TestAttachScanSendArmFiresOnce(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.enqueue = func(delivery.JobNotification) {}

	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	run, _, _ := jm.RecordForRead(rec.JobID)
	if _, err := jm.AppendJobOutput(rec.JobID, run.Output, []byte("ready one\nready two\nready three\n")); err != nil {
		t.Fatalf("pre-watch append: %v", err)
	}

	res, err := jm.ConfigureWatch(watch.Request{
		Target:      rec.JobID,
		OutputMatch: "ready",
		Send:        &watch.Send{To: watch.Caller},
	})
	if err != nil {
		t.Fatalf("configure: %v", err)
	}
	if !res.Fired {
		t.Fatal("create result must report fired=true for a sidecar attach-scan match")
	}

	jm.mu.Lock()
	cfg := jm.watches.Get(watchKey{VisibleSessionID: jm.SessionID(), Target: rec.JobID, SendTo: watch.Caller})
	var pendingCount int
	var lastReason string
	if cfg != nil {
		pendingCount = len(cfg.pending)
		for _, state := range cfg.pending {
			lastReason = state.TriggerReason
		}
	}
	jm.mu.Unlock()
	if pendingCount != 1 {
		t.Fatalf("attach scan must record exactly one pending send; got %d", pendingCount)
	}
	if lastReason != "output_match: ready three" {
		t.Fatalf("pending send trigger = %q, want \"output_match: ready three\" (the last matching line)", lastReason)
	}
}

// TestAttachScanTokenStraddlingBoundaryFiresOnce drives the no-double-fire-across
// -the-seam case under -race: a partial token is retained at attach (no newline),
// the watch attaches (seeding the carry + scan offset), then the rest of the
// token arrives via the real appendJobOutput->feedJobOutputWithProvenance path. The token must
// fire EXACTLY once — the attach scan sees no complete matching line, and the
// live FeedAt completes the seeded carry into one match.
func TestAttachScanTokenStraddlingBoundaryFiresOnce(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	run, _, _ := jm.RecordForRead(rec.JobID)
	output := run.Output
	// Partial token with no newline retained before attach.
	if _, err := jm.AppendJobOutput(rec.JobID, output, []byte("rea")); err != nil {
		t.Fatalf("partial append: %v", err)
	}

	res, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"})
	if err != nil {
		t.Fatalf("configure: %v", err)
	}
	// The retained tail "rea" is not a complete matching line, so the attach scan
	// fires nothing; the carry seed carries "rea" forward.
	if res.Fired {
		t.Fatal("create result must report fired=false: no complete matching line at attach")
	}
	if len(notified) != 0 {
		t.Fatalf("attach scan must not fire on an unterminated partial token; got %d", len(notified))
	}

	// The rest of the token arrives through the real append path; the seeded carry
	// completes "ready" and fires exactly once.
	if _, err := jm.AppendJobOutput(rec.JobID, output, []byte("dy\n")); err != nil {
		t.Fatalf("completion append: %v", err)
	}
	if len(notified) != 1 {
		t.Fatalf("straddling token must fire exactly once via the carry+FeedAt seam; got %d", len(notified))
	}
	if notified[0].Reason != "output_match: ready" {
		t.Fatalf("seam fire reason = %q, want \"output_match: ready\"", notified[0].Reason)
	}
}

// TestAttachScanNoMatchThenLiveFires proves the empty case and that the live path
// still works after a no-fire attach: a running job with NO output gets an
// output_match watch (fired=false, no notification), then matching output appended
// through the real path fires once.
func TestAttachScanNoMatchThenLiveFires(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	run, _, _ := jm.RecordForRead(rec.JobID)
	output := run.Output

	res, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "(?i)ready"})
	if err != nil {
		t.Fatalf("configure: %v", err)
	}
	if res.Fired {
		t.Fatal("create result must report fired=false when nothing is retained")
	}
	if len(notified) != 0 {
		t.Fatalf("attach scan on empty output must not fire; got %d", len(notified))
	}

	if _, err := jm.AppendJobOutput(rec.JobID, output, []byte("server READY\n")); err != nil {
		t.Fatalf("live append: %v", err)
	}
	if len(notified) != 1 {
		t.Fatalf("live matching output must fire once after a no-match attach; got %d", len(notified))
	}
}

// TestAttachScanIdempotentReinstallDoesNotRefire pins that re-installing the
// identical watch (the idempotent no-op path) does NOT re-scan or re-fire: only a
// FRESH concrete-running output_match install scans.
func TestAttachScanIdempotentReinstallDoesNotRefire(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	run, _, _ := jm.RecordForRead(rec.JobID)
	if _, err := jm.AppendJobOutput(rec.JobID, run.Output, []byte("ready\n")); err != nil {
		t.Fatalf("pre-watch append: %v", err)
	}

	first, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"})
	if err != nil {
		t.Fatalf("configure first: %v", err)
	}
	if !first.Fired || len(notified) != 1 {
		t.Fatalf("first install must fire once; fired=%v notifications=%d", first.Fired, len(notified))
	}

	// Identical re-install is a no-op: it must not scan again.
	second, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"})
	if err != nil {
		t.Fatalf("configure second: %v", err)
	}
	if second.Fired {
		t.Fatal("idempotent re-install must report fired=false (no fresh matcher installed)")
	}
	if len(notified) != 1 {
		t.Fatalf("idempotent re-install must not re-fire; total notifications = %d, want 1", len(notified))
	}
}

func TestConcreteWatchExpiresOnTerminal(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.enqueue = func(delivery.JobNotification) {}
	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	_, _ = jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"})
	if jm.WatchCount() != 1 {
		t.Fatalf("watch not registered")
	}
	code := 0
	jm.Finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code)
	if jm.WatchCount() != 0 {
		t.Errorf("a concrete-job watch must expire when the job goes terminal; count = %d", jm.WatchCount())
	}
}

func TestSessionWatchSurvivesAJobTerminal(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.enqueue = func(delivery.JobNotification) {}
	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	installWatchBelowValidation(t, jm, watch.Request{Target: "caller", Events: []string{"communicate"}})
	code := 0
	jm.Finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code)
	if jm.WatchCount() != 1 {
		t.Errorf("a session-alias watch must survive a job going terminal; count = %d", jm.WatchCount())
	}
}

func TestConcreteWatchFlushesBeforeTerminalNotification(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var order []string
	jm.enqueue = func(n delivery.JobNotification) {
		if n.Status == delivery.JobNotificationEventWatch {
			order = append(order, "watch")
		} else {
			order = append(order, "terminal")
		}
	}

	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	if _, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	run, _, _ := jm.RecordForRead(rec.JobID)
	if _, err := jm.AppendJobOutput(rec.JobID, run.Output, []byte("server ready")); err != nil {
		t.Fatalf("append: %v", err)
	}

	code := 0
	if err := jm.Finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	if strings.Join(order, ",") != "watch,terminal" {
		t.Fatalf("notification order = %v, want watch before terminal", order)
	}
}

func TestProgressTimerFiresPeriodically(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	fired := make(chan struct{}, 16)
	jm.enqueue = func(delivery.JobNotification) { fired <- struct{}{} }

	// A repeating timer, not a concrete-job progress watch: this test pins that
	// the ticker itself is periodic, and a timer's cadence is time rather than
	// output, so every tick delivers. A concrete-job progress tick with no new
	// output deliberately coalesces (see watch_progress_coalesce_test.go), so it
	// could not prove periodicity through delivered notifications.
	res, err := jm.ConfigureWatch(watch.Request{Target: "caller", Source: "self", RepeatSeconds: 60})
	if err != nil {
		t.Fatalf("configure: %v", err)
	}
	jm.mu.Lock()
	key, cfg, ok := jm.watchConfigByIDLocked(res.WatchID)
	if !ok {
		jm.mu.Unlock()
		t.Fatalf("timer %s was not registered", res.WatchID)
	}
	// configureWatch enforces a 60 s repeat floor; bypass it by restarting the
	// goroutine directly at 10 ms so the test does not depend on wall-clock
	// seconds.
	closeWatchConfig(cfg)          // stop the slow goroutine; resets cfg.progressStop
	cfg.progressIntervalMS = 10    // 10 ms test-scoped interval
	stop := cfg.initProgressStop() // new stop channel
	jm.mu.Unlock()
	jm.startProgressTimer(key, cfg, stop)
	defer func() { close(stop) }() // ensure the timer goroutine exits

	// Collect 3 fires to prove the timer is periodic, not one-shot. The 10 ms
	// interval completes 3 ticks in ~30 ms; the 2 s per-fire bound gives ~66x
	// headroom and fails fast on a genuine hang.
	for fire := 1; fire <= 3; fire++ {
		select {
		case <-fired:
		case <-time.After(2 * time.Second):
			t.Fatalf("progress timer fire %d/3 did not arrive within 2s", fire)
		}
	}
}

func TestProgressTimerStopsOnClose(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	fired := make(chan delivery.JobNotification, 16)
	jm.enqueue = func(n delivery.JobNotification) { fired <- n }

	if _, err := jm.ConfigureWatch(watch.Request{Target: "caller", ProgressIntervalMS: watch.MinProgressIntervalMS}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	// Swap the timer to 10 ms so the test does not depend on wall-clock seconds.
	// configureWatch clamps progress_interval_ms to minWatchProgressIntervalMS (1 s);
	// restart the goroutine directly at 10 ms after installation.
	key := watchKey{VisibleSessionID: jm.SessionID(), Target: "caller"}
	jm.mu.Lock()
	cfg := jm.watches.Get(key)
	closeWatchConfig(cfg)          // stop the slow goroutine; resets cfg.progressStop
	cfg.progressIntervalMS = 10    // 10 ms test-scoped interval
	stop := cfg.initProgressStop() // close() will close this via closeWatchConfig
	jm.mu.Unlock()
	jm.startProgressTimer(key, cfg, stop)
	select {
	case n := <-fired:
		if n.JobID != "" {
			t.Fatalf("session progress notification job_id = %q, want empty", n.JobID)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("progress timer did not fire before close")
	}
	if err := jm.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	for {
		select {
		case <-fired:
		default:
			goto drained
		}
	}

drained:
	// close() must invoke closeWatchConfig which closes the stop channel, signalling
	// the goroutine to exit. If close(cfg.progressStop) were removed from
	// closeWatchConfig the channel would never close and this select would time out,
	// catching the goroutine-leak mutation.
	select {
	case <-stop:
	case <-time.After(30 * time.Second):
		t.Fatal("close() did not close progressStop channel; goroutine would leak")
	}
	if count := jm.WatchCount(); count != 0 {
		t.Fatalf("close must remove watches; count = %d", count)
	}
	select {
	case <-fired:
		t.Fatal("progress timer fired after close")
	// Negative wait: asserts the stopped timer does NOT fire
	// again. There is no completion signal to await instead; kept short by
	// design since lengthening it only slows the suite without proving more.
	case <-time.After(50 * time.Millisecond):
	}
}

func TestWatchEventKindNamesResolve(t *testing.T) {
	t.Parallel()
	if len(WatchEventKindNames) != len(watch.ModelEventKinds) {
		t.Fatalf("WatchEventKindNames has %d names, watch.ModelEventKinds has %d", len(WatchEventKindNames), len(watch.ModelEventKinds))
	}
	for _, name := range WatchEventKindNames {
		if _, ok := watch.ModelEventKinds[name]; !ok {
			t.Errorf("WatchEventKindNames includes unresolved event kind %q", name)
		}
	}
}

func TestTerminalCatchupNoSendFiresNotification(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jobID := terminalShellWithOutput(t, jm, "line one\nserver ready\nline three\n")
	// Capture only post-finalize notifications: the job-completion notification
	// finalize enqueues is pre-existing and unrelated to catch-up.
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	res, err := jm.ConfigureWatch(watch.Request{Target: jobID, OutputMatch: "ready"})
	if err != nil {
		t.Fatalf("configureWatch terminal catch-up: %v", err)
	}
	if res.Watching {
		t.Fatalf("terminal catch-up must not install a live watch: %+v", res)
	}
	if !res.Fired || !res.TerminalCatchup {
		t.Fatalf("result = %+v, want fired+terminal_catchup", res)
	}
	if res.Status != string(jobstore.StatusCompleted) {
		t.Fatalf("status = %q, want %q", res.Status, jobstore.StatusCompleted)
	}
	if jm.WatchCount() != 0 {
		t.Fatalf("watch count after catch-up = %d, want 0", jm.WatchCount())
	}
	if len(notified) != 1 {
		t.Fatalf("catch-up notifications = %d, want exactly 1: %+v", len(notified), notified)
	}
	// The frame carries the LAST matching line.
	if !strings.Contains(notified[0].Reason, "output_match: server ready") {
		t.Fatalf("notification reason = %q, want last matching line", notified[0].Reason)
	}
	if pending := loadWatchSendRecord(t, jm).Pending; len(pending) != 0 {
		t.Fatalf("a no-send catch-up must enqueue no watch-send pending; got %+v", pending)
	}
}

// TestTerminalCatchupCarriesTheNote pins that a note does not disqualify a
// request from catch-up: a note is the watch's prose payload, not a trigger, so
// a noted output_match create on a terminal job is served the same scan and the
// note rides the notification that scan enqueues.
func TestTerminalCatchupCarriesTheNote(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jobID := terminalShellWithOutput(t, jm, "line one\nserver ready\n")
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	res, err := jm.ConfigureWatch(watch.Request{Target: jobID, OutputMatch: "ready", Note: "deploy gate"})
	if err != nil {
		t.Fatalf("configureWatch noted terminal catch-up: %v", err)
	}
	if !res.Fired || !res.TerminalCatchup || res.Watching {
		t.Fatalf("result = %+v, want fired+terminal_catchup without a live watch", res)
	}
	if len(notified) != 1 {
		t.Fatalf("catch-up notifications = %d, want exactly 1: %+v", len(notified), notified)
	}
	if notified[0].Note != "deploy gate" {
		t.Fatalf("notification note = %q, want %q", notified[0].Note, "deploy gate")
	}
	if block := delivery.FormatJobNotificationBlock(notified[0], delivery.NotificationExcerpt{}, delivery.TranscriptReaderAbsent); !strings.Contains(block, "Note: deploy gate") {
		t.Fatalf("catch-up block lacks the note:\n%s", block)
	}
}

// TestTerminalCatchupNoMatchReportsTerminalCatchup covers spec §7.1: a terminal
// output_match-only watch whose retained output does NOT match reports
// terminal_catchup with fired=false and enqueues nothing.
func TestTerminalCatchupNoMatchReportsTerminalCatchup(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jobID := terminalShellWithOutput(t, jm, "nothing interesting here\n")
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	res, err := jm.ConfigureWatch(watch.Request{Target: jobID, OutputMatch: "ready"})
	if err != nil {
		t.Fatalf("configureWatch terminal catch-up: %v", err)
	}
	if res.Watching || res.Fired {
		t.Fatalf("result = %+v, want watching=false fired=false", res)
	}
	if !res.TerminalCatchup {
		t.Fatalf("result = %+v, want terminal_catchup=true", res)
	}
	if res.Status != string(jobstore.StatusCompleted) {
		t.Fatalf("status = %q, want %q", res.Status, jobstore.StatusCompleted)
	}
	if len(notified) != 0 {
		t.Fatalf("a no-match catch-up must enqueue nothing; got %+v", notified)
	}
}

// TestTerminalCatchupFinalUnterminatedLineFires covers spec §7.1's terminal
// catch-up on output with no trailing newline: the job is dead and nothing will
// ever complete the tail, so a match in it must still count. The windowed scanner
// has no notion of an unterminated line, so catch-up and the attach scan agree
// here rather than diverging as they once did.
func TestTerminalCatchupFinalUnterminatedLineFires(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	// Note: NO trailing newline on the matching final line.
	jobID := terminalShellWithOutput(t, jm, "warming up\nserver ready")
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	res, err := jm.ConfigureWatch(watch.Request{Target: jobID, OutputMatch: "ready"})
	if err != nil {
		t.Fatalf("configureWatch terminal catch-up: %v", err)
	}
	if !res.Fired || !res.TerminalCatchup {
		t.Fatalf("result = %+v, want fired+terminal_catchup for unterminated final matching line", res)
	}
	if len(notified) != 1 || !strings.Contains(notified[0].Reason, "output_match: server ready") {
		t.Fatalf("notifications = %+v, want one final-line match", notified)
	}
}

// TestTerminalCatchupRejectsEventsCondition covers spec §7.1: catch-up applies
// ONLY to pure output_match-only and pure progress_interval_ms requests.
// A terminal target carrying events or mixed trigger shapes still fails
// target_terminal (nothing can ever fire) and installs no watch and no
// catch-up. A time field is the same story: catch-up must not swallow a
// request the timer rules would reject, or the model gets a terminal_catchup
// result instead of a correction. A note is NOT a trigger, so it does not
// disqualify a request; see TestTerminalCatchupCarriesTheNote.
func TestTerminalCatchupRejectsEventsCondition(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }
	jobID := terminalShellWithOutput(t, jm, "server ready\n")

	for _, tc := range []struct {
		name string
		args watch.Request
	}{
		{"events only", watch.Request{Target: jobID, Events: []string{"communicate"}}},
		{"output_match plus events", watch.Request{Target: jobID, OutputMatch: "ready", Events: []string{"communicate"}}},
		{"output_match plus progress", watch.Request{Target: jobID, OutputMatch: "ready", ProgressIntervalMS: 1000}},
		{"output_match plus after_seconds", watch.Request{Target: jobID, OutputMatch: "ready", AfterSeconds: 600}},
		{"output_match plus repeat_seconds", watch.Request{Target: jobID, OutputMatch: "ready", RepeatSeconds: 300}},
		{"progress plus events", watch.Request{Target: jobID, ProgressIntervalMS: 1000, Events: []string{"communicate"}}},
		{"progress plus every", watch.Request{Target: jobID, ProgressIntervalMS: 1000, Every: 2}},
		{"progress plus event_filter", watch.Request{Target: jobID, ProgressIntervalMS: 1000, EventFilter: &watch.EventFilter{ToolName: "read_file"}}},
		{"progress plus after_seconds", watch.Request{Target: jobID, ProgressIntervalMS: 1000, AfterSeconds: 600}},
		{"progress plus repeat_seconds", watch.Request{Target: jobID, ProgressIntervalMS: 1000, RepeatSeconds: 300}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(notified)
			res, err := jm.ConfigureWatch(tc.args)
			if err == nil || !strings.Contains(err.Error(), "target_terminal") {
				t.Fatalf("result %+v err %v, want target_terminal", res, err)
			}
			if res.TerminalCatchup || res.Fired {
				t.Fatalf("ineligible terminal request must not catch-up: %+v", res)
			}
			if len(notified) != before {
				t.Fatalf("ineligible terminal request must enqueue nothing; new = %d", len(notified)-before)
			}
		})
	}
}

func TestTerminalCatchupProgressOnlyReturnsTerminalStatus(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		status   jobstore.Status
		reason   string
		exitCode int
		note     string
	}{
		{name: "completed", status: jobstore.StatusCompleted, reason: "exit_zero", exitCode: 0},
		{name: "nonzero", status: jobstore.StatusCommandExitedNonzero, reason: "exit_nonzero", exitCode: 2},
		{name: "completed with note", status: jobstore.StatusCompleted, reason: "exit_zero", exitCode: 0, note: "build check"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jm := newTestJM(t)
			rec, err := createTestShell(jm, createShellOpts{Command: "cargo test"})
			if err != nil {
				t.Fatalf("createShell: %v", err)
			}
			code := tc.exitCode
			if err := jm.Finalize(rec.JobID, tc.status, tc.reason, &code); err != nil {
				t.Fatalf("finalize: %v", err)
			}
			var notified []delivery.JobNotification
			jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

			res, err := jm.ConfigureWatch(watch.Request{
				Target:             rec.JobID,
				ProgressIntervalMS: 180000,
				Note:               tc.note,
			})
			if err != nil {
				t.Fatalf("configureWatch progress terminal catch-up: %v", err)
			}
			if res.Watching || res.Fired || !res.TerminalCatchup {
				t.Fatalf("result = %+v, want watching=false fired=false terminal_catchup=true", res)
			}
			if res.WatchID == "" {
				t.Fatalf("result = %+v, want non-empty watch_id", res)
			}
			if res.Status != string(tc.status) || res.Reason != tc.reason {
				t.Fatalf("status/reason = (%q, %q), want (%q, %q)", res.Status, res.Reason, tc.status, tc.reason)
			}
			if jm.WatchCount() != 0 {
				t.Fatalf("watch count after catch-up = %d, want 0", jm.WatchCount())
			}
			if len(notified) != 0 {
				t.Fatalf("progress terminal catch-up must enqueue no ticks or notifications; got %+v", notified)
			}
			if pending := loadWatchSendRecord(t, jm).Pending; len(pending) != 0 {
				t.Fatalf("progress terminal catch-up must enqueue no watch sends; got %+v", pending)
			}
		})
	}
}

func TestTerminalCatchupProgressOnlyRespectsValidationBoundaries(t *testing.T) {
	t.Parallel()

	t.Run("negative progress interval", func(t *testing.T) {
		t.Parallel()
		jm := newTestJM(t)
		jobID := terminalShellWithOutput(t, jm, "done\n")
		res, err := jm.ConfigureWatch(watch.Request{Target: jobID, ProgressIntervalMS: -1})
		if err == nil || !strings.HasPrefix(err.Error(), "invalid_request:") {
			t.Fatalf("result %+v err %v, want invalid_request", res, err)
		}
		if res.TerminalCatchup || jm.WatchCount() != 0 {
			t.Fatalf("invalid negative interval must not catch up or install watch: %+v", res)
		}
	})

	t.Run("invalid send target", func(t *testing.T) {
		t.Parallel()
		jm := newTestJM(t)
		jobID := terminalShellWithOutput(t, jm, "done\n")
		res, err := jm.ConfigureWatch(watch.Request{
			Target:             jobID,
			ProgressIntervalMS: 5000,
			Send:               &watch.Send{To: "job_not_a_delegate"},
		})
		if err == nil || !strings.HasPrefix(err.Error(), "invalid_request:") {
			t.Fatalf("result %+v err %v, want invalid_request", res, err)
		}
		if res.TerminalCatchup || jm.WatchCount() != 0 {
			t.Fatalf("invalid send target must not catch up or install watch: %+v", res)
		}
	})

	t.Run("missing job", func(t *testing.T) {
		t.Parallel()
		jm := newTestJM(t)
		res, err := jm.ConfigureWatch(watch.Request{Target: "job_missing", ProgressIntervalMS: 5000})
		if !errors.Is(err, watch.ErrTargetNotFound) {
			t.Fatalf("result %+v err %v, want watch.ErrTargetNotFound", res, err)
		}
		if res.TerminalCatchup || jm.WatchCount() != 0 {
			t.Fatalf("missing job must not catch up or install watch: %+v", res)
		}
	})

	t.Run("finalizing job stays target_terminal", func(t *testing.T) {
		t.Parallel()
		jm := newTestJM(t)
		rec, err := createTestShell(jm, createShellOpts{Command: "sleep 1"})
		if err != nil {
			t.Fatalf("createShell: %v", err)
		}
		jm.mu.Lock()
		run := jm.runs.Get(rec.JobID)
		run.Finalize = &job.FinalizeAttempt{Done: make(chan struct{})}
		jm.mu.Unlock()

		res, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, ProgressIntervalMS: 5000})
		if err == nil || !strings.HasPrefix(err.Error(), "target_terminal:") {
			t.Fatalf("result %+v err %v, want target_terminal", res, err)
		}
		if res.TerminalCatchup || jm.WatchCount() != 0 {
			t.Fatalf("finalizing job must not catch up or install watch: %+v", res)
		}
	})
}

func TestTerminalCatchupInstallWatchRaceReturnsCatchup(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	startedAt := jm.Now()
	const jobID = "job_race_terminal"
	if err := jm.appendEvent(jobstore.Event{
		Kind:             jobstore.EventJobStarted,
		TS:               startedAt,
		JobID:            jobID,
		Type:             jobstore.JobShell,
		Status:           jobstore.StatusRunning,
		OwnerSessionID:   jm.SessionID(),
		VisibleToSession: jm.SessionID(),
		StartedAt:        &startedAt,
	}); err != nil {
		t.Fatalf("append start: %v", err)
	}

	res, err := jm.configureWatchWithHooks(
		watch.Request{Target: jobID, ProgressIntervalMS: 180000},
		watchConfigureHooks{
			beforeTargetRevalidate: func(string) {
				endedAt := jm.Now()
				if finishErr := jm.appendEvent(jobstore.Event{
					Kind:    jobstore.EventJobFinished,
					TS:      endedAt,
					JobID:   jobID,
					Status:  jobstore.StatusCommandExitedNonzero,
					Reason:  "exit_nonzero",
					EndedAt: &endedAt,
				}); finishErr != nil {
					t.Fatalf("append finish during race: %v", finishErr)
				}
			},
		},
	)
	if err != nil {
		t.Fatalf("configureWatchWithHooks race: %v", err)
	}
	if res.Watching || res.Fired || !res.TerminalCatchup {
		t.Fatalf("race result = %+v, want watching=false fired=false terminal_catchup=true", res)
	}
	if res.Status != string(jobstore.StatusCommandExitedNonzero) || res.Reason != "exit_nonzero" {
		t.Fatalf("race status/reason = (%q, %q), want (%q, %q)", res.Status, res.Reason, jobstore.StatusCommandExitedNonzero, "exit_nonzero")
	}
	if jm.WatchCount() != 0 {
		t.Fatalf("watch count after race catch-up = %d, want 0", jm.WatchCount())
	}
}

// TestTerminalCatchupNotFoundStillErrors covers spec §7.1: catch-up does not
// swallow target_not_found. An unknown target still fails target_not_found.
func TestTerminalCatchupNotFoundStillErrors(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	res, err := jm.ConfigureWatch(watch.Request{Target: "job_missing", OutputMatch: "ready"})
	if err == nil || !strings.Contains(err.Error(), "target_not_found") {
		t.Fatalf("result %+v err %v, want target_not_found", res, err)
	}
	if res.TerminalCatchup {
		t.Fatalf("not-found must not report terminal_catchup: %+v", res)
	}
}

// TestOutputMatchFiresInsideOneEnormousLine is the incident this scanner exists
// to fix: a job whose output is one 10KB line with no newline in it. The old
// line-assembly matcher dropped any line over its cap, so the watch produced
// zero matches and the caller waited forever. Real store, real append path.
func TestOutputMatchFiresInsideOneEnormousLine(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	if _, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "BUILD_DONE"}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	run, _, _ := jm.RecordForRead(rec.JobID)
	output := run.Output
	blob := strings.Repeat("=", 5000) + "BUILD_DONE" + strings.Repeat("=", 5000)
	for off := 0; off < len(blob); off += 1024 {
		end := min(off+1024, len(blob))
		if _, err := jm.AppendJobOutput(rec.JobID, output, []byte(blob[off:end])); err != nil {
			t.Fatalf("append: %v", err)
		}
	}

	if len(notified) != 1 {
		t.Fatalf("a token inside a 10KB single line fired %d notifications, want 1", len(notified))
	}
	if !strings.Contains(notified[0].Reason, "BUILD_DONE") {
		t.Fatalf("notification reason = %q, want it to carry the match", notified[0].Reason)
	}
}

// TestTerminalCatchupFiresInsideOneEnormousLine is the incident on the TERMINAL
// path: a job that has already finished, whose output is one >4KB line with the
// token buried in it. Catch-up used to scan through the line-based grep, which
// skips any line over its line-byte cap, so the catch-up the docs point agents
// at was exactly as blind as the live watch used to be.
func TestTerminalCatchupFiresInsideOneEnormousLine(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	blob := strings.Repeat("=", 5000) + "BUILD_DONE" + strings.Repeat("=", 5000)
	jobID := terminalShellWithOutput(t, jm, blob)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	res, err := jm.ConfigureWatch(watch.Request{Target: jobID, OutputMatch: "BUILD_DONE"})
	if err != nil {
		t.Fatalf("configureWatch terminal catch-up: %v", err)
	}
	if !res.Fired || !res.TerminalCatchup {
		t.Fatalf("result = %+v, want fired+terminal_catchup for a token inside a 10KB single line", res)
	}
	if len(notified) != 1 {
		t.Fatalf("terminal catch-up fired %d notifications, want exactly 1", len(notified))
	}
	if !strings.Contains(notified[0].Reason, "BUILD_DONE") {
		t.Fatalf("notification reason = %q, want it to carry the match", notified[0].Reason)
	}
}

// TestOutputMatchFiresOnceAcrossAttachStreamAndTerminal pins that the offset
// dedup holds across all three scan paths for the SAME match: the attach-time
// level scan, the live feed that re-scans those bytes inside its window, and the
// job going terminal. One match, one notification, whichever path saw it first.
func TestOutputMatchFiresOnceAcrossAttachStreamAndTerminal(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	run, _, _ := jm.RecordForRead(rec.JobID)
	output := run.Output
	// Pre-watch output holding the match, inside a line longer than the window
	// and with no terminator — every trap at once.
	if _, err := jm.AppendJobOutput(rec.JobID, output, []byte(strings.Repeat("=", 5000)+"BUILD_DONE")); err != nil {
		t.Fatalf("append pre-watch output: %v", err)
	}

	// Attach: the level scan sees the already-retained match and fires once.
	if _, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "BUILD_DONE"}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	if len(notified) != 1 {
		t.Fatalf("attach scan fired %d notifications, want 1", len(notified))
	}

	// Live: more output arrives on the same never-terminated line, so the window
	// re-scans the already-fired bytes. It must not fire again.
	if _, err := jm.AppendJobOutput(rec.JobID, output, []byte(strings.Repeat("=", 100))); err != nil {
		t.Fatalf("append live output: %v", err)
	}
	if len(notified) != 1 {
		t.Fatalf("live feed re-fired the attach-scanned match: %+v", notified)
	}

	// Terminal: the watch expires. The match must not be replayed.
	code := 0
	if err := jm.Finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	for _, n := range notified[1:] {
		if strings.Contains(n.Reason, "BUILD_DONE") {
			t.Fatalf("terminal path replayed the match: %+v", notified)
		}
	}
}

// TestOutputMatchWatchOnJobWithNoOutputStoreIsLoud covers Step 3: a watchable
// running job whose output store is missing cannot be level-checked at all.
// isWatchableConcreteJobLocked only requires the job to be live and non-terminal,
// so run.Output == nil is reachable — and it used to be a silent no-fire, leaving
// a watch that looks armed but can never see the output already produced. It now
// tells the caller.
func TestOutputMatchWatchOnJobWithNoOutputStoreIsLoud(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, _ := createTestShell(jm, createShellOpts{Command: "sleep 30"})
	jm.mu.Lock()
	run := jm.runs.Get(rec.JobID)
	output := run.Output
	run.Output = nil
	jm.mu.Unlock()
	// Put the store back before teardown: the job still has to finalize normally.
	t.Cleanup(func() {
		jm.mu.Lock()
		if run := jm.runs.Get(rec.JobID); run != nil {
			run.Output = output
		}
		jm.mu.Unlock()
		finishRunningTestJob(t, jm, rec.JobID)
	})

	res, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "READY"})
	if err != nil {
		t.Fatalf("configure: %v", err)
	}
	// The watch still installs and stays live — only the level-trigger is lost.
	if !res.Watching {
		t.Fatalf("result = %+v, want the watch installed despite the unscannable target", res)
	}
	if res.Fired {
		t.Fatalf("result = %+v, want fired=false when the attach scan could not run", res)
	}
	if len(notified) != 1 || !strings.Contains(notified[0].Reason, "output_match attach scan skipped") {
		t.Fatalf("notifications = %+v, want one attach-scan-skipped warning", notified)
	}
}

// storeEventKinds returns the kinds of every event journaled in jm's store.
func storeEventKinds(t *testing.T, jm *Manager) []jobstore.EventKind {
	t.Helper()
	stored, err := jm.Store().LoadEvents()
	if err != nil {
		t.Fatal(err)
	}
	kinds := make([]jobstore.EventKind, 0, len(stored))
	for _, event := range stored {
		kinds = append(kinds, event.Kind)
	}
	return kinds
}

func countEventKind(kinds []jobstore.EventKind, want jobstore.EventKind) int {
	n := 0
	for _, kind := range kinds {
		if kind == want {
			n++
		}
	}
	return n
}

// An output_match watch on a running job whose retained output cannot be read
// still installs and stays live, because the live feed will see later output.
// Only the level check for output that already exists is lost, and the watcher
// is told once instead of seeing a watch that looks armed.
func TestOutputMatchWatchOnJobWithUnreadableOutputInstallsAndWarns(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }
	rec, err := createTestShell(jm, createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, jm, rec.JobID) })
	if err := os.Remove(rec.OutputPath); err != nil {
		t.Fatal(err)
	}

	res, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "hit"})
	if err != nil {
		t.Fatalf("configureWatch: %v, want the watch installed despite the unreadable output", err)
	}
	if !res.Watching || res.Fired {
		t.Fatalf("result = %+v, want a live watch that did not fire", res)
	}
	if jm.WatchCount() != 1 {
		t.Fatalf("live watches = %d, want the one just installed", jm.WatchCount())
	}
	if len(notified) != 1 || notified[0].JobID != rec.JobID {
		t.Fatalf("notifications = %+v, want exactly one warning about the watched job", notified)
	}
}

// A catch-up on an already-finished job that cannot be served reports the
// failure to the caller and leaves nothing behind: no watch is registered, no
// watch notice is raised.
func TestTerminalCatchupFaultRegistersNoWatchAndNotifiesNoOne(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		args func(jobID string) watch.Request
		is   error
		code string
	}{
		{"retained output is gone", func(jobID string) watch.Request { return watch.Request{Target: jobID, OutputMatch: "hit"} }, os.ErrNotExist, ""},
		{"invalid output_match pattern", func(jobID string) watch.Request { return watch.Request{Target: jobID, OutputMatch: "["} }, nil, "invalid_request:"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jm := newTestJM(t)
			var notified []delivery.JobNotification
			jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }
			const jobID = "job_finished_without_output"
			journalFinishedJob(t, jm, jobID, filepath.Join(t.TempDir(), "gone.log"), 3)

			res, err := jm.ConfigureWatch(tc.args(jobID))
			if err == nil {
				t.Fatalf("configureWatch = %+v, want the catch-up failure", res)
			}
			if tc.is != nil && !errors.Is(err, tc.is) {
				t.Fatalf("error = %v, want %v", err, tc.is)
			}
			if !strings.HasPrefix(err.Error(), tc.code) {
				t.Fatalf("error = %v, want code %q", err, tc.code)
			}
			if res.Watching || res.Fired || jm.WatchCount() != 0 {
				t.Fatalf("result = %+v with %d live watches, want nothing installed", res, jm.WatchCount())
			}
			if n := countEventKind(storeEventKinds(t, jm), jobstore.EventWatchRegistered); n != 0 {
				t.Fatalf("journaled %d watch registrations for a failed catch-up", n)
			}
			if len(notified) != 0 {
				t.Fatalf("notifications = %+v, want none", notified)
			}
		})
	}
}

// Completing the expiry of a finished job's watches only tears down the watch
// objects it was handed. When the key has meanwhile been taken over by a
// replacement watch, that watch stays installed and nothing is recorded or
// announced for it.
func TestCompleteExpiredJobWatchesLeavesAReplacementInstalled(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	key := watchKey{VisibleSessionID: jm.SessionID(), Target: "job_x"}
	expired := &watchConfig{target: "job_x", watchID: "wch_expired"}
	replacement := &watchConfig{target: "job_x", watchID: "wch_replacement"}

	jm.mu.Lock()
	jm.watches.Put(key, replacement)
	notices, deliveries := jm.completeExpiredJobWatchesLocked("job_x", []expiredJobWatch{{key: key, cfg: expired}}, nil)
	live := jm.watches.Get(key)
	recorded := len(jm.watchHistory)
	jm.mu.Unlock()

	if live != replacement {
		t.Fatalf("watch at the key = %p, want the replacement %p to stay installed", live, replacement)
	}
	if len(notices) != 0 || len(deliveries) != 0 || recorded != 0 {
		t.Fatalf("replacement produced %d notices, %d deliveries, %d history entries, want none", len(notices), len(deliveries), recorded)
	}

	// The same call tears the watch down when it is still the one installed.
	jm.mu.Lock()
	jm.watches.Put(key, expired)
	notices, _ = jm.completeExpiredJobWatchesLocked("job_x", []expiredJobWatch{{key: key, cfg: expired}}, nil)
	live = jm.watches.Get(key)
	recorded = len(jm.watchHistory)
	jm.mu.Unlock()
	if live != nil || recorded != 1 || len(notices) != 1 {
		t.Fatalf("installed expired watch: live=%v history=%d notices=%d, want it removed, recorded and announced", live, recorded, len(notices))
	}
}

// A send watch whose attach scan finds the pattern already printed counts that
// as the watch's fire: it stays installed, and it no longer reads as a watch
// that has yet to see its condition.
func TestAttachScanSendFireCountsAsAFireAndKeepsTheWatchLive(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.enqueue = func(delivery.JobNotification) {}
	rec, err := createTestShell(jm, createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, jm, rec.JobID) })
	run, _, _ := jm.RecordForRead(rec.JobID)
	if _, err := jm.AppendJobOutput(rec.JobID, run.Output, []byte("ready\n")); err != nil {
		t.Fatal(err)
	}

	res, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready", Send: &watch.Send{To: watch.Caller}})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Watching || !res.Fired {
		t.Fatalf("result = %+v, want a live watch that fired", res)
	}
	if jm.WatchCount() != 1 || jm.HasLiveUnfiredWatchOnTarget(rec.JobID) {
		t.Fatalf("live watches = %d, unfired = %v, want one live watch that has fired", jm.WatchCount(), jm.HasLiveUnfiredWatchOnTarget(rec.JobID))
	}
}

// newOutputWatchManager returns a job manager whose shell records never launch
// a process: createShell journals the record and opens its output file, and
// the tests append the output they want watched.
func newOutputWatchManager(t *testing.T) *Manager {
	t.Helper()
	jm := newTestJM(t)
	t.Cleanup(func() {
		jm.AbandonRunningJobs()
		_ = jm.Close()
	})
	return jm
}

func createJobWithOutput(t *testing.T, jm *Manager, output string) *jobstore.JobRecord {
	t.Helper()
	rec, err := createTestShell(jm, createShellOpts{Command: "watch attach fixture"})
	if err != nil {
		t.Fatalf("create fixture shell: %v", err)
	}
	run, _, _ := jm.RecordForRead(rec.JobID)
	if run == nil || run.Output == nil {
		t.Fatalf("fixture job %q has no running output", rec.JobID)
	}
	if _, err := jm.AppendJobOutput(rec.JobID, run.Output, []byte(output)); err != nil {
		t.Fatalf("append fixture output: %v", err)
	}
	return rec
}

func countNotificationsMentioning(notifications []delivery.JobNotification, text string) int {
	count := 0
	for _, notification := range notifications {
		if strings.Contains(notification.Reason, text) {
			count++
		}
	}
	return count
}

// Attaching an output_match watch scans the output that already exists and
// fires once for the last match. It does not replay the earlier matches, and
// later output fires the watch again exactly once per new match.
func TestOutputMatchAttachFiresOnceForTheLastExistingMatch(t *testing.T) {
	jm := newOutputWatchManager(t)
	var notifications []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notifications = append(notifications, n) }

	rec := createJobWithOutput(t, jm, "noise\nneedle first\nneedle final\n")
	result, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "needle"})
	if err != nil {
		t.Fatalf("configure attach watch: %v", err)
	}
	if !result.Watching || !result.Fired {
		t.Fatalf("attach result = %+v, want a live watch that fired", result)
	}
	if len(notifications) != 1 || countNotificationsMentioning(notifications, "needle final") != 1 {
		t.Fatalf("attach notifications = %+v, want one notification for the last match", notifications)
	}

	run, _, _ := jm.RecordForRead(rec.JobID)
	if _, err := jm.AppendJobOutput(rec.JobID, run.Output, []byte("needle live\n")); err != nil {
		t.Fatalf("append live output: %v", err)
	}
	if len(notifications) != 2 || countNotificationsMentioning(notifications, "needle live") != 1 {
		t.Fatalf("live notifications = %+v, want exactly one new match", notifications)
	}
}

// An attach-time match on a watch with a send sidecar leaves one pending
// delivery for the caller, carrying the matched output.
func TestOutputMatchAttachWithSendLeavesOnePendingDelivery(t *testing.T) {
	jm := newOutputWatchManager(t)
	rec := createJobWithOutput(t, jm, "before\nneedle sidecar\n")
	result, err := jm.ConfigureWatch(watch.Request{
		Target:      rec.JobID,
		OutputMatch: "needle",
		Send:        &watch.Send{To: watch.Caller},
	})
	if err != nil {
		t.Fatalf("configure sidecar attach watch: %v", err)
	}
	if !result.Watching || !result.Fired {
		t.Fatalf("sidecar attach result = %+v, want a live watch that fired", result)
	}
	pending := jm.PendingWatchSendDeliveries()
	if len(pending) != 1 || pending[0].State.Key.ResolvedSendTo != watch.Caller || !strings.Contains(pending[0].State.TriggerReason, "needle sidecar") {
		t.Fatalf("pending deliveries = %+v, want one for the caller carrying the match", pending)
	}
}

// Watching a job that has already finished catches up once from its retained
// output and installs no live watch. With a send sidecar the catch-up leaves
// its delivery pending for the caller.
func TestOutputMatchOnAFinishedJobCatchesUpWithoutInstallingAWatch(t *testing.T) {
	jm := newOutputWatchManager(t)
	var notifications []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notifications = append(notifications, n) }
	rec := createJobWithOutput(t, jm, "terminal needle-done")
	if err := jm.Finalize(rec.JobID, jobstore.StatusCompleted, "fixture complete", nil); err != nil {
		t.Fatalf("finalize fixture: %v", err)
	}

	result, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "needle"})
	if err != nil {
		t.Fatalf("configure terminal catch-up: %v", err)
	}
	if result.Watching || !result.TerminalCatchup || !result.Fired || result.Status != string(jobstore.StatusCompleted) {
		t.Fatalf("terminal catch-up result = %+v", result)
	}
	if len(notifications) == 0 || !strings.Contains(notifications[len(notifications)-1].Reason, "terminal needle-done") {
		t.Fatalf("terminal catch-up notifications = %+v, want the matched output", notifications)
	}
	if jm.WatchCount() != 0 {
		t.Fatalf("terminal catch-up left %d live watches", jm.WatchCount())
	}

	sendResult, err := jm.ConfigureWatch(watch.Request{
		Target:      rec.JobID,
		OutputMatch: "needle",
		Send:        &watch.Send{To: watch.Caller},
	})
	if err != nil {
		t.Fatalf("configure terminal sidecar catch-up: %v", err)
	}
	if sendResult.Watching || !sendResult.TerminalCatchup || !sendResult.Fired {
		t.Fatalf("terminal sidecar catch-up result = %+v", sendResult)
	}
	pending := jm.PendingWatchSendDeliveries()
	if len(pending) != 1 || pending[0].State.Key.ResolvedSendTo != watch.Caller {
		t.Fatalf("terminal sidecar pending = %+v, want one delivery for the caller", pending)
	}
}

// A match that is not newline-terminated still fires at attach time. When the
// job later finishes, the terminal flush does not deliver those bytes a second
// time, and the finished job keeps no live watch.
func TestOutputMatchWithoutNewlineFiresAtAttachAndIsNotReplayedAtFinish(t *testing.T) {
	jm := newOutputWatchManager(t)
	var notifications []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notifications = append(notifications, n) }
	rec := createJobWithOutput(t, jm, "unterminated needle flush")

	result, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "needle"})
	if err != nil {
		t.Fatalf("configure watch: %v", err)
	}
	if !result.Watching || !result.Fired {
		t.Fatalf("unterminated attach result = %+v, want a live watch that fired", result)
	}
	if got := countNotificationsMentioning(notifications, "needle flush"); got != 1 {
		t.Fatalf("attach notifications = %+v, want one match", notifications)
	}

	if err := jm.Finalize(rec.JobID, jobstore.StatusCompleted, "fixture complete", nil); err != nil {
		t.Fatalf("finalize fixture: %v", err)
	}
	if got := countNotificationsMentioning(notifications, "needle flush"); got != 1 {
		t.Fatalf("notifications after finish = %+v, want no replay of the match", notifications)
	}
	if jm.WatchCount() != 0 {
		t.Fatalf("finished job retained %d live watches", jm.WatchCount())
	}
}

// --- moved from job_watch_guards_test.go ---

func TestWatchSendDeliveredLockedFlipsOnSettle(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	pre := jm.watchSendDelivered("wd_1")
	if pre {
		t.Fatal("watchSendDelivered(\"wd_1\") = true before settle, want false")
	}

	cfg := &watchConfig{}
	state := jobstore.WatchSendState{
		Key:        jobstore.WatchSendKey{VisibleSessionID: jm.SessionID()},
		DeliveryID: "wd_1",
	}
	if err := jm.settleWatchSendDelivered(cfg, state); err != nil {
		t.Fatal(err)
	}

	post := jm.watchSendDelivered("wd_1")
	unknown := jm.watchSendDelivered("wd_missing")
	if !post {
		t.Fatal("watchSendDelivered(\"wd_1\") = false after settle, want true")
	}
	if unknown {
		t.Fatal("watchSendDelivered(\"wd_missing\") = true, want false for unknown id")
	}
}

func TestClassifySelfInfluenceLocked(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	cases := []struct {
		name      string
		delivered map[string]struct{}
		cfg       *watchConfig
		p         *provenance.Causal
		want      selfInfluence
	}{
		{
			name:      "not self-influenced",
			delivered: map[string]struct{}{},
			cfg:       &watchConfig{watchID: "w1", generation: "g1"},
			p: &provenance.Causal{
				WatchKeys: []provenance.WatchKey{{WatchID: "w2", WatchGeneration: "g9"}},
				Chain:     []provenance.Entry{{Kind: "watch", WatchID: "w2", WatchGeneration: "g9", DeliveryID: "wd_other"}},
			},
			want: selfInfluence{self: false, gradientDepth: 0, fuseDepth: 0, truncated: false},
		},
		{
			name:      "one delivered prior same generation",
			delivered: map[string]struct{}{"wd_1": {}},
			cfg:       &watchConfig{watchID: "w1", generation: "g1"},
			p: &provenance.Causal{
				WatchKeys: []provenance.WatchKey{{WatchID: "w1", WatchGeneration: "g1"}},
				Chain:     []provenance.Entry{{Kind: "watch", WatchID: "w1", WatchGeneration: "g1", DeliveryID: "wd_1"}},
			},
			want: selfInfluence{self: true, gradientDepth: 1, fuseDepth: 1, truncated: false},
		},
		{
			name:      "cross-generation scopes differ",
			delivered: map[string]struct{}{"wd_1": {}, "wd_2": {}},
			cfg:       &watchConfig{watchID: "w1", generation: "g2"},
			p: &provenance.Causal{
				WatchKeys: []provenance.WatchKey{
					{WatchID: "w1", WatchGeneration: "g1"},
					{WatchID: "w1", WatchGeneration: "g2"},
				},
				Chain: []provenance.Entry{
					{Kind: "watch", WatchID: "w1", WatchGeneration: "g1", DeliveryID: "wd_1"},
					{Kind: "watch", WatchID: "w1", WatchGeneration: "g2", DeliveryID: "wd_2"},
				},
			},
			want: selfInfluence{self: true, gradientDepth: 1, fuseDepth: 2, truncated: false},
		},
		{
			name:      "coalesced-away prior excluded",
			delivered: map[string]struct{}{"wd_survivor": {}},
			cfg:       &watchConfig{watchID: "w1", generation: "g1"},
			p: &provenance.Causal{
				WatchKeys: []provenance.WatchKey{{WatchID: "w1", WatchGeneration: "g1"}},
				Chain: []provenance.Entry{
					{Kind: "watch", WatchID: "w1", WatchGeneration: "g1", DeliveryID: "wd_survivor"},
					{Kind: "watch", WatchID: "w1", WatchGeneration: "g1", DeliveryID: "wd_coalesced"},
				},
			},
			want: selfInfluence{self: true, gradientDepth: 1, fuseDepth: 1, truncated: false},
		},
		{
			name:      "truncated backstop",
			delivered: map[string]struct{}{},
			cfg:       &watchConfig{watchID: "w1", generation: "g1"},
			p: &provenance.Causal{
				WatchKeys:      []provenance.WatchKey{{WatchID: "w1", WatchGeneration: "g1"}},
				Chain:          []provenance.Entry{},
				ChainTruncated: true,
			},
			want: selfInfluence{self: true, gradientDepth: 0, fuseDepth: 0, truncated: true},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			jm.mu.Lock()
			for id := range tc.delivered {
				jm.watchSends.MarkDelivered(id)
			}
			got := jm.classifySelfInfluenceLocked(tc.cfg, tc.p)
			jm.mu.Unlock()
			if got != tc.want {
				t.Fatalf("classifySelfInfluenceLocked = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestRecordWatchSendRunawayFuse covers the circuit-breaker fuse core: a send
// whose carried fuseDepth is below the runaway threshold persists as pending
// with its depth stamped on the durable state, while a send at/over the
// threshold is dropped as a runaway (persist-then-drop, mirroring the
// unresolvable-target drop) carrying DiagnosticReason "runaway".
func TestRecordWatchSendRunawayFuse(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	installWatchBelowValidation(t, jm, watch.Request{Target: "caller", Events: []string{"assistant.message"}, Send: &watch.Send{To: "dlg_obs"}})
	cfg := onlyWatchConfigForTest(t, jm)

	build := func(fuseDepth int) watchSendDelivery {
		jm.mu.Lock()
		d := jm.watchSendSnapshot(cfg, "caller", "test", events.SessionEvent{SessionID: jm.SessionID()})
		jm.mu.Unlock()
		d.fuseDepth = fuseDepth
		return d
	}

	// Below threshold: persists pending, depth stamped through.
	state, _, ok, err := jm.recordWatchSend(build(runawaySelfInfluenceDepth - 1))
	if err != nil || !ok {
		t.Fatalf("shallow send should persist: ok=%v err=%v", ok, err)
	}
	if state.SelfInfluenceDepth != runawaySelfInfluenceDepth-1 {
		t.Fatalf("SelfInfluenceDepth=%d, want %d", state.SelfInfluenceDepth, runawaySelfInfluenceDepth-1)
	}

	// At threshold: dropped as runaway (ok=false, no error). A fresh delivery
	// (new updateSeq) so it is the current pending.
	_, _, ok, err = jm.recordWatchSend(build(runawaySelfInfluenceDepth))
	if err != nil {
		t.Fatalf("runaway drop should not error: %v", err)
	}
	if ok {
		t.Fatal("send at runaway depth must be dropped (ok=false)")
	}

	var droppedReason string
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Kind == jobstore.EventWatchSendDropped && event.WatchSend != nil {
			droppedReason = event.WatchSend.DiagnosticReason
		}
	}
	if droppedReason != "runaway" {
		t.Fatalf("dropped reason = %q, want %q", droppedReason, "runaway")
	}
}

// TestSelfInfluenceNotice covers the breaker's worker-facing wording: empty when
// the delivery is not self-influenced, a terse "responded to your last message"
// line when shallow, a pointed "~N exchanges deep ... disengaging" line as the
// loop tightens, and the depth-less "many exchanges deep" line when the chain
// truncated (so the exact depth is unknown). Every non-empty line is wrapped in a
// <system-reminder> so the worker reads it as machinery, not as the watcher.
func TestSelfInfluenceNotice(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		self          bool
		gradientDepth int
		truncated     bool
		wantEmpty     bool
		wantContains  []string
		wantAbsent    []string
	}{
		{
			name:      "not self-influenced is empty",
			self:      false,
			wantEmpty: true,
		},
		{
			name:         "shallow depth 0 is terse",
			self:         true,
			wantContains: []string{"<system-reminder>", "</system-reminder>", "responded to your last message"},
		},
		{
			name:          "shallow depth 1 is terse",
			self:          true,
			gradientDepth: 1,
			wantContains:  []string{"<system-reminder>", "responded to your last message"},
		},
		{
			name:          "deeper depth is pointed with number",
			self:          true,
			gradientDepth: 3,
			wantContains:  []string{"<system-reminder>", "~3", "disengaging"},
		},
		{
			name:         "truncated is pointed without number",
			self:         true,
			truncated:    true,
			wantContains: []string{"<system-reminder>", "many exchanges deep", "disengaging"},
			wantAbsent:   []string{"~"},
		},
		{
			name:          "truncated overrides a known depth (no number)",
			self:          true,
			gradientDepth: 5,
			truncated:     true,
			wantContains:  []string{"many exchanges deep"},
			wantAbsent:    []string{"~5", "~"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := selfInfluenceNotice(tc.self, tc.gradientDepth, tc.truncated)
			if tc.wantEmpty {
				if got != "" {
					t.Fatalf("want empty, got %q", got)
				}
				return
			}
			for _, want := range tc.wantContains {
				if !strings.Contains(got, want) {
					t.Fatalf("notice missing %q:\n%s", want, got)
				}
			}
			for _, absent := range tc.wantAbsent {
				if strings.Contains(got, absent) {
					t.Fatalf("notice should not contain %q:\n%s", absent, got)
				}
			}
		})
	}
}

// TestSnapshotWatchSendFrameAddsSelfInfluenceNotice guards that a self-influenced
// send delivery gets the breaker's <system-reminder> line prepended to its frame
// (while the normal watch-frame body survives), and that a delivery that is not
// self-influenced carries no such line.
func TestSnapshotWatchSendFrameAddsSelfInfluenceNotice(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	installWatchBelowValidation(t, jm, watch.Request{Target: "caller", Events: []string{"assistant.message"}, Send: &watch.Send{To: "dlg_obs"}})
	cfg := onlyWatchConfigForTest(t, jm)

	build := func() watchSendDelivery {
		jm.mu.Lock()
		d := jm.watchSendSnapshot(cfg, "caller", "test", events.SessionEvent{SessionID: jm.SessionID()})
		jm.mu.Unlock()
		return d
	}

	self := build()
	self.selfInfluence = true
	self.gradientDepth = 1
	self = jm.snapshotWatchSendFrame(self)
	if !strings.HasPrefix(self.frame, "<system-reminder>") {
		t.Fatalf("self-influenced frame should begin with the breaker line:\n%s", self.frame)
	}
	if !strings.Contains(self.frame, "responded to your last message") {
		t.Fatalf("self-influenced frame missing the breaker notice:\n%s", self.frame)
	}
	if !strings.Contains(self.frame, "Watch frame") {
		t.Fatalf("self-influenced frame dropped the normal body:\n%s", self.frame)
	}

	plain := build()
	plain.selfInfluence = false
	plain = jm.snapshotWatchSendFrame(plain)
	if strings.Contains(plain.frame, "<system-reminder>") {
		t.Fatalf("non-self-influenced frame should carry no breaker line:\n%s", plain.frame)
	}
	if !strings.Contains(plain.frame, "Watch frame") {
		t.Fatalf("non-self-influenced frame missing the normal body:\n%s", plain.frame)
	}
}

// TestRecordWatchSendRunawayFuseSeesCoalescedDepth: coalescing unions the
// superseded pending's provenance into the survivor, so the runaway fuse must
// run against the UNIONED ancestry, not the latest trigger's own stamp — two
// below-threshold sends for the same key whose delivered same-watch priors are
// disjoint can cross the threshold only in union.
func TestRecordWatchSendRunawayFuseSeesCoalescedDepth(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	installWatchBelowValidation(t, jm, watch.Request{Target: "caller", Events: []string{"assistant.message"}, Send: &watch.Send{To: "dlg_obs"}})
	cfg := onlyWatchConfigForTest(t, jm)

	// Half the threshold of delivered priors on each branch, disjoint IDs.
	half := runawaySelfInfluenceDepth / 2
	branch := func(prefix string) *provenance.Causal {
		p := &provenance.Causal{WatchKeys: []provenance.WatchKey{{WatchID: cfg.watchID, WatchGeneration: cfg.generation}}}
		jm.mu.Lock()
		for i := range half {
			id := prefix + string(rune('0'+i))
			p.Chain = append(p.Chain, provenance.Entry{Kind: "watch", WatchID: cfg.watchID, WatchGeneration: cfg.generation, DeliveryID: id})
			jm.watchSends.MarkDelivered(id)
		}
		jm.mu.Unlock()
		return p
	}

	build := func(p *provenance.Causal) watchSendDelivery {
		jm.mu.Lock()
		d := jm.watchSendSnapshot(cfg, "caller", "test", events.SessionEvent{SessionID: jm.SessionID(), Provenance: p})
		c := jm.classifySelfInfluenceLocked(cfg, p)
		jm.mu.Unlock()
		return d.withSelfInfluence(c)
	}

	// First send: depth = half, persists.
	_, _, ok, err := jm.recordWatchSend(build(branch("wa_")))
	if err != nil || !ok {
		t.Fatalf("first send should persist: ok=%v err=%v", ok, err)
	}

	// Second send for the same key, disjoint priors: its own depth is also
	// half, but the coalesced union reaches the threshold — dropped as runaway.
	_, _, ok, err = jm.recordWatchSend(build(branch("wb_")))
	if err != nil {
		t.Fatalf("coalesced runaway drop should not error: %v", err)
	}
	if ok {
		t.Fatal("coalesced union at runaway depth must be dropped (ok=false)")
	}
	var dropped *jobstore.WatchSendState
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Kind == jobstore.EventWatchSendDropped && event.WatchSend != nil {
			dropped = event.WatchSend
		}
	}
	if dropped == nil || dropped.DiagnosticReason != "runaway" {
		t.Fatalf("dropped state = %+v, want runaway drop", dropped)
	}
	// The recorded drop must carry the COALESCED evidence: both branches'
	// delivered priors and the union depth that tripped the fuse.
	if dropped.SelfInfluenceDepth != runawaySelfInfluenceDepth {
		t.Fatalf("dropped SelfInfluenceDepth = %d, want union depth %d", dropped.SelfInfluenceDepth, runawaySelfInfluenceDepth)
	}
	ids := map[string]bool{}
	if dropped.Provenance != nil {
		for _, e := range dropped.Provenance.Chain {
			ids[e.DeliveryID] = true
		}
	}
	if !ids["wa_0"] || !ids["wb_0"] {
		t.Fatalf("dropped provenance chain %v must carry both coalesced branches (wa_*, wb_*)", ids)
	}
}

// TestClassifySelfInfluenceRecreatedWatchStartsFresh: a watch re-created on
// the same key (replaced with a changed config, or cleared and configured
// again) mints a fresh watchID and starts fresh — fuseDepth counts only the
// delivered priors of the CURRENT identity, never the predecessor's.
func TestClassifySelfInfluenceRecreatedWatchStartsFresh(t *testing.T) {
	t.Parallel()
	// Built fresh per call: configureWatch writes through args.Send, and the
	// subtests run in parallel.
	newArgs := func() watch.Request {
		return watch.Request{
			Target: "caller",
			Events: []string{"job.notification"},
			Note:   "v1",
			Send:   &watch.Send{To: watch.Caller},
		}
	}
	recreates := map[string]func(t *testing.T, jm *Manager, oldID string){
		"replaced": func(t *testing.T, jm *Manager, _ string) {
			replaced := newArgs()
			replaced.Note = "v2 changed"
			if _, err := jm.ConfigureWatch(replaced); err != nil {
				t.Fatalf("configure v2 (replace): %v", err)
			}
		},
		"cleared and recreated": func(t *testing.T, jm *Manager, oldID string) {
			if _, err := jm.ClearWatchByID(oldID); err != nil {
				t.Fatalf("clear: %v", err)
			}
			if _, err := jm.ConfigureWatch(newArgs()); err != nil {
				t.Fatalf("recreate: %v", err)
			}
		},
	}
	for name, recreate := range recreates {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			jm := newTestJM(t)
			if _, err := jm.ConfigureWatch(newArgs()); err != nil {
				t.Fatalf("configure v1: %v", err)
			}
			oldCfg := onlyWatchConfigForTest(t, jm)
			oldID, oldGen := oldCfg.watchID, oldCfg.generation
			recreate(t, jm, oldID)
			cfg := onlyWatchConfigForTest(t, jm)
			if cfg.watchID == oldID {
				t.Fatal("test premise broken: re-create did not mint a fresh watchID")
			}

			// An event descending from two delivered priors of the OLD identity
			// and one delivered prior of the re-created watch.
			p := &provenance.Causal{
				WatchKeys: []provenance.WatchKey{
					{WatchID: oldID, WatchGeneration: oldGen},
					{WatchID: cfg.watchID, WatchGeneration: cfg.generation},
				},
				Chain: []provenance.Entry{
					{Kind: "watch", WatchID: oldID, WatchGeneration: oldGen, DeliveryID: "wd_old1"},
					{Kind: "watch", WatchID: oldID, WatchGeneration: oldGen, DeliveryID: "wd_old2"},
					{Kind: "watch", WatchID: cfg.watchID, WatchGeneration: cfg.generation, DeliveryID: "wd_new1"},
				},
			}
			jm.mu.Lock()
			for _, id := range []string{"wd_old1", "wd_old2", "wd_new1"} {
				jm.watchSends.MarkDelivered(id)
			}
			got := jm.classifySelfInfluenceLocked(cfg, p)
			jm.mu.Unlock()

			if got.fuseDepth != 1 {
				t.Fatalf("fuseDepth = %d, want 1 (only the re-created watch's own delivered priors count)", got.fuseDepth)
			}
			if got.gradientDepth != 1 {
				t.Fatalf("gradientDepth = %d, want 1 (gradient stays scoped to the current identity)", got.gradientDepth)
			}
		})
	}
}

// TestRecordWatchSendRunawayFuseSeesEveryExchangeAcrossCoalescing: a busy
// receiver coalesces many matches into each frame it finally takes, so one
// frame stands for a whole exchange and the superseded frames never deliver.
// The fuse must still reach the cap: the superseded frames' fire entries can
// never count toward it (SelfInfluenceDepth counts delivered priors only), and
// spending the record's bounded ancestry on them evicts the delivered
// ancestors, leaving the fuse below the cap while the loop runs on.
//
// Both rails carry the same loop. A loose receiver holds nothing between
// matches; a stable receiver takes a delivery receipt for every frame when its
// pending state lands, and coalescing releases the superseded frame's receipt
// as it installs the survivor. That receipt is enqueue bookkeeping, not
// delivery evidence, so it must not keep a dead fire in the ancestry either.
func TestSelfDeliveryWatchShapesInstall(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		build func(t *testing.T, jm *Manager) watch.Request
	}{
		{
			name: "notify_self_assistant_tool",
			build: func(*testing.T, *Manager) watch.Request {
				return watch.Request{Target: "caller", Events: []string{"assistant.tool"}}
			},
		},
		{
			name: "send_to_self_incident_shape",
			build: func(*testing.T, *Manager) watch.Request {
				return watch.Request{Target: "caller", Events: []string{"assistant.tool"}, Send: &watch.Send{To: "caller"}}
			},
		},
		{
			name: "every_derived_single_kind_to_self",
			build: func(*testing.T, *Manager) watch.Request {
				return watch.Request{Target: "caller", Events: []string{"assistant.tool"}, Every: 2, Send: &watch.Send{To: "caller"}}
			},
		},
		{
			name: "job_target_self_kind_to_caller",
			build: func(t *testing.T, jm *Manager) watch.Request {
				rec, err := createTestShell(jm, createShellOpts{Command: "x"})
				if err != nil {
					t.Fatalf("createShell: %v", err)
				}
				return watch.Request{Target: rec.JobID, Events: []string{"assistant.tool"}, Send: &watch.Send{To: "caller"}}
			},
		},
		{
			name: "wildcard_send_to_self",
			build: func(*testing.T, *Manager) watch.Request {
				return watch.Request{Target: "caller", Events: []string{"*"}, Send: &watch.Send{To: "caller"}}
			},
		},
		{
			name: "wildcard_notify_self",
			build: func(*testing.T, *Manager) watch.Request {
				return watch.Request{Target: "caller", Events: []string{"*"}}
			},
		},
		{
			name: "communicate_notify_self",
			build: func(*testing.T, *Manager) watch.Request {
				return watch.Request{Target: "caller", Events: []string{"communicate"}}
			},
		},
		{
			name: "job_notification_self_watch",
			build: func(*testing.T, *Manager) watch.Request {
				return watch.Request{Target: "caller", Events: []string{"job.notification"}}
			},
		},
		{
			name: "output_match_only_to_caller",
			build: func(t *testing.T, jm *Manager) watch.Request {
				rec, err := createTestShell(jm, createShellOpts{Command: "x"})
				if err != nil {
					t.Fatalf("createShell: %v", err)
				}
				return watch.Request{Target: rec.JobID, OutputMatch: "ready", Send: &watch.Send{To: "caller"}}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			jm := newTestJM(t)
			t.Cleanup(func() { _ = jm.Close() })
			jm.enqueue = func(delivery.JobNotification) {}
			args := tt.build(t, jm)
			res, err := jm.ConfigureWatch(args)
			if err != nil {
				t.Fatalf("configureWatch(%+v) = %v, want install under the breaker policy", args, err)
			}
			if jm.WatchCount() == 0 {
				t.Fatalf("watch was not installed; watchCount = 0, result = %+v", res)
			}
		})
	}
}

// TestEventWatchDeliversWatchOriginatedSubagentEventsClassified covers the
// breaker policy on the job.notification rail: an event whose provenance already
// carries THIS watch's (watch_id, generation) key is the watch's own downstream
// echo — delivered (not suppressed) and classified self-influenced, recording a
// pending send like any other fire. The runaway fuse, proven elsewhere, bounds a
// runaway.
func TestEventWatchDeliversWatchOriginatedSubagentEventsClassified(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	installWatchBelowValidation(t, jm, watch.Request{
		Target: "caller",
		Events: []string{"job.notification"},
		Send:   &watch.Send{To: "dlg_obs"},
	})
	cfg := onlyWatchConfigForTest(t, jm)

	ownEcho := events.SessionEvent{
		Kind:       events.EventJobFinished,
		SessionID:  jm.SessionID(),
		Data:       events.JobFinishedData{JobID: "job_obs", JobType: "delegate", Status: "completed"},
		Provenance: provenance.WithWatch(nil, cfg.watchID, cfg.generation, "wd_echo", jm.SessionID(), "caller"),
	}
	jm.OnSessionEvent(ownEcho)
	if pending := loadWatchSendRecord(t, jm).Pending; len(pending) != 1 {
		t.Fatalf("self-echo job event must record one pending send (delivered + classified), got %d: %+v", len(pending), pending)
	}

	// A second fire for the same watch key COALESCES with the pending echo
	// (superseded, not appended): still one pending entry, but the fire counter
	// advanced.
	onSessionEventKD(jm, events.EventJobFinished, events.JobFinishedData{JobID: "job_worker", JobType: "delegate", Status: "completed"})
	if pending := loadWatchSendRecord(t, jm).Pending; len(pending) != 1 {
		t.Fatalf("ordinary job event must coalesce into the pending entry, got %d", len(pending))
	}
	if cfg.nextUpdateSeq != 2 {
		t.Fatalf("nextUpdateSeq = %d, want 2 (echo fire + ordinary fire)", cfg.nextUpdateSeq)
	}
}

// TestNoSendWatchNotificationCarriesProvenanceForEchoClassification: the
// notification's provenance still carries the watch key (that is how a downstream
// event is RECOGNIZED as the watch's echo) — but under the breaker policy the
// echo re-notifies instead of being suppressed.
func TestNoSendWatchNotificationCarriesProvenanceForEchoClassification(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }
	if _, err := jm.ConfigureWatch(watch.Request{
		Target: "caller",
		Events: []string{"job.notification"},
	}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	cfg := onlyWatchConfigForTest(t, jm)

	jm.OnSessionEvent(events.SessionEvent{
		Kind:      events.EventJobFinished,
		SessionID: jm.SessionID(),
		Data:      events.JobFinishedData{JobID: "job_first", JobType: "delegate", Status: "completed"},
	})
	if len(notified) != 1 {
		t.Fatalf("first watch notification count = %d, want 1", len(notified))
	}
	if !provenance.ContainsWatch(notified[0].Provenance, cfg.watchID, cfg.generation) {
		t.Fatalf("notification provenance = %+v, want %s/%s", notified[0].Provenance, cfg.watchID, cfg.generation)
	}

	jm.OnSessionEvent(events.SessionEvent{
		Kind:       events.EventJobFinished,
		SessionID:  jm.SessionID(),
		Data:       events.JobFinishedData{JobID: "job_echo", JobType: "delegate", Status: "completed"},
		Provenance: notified[0].Provenance,
	})
	if len(notified) != 2 {
		t.Fatalf("self-echo must re-notify once (delivered + classified); notifications = %d: %+v", len(notified), notified)
	}
	if cfg.accounting.Deliveries() != 2 {
		t.Fatalf("deliveries = %d, want both fires counted", cfg.accounting.Deliveries())
	}
}

// TestWatchOriginDeliversDelegateLifecycleWatchSendsClassified covers the breaker
// policy on the delegate-lifecycle (job.notification on "*") rail: the JobFinished
// event stamped with the watch's own provenance key is delivered (not suppressed)
// and classified self-influenced, recording one pending send. JobStarted/running
// is not a watch-matchable job.notification and never fires.
func TestWatchOriginDeliversDelegateLifecycleWatchSendsClassified(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	installWatchBelowValidation(t, jm, watch.Request{
		Target: "*",
		Events: []string{"job.notification"},
		Send:   &watch.Send{To: "dlg_obs"},
	})
	cfg := onlyWatchConfigForTest(t, jm)
	own := provenance.WithWatch(nil, cfg.watchID, cfg.generation, "wd_obs", jm.SessionID(), "*")

	jm.OnSessionEvent(events.SessionEvent{
		Kind:       events.EventJobStarted,
		SessionID:  jm.SessionID(),
		Data:       events.JobStartedData{JobID: "job_obs", JobType: "delegate", Status: "running"},
		Provenance: own,
	})
	jm.OnSessionEvent(events.SessionEvent{
		Kind:       events.EventJobFinished,
		SessionID:  jm.SessionID(),
		Data:       events.JobFinishedData{JobID: "job_obs", JobType: "delegate", Status: "completed"},
		Provenance: own,
	})

	if pending := loadWatchSendRecord(t, jm).Pending; len(pending) != 1 {
		t.Fatalf("self-echo JobFinished must record one pending send (delivered + classified), got %d: %+v", len(pending), pending)
	}
}

// TestOutputMatchDeliversSameWatchProvenanceClassifiedSelfInfluenced proves that
// an output_match feed carrying this watch's own (watch_id, generation) key is the
// watch's echo: delivered (not suppressed) and classified self-influenced under the
// breaker policy, firing once. The runaway fuse, proven elsewhere, bounds a runaway.
func TestOutputMatchDeliversSameWatchProvenanceClassifiedSelfInfluenced(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	if _, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "(?i)ready"}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	cfg := onlyWatchConfigForTest(t, jm)
	p := provenance.WithWatch(nil, cfg.watchID, cfg.generation, "wd_1", jm.SessionID(), rec.JobID)

	chunk := []byte("server READY\n")
	jm.FeedJobOutputWithProvenance(rec.JobID, chunk, int64(len(chunk)), p)

	if len(notified) != 1 {
		t.Fatalf("self-echo output_match must fire once (delivered + classified); got %d notifications: %+v", len(notified), notified)
	}
	if cfg.accounting.Deliveries() != 1 {
		t.Fatalf("deliveries = %d, want 1 for self-echo output_match", cfg.accounting.Deliveries())
	}
}

func TestOutputMatchAllowsDifferentWatchProvenance(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	if _, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "(?i)ready"}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	cfg := onlyWatchConfigForTest(t, jm)
	p := provenance.WithWatch(nil, "watch_other", "wg_other", "wd_other", jm.SessionID(), rec.JobID)

	chunk := []byte("server READY\n")
	jm.FeedJobOutputWithProvenance(rec.JobID, chunk, int64(len(chunk)), p)

	if len(notified) != 1 {
		t.Fatalf("different-watch output_match must fire once; got %d notifications: %+v", len(notified), notified)
	}
	if cfg.accounting.Deliveries() != 1 {
		t.Fatalf("deliveries = %d, want 1 for different-watch output_match", cfg.accounting.Deliveries())
	}
}

// TestOutputMatchDeliversSameWatchProvenanceAcrossSplitLineClassified proves the
// breaker policy holds when the watch's key reaches the match via the FIRST chunk
// of a token split across two feeds: the match is the watch's echo — delivered
// and classified self-influenced, firing once.
func TestOutputMatchDeliversSameWatchProvenanceAcrossSplitLineClassified(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	if _, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	cfg := onlyWatchConfigForTest(t, jm)
	p := provenance.WithWatch(nil, cfg.watchID, cfg.generation, "wd_1", jm.SessionID(), rec.JobID)

	jm.FeedJobOutputWithProvenance(rec.JobID, []byte("re"), 2, p)
	jm.FeedJobOutputWithProvenance(rec.JobID, []byte("ady\n"), 6, nil)

	if len(notified) != 1 {
		t.Fatalf("split self-echo output_match must fire once (delivered + classified); got %d notifications: %+v", len(notified), notified)
	}
	if cfg.accounting.Deliveries() != 1 {
		t.Fatalf("deliveries = %d, want 1 for self-echo split output_match", cfg.accounting.Deliveries())
	}
}

// TestOutputMatchDeliversSameWatchProvenanceOnTerminalFlushClassified proves the
// breaker policy on the terminal-flush fire site: a self-echo match completed only
// by the final flush at finalize is delivered and classified self-influenced,
// persisting one pending send.
func TestOutputMatchDeliversSameWatchProvenanceOnTerminalFlushClassified(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	installWatchBelowValidation(t, jm, watch.Request{
		Target:      rec.JobID,
		OutputMatch: "ready",
		Send:        &watch.Send{To: "dlg_obs"},
	})
	cfg := onlyWatchConfigForTest(t, jm)
	p := provenance.WithWatch(nil, cfg.watchID, cfg.generation, "wd_1", jm.SessionID(), rec.JobID)

	jm.FeedJobOutputWithProvenance(rec.JobID, []byte("re"), 2, p)
	jm.FeedJobOutputWithProvenance(rec.JobID, []byte("ady"), 5, nil)
	code := 0
	if err := jm.Finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("finalize: %v", err)
	}

	if pending := loadWatchSendRecord(t, jm).Pending; len(pending) != 1 {
		t.Fatalf("terminal-flush self-echo output_match must persist one pending send (delivered + classified); got %+v", pending)
	}
}

// TestProgressTickDeliversSameWatchProvenanceClassified proves the breaker policy
// on the progress-tick fire site: a tick whose target job provenance carries the
// watch's own key is delivered and classified self-influenced, firing once.
func TestProgressTickDeliversSameWatchProvenanceClassified(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	cfg, err := newWatchConfig(watch.Request{Target: rec.JobID, ProgressIntervalMS: watch.MinProgressIntervalMS}, jm.Now(), "")
	if err != nil {
		t.Fatalf("newWatchConfig: %v", err)
	}
	key := watchKey{VisibleSessionID: jm.SessionID(), Target: rec.JobID}
	p := provenance.WithWatch(nil, cfg.watchID, cfg.generation, "wd_1", jm.SessionID(), rec.JobID)
	jm.mu.Lock()
	jm.watches.Put(key, cfg)
	run := jm.runs.Get(rec.JobID)
	run.Rec.Provenance = p
	jm.mu.Unlock()

	if !jm.fireProgressTick(key, cfg) {
		t.Fatal("progress tick returned false for live watch")
	}
	if len(notified) != 1 {
		t.Fatalf("self-echo progress tick must fire once (delivered + classified); got %d notifications: %+v", len(notified), notified)
	}
	if cfg.accounting.Deliveries() != 1 {
		t.Fatalf("deliveries = %d, want 1 for self-echo progress tick", cfg.accounting.Deliveries())
	}
}

func TestWatchWatchedAliasSendRejectsConcreteTarget(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	target, err := createTestShell(jm, createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("create shell target: %v", err)
	}
	if _, err := jm.ConfigureWatch(watch.Request{
		Target:      target.JobID,
		OutputMatch: "ready",
		Send:        &watch.Send{To: watch.Watched},
	}); err == nil || !strings.Contains(err.Error(), "watched is not a v1 delivery target") {
		t.Fatalf("error = %v, want watched alias rejection", err)
	}

	if pending := loadWatchSendRecord(t, jm).Pending; len(pending) != 0 {
		t.Fatalf("rejected watched alias recorded pending: %+v", pending)
	}
}

func TestWatchWatchedAliasSendRejectsWildcardJobNotification(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }
	if _, err := jm.ConfigureWatch(watch.Request{
		Target: "*",
		Events: []string{"job.notification"},
		Send:   &watch.Send{To: watch.Watched},
	}); err == nil || !strings.Contains(err.Error(), "watched is not a v1 delivery target") {
		t.Fatalf("error = %v, want watched alias rejection", err)
	}

	if pending := loadWatchSendRecord(t, jm).Pending; len(pending) != 0 {
		t.Fatalf("rejected watched alias recorded pending: %+v", pending)
	}
	if len(notified) != 0 {
		t.Fatalf("rejected watched alias emitted diagnostics: %+v", notified)
	}
}

// TestJobWatchDeliversSameWatchProvenanceClassifiedSelfInfluenced proves the
// breaker policy on the session-event fire site: a communicate event carrying the
// watch's own (watch_id, generation) key is delivered (not suppressed) and
// classified self-influenced, recording one pending send. cfg.accounting.Deliveries() stays 0
// because send deliveries are not pre-counted at fire time (they settle on their
// own path). The runaway fuse, proven elsewhere, bounds a runaway.
func TestJobWatchDeliversSameWatchProvenanceClassifiedSelfInfluenced(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	installWatchBelowValidation(t, jm, watch.Request{
		Target: watch.Caller,
		Events: []string{"communicate"},
		Send:   &watch.Send{To: "dlg_1"},
	})
	cfg := onlyWatchConfigForTest(t, jm)

	ev := events.New(events.CommunicateData{Message: "PYTHON_QUOTE quote=Ni!", EndTurn: false})
	ev.SessionID = jm.SessionID()
	ev.Provenance = provenance.WithWatch(nil, cfg.watchID, cfg.generation, "wd_1", jm.SessionID(), "caller")

	jm.OnSessionEvent(ev)

	if cfg.nextUpdateSeq != 1 {
		t.Fatalf("nextUpdateSeq = %d, want 1 for self-echo event (delivered + classified, fires once)", cfg.nextUpdateSeq)
	}
	if len(cfg.pending) != 1 {
		t.Fatalf("pending sends = %d, want 1 for self-echo event", len(cfg.pending))
	}
}

// TestJobWatchDifferentGenerationFiresUnclassified: an old generation's key does
// not classify the new generation's fire as self-influenced (gradient scope), so
// the watch fires normally.
func TestJobWatchDoesNotSuppressDifferentGeneration(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	installWatchBelowValidation(t, jm, watch.Request{
		Target: watch.Caller,
		Events: []string{"communicate"},
		Send:   &watch.Send{To: "dlg_1"},
	})
	cfg := onlyWatchConfigForTest(t, jm)
	oldGeneration := cfg.generation
	cfg.generation = "wg_recreated"

	ev := events.New(events.CommunicateData{Message: "actually alpha marker", EndTurn: false})
	ev.SessionID = jm.SessionID()
	ev.Provenance = provenance.WithWatch(nil, cfg.watchID, oldGeneration, "wd_old", jm.SessionID(), "caller")

	jm.OnSessionEvent(ev)

	if cfg.accounting.Deliveries() == 0 && len(cfg.pending) == 0 {
		t.Fatal("old generation provenance must not suppress new generation")
	}
}

func TestWatchSendFrameRendersTriggerProvenanceNotDeliveryProvenance(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	installWatchBelowValidation(t, jm, watch.Request{
		Target: watch.Caller,
		Events: []string{"communicate"},
		Send:   &watch.Send{To: "dlg_1"},
	})
	cfg := onlyWatchConfigForTest(t, jm)

	ev := events.New(events.CommunicateData{Message: "actually alpha marker", EndTurn: false})
	ev.SessionID = jm.SessionID()
	jm.OnSessionEvent(ev)

	pending := loadWatchSendRecord(t, jm).Pending
	if len(pending) != 1 {
		t.Fatalf("pending sends = %+v, want one", pending)
	}
	var state *jobstore.WatchSendState
	for _, pendingState := range pending {
		state = pendingState
	}
	if !strings.Contains(state.Frame, "provenance: external") {
		t.Fatalf("frame provenance =\n%s\nwant external trigger provenance", state.Frame)
	}
	if !provenance.ContainsWatch(state.Provenance, cfg.watchID, cfg.generation) {
		t.Fatalf("delivery provenance = %+v, want persisted watch key %s/%s", state.Provenance, cfg.watchID, cfg.generation)
	}
}

// --- moved from job_watch_timers_branches_test.go ---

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
		res, err := jm.ConfigureWatch(tc.args)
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
	clock.Clock
	started chan<- struct{}
}

func (c waitStartedClock) NewTimer(d time.Duration) clock.Timer {
	c.started <- struct{}{}
	return c.Clock.NewTimer(d)
}

// TestCovWaitForJobDone covers waitForJobDone.
// It synchronizes on timer creation to prove the wait begins before completion.
func TestCovWaitForJobDone(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// Job not in running — returns true immediately (already done).
	if !jm.WaitForJobDone(context.Background(), "job_nonexistent", time.Second) {
		t.Fatal("non-existent job should return true (already done)")
	}

	// Create a running job and start the wait while it is still running.
	rec, err := createTestShell(jm, createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	jobID := rec.JobID
	started := make(chan struct{}, 1)
	jm.clock = waitStartedClock{Clock: jm.Clock(), started: started}
	result := make(chan bool, 1)
	go func() {
		result <- jm.WaitForJobDone(context.Background(), jobID, 5*time.Second)
	}()
	<-started
	select {
	case got := <-result:
		t.Fatalf("wait returned %v before job completion", got)
	default:
	}

	code := 0
	if err := jm.Finalize(jobID, jobstore.StatusCompleted, "done", &code); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	if got := <-result; !got {
		t.Fatal("wait should return true when the running job completes")
	}
}

// TestCovWaitForJobDone_ContextCancel covers the context cancellation path.
func TestCovWaitForJobDone_ContextCancel(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	// Create a running job that never finalizes.
	rec, err := createTestShell(jm, createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	t.Cleanup(func() {
		// Clean up the job so it doesn't hang test teardown.
		code := 0
		jm.Finalize(rec.JobID, jobstore.StatusCompleted, "cleanup", &code)
	})

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel immediately
	// With a canceled context, waitForJobDone should return false (context done).
	if jm.WaitForJobDone(ctx, rec.JobID, 5*time.Second) {
		// The done channel may or may not have closed depending on timing,
		// but with a canceled context it should return false.
		// If the job finalized first, true is also acceptable — but it shouldn't.
		// The job is still running, so this should be false.
		t.Fatal("running job with canceled context should return false")
	}
}

// ---------------------------------------------------------------------------
// watchEndedUnfiredMessage
// ---------------------------------------------------------------------------

func TestWatchEndedUnfiredMessage(t *testing.T) {
	t.Parallel()
	msg := WatchEndedUnfiredMessage("job_123", "completed", "exit 0", 5000)
	if !strings.Contains(msg, "job_123") {
		t.Fatalf("expected target in message: %q", msg)
	}
	if !strings.Contains(msg, "completed") {
		t.Fatalf("expected status in message: %q", msg)
	}
	if !strings.Contains(msg, "exit 0") {
		t.Fatalf("expected reason in message: %q", msg)
	}
	if !strings.Contains(msg, "5000") {
		t.Fatalf("expected output_bytes in message: %q", msg)
	}
	if !strings.Contains(msg, "never matched") {
		t.Fatalf("expected 'never matched' in message: %q", msg)
	}
}

// ---------------------------------------------------------------------------
// watchLostAtRestartMessage
// ---------------------------------------------------------------------------

func TestWatchLostAtRestartMessage(t *testing.T) {
	t.Parallel()
	msg := watchLostAtRestartMessage("job_456", "running")
	if !strings.Contains(msg, "job_456") {
		t.Fatalf("expected target in message: %q", msg)
	}
	if !strings.Contains(msg, "running") {
		t.Fatalf("expected status in message: %q", msg)
	}
	if !strings.Contains(msg, "restarted") {
		t.Fatalf("expected 'restarted' in message: %q", msg)
	}
}

// ---------------------------------------------------------------------------
// watchLostAtRestartSessionMessage
// ---------------------------------------------------------------------------

func TestWatchLostAtRestartSessionMessage(t *testing.T) {
	t.Parallel()
	msg := watchLostAtRestartSessionMessage()
	if !strings.Contains(msg, "session restarted") {
		t.Fatalf("expected 'session restarted' in message: %q", msg)
	}
	if !strings.Contains(msg, "re-arm") {
		t.Fatalf("expected 're-arm' in message: %q", msg)
	}
}

// ---------------------------------------------------------------------------
// watchLostAtRestartDelegateMessage
// ---------------------------------------------------------------------------

func TestWatchLostAtRestartDelegateMessage(t *testing.T) {
	t.Parallel()
	msg := watchLostAtRestartDelegateMessage("dlg_abc")
	if !strings.Contains(msg, "dlg_abc") {
		t.Fatalf("expected source in message: %q", msg)
	}
	if !strings.Contains(msg, "restarted") {
		t.Fatalf("expected 'restarted' in message: %q", msg)
	}
}

// ---------------------------------------------------------------------------
// watchSendStateLess
// ---------------------------------------------------------------------------

func TestWatchSendStateLess(t *testing.T) {
	t.Parallel()
	t1 := time.Now()
	t2 := t1.Add(time.Second)
	a := &jobstore.WatchSendState{CreatedAt: t1, UpdatedAt: t1, UpdateSeq: 1, Key: jobstore.WatchSendKey{VisibleSessionID: "a"}}
	b := &jobstore.WatchSendState{CreatedAt: t2, UpdatedAt: t2, UpdateSeq: 2, Key: jobstore.WatchSendKey{VisibleSessionID: "b"}}
	if !watchSendStateLess(a, b) {
		t.Fatalf("expected a < b")
	}
	if watchSendStateLess(b, a) {
		t.Fatalf("expected b >= a")
	}
}

// s1cov_baseKey is a fully-populated key whose fields tests mutate one at a time
// to walk every tie-break branch of watchSendKeyLess.
func s1cov_baseKey() jobstore.WatchSendKey {
	return jobstore.WatchSendKey{
		VisibleSessionID:        "sess",
		WatchTarget:             "target",
		ResolvedWatchedIdentity: "ident",
		ResolvedSendTo:          "sendto",
		WatchID:                 "watch",
		WatchGeneration:         "gen",
	}
}

func TestS1Cov_watchSendKeyLess(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		mut  func(k *jobstore.WatchSendKey)
	}{
		{"visible_session", func(k *jobstore.WatchSendKey) { k.VisibleSessionID = "zzz" }},
		{"watch_target", func(k *jobstore.WatchSendKey) { k.WatchTarget = "zzz" }},
		{"watched_identity", func(k *jobstore.WatchSendKey) { k.ResolvedWatchedIdentity = "zzz" }},
		{"send_to", func(k *jobstore.WatchSendKey) { k.ResolvedSendTo = "zzz" }},
		{"watch_id", func(k *jobstore.WatchSendKey) { k.WatchID = "zzz" }},
		{"generation", func(k *jobstore.WatchSendKey) { k.WatchGeneration = "zzz" }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := s1cov_baseKey()
			b := s1cov_baseKey()
			tc.mut(&b)
			if !watchSendKeyLess(a, b) {
				t.Fatalf("watchSendKeyLess(a,b) expected true when b's %s is larger", tc.name)
			}
			if watchSendKeyLess(b, a) {
				t.Fatalf("watchSendKeyLess(b,a) expected false when b's %s is larger", tc.name)
			}
		})
	}
	// Fully equal keys tie-break to the final generation compare returning false.
	if watchSendKeyLess(s1cov_baseKey(), s1cov_baseKey()) {
		t.Fatal("equal keys must not be less")
	}
}

func TestS1Cov_watchSendStateLess(t *testing.T) {
	t.Parallel()
	t0 := time.Unix(1000, 0).UTC()
	t1 := t0.Add(time.Second)
	mk := func(created, updated time.Time, seq uint64, k jobstore.WatchSendKey) *jobstore.WatchSendState {
		return &jobstore.WatchSendState{CreatedAt: created, UpdatedAt: updated, UpdateSeq: seq, Key: k}
	}
	key := s1cov_baseKey()

	// CreatedAt differs.
	if !watchSendStateLess(mk(t0, t0, 0, key), mk(t1, t0, 0, key)) {
		t.Fatal("earlier CreatedAt must be less")
	}
	// CreatedAt equal, UpdatedAt differs.
	if !watchSendStateLess(mk(t0, t0, 0, key), mk(t0, t1, 0, key)) {
		t.Fatal("earlier UpdatedAt must be less")
	}
	// CreatedAt/UpdatedAt equal, UpdateSeq differs.
	if !watchSendStateLess(mk(t0, t0, 1, key), mk(t0, t0, 2, key)) {
		t.Fatal("lower UpdateSeq must be less")
	}
	// All equal but key differs → delegates to watchSendKeyLess.
	bigKey := s1cov_baseKey()
	bigKey.WatchGeneration = "zzz"
	if !watchSendStateLess(mk(t0, t0, 0, key), mk(t0, t0, 0, bigKey)) {
		t.Fatal("must delegate to key compare")
	}
	// Fully equal → false.
	if watchSendStateLess(mk(t0, t0, 0, key), mk(t0, t0, 0, key)) {
		t.Fatal("equal states must not be less")
	}
}

// TestTerminalCatchupWithSendCoversSendPath covers the send branch of
// runTerminalCatchup: a terminal output_match-only
// watch with a Send field carries the match through the durable watch-send rail
// as a one-shot detached delivery rather than just enqueuing a notification.
func TestTerminalCatchupWithSendCoversSendPath(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jobID := terminalShellWithOutput(t, jm, "line one\nserver ready\nline three\n")

	res, err := jm.ConfigureWatch(watch.Request{
		Target:      jobID,
		OutputMatch: "ready",
		Note:        "observe",
		Send:        &watch.Send{To: watch.Caller},
	})
	if err != nil {
		t.Fatalf("configureWatch terminal catch-up with send: %v", err)
	}
	if res.Watching {
		t.Fatalf("terminal catch-up must not install a live watch: %+v", res)
	}
	if !res.Fired || !res.TerminalCatchup {
		t.Fatalf("result = %+v, want fired+terminal_catchup", res)
	}
	if res.Status != string(jobstore.StatusCompleted) {
		t.Fatalf("status = %q, want %q", res.Status, jobstore.StatusCompleted)
	}
	// The send path records a pending watch-send delivery in the durable store.
	pending := loadWatchSendRecord(t, jm).Pending
	if len(pending) != 1 {
		t.Fatalf("send catch-up must record one pending send, got %d: %+v", len(pending), pending)
	}
	var state *jobstore.WatchSendState
	for _, p := range pending {
		state = p
	}
	if state == nil {
		t.Fatal("nil pending state")
	}
	if state.Key.ResolvedSendTo != watch.Caller {
		t.Fatalf("pending send target = %q, want caller", state.Key.ResolvedSendTo)
	}
	if !strings.Contains(state.Frame, "observe") {
		t.Fatalf("pending frame = %q, want configured note", state.Frame)
	}
	if !strings.Contains(state.TriggerReason, "output_match: server ready") {
		t.Fatalf("trigger reason = %q, want last matching line", state.TriggerReason)
	}
}

// TestClearReceiverWatchByIDTerminalFlushLookup covers the terminalFlush
// lookup branch in clearReceiverWatchByID which
// finds a watch config in the terminalFlush set when it's not in jm.watches.
func TestClearReceiverWatchByIDTerminalFlushLookup(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// Create a watch config that lives only in terminalFlush (not jm.watches).
	cfg, err := newWatchConfig(watch.Request{
		Target:             "job_term",
		Events:             []string{"assistant.tool"},
		ReceiverSessionID:  "recv_session",
		ReceiverDelegateID: "dlg_recv",
		Send:               &watch.Send{To: watch.Caller},
	}, jm.Now(), "")
	if err != nil {
		t.Fatalf("newWatchConfig: %v", err)
	}

	jm.mu.Lock()
	jm.watches.MarkDetached(cfg)
	jm.mu.Unlock()

	// Clearing with matching receiver should find it in terminalFlush and
	// return a non-watching result.
	res, err := jm.ClearReceiverWatchByID(cfg.watchID, "recv_session", "dlg_recv")
	if err != nil {
		t.Fatalf("clearReceiverWatchByID: %v", err)
	}
	if res.Watching {
		t.Fatalf("result should not be watching: %+v", res)
	}

	// Non-matching receiver should not find it.
	res2, err := jm.ClearReceiverWatchByID(cfg.watchID, "other", "other")
	if err != nil {
		t.Fatalf("clearReceiverWatchByID non-match: %v", err)
	}
	if res2.Watching {
		t.Fatalf("non-matching result should not be watching: %+v", res2)
	}
}

// TestCovRememberUnpersistedTerminalPendingWatchSend covers
// rememberUnpersistedTerminalPendingWatchSend.
func TestCovRememberUnpersistedTerminalPendingWatchSend(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// nil cfg — no-op.
	jm.rememberUnpersistedTerminalPendingWatchSend(nil, jobstore.WatchSendState{})
	// Should not panic.

	// cfg with rejectingDelivery — no-op.
	cfg := &watchConfig{rejectingDelivery: true}
	jm.rememberUnpersistedTerminalPendingWatchSend(cfg, jobstore.WatchSendState{})
	if len(cfg.pending) != 0 {
		t.Fatal("rejecting delivery should not add pending")
	}

	// closing manager — no-op.
	jm.closing = true
	cfg2 := &watchConfig{target: "job_x"}
	jm.rememberUnpersistedTerminalPendingWatchSend(cfg2, jobstore.WatchSendState{Key: jobstore.WatchSendKey{WatchTarget: "job_x"}})
	if len(cfg2.pending) != 0 {
		t.Fatal("closing manager should not add pending")
	}
	jm.closing = false

	// Normal path — adds pending entry.
	key := jobstore.WatchSendKey{
		VisibleSessionID:        jm.SessionID(),
		WatchTarget:             "job_test",
		ResolvedWatchedIdentity: "job_test",
		ResolvedSendTo:          "caller",
	}
	state := jobstore.WatchSendState{
		Key:        key,
		DeliveryID: "delivery_1",
		UpdateSeq:  1,
		Frame:      "test frame",
	}
	cfg3 := &watchConfig{target: "job_test"}
	jm.rememberUnpersistedTerminalPendingWatchSend(cfg3, state)
	if cfg3.pending[key] == nil {
		t.Fatal("pending entry should be created")
	}
	if cfg3.pending[key].DeliveryID != "delivery_1" {
		t.Fatalf("delivery id = %q, want delivery_1", cfg3.pending[key].DeliveryID)
	}
	if len(cfg3.pendingOrder) != 1 || cfg3.pendingOrder[0] != key {
		t.Fatalf("pendingOrder = %+v, want [%+v]", cfg3.pendingOrder, key)
	}

	// Re-adding same key should not duplicate in pendingOrder.
	jm.rememberUnpersistedTerminalPendingWatchSend(cfg3, state)
	if len(cfg3.pendingOrder) != 1 {
		t.Fatalf("pendingOrder len = %d, want 1", len(cfg3.pendingOrder))
	}
}

// TestCovRecordWatchSendPending covers recordWatchSendPending: the retained runtime-state transition.
func TestCovRecordWatchSendPending(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// Install a live watch so we can record a pending send against it.
	installWatchBelowValidation(t, jm, watch.Request{
		Target: watch.Caller,
		Events: []string{"communicate"},
		Send:   &watch.Send{To: watch.Caller},
	})
	key := watchKey{
		VisibleSessionID: jm.SessionID(),
		Target:           watch.Caller,
		SendTo:           watch.Caller,
	}
	cfg := jm.watches.Get(key)
	if cfg == nil {
		t.Fatal("watch config not installed")
	}

	// Build a delivery and record the pending state.
	wsKey := jobstore.WatchSendKey{
		VisibleSessionID:        jm.SessionID(),
		WatchTarget:             watch.Caller,
		ResolvedWatchedIdentity: watch.Caller,
		ResolvedSendTo:          watch.Caller,
		WatchGeneration:         cfg.generation,
	}
	state := jobstore.WatchSendState{
		Key:        wsKey,
		DeliveryID: "delivery_test",
		UpdateSeq:  1,
		Frame:      "test frame",
	}
	d := watchSendDelivery{
		cfg:        cfg,
		key:        key,
		generation: cfg.generation,
		send:       cfg.send,
	}
	record := jm.recordWatchSendPending(state, d)
	if record.cfg == nil {
		t.Fatal("record cfg should not be nil")
	}
	// The pending entry should be in cfg.pending.
	if cfg.pending[wsKey] == nil {
		t.Fatal("pending entry should be recorded")
	}
}

// TestCovRemoveRuntimePendingWatchSend covers removeRuntimePendingWatchSend.
func TestCovRemoveRuntimePendingWatchSend(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// No watches — should be a no-op.
	jm.RemoveRuntimePendingWatchSend(jobstore.WatchSendState{Key: jobstore.WatchSendKey{}})

	// Install a watch with pending, then remove.
	installWatchBelowValidation(t, jm, watch.Request{
		Target: watch.Caller,
		Events: []string{"communicate"},
		Send:   &watch.Send{To: watch.Caller},
	})
	onSessionEventKD(jm, events.EventCommunicate, nil)
	key := watchKey{
		VisibleSessionID: jm.SessionID(),
		Target:           watch.Caller,
		SendTo:           watch.Caller,
	}
	cfg := jm.watches.Get(key)
	if cfg == nil || len(cfg.pendingOrder) == 0 {
		t.Fatal("watch with pending not set up")
	}
	pendingKey := cfg.pendingOrder[0]
	pending := cfg.pending[pendingKey]
	jm.RemoveRuntimePendingWatchSend(*pending)
	if cfg.pending[pendingKey] != nil {
		t.Fatal("pending entry should be removed")
	}
}

// TestCovChildResumable covers childResumable
// and directDelegateForChildSession (lines 4411-4421).

// TestCovPruneWatchedTargetWatchesLocked covers pruneWatchedTargetWatchesLocked.
func TestCovPruneWatchedTargetWatchesLocked(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// No watches — returns nil.
	now := jm.Now()
	snapshots := jm.pruneWatchedTargetWatchesLocked("job_nonexistent", "pruned", now)
	if snapshots != nil {
		t.Fatalf("no watches should return nil, got %+v", snapshots)
	}

	// Install a watch targeting a concrete job.
	installWatchBelowValidation(t, jm, watch.Request{
		Target: "job_target1",
		Events: []string{"communicate"},
	})
	// Install a different watch on a different target.
	installWatchBelowValidation(t, jm, watch.Request{
		Target: "job_target2",
		Events: []string{"communicate"},
	})

	snapshots = jm.pruneWatchedTargetWatchesLocked("job_target1", "test_prune", now)
	if len(snapshots) != 1 {
		t.Fatalf("want 1 pruned snapshot, got %d", len(snapshots))
	}
	if snapshots[0].key.Target != "job_target1" {
		t.Fatalf("pruned target = %q, want job_target1", snapshots[0].key.Target)
	}
	if snapshots[0].endReason != "" {
		t.Fatalf("endReason should be empty, got %q", snapshots[0].endReason)
	}
	// Verify the pruned config is now rejecting delivery.
	if !snapshots[0].cfg.rejectingDelivery {
		t.Fatal("pruned config should be rejecting delivery")
	}

	// job_target2 should still be in watches.
	found := false
	for _, row := range jm.WatchStatusSnapshots() {
		if row.Cfg.Target == "job_target2" {
			found = true
		}
	}
	if !found {
		t.Fatal("job_target2 watch should still be in watches")
	}
}

// TestCovInspectWatchByID covers inspectWatchByID.
func TestCovInspectWatchByID(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// Not found.
	result := jm.InspectWatchByID("watch_nonexistent")
	if result.Watching || result.Source != "" {
		t.Fatalf("not found should be zero result, got %+v", result)
	}
	if result.WatchID != "watch_nonexistent" {
		t.Fatalf("watch_id = %q, want watch_nonexistent", result.WatchID)
	}

	// Install a watch.
	installWatchBelowValidation(t, jm, watch.Request{
		Target: "job_inspect",
		Events: []string{"communicate"},
	})
	// Find its watchID.
	var watchID string
	for _, row := range jm.WatchStatusSnapshots() {
		if row.Cfg.Target == "job_inspect" {
			watchID = row.Cfg.ID
			break
		}
	}
	if watchID == "" {
		t.Fatal("could not find installed watch ID")
	}

	result = jm.InspectWatchByID(watchID)
	if !result.Watching {
		t.Fatal("installed watch should be watching")
	}
	if result.Source == "" {
		t.Fatal("source should be non-empty for a live watch")
	}

	// Clear the watch so the live entry cannot mask the history lookup.
	if _, err := jm.ClearWatchByID(watchID); err != nil {
		t.Fatalf("clearWatchByID: %v", err)
	}

	result = jm.InspectWatchByID(watchID)
	if result.WatchID != watchID || result.Watching || result.Source != "job_inspect" || result.EndReason != "cleared" {
		t.Fatalf("historical watch = %+v, want cleared job_inspect watch", result)
	}
}

// TestCovLiveWatchSummaries covers liveWatchSummaries.
func TestCovLiveWatchSummaries(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// No watches — empty result.
	entries := jm.LiveWatchSummaries()
	if len(entries) != 0 {
		t.Fatalf("no watches should yield empty, got %d", len(entries))
	}

	createdA := time.Date(2026, 8, 24, 10, 0, 0, 0, time.UTC)
	createdB := createdA.Add(time.Second)
	jm.mu.Lock()
	jm.watches.Put(watchKey{VisibleSessionID: jm.SessionID(), Target: "job_b"}, &watchConfig{
		watchID: "watch_b", target: "job_b", sourcePublic: "job_b", progressIntervalMS: 5000,
		accounting: watchAccounting(2), createdAt: createdB,
	})
	jm.watches.Put(watchKey{VisibleSessionID: jm.SessionID(), Target: "job_a"}, &watchConfig{
		watchID: "watch_a", target: "job_a", sourcePublic: "job_a", outputMatch: "READY",
		accounting: watchAccounting(1), createdAt: createdA,
	})
	jm.mu.Unlock()
	entries = jm.LiveWatchSummaries()
	want := []watch.Summary{
		{ID: "watch_a", Source: "job_a", Condition: "output_match: READY", Deliveries: 1, CreatedAt: createdA.Format(time.RFC3339Nano)},
		{ID: "watch_b", Source: "job_b", Condition: "progress_interval_ms: 5000", Deliveries: 2, CreatedAt: createdB.Format(time.RFC3339Nano)},
	}
	if !reflect.DeepEqual(entries, want) {
		t.Fatalf("live summaries = %+v, want %+v", entries, want)
	}

	// A receiver-scoped watch (not visible to this session) should be excluded.
	recvKey := watchKey{
		VisibleSessionID:  jm.SessionID(),
		Target:            "job_c",
		ReceiverSessionID: "other_session",
	}
	recvCfg := &watchConfig{
		watchID:           "watch_recv",
		target:            "job_c",
		sourcePublic:      "job_c",
		receiverSessionID: "other_session",
	}
	jm.mu.Lock()
	jm.watches.Put(recvKey, recvCfg)
	jm.mu.Unlock()

	entries = jm.LiveWatchSummaries()
	if !reflect.DeepEqual(entries, want) {
		t.Fatalf("hidden receiver changed visible summaries: got %+v, want %+v", entries, want)
	}
}

// TestCovSettleWatchSendLocked covers settleWatchSendLocked: settling a key, settling with higher seq,
// and the settled-order cap eviction.
func TestCovSettleWatchSendLocked(t *testing.T) {
	t.Parallel()
	cfg := &watchConfig{}

	// Settle key with seq 1.
	key1 := jobstore.WatchSendKey{WatchTarget: "job_1"}
	settleWatchSendLocked(cfg, key1, 1)
	if cfg.settledUpdateSeq[key1] != 1 {
		t.Fatalf("settled seq = %d, want 1", cfg.settledUpdateSeq[key1])
	}
	if len(cfg.settledOrder) != 1 {
		t.Fatalf("settledOrder len = %d, want 1", len(cfg.settledOrder))
	}

	// Settle same key with lower seq — should not update.
	settleWatchSendLocked(cfg, key1, 0)
	if cfg.settledUpdateSeq[key1] != 1 {
		t.Fatalf("settled seq should remain 1, got %d", cfg.settledUpdateSeq[key1])
	}

	// Settle same key with higher seq — should update.
	settleWatchSendLocked(cfg, key1, 5)
	if cfg.settledUpdateSeq[key1] != 5 {
		t.Fatalf("settled seq = %d, want 5", cfg.settledUpdateSeq[key1])
	}

	// Settle a new key.
	key2 := jobstore.WatchSendKey{WatchTarget: "job_2"}
	settleWatchSendLocked(cfg, key2, 1)
	if len(cfg.settledOrder) != 2 {
		t.Fatalf("settledOrder len = %d, want 2", len(cfg.settledOrder))
	}

	// Fill beyond the cap with distinct keys to test actual eviction.
	for i := range defaultWatchSendPendingCap + 5 {
		k := jobstore.WatchSendKey{WatchTarget: fmt.Sprintf("job_overflow_%d", i)}
		settleWatchSendLocked(cfg, k, uint64(i))
	}
	if len(cfg.settledOrder) != defaultWatchSendPendingCap || len(cfg.settledUpdateSeq) != defaultWatchSendPendingCap {
		t.Fatalf("settled state sizes = (%d, %d), want (%d, %d)", len(cfg.settledOrder), len(cfg.settledUpdateSeq), defaultWatchSendPendingCap, defaultWatchSendPendingCap)
	}
	if _, ok := cfg.settledUpdateSeq[key1]; ok {
		t.Fatal("oldest settled key was not evicted")
	}
	if _, ok := cfg.settledUpdateSeq[key2]; ok {
		t.Fatal("second-oldest settled key was not evicted")
	}
	wantFirst := jobstore.WatchSendKey{WatchTarget: "job_overflow_5"}
	wantLast := jobstore.WatchSendKey{WatchTarget: fmt.Sprintf("job_overflow_%d", defaultWatchSendPendingCap+4)}
	if cfg.settledOrder[0] != wantFirst || cfg.settledOrder[len(cfg.settledOrder)-1] != wantLast {
		t.Fatalf("retained settled range = (%+v, %+v), want (%+v, %+v)", cfg.settledOrder[0], cfg.settledOrder[len(cfg.settledOrder)-1], wantFirst, wantLast)
	}
}

// TestCovResolveWatchSendTarget covers resolveWatchSendTarget.
func TestCovResolveWatchSendTarget(t *testing.T) {
	t.Parallel()
	// Non-watched alias — returned as-is.
	got, err := ResolveWatchSendTarget("caller", "job_1")
	if err != nil || got != "caller" {
		t.Fatalf("resolveWatchSendTarget(caller) = (%q, %v), want (caller, nil)", got, err)
	}

	// Watched alias with concrete job — resolves to watched job.
	got, err = ResolveWatchSendTarget(watch.Watched, "job_42")
	if err != nil || got != "job_42" {
		t.Fatalf("resolveWatchSendTarget(watched, job_42) = (%q, %v), want (job_42, nil)", got, err)
	}

	// Watched alias with empty jobID — error.
	got, err = ResolveWatchSendTarget(watch.Watched, "")
	if err == nil || !strings.Contains(err.Error(), "watched_unresolved") {
		t.Fatalf("resolveWatchSendTarget(watched, empty) = (%q, %v), want error", got, err)
	}

	// Watched alias with session target (caller) — error.
	got, err = ResolveWatchSendTarget(watch.Watched, watch.Caller)
	if err == nil || !strings.Contains(err.Error(), "watched_unresolved") {
		t.Fatalf("resolveWatchSendTarget(watched, caller) = (%q, %v), want error", got, err)
	}
}

// TestCovHasPendingWatchSends covers hasPendingWatchSends.
func TestCovHasPendingWatchSends(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// No watches, no terminal flush — false.
	if jm.HasPendingWatchSends() {
		t.Fatal("empty jm should have no pending watch sends")
	}

	// Install a watch with no pending — still false.
	installWatchBelowValidation(t, jm, watch.Request{
		Target: watch.Caller,
		Events: []string{"communicate"},
		Send:   &watch.Send{To: watch.Caller},
	})
	if jm.HasPendingWatchSends() {
		t.Fatal("watch with no pending should return false")
	}

	// Fire the watch to create pending state.
	onSessionEventKD(jm, events.EventCommunicate, nil)
	if !jm.HasPendingWatchSends() {
		t.Fatal("watch with pending should return true")
	}
}

// TestZeroManagerWatchReads covers watch reads on a zero job manager: with no
// watches installed they report empty state instead of requiring construction.
func TestZeroManagerWatchReads(t *testing.T) {
	t.Parallel()
	jm := &Manager{}
	if jm.HasArmedWatch() {
		t.Fatal("zero manager reports an armed watch")
	}
	if jm.HasLiveUnfiredWatchOnTarget("job_1") {
		t.Fatal("zero manager reports a live unfired watch on a target")
	}
	if jm.HasPendingWatchSends() {
		t.Fatal("zero manager reports pending watch sends")
	}
	if jm.WatchesTargeting("dlg_1", "") {
		t.Fatal("zero manager reports a watch targeting a delegate")
	}
	if got := jm.WatchStatusSnapshots(); len(got) != 0 {
		t.Fatalf("zero manager watch snapshots = %v, want empty", got)
	}
	jm.mu.Lock()
	defer jm.mu.Unlock()
	if key, cfg, ok := jm.watchConfigByIDLocked("watch_1"); ok || cfg != nil || key != (watchKey{}) {
		t.Fatalf("zero manager watchConfigByIDLocked = (%v, %v, %t), want absent", key, cfg, ok)
	}
	if got := jm.watchConfigForKeyLocked(jobstore.WatchSendKey{}); got != nil {
		t.Fatalf("zero manager watchConfigForKeyLocked = %v, want nil", got)
	}
}

// TestCovWatchSendTokenNotification covers delivery.WatchSendTokenNotification.
func TestCovWatchSendTokenNotification(t *testing.T) {
	t.Parallel()
	state := jobstore.WatchSendState{
		Key: jobstore.WatchSendKey{
			ResolvedWatchedIdentity: "job_watched",
		},
		UpdateSeq:     3,
		DeliveryID:    "delivery_42",
		TriggerReason: "output_match: ready",
		Provenance:    &provenance.Causal{ChainTruncated: true},
	}
	notif := delivery.WatchSendTokenNotification("child_session_1", state)
	if notif.Kind != delivery.JobNotificationKindWatch {
		t.Fatalf("kind = %v, want watch", notif.Kind)
	}
	if notif.JobID != "job_watched" {
		t.Fatalf("jobID = %q, want job_watched", notif.JobID)
	}
	if notif.Status != delivery.JobNotificationEventWatch {
		t.Fatalf("status = %q, want %q", notif.Status, delivery.JobNotificationEventWatch)
	}
	if notif.Reason != "output_match: ready" {
		t.Fatalf("reason = %q", notif.Reason)
	}
	if notif.WatchSend == nil {
		t.Fatal("WatchSend token should be set")
	}
	if notif.WatchSend.ChildSessionID != "child_session_1" {
		t.Fatalf("childSessionID = %q, want child_session_1", notif.WatchSend.ChildSessionID)
	}
	if notif.WatchSend.UpdateSeq != 3 {
		t.Fatalf("updateSeq = %d, want 3", notif.WatchSend.UpdateSeq)
	}
	if notif.WatchSend.DeliveryID != "delivery_42" {
		t.Fatalf("deliveryID = %q, want delivery_42", notif.WatchSend.DeliveryID)
	}
}

// TestCovResolveWatchSendToken covers resolveWatchSendToken.
func TestCovResolveWatchSendToken(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	if _, ok := jm.ResolveWatchSendToken(nil); ok {
		t.Fatal("nil token should return ok=false")
	}

	// Token for non-existent config — returns ok=false.
	tok := &delivery.WatchSendToken{
		ChildSessionID: "",
		Key:            jobstore.WatchSendKey{WatchTarget: "job_none"},
		UpdateSeq:      1,
	}
	if _, ok := jm.ResolveWatchSendToken(tok); ok {
		t.Fatal("non-existent config should return ok=false")
	}
}

// A watch that is mid-teardown (its final frames still flushing) is still a
// watch the owner can look up and clear by id, but only for the sessions it is
// visible to.
func TestHasWatchIDSeesAWatchWhoseFinalFramesAreStillFlushing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		receiver string
		want     bool
	}{
		{"watch with no receiver session", "", true},
		{"watch received by this session", jobtest.OwnerSessionID, true},
		{"watch received by another session", "other-session", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jm := newTestJM(t)
			cfg := &watchConfig{
				watchID:           "watch-flushing",
				sourcePublic:      "self",
				target:            "job_history",
				receiverSessionID: tc.receiver,
				createdAt:         agenttest.ClockStart(),
			}
			jm.mu.Lock()
			jm.watches.MarkDetached(cfg)
			jm.mu.Unlock()

			got, err := jm.HasWatchID(cfg.watchID)
			if err != nil || got != tc.want {
				t.Fatalf("hasWatchID = (%v, %v), want (%v, nil)", got, err, tc.want)
			}
		})
	}
}

// Clearing a watch that is not live reads the durable record. When the store
// cannot be read the clear fails with the store's error and nothing is cleared.
func TestClearWatchByIDReportsAStoreThatCannotBeRead(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	if err := jm.CloseStoreOnly(); err != nil {
		t.Fatal(err)
	}

	_, err := jm.ClearWatchByID("watch-missing-from-runtime")
	if !errors.Is(err, jobstore.ErrStoreClosed) {
		t.Fatalf("clearWatchByID error = %v, want ErrStoreClosed", err)
	}
}

func TestW2Watch_clearWatchByIDDurableLoadError(t *testing.T) {
	t.Parallel()
	jm := newWatchManagerWithCorruptJournal(t)
	_, err := jm.ClearWatchByID("w_unknown")
	if _, ok := errors.AsType[*json.SyntaxError](err); !ok {
		t.Fatalf("clearWatchByID error = %v, want the journal parse failure", err)
	}
}

// Clearing an inactive watch is an idempotent no-op.
func TestS1Cov_clearWatchByID_NoActiveWatch(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	res, err := jm.ClearWatchByID("wch_missing")
	if err != nil {
		t.Fatalf("clear missing watch: %v", err)
	}
	if res.Watching {
		t.Fatalf("cleared watch must report Watching=false; got %+v", res)
	}
}

// Clearing a live watch appends its WatchCleared teardown durably. When that
// append fails the clear returns the error and the watch config stays reachable
// (the rejecting mark is rolled back), so the model can retry.
func TestW2Watch_clearWatchByIDMatchingTeardownAppendError(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	res, err := jm.ConfigureWatch(watch.Request{Target: "*", Events: []string{"job.notification"}})
	if err != nil {
		t.Fatalf("configure: %v", err)
	}
	watchID := res.WatchID
	if watchID == "" {
		t.Fatal("install produced no watch id")
	}

	appendErr := errors.New("teardown append failed")
	w2watch_failAppendEventsOnKind(jm, jobstore.EventWatchCleared, appendErr)

	if _, err := jm.clearWatchByIDMatching(watchID, func(*watchConfig) bool { return true }, false); !errors.Is(err, appendErr) {
		t.Fatalf("clear error = %v, want the teardown append failure", err)
	}

	jm.mu.Lock()
	key, cfg, found := jm.watchConfigByIDLocked(watchID)
	live := jm.watches.Get(key)
	stillLive := found && live == cfg
	rejecting := stillLive && cfg.rejectingDelivery
	jm.mu.Unlock()
	if !stillLive {
		t.Fatal("watch config was torn down after a failed teardown append")
	}
	if rejecting {
		t.Fatal("watch config stayed rejecting after a failed teardown append")
	}
}

// Clearing a watch id that has no live config but does have a detached pending
// drains that pending durably; when the drain append fails the clear returns the
// error and leaves the detached config reachable for retry (rejecting rolled back).
func TestW2Watch_clearWatchByIDMatchingDetachedAppendError(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	const watchID = "w_detached"
	detached := w2watch_seedDetachedPending(t, jm, watchID, "job_x", "dlg_obs")

	appendErr := errors.New("detached drain append failed")
	w2watch_failAppendEventsOnKind(jm, jobstore.EventWatchSendDropped, appendErr)

	if _, err := jm.clearWatchByIDMatching(watchID, func(*watchConfig) bool { return true }, false); !errors.Is(err, appendErr) {
		t.Fatalf("clear error = %v, want the detached drain append failure", err)
	}

	jm.mu.Lock()
	reachable := jm.watches.IsDetached(detached)
	rejecting := detached.rejectingDelivery
	jm.mu.Unlock()
	if !reachable {
		t.Fatal("detached config forgotten after a failed drain append")
	}
	if rejecting {
		t.Fatal("detached config stayed rejecting after a failed drain append")
	}
}

// Feeding an empty chunk to a watched job changes nothing and fires nothing.
func TestFeedJobOutputIgnoresAnEmptyChunk(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }
	rec, err := createTestShell(jm, createShellOpts{Command: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"}); err != nil {
		t.Fatal(err)
	}

	jm.FeedJobOutputWithProvenance(rec.JobID, nil, 0, nil)
	if len(notified) != 0 {
		t.Fatalf("notifications = %d, want none for an empty chunk", len(notified))
	}
	jm.FeedJobOutputWithProvenance(rec.JobID, []byte("ready\n"), 6, nil)
	if len(notified) != 1 {
		t.Fatalf("notifications = %d, want the watch to still fire on real output", len(notified))
	}
}

// A watch notification is not routed while the manager is closing, so a close
// does not race a half-delivered notice.
func TestRouteWatchNotificationsDeliversNothingWhileClosing(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	notice := []delivery.JobNotification{{JobID: "job_closing", Reason: "output_match: ready"}}
	if got := jm.routeWatchNotifications(notice); len(got) != 1 {
		t.Fatalf("control: routed = %d notices, want the caller's own notice returned", len(got))
	}

	jm.mu.Lock()
	jm.closing = true
	jm.mu.Unlock()
	if got := jm.routeWatchNotifications(notice); got != nil {
		t.Fatalf("routed while closing = %+v, want nothing", got)
	}
}

// The delivery claim treats an empty id as claimable by anyone and releasing
// it is harmless; real ids are exclusive.
func TestWatchSendDeliveryClaimTreatsAnEmptyIDAsUnowned(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	for range 2 {
		if !jm.claimWatchSendDelivery("") {
			t.Fatal("an empty delivery id must always be claimable")
		}
	}
	jm.releaseWatchSendDeliveryClaim("")
	if !jm.claimWatchSendDelivery("wd_one") || jm.claimWatchSendDelivery("wd_one") {
		t.Fatal("a real delivery id must be claimable exactly once")
	}
	jm.releaseWatchSendDeliveryClaim("wd_one")
	if !jm.claimWatchSendDelivery("wd_one") {
		t.Fatal("a released delivery id must be claimable again")
	}
}

// A watch whose final frames are still flushing keeps the session from being
// treated as quiet.
func TestHasPendingWatchSendsCountsAWatchWhoseFinalFramesAreFlushing(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	if jm.HasPendingWatchSends() {
		t.Fatal("control: a fresh manager has no pending sends")
	}
	w2watch_seedDetachedPending(t, jm, "w_flushing", "job_target", watch.Caller)
	if !jm.HasPendingWatchSends() {
		t.Fatal("a flushing watch's pending frame was not counted")
	}
}

// Installing a watch where an earlier watch left flushing frames drops those
// frames durably and then installs, when nobody else took the key meanwhile.
func TestConfigureWatchDropsResidueOfAnEarlierWatchAndInstalls(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.enqueue = func(delivery.JobNotification) {}
	w2watch_seedDetachedPending(t, jm, "w_old", watch.Caller, watch.Caller)

	res, err := jm.ConfigureWatch(watch.Request{Target: watch.Caller, Events: []string{"job.notification"}})
	if err != nil || !res.Watching {
		t.Fatalf("configureWatch = (%+v, %v), want the watch installed", res, err)
	}
	if jm.WatchCount() != 1 {
		t.Fatalf("live watches = %d, want 1", jm.WatchCount())
	}
	if len(storedWatchSendEvents(t, jm, jobstore.EventWatchSendDropped)) == 0 {
		t.Fatal("the earlier watch's flushing frame was not dropped durably")
	}
	if jm.HasPendingWatchSends() {
		t.Fatal("the earlier watch's frames are still pending")
	}
}

// A watch frame recorded but not yet delivered when the watched job ends is
// still owed to its receiver: the watch goes away and the frame stays pending.
func TestJobFinishKeepsAFiredWatchesUndeliveredFramePending(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.enqueue = func(delivery.JobNotification) {}
	rec, err := createTestShell(jm, createShellOpts{Command: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready", Send: &watch.Send{To: watch.Caller}}); err != nil {
		t.Fatal(err)
	}
	jm.FeedJobOutputWithProvenance(rec.JobID, []byte("ready\n"), 6, nil)
	before := jm.PendingWatchSendDeliveries()
	if len(before) != 1 {
		t.Fatalf("precondition: pending frames = %d, want the fired frame", len(before))
	}

	code := 0
	if err := jm.Finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatal(err)
	}
	if jm.WatchCount() != 0 {
		t.Fatalf("live watches = %d, want the ended job's watch removed", jm.WatchCount())
	}
	after := jm.PendingWatchSendDeliveries()
	if len(after) != 1 || after[0].State.DeliveryID != before[0].State.DeliveryID {
		t.Fatalf("pending frames after the job ended = %+v, want the same undelivered frame", after)
	}
}

// watchIDMintFunc is the generator call a timer create allocates its id from.
const watchIDMintFunc = "NewWatchID"

// watchCreateValidators are the checks a create must pass before it is entitled
// to an id. validateWatchRequest runs them; configureWatchWithHooks must call
// it before the mint.
var watchCreateValidators = []string{"validateWatchTarget", "ValidateEvents", "ValidateTrigger"}

// --- moved from session_tools_worktree_dispose_branches_test.go ---

// TestWatchesTargeting_SendMatch covers the cfg.send.To == id branch (lines 422-424).
func TestWatchesTargeting_SendMatch(t *testing.T) {
	t.Parallel()
	jm := &Manager{}
	jm.watches.Put(watchKey{Target: "job_1"}, &watchConfig{
		send: &watch.Send{To: "dlg_target"},
	})
	if !jm.WatchesTargeting("dlg_target", "") {
		t.Fatal("expected true for send.To match")
	}
}

// TestWatchesTargeting_PendingMatch covers the cfg.pending match branch (lines 425-428).
func TestWatchesTargeting_PendingMatch(t *testing.T) {
	t.Parallel()
	jm := &Manager{}
	jm.watches.Put(watchKey{Target: "job_1"}, &watchConfig{
		pending: map[jobstore.WatchSendKey]*jobstore.WatchSendState{
			{ResolvedSendTo: "dlg_target"}: {},
		},
	})
	if !jm.WatchesTargeting("dlg_target", "") {
		t.Fatal("expected true for pending match")
	}
}

// TestWatchesTargeting_TerminalFlushMatch covers the terminalFlush match branch (lines 431-435).
func TestWatchesTargeting_TerminalFlushMatch(t *testing.T) {
	t.Parallel()
	cfg := &watchConfig{
		pending: map[jobstore.WatchSendKey]*jobstore.WatchSendState{
			{ResolvedSendTo: "dlg_target"}: {},
		},
	}
	jm := &Manager{}
	jm.watches.MarkDetached(cfg)
	if !jm.WatchesTargeting("dlg_target", "") {
		t.Fatal("expected true for terminalFlush match")
	}
}

// TestWatchesTargeting_ReceiverMatch covers the watchConfigMatchesReceiver
// branch (#695): a stable-receiver watch's send.To is the
// stableWatchReceiverTarget sentinel, never the delegate id, so only
// receiver-identity matching catches it.
func TestWatchesTargeting_ReceiverMatch(t *testing.T) {
	t.Parallel()
	jm := &Manager{}
	jm.watches.Put(watchKey{Target: "job_1"}, &watchConfig{
		send:               &watch.Send{To: watch.StableReceiverTarget},
		receiverSessionID:  "child-session",
		receiverDelegateID: "dlg_target",
	})
	if !jm.WatchesTargeting("dlg_target", "child-session") {
		t.Fatal("expected true for receiver-identity match despite sentinel send.To")
	}
}

// TestWatchesTargeting_ReceiverSessionMismatch covers watchConfigMatchesReceiver
// requiring BOTH receiverSessionID and receiverDelegateID: a delegate-id match
// alone, with the wrong session, must not count as targeting.
func TestWatchesTargeting_ReceiverSessionMismatch(t *testing.T) {
	t.Parallel()
	jm := &Manager{}
	jm.watches.Put(watchKey{Target: "job_1"}, &watchConfig{
		send:               &watch.Send{To: watch.StableReceiverTarget},
		receiverSessionID:  "other-session",
		receiverDelegateID: "dlg_target",
	})
	if jm.WatchesTargeting("dlg_target", "child-session") {
		t.Fatal("expected false: receiverDelegateID matches but receiverSessionID does not")
	}
}

// TestWatchesTargeting_TerminalFlushReceiverMatch covers the receiver-identity
// check in the terminalFlush loop.
func TestWatchesTargeting_TerminalFlushReceiverMatch(t *testing.T) {
	t.Parallel()
	cfg := &watchConfig{
		receiverSessionID:  "child-session",
		receiverDelegateID: "dlg_target",
	}
	jm := &Manager{}
	jm.watches.MarkDetached(cfg)
	if !jm.WatchesTargeting("dlg_target", "child-session") {
		t.Fatal("expected true for terminalFlush receiver-identity match")
	}
}

// TestSubtreeWatchesTargeting_ReceiverMatchInSubagent covers receiverSessionID
// propagating unchanged through the subagent recursion (#695): a
// receiver-routed watch armed in a subagent's own job manager must still be
// found from the ancestor's subtree scan.
// --- moved from job_watch_test.go ---

// waitSignalLabel is the label the deadline regression's child waits for. It is
// the test's own input, so the parent can look for it in the child's output
// without reading production copy.

// A watched job's causal provenance is a private copy of what the store
// holds. Session targets, unknown jobs, and an unreadable store have none.
func TestJobProvenanceForWatch(t *testing.T) {
	jm := newOutputWatchManager(t)
	now := time.Unix(1, 0).UTC()
	stored := provenance.WithWatch(nil, "ancestor", "g0", "d0", jm.SessionID(), "job_provenance")
	if err := jm.Store().Append(jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: now, JobID: "job_provenance", Type: jobstore.JobShell,
		OwnerSessionID: jm.SessionID(), VisibleToSession: jm.SessionID(), StartedAt: &now, Provenance: stored,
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

	if err := jm.CloseStoreOnly(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	if got := jobProvenanceForWatch(jm, "job_provenance"); got != nil {
		t.Fatalf("provenance from an unreadable store = %+v, want none", got)
	}
}

func TestWatchesTargeting_DescendantReceiverClassDoesNotMatch(t *testing.T) {
	t.Parallel()
	jm := &Manager{}
	jm.watches.Put(watchKey{Target: "job_1"}, &watchConfig{
		receiverSessionID:  "child-session",
		receiverDelegateID: "",
	})
	if jm.WatchesTargeting("dlg_target", "child-session") {
		t.Fatal("expected false: the descendant-receiver class always carries an empty receiverDelegateID and cannot match here today")
	}
}

func watchToolResult(t *testing.T, cfg *watchConfig) watch.ToolResult {
	t.Helper()
	value, err := watch.MarshalResult(watchResultFromConfig(cfg, false), 0)
	if err != nil {
		t.Fatalf("watch.MarshalResult: %v", err)
	}
	state, ok := value.(tooldefs.StateResult)
	if !ok {
		t.Fatalf("value = %T, want tooldefs.StateResult", value)
	}
	out, ok := state.State.(watch.ToolResult)
	if !ok {
		t.Fatalf("state = %T, want watch.ToolResult", state.State)
	}
	return out
}

func TestMarshalWatchResult_TimerFieldsSurviveConfigToToolResult(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name               string
		cfg                *watchConfig
		afterSeconds       int
		repeatSeconds      int
		note               string
		progressIntervalMS int
	}{
		{
			name:          "repeat timer",
			cfg:           &watchConfig{timer: true, timerSeconds: 300, progressIntervalMS: 300000, note: "n"},
			repeatSeconds: 300,
			note:          "n",
		},
		{
			name:         "one-shot timer",
			cfg:          &watchConfig{timer: true, oneShot: true, timerSeconds: 600, progressIntervalMS: 600000},
			afterSeconds: 600,
		},
		{
			name:               "job progress watch",
			cfg:                &watchConfig{progressIntervalMS: 1000},
			progressIntervalMS: 1000,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out := watchToolResult(t, tc.cfg)
			if out.AfterSeconds != tc.afterSeconds {
				t.Errorf("after_seconds = %d, want %d", out.AfterSeconds, tc.afterSeconds)
			}
			if out.RepeatSeconds != tc.repeatSeconds {
				t.Errorf("repeat_seconds = %d, want %d", out.RepeatSeconds, tc.repeatSeconds)
			}
			if out.Note != tc.note {
				t.Errorf("note = %q, want %q", out.Note, tc.note)
			}
			if out.ProgressIntervalMS != tc.progressIntervalMS {
				t.Errorf("progress_interval_ms = %d, want %d", out.ProgressIntervalMS, tc.progressIntervalMS)
			}
		})
	}
}

func TestMarshalWatchResult_EventEverySurvivesConfigToToolResult(t *testing.T) {
	t.Parallel()
	cfg := &watchConfig{
		watchID:      "watch_every",
		sourcePublic: "self",
		events:       []string{"communicate"},
		triggerEvery: 2,
	}
	out := watchToolResult(t, cfg)
	if out.Every != 2 {
		t.Fatalf("every = %d, want 2", out.Every)
	}
	if got := watch.FormatResult(out); !strings.Contains(got, "events: communicate every 2") {
		t.Fatalf("create text = %q, want the every echo", got)
	}
}

func TestHubRosterLegacyCallListDeclaresUnavailableRemainder(t *testing.T) {
	t.Parallel()
	var calls []appwire.PendingAskCall
	for i := range appwire.MaxPendingAskComposites + 1 {
		calls = append(calls, appwire.PendingAskCall{TurnID: "turn-legacy", CallID: "call-" + strconv.Itoa(i)})
	}
	legacy := map[string]any{"version": 1, "instanceId": "instance-legacy", "revision": uint64(3), "calls": calls}
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	var pending appwire.PendingAskState
	if err := json.Unmarshal(raw, &pending); err != nil {
		t.Fatal(err)
	}
	if pending.CompositeTotal != 0 || pending.BootGeneration != "" || pending.CallsTruncated || len(pending.Calls) != appwire.MaxPendingAskComposites+1 {
		t.Fatalf("fixture is not a legacy complete list: %+v", pending)
	}
	jm, id := rosterTestWatch(t)
	entry := appwire.AttentionEntry{
		Ref: "remote:old-daemon", ID: "thread-legacy", RosterInstanceID: "instance-legacy",
		Level: "needs_you", AskPending: true, AskRevision: pending.Revision,
		PendingQuestion: &appwire.PendingQuestion{Question: "question-token", Count: 2 * len(pending.Calls)},
		CompositeList:   pending.Calls, CompositeTotal: pending.CompositeTotal,
	}
	if err := jm.OnHubRoster(id, rosterUpdate(1, false, appwire.RosterEvent{AttentionEntry: entry, Kind: "needs_you"})); err != nil {
		t.Fatal(err)
	}
	sends := rosterTestEvents(t, jm, id)
	if len(sends) != 1 {
		t.Fatalf("roster sends=%d, want 1", len(sends))
	}
	rows := rosterFrameEntries(t, sends[0].Frame)
	var rawRows []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(rosterFrameField(sends[0].Frame, "roster_events: ")), &rawRows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("roster rows=%d, want 1", len(rows))
	}
	got := struct {
		appwire.AttentionEntry
		TruncatedList bool
		ListReason    string
	}{rows[0].AttentionEntry, rosterJSONFieldForTest[bool](t, rawRows[0], "truncatedList"), rosterJSONFieldForTest[string](t, rawRows[0], "listReason")}
	if !reflect.DeepEqual(got.CompositeList, calls[:appwire.MaxPendingAskComposites]) || got.CompositeTotal != len(calls) || !got.TruncatedList || got.ListReason != "unavailable" || got.AskPageable {
		t.Errorf("legacy remainder lost: total=%d calls=%d truncated=%v reason=%q pageable=%v", got.CompositeTotal, len(got.CompositeList), got.TruncatedList, got.ListReason, got.AskPageable)
	}
	if len(entry.CompositeList) != len(calls) || entry.CompositeTotal != 0 {
		t.Errorf("frame changed its input: %+v", entry)
	}
}

func TestManagerWatchResyncKeepsCompletionWatchArmedWithoutNotice(t *testing.T) {
	jm := newHubWatchManager(t)
	watch, err := configureHubWatch(jm, "local:worker", "worker-instance", "1", "local:manager", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	meta := appwire.SessionObservationMetadata{Ref: "local:worker", InstanceID: "worker-instance", GenerationID: "1"}
	resync := appwire.SessionWatchUpdate{Metadata: meta, Notification: appwire.NotificationMessage(appwire.NotifyEvenerThreadResync, appwire.ThreadResyncParams{Ref: meta.Ref}).Notification}
	observeRecovery(t, jm, watch.WatchID, resync, resync)
	hs, ok := jm.TestSnapshot().HubStates[watch.WatchID]
	suspended := ok && hs.Suspended
	if !ok {
		t.Fatal("resync ended durable completion watch")
	}
	if suspended {
		t.Fatal("resync suspended a watch whose observation never stopped")
	}
	if notices := countWatchSends(t, jm, watch.WatchID, meta.Ref+"#interruption"); notices != 0 {
		t.Fatalf("resync delivered %d interruption notices, want 0", notices)
	}
	accepted := true
	terminal := meta
	terminal.EntryID, terminal.TurnID, terminal.CausalKnown = "terminal:A", "A", true
	terminal.TerminalAccepted, terminal.EndTurn, terminal.EndReason = &accepted, true, "done"
	reRead := appwire.SessionWatchUpdate{Metadata: meta, Snapshot: &appwire.ThreadReadResponse{
		BootGeneration: "1",
		Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: meta.Ref, InstanceID: meta.InstanceID, ActiveTurnID: "A"}, Turns: []appwire.Turn{{
			ID:    "A",
			Items: []appwire.ThreadItem{{ID: "terminal:A", TranscriptKey: "terminal:A", Observation: &terminal}},
		}}},
	}}
	observeRecovery(t, jm, watch.WatchID, reRead)
	if jm.HubWatchPresent(watch.WatchID) {
		t.Fatal("recorded terminal verdict after resync did not complete the watch")
	}
	if got := countWatchSends(t, jm, watch.WatchID, "worker-instance/1/terminal:A:communicate:completed"); got != 1 {
		t.Fatalf("completion deliveries=%d want=1", got)
	}
}

func TestHubWatchDeliveryStampsSelfInfluenceAndTripsRunawayFuse(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	watch, err := configureHubWatch(jm, "local:worker", "worker-instance", "7@worker", "local:manager", []string{"communicate"}, false)
	if err != nil {
		t.Fatal(err)
	}
	jm.mu.Lock()
	_, cfg, ok := jm.watchConfigByIDLocked(watch.WatchID)
	if !ok {
		jm.mu.Unlock()
		t.Fatal("configured hub watch is missing")
	}
	priorIDs := make(map[string]struct{}, RunawaySelfInfluenceDepth)
	chain := make([]provenance.Entry, 0, RunawaySelfInfluenceDepth)
	for i := range RunawaySelfInfluenceDepth {
		id := fmt.Sprintf("wd_hub_prior_%d", i)
		priorIDs[id] = struct{}{}
		chain = append(chain, provenance.Entry{Kind: "watch", WatchID: watch.WatchID, WatchGeneration: cfg.generation, DeliveryID: id})
	}
	for id := range priorIDs {
		jm.watchSends.MarkDelivered(id)
	}
	jm.mu.Unlock()

	causal := &provenance.Causal{
		WatchKeys: []provenance.WatchKey{{WatchID: watch.WatchID, WatchGeneration: cfg.generation}},
		Chain:     chain,
	}
	if err := onHubObservation(jm, watch.WatchID, appwire.SessionWatchUpdate{
		Event: "communicate",
		Metadata: appwire.SessionObservationMetadata{
			Ref: "local:worker", InstanceID: "worker-instance", GenerationID: "7@worker",
			EntryID: "hub-self-influenced-entry", CausalKnown: true, Causal: causal,
		},
	}); err != nil {
		t.Fatal(err)
	}

	var dropped *jobstore.WatchSendState
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Kind == jobstore.EventWatchSendDropped && event.WatchSend != nil && event.WatchSend.DiagnosticReason == "runaway" {
			state := *event.WatchSend
			dropped = &state
		}
	}
	if dropped == nil {
		t.Fatal("hub self-influenced delivery did not trip the runaway drop at eight prior hops")
	}
	if dropped.SelfInfluenceDepth != RunawaySelfInfluenceDepth {
		t.Fatalf("dropped SelfInfluenceDepth = %d, want %d", dropped.SelfInfluenceDepth, RunawaySelfInfluenceDepth)
	}
}
