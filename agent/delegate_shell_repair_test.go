package agent

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"primeradiant.com/evener/agent/internal/supervision/jobmgr"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/identifier"
)

func TestDelegateShellRepairAppendsRuntimeLostAndConsumesCoveredNotification(t *testing.T) {
	t.Parallel()
	path := seedDelegateShellStore(t, true, false)
	plan := delegateShellRepairPlan{
		delegateID:          "dlg_target",
		storePath:           path,
		runningJobIDs:       []string{"job-shell"},
		suppressOwnerNotify: true,
	}
	if err := executeDelegateShellRepair(plan, time.Unix(20, 0).UTC()); err != nil {
		t.Fatalf("executeDelegateShellRepair: %v", err)
	}
	records, watches := readDelegateShellStore(t, path)
	record := records["job-shell"]
	if record == nil || record.Status != jobstore.StatusStopped || record.Reason != "runtime_lost" || record.TerminalGen == "" || record.NotifyState != jobstore.NotifyConsumed {
		t.Fatalf("repaired shell = %#v", record)
	}
	// The running-job repair must leave a no-send callback watch active for the
	// child's restore, the only path that can cancel it and tell its receiver
	// (#5834 review).
	if watch := watches["watch-shell"]; watch == nil || !watch.Active || watch.EndReason != "" {
		t.Fatalf("repaired callback watch = %#v, want left active for restore", watch)
	}
}

func TestDelegateShellRepairPreservesNotificationOutsideStop(t *testing.T) {
	t.Parallel()
	path := seedDelegateShellStore(t, true, false)
	if err := executeDelegateShellRepair(delegateShellRepairPlan{
		delegateID:    "dlg_target",
		storePath:     path,
		runningJobIDs: []string{"job-shell"},
	}, time.Unix(20, 0).UTC()); err != nil {
		t.Fatalf("executeDelegateShellRepair: %v", err)
	}
	records, _ := readDelegateShellStore(t, path)
	if record := records["job-shell"]; record == nil || record.NotifyState != jobstore.NotifyPending {
		t.Fatalf("outside-stop notification = %#v, want pending", record)
	}
}

func TestDelegateControllerReconcileRepairsShellOutsideStop(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	path := filepath.Join(jobmgr.JobsDir(c.stateDir, "child-dlg_target"), "jobs.jsonl")
	seedDelegateShellStoreAt(t, path)
	evidence, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence: %v", err)
	}
	plans, err := c.Reconcile(evidence)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(plans.shellRepairs) != 1 || plans.shellRepairs[0].suppressOwnerNotify {
		t.Fatalf("outside-stop shell repair plans = %#v", plans.shellRepairs)
	}
	if err := executeDelegateShellRepair(plans.shellRepairs[0], time.Unix(20, 0).UTC()); err != nil {
		t.Fatalf("executeDelegateShellRepair: %v", err)
	}
	records, _ := readDelegateShellStore(t, path)
	if record := records["job-shell"]; record == nil || record.Status != jobstore.StatusStopped || record.NotifyState != jobstore.NotifyPending {
		t.Fatalf("outside-stop repaired shell = %#v", record)
	}
}

func TestDelegateControllerReconcileExcludesLiveShellEvidence(t *testing.T) {
	now := time.Unix(10, 0).UTC()
	ended := time.Unix(20, 0).UTC()
	tests := []struct {
		name                string
		committedJobID      string
		events              []jobstore.Event
		wantRunning         []string
		wantPending         []shellNotificationIdentity
		wantRepairPlanCount int
	}{
		{
			name:           "committed running job",
			committedJobID: "job-live",
			events: []jobstore.Event{
				{Kind: jobstore.EventJobStarted, TS: now, JobID: "job-live", Type: jobstore.JobShell, OwnerSessionID: "child-dlg_target", StartedAt: &now},
				{Kind: jobstore.EventJobStarted, TS: now, JobID: "job-lost", Type: jobstore.JobShell, OwnerSessionID: "child-dlg_target", StartedAt: &now},
			},
			wantRunning:         []string{"job-lost"},
			wantRepairPlanCount: 1,
		},
		{
			name:           "committed terminal notification",
			committedJobID: "job-live",
			events: []jobstore.Event{
				{Kind: jobstore.EventJobStarted, TS: now, JobID: "job-live", Type: jobstore.JobShell, OwnerSessionID: "child-dlg_target", StartedAt: &now},
				{Kind: jobstore.EventJobFinished, TS: ended, JobID: "job-live", Status: jobstore.StatusCompleted, Reason: "exit_zero", EndedAt: &ended, TerminalGen: "terminal-live"},
				{Kind: jobstore.EventJobNotificationPending, TS: ended, JobID: "job-live", TerminalGen: "terminal-live"},
				{Kind: jobstore.EventJobStarted, TS: now, JobID: "job-lost", Type: jobstore.JobShell, OwnerSessionID: "child-dlg_target", StartedAt: &now},
			},
			wantRunning:         []string{"job-lost"},
			wantRepairPlanCount: 1,
		},
		{
			name: "uncommitted receipt defers delegate",
			events: []jobstore.Event{
				{Kind: jobstore.EventJobStarted, TS: now, JobID: "job-lost", Type: jobstore.JobShell, OwnerSessionID: "child-dlg_target", StartedAt: &now},
			},
			wantRepairPlanCount: 0,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			c, _ := newDelegateControllerTestHarness(t, 1, 1)
			seedDelegateControllerRunning(t, c, "dlg_target", "")
			lease := delegateLease{delegateID: "dlg_target", generation: 1}
			token, err := c.BeginShellWork(lease)
			if err != nil {
				t.Fatalf("BeginShellWork: %v", err)
			}
			if test.committedJobID != "" {
				if cancelNow, err := c.CommitShellWork(token, test.committedJobID, func() {}); err != nil || cancelNow {
					t.Fatalf("CommitShellWork = cancel:%t err:%v", cancelNow, err)
				}
			}
			path := filepath.Join(jobmgr.JobsDir(c.stateDir, "child-dlg_target"), "jobs.jsonl")
			appendDelegateShellEventsAt(t, path, test.events...)
			evidence, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
			if err != nil {
				t.Fatalf("collectDelegateReconcileEvidence: %v", err)
			}
			plans, err := c.Reconcile(evidence)
			if err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			if len(plans.shellRepairs) != test.wantRepairPlanCount {
				t.Fatalf("shell repair plans = %#v, want count %d", plans.shellRepairs, test.wantRepairPlanCount)
			}
			if test.wantRepairPlanCount == 0 {
				return
			}
			plan := plans.shellRepairs[0]
			if !reflect.DeepEqual(plan.runningJobIDs, test.wantRunning) || !reflect.DeepEqual(plan.pendingNotification, test.wantPending) {
				t.Fatalf("filtered shell plan = running:%#v pending:%#v, want running:%#v pending:%#v", plan.runningJobIDs, plan.pendingNotification, test.wantRunning, test.wantPending)
			}
		})
	}
}

func TestDelegateControllerCloseDoesNotRepairLiveShellBeforeFinalizer(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, "dlg_target", "")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	token, err := c.BeginShellWork(lease)
	if err != nil {
		t.Fatalf("BeginShellWork: %v", err)
	}
	if cancelNow, err := c.CommitShellWork(token, "job-live", func() {}); err != nil || cancelNow {
		t.Fatalf("CommitShellWork = cancel:%t err:%v", cancelNow, err)
	}
	c.live["dlg_target"].binding.cancel = func() {}
	path := filepath.Join(jobmgr.JobsDir(c.stateDir, "child-dlg_target"), "jobs.jsonl")
	now := time.Unix(10, 0).UTC()
	appendDelegateShellEventsAt(t, path, jobstore.Event{
		Kind:           jobstore.EventJobStarted,
		TS:             now,
		JobID:          "job-live",
		Type:           jobstore.JobShell,
		OwnerSessionID: "child-dlg_target",
		StartedAt:      &now,
	})

	ctx := newDelegateStopWaitBarrierContext()
	closeResult := make(chan error, 1)
	go func() { closeResult <- c.Close(ctx) }()
	<-ctx.entered
	records, _ := readDelegateShellStore(t, path)
	wasRunning := records["job-live"] != nil && records["job-live"].Status == jobstore.StatusRunning

	ended := time.Unix(20, 0).UTC()
	appendDelegateShellEventsAt(t, path,
		jobstore.Event{Kind: jobstore.EventJobFinished, TS: ended, JobID: "job-live", Status: jobstore.StatusCompleted, Reason: "exit_zero", EndedAt: &ended, TerminalGen: "terminal-live"},
		jobstore.Event{Kind: jobstore.EventJobNotificationPending, TS: ended, JobID: "job-live", TerminalGen: "terminal-live"},
	)
	if _, err := c.ReportShellFinished(token, "job-live"); err != nil {
		t.Fatalf("ReportShellFinished: %v", err)
	}
	if _, err := c.FinishGeneration(lease, delegateFinish{}); err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	ctx.cancel()
	if err := <-closeResult; err != nil {
		t.Fatalf("Close after exact finalizer: %v", err)
	}
	if !wasRunning {
		t.Fatal("close repaired the exact live shell as runtime_lost before its finalizer")
	}
	records, _ = readDelegateShellStore(t, path)
	if record := records["job-live"]; record == nil || record.Status != jobstore.StatusCompleted || record.Reason != "exit_zero" || record.NotifyState != jobstore.NotifyConsumed {
		t.Fatalf("shell after finalizer and covered cleanup = %#v", record)
	}
}

func TestDelegateShellRepairAppendFailureKeepsStopPending(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	evidence := emptyDelegateReconcileEvidence(c)
	evidence.shells["dlg_target"] = shellRuntimeLossEvidence{runningJobIDs: []string{"job-shell"}}
	plans, err := c.Reconcile(evidence)
	if err != nil || len(plans.shellRepairs) != 1 {
		t.Fatalf("Reconcile shell = plans:%#v err:%v", plans.shellRepairs, err)
	}
	plans.shellRepairs[0].storePath = t.TempDir()
	if err := executeDelegateShellRepair(plans.shellRepairs[0], time.Unix(20, 0).UTC()); err == nil {
		t.Fatal("executeDelegateShellRepair succeeded with directory store path")
	}
	select {
	case <-result.done:
		t.Fatal("shell append failure completed stop")
	default:
	}
}

func TestDelegateShellRepairIsIdempotentAfterReopen(t *testing.T) {
	t.Parallel()
	path := seedDelegateShellStore(t, true, true)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile before: %v", err)
	}
	plan := delegateShellRepairPlan{
		delegateID:          "dlg_target",
		storePath:           path,
		runningJobIDs:       []string{"job-shell"},
		pendingNotification: []shellNotificationIdentity{{jobID: "job-terminal", terminalGeneration: "terminal-existing"}},
		suppressOwnerNotify: true,
	}
	if err := executeDelegateShellRepair(plan, time.Unix(20, 0).UTC()); err != nil {
		t.Fatalf("first executeDelegateShellRepair: %v", err)
	}
	first, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile first: %v", err)
	}
	if bytes.Equal(first, before) {
		t.Fatal("first repair appended no durable events")
	}
	if err := executeDelegateShellRepair(plan, time.Unix(21, 0).UTC()); err != nil {
		t.Fatalf("second executeDelegateShellRepair: %v", err)
	}
	second, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile second: %v", err)
	}
	if !bytes.Equal(second, first) {
		t.Fatalf("idempotent repair appended again:\nfirst=%s\nsecond=%s", first, second)
	}
}

func seedDelegateShellStore(t *testing.T, running, terminalPending bool) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	store, err := jobstore.OpenNoSync(path)
	if err != nil {
		t.Fatalf("OpenNoSync: %v", err)
	}
	now := time.Unix(10, 0).UTC()
	if running {
		if err := store.Append(jobstore.Event{
			Kind:           jobstore.EventJobStarted,
			TS:             now,
			JobID:          "job-shell",
			Type:           jobstore.JobShell,
			OwnerSessionID: "child-dlg_target",
			StartedAt:      &now,
		}); err != nil {
			t.Fatalf("append running shell: %v", err)
		}
		if err := store.Append(jobstore.Event{
			Kind:    jobstore.EventWatchRegistered,
			TS:      now,
			WatchID: "watch-shell",
			Watch: &jobstore.WatchEvent{
				Generation:       "watch-generation",
				OwnerSessionID:   "child-dlg_target",
				VisibleSessionID: "child-dlg_target",
				Target:           "job-shell",
				ConfigHash:       "hash",
				Condition:        "terminal",
			},
		}); err != nil {
			t.Fatalf("append watch: %v", err)
		}
	}
	if terminalPending {
		ended := now
		for _, event := range []jobstore.Event{
			{Kind: jobstore.EventJobStarted, TS: now, JobID: "job-terminal", Type: jobstore.JobShell, OwnerSessionID: "child-dlg_target", StartedAt: &now},
			{Kind: jobstore.EventJobFinished, TS: now, JobID: "job-terminal", Status: jobstore.StatusCompleted, Reason: "exit_zero", EndedAt: &ended, TerminalGen: "terminal-existing"},
			{Kind: jobstore.EventJobNotificationPending, TS: now, JobID: "job-terminal", TerminalGen: "terminal-existing"},
		} {
			if err := store.Append(event); err != nil {
				t.Fatalf("append terminal shell: %v", err)
			}
		}
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return path
}

func appendDelegateShellEventsAt(t *testing.T, path string, events ...jobstore.Event) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll shell store: %v", err)
	}
	store, err := jobstore.OpenNoSync(path)
	if err != nil {
		t.Fatalf("OpenNoSync shell store: %v", err)
	}
	for _, event := range events {
		if err := store.Append(event); err != nil {
			_ = store.Close()
			t.Fatalf("append shell event %s for %s: %v", event.Kind, event.JobID, err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close shell store: %v", err)
	}
}

func readDelegateShellStore(t *testing.T, path string) (map[string]*jobstore.JobRecord, map[string]*jobstore.WatchRecord) {
	t.Helper()
	events, err := jobstore.ReadEvents(path)
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	return jobstore.Fold(events), jobstore.FoldWatches(events)
}

// TestDelegateShellRepairClearsTerminalWatchFromDurableBatchPrefix covers the
// crash window AppendBatch documents: the terminal event and its notification
// can survive while the batch's watch-clear event does not. Restore rebuilds its
// plan from the durable records, so it must finish the torn batch from that
// prefix rather than leave the terminal watch active forever.
func TestDelegateShellRepairClearsTerminalWatchFromDurableBatchPrefix(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	path := filepath.Join(jobmgr.JobsDir(c.stateDir, "child-dlg_target"), "jobs.jsonl")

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
			TerminalGen: "terminal-prefix",
		},
		jobstore.Event{
			Kind:        jobstore.EventJobNotificationPending,
			TS:          ended,
			JobID:       "job-shell",
			TerminalGen: "terminal-prefix",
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
		t.Fatalf("shell repair plans = %#v, want one plan for the durable batch prefix", plans.shellRepairs)
	}
	if err := executeDelegateShellRepair(plans.shellRepairs[0], time.Unix(30, 0).UTC()); err != nil {
		t.Fatalf("executeDelegateShellRepair: %v", err)
	}

	records, watches := readDelegateShellStore(t, path)
	if record := records["job-shell"]; record == nil || record.Status != jobstore.StatusStopped || record.NotifyState != jobstore.NotifyPending {
		t.Fatalf("repaired shell from prefix = %#v, want stopped with pending notification", record)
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
		t.Fatalf("repair after a completed prefix appended again:\nfirst=%s\nsecond=%s", first, second)
	}
}

// TestDelegateShellRepairLeavesCallbackWatchForRestoreFromRunningJob covers a
// running shell whose ancestor registered a no-send callback watch. Cold
// bootstrap finishes the running job; it must leave that callback watch active
// for the child's restore, which is the only path that can cancel it and route
// the receiver's cancellation notice. Clearing it here loses that notice
// permanently (#5834 review).
func TestDelegateShellRepairLeavesCallbackWatchForRestoreFromRunningJob(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	path := filepath.Join(jobmgr.JobsDir(c.stateDir, "child-dlg_target"), "jobs.jsonl")
	started := time.Unix(10, 0).UTC()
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
		t.Fatalf("shell repair plans = %#v, want one plan for the running job", plans.shellRepairs)
	}
	if err := executeDelegateShellRepair(plans.shellRepairs[0], time.Unix(30, 0).UTC()); err != nil {
		t.Fatalf("executeDelegateShellRepair: %v", err)
	}

	records, watches := readDelegateShellStore(t, path)
	if record := records["job-shell"]; record == nil || !record.Status.IsTerminal() || record.NotifyState != jobstore.NotifyPending {
		t.Fatalf("repaired running shell = %#v, want terminal with pending notification", record)
	}
	if watch := watches["watch-shell"]; watch == nil || !watch.Active {
		t.Fatalf("callback watch after running-job repair = %#v, want left active for restore", watch)
	}

	var notified []delivery.JobNotification
	restartJobManager(t, c.stateDir, "child-dlg_target", func(n delivery.JobNotification) {
		notified = append(notified, n)
	})
	notices := watchChannelNotices(notified)
	if len(notices) != 1 || notices[0].Reason != jobmgr.CallbackWatchesCancelledAtRestartMessage {
		t.Fatalf("child-restore notices = %#v, want one callback-cancellation notice", notices)
	}
}

// TestDelegateShellRepairClearsSendWatchFromRunningJob keeps the other half of
// the running-job contract: a send watch is routable, so the repair still
// clears it with the terminal end-reason. Only the no-send callback watch is
// left for restore (#5834 review).
func TestDelegateShellRepairClearsSendWatchFromRunningJob(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	started := time.Unix(10, 0).UTC()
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
	)
	if err := executeDelegateShellRepair(delegateShellRepairPlan{
		delegateID:    "dlg_target",
		storePath:     path,
		runningJobIDs: []string{"job-shell"},
	}, time.Unix(20, 0).UTC()); err != nil {
		t.Fatalf("executeDelegateShellRepair: %v", err)
	}
	_, watches := readDelegateShellStore(t, path)
	if watch := watches["watch-shell"]; watch == nil || watch.Active || watch.EndReason != "auto_removed_terminal" {
		t.Fatalf("send watch after running-job repair = %#v, want cleared terminal", watch)
	}
}

// TestDelegateShellRepairProducesWatchEndNoticeForFinishOnlyPrefix covers the
// earliest torn-batch prefix: the terminal event survived but the batch's
// notification and watch-clear records did not. Repair must persist the
// caller's end notice before clearing the watch.
func TestDelegateShellRepairProducesWatchEndNoticeForFinishOnlyPrefix(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	path := filepath.Join(jobmgr.JobsDir(c.stateDir, "child-dlg_target"), "jobs.jsonl")

	started := time.Unix(10, 0).UTC()
	ended := time.Unix(20, 0).UTC()
	upstream := provenance.WithWatch(nil, "watch-upstream", "gen-upstream", "delivery-upstream", "child-dlg_target", "job-upstream")
	appendDelegateShellEventsAt(t, path,
		jobstore.Event{
			Kind:           jobstore.EventJobStarted,
			TS:             started,
			JobID:          "job-shell",
			Type:           jobstore.JobShell,
			OwnerSessionID: "child-dlg_target",
			StartedAt:      &started,
			Provenance:     upstream,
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
			Kind:        jobstore.EventJobFinished,
			TS:          ended,
			JobID:       "job-shell",
			Status:      jobstore.StatusStopped,
			Reason:      "runtime_lost",
			EndedAt:     &ended,
			TerminalGen: "terminal-finish-only",
			Provenance:  upstream,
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
	if record := jobstore.Fold(stored)["job-shell"]; record == nil || record.Status != jobstore.StatusStopped || record.NotifyState != jobstore.NotifyPending {
		t.Fatalf("repaired shell from finish-only prefix = %#v, want stopped with pending notification", record)
	}
	if watch := jobstore.FoldWatches(stored)["watch-shell"]; watch == nil || watch.Active || watch.EndReason != "auto_removed_terminal" {
		t.Fatalf("terminal watch after repair = %#v, want cleared", watch)
	}
	// A second crash after the clear must leave the pending frame on disk.
	var notice *jobstore.WatchSendState
	for _, event := range stored {
		switch event.Kind {
		case jobstore.EventWatchSendPending:
			if notice != nil || event.WatchSend == nil {
				t.Fatalf("want one pending frame, got %+v after %+v", event.WatchSend, notice)
			}
			notice = event.WatchSend
		case jobstore.EventWatchCleared:
			if notice == nil {
				t.Fatal("watch cleared before its end notice was durable")
			}
		}
	}
	wantKey := jobstore.WatchSendKey{
		VisibleSessionID:        "child-dlg_target",
		WatchID:                 "watch-shell",
		WatchGeneration:         "watch-generation",
		WatchTarget:             "job-shell",
		ResolvedWatchedIdentity: "job-shell",
		ResolvedSendTo:          watch.Caller,
	}
	if notice == nil || notice.Key != wantKey || !notice.EndNotice || notice.DeliveryID == "" || notice.UpdateSeq != 1 ||
		notice.TriggerIdentity != "job-shell" || notice.TriggerReason == "" || notice.Frame == "" {
		t.Fatalf("watch-end notice = %+v, want first delivery for %+v", notice, wantKey)
	}
	wantProvenance := provenance.WithWatch(upstream, "watch-shell", "watch-generation", notice.DeliveryID, "child-dlg_target", "job-shell")
	if !reflect.DeepEqual(notice.Provenance, wantProvenance) {
		t.Fatalf("end notice provenance = %+v, want %+v", notice.Provenance, wantProvenance)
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
	path := filepath.Join(jobmgr.JobsDir(c.stateDir, "child-dlg_target"), "jobs.jsonl")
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
	path := filepath.Join(jobmgr.JobsDir(c.stateDir, "child-dlg_target"), "jobs.jsonl")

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
	matchedFrame := jobstore.WatchSendState{
		Key:        key,
		DeliveryID: "delivery-match",
		UpdateSeq:  1,
		Frame:      "matched output frame",
		CreatedAt:  matched,
		UpdatedAt:  matched,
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
			Kind:      jobstore.EventWatchSendPending,
			TS:        matched,
			WatchSend: &matchedFrame,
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
	pending := jobstore.FoldWatchSends(stored).Pending
	if len(pending) != 1 || !reflect.DeepEqual(pending[key], &matchedFrame) {
		t.Fatalf("pending watch sends after repair = %+v, want only the original frame %+v", pending, matchedFrame)
	}
	sends := 0
	for _, event := range stored {
		if event.Kind == jobstore.EventWatchSendPending {
			sends++
		}
	}
	if sends != 1 {
		t.Fatalf("pending writes = %d, want just the original output match", sends)
	}
	if watch := jobstore.FoldWatches(stored)["watch-shell"]; watch == nil || watch.Active {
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
	path := filepath.Join(jobmgr.JobsDir(c.stateDir, "child-dlg_target"), "jobs.jsonl")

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
	appendDelegateShellEventsAt(t, filepath.Join(jobmgr.JobsDir(c.stateDir, "child-dlg_other"), "jobs.jsonl"),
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
	path := filepath.Join(jobmgr.JobsDir(c.stateDir, "child-dlg_target"), "jobs.jsonl")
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
	path := filepath.Join(jobmgr.JobsDir(c.stateDir, "child-dlg_target"), "jobs.jsonl")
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
	path := filepath.Join(jobmgr.JobsDir(c.stateDir, "child-dlg_target"), "jobs.jsonl")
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

// TestDelegateShellRepairStopPrefixLeavesCallbackWatchForRestore covers a torn
// batch under a pending subtree stop: the notification is consumed, but the
// job's no-send callback watch must stay active for the child's restore, which
// is the only path that can cancel it and tell its receiver. Clearing it here
// would lose that ancestor receiver's cancellation notice permanently.
func TestDelegateShellRepairStopPrefixLeavesCallbackWatchForRestore(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	path := filepath.Join(jobmgr.JobsDir(c.stateDir, "child-dlg_target"), "jobs.jsonl")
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

// countJournalDecodes counts every journal line decoded until the test ends. The
// seam is package-level, so a test that uses it must not run in parallel.
func countJournalDecodes(t *testing.T) *atomic.Int64 {
	t.Helper()
	var decoded atomic.Int64
	original := jobstore.DecodeJournalEvent
	jobstore.DecodeJournalEvent = func(data []byte, v any) error {
		decoded.Add(1)
		return original(data, v)
	}
	t.Cleanup(func() { jobstore.DecodeJournalEvent = original })
	return &decoded
}

func seedSettledShellJournal(t *testing.T, c *delegateTreeController, delegateID string) string {
	t.Helper()
	path := filepath.Join(jobmgr.JobsDir(c.stateDir, "child-"+delegateID), "jobs.jsonl")
	started, ended := time.Unix(10, 0).UTC(), time.Unix(20, 0).UTC()
	jobID, terminal := "job-"+delegateID, "terminal-"+delegateID
	appendDelegateShellEventsAt(t, path,
		jobstore.Event{Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell, OwnerSessionID: "child-" + delegateID, StartedAt: &started},
		jobstore.Event{Kind: jobstore.EventJobFinished, TS: ended, JobID: jobID, Status: jobstore.StatusCompleted, EndedAt: &ended, TerminalGen: terminal},
		jobstore.Event{Kind: jobstore.EventJobNotificationPending, TS: ended, JobID: jobID, TerminalGen: terminal},
		jobstore.Event{Kind: jobstore.EventJobNotificationDelivered, TS: ended, JobID: jobID, TerminalGen: terminal},
	)
	return path
}

// Closing a tree stops each root delegate in turn, and every stop collects the
// whole tree's shell evidence. A journal nobody wrote to must be decoded once,
// not once per stop, or closing costs the square of the delegate count.
func TestDelegateCloseDecodesEachUnchangedShellJournalOnce(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 6, 1)
	ids := []string{"dlg_a", "dlg_b", "dlg_c", "dlg_d", "dlg_e", "dlg_f"}
	for _, id := range ids {
		seedDelegateControllerIdle(t, c, id, "")
		seedSettledShellJournal(t, c, id)
	}
	const eventsPerJournal = 4
	decoded := countJournalDecodes(t)
	if err := c.closeRuntimeTree(context.Background()); err != nil {
		t.Fatalf("closeRuntimeTree: %v", err)
	}
	if got, want := decoded.Load(), int64(len(ids)*eventsPerJournal); got != want {
		t.Fatalf("closing %d roots decoded %d journal events, want each of the %d read once", len(ids), got, want)
	}
}

// The memo stands for a journal's bytes, so a journal that changed in any way a
// stat can show is read again.
func TestDelegateShellEvidenceFollowsJournalChanges(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	path := seedSettledShellJournal(t, c, "dlg_target")
	running := func() []string {
		t.Helper()
		evidence, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
		if err != nil {
			t.Fatalf("collectDelegateReconcileEvidence: %v", err)
		}
		return evidence.shells["dlg_target"].runningJobIDs
	}
	if got := running(); len(got) != 0 {
		t.Fatalf("settled journal reports running jobs %v", got)
	}
	settled, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	started := time.Unix(30, 0).UTC()
	appendDelegateShellEventsAt(t, path, jobstore.Event{Kind: jobstore.EventJobStarted, TS: started, JobID: "job-late", Type: jobstore.JobShell, StartedAt: &started})
	if got := running(); !slices.Equal(got, []string{"job-late"}) {
		t.Fatalf("after an append running jobs = %v, want job-late", got)
	}
	if err := os.WriteFile(path, settled, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := running(); len(got) != 0 {
		t.Fatalf("after a truncating rewrite running jobs = %v, want none", got)
	}
	if err := os.WriteFile(path, []byte("not-json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements()); err == nil {
			t.Fatal("a corrupt journal was served from the memo")
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if got := running(); len(got) != 0 {
		t.Fatalf("a removed journal reports running jobs %v", got)
	}
}

// Nothing else repairs the journal of a delegate that is closed for good, and
// retirement refuses a tree whose journals do not read to their end.
func TestBootstrapWatchRepairRepairsATornIdleJournal(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_a", "")
	path := seedSettledShellJournal(t, c, "dlg_a")
	whole, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(slices.Clone(whole), `{"kind":"job_st`...), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := repairStableWatchDeliveriesForBootstrap(c); err != nil {
		t.Fatal(err)
	}
	repaired, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(repaired, whole) {
		t.Fatalf("journal after repair ends %q, want the torn record gone", repaired[len(whole)-1:])
	}
}

// Every resume runs the watch repair over every journal in the tree, and nearly
// all of them hold no watch delivery to repair.
func TestBootstrapWatchRepairDecodesAnIdleJournalOnce(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_a", "")
	seedSettledShellJournal(t, c, "dlg_a")
	const eventsPerJournal = 4
	decoded := countJournalDecodes(t)
	if err := repairStableWatchDeliveriesForBootstrap(c); err != nil {
		t.Fatal(err)
	}
	if got := decoded.Load(); got != eventsPerJournal {
		t.Fatalf("repairing an idle journal of %d events decoded %d", eventsPerJournal, got)
	}
}

// reserveWorktreeIsolatedDelegate takes a create reservation for a delegate
// spawned with isolation:"worktree", which is what prepareIsolation needs
// before it can cut the lane.
func reserveWorktreeIsolatedDelegate(t *testing.T, root *Session, task string) (delegateRuntime, *delegateStartReservation, identifier.Project) {
	return reserveWorktreeIsolatedDelegateArgs(t, root, delegateArgs{Task: task, Isolation: "worktree", DelegationAllowance: new(0)})
}

// reserveWorktreeIsolatedDelegateArgs is the args-carrying core of
// reserveWorktreeIsolatedDelegate: it takes a create reservation for the
// worktree-isolated delegate described by args, which is what prepareIsolation
// needs before it can cut the lane.
func reserveWorktreeIsolatedDelegateArgs(t *testing.T, root *Session, args delegateArgs) (delegateRuntime, *delegateStartReservation, identifier.Project) {
	t.Helper()
	runtime := delegateRuntime{owner: root}
	ctx := context.Background()
	selection, err := root.selectSubagentModel(ctx, args.Model, args.AgentType)
	if err != nil {
		t.Fatalf("selectSubagentModel: %v", err)
	}
	toolNameCeiling, _ := root.delegateEffectiveToolNameCeiling(context.Background(), selection, args, args.Isolation)
	descriptor, project, err := runtime.describe(ctx, args, args.Task, args.Isolation, nil, selection, toolNameCeiling)
	if err != nil {
		t.Fatalf("describe delegate: %v", err)
	}
	reservation, err := root.delegateController.ReserveCreate(rootDelegateActor(root.ID()), descriptor)
	if err != nil {
		t.Fatalf("ReserveCreate: %v", err)
	}
	return runtime, reservation, project
}

// assertNoDelegateLane checks that nothing of an isolation lane for delegateID
// remains: no worktree, no branch, no sidecar.
func assertNoDelegateLane(t *testing.T, r *wtRepo, delegateID, lanePath string) {
	t.Helper()
	if worktree.CheckoutPresent(lanePath) {
		t.Errorf("the isolation lane %s was left behind", lanePath)
	}
	if r.branchExists(t, delegateID) {
		t.Errorf("the branch %q cut for the isolation lane was left behind", delegateID)
	}
	sidecar := filepath.Join(r.metaDir(t, r.canonicalMain(t)), worktree.EncodeSidecarName(delegateID)+".json")
	if _, err := os.Stat(sidecar); err == nil {
		t.Errorf("the sidecar %s was left behind", sidecar)
	}
}

// Cutting a delegate's isolation lane forks git on the PARENT's environment,
// the one Close reaps the process table of. It is not a manage_worktree
// operation, so the dispatch's close fence never sees it: without an admission
// of its own, a close that begins while the lane's git is in flight walks
// straight past it and cleans the environment underneath, leaving a
// half-created lane nobody owns.
func TestDelegateIsolation_CloseWaitsForTheLaneCreateItRaces(t *testing.T) {
	r := newWorktreeRepo(t)
	root := r.s
	runtime, reservation, project := reserveWorktreeIsolatedDelegate(t, root, "close under the lane create")
	lanePath := reservation.worktreePath

	closeBegun := make(chan struct{})
	closeDone := make(chan struct{})
	envCleaned := make(chan struct{})
	var cleanedOnce sync.Once
	var held, cleanupDuringCreate atomic.Bool

	root.cfg.testOnly.closeAfterDisposeSweepJoin = func() { close(closeBegun) }
	root.cfg.testOnly.envCleanupObserved = func(execenv.ExecutionEnvironment) {
		cleanedOnce.Do(func() { close(envCleaned) })
	}
	closeAwaiting := observeCloseAwaitingEnvWork(root)
	root.cfg.testOnly.worktreeGitRunner = func(ctx context.Context, env execenv.ExecutionEnvironment) worktree.GitRunner {
		inner := worktree.NewGitRunner(ctx, env)
		return func(args ...string) (string, error) {
			if len(args) >= 2 && args[0] == "worktree" && args[1] == "add" && held.CompareAndSwap(false, true) {
				go func() {
					defer close(closeDone)
					root.Close()
				}()
				<-closeBegun
				if closeWalkedPastHeldWork(t, closeAwaiting, envCleaned) {
					cleanupDuringCreate.Store(true)
				}
			}
			return inner(args...)
		}
	}

	isolation, err := runtime.prepareIsolation(context.Background(), reservation, project, nil)
	if !held.Load() {
		t.Fatal("the create never reached git worktree add; the test observed nothing")
	}
	<-closeDone

	if cleanupDuringCreate.Load() {
		t.Error("the close cleaned the environment while the delegate lane's create still held its git")
	}
	if err != nil {
		assertNoDelegateLane(t, r, reservation.delegateID, lanePath)
		return
	}
	t.Cleanup(func() { isolation.cleanup(root, reservation.delegateID) })
	if !worktree.CheckoutPresent(isolation.worktreePath) {
		t.Errorf("the create reported success but left no lane at %s", isolation.worktreePath)
	}
}

// A spawn that reaches the isolation step once the close has begun cannot be
// fenced — the close may already be past its join — so cutting the lane would
// add a locked worktree, a branch and a sidecar against an environment being
// reaped and stores being closed. The refusal has to reach the caller with no
// git run at all.
func TestDelegateIsolation_LaneCreateAfterCloseBeganIsRefused(t *testing.T) {
	r := newWorktreeRepo(t)
	root := r.s
	runtime, reservation, project := reserveWorktreeIsolatedDelegate(t, root, "spawn after close began")
	lanePath := reservation.worktreePath

	root.Close()

	var calls atomic.Int64
	root.cfg.testOnly.worktreeGitRunner = func(ctx context.Context, env execenv.ExecutionEnvironment) worktree.GitRunner {
		inner := worktree.NewGitRunner(ctx, env)
		return func(args ...string) (string, error) {
			calls.Add(1)
			return inner(args...)
		}
	}

	isolation, err := runtime.prepareIsolation(context.Background(), reservation, project, nil)
	if !errors.Is(err, errWorktreeOpWhileClosing) {
		t.Fatalf("isolation prepared while closing = %v, want the closing refusal", err)
	}
	if isolation.worktreePath != "" || isolation.env != nil {
		t.Errorf("refused isolation = %+v, want nothing built", isolation)
	}
	if got := calls.Load(); got != 0 {
		t.Errorf("the refused create ran %d git commands, want none", got)
	}
	assertNoDelegateLane(t, r, reservation.delegateID, lanePath)
}

// A failure arm of the isolation step owes the lane's admission a release the
// moment its rollback returns: nothing later in the spawn will ever release it.
// A leak stays invisible until a close arrives, and then the fence join waits
// out the whole cascade budget on work that finished long ago and cleans the
// environment under a warning naming a lane already taken back.
func TestDelegateIsolation_FailedIsolationReleasesTheLaneAdmission(t *testing.T) {
	r := newWorktreeRepo(t)
	root := r.s
	runtime, reservation, project := reserveWorktreeIsolatedDelegate(t, root, "isolation environment failure")
	lanePath := reservation.worktreePath
	// Fail the delegate's environment step, which is the arm that rolls the
	// just-cut lane back from inside the admission the cut was made under.
	root.cfg.testOnly.subagentPrepareFault = func(point string) error {
		if point == "working_dir_env" {
			return errors.New("this environment does not support a working_dir override")
		}
		return nil
	}
	warnings := collectWarningsUntilClosed(root)

	if _, err := runtime.prepareIsolation(context.Background(), reservation, project, nil); err == nil {
		t.Fatal("prepareIsolation succeeded with the delegate's environment step faulted, want a failure")
	}
	assertNoDelegateLane(t, r, reservation.delegateID, lanePath)

	// Bound the close only now: the rollback above needs the production budget
	// for its own git, while the close needs a deadline short enough that
	// waiting one out is a test failure rather than a slow test.
	shortenCloseCascadeBudget(t, 200*time.Millisecond)
	root.Close()

	if got := fenceWarnings(<-warnings); len(got) != 0 {
		t.Errorf("the close waited out its budget on an admission the failed isolation step never released: %q", got)
	}
}

// isolation.cleanup's admission is owed a release the moment its rollback
// returns, and a successful spawn's lane admission is owed the same the moment
// its own git settles — nothing downstream of createDelegate ever releases
// either one. A leak on either path stays invisible until a close arrives, and
// then the fence join spends the whole cascade budget waiting on work that
// already finished.
func TestDelegateIsolation_LaneRollbackReleasesItsAdmission(t *testing.T) {
	t.Run("rollback", func(t *testing.T) {
		r := newWorktreeRepo(t)
		root := r.s
		wantErr := errors.New("injected construction failure")
		root.cfg.testOnly.subagentPrepareFault = func(point string) error {
			if point == "new_session" {
				return wantErr
			}
			return nil
		}

		warnings := collectWarningsUntilClosed(root)

		result := root.createDelegate(context.Background(), delegateArgs{
			Task:                "lane rollback releases its admission",
			Isolation:           "worktree",
			DelegationAllowance: new(0),
		})
		if !errors.Is(result.Err, wantErr) {
			t.Fatalf("createDelegate error = %v, want the injected construction failure", result.Err)
		}

		// Bound the close only now: the rollback above needs the production
		// budget for its own git, while the close needs a deadline short
		// enough that waiting one out is a test failure rather than a slow
		// test.
		shortenCloseCascadeBudget(t, 200*time.Millisecond)
		root.Close()

		if got := fenceWarnings(<-warnings); len(got) != 0 {
			t.Errorf("the close waited out its budget on an admission the lane rollback never released: %q", got)
		}
	})

	t.Run("success", func(t *testing.T) {
		r := newWorktreeRepo(t)
		root := r.s

		warnings := collectWarningsUntilClosed(root)

		result := root.createDelegate(context.Background(), delegateArgs{
			Task:                "lane rollback releases its admission",
			Isolation:           "worktree",
			DelegationAllowance: new(0),
		})
		if result.Err != nil {
			t.Fatalf("createDelegate: %v", result.Err)
		}

		shortenCloseCascadeBudget(t, 200*time.Millisecond)
		root.Close()

		if got := fenceWarnings(<-warnings); len(got) != 0 {
			t.Errorf("the close waited out its budget on an admission the successful spawn never released: %q", got)
		}
	})
}

// The other tests in this file reach isolation.cleanup directly, at the
// chokepoint every rollback funnels through. This one drives the real path a
// construction failure takes through createDelegate itself: prepareIsolation
// succeeds, CommitStart succeeds, construct fails on the injected fault, and
// failCommittedStart's ordinary arm is the one that calls isolation.cleanup —
// proving the admission the design adds actually reaches a lane cut and torn
// down by the real spawn, not only one this file built by hand for
// prepareIsolation's other tests.
func TestDelegateIsolation_CloseWaitsForTheRollbackOfAFailedConstruct(t *testing.T) {
	r := newWorktreeRepo(t)
	root := r.s

	wantErr := errors.New("injected construction failure")
	var constructFailed atomic.Bool
	root.cfg.testOnly.subagentPrepareFault = func(point string) error {
		if point == "new_session" {
			constructFailed.Store(true)
			return wantErr
		}
		return nil
	}

	closeBegun := make(chan struct{})
	closeDone := make(chan struct{})
	envCleaned := make(chan struct{})
	var cleanedOnce sync.Once
	var held, cleanupDuringRollback atomic.Bool

	root.cfg.testOnly.closeAfterDisposeSweepJoin = func() { close(closeBegun) }
	root.cfg.testOnly.envCleanupObserved = func(execenv.ExecutionEnvironment) {
		cleanedOnce.Do(func() { close(envCleaned) })
	}
	closeAwaiting := observeCloseAwaitingEnvWork(root)
	root.cfg.testOnly.worktreeGitRunner = func(ctx context.Context, env execenv.ExecutionEnvironment) worktree.GitRunner {
		inner := worktree.NewGitRunner(ctx, env)
		return func(args ...string) (string, error) {
			if len(args) >= 2 && args[0] == "worktree" && args[1] == "unlock" && constructFailed.Load() && held.CompareAndSwap(false, true) {
				go func() {
					defer close(closeDone)
					root.Close()
				}()
				<-closeBegun
				if closeWalkedPastHeldWork(t, closeAwaiting, envCleaned) {
					cleanupDuringRollback.Store(true)
				}
			}
			return inner(args...)
		}
	}

	result := root.createDelegate(context.Background(), delegateArgs{
		Task:                "close under a failed construct's rollback",
		Isolation:           "worktree",
		DelegationAllowance: new(0),
	})
	if !errors.Is(result.Err, wantErr) {
		t.Fatalf("createDelegate error = %v, want the injected construction failure", result.Err)
	}
	if !held.Load() {
		t.Fatal("the rollback never reached the lane's git; the test observed nothing")
	}
	<-closeDone

	if cleanupDuringRollback.Load() {
		t.Error("the close cleaned the environment while the failed construct's rollback still held its git")
	}
}

// The test above races the close against a rollback already under way: the
// close starts once the rollback's git is in flight, so cleanup's own
// admission attempt still has a chance to be taken before closing flips. This
// one removes that chance. The close starts from inside the construct fault
// itself and reaches closeAfterDisposeSweepJoin — closing already true —
// before the fault even returns, so cleanup's admission attempt is refused
// from the first instant it could run. A per-rollback admission cannot fence
// this; only one taken before prepareIsolation and held for the whole spawn
// can.
func TestDelegateIsolation_CloseBegunBeforeTheRollbackStillFencesIt(t *testing.T) {
	r := newWorktreeRepo(t)
	root := r.s

	wantErr := errors.New("injected construction failure")
	var constructFailed atomic.Bool
	closeBegun := make(chan struct{})
	closeDone := make(chan struct{})
	envCleaned := make(chan struct{})
	rollbackHeld := make(chan struct{})
	var cleanedOnce sync.Once
	var held, cleanupDuringRollback atomic.Bool

	root.cfg.testOnly.subagentPrepareFault = func(point string) error {
		if point == "new_session" {
			constructFailed.Store(true)
			go func() {
				defer close(closeDone)
				root.Close()
			}()
			<-closeBegun
			return wantErr
		}
		return nil
	}
	// closing is already set here, so holding the close at its dispose/sweep
	// join until the rollback's git is held removes nothing this test relies
	// on. It only keeps the close from arriving at the environment-work join
	// before the work this test fences exists, where an admission that ended
	// too early would still be seen blocking the join.
	root.cfg.testOnly.closeAfterDisposeSweepJoin = func() {
		close(closeBegun)
		awaitCloseFenceSignal(t, rollbackHeld, "the rollback holding its git")
	}
	root.cfg.testOnly.envCleanupObserved = func(execenv.ExecutionEnvironment) {
		cleanedOnce.Do(func() { close(envCleaned) })
	}
	closeAwaiting := observeCloseAwaitingEnvWork(root)
	root.cfg.testOnly.worktreeGitRunner = func(ctx context.Context, env execenv.ExecutionEnvironment) worktree.GitRunner {
		inner := worktree.NewGitRunner(ctx, env)
		return func(args ...string) (string, error) {
			if len(args) >= 2 && args[0] == "worktree" && args[1] == "unlock" && constructFailed.Load() && held.CompareAndSwap(false, true) {
				close(rollbackHeld)
				if closeWalkedPastHeldWork(t, closeAwaiting, envCleaned) {
					cleanupDuringRollback.Store(true)
				}
			}
			return inner(args...)
		}
	}

	result := root.createDelegate(context.Background(), delegateArgs{
		Task:                "close begun before the rollback still fences it",
		Isolation:           "worktree",
		DelegationAllowance: new(0),
	})
	if !errors.Is(result.Err, wantErr) {
		t.Fatalf("createDelegate error = %v, want the injected construction failure", result.Err)
	}
	if !held.Load() {
		t.Fatal("the rollback never reached the lane's git; the test observed nothing")
	}
	<-closeDone

	if cleanupDuringRollback.Load() {
		t.Error("the close cleaned the environment while the rollback still held its git, even though closing was already set before the rollback began")
	}
}

// prepareIsolation's own admission fences the lane's create, but that
// admission dies the instant prepareIsolation returns; the rollback the
// design actually cares about runs well after that, from failCommittedStart,
// under nothing but the admission delegateRuntime.create takes BEFORE calling
// prepareIsolation and holds for the whole spawn. This test starts the close
// while the lane create's own git is still in flight — under prepareIsolation's
// admission, not the outer one — and proves the outer admission is already
// live by then and stays live long enough to fence the rollback that follows.
// Moving delegateRuntime.create's beginEnvWork to after prepareIsolation
// returns would still pass every other test in this file; this is the one
// that would catch it, because there would be no admission at all covering
// the window this test opens.
//
// The construct fault is load-bearing, not incidental: a close that begins
// this early sets Session.closing before prepareIsolation's git even resumes,
// and delegateRuntime.adopt checks that flag directly, so an unforced spawn
// fails there instead — after a full child session has already been built.
// That child inherits this session's cfg.testOnly hooks, and its own close
// would invoke closeAfterDisposeSweepJoin and envCleanupObserved a second
// time, double-closing this test's channels. Forcing construct to fail at
// "new_session" fails the spawn before any child session exists, which is
// also the failure this test means to pin: the rollback of a lane whose
// construction never got that far.
func TestDelegateIsolation_CloseDuringTheLaneCreateStillFencesTheRollback(t *testing.T) {
	r := newWorktreeRepo(t)
	root := r.s

	wantErr := errors.New("injected construction failure")
	root.cfg.testOnly.subagentPrepareFault = func(point string) error {
		if point == "new_session" {
			return wantErr
		}
		return nil
	}

	closeBegun := make(chan struct{})
	closeDone := make(chan struct{})
	envCleaned := make(chan struct{})
	rollbackHeld := make(chan struct{})
	var cleanedOnce sync.Once
	var heldCreate, heldRollback, cleanupDuringRollback atomic.Bool

	// The close begins under the lane create, and closing is set before this
	// seam runs. Holding it here until the rollback's git is held keeps it from
	// arriving at the environment-work join while only the create's own
	// admission is live: arriving then would prove that admission, not the
	// outer one this test is about.
	root.cfg.testOnly.closeAfterDisposeSweepJoin = func() {
		close(closeBegun)
		awaitCloseFenceSignal(t, rollbackHeld, "the rollback holding its git")
	}
	root.cfg.testOnly.envCleanupObserved = func(execenv.ExecutionEnvironment) {
		cleanedOnce.Do(func() { close(envCleaned) })
	}
	closeAwaiting := observeCloseAwaitingEnvWork(root)
	root.cfg.testOnly.worktreeGitRunner = func(ctx context.Context, env execenv.ExecutionEnvironment) worktree.GitRunner {
		inner := worktree.NewGitRunner(ctx, env)
		return func(args ...string) (string, error) {
			if len(args) >= 2 && args[0] == "worktree" && args[1] == "add" && heldCreate.CompareAndSwap(false, true) {
				go func() {
					defer close(closeDone)
					root.Close()
				}()
				<-closeBegun
			}
			if len(args) >= 2 && args[0] == "worktree" && args[1] == "unlock" && heldRollback.CompareAndSwap(false, true) {
				close(rollbackHeld)
				if closeWalkedPastHeldWork(t, closeAwaiting, envCleaned) {
					cleanupDuringRollback.Store(true)
				}
			}
			return inner(args...)
		}
	}

	result := root.createDelegate(context.Background(), delegateArgs{
		Task:                "close during the lane create still fences the rollback",
		Isolation:           "worktree",
		DelegationAllowance: new(0),
	})
	if !errors.Is(result.Err, wantErr) {
		t.Fatalf("createDelegate error = %v, want the injected construction failure", result.Err)
	}
	if !heldCreate.Load() {
		t.Fatal("the create never reached git worktree add; the test observed nothing")
	}
	if !heldRollback.Load() {
		t.Fatal("the rollback never reached git worktree unlock; the test observed nothing")
	}
	<-closeDone

	if cleanupDuringRollback.Load() {
		t.Error("the close cleaned the environment while the rollback still held its git, even though the close began under the lane create's own admission rather than the rollback's")
	}
}

// TestDelegateIsolation_FenceWarningNamesTheSpawnOrTheRollback pins the two
// labels the outer admission wears through the fence's own diagnostics: a
// reader of a shutdown warning sees the spawn's name while its lane create is
// still in flight, and the rollback's name once a failed spawn's cleanup has
// begun undoing that lane — never the other way around.
func TestDelegateIsolation_FenceWarningNamesTheSpawnOrTheRollback(t *testing.T) {
	// A close that gives up on a healthy spawn's lane create must not tell its
	// reader a rollback is running: nothing has been rolled back, and naming
	// this a rollback would send them looking for cleanup that never started.
	t.Run("spawn", func(t *testing.T) {
		r := newWorktreeRepo(t)
		root := r.s
		warnings := collectWarningsUntilClosed(root)
		budget := shortenCloseCascadeBudget(t, 200*time.Millisecond)

		createHeld := make(chan struct{})
		closeBegun := make(chan struct{})
		closeDone := make(chan struct{})
		var held atomic.Bool

		// The close cannot reach the fence before the create is holding: it
		// blocks here until createHeld closes.
		root.cfg.testOnly.closeAfterDisposeSweepJoin = func() {
			close(closeBegun)
			<-createHeld
		}
		root.cfg.testOnly.worktreeGitRunner = func(ctx context.Context, env execenv.ExecutionEnvironment) worktree.GitRunner {
			inner := worktree.NewGitRunner(ctx, env)
			return func(args ...string) (string, error) {
				if len(args) >= 2 && args[0] == "worktree" && args[1] == "add" && held.CompareAndSwap(false, true) {
					go func() {
						defer close(closeDone)
						root.Close()
					}()
					close(createHeld)
					time.Sleep(2 * budget)
				}
				return inner(args...)
			}
		}

		// The outcome past this point is a race against the close's own
		// teardown and is not what this test pins; only the label the fence
		// already gave up and warned about matters.
		root.createDelegate(context.Background(), delegateArgs{
			Task:                "healthy spawn under the close fence",
			Isolation:           "worktree",
			DelegationAllowance: new(0),
		})
		<-closeDone

		if !held.Load() {
			t.Fatal("the create never reached git worktree add; the test observed nothing")
		}
		found := fenceWarnings(<-warnings)
		if len(found) != 1 {
			t.Fatalf("fence warnings = %q, want exactly one naming the spawn the close walked past", found)
		}
		if !strings.Contains(found[0], "delegate start on lane ") {
			t.Errorf("fence warning %q does not name the spawn still cutting its lane", found[0])
		}
		if strings.Contains(found[0], "rollback") {
			t.Errorf("fence warning %q calls the healthy spawn a rollback while nothing has been rolled back", found[0])
		}
	})

	// A close that gives up on a failed spawn's cleanup must name the
	// rollback, not the create the rollback has already begun undoing — the
	// label tells the reader what is actually running on the environment the
	// close is about to reap.
	t.Run("rollback", func(t *testing.T) {
		r := newWorktreeRepo(t)
		root := r.s
		warnings := collectWarningsUntilClosed(root)
		budget := shortenCloseCascadeBudget(t, 200*time.Millisecond)

		rollbackStarted := make(chan struct{})
		closeBegun := make(chan struct{})
		closeDone := make(chan struct{})
		var held atomic.Bool
		var lanePath string

		wantErr := errors.New("injected construction failure")
		root.cfg.testOnly.subagentPrepareFault = func(point string) error {
			if point == "new_session" {
				go func() {
					defer close(closeDone)
					root.Close()
				}()
				<-closeBegun
				return wantErr
			}
			return nil
		}
		// The close reaches the fence only after cleanup has renamed the
		// admission: it blocks here until rollbackStarted closes.
		root.cfg.testOnly.closeAfterDisposeSweepJoin = func() {
			close(closeBegun)
			<-rollbackStarted
		}
		root.cfg.testOnly.worktreeGitRunner = func(ctx context.Context, env execenv.ExecutionEnvironment) worktree.GitRunner {
			inner := worktree.NewGitRunner(ctx, env)
			return func(args ...string) (string, error) {
				if len(args) == 3 && args[0] == "worktree" && args[1] == "unlock" && held.CompareAndSwap(false, true) {
					lanePath = args[2]
					close(rollbackStarted)
					time.Sleep(2 * budget)
				}
				return inner(args...)
			}
		}

		result := root.createDelegate(context.Background(), delegateArgs{
			Task:                "failed spawn's rollback under the close fence",
			Isolation:           "worktree",
			DelegationAllowance: new(0),
		})
		<-closeDone

		if !errors.Is(result.Err, wantErr) {
			t.Fatalf("createDelegate error = %v, want the injected construction failure", result.Err)
		}
		if !held.Load() {
			t.Fatal("the rollback never reached git worktree unlock; the test observed nothing")
		}
		found := fenceWarnings(<-warnings)
		if len(found) != 1 {
			t.Fatalf("fence warnings = %q, want exactly one naming the rollback the close walked past", found)
		}
		if want := "delegate lane rollback for " + lanePath; !strings.Contains(found[0], want) {
			t.Errorf("fence warning %q does not say %q", found[0], want)
		}
	})
}
