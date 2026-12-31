package agent

import (
	"errors"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	tooldefs "primeradiant.com/evener/agent/internal/tool"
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
	t.Cleanup(func() { _ = jm.closeStoreOnly() })
	return &Session{id: sessionID, jobManager: jm, subagents: newSubagentManager(nil)}
}

// linkWatchDescendant attaches child below parent as a live subagent whose
// jobs forward to the parent, with parentJobID naming the parent delegate job.
func linkWatchDescendant(parent, child *Session, parentJobID string) {
	child.jobManager.forward = parent.jobManager.forwardEvent
	child.jobManager.parentJobID = parentJobID
	parent.subagents.track(&subagent{id: child.ID(), sess: child, status: SubagentRunning})
}

// startWatchTargetShell creates the running shell job a descendant watch
// targets, finishing it at cleanup before its owner's store closes.
func startWatchTargetShell(t *testing.T, s *Session, description string) string {
	t.Helper()
	rec, err := s.jobManager.createShell(createShellOpts{Command: "sleep 30", Description: description})
	if err != nil {
		t.Fatalf("create %s shell: %v", description, err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, s.jobManager, rec.JobID) })
	return rec.JobID
}

// loadWatchRecords reads the durable watch registry persisted in jm's job
// store.
func loadWatchRecords(t *testing.T, jm *jobManager) map[string]*jobstore.WatchRecord {
	t.Helper()
	watches, err := jm.store.LoadWatches()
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
