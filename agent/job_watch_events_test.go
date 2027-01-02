package agent

import (
	"context"
	"errors"
	"primeradiant.com/evener/agent/internal/supervision/jobmgr"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest/jobtest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	tooldefs "primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

// Each level needs a distinct valid session ID for job ID generation.
const (
	testRootSessionID        = "02wMz5Txv47YP64RR3B9YJ"
	testChildSessionID       = "02wMz5Txv2enqVTitaig6F"
	testCoordinatorSessionID = "02wMz5Txv5aIxgf9yVdd0N"
	testWorkerSessionID      = "02wMz5Txv733WHFsVy66SR"
)

// newWatchTreeSession builds one live session node for a descendant watch
// journey: a job manager with its own store and a subagent manager, closed at
// cleanup.
func newWatchTreeSession(t *testing.T, sessionID string) *Session {
	t.Helper()
	jm := newWalkJobManager(t, sessionID)
	t.Cleanup(func() { _ = jm.CloseStoreOnly() })
	return &Session{id: sessionID, jobManager: jm, subagents: newSubagentManager(nil)}
}

// linkWatchDescendant attaches child below parent as a live subagent whose
// jobs forward to the parent, with parentJobID naming the parent delegate job.
func linkWatchDescendant(parent, child *Session, parentJobID string) {
	child.jobManager.BindDelegateParent(nil, "", nil, parent.jobManager.ForwardEvent, nil)
	child.jobManager.TestSetParentJobID(parentJobID)
	parent.subagents.track(&subagent{id: child.ID(), sess: child, status: SubagentRunning})
}

// startWatchTargetShell creates the running shell job a descendant watch
// targets, finishing it at cleanup before its owner's store closes.
func startWatchTargetShell(t *testing.T, s *Session, description string) string {
	t.Helper()
	rec, err := createTestShell(s.jobManager, createShellOpts{Command: "sleep 30", Description: description})
	if err != nil {
		t.Fatalf("create %s shell: %v", description, err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, s.jobManager, rec.JobID) })
	return rec.JobID
}

// loadWatchRecords reads the durable watch registry persisted in jm's job
// store.
func loadWatchRecords(t *testing.T, jm *jobmgr.Manager) map[string]*jobstore.WatchRecord {
	t.Helper()
	watches, err := jm.Store().LoadWatches()
	if err != nil {
		t.Fatalf("load watches: %v", err)
	}
	return watches
}

func TestJobWatchAllowsDirectChildConcreteJobSourceAndManagesIt(t *testing.T) {
	t.Parallel()
	root := newWatchTreeSession(t, testRootSessionID)
	child := newWatchTreeSession(t, testChildSessionID)
	linkWatchDescendant(root, child, "job_root_delegate_child")

	childJobID := startWatchTargetShell(t, child, "child job")

	out, err := jobWatchTool(root, map[string]any{
		"operation":    "create",
		"source":       childJobID,
		"output_match": "READY",
	}, 20000)
	if err != nil {
		t.Fatalf("jobWatchTool create: %v", err)
	}
	state := out.(tooldefs.StateResult).State.(watch.ToolResult)
	if state.Source != childJobID || !state.Watching || state.Send != nil {
		t.Fatalf("watch state = %+v, want direct child source watching without public send", state)
	}

	listOut, err := jobWatchTool(root, map[string]any{"operation": "list"}, 20000)
	if err != nil {
		t.Fatalf("jobWatchTool list: %v", err)
	}
	list := listOut.(tooldefs.StateResult).State.(watch.ListResult)
	if list.Count != 1 || len(list.Watches) != 1 {
		t.Fatalf("watch list = %+v, want one forwarded watch", list)
	}
	if list.Watches[0].WatchID != state.WatchID || list.Watches[0].Source != childJobID || !list.Watches[0].Watching {
		t.Fatalf("watch list row = %+v, want forwarded watch %s on %s", list.Watches[0], state.WatchID, childJobID)
	}

	inspectOut, err := jobWatchTool(root, map[string]any{"operation": "inspect", "watch_id": state.WatchID}, 20000)
	if err != nil {
		t.Fatalf("jobWatchTool inspect: %v", err)
	}
	inspect := inspectOut.(tooldefs.StateResult).State.(watch.InspectResult)
	if inspect.WatchID != state.WatchID || inspect.Source != childJobID || !inspect.Watching {
		t.Fatalf("watch inspect = %+v, want forwarded watch", inspect)
	}

	childWatches := loadWatchRecords(t, child.jobManager)
	record := childWatches[state.WatchID]
	if len(childWatches) != 1 || record == nil || !record.Active {
		t.Fatalf("child owner watch records = %+v, want the active ancestor-owned watch", childWatches)
	}
	if record.Target != childJobID || record.OwnerSessionID != child.ID() || record.VisibleSessionID != child.ID() ||
		record.ReceiverSessionID != root.ID() || record.ReceiverDelegateID != "" {
		t.Fatalf("child owner watch record = %+v, want target %q owned by %q and received by %q with no delegate",
			record, childJobID, child.ID(), root.ID())
	}

	childListOut, err := jobWatchTool(child, map[string]any{"operation": "list"}, 20000)
	if err != nil {
		t.Fatalf("child jobWatchTool list: %v", err)
	}
	childList := childListOut.(tooldefs.StateResult).State.(watch.ListResult)
	if childList.Count != 0 || len(childList.Watches) != 0 || len(childList.RecentWatches) != 0 {
		t.Fatalf("child owner watch list = %+v, want no ancestor-owned watch", childList)
	}
	childJobListOut, err := jobListTool(child, map[string]any{}, 20000)
	if err != nil {
		t.Fatalf("child jobListTool: %v", err)
	}
	childJobList := childJobListOut.(tooldefs.StateResult).State.(jobListResult)
	if len(childJobList.Watches) != 0 || len(childJobList.RecentWatches) != 0 {
		t.Fatalf("child owner job_list watches = %+v recent=%+v, want no ancestor-owned watch", childJobList.Watches, childJobList.RecentWatches)
	}
	childInspectOut, err := jobWatchTool(child, map[string]any{"operation": "inspect", "watch_id": state.WatchID}, 20000)
	if err != nil {
		t.Fatalf("child jobWatchTool inspect: %v", err)
	}
	childInspect := childInspectOut.(tooldefs.StateResult).State.(watch.InspectResult)
	if childInspect.Watching || childInspect.Source != "" {
		t.Fatalf("child owner inspect = %+v, want not found", childInspect)
	}
	// The child may NOT clear the root's ancestor-owned watch: the clear is
	// refused with an explicit error (not a success-shaped no-op) and the
	// watch stays armed for its owner.
	_, err = jobWatchTool(child, map[string]any{"operation": "clear", "watch_id": state.WatchID}, 20000)
	if err == nil {
		t.Fatal("child cleared an ancestor-owned watch")
	}
	code, detail, _ := strings.Cut(err.Error(), ":")
	if code != "invalid_request" || !strings.Contains(detail, state.WatchID) || !strings.Contains(detail, root.ID()) {
		t.Fatalf("clear refusal = %v, want invalid_request identifying watch %s and receiver %s", err, state.WatchID, root.ID())
	}
	childWatches = loadWatchRecords(t, child.jobManager)
	if len(childWatches) != 1 || childWatches[state.WatchID] == nil || !childWatches[state.WatchID].Active {
		t.Fatalf("child owner watch records after refused clear = %+v, want ancestor-owned watch intact", childWatches)
	}
	inspectOut, err = jobWatchTool(root, map[string]any{"operation": "inspect", "watch_id": state.WatchID}, 20000)
	if err != nil {
		t.Fatalf("root inspect after child clear: %v", err)
	}
	inspect = inspectOut.(tooldefs.StateResult).State.(watch.InspectResult)
	if inspect.WatchID != state.WatchID || inspect.Source != childJobID || !inspect.Watching {
		t.Fatalf("root inspect after child clear = %+v, want forwarded watch still active", inspect)
	}

	feedJob(child.jobManager, childJobID, []byte("server READY\n"))
	if got := root.drainJobNotifications(); len(got) != 1 || got[0].JobID != childJobID {
		t.Fatalf("root notifications after match = %+v, want one child job watch notification", got)
	}

	clearOut, err := jobWatchTool(root, map[string]any{"operation": "clear", "watch_id": state.WatchID}, 20000)
	if err != nil {
		t.Fatalf("jobWatchTool clear: %v", err)
	}
	clearState := clearOut.(tooldefs.StateResult).State.(watch.ToolResult)
	if clearState.Watching || clearState.Source != childJobID {
		t.Fatalf("clear state = %+v, want cleared forwarded watch", clearState)
	}
	childWatches = loadWatchRecords(t, child.jobManager)
	record = childWatches[state.WatchID]
	if len(childWatches) != 1 || record == nil || record.Active || record.EndReason != "cleared" {
		t.Fatalf("child owner watch records after clear = %+v, want receiver-owned cleared history", childWatches)
	}
	recentOut, err := jobWatchTool(root, map[string]any{"operation": "inspect", "watch_id": state.WatchID}, 20000)
	if err != nil {
		t.Fatalf("root inspect recent: %v", err)
	}
	recent := recentOut.(tooldefs.StateResult).State.(watch.InspectResult)
	if recent.Watching || recent.Source != childJobID || recent.EndReason != "cleared" {
		t.Fatalf("root recent inspect = %+v, want receiver-owned cleared history", recent)
	}
	childListOut, err = jobWatchTool(child, map[string]any{"operation": "list"}, 20000)
	if err != nil {
		t.Fatalf("child list after clear: %v", err)
	}
	childList = childListOut.(tooldefs.StateResult).State.(watch.ListResult)
	if childList.Count != 0 || len(childList.Watches) != 0 || len(childList.RecentWatches) != 0 {
		t.Fatalf("child owner watch list after clear = %+v, want no receiver-owned history", childList)
	}
	childJobListOut, err = jobListTool(child, map[string]any{}, 20000)
	if err != nil {
		t.Fatalf("child jobListTool after clear: %v", err)
	}
	childJobList = childJobListOut.(tooldefs.StateResult).State.(jobListResult)
	if len(childJobList.Watches) != 0 || len(childJobList.RecentWatches) != 0 {
		t.Fatalf("child owner job_list watches after clear = %+v recent=%+v, want no receiver-owned history", childJobList.Watches, childJobList.RecentWatches)
	}
	childInspectOut, err = jobWatchTool(child, map[string]any{"operation": "inspect", "watch_id": state.WatchID}, 20000)
	if err != nil {
		t.Fatalf("child inspect after clear: %v", err)
	}
	childInspect = childInspectOut.(tooldefs.StateResult).State.(watch.InspectResult)
	if childInspect.Watching || childInspect.Source != "" || childInspect.EndReason != "" {
		t.Fatalf("child owner inspect after clear = %+v, want not found", childInspect)
	}

	feedJob(child.jobManager, childJobID, []byte("server READY again\n"))
	if got := root.drainJobNotifications(); len(got) != 0 {
		t.Fatalf("root notifications after clear = %+v, want none", got)
	}
}

func TestJobWatchAllowsDescendantConcreteJobSource(t *testing.T) {
	t.Parallel()
	root := newWatchTreeSession(t, testRootSessionID)
	coordinator := newWatchTreeSession(t, testCoordinatorSessionID)
	worker := newWatchTreeSession(t, testWorkerSessionID)
	linkWatchDescendant(root, coordinator, "job_root_delegate_coord")
	linkWatchDescendant(coordinator, worker, "job_coord_delegate_worker")

	workerJobID := startWatchTargetShell(t, worker, "worker job")

	const match = "READY"
	out, err := jobWatchTool(root, map[string]any{
		"operation":    "create",
		"source":       workerJobID,
		"output_match": match,
	}, 20000)
	if err != nil {
		t.Fatalf("jobWatchTool: %v", err)
	}
	state := out.(tooldefs.StateResult).State.(watch.ToolResult)
	if state.Source != workerJobID || !state.Watching {
		t.Fatalf("watch state = %+v, want descendant concrete source watching", state)
	}
	if state.Send != nil {
		t.Fatalf("watch state exposed send routing: %+v", state.Send)
	}
	workerWatches := loadWatchRecords(t, worker.jobManager)
	record := workerWatches[state.WatchID]
	if len(workerWatches) != 1 || record == nil || !record.Active {
		t.Fatalf("worker owner watch records = %+v, want the active ancestor-owned watch", workerWatches)
	}
	if record.Target != workerJobID || record.OwnerSessionID != worker.ID() || record.VisibleSessionID != worker.ID() ||
		record.ReceiverSessionID != root.ID() || record.ReceiverDelegateID != "" {
		t.Fatalf("worker owner watch record = %+v, want target %q owned by %q and received by %q with no delegate",
			record, workerJobID, worker.ID(), root.ID())
	}

	feedJob(worker.jobManager, workerJobID, []byte("worker "+match+"\n"))
	rootNotified := root.drainJobNotifications()
	if len(rootNotified) != 1 {
		t.Fatalf("root notifications = %+v, want one output-match notification", rootNotified)
	}
	if rootNotified[0].JobID != workerJobID {
		t.Fatalf("notification job_id = %q, want %q", rootNotified[0].JobID, workerJobID)
	}
	if rootNotified[0].OriginWatchID != state.WatchID || !strings.Contains(rootNotified[0].Reason, match) {
		t.Fatalf("notification = %+v, want output match from watch %s", rootNotified[0], state.WatchID)
	}
	if len(worker.drainJobNotifications()) != 0 {
		t.Fatal("descendant owner received the watcher notification; want ancestor watcher only")
	}

	// A genuinely unknown job_id keeps the bare target_not_found (the guidance is
	// precise — it does not over-broaden to every miss).
	_, err = jobWatchTool(root, map[string]any{
		"operation": "create",
		"source":    "job_does_not_exist_anywhere",
		"events":    []any{"job.notification"},
	}, 20000)
	if !errors.Is(err, watch.ErrTargetNotFound) {
		t.Fatalf("unknown job_id error = %v, want bare target_not_found", err)
	}
}

// watchChannelNotices filters the owner queue down to the frames a watch put on
// the watch channel; the target's own terminal job notification rides the same
// queue but is a different channel (and does not exist for a cross-session
// watcher at all).
func watchChannelNotices(notified []delivery.JobNotification) []delivery.JobNotification {
	var out []delivery.JobNotification
	for _, n := range notified {
		if n.Status == delivery.JobNotificationEventWatch {
			out = append(out, n)
		}
	}
	return out
}

// A watch whose condition never matched must not end in silence. The watching
// session has nothing else to wake on, so it reads as quiesced while it waits
// for a match that can no longer happen.
func TestWatchEndNoticeOnTerminalTargetForNeverFiredWatch(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
		return func(n delivery.JobNotification) { notified = append(notified, n) }
	}})
	rec, _ := createTestShell(jm, createShellOpts{Command: "go test ./..."})
	if _, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "(FAIL|ok  |PASS)"}); err != nil {
		t.Fatalf("install: %v", err)
	}

	exit := -1
	if err := jm.Finalize(rec.JobID, jobstore.StatusStopped, "run_timeout", &exit); err != nil {
		t.Fatalf("finalize: %v", err)
	}

	notices := watchChannelNotices(notified)
	if len(notices) != 1 {
		t.Fatalf("watch-channel notices = %d (%+v), want exactly one end notice", len(notices), notices)
	}
	if notices[0].JobID != rec.JobID {
		t.Errorf("end notice job_id = %q, want %q", notices[0].JobID, rec.JobID)
	}
	for _, want := range []string{"watch ended", "status=stopped", "reason=run_timeout", "output_bytes=0", "condition never matched"} {
		if !strings.Contains(notices[0].Reason, want) {
			t.Errorf("end notice missing %q; got %q", want, notices[0].Reason)
		}
	}
}

// The cross-session shape the public job_watch tool actually produces: watching
// a descendant's job installs on the OWNER's manager with the requesting session
// as receiver (configureDescendantReceiverWatch). The target's job-stopped
// notification goes to the owner, never to that receiver, so the end notice is
// the only thing the watcher can ever hear — and it must land on the receiver's
// queue rather than the owner's.
func TestWatchEndNoticeRoutesToCrossSessionReceiver(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var ownerQueue, receiverQueue []delivery.JobNotification
	jm.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
		return func(n delivery.JobNotification) { ownerQueue = append(ownerQueue, n) }
	}})
	rec, _ := createTestShell(jm, createShellOpts{Command: "go test ./..."})
	if _, err := jm.ConfigureWatch(watch.Request{
		Target:            rec.JobID,
		OutputMatch:       "(FAIL|ok  |PASS)",
		ReceiverSessionID: "S-observer",
		ReceiverNotify:    func(n delivery.JobNotification) { receiverQueue = append(receiverQueue, n) },
	}); err != nil {
		t.Fatalf("install: %v", err)
	}

	exit := -1
	if err := jm.Finalize(rec.JobID, jobstore.StatusStopped, "run_timeout", &exit); err != nil {
		t.Fatalf("finalize: %v", err)
	}

	notices := watchChannelNotices(receiverQueue)
	if len(notices) != 1 {
		t.Fatalf("receiver watch-channel notices = %d (%+v), want exactly one end notice", len(notices), notices)
	}
	for _, want := range []string{"watch ended", "status=stopped", "reason=run_timeout", "output_bytes=0", "condition never matched"} {
		if !strings.Contains(notices[0].Reason, want) {
			t.Errorf("end notice missing %q; got %q", want, notices[0].Reason)
		}
	}
	if owner := watchChannelNotices(ownerQueue); len(owner) != 0 {
		t.Errorf("owner watch-channel notices = %+v, want none (the notice belongs to the receiver)", owner)
	}
	// The owner's own job-stopped notification proves the queue was live, so the
	// assertion above is about routing rather than an empty run.
	if len(ownerQueue) == 0 {
		t.Error("owner queue is empty; it should still carry the target's own job-stopped notification")
	}
}

// TestDescendantReceiverWatchSurvivesJobManagerClose investigates issue #695's
// adversarial-review Finding 1: does a configureDescendantReceiverWatch-shaped
// watch (ReceiverSessionID set, ReceiverDelegateID empty) still deliver to its
// receiverNotify closure after its OWN job manager has gone through the close
// teardown Session.close() runs on every subagent in a dispose cascade
// (jobManager.closeRuntimeState)? If it does, a delegate that installed this
// watch on a descendant, then got disposed, remains a live receiver after
// dispose. If closeRuntimeState already tears the watch down, the hazard
// cannot reproduce this way.
//
// "armed" is the control: the identical watch, fired with no close in
// between, must reach the receiver -- proving the installed shape and the
// synthetic event actually exercise onSessionEvent's notify branch, so an
// empty queue in "after_close" is attributable to the close, not a setup
// mistake. Target is the session pseudo-target ("caller"), not a real shell
// job, so closeRuntimeState's running-job wait has nothing to wait for.
func TestDescendantReceiverWatchSurvivesJobManagerClose(t *testing.T) {
	t.Parallel()
	install := func(t *testing.T, jm *jobmgr.Manager, receiverQueue *[]delivery.JobNotification) {
		t.Helper()
		if _, err := jm.ConfigureWatch(watch.Request{
			Target:            watch.Caller,
			Events:            []string{"communicate"},
			ReceiverSessionID: "S-observer",
			ReceiverNotify:    func(n delivery.JobNotification) { *receiverQueue = append(*receiverQueue, n) },
		}); err != nil {
			t.Fatalf("install: %v", err)
		}
	}

	t.Run("armed", func(t *testing.T) {
		t.Parallel()
		jm := newTestJM(t)
		var receiverQueue []delivery.JobNotification
		install(t, jm, &receiverQueue)

		jm.OnSessionEvent(events.SessionEvent{Kind: events.EventCommunicate})

		if len(receiverQueue) == 0 {
			t.Fatal("receiver got no notification for a live watch -- setup does not exercise the notify branch, so the after_close case proves nothing")
		}
	})

	t.Run("after_close", func(t *testing.T) {
		t.Parallel()
		jm := newTestJM(t)
		var receiverQueue []delivery.JobNotification
		install(t, jm, &receiverQueue)

		// Simulate the watch's own job manager closing as part of a dispose
		// cascade: Session.close() calls jobManager.closeRuntimeState(budgetCtx) on
		// every subagent it drains, including a descendant whose job manager
		// holds a watch keyed to some other (possibly disposed) session as
		// receiver.
		if err := jm.CloseRuntimeState(context.Background()); err != nil {
			t.Fatalf("closeRuntimeState: %v", err)
		}

		jm.OnSessionEvent(events.SessionEvent{Kind: events.EventCommunicate})

		if len(receiverQueue) != 0 {
			t.Fatalf("receiver got %d notification(s) after its watch's job manager closed: %+v -- the watch survived teardown and can still deliver to a torn-down receiver", len(receiverQueue), receiverQueue)
		}
	})
}

// The end notice is for watches that ended unheard. A watch that already
// delivered has told its watcher everything it promised, so a trailing notice
// would be pure noise.
func TestWatchThatFiredGetsNoEndNoticeOnTerminalTarget(t *testing.T) {
	t.Parallel()
	t.Run("notification watch", func(t *testing.T) {
		t.Parallel()
		jm := newTestJM(t)
		var notified []delivery.JobNotification
		jm.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
			return func(n delivery.JobNotification) { notified = append(notified, n) }
		}})
		rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
		if _, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"}); err != nil {
			t.Fatalf("install: %v", err)
		}
		feedJob(jm, rec.JobID, []byte("server ready\n"))
		code := 0
		if err := jm.Finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
			t.Fatalf("finalize: %v", err)
		}

		notices := watchChannelNotices(notified)
		if len(notices) != 1 {
			t.Fatalf("watch-channel notices = %d (%+v), want only the match", len(notices), notices)
		}
		if !strings.HasPrefix(notices[0].Reason, "output_match: ") {
			t.Errorf("notice = %q, want only the output_match fire", notices[0].Reason)
		}
	})

}

// The end notice is teardown, not a condition fire. recent_watches deliveries
// answers "did this watch's condition ever produce anything", which is exactly
// the zero the notice exists to explain; counting the notice would erase it.
func TestWatchEndNoticeIsNotCountedAsADelivery(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
		return func(delivery.JobNotification) {}
	}})
	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	if _, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"}); err != nil {
		t.Fatalf("install: %v", err)
	}
	code := 0
	if err := jm.Finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("finalize: %v", err)
	}

	hist := jm.RecentWatchSummaries()
	if len(hist) != 1 {
		t.Fatalf("recent_watches = %+v, want one entry", hist)
	}
	if hist[0].Deliveries != 0 {
		t.Errorf("recent_watches deliveries = %d, want 0 (the end notice is not a condition fire)", hist[0].Deliveries)
	}
}

// When a job ends under a watch that never saw its condition, the watch's end
// notice is queued before the job's own terminal notice, so the watcher reads
// why the wait is over and then the outcome.
func TestJobFinishQueuesTheWatchEndNoticeBeforeTheTerminalNotice(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var order []bool
	jm.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
		return func(n delivery.JobNotification) {
			order = append(order, n.Status == delivery.JobNotificationEventWatch)
		}
	}})
	rec, err := createTestShell(jm, createShellOpts{Command: "go test ./..."})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "never printed"}); err != nil {
		t.Fatal(err)
	}

	code := 1
	if err := jm.Finalize(rec.JobID, jobstore.StatusFailed, "exit_nonzero", &code); err != nil {
		t.Fatal(err)
	}
	if len(order) != 2 || !order[0] || order[1] {
		t.Fatalf("queued notices (true = watch) = %v, want the watch end notice and then the terminal notice", order)
	}
}

func TestRestartEndsWatchesRuntimeLostBeforeReconcileCanSeeThem(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	original, err := jobmgr.NewNoSync(stateDir, jobtest.OwnerSessionID, func(delivery.JobNotification) {})
	if err != nil {
		t.Fatalf("new job manager: %v", err)
	}
	freezeClock(original)
	run, err := original.NewDelayedShell(jobmgr.ShellSpec{Command: "go test ./..."})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	if err := original.CommitDelayedShell(run); err != nil {
		t.Fatalf("commit shell: %v", err)
	}
	rec := run.Rec
	installed, err := original.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "(FAIL|ok  |PASS)"})
	if err != nil {
		t.Fatalf("install watch: %v", err)
	}
	crashJobManager(t, original)

	restarted := restartJobManager(t, stateDir, jobtest.OwnerSessionID, func(delivery.JobNotification) {})
	watches, err := restarted.Store().LoadWatches()
	if err != nil {
		t.Fatalf("load watches: %v", err)
	}
	watch := watches[installed.WatchID]
	if watch == nil {
		t.Fatalf("watch %q missing from durable registry after restart", installed.WatchID)
	}
	if watch.Active || watch.EndReason != "runtime_lost" {
		t.Errorf("watch after restart = %+v, want inactive runtime_lost", watch)
	}
}

func TestRestartSendsSystemNotificationForNoSendWatch(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	original, err := jobmgr.NewNoSync(stateDir, jobtest.OwnerSessionID, func(delivery.JobNotification) {})
	if err != nil {
		t.Fatalf("new job manager: %v", err)
	}
	freezeClock(original)
	run, err := original.NewDelayedShell(jobmgr.ShellSpec{Command: "go test ./..."})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	if err := original.CommitDelayedShell(run); err != nil {
		t.Fatalf("commit shell: %v", err)
	}
	rec := run.Rec
	if _, err := original.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "(FAIL|ok  |PASS)"}); err != nil {
		t.Fatalf("install watch: %v", err)
	}
	crashJobManager(t, original)

	var notified []delivery.JobNotification
	restarted := restartJobManager(t, stateDir, jobtest.OwnerSessionID, func(n delivery.JobNotification) { notified = append(notified, n) })
	if notices := watchChannelNotices(notified); len(notices) != 1 || notices[0].Reason != jobmgr.CallbackWatchesCancelledAtRestartMessage {
		t.Errorf("watch-channel notices after restart = %+v, want one callback-cancellation system notification", notices)
	}
	if pending := loadWatchSendRecord(t, restarted).Pending; len(pending) != 0 {
		t.Errorf("pending watch sends = %+v, want none for a no-send watch", pending)
	}
	if len(notified) != 2 || notified[0].JobID != rec.JobID {
		t.Fatalf("owner queue = %+v, want the target's job-stopped notification and cancellation notice", notified)
	}
}

// No-send watch delivery remains live-only by design. The durable registry names
// the receiver so restore can cancel the lost callback and route one explicit
// system notification to that agent; it does not reconstruct individual fires.
func TestNoSendReceiverWatchFiresWithoutLeavingDurableEvidence(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, err := createTestShell(jm, createShellOpts{Command: "npm run dev"})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	var received []delivery.JobNotification
	installed, err := jm.ConfigureWatch(watch.Request{
		Target:            rec.JobID,
		OutputMatch:       "ready",
		ReceiverSessionID: "S-parent",
		ReceiverNotify:    func(n delivery.JobNotification) { received = append(received, n) },
	})
	if err != nil {
		t.Fatalf("install receiver watch: %v", err)
	}

	feedJob(jm, rec.JobID, []byte("server ready\n"))

	// It matched, and only the live callback knows.
	if len(watchChannelNotices(received)) != 1 {
		t.Fatalf("receiver notifications = %+v, want the one output_match fire", received)
	}
	watches, err := jm.Store().LoadWatches()
	if err != nil {
		t.Fatalf("load watches: %v", err)
	}
	watch := watches[installed.WatchID]
	if watch == nil {
		t.Fatalf("watch %q missing from the durable registry", installed.WatchID)
	}
	// The registry names the receiver, so a restart can ask "whose watch was
	// this".
	if watch.ReceiverSessionID != "S-parent" {
		t.Errorf("registry receiver = %q, want S-parent", watch.ReceiverSessionID)
	}
	// No durable trace of the fire exists. The registry rows are the only events
	// this watch ever wrote.
	registryRows := 0
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.WatchID != installed.WatchID {
			continue
		}
		switch event.Kind {
		case jobstore.EventWatchRegistered, jobstore.EventWatchCleared:
			registryRows++
		default:
			t.Errorf("unexpected durable event %q for a no-send watch — callback cancellation does not reconstruct individual fires", event.Kind)
		}
	}
	// Guards the guard: a scan that matched nothing would pass the loop above
	// while proving nothing at all.
	if registryRows == 0 {
		t.Fatalf("scanned no events for watch %q; the evidence check above is vacuous", installed.WatchID)
	}
}

func TestRestartCancelsNoSendReceiverWatchWithSystemNotification(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	original, err := jobmgr.NewNoSync(stateDir, jobtest.OwnerSessionID, func(delivery.JobNotification) {})
	if err != nil {
		t.Fatalf("new job manager: %v", err)
	}
	freezeClock(original)
	run, err := original.NewDelayedShell(jobmgr.ShellSpec{Command: "npm run dev"})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	if err := original.CommitDelayedShell(run); err != nil {
		t.Fatalf("commit shell: %v", err)
	}
	rec := run.Rec
	installed, err := original.ConfigureWatch(watch.Request{
		Target:            rec.JobID,
		OutputMatch:       "ready",
		ReceiverSessionID: "S-parent",
		ReceiverNotify:    func(delivery.JobNotification) {},
	})
	if err != nil {
		t.Fatalf("install receiver watch: %v", err)
	}
	crashJobManager(t, original)

	var received []delivery.JobNotification
	restarted := restartJobManager(t, stateDir, jobtest.OwnerSessionID, func(n delivery.JobNotification) {
		received = append(received, n)
	})

	notices := watchChannelNotices(received)
	if len(notices) != 1 {
		t.Fatalf("restart cancellation notices = %+v, want exactly one", received)
	}
	reason := strings.TrimSpace(notices[0].Reason)
	body := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(reason, llm.SystemNotificationOpenTag), llm.SystemNotificationCloseTag))
	if !llm.IsMachineryNotificationText(reason) || body == "" {
		t.Fatalf("restart cancellation notice = %q, want a system notification with a nonempty body", notices[0].Reason)
	}
	watches, err := restarted.Store().LoadWatches()
	if err != nil {
		t.Fatalf("load watches: %v", err)
	}
	if watch := watches[installed.WatchID]; watch == nil || watch.Active || watch.EndReason != "runtime_lost" || watch.ReceiverSessionID != "S-parent" {
		t.Fatalf("watch after restart = %+v, want inactive runtime_lost receiver S-parent", watch)
	}
}
