package agent

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
)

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
	run, _ := jm.runs.Get(rec.JobID)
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
	existing := jm.watches[key]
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
	if jm.terminalFlush == nil {
		jm.terminalFlush = make(map[*watchConfig]bool)
	}
	jm.terminalFlush[detached] = true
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
	cfg := jm.watches[key]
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
	stillReachable := jm.watches[key] == cfg
	jm.mu.Unlock()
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
	run, _ := jm.runs.Get(rec.JobID)
	key := watchKey{VisibleSessionID: jm.sessionID, Target: rec.JobID}
	cfg := jm.watches[key]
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
	cur, _ := jm.runs.Get(rec.JobID)
	stillRunning := cur == run
	stillWatching := jm.watches[key] == cfg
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
