package agent

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/provenance"
)

// TestDelegateShellRepairProducesWatchEndNoticeForFinishOnlyPrefix covers the
// earliest torn-batch prefix: the terminal event survived but the batch's
// notification and watch-clear records did not. A send watch must be cleared
// with the cross-session end notice the live terminal path would have sent, not
// dropped silently.
func TestDelegateShellRepairProducesWatchEndNoticeForFinishOnlyPrefix(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	path := filepath.Join(jobsDir(c.stateDir, "child-dlg_target"), "jobs.jsonl")

	started := time.Unix(10, 0).UTC()
	ended := time.Unix(20, 0).UTC()
	appendDelegateShellEventsAt(t, path,
		jobstore.Event{
			Kind:           jobstore.EventJobStarted,
			TS:             started,
			JobID:          "job-shell",
			Type:           jobstore.JobShell,
			OwnerSessionID: "child-dlg_target",
			StartedAt:      &started,
		},
		jobstore.Event{
			Kind:    jobstore.EventWatchRegistered,
			TS:      started,
			WatchID: "watch-shell",
			Watch: &jobstore.WatchEvent{
				Generation:       "watch-generation",
				OwnerSessionID:   "child-dlg_target",
				VisibleSessionID: "child-dlg_target",
				Target:           "job-shell",
				SendTo:           "receiver-session",
				ConfigHash:       "hash",
				Condition:        "terminal",
			},
		},
		jobstore.Event{
			Kind:        jobstore.EventJobFinished,
			TS:          ended,
			JobID:       "job-shell",
			Status:      jobstore.StatusStopped,
			Reason:      "runtime_lost",
			EndedAt:     &ended,
			TerminalGen: "terminal-finish-only",
		},
	)

	evidence, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence: %v", err)
	}
	plans, err := c.Reconcile(evidence)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(plans.shellRepairs) != 1 {
		t.Fatalf("shell repair plans = %#v, want one plan for the finish-only prefix", plans.shellRepairs)
	}
	if err := executeDelegateShellRepair(plans.shellRepairs[0], time.Unix(30, 0).UTC()); err != nil {
		t.Fatalf("executeDelegateShellRepair: %v", err)
	}

	records, watches := readDelegateShellStore(t, path)
	if record := records["job-shell"]; record == nil || record.Status != jobstore.StatusStopped || record.NotifyState != jobstore.NotifyPending {
		t.Fatalf("repaired shell from finish-only prefix = %#v, want stopped with pending notification", record)
	}
	if watch := watches["watch-shell"]; watch == nil || watch.Active {
		t.Fatalf("terminal watch after repair = %#v, want cleared", watch)
	}
	frames := watchEndNoticeFrames(t, path)
	if len(frames) != 1 || frames[0].Key.WatchID != "watch-shell" ||
		frames[0].Key.WatchGeneration != "watch-generation" ||
		frames[0].Key.ResolvedWatchedIdentity != "job-shell" ||
		frames[0].Key.ResolvedSendTo != "receiver-session" ||
		frames[0].Frame == "" {
		t.Fatalf("watch-end notice frames = %#v, want one for watch-shell to receiver-session", frames)
	}

	first, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile first repair: %v", err)
	}
	evidence, err = collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence after repair: %v", err)
	}
	plans, err = c.Reconcile(evidence)
	if err != nil {
		t.Fatalf("Reconcile after repair: %v", err)
	}
	for _, plan := range plans.shellRepairs {
		if err := executeDelegateShellRepair(plan, time.Unix(31, 0).UTC()); err != nil {
			t.Fatalf("executeDelegateShellRepair after repair: %v", err)
		}
	}
	second, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile second repair: %v", err)
	}
	if !bytes.Equal(first, second) {
		t.Fatalf("repair after a completed finish-only prefix appended again:\nfirst=%s\nsecond=%s", first, second)
	}
}

// TestDelegateShellRepairLeavesCallbackWatchForRestoreFromFinishOnlyPrefix
// covers a no-send callback watch on the same prefix. Its cancellation notice is
// routed by the child's restore, so the cold repair must leave the watch active
// rather than clear it with no notice.
func TestDelegateShellRepairLeavesCallbackWatchForRestoreFromFinishOnlyPrefix(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	path := filepath.Join(jobsDir(c.stateDir, "child-dlg_target"), "jobs.jsonl")
	started := time.Unix(10, 0).UTC()
	ended := time.Unix(20, 0).UTC()
	appendDelegateShellEventsAt(t, path,
		jobstore.Event{
			Kind:           jobstore.EventJobStarted,
			TS:             started,
			JobID:          "job-shell",
			Type:           jobstore.JobShell,
			OwnerSessionID: "child-dlg_target",
			StartedAt:      &started,
		},
		jobstore.Event{
			Kind:    jobstore.EventWatchRegistered,
			TS:      started,
			WatchID: "watch-shell",
			Watch: &jobstore.WatchEvent{
				Generation:       "watch-generation",
				OwnerSessionID:   "child-dlg_target",
				VisibleSessionID: "child-dlg_target",
				Target:           "job-shell",
				ConfigHash:       "hash",
				Condition:        "terminal",
			},
		},
		jobstore.Event{
			Kind:        jobstore.EventJobFinished,
			TS:          ended,
			JobID:       "job-shell",
			Status:      jobstore.StatusStopped,
			Reason:      "runtime_lost",
			EndedAt:     &ended,
			TerminalGen: "terminal-finish-only",
		},
	)
	evidence, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence: %v", err)
	}
	plans, err := c.Reconcile(evidence)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	// The terminal record is still at not_armed with no consumed marker, so the
	// cold repair must re-arm its notification. The repair must not touch the
	// no-send callback watch: only the child's restore can cancel it and tell
	// its receiver.
	if len(plans.shellRepairs) != 1 {
		t.Fatalf("shell repair plans = %#v, want one plan for the unsettled completion", plans.shellRepairs)
	}
	if err := executeDelegateShellRepair(plans.shellRepairs[0], time.Unix(30, 0).UTC()); err != nil {
		t.Fatalf("executeDelegateShellRepair: %v", err)
	}
	records, watches := readDelegateShellStore(t, path)
	if record := records["job-shell"]; record == nil || record.NotifyState != jobstore.NotifyPending {
		t.Fatalf("terminal shell after repair = %#v, want pending notification", record)
	}
	if watch := watches["watch-shell"]; watch == nil || !watch.Active {
		t.Fatalf("callback watch after cold repair = %#v, want left active for restore", watch)
	}
}

// TestDelegateShellRepairPreservesPendingOutputMatchFrameFromFinishOnlyPrefix
// covers the torn-batch prefix where the watch already matched and put its first
// output-match frame on the journal, but the crash lost the terminal batch's
// watch clear. The cold repair must clear the watch without synthesizing an end
// notice: a second frame at the same key and UpdateSeq would fold over the
// matched output and claim the watch never fired.
func TestDelegateShellRepairPreservesPendingOutputMatchFrameFromFinishOnlyPrefix(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	path := filepath.Join(jobsDir(c.stateDir, "child-dlg_target"), "jobs.jsonl")

	started := time.Unix(10, 0).UTC()
	matched := time.Unix(15, 0).UTC()
	ended := time.Unix(20, 0).UTC()
	key := jobstore.WatchSendKey{
		VisibleSessionID:        "child-dlg_target",
		WatchID:                 "watch-shell",
		WatchTarget:             "job-shell",
		ResolvedWatchedIdentity: "job-shell",
		ResolvedSendTo:          watch.Caller,
		WatchGeneration:         "watch-generation",
	}
	appendDelegateShellEventsAt(t, path,
		jobstore.Event{
			Kind:           jobstore.EventJobStarted,
			TS:             started,
			JobID:          "job-shell",
			Type:           jobstore.JobShell,
			OwnerSessionID: "child-dlg_target",
			StartedAt:      &started,
		},
		jobstore.Event{
			Kind:    jobstore.EventWatchRegistered,
			TS:      started,
			WatchID: "watch-shell",
			Watch: &jobstore.WatchEvent{
				Generation:       "watch-generation",
				OwnerSessionID:   "child-dlg_target",
				VisibleSessionID: "child-dlg_target",
				Target:           "job-shell",
				SendTo:           watch.Caller,
				ConfigHash:       "hash",
				Condition:        "output_match",
			},
		},
		jobstore.Event{
			Kind: jobstore.EventWatchSendPending,
			TS:   matched,
			WatchSend: &jobstore.WatchSendState{
				Key:        key,
				DeliveryID: "delivery-match",
				UpdateSeq:  1,
				Frame:      "matched output frame",
				CreatedAt:  matched,
				UpdatedAt:  matched,
			},
		},
		jobstore.Event{
			Kind:        jobstore.EventJobFinished,
			TS:          ended,
			JobID:       "job-shell",
			Status:      jobstore.StatusStopped,
			Reason:      "runtime_lost",
			EndedAt:     &ended,
			TerminalGen: "terminal-pending-match",
		},
	)

	evidence, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence: %v", err)
	}
	plans, err := c.Reconcile(evidence)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(plans.shellRepairs) != 1 {
		t.Fatalf("shell repair plans = %#v, want one plan for the finish-only prefix", plans.shellRepairs)
	}
	if err := executeDelegateShellRepair(plans.shellRepairs[0], time.Unix(30, 0).UTC()); err != nil {
		t.Fatalf("executeDelegateShellRepair: %v", err)
	}

	stored, err := jobstore.ReadEvents(path)
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	pending := jobstore.FoldWatchSends(stored).Pending[key]
	if pending == nil {
		t.Fatalf("pending watch sends after repair = %#v, want the output-match frame preserved", jobstore.FoldWatchSends(stored).Pending)
	}
	if pending.EndNotice || pending.DeliveryID != "delivery-match" || pending.Frame != "matched output frame" {
		t.Fatalf("pending watch send after repair = %#v, want the original output-match frame", pending)
	}
	if frames := watchEndNoticeFrames(t, path); len(frames) != 0 {
		t.Fatalf("watch-end notice frames after repair = %#v, want none: the generation already spoke", frames)
	}
	_, watches := readDelegateShellStore(t, path)
	if watch := watches["watch-shell"]; watch == nil || watch.Active {
		t.Fatalf("terminal watch after repair = %#v, want cleared with its pending send preserved", watch)
	}
}

// TestDelegateReconcileSkipsShellRepairPlanWithNoWork pins that a pending
// notification outside a stop, with no active terminal watch, does not create a
// repair plan. An empty plan would make the stop and bootstrap drains treat it
// as progress forever.
func TestDelegateReconcileSkipsShellRepairPlanWithNoWork(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	path := filepath.Join(jobsDir(c.stateDir, "child-dlg_target"), "jobs.jsonl")

	started := time.Unix(10, 0).UTC()
	ended := time.Unix(20, 0).UTC()
	appendDelegateShellEventsAt(t, path,
		jobstore.Event{
			Kind:           jobstore.EventJobStarted,
			TS:             started,
			JobID:          "job-shell",
			Type:           jobstore.JobShell,
			OwnerSessionID: "child-dlg_target",
			StartedAt:      &started,
		},
		jobstore.Event{
			Kind:        jobstore.EventJobFinished,
			TS:          ended,
			JobID:       "job-shell",
			Status:      jobstore.StatusStopped,
			Reason:      "runtime_lost",
			EndedAt:     &ended,
			TerminalGen: "terminal-no-watch",
		},
		jobstore.Event{
			Kind:        jobstore.EventJobNotificationPending,
			TS:          ended,
			JobID:       "job-shell",
			TerminalGen: "terminal-no-watch",
		},
	)
	evidence, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence: %v", err)
	}
	plans, err := c.Reconcile(evidence)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(plans.shellRepairs) != 0 {
		t.Fatalf("shell repair plans = %#v, want none without running work or an active terminal watch", plans.shellRepairs)
	}
}

// TestDelegateShellRepairConsumesPendingNotificationWithoutWatch keeps the
// stop-covered repair: a pending notification inside a stop is consumed even
// when there is no watch left to clear.
func TestDelegateShellRepairConsumesPendingNotificationWithoutWatch(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	started := time.Unix(10, 0).UTC()
	ended := time.Unix(20, 0).UTC()
	appendDelegateShellEventsAt(t, path,
		jobstore.Event{
			Kind:           jobstore.EventJobStarted,
			TS:             started,
			JobID:          "job-shell",
			Type:           jobstore.JobShell,
			OwnerSessionID: "child-dlg_target",
			StartedAt:      &started,
		},
		jobstore.Event{
			Kind:        jobstore.EventJobFinished,
			TS:          ended,
			JobID:       "job-shell",
			Status:      jobstore.StatusStopped,
			Reason:      "runtime_lost",
			EndedAt:     &ended,
			TerminalGen: "terminal-covered",
		},
		jobstore.Event{
			Kind:        jobstore.EventJobNotificationPending,
			TS:          ended,
			JobID:       "job-shell",
			TerminalGen: "terminal-covered",
		},
	)
	plan := delegateShellRepairPlan{
		delegateID:          "dlg_target",
		storePath:           path,
		pendingNotification: []shellNotificationIdentity{{jobID: "job-shell", terminalGeneration: "terminal-covered"}},
		suppressOwnerNotify: true,
	}
	if err := executeDelegateShellRepair(plan, time.Unix(30, 0).UTC()); err != nil {
		t.Fatalf("executeDelegateShellRepair: %v", err)
	}
	records, _ := readDelegateShellStore(t, path)
	if record := records["job-shell"]; record == nil || record.NotifyState != jobstore.NotifyConsumed {
		t.Fatalf("covered pending notification = %#v, want consumed", record)
	}
}

// TestDelegateStopCompletesWithUnrelatedPendingNotification drives the stop
// reconcile loop with a sibling delegate that has a terminal pending
// notification and no watch. That plan must not exist: the stop driver treats a
// non-empty shell repair list as progress and would loop forever.
func TestDelegateStopCompletesWithUnrelatedPendingNotification(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	seedDelegateControllerIdle(t, c, "dlg_other", "")
	started := time.Unix(10, 0).UTC()
	ended := time.Unix(20, 0).UTC()
	appendDelegateShellEventsAt(t, filepath.Join(jobsDir(c.stateDir, "child-dlg_other"), "jobs.jsonl"),
		jobstore.Event{
			Kind:           jobstore.EventJobStarted,
			TS:             started,
			JobID:          "job-other",
			Type:           jobstore.JobShell,
			OwnerSessionID: "child-dlg_other",
			StartedAt:      &started,
		},
		jobstore.Event{
			Kind:        jobstore.EventJobFinished,
			TS:          ended,
			JobID:       "job-other",
			Status:      jobstore.StatusCompleted,
			Reason:      "exit_zero",
			EndedAt:     &ended,
			TerminalGen: "terminal-other",
		},
		jobstore.Event{
			Kind:        jobstore.EventJobNotificationPending,
			TS:          ended,
			JobID:       "job-other",
			TerminalGen: "terminal-other",
		},
	)

	result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	for pass := range 5 {
		select {
		case <-result.done:
			return
		default:
		}
		c.mu.Lock()
		stop := c.stop
		c.mu.Unlock()
		req, current := c.stopReconcileRequirements(stop)
		if !current {
			t.Fatalf("pass %d: stop requirements stale", pass)
		}
		ev, err := collectDelegateReconcileEvidence(c.stateDir, req)
		if err != nil {
			t.Fatalf("pass %d: collect evidence: %v", pass, err)
		}
		plans, err := c.Reconcile(ev)
		if err != nil {
			t.Fatalf("pass %d: Reconcile: %v", pass, err)
		}
		for _, plan := range plans.shellRepairs {
			if err := executeDelegateShellRepair(plan, time.Unix(30, 0).UTC()); err != nil {
				t.Fatalf("pass %d: execute repair: %v", pass, err)
			}
		}
		if plans.retirementRelease != nil {
			plans.retirementRelease()
		}
	}
	t.Fatalf("stop never completed after 5 reconcile passes with an unrelated pending notification")
}

// TestDelegateShellRepairRestoresBackgroundNotificationFromFinishOnlyPrefix
// covers the finish-only prefix of a background shell: it must regain the
// completion notification it was always going to send.
func TestDelegateShellRepairRestoresBackgroundNotificationFromFinishOnlyPrefix(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	path := filepath.Join(jobsDir(c.stateDir, "child-dlg_target"), "jobs.jsonl")
	started := time.Unix(10, 0).UTC()
	ended := time.Unix(20, 0).UTC()
	appendDelegateShellEventsAt(t, path,
		jobstore.Event{
			Kind:           jobstore.EventJobStarted,
			TS:             started,
			JobID:          "job-background",
			Type:           jobstore.JobShell,
			OwnerSessionID: "child-dlg_target",
			Background:     true,
			StartedAt:      &started,
		},
		jobstore.Event{
			Kind:        jobstore.EventJobFinished,
			TS:          ended,
			JobID:       "job-background",
			Status:      jobstore.StatusCompleted,
			Reason:      "exit_zero",
			EndedAt:     &ended,
			TerminalGen: "terminal-background",
		},
	)
	evidence, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence: %v", err)
	}
	plans, err := c.Reconcile(evidence)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(plans.shellRepairs) != 1 {
		t.Fatalf("shell repair plans = %#v, want one plan for the background finish-only prefix", plans.shellRepairs)
	}
	if err := executeDelegateShellRepair(plans.shellRepairs[0], time.Unix(30, 0).UTC()); err != nil {
		t.Fatalf("executeDelegateShellRepair: %v", err)
	}
	records, _ := readDelegateShellStore(t, path)
	if record := records["job-background"]; record == nil || record.NotifyState != jobstore.NotifyPending {
		t.Fatalf("background shell after repair = %#v, want pending notification", record)
	}

	evidence, err = collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence after repair: %v", err)
	}
	plans, err = c.Reconcile(evidence)
	if err != nil {
		t.Fatalf("Reconcile after repair: %v", err)
	}
	if len(plans.shellRepairs) != 0 {
		t.Fatalf("notification repair repeated after landing: %#v", plans.shellRepairs)
	}
}

// TestDelegateShellRepairConsumesUnnotifiedBackgroundNotification pins the
// stop-covered variant: the lost completion notification is consumed, not
// queued for an owner the stop is shutting down.
func TestDelegateShellRepairConsumesUnnotifiedBackgroundNotification(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	started := time.Unix(10, 0).UTC()
	ended := time.Unix(20, 0).UTC()
	appendDelegateShellEventsAt(t, path,
		jobstore.Event{
			Kind:           jobstore.EventJobStarted,
			TS:             started,
			JobID:          "job-background",
			Type:           jobstore.JobShell,
			OwnerSessionID: "child-dlg_target",
			Background:     true,
			StartedAt:      &started,
		},
		jobstore.Event{
			Kind:        jobstore.EventJobFinished,
			TS:          ended,
			JobID:       "job-background",
			Status:      jobstore.StatusCompleted,
			Reason:      "exit_zero",
			EndedAt:     &ended,
			TerminalGen: "terminal-background",
		},
	)
	plan := delegateShellRepairPlan{
		delegateID:          "dlg_target",
		storePath:           path,
		unnotifiedTerminal:  []shellNotificationIdentity{{jobID: "job-background", terminalGeneration: "terminal-background"}},
		suppressOwnerNotify: true,
	}
	if err := executeDelegateShellRepair(plan, time.Unix(30, 0).UTC()); err != nil {
		t.Fatalf("executeDelegateShellRepair: %v", err)
	}
	records, _ := readDelegateShellStore(t, path)
	if record := records["job-background"]; record == nil || record.NotifyState != jobstore.NotifyConsumed {
		t.Fatalf("suppressed background notification = %#v, want consumed", record)
	}
}

// TestDelegateShellRepairRestoresForegroundRuntimeTimeoutNotificationFromFinishOnlyPrefix
// covers a foreground shell that hit its max_runtime_ms limit: that path arms a
// completion notification even though the record is not Background, so a
// finish-only prefix leaves the terminal job at not_armed. The cold repair must
// arm it like the background case, or cold bootstrap has no pending
// notification to deliver.
func TestDelegateShellRepairRestoresForegroundRuntimeTimeoutNotificationFromFinishOnlyPrefix(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	path := filepath.Join(jobsDir(c.stateDir, "child-dlg_target"), "jobs.jsonl")
	started := time.Unix(10, 0).UTC()
	ended := time.Unix(20, 0).UTC()
	appendDelegateShellEventsAt(t, path,
		jobstore.Event{
			Kind:           jobstore.EventJobStarted,
			TS:             started,
			JobID:          "job-foreground-timeout",
			Type:           jobstore.JobShell,
			OwnerSessionID: "child-dlg_target",
			StartedAt:      &started,
		},
		jobstore.Event{
			Kind:        jobstore.EventJobFinished,
			TS:          ended,
			JobID:       "job-foreground-timeout",
			Status:      jobstore.StatusStopped,
			Reason:      "run_timeout",
			EndedAt:     &ended,
			TerminalGen: "terminal-foreground-timeout",
		},
	)
	evidence, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence: %v", err)
	}
	plans, err := c.Reconcile(evidence)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(plans.shellRepairs) != 1 {
		t.Fatalf("shell repair plans = %#v, want one plan for the foreground runtime-timeout finish-only prefix", plans.shellRepairs)
	}
	if err := executeDelegateShellRepair(plans.shellRepairs[0], time.Unix(30, 0).UTC()); err != nil {
		t.Fatalf("executeDelegateShellRepair: %v", err)
	}
	records, _ := readDelegateShellStore(t, path)
	if record := records["job-foreground-timeout"]; record == nil || record.NotifyState != jobstore.NotifyPending || record.TerminalGen != "terminal-foreground-timeout" {
		t.Fatalf("foreground runtime-timeout shell after repair = %#v, want pending notification for its terminal generation", record)
	}

	evidence, err = collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence after repair: %v", err)
	}
	plans, err = c.Reconcile(evidence)
	if err != nil {
		t.Fatalf("Reconcile after repair: %v", err)
	}
	if len(plans.shellRepairs) != 0 {
		t.Fatalf("notification repair repeated after landing: %#v", plans.shellRepairs)
	}
}

// TestDelegateShellRepairRestoresForegroundKeptCompletionNotification covers a
// foreground shell kept as a durable job because its output could not ride
// inline: the live path settles its notification only after the tool reply is
// durable. A crash between job_finished and that settlement leaves a terminal
// not_armed record with no consumed marker; cold bootstrap must re-arm it, or
// the kept result is undisclosed until an explicit resume (#5834 review).
func TestDelegateShellRepairRestoresForegroundKeptCompletionNotification(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	path := filepath.Join(jobsDir(c.stateDir, "child-dlg_target"), "jobs.jsonl")
	started := time.Unix(10, 0).UTC()
	ended := time.Unix(20, 0).UTC()
	appendDelegateShellEventsAt(t, path,
		jobstore.Event{
			Kind:           jobstore.EventJobStarted,
			TS:             started,
			JobID:          "job-kept",
			Type:           jobstore.JobShell,
			OwnerSessionID: "child-dlg_target",
			StartedAt:      &started,
		},
		jobstore.Event{
			Kind:        jobstore.EventJobFinished,
			TS:          ended,
			JobID:       "job-kept",
			Status:      jobstore.StatusCompleted,
			Reason:      "exit_zero",
			EndedAt:     &ended,
			TerminalGen: "terminal-kept",
		},
	)
	evidence, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence: %v", err)
	}
	plans, err := c.Reconcile(evidence)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(plans.shellRepairs) != 1 {
		t.Fatalf("shell repair plans = %#v, want one plan for the unsettled kept completion", plans.shellRepairs)
	}
	if err := executeDelegateShellRepair(plans.shellRepairs[0], time.Unix(30, 0).UTC()); err != nil {
		t.Fatalf("executeDelegateShellRepair: %v", err)
	}
	records, _ := readDelegateShellStore(t, path)
	if record := records["job-kept"]; record == nil || record.NotifyState != jobstore.NotifyPending {
		t.Fatalf("kept completion after repair = %#v, want pending notification", record)
	}
	evidence, err = collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence after repair: %v", err)
	}
	plans, err = c.Reconcile(evidence)
	if err != nil {
		t.Fatalf("Reconcile after repair: %v", err)
	}
	if len(plans.shellRepairs) != 0 {
		t.Fatalf("notification repair repeated after landing: %#v", plans.shellRepairs)
	}
}

// TestDelegateShellRepairWatchEndNoticeMatchesLiveTerminalSend copies a live
// stable-receiver watch journal before its terminal finish, lets the live
// manager finalize the job, and then repairs the copied journal cold. Both
// paths must produce the same pending end-notice state apart from the generated
// delivery identity, live timestamps, and the note only the live frame carries.
func TestDelegateShellRepairWatchEndNoticeMatchesLiveTerminalSend(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		note string
	}{
		{name: "without note"},
		{name: "with note", note: "watch-note-7b1f"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			controller, _ := newDelegateControllerTestHarness(t, 2, 1)
			seedDelegateControllerRunning(t, controller, "dlg_source", "")
			seedDelegateControllerRunning(t, controller, "dlg_receiver", "")
			jm, err := newJobManager(controller.stateDir, testOwnerSessionID, func(delivery.JobNotification) {})
			if err != nil {
				t.Fatalf("newJobManager: %v", err)
			}
			t.Cleanup(func() { _ = jm.closeStoreOnly() })
			jm.watchTree = controller
			frozen := freezeClock(jm)
			upstream := provenance.WithWatch(nil, "watch-upstream", "generation-upstream", "delivery-upstream", jm.sessionID, "job-upstream")
			jm.currentProvenance = func() *provenance.Causal {
				return provenance.Clone(upstream)
			}
			rec, err := jm.createShell(createShellOpts{Command: "watch shell"})
			if err != nil {
				t.Fatalf("createShell: %v", err)
			}
			if _, err := jm.configureWatch(watch.Request{
				Target:             rec.JobID,
				Source:             "dlg_source",
				SourceGeneration:   1,
				OutputMatch:        "never-match",
				Note:               tc.note,
				StableReceiver:     true,
				ReceiverSessionID:  "child-dlg_receiver",
				ReceiverDelegateID: "dlg_receiver",
			}); err != nil {
				t.Fatalf("configureWatch: %v", err)
			}
			cfg := onlyWatchConfigForTest(t, jm)

			livePath := filepath.Join(jobsDir(controller.stateDir, jm.sessionID), "jobs.jsonl")
			beforeFinish, err := os.ReadFile(livePath)
			if err != nil {
				t.Fatalf("ReadFile live journal: %v", err)
			}
			coldPath := filepath.Join(t.TempDir(), "jobs.jsonl")
			if err := os.WriteFile(coldPath, beforeFinish, 0o644); err != nil {
				t.Fatalf("WriteFile cold journal: %v", err)
			}

			ended := time.Unix(20, 0).UTC()
			appendDelegateShellEventsAt(t, coldPath, shellFinishedJournalEvent(ended, rec.JobID, "terminal-recovery", upstream))

			if err := jm.finalize(rec.JobID, jobstore.StatusStopped, "runtime_lost", nil); err != nil {
				t.Fatalf("finalize: %v", err)
			}
			repairNow := time.Unix(2000, 0).UTC()
			if err := executeDelegateShellRepair(delegateShellRepairPlan{
				delegateID:          "dlg_source",
				storePath:           coldPath,
				terminalWatchJobIDs: []string{rec.JobID},
			}, repairNow); err != nil {
				t.Fatalf("executeDelegateShellRepair: %v", err)
			}

			liveEvents, err := jobstore.ReadEvents(livePath)
			if err != nil {
				t.Fatalf("ReadEvents live: %v", err)
			}
			coldEvents, err := jobstore.ReadEvents(coldPath)
			if err != nil {
				t.Fatalf("ReadEvents cold: %v", err)
			}
			livePending, livePendingIndex, _ := watchEndNoticeAndClear(t, liveEvents, cfg.watchID)
			coldPending, coldPendingIndex, coldClearIndex := watchEndNoticeAndClear(t, coldEvents, cfg.watchID)
			if coldClearIndex <= coldPendingIndex {
				t.Fatalf("cold repair pending %d must precede clear %d", coldPendingIndex, coldClearIndex)
			}

			wantKey := jobstore.WatchSendKey{
				VisibleSessionID:        jm.sessionID,
				WatchID:                 cfg.watchID,
				WatchTarget:             rec.JobID,
				ResolvedWatchedIdentity: rec.JobID,
				ResolvedSendTo:          watch.StableReceiverTarget,
				WatchGeneration:         cfg.generation,
			}
			for _, got := range []struct {
				name  string
				state jobstore.WatchSendState
			}{{"live", livePending}, {"cold", coldPending}} {
				state := got.state
				if state.Key != wantKey {
					t.Fatalf("%s key = %#v, want %#v", got.name, state.Key, wantKey)
				}
				if state.DeliveryID == "" || state.UpdateSeq != 1 || state.TriggerIdentity != rec.JobID || state.TriggerReason == "" {
					t.Fatalf("%s state = %#v, want delivery id, update seq 1, trigger identity and reason", got.name, state)
				}
				if state.ReceiverSessionID != "child-dlg_receiver" || state.ReceiverDelegateID != "dlg_receiver" ||
					state.SourceDelegateID != "dlg_source" || state.SourceDelegateGeneration != 1 || !state.StableReceiver {
					t.Fatalf("%s state = %#v, want stable receiver routing fields", got.name, state)
				}
				if state.SelfInfluenceDepth != 0 || state.NotificationJobID != "" || state.CoalescedCount != 0 || state.DiagnosticReason != "" {
					t.Fatalf("%s state = %#v, want no fuse depth, notification job, coalescing or diagnostic", got.name, state)
				}
				wantProv := provenance.WithWatch(upstream, cfg.watchID, cfg.generation, state.DeliveryID, jm.sessionID, rec.JobID)
				if !reflect.DeepEqual(state.Provenance, wantProv) {
					t.Fatalf("%s provenance = %#v, want %#v", got.name, state.Provenance, wantProv)
				}
			}
			if livePending.DeliveryID == coldPending.DeliveryID {
				t.Fatalf("live and cold delivery ids both %q, want independently generated ids", livePending.DeliveryID)
			}
			if livePending.CreatedAt != frozen || livePending.UpdatedAt != frozen {
				t.Fatalf("live timestamps = (%v, %v), want frozen %v", livePending.CreatedAt, livePending.UpdatedAt, frozen)
			}
			if !coldPending.CreatedAt.IsZero() || !coldPending.UpdatedAt.IsZero() {
				t.Fatalf("cold timestamps = (%v, %v), want zero", coldPending.CreatedAt, coldPending.UpdatedAt)
			}
			if liveEvents[livePendingIndex].TS != frozen {
				t.Fatalf("live pending event TS = %v, want %v", liveEvents[livePendingIndex].TS, frozen)
			}
			if coldEvents[coldPendingIndex].TS != repairNow || coldEvents[coldClearIndex].TS != repairNow {
				t.Fatalf("cold pending/clear TS = (%v, %v), want %v", coldEvents[coldPendingIndex].TS, coldEvents[coldClearIndex].TS, repairNow)
			}
			for _, got := range []struct {
				name string
				path string
			}{{"live", livePath}, {"cold", coldPath}} {
				_, watches := readDelegateShellStore(t, got.path)
				if watch := watches[cfg.watchID]; watch == nil || watch.Active {
					t.Fatalf("%s watch after terminal handling = %#v, want cleared", got.name, watch)
				}
			}

			liveNormalized := normalizeWatchEndNoticeState(livePending)
			coldNormalized := normalizeWatchEndNoticeState(coldPending)
			if tc.note == "" {
				if liveNormalized.Frame != coldNormalized.Frame {
					t.Fatalf("normalized frames differ without a note:\nlive=%q\ncold=%q", liveNormalized.Frame, coldNormalized.Frame)
				}
			} else {
				if !strings.Contains(livePending.Frame, tc.note) {
					t.Fatalf("live frame = %q, want recovery note %q", livePending.Frame, tc.note)
				}
				if strings.Contains(coldPending.Frame, tc.note) {
					t.Fatalf("cold frame = %q, recovery must omit the note %q", coldPending.Frame, tc.note)
				}
				lines := strings.SplitAfter(liveNormalized.Frame, "\n")
				kept := slices.DeleteFunc(lines, func(line string) bool { return strings.Contains(line, tc.note) })
				if len(kept) == len(lines) {
					t.Fatalf("live frame %q has no line containing note %q", liveNormalized.Frame, tc.note)
				}
				if got := strings.Join(kept, ""); got != coldNormalized.Frame {
					t.Fatalf("cold frame differs beyond the omitted note:\nlive without note=%q\ncold=%q", got, coldNormalized.Frame)
				}
				liveNormalized.Frame, coldNormalized.Frame = "", ""
			}
			if !reflect.DeepEqual(liveNormalized, coldNormalized) {
				t.Fatalf("normalized pending states differ:\nlive=%#v\ncold=%#v", liveNormalized, coldNormalized)
			}
		})
	}
}

// TestDelegateShellRepairOrdersWatchEndNoticesBeforeClears exercises one
// repair over sorted terminal watch generations: two never-spoke watches get
// pending end notices before their clears, a spoke generation is cleared
// without a replacement end notice, and the watched alias resolves to the
// terminal job identity.
func TestDelegateShellRepairOrdersWatchEndNoticesBeforeClears(t *testing.T) {
	t.Parallel()
	started := time.Unix(10, 0).UTC()
	ended := time.Unix(20, 0).UTC()
	upstream := provenance.WithWatch(nil, "watch-upstream", "generation-upstream", "delivery-upstream", "child-dlg_target", "job-upstream")
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	appendDelegateShellEventsAt(t, path,
		shellStartedJournalEvent(started, "job-shell", "child-dlg_target", upstream),
		shellFinishedJournalEvent(ended, "job-shell", "terminal-order", upstream),
		registeredWatchJournalEvent(started, "child-dlg_target", "job-shell", "watch-a", "gen-a", watch.Watched, nil),
		registeredWatchJournalEvent(started, "child-dlg_target", "job-shell", "watch-b", "gen-b", "receiver-session", &jobstore.WatchConfigSnapshot{
			Target:                   "job-shell",
			ReceiverSessionID:        "receiver-session",
			ReceiverDelegateID:       "dlg_receiver",
			Source:                   "dlg_source",
			SourceDelegateID:         "dlg_source",
			SourceDelegateGeneration: 2,
			StableReceiver:           true,
			Note:                     "do not replay",
		}),
		registeredWatchJournalEvent(started, "child-dlg_target", "job-shell", "watch-c", "gen-c", "receiver-c", nil),
		jobstore.Event{
			Kind: jobstore.EventWatchSendDelivered,
			TS:   ended,
			WatchSend: &jobstore.WatchSendState{
				Key: jobstore.WatchSendKey{
					VisibleSessionID:        "child-dlg_target",
					WatchID:                 "watch-c",
					WatchTarget:             "job-shell",
					ResolvedWatchedIdentity: "job-shell",
					ResolvedSendTo:          "receiver-c",
					WatchGeneration:         "gen-c",
				},
				DeliveryID: "delivery-spoken",
				UpdateSeq:  1,
				Frame:      "spoken frame",
			},
		},
	)
	before, err := jobstore.ReadEvents(path)
	if err != nil {
		t.Fatalf("ReadEvents before repair: %v", err)
	}
	repairNow := time.Unix(2000, 0).UTC()
	if err := executeDelegateShellRepair(delegateShellRepairPlan{
		delegateID:          "dlg_target",
		storePath:           path,
		terminalWatchJobIDs: []string{"job-shell"},
	}, repairNow); err != nil {
		t.Fatalf("executeDelegateShellRepair: %v", err)
	}
	after, err := jobstore.ReadEvents(path)
	if err != nil {
		t.Fatalf("ReadEvents after repair: %v", err)
	}
	if len(after)-len(before) != 5 {
		t.Fatalf("repair appended %d events, want 5: %#v", len(after)-len(before), after[len(before):])
	}
	appended := after[len(before):]
	wantOrder := []struct {
		kind    jobstore.EventKind
		watchID string
	}{
		{kind: jobstore.EventWatchSendPending, watchID: "watch-a"},
		{kind: jobstore.EventWatchCleared, watchID: "watch-a"},
		{kind: jobstore.EventWatchSendPending, watchID: "watch-b"},
		{kind: jobstore.EventWatchCleared, watchID: "watch-b"},
		{kind: jobstore.EventWatchCleared, watchID: "watch-c"},
	}
	for i, want := range wantOrder {
		got := appended[i]
		watchID := got.WatchID
		if watchID == "" && got.WatchSend != nil {
			watchID = got.WatchSend.Key.WatchID
		}
		if got.Kind != want.kind || watchID != want.watchID || got.TS != repairNow {
			t.Fatalf("appended event %d = %#v, want %s for %s at %v", i, got, want.kind, want.watchID, repairNow)
		}
	}
	first := appended[0].WatchSend
	second := appended[2].WatchSend
	if first == nil || second == nil {
		t.Fatalf("pending events = %#v and %#v, want watch send states", appended[0], appended[2])
	}
	wantKey := func(watchID, generation, sendTo string) jobstore.WatchSendKey {
		return jobstore.WatchSendKey{
			VisibleSessionID:        "child-dlg_target",
			WatchID:                 watchID,
			WatchTarget:             "job-shell",
			ResolvedWatchedIdentity: "job-shell",
			ResolvedSendTo:          sendTo,
			WatchGeneration:         generation,
		}
	}
	if first.Key != wantKey("watch-a", "gen-a", "job-shell") {
		t.Fatalf("watch-a key = %#v, want watched alias resolved", first.Key)
	}
	if second.Key != wantKey("watch-b", "gen-b", "receiver-session") {
		t.Fatalf("watch-b key = %#v, want stable receiver destination preserved", second.Key)
	}
	if second.ReceiverSessionID != "receiver-session" || second.ReceiverDelegateID != "dlg_receiver" ||
		second.SourceDelegateID != "dlg_source" || second.SourceDelegateGeneration != 2 || !second.StableReceiver {
		t.Fatalf("watch-b routing = %#v, want stable receiver fields preserved", second)
	}
	if first.TriggerIdentity != "job-shell" || second.TriggerIdentity != "job-shell" ||
		first.TriggerReason == "" || first.TriggerReason != second.TriggerReason {
		t.Fatalf("trigger identities/reasons = (%q, %q) and (%q, %q), want the same terminal trigger", first.TriggerIdentity, first.TriggerReason, second.TriggerIdentity, second.TriggerReason)
	}
	if first.DeliveryID == "" || second.DeliveryID == "" || first.DeliveryID == second.DeliveryID || !first.EndNotice || !second.EndNotice {
		t.Fatalf("delivery ids/end notice = (%q, %v) and (%q, %v), want distinct ids and end notices", first.DeliveryID, first.EndNotice, second.DeliveryID, second.EndNotice)
	}
	if strings.Contains(second.Frame, "do not replay") {
		t.Fatalf("watch-b end notice frame = %q, cold repair must omit the stored note", second.Frame)
	}
	for _, got := range []struct {
		name  string
		state jobstore.WatchSendState
	}{{"watch-a", *first}, {"watch-b", *second}} {
		if got.state.Frame == "" || got.state.UpdateSeq != 1 || !got.state.CreatedAt.IsZero() || !got.state.UpdatedAt.IsZero() {
			t.Fatalf("%s update seq/frame/timestamps = %#v, want seq 1 with frame and zero timestamps", got.name, got.state)
		}
		if !provenance.ContainsWatch(got.state.Provenance, "watch-upstream", "generation-upstream") ||
			!provenance.ContainsWatch(got.state.Provenance, got.state.Key.WatchID, got.state.Key.WatchGeneration) {
			t.Fatalf("%s provenance = %#v, want upstream and own watch keys", got.name, got.state.Provenance)
		}
		if provenance.LatestDeliveryID(got.state.Provenance) != got.state.DeliveryID {
			t.Fatalf("%s provenance = %#v, want latest delivery %q", got.name, got.state.Provenance, got.state.DeliveryID)
		}
	}
	records, watches := readDelegateShellStore(t, path)
	if record := records["job-shell"]; record == nil || record.Status != jobstore.StatusStopped {
		t.Fatalf("repaired terminal record = %#v, want stopped job", record)
	}
	for _, watchID := range []string{"watch-a", "watch-b", "watch-c"} {
		if watch := watches[watchID]; watch == nil || watch.Active {
			t.Fatalf("%s after repair = %#v, want cleared", watchID, watch)
		}
	}
}

// TestDelegateShellRepairLeavesUnresolvedSendDestinationWatchActive proves a
// terminal watch whose watched-alias send target cannot resolve is left active
// without appending an end notice or a clear, so the child's restore path can
// still route it.
func TestDelegateShellRepairLeavesUnresolvedSendDestinationWatchActive(t *testing.T) {
	t.Parallel()
	started := time.Unix(10, 0).UTC()
	ended := time.Unix(20, 0).UTC()
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	appendDelegateShellEventsAt(t, path,
		shellStartedJournalEvent(started, "self", "child-dlg_target", nil),
		registeredWatchJournalEvent(started, "child-dlg_target", "self", "watch-shell", "gen-shell", watch.Watched, nil),
		shellFinishedJournalEvent(ended, "self", "terminal-unresolved", nil),
	)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile before repair: %v", err)
	}
	if err := executeDelegateShellRepair(delegateShellRepairPlan{
		delegateID:          "dlg_target",
		storePath:           path,
		terminalWatchJobIDs: []string{"self"},
	}, time.Unix(2000, 0).UTC()); err != nil {
		t.Fatalf("executeDelegateShellRepair: %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile after repair: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("unresolved watch repair modified the journal:\nbefore=%s\nafter=%s", before, after)
	}
	_, watches := readDelegateShellStore(t, path)
	if watch := watches["watch-shell"]; watch == nil || !watch.Active {
		t.Fatalf("unresolved watch after repair = %#v, want active for restore", watch)
	}
}

func watchEndNoticeFrames(t *testing.T, path string) []jobstore.WatchSendState {
	t.Helper()
	events, err := jobstore.ReadEvents(path)
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	var frames []jobstore.WatchSendState
	for _, event := range events {
		if event.Kind == jobstore.EventWatchSendPending && event.WatchSend != nil && event.WatchSend.EndNotice {
			frames = append(frames, *event.WatchSend)
		}
	}
	return frames
}

func shellStartedJournalEvent(started time.Time, jobID, ownerSessionID string, upstream *provenance.Causal) jobstore.Event {
	return jobstore.Event{
		Kind:           jobstore.EventJobStarted,
		TS:             started,
		JobID:          jobID,
		Type:           jobstore.JobShell,
		OwnerSessionID: ownerSessionID,
		StartedAt:      &started,
		Provenance:     provenance.Clone(upstream),
	}
}

func shellFinishedJournalEvent(ended time.Time, jobID, terminalGen string, upstream *provenance.Causal) jobstore.Event {
	return jobstore.Event{
		Kind:        jobstore.EventJobFinished,
		TS:          ended,
		JobID:       jobID,
		Status:      jobstore.StatusStopped,
		Reason:      "runtime_lost",
		EndedAt:     &ended,
		TerminalGen: terminalGen,
		Provenance:  provenance.Clone(upstream),
	}
}

func registeredWatchJournalEvent(registered time.Time, ownerSessionID, target, watchID, generation, sendTo string, config *jobstore.WatchConfigSnapshot) jobstore.Event {
	return jobstore.Event{
		Kind:    jobstore.EventWatchRegistered,
		TS:      registered,
		WatchID: watchID,
		Watch: &jobstore.WatchEvent{
			Generation:       generation,
			OwnerSessionID:   ownerSessionID,
			VisibleSessionID: ownerSessionID,
			Target:           target,
			SendTo:           sendTo,
			ConfigHash:       "hash-" + watchID,
			Condition:        "terminal",
			Config:           config,
		},
	}
}

func watchEndNoticeAndClear(t *testing.T, events []jobstore.Event, watchID string) (jobstore.WatchSendState, int, int) {
	t.Helper()
	var state jobstore.WatchSendState
	pendingIndex := -1
	clearIndex := -1
	for i, event := range events {
		switch {
		case event.Kind == jobstore.EventWatchSendPending && event.WatchSend != nil &&
			event.WatchSend.Key.WatchID == watchID && event.WatchSend.EndNotice:
			if pendingIndex >= 0 {
				t.Fatalf("found multiple end notices for %s", watchID)
			}
			pendingIndex = i
			state = *event.WatchSend
		case event.Kind == jobstore.EventWatchCleared && event.WatchID == watchID:
			endReason := ""
			if event.Watch != nil {
				endReason = event.Watch.EndReason
			}
			if endReason != "auto_removed_terminal" {
				t.Fatalf("watch %q clear end reason = %q, want auto_removed_terminal", watchID, endReason)
			}
			if clearIndex >= 0 {
				t.Fatalf("found multiple clears for %s", watchID)
			}
			clearIndex = i
		}
	}
	if pendingIndex < 0 {
		t.Fatalf("no end notice for %s", watchID)
	}
	if clearIndex < 0 {
		t.Fatalf("no clear for %s", watchID)
	}
	return state, pendingIndex, clearIndex
}

func normalizeWatchEndNoticeState(state jobstore.WatchSendState) jobstore.WatchSendState {
	deliveryID := state.DeliveryID
	if deliveryID != "" {
		state.Frame = strings.ReplaceAll(state.Frame, deliveryID, "delivery-normalized")
		state.DeliveryID = "delivery-normalized"
		state.Provenance = provenance.Clone(state.Provenance)
		if state.Provenance != nil {
			for i := range state.Provenance.Chain {
				if state.Provenance.Chain[i].DeliveryID == deliveryID {
					state.Provenance.Chain[i].DeliveryID = "delivery-normalized"
				}
			}
			for i := range state.Provenance.FireKeys {
				if state.Provenance.FireKeys[i].DeliveryID == deliveryID {
					state.Provenance.FireKeys[i].DeliveryID = "delivery-normalized"
				}
			}
		}
	}
	state.CreatedAt = time.Time{}
	state.UpdatedAt = time.Time{}
	return state
}

// TestDelegateShellRepairStopPrefixLeavesCallbackWatchForRestore covers a torn
// batch under a pending subtree stop: the notification is consumed, but the
// job's no-send callback watch must stay active for the child's restore, which
// is the only path that can cancel it and tell its receiver. Clearing it here
// would lose that ancestor receiver's cancellation notice permanently.
func TestDelegateShellRepairStopPrefixLeavesCallbackWatchForRestore(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	path := filepath.Join(jobsDir(c.stateDir, "child-dlg_target"), "jobs.jsonl")
	started := time.Unix(10, 0).UTC()
	ended := time.Unix(20, 0).UTC()
	appendDelegateShellEventsAt(t, path,
		jobstore.Event{
			Kind:           jobstore.EventJobStarted,
			TS:             started,
			JobID:          "job-shell",
			Type:           jobstore.JobShell,
			OwnerSessionID: "child-dlg_target",
			StartedAt:      &started,
		},
		jobstore.Event{
			Kind:    jobstore.EventWatchRegistered,
			TS:      started,
			WatchID: "watch-shell",
			Watch: &jobstore.WatchEvent{
				Generation:       "watch-generation",
				OwnerSessionID:   "child-dlg_target",
				VisibleSessionID: "child-dlg_target",
				Target:           "job-shell",
				ConfigHash:       "hash",
				Condition:        "terminal",
			},
		},
		jobstore.Event{
			Kind:        jobstore.EventJobFinished,
			TS:          ended,
			JobID:       "job-shell",
			Status:      jobstore.StatusStopped,
			Reason:      "runtime_lost",
			EndedAt:     &ended,
			TerminalGen: "terminal-stop-prefix",
		},
		jobstore.Event{
			Kind:        jobstore.EventJobNotificationPending,
			TS:          ended,
			JobID:       "job-shell",
			TerminalGen: "terminal-stop-prefix",
		},
	)

	// A synthetic pending stop avoids starting the stop driver; the repair
	// only needs c.stopCoversLocked to see dlg_target in the subtree.
	c.mu.Lock()
	c.stop = &delegateStopState{members: map[string]struct{}{"dlg_target": {}}}
	c.mu.Unlock()
	evidence, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence: %v", err)
	}
	plans, err := c.Reconcile(evidence)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	var plan *delegateShellRepairPlan
	for i := range plans.shellRepairs {
		if plans.shellRepairs[i].delegateID == "dlg_target" {
			plan = &plans.shellRepairs[i]
			break
		}
	}
	if plan == nil || !plan.suppressOwnerNotify {
		t.Fatalf("shell repair plan = %#v, want a stop-covered plan for dlg_target", plans.shellRepairs)
	}
	if err := executeDelegateShellRepair(*plan, time.Unix(30, 0).UTC()); err != nil {
		t.Fatalf("executeDelegateShellRepair: %v", err)
	}
	records, watches := readDelegateShellStore(t, path)
	if record := records["job-shell"]; record == nil || record.NotifyState != jobstore.NotifyConsumed {
		t.Fatalf("stop-covered notification = %#v, want consumed", record)
	}
	if watch := watches["watch-shell"]; watch == nil || !watch.Active {
		t.Fatalf("callback watch after stop-covered repair = %#v, want left active for restore", watch)
	}
}
