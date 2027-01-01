package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// startDelegateCommand starts a command the way a running helper does, with a
// receipt for its process in the tree's controller.
func startDelegateCommand(t *testing.T, jm *jobManager, jobID string) *job.Run {
	t.Helper()
	jm.newJobID = func(string) (string, error) { return jobID, nil }
	createDelegateShell(t, jm, jobID)
	_, _, begin := jm.currentJobParent()
	receipt, err := begin(jobID)
	if err != nil {
		t.Fatalf("begin the receipt of %s: %v", jobID, err)
	}
	if err := receipt.Commit(func() {}); err != nil {
		t.Fatalf("commit the receipt of %s: %v", jobID, err)
	}
	jm.mu.Lock()
	defer jm.mu.Unlock()
	run := jm.runs.Get(jobID)
	run.DelegateShell = receipt
	return run
}

func delegateJournalEvents(t *testing.T, jm *jobManager) []jobstore.Event {
	t.Helper()
	events, err := jobstore.ReadEvents(filepath.Join(jm.dir, "jobs.jsonl"))
	if err != nil {
		t.Fatalf("read the journal of %s: %v", jm.sessionID, err)
	}
	return events
}

// requireOneWriter fails when the numbers of a journal do not rise from record
// to record, which only a second writer can cause.
func requireOneWriter(t *testing.T, jms ...*jobManager) {
	t.Helper()
	for _, jm := range jms {
		last := int64(0)
		for _, event := range delegateJournalEvents(t, jm) {
			if event.Seq <= last {
				t.Fatalf("journal of %s: %s of %s has number %d after %d", jm.sessionID, event.Kind, event.JobID, event.Seq, last)
			}
			last = event.Seq
		}
	}
}

// recordedEnds lists every end the journal holds for the job.
func recordedEnds(t *testing.T, jm *jobManager, jobID string) []jobstore.Status {
	t.Helper()
	var ends []jobstore.Status
	for _, event := range delegateJournalEvents(t, jm) {
		if event.Kind == jobstore.EventJobFinished && event.JobID == jobID {
			ends = append(ends, event.Status)
		}
	}
	return ends
}

// reconcileStopOnce runs one pass of the stop's drain.
func reconcileStopOnce(t *testing.T, c *delegateTreeController, stop *delegateStopState) {
	t.Helper()
	requirements, current := c.stopReconcileRequirements(stop)
	if !current {
		t.Fatal("the stop is over")
	}
	evidence, err := collectDelegateReconcileEvidence(c.stateDir, requirements)
	if err != nil {
		t.Fatalf("collect the stop's evidence: %v", err)
	}
	plans, err := c.Reconcile(evidence)
	if plans.retirementRelease != nil {
		defer plans.retirementRelease()
	}
	if err != nil {
		t.Fatalf("reconcile the stop: %v", err)
	}
	for _, plan := range plans.shellRepairs {
		if err := executeDelegateShellRepair(plan, c.now()); err != nil {
			t.Fatalf("repair the journal of %s: %v", plan.delegateID, err)
		}
	}
}

func beginDelegateStop(t *testing.T, tree *delegateShellTree, id string) *delegateStopState {
	t.Helper()
	result, _, _, err := tree.controller.StopSubtree(rootDelegateActor(tree.root.ID()), id)
	if err != nil {
		t.Fatalf("stop %s: %v", id, err)
	}
	stop := tree.controller.stopForResult(result)
	if stop == nil {
		t.Fatalf("stop of %s is not under way", id)
	}
	return stop
}

func TestStoppingAHelperLeavesTheCommandsOfOthersRunning(t *testing.T) {
	tree := newDelegateShellTree(t)
	seedDelegateControllerIdle(t, tree.controller, "dlg_other", "")
	answered := startDelegateCommand(t, tree.childJM, "job_answered")
	code := 0
	// The helper has this command's whole result already, so no notice is due.
	if err := tree.childJM.finalizeKeptSync(answered, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("finish the answered command: %v", err)
	}
	startDelegateCommand(t, tree.childJM, "job_of_child")
	startDelegateCommand(t, tree.grandJM, "job_of_grandchild")
	journals := []*jobManager{tree.childJM, tree.grandJM}
	before := [][]jobstore.Event{delegateJournalEvents(t, tree.childJM), delegateJournalEvents(t, tree.grandJM)}

	stop := beginDelegateStop(t, tree, "dlg_other")
	if err := tree.controller.drainStop(context.Background(), stop, nil); err != nil {
		t.Fatalf("drain the stop: %v", err)
	}

	for i, jm := range journals {
		if after := delegateJournalEvents(t, jm); !reflect.DeepEqual(after, before[i]) {
			t.Errorf("the stop of another helper wrote to the journal of %s: %+v", jm.sessionID, after[len(before[i]):])
		}
	}
	finishDelegateShell(t, tree.grandJM, "job_of_grandchild")
	finishDelegateShell(t, tree.childJM, "job_of_child")
	requireOneWriter(t, tree.childJM, tree.grandJM)
	for _, end := range []struct {
		jm    *jobManager
		jobID string
	}{{tree.childJM, "job_of_child"}, {tree.childJM, "job_of_grandchild"}, {tree.grandJM, "job_of_grandchild"}} {
		if ends := recordedEnds(t, end.jm, end.jobID); !reflect.DeepEqual(ends, []jobstore.Status{jobstore.StatusCompleted}) {
			t.Errorf("journal of %s: ends of %s = %v, want the one it had", end.jm.sessionID, end.jobID, ends)
		}
	}
}

func TestStoppingAHelperSettlesEachCommandBelowItOnce(t *testing.T) {
	tree := newDelegateShellTree(t)
	c := tree.controller
	startDelegateCommand(t, tree.childJM, "job_stopped")
	startDelegateCommand(t, tree.grandJM, "job_completed")

	stop := beginDelegateStop(t, tree, "dlg_child")
	reconcileStopOnce(t, c, stop) // both processes still run

	finishDelegateShell(t, tree.grandJM, "job_completed")
	reconcileStopOnce(t, c, stop)
	if err := tree.childJM.finalize("job_stopped", jobstore.StatusStopped, "cancelled", nil); err != nil {
		t.Fatalf("finish the stopped command: %v", err)
	}
	for _, id := range []string{"dlg_grandchild", "dlg_child"} {
		if _, err := c.FinishGeneration(delegateLease{delegateID: id, generation: 1}, delegateFinish{}); err != nil {
			t.Fatalf("finish the run of %s: %v", id, err)
		}
	}
	if err := c.drainStop(context.Background(), stop, nil); err != nil {
		t.Fatalf("drain the stop: %v", err)
	}

	requireOneWriter(t, tree.childJM, tree.grandJM)
	for _, end := range []struct {
		jm     *jobManager
		jobID  string
		status jobstore.Status
		reason string
	}{
		{tree.childJM, "job_stopped", jobstore.StatusStopped, "cancelled"},
		{tree.childJM, "job_completed", jobstore.StatusCompleted, "exit_zero"},
		{tree.grandJM, "job_completed", jobstore.StatusCompleted, "exit_zero"},
	} {
		if ends := recordedEnds(t, end.jm, end.jobID); !reflect.DeepEqual(ends, []jobstore.Status{end.status}) {
			t.Errorf("journal of %s: ends of %s = %v, want one", end.jm.sessionID, end.jobID, ends)
		}
		if rec := loadStableShellRecord(t, end.jm, end.jobID); rec.Status != end.status || rec.Reason != end.reason {
			t.Errorf("journal of %s: %s ended %s/%s, want %s/%s", end.jm.sessionID, end.jobID, rec.Status, rec.Reason, end.status, end.reason)
		}
	}
}

// A command is admitted before its job is known, and its parent's journal can
// hold the start by then.
func TestStoppingAHelperWaitsForACommandThatIsStarting(t *testing.T) {
	tree := newDelegateShellTree(t)
	c := tree.controller
	_, _, begin := tree.grandJM.currentJobParent()
	receipt, err := begin("job_starting")
	if err != nil {
		t.Fatalf("begin the receipt: %v", err)
	}
	tree.grandJM.newJobID = func(string) (string, error) { return "job_starting", nil }
	createDelegateShell(t, tree.grandJM, "starting")
	before := delegateJournalEvents(t, tree.childJM)

	stop := beginDelegateStop(t, tree, "dlg_child")
	reconcileStopOnce(t, c, stop)
	if after := delegateJournalEvents(t, tree.childJM); !reflect.DeepEqual(after, before) {
		t.Fatalf("the stop settled a command that is starting: %+v", after[len(before):])
	}
	receipt.Abort()
}

func TestStoppingAHelperKeepsTheOneWriterOfALiveJournal(t *testing.T) {
	tree := newDelegateShellTree(t)
	c := tree.controller
	startDelegateCommand(t, tree.childJM, "job_running")
	// The helper that ran this one is gone, and nothing will report its end.
	started := c.now()
	if err := tree.childJM.forwardEvent(jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: "job_lost", Type: jobstore.JobShell,
		OwnerSessionID: "child-dlg_gone", ParentDelegateID: "dlg_gone", StartedAt: &started,
	}); err != nil {
		t.Fatalf("record the lost command: %v", err)
	}

	stop := beginDelegateStop(t, tree, "dlg_child")
	reconcileStopOnce(t, c, stop)
	if rec := loadStableShellRecord(t, tree.childJM, "job_lost"); !rec.Status.IsTerminal() {
		t.Fatalf("the lost command is %s after the stop, want an end", rec.Status)
	}
	finishDelegateShell(t, tree.childJM, "job_running")
	requireOneWriter(t, tree.childJM)
	if ends := recordedEnds(t, tree.childJM, "job_running"); !reflect.DeepEqual(ends, []jobstore.Status{jobstore.StatusCompleted}) {
		t.Fatalf("ends of the running command = %v, want the one it had", ends)
	}
}

// A construct failure that races a stop settles the delegate as stopped, and
// failCommittedStart takes its stop-won exit. Nothing else ever disposes what
// the isolation step built for the construction: the lane's clone environment
// (whose scratch the construction's own git snapshot mints) and the isolation
// worktree itself. That exit has to run the isolation cleanup like every other
// failure exit, or a stop that lands mid-construct leaves a directory, a held
// lease, and a registered lane behind.
func TestDelegateResourceCreate_StopWinningConstructFailureCleansIsolation(t *testing.T) {
	r := newWorktreeRepo(t)
	root := r.s
	ctx := context.Background()
	runtime, reservation, project := reserveWorktreeIsolatedDelegate(t, root, "stop mid-construct")
	isolation, err := runtime.prepareIsolation(ctx, reservation, project, nil)
	if err != nil {
		t.Fatalf("prepareIsolation: %v", err)
	}
	if !isolation.ownsFreshEnv || isolation.worktreePath == "" || !worktree.CheckoutPresent(isolation.worktreePath) {
		t.Fatalf("isolation = %+v, want an owned lane clone on a present worktree", isolation)
	}
	// The construction's git snapshot is what mints the lane clone's scratch;
	// one command on the clone stands in for it.
	lane, ok := isolation.env.(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("isolation env = %T, want a local environment", isolation.env)
	}
	if _, err := lane.ExecCommand(ctx, "true", 5000, "", nil); err != nil {
		t.Fatalf("ExecCommand on the lane clone: %v", err)
	}
	scratch := lane.SessionScratchDir()
	if scratch == "" {
		t.Fatal("the lane clone minted no session scratch, so there is nothing to clean up")
	}
	t.Cleanup(func() { _ = os.RemoveAll(scratch) })
	started, err := root.delegateController.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	_, cancelPlan, _, err := root.delegateController.StopSubtree(rootDelegateActor(root.ID()), started.lease.delegateID)
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	executeDelegateCancelPlan(cancelPlan)

	constructErr := errors.New("construct failed under the stop")
	result := runtime.failCommittedStart(started, isolation, nil, false, constructErr, "construction_failed")

	if !errors.Is(result.Err, constructErr) {
		t.Fatalf("failed create error = %v, want the construct failure %v", result.Err, constructErr)
	}
	// The stop won: the generation settled as stopped with resumability retained,
	// where a plain construct failure would have closed it.
	aggregate := delegateAggregateSnapshot(t, root.delegateController, started.lease.delegateID)
	if !aggregate.Resumable || aggregate.CurrentRunOpen {
		t.Fatalf("stop-racing delegate = %#v, want settled with durable resumability retained", aggregate)
	}
	// The stopped delegate stays resumable, so its named scratch is kept for
	// that resume and its root's archive.
	if _, err := os.Stat(scratch); err != nil {
		t.Errorf("the stop-won construct failure removed the resumable delegate's scratch %s: %v", scratch, err)
	}
	if worktree.CheckoutPresent(isolation.worktreePath) {
		t.Errorf("the isolation lane %s survived the stop-won construct failure", isolation.worktreePath)
	}
}

// Stopping a subagent ends that subagent's own run and nothing else (S6,
// Jesse's ruling): its run context is cancelled, while a subagent it started
// keeps running under a context of its own.
func TestUserStopCancelsOnlyTheTargetsRun(t *testing.T) {
	root := newTestSession(t)
	parentSession := newTestSession(t)
	childSession := newTestSession(t)
	parentCtx, cancelParent := context.WithCancel(context.Background())
	defer cancelParent()
	childCtx, cancelChild := context.WithCancel(context.Background())
	defer cancelChild()
	parent := &subagent{id: "child-session-a", sess: parentSession, running: true, cancel: cancelParent}
	child := &subagent{id: "child-session-b", sess: childSession, running: true, cancel: cancelChild}
	root.subagents.track(parent)
	parentSession.subagents.track(child)

	if found := root.subagentForChild("child-session-b"); found != child {
		t.Fatalf("subagentForChild found %p, want the nested subagent %p", found, child)
	}
	if _, got := root.subagentForChild("child-session-a").requestRunCancel(true); got != nil {
		t.Fatalf("requestRunCancel = %v, want the run stopping", got)
	}
	if parentCtx.Err() == nil {
		t.Fatal("the target's run context is still live")
	}
	if childCtx.Err() != nil {
		t.Fatal("stopping the target cancelled the subagent it started")
	}
	parent.mu.Lock()
	requested := parent.cancelRequested
	parent.mu.Unlock()
	child.mu.Lock()
	childRequested := child.cancelRequested
	child.mu.Unlock()
	if !requested || childRequested {
		t.Fatalf("cancelRequested target=%v child=%v, want only the target", requested, childRequested)
	}
}

// A run that is not running, or is already settling, has nothing to stop.
func TestUserStopRefusesARunThatIsNotRunning(t *testing.T) {
	idle := &subagent{id: "idle"}
	if _, err := idle.requestRunCancel(true); !errors.Is(err, errSubagentNotRunning) {
		t.Fatalf("idle requestRunCancel = %v, want errSubagentNotRunning", err)
	}
	settling := &subagent{id: "settling", running: true, settlementClaimed: true}
	if _, err := settling.requestRunCancel(true); !errors.Is(err, errSubagentSettling) {
		t.Fatalf("settling requestRunCancel = %v, want errSubagentSettling", err)
	}
	// A second stop while the first is still unwinding the run finds it
	// already stopping, so a retry answers notRunning rather than stopping.
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopping := &subagent{id: "stopping", running: true, cancel: cancel}
	if _, err := stopping.requestRunCancel(true); err != nil {
		t.Fatalf("first requestRunCancel = %v", err)
	}
	if _, err := stopping.requestRunCancel(true); !errors.Is(err, errSubagentSettling) {
		t.Fatalf("repeated requestRunCancel = %v, want errSubagentSettling", err)
	}
}

// requestRunCancel captures the run's own done channel under the same lock
// as its admission check, so a caller cannot be handed a channel a
// concurrent run reset invalidates between the check and the wait. Found by
// RoboRev on this PR: the caller used to read sub.done separately, before
// this admission check, which can race a settle-and-resume in between.
func TestRequestRunCancelReturnsTheAdmittedRunsDoneChannelAtomically(t *testing.T) {
	original := make(chan struct{})
	sub := &subagent{id: "atomic", running: true, done: original, cancel: func() {}}
	done, err := sub.requestRunCancel(false)
	if err != nil {
		t.Fatalf("requestRunCancel = %v", err)
	}
	if done != original {
		t.Fatal("requestRunCancel returned a different channel than the run it admitted")
	}
	// Simulate a concurrent reset for a new run (resetSubagentForRunLocked):
	// the channel already handed back must stay this run's own, not track
	// whatever sub.done now holds.
	sub.mu.Lock()
	sub.done = make(chan struct{})
	sub.mu.Unlock()
	select {
	case <-done:
		t.Fatal("the returned channel must not be the reset run's channel")
	default:
	}
}

// A cancellation is credited to the user in the coordinator's packet only
// when the caller marks it a direct user stop (S6, StopDelegateRun):
// any other cancel leaves the run error's own text, so it is never
// misattributed as "Stopped by the user." Found by RoboRev on this PR.
func TestDelegateFinish_OnlyADirectUserStopReadsStoppedByTheUser(t *testing.T) {
	readPacketMessage := func(t *testing.T, finish delegateFinish) string {
		t.Helper()
		var message string
		if finish.packet == nil || json.Unmarshal(finish.packet.Message, &message) != nil {
			t.Fatalf("packet = %+v, want a decodable message", finish.packet)
		}
		return message
	}

	notUserStop := &subagent{id: "not-user-stop", sess: newTestSession(t), running: true, done: make(chan struct{}), cancel: func() {}}
	if _, err := notUserStop.requestRunCancel(false); err != nil {
		t.Fatalf("requestRunCancel(false) = %v", err)
	}
	if got := readPacketMessage(t, notUserStop.buildDelegateFinish("", context.Canceled, nil)); got != context.Canceled.Error() {
		t.Fatalf("cancelled without a direct user stop = %q, want the run error's own text %q", got, context.Canceled.Error())
	}

	userStop := &subagent{id: "user-stop", sess: newTestSession(t), running: true, done: make(chan struct{}), cancel: func() {}}
	if _, err := userStop.requestRunCancel(true); err != nil {
		t.Fatalf("requestRunCancel(true) = %v", err)
	}
	if got := readPacketMessage(t, userStop.buildDelegateFinish("", context.Canceled, nil)); got != delegateUserStopMessage {
		t.Fatalf("cancelled with a direct user stop = %q, want %q", got, delegateUserStopMessage)
	}
}

// End to end on a stable delegate: the stop ends its run as cancelled, with
// no durable subtree stop, the delegate idle and still resumable, and the
// coordinator told the user stopped it. A second stop finds nothing running,
// and an unknown delegate is an error.
func TestStopDelegateRunEndsTheRunAsCancelledByTheUser(t *testing.T) {
	harness := newStableStopRuntimeHarness(t)
	root, delegateID := harness.root, harness.fixture.delegateID

	got, err := root.StopDelegateRun(delegateID)
	if err != nil || got != appwire.DelegateStopStopping {
		t.Fatalf("StopDelegateRun = %q, %v; want stopping", got, err)
	}
	harness.release()
	testwait.Until(t, "the stopped run to settle", func() bool {
		root.delegateController.mu.Lock()
		defer root.delegateController.mu.Unlock()
		aggregate := root.delegateController.durable[delegateID]
		return aggregate != nil && !aggregate.CurrentRunOpen && aggregate.LatestOutcome != nil
	})

	root.delegateController.mu.Lock()
	aggregate := *root.delegateController.durable[delegateID]
	root.delegateController.mu.Unlock()
	if aggregate.LatestOutcome.Status != delegatestore.OutcomeCancelled || aggregate.Phase != delegatestore.PhaseIdle || !aggregate.Resumable || aggregate.PendingStopSeq != 0 {
		t.Fatalf("stopped delegate = outcome %+v phase %q resumable %v pending stop %d; want cancelled, idle, resumable, no stop fence",
			aggregate.LatestOutcome, aggregate.Phase, aggregate.Resumable, aggregate.PendingStopSeq)
	}
	var message string
	if aggregate.LatestPacket == nil || json.Unmarshal(aggregate.LatestPacket.Message, &message) != nil || message != delegateUserStopMessage {
		t.Fatalf("the coordinator's packet = %+v, want %q", aggregate.LatestPacket, delegateUserStopMessage)
	}
	events, err := root.delegateController.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.SubtreeStopRequested != nil {
			t.Fatalf("a user stop wrote a durable subtree stop: %+v", event)
		}
	}

	if again, err := root.StopDelegateRun(delegateID); err != nil || again != appwire.DelegateStopNotRunning {
		t.Fatalf("second StopDelegateRun = %q, %v; want notRunning", again, err)
	}
	if _, err := root.StopDelegateRun("dlg_unknown"); !errors.Is(err, ErrUnknownDelegate) {
		t.Fatalf("unknown delegate = %v, want ErrUnknownDelegate", err)
	}
}

// Stopping a delegate ends only its own run: the subagents it started keep
// working and report to it. What one of them sent while the stopped turn was
// still running, and the report it sends afterwards, both reach the stopped
// delegate, whose next run presents them in the order they were sent.
func TestStoppedDelegateStillReceivesWhatItsSubagentSends(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		adapter := newMessagingAdapter("COORD-BRIEF", "WORKER-BRIEF")
		coordinatorWorking, updateDeferred, reportGate := make(chan struct{}), make(chan struct{}), make(chan struct{})
		releaseReport := sync.OnceFunc(func() { close(reportGate) })
		defer releaseReport()
		var root *Session
		var deferOnce sync.Once
		stopCoordinator := func() {
			rows := root.delegateController.snapshotsForChildSession(root.subagents.sessions()[0].ID())
			if len(rows) != 1 {
				t.Errorf("the root holds %d rows for its coordinator, want 1", len(rows))
				return
			}
			if got, err := root.StopDelegateRun(rows[0].id); err != nil || got != appwire.DelegateStopStopping {
				t.Errorf("StopDelegateRun = %q, %v; want stopping", got, err)
			}
		}
		adapter.script("root",
			func(llm.Request) llm.Response {
				return delegateToolResponse("coord", "COORD-BRIEF: start one worker delegate and keep working.")
			},
			func(llm.Request) llm.Response { return agenttest.FinalResponse("waiting on the coordinator") },
		)
		adapter.script("COORD-BRIEF",
			func(llm.Request) llm.Response {
				return delegateToolResponse("worker", "WORKER-BRIEF: send an update, then finish.")
			},
			// The user's stop lands while this turn still runs, after the
			// worker's update was put aside for the turn's end.
			func(llm.Request) llm.Response {
				close(coordinatorWorking)
				awaitSignal(t, updateDeferred, "the worker's update to wait for the coordinator's turn")
				stopCoordinator()
				return jobListResponse("cut")
			},
		)
		adapter.script("WORKER-BRIEF",
			func(llm.Request) llm.Response {
				awaitSignal(t, coordinatorWorking, "the coordinator's second request")
				return updateResponse("upd", "WORKER_UPDATE")
			},
			func(llm.Request) llm.Response {
				awaitSignal(t, reportGate, "the coordinator's stopped run to settle")
				return agenttest.FinalResponse("WORKER_REPORT")
			},
		)
		root = newMessagingRoot(t, adapter, func(cfg *SessionConfig) {
			cfg.testOnly.delegateDeliveryClassified = func(s *Session, isDeferred bool) {
				if s != root && isDeferred {
					deferOnce.Do(func() { close(updateDeferred) })
				}
			}
		})
		serveSupervisionRootWakes(t, root)
		if _, err := root.ProcessInput(tripwireCtx(t), "start", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		adapter.waitForRequests(t, "COORD-BRIEF", 2)
		synctest.Wait()
		releaseReport()
		time.Sleep(drainRecheckInterval)
		synctest.Wait()

		coordinator := root.subagents.sessions()[0]
		worker := coordinator.subagents.sessions()[0]
		root.delegateController.mu.Lock()
		waiting := len(root.delegateController.durable[worker.owningDelegateID].PendingDeliveries)
		root.delegateController.mu.Unlock()
		if waiting != 0 {
			t.Errorf("%d deliveries of the worker still wait for the stopped coordinator", waiting)
		}
		requests := adapter.requestsFor("COORD-BRIEF")
		last := messagesText(requests[len(requests)-1].Messages)
		update, report := strings.Index(last, "WORKER_UPDATE"), strings.Index(last, "WORKER_REPORT")
		if len(requests) < 3 || update < 0 || report < update {
			t.Fatalf("the coordinator made %d requests; the last holds the update at %d and the report at %d, want a later run showing both in order:\n%s", len(requests), update, report, last)
		}
	})
}
