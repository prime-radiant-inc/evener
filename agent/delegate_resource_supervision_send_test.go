package agent

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/internal/supervision/children"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	toolpkg "primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

func TestDelegateTerminalCommunicateMarksGenerationEvidence(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	lease := startDelegateAttentionEvidenceGeneration(t, c, "dlg_target")
	c.mu.Lock()
	runtime := c.live[lease.delegateID].binding.Runtime()
	c.mu.Unlock()
	runtime.profile = NewOpenAIProfile("gpt-5.2")

	reg := toolpkg.NewRegistry()
	_ = registerCommunicateTool(reg, newToolDeps(runtime))
	ctx := context.WithValue(context.Background(), delegateRunLeaseContextKey{}, lease)
	if _, err := reg.Get("communicate").Exec(ctx, nil, map[string]any{
		"content": "reported result",
		"next":    "send_and_end_turn",
	}); err != nil {
		t.Fatalf("communicate: %v", err)
	}
	if !runtime.communicated() || !strings.Contains(runtime.communicateOutput(), "reported result") {
		t.Fatalf("reported path changed: called=%t output=%q", runtime.communicated(), runtime.communicateOutput())
	}
	if recorded, err := c.recordAttentionNoAction(lease); err != nil || recorded {
		t.Fatalf("record no-action after terminal = recorded:%t err:%v, want refusal", recorded, err)
	}
	snapshot, err := c.completionSnapshot(lease)
	if err != nil {
		t.Fatalf("completionSnapshot: %v", err)
	}
	if !snapshot.terminalSeen || snapshot.outcome != children.NoOutcome {
		t.Fatalf("terminal evidence = %#v, want terminal-seen with no no-action outcome", snapshot)
	}
}

func TestDelegateResourceSupervision_AttentionQuietYieldRecordsExplicitNoAction(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response {
			return quietYieldResponse("attention-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	snapshots := make(chan delegateCompletionSnapshot, 1)
	updateSessionTestConfig(sub.sess, func(cfg *testConfig) {
		cfg.subagentBeforeSettlement = captureStableCompletionSnapshot(snapshots)
	})
	armStableSupervisionAttention(t, sub, "attention:no-action", "inspect the completed work")
	waitForStableSupervisionRun(t, root, fixture.childID)
	snapshot := <-snapshots
	if snapshot.requirement != children.AttentionOnly || snapshot.outcome != children.AttentionNoAction || snapshot.terminalSeen {
		t.Fatalf("quiet attention evidence = %#v, want explicit attention no-action", snapshot)
	}
	if got := supervisionRequestCount(fixture.adapter); got != 2 {
		t.Fatalf("provider requests = %d, want warm report plus one quiet attention response", got)
	}
}

func TestDelegateResourceSupervision_AttentionFollowUpRequiresReport(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	bare := func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("bare without communicate")}
	}
	var root *Session
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response {
			if err := root.subagents.get(fixture.childID).sess.Enqueue(context.Background(), "queued follow-up work"); err != nil {
				t.Fatal(err)
			}
			return quietYieldResponse("attention-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
		bare, bare, bare, bare,
		func(llm.Request) llm.Response { return agenttest.FinalResponse("follow-up report") },
	})
	root = restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	snapshots := make(chan delegateCompletionSnapshot, 1)
	updateSessionTestConfig(sub.sess, func(cfg *testConfig) {
		cfg.subagentBeforeSettlement = captureStableCompletionSnapshot(snapshots)
	})
	armStableSupervisionAttention(t, sub, "attention:follow-up", "inspect before follow-up")
	waitForStableSupervisionRun(t, root, fixture.childID)

	snapshot := <-snapshots
	if snapshot.requirement != children.ReportRequired || !snapshot.terminalSeen {
		t.Fatalf("attention follow-up evidence = %#v, want report-required terminal", snapshot)
	}
	finished := latestDelegateControllerRunFinished(t, root.delegateController, fixture.delegateID)
	aggregate := delegateAggregateSnapshot(t, root.delegateController, fixture.delegateID)
	if finished.Disposition != delegatestore.DispositionReported || finished.DeliveryID == "" || aggregate.LatestPacket == nil || aggregate.LatestPacket.Kind != delegatestore.PacketReported {
		t.Fatalf("attention follow-up finish = %#v aggregate=%#v, want reported delivery", finished, aggregate)
	}
	if got := supervisionRequestCount(fixture.adapter); got != 7 {
		t.Fatalf("provider requests = %d, want warm, attention, four follow-up attempts, and recovery report", got)
	}
}

// TestDelegateResourceSupervision_FinalTurnFinalizesWithNoRootWake pins the
// half of the finalization contract that would be a defect if it failed: a
// delegate whose final turn completes with nothing outstanding reaches its
// terminal phase on its own. It supplies no wake and installs no root wake
// consumer — it never calls serveSupervisionRootWakes, never runs a root turn,
// and arms no attention that a root retry would have to drive. Nothing but the
// run's own completion can move the row, so a green result here says
// finalization does not wait for an unrelated event.
//
// It also shows why the report's own wake is not the trigger: the report is
// delivered to a root that is never woken, and the row is terminal anyway.
// The run's tail holds finalization open only while the delegate owns
// outstanding work (drainForFinalization, agent/subagents.go); with no jobs
// there is nothing to hold it, so the tail reaches RunFinished directly. A
// tail that waited on a root wake instead would leave sub.finalizing set, and
// waitForStableSupervisionRun would refuse until its tripwire.
func TestDelegateResourceSupervision_FinalTurnFinalizesWithNoRootWake(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("final report") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	// Unserved: the warm run IS the terminal run under test, so there is no
	// attention arm here for the root's retry to own.
	warmDelegateUnservedRoot(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	// Non-vacuity: the turn ran and answered terminally. A row that finalized
	// without ever reaching the provider would satisfy the phase check for the
	// wrong reason.
	if got := supervisionRequestCount(fixture.adapter); got != 1 {
		t.Fatalf("provider requests = %d, want the final turn's single request", got)
	}
	finished := latestDelegateControllerRunFinished(t, root.delegateController, fixture.delegateID)
	if finished.Generation != 1 || finished.Disposition != delegatestore.DispositionReported || finished.DeliveryID == "" {
		t.Fatalf("final turn finish = %#v, want generation 1's reported delivery", finished)
	}
	aggregate := delegateAggregateSnapshot(t, root.delegateController, fixture.delegateID)
	if aggregate.CurrentRunOpen || aggregate.Phase != delegatestore.PhaseIdle {
		t.Fatalf("finalized row = phase:%s current_run_open:%t, want the terminal idle row with no run open", aggregate.Phase, aggregate.CurrentRunOpen)
	}
	if aggregate.LatestPacket == nil || aggregate.LatestPacket.Kind != delegatestore.PacketReported {
		t.Fatalf("finalized row packet = %#v, want the delivered report", aggregate.LatestPacket)
	}
}

// TestDelegateResourceSupervision_CommittedAttentionStartRefusesASecondTurn
// pins the attention start hand-off. Between the committed start and the run
// goroutine that takes the generation over, sub.running is still false, the
// reservation is consumed, and the attention id is no longer pending -- so a
// wake-edge drive arriving in that gap declines the attention drive (nothing
// left to dispatch) and falls through to driveSubagentNotificationTurn, which
// reads the child as idle and launches a second, UNLEASED EntryNotification
// turn on the very session the generation is about to run.
//
// The two turns then share one session: whichever reaches its drain ladder
// first pops the follow-up the attention turn queued, and when that is the
// unleased turn the run never admits report-requiring work. The generation
// settles attention-only/no-action instead of report-required, which is the
// load-sensitive failure this pins:
//
//	attention follow-up evidence = {requirement:0x0 outcome:0x1 terminalSeen:false}
func TestDelegateResourceSupervision_CommittedAttentionStartRefusesASecondTurn(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	bare := func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("bare without communicate")}
	}
	var root *Session
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response {
			if err := root.subagents.get(fixture.childID).sess.Enqueue(context.Background(), "queued follow-up work"); err != nil {
				t.Fatal(err)
			}
			return quietYieldResponse("attention-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
		bare, bare, bare, bare,
		func(llm.Request) llm.Response { return agenttest.FinalResponse("follow-up report") },
	})
	root = restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	snapshots := make(chan delegateCompletionSnapshot, 1)
	updateSessionTestConfig(sub.sess, func(cfg *testConfig) {
		cfg.subagentBeforeSettlement = captureStableCompletionSnapshot(snapshots)
	})
	var handoffMu sync.Mutex
	var handoffSeen, secondTurnLaunched bool
	updateSessionTestConfig(root, func(cfg *testConfig) {
		cfg.delegateAttentionStartCommitted = func(committed *subagent) {
			launched := root.driveSubagentNotificationTurn(committed)
			handoffMu.Lock()
			defer handoffMu.Unlock()
			if handoffSeen {
				return
			}
			handoffSeen, secondTurnLaunched = true, launched
		}
	})
	armStableSupervisionAttention(t, sub, "attention:committed-start", "inspect before follow-up")
	waitForStableSupervisionRun(t, root, fixture.childID)

	handoffMu.Lock()
	seen, launched := handoffSeen, secondTurnLaunched
	handoffMu.Unlock()
	if !seen {
		t.Fatal("the committed attention start hand-off was never observed")
	}
	if launched {
		t.Fatal("a committed attention start left the child drivable as a plain notification turn")
	}
	snapshot := <-snapshots
	if snapshot.requirement != children.ReportRequired || !snapshot.terminalSeen {
		t.Fatalf("committed-start attention evidence = %#v, want report-required terminal", snapshot)
	}
	if got := supervisionRequestCount(fixture.adapter); got != 7 {
		t.Fatalf("provider requests = %d, want warm, attention, four follow-up attempts, and recovery report", got)
	}
}

// TestDelegateResourceSupervision_CommittedSendStartRefusesASecondTurn pins the
// send-path start hand-off (issue #940): the same committed-start window #932
// closed for attention starts also exists on the delegate send path. CommitStart
// consumes the reservation, but sub.running stays false through the restored
// side effects and the start-input mutation plans (BeginStartInput, preseedInput,
// CompleteStartInput), so a wake-edge drive arriving in that gap reads an idle
// child and driveChildIfNotStopGated falls through to
// driveSubagentNotificationTurn, which launches a second, UNLEASED
// EntryNotification turn on the session the generation is about to run. The two
// turns then share one drain ladder and the queue pop (a destructive pop with no
// owner check) lets the unleased turn steal the run's queued input. The send path
// must take the drive claim atomically with its drivability check and hold it
// across the whole window, so the child refuses the drive-down.
func TestDelegateResourceSupervision_CommittedSendStartRefusesASecondTurn(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("send result") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	var handoffMu sync.Mutex
	var handoffSeen, secondTurnLaunched bool
	updateSessionTestConfig(root, func(cfg *testConfig) {
		cfg.delegateSendStartCommitted = func(committed *subagent) {
			launched := root.driveSubagentNotificationTurn(committed)
			handoffMu.Lock()
			defer handoffMu.Unlock()
			if handoffSeen {
				return
			}
			handoffSeen, secondTurnLaunched = true, launched
		}
	})
	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "committed send start", 0)
	if outcome.result.Err != nil || outcome.result.Action != "started" {
		t.Fatalf("committed send start = %+v, want started", outcome.result)
	}

	handoffMu.Lock()
	seen, launched := handoffSeen, secondTurnLaunched
	handoffMu.Unlock()
	if !seen {
		t.Fatal("the committed send start hand-off was never observed")
	}
	if launched {
		t.Fatal("a committed send start left the child drivable as a plain notification turn")
	}
	waitForStableSupervisionRun(t, root, fixture.childID)
}

// TestDelegateResourceSupervision_EarlyCommittedSendStartRefusesASecondTurn
// pins the EARLIEST stretch of the send-start window (#940): commit -> child
// resolution. The late delegateSendStartCommitted seam fires only after
// restoreIdleForSend has produced the child AND the per-subagent `driving`
// claim is held, so it proves nothing about the stretch the issue names:
// CommitStart -> restoreIdleForSend -> admitReconstructed/AttachRuntime. This
// test drives the child from a seam placed immediately after CommitStart, while
// the child object is not yet resolved, and asserts the id-keyed claim refuses
// the drive: the retained idle child never reads drivable and no second,
// unleased EntryNotification turn launches on it.
func TestDelegateResourceSupervision_EarlyCommittedSendStartRefusesASecondTurn(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("send result") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	var handoffMu sync.Mutex
	var claimSeen, claimHeld, candidateFound, secondTurnLaunched bool
	updateSessionTestConfig(root, func(cfg *testConfig) {
		cfg.delegateSendStartClaimed = func(childSessionID string) {
			// Resolve the retained idle child by the id the claim is keyed by,
			// exactly as the wake edge would before the child is re-resolved.
			candidate := root.subagents.get(childSessionID)
			handoffMu.Lock()
			defer handoffMu.Unlock()
			if claimSeen {
				return
			}
			claimSeen = true
			claimHeld = root.childCommittedSendStart(childSessionID)
			if candidate == nil {
				return
			}
			candidateFound = true
			// This is the drive the wake edge would launch. With the id-keyed
			// claim held the guard must refuse it; without the claim the idle
			// child passes and this launches a second, unleased turn.
			secondTurnLaunched = root.driveSubagentNotificationTurn(candidate)
		}
	})
	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "early committed send start", 0)
	if outcome.result.Err != nil || outcome.result.Action != "started" {
		t.Fatalf("early committed send start = %+v, want started", outcome.result)
	}

	handoffMu.Lock()
	seen, held, found, launched := claimSeen, claimHeld, candidateFound, secondTurnLaunched
	handoffMu.Unlock()
	if !seen {
		t.Fatal("the early committed send start claim was never observed")
	}
	if !found {
		t.Fatal("the retained idle child was not resident at the early committed send start")
	}
	if !held {
		t.Fatal("the committed send start did not hold the id-keyed claim before the child was resolved")
	}
	if launched {
		t.Fatal("an early committed send start left the child drivable as a plain notification turn")
	}
	waitForStableSupervisionRun(t, root, fixture.childID)
	if got := supervisionRequestCount(fixture.adapter); got != 2 {
		t.Fatalf("provider requests = %d, want warm plus the one send turn", got)
	}
}

// TestDelegateResourceSupervision_UnleasedTurnWithholdsWatchAttentionOnly pins
// both directions of a stable delegate's unleased admission.
//
// Withholding: a pending watch row is durable attention a leased generation
// presents, and the unleased projection keeps it out of the request the child
// prepares. Carrying: ordinary work the child owns is not watch work and still
// runs, because a guard that suppressed the whole unleased turn is WORSE than
// the bug it would fix -- it strands the completion drives and restored-delegate
// tasks the same code path serves.
//
// The two directions are one test on purpose. Only both together describe the
// invariant: withholding the watch row may not cost the child its ordinary work.
func TestDelegateResourceSupervision_UnleasedTurnWithholdsWatchAttentionOnly(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	// Preparation is not a pure builder: its context-management phase elicits a
	// compaction note and summarizes history, both provider calls. The child is
	// put under enough pressure that the phase runs, so the assertions below are
	// about a request that really was prepared rather than one short-circuited
	// before the history was built.
	seedSessionHistory(t, sub.sess, 10)
	forcePressureAbove(t, sub.sess, sub.sess.contextMgr.CheckpointThreshold)

	// DIRECTION ONE -- the notice never reaches an unleased request. The case is
	// the issue's own: a watch notice on the child's queue while an unleased turn
	// prepares. Asserted structurally -- the notice is ABSENT from the request
	// history and PRESENT as pending durable attention -- never by message text.
	//
	// Both surfaces matter and pin different bugs. Asking only about the queue is
	// the wrong surface: a deferred notice has been APPENDED to resident history,
	// so the queue reads empty while the request expands exactly the turn the
	// projection exists to withhold. Asking only about the durable row pins the
	// write and misses the presentation.
	// The notice is made durable attention WITHOUT arming its wake, so this proof
	// cannot race the leased generation the arm would start: the row is still
	// pending when the unleased request is prepared, which is precisely the
	// window the finding names.
	queued := delivery.JobNotification{
		Kind:   delivery.JobNotificationKindWatch,
		JobID:  "job:unleased-admission",
		Status: delivery.JobNotificationEventWatch,
		Reason: "watch send failed",
	}
	wantID := deferredWatchAttentionID(queued)
	notice := sub.sess.formatJobNotificationReminder([]deliverableJobNotification{{Notification: queued}})
	if _, err := sub.sess.appendDelegateNotificationDurably(wantID, notice); err != nil {
		t.Fatalf("append the deferred watch notice: %v", err)
	}
	fold, foldErr := attentionfold.Read(transcriptPath(sub.sess.stateDir, sub.sess.id), sub.sess.id)
	if foldErr != nil {
		t.Fatalf("read the child's attention fold: %v", foldErr)
	}
	if !slices.Contains(fold.PendingIDs(), wantID) {
		t.Fatalf("pending attention rows = %v, want %q: the notice is not the pending item this proof needs", fold.PendingIDs(), wantID)
	}
	prepared, err := sub.sess.prepareModelRequestWithError(context.Background(), 0, new(events.RoundTimings))
	history := prepared.history
	if err != nil {
		t.Fatalf("unleased model request on the stable child = %v, want it to carry its ordinary work", err)
	}
	for _, msg := range history {
		if strings.Contains(msg.Text(), "job:unleased-admission") {
			t.Fatal("the unleased request presents the watch notice: the durable row was appended to history and then expanded into the request")
		}
	}
	// Settled history is PRESERVED: a row a leased generation already presented
	// is conversation, not withheld work, and holding it back would rewrite the
	// child's own history.
	if kept, dropped := sub.sess.dropUnleasedWatchAttentionTurns(context.Background(), []schema.Turn{
		{Kind: schema.TurnSteering, AttentionID: "delegate:already-presented"},
	}); len(dropped) != 0 || len(kept) != 1 {
		t.Fatalf("the unleased projection dropped %d settled row(s), want it to preserve conversation the child already holds", len(dropped))
	}
	sub.sess.drainJobNotifications()

	// DIRECTION TWO -- unleased work that is NOT watch work still runs. This is
	// the assertion a "refuse everything without a lease" guard fails, and that
	// guard is worse than the bug: it strands every legitimate unleased path the
	// audit says to preserve (a restored delegate's first task, a completion
	// drive). An ordinary terminal completion is the sharpest case, because it is
	// the one a stable child must still be able to consume.
	seedOwnedDurablePending(t, sub.sess.jobManager, "job_ordinary_unleased", jobstore.JobShell)
	sub.sess.enqueueJobNotification(delivery.JobNotification{
		JobID:   "job_ordinary_unleased",
		JobType: "shell",
		Status:  "completed",
	})
	if queuedWatchNotices(t, sub.sess) != 0 {
		t.Fatal("an ordinary completion is being read as a watch notice")
	}
	markProcessing(sub.sess)
	if !sub.sess.acceptNotificationInput(context.Background(), "unleased-ordinary") {
		t.Fatal("an unleased turn carrying an ordinary completion was refused: the guard broke the fallback it must preserve")
	}
}

// TestDelegateResourceSupervision_LateWatchNoticeNeverReachesAnUnleasedRequest
// pins the round-boundary write.
//
// A watch notice can arrive AFTER a stable child's unleased turn has accepted its
// opening batch and BEFORE the next request is prepared. injectLaterJobNotifications
// is the write that sees it there, so the deferral has to be that same shared
// code: a check that only looked at opening acceptance would leave this arrival
// on the queue, and the request that follows would present it outside a lease.
//
// The assertion is the DURABLE ATTENTION ROW plus the emptied queue, not the
// message text: the notice must be owed to a leased generation and absent from
// the unleased turn's reminder.
func TestDelegateResourceSupervision_LateWatchNoticeNeverReachesAnUnleasedRequest(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	late := watchSendDiagnosticNotification("watch:late", "job:late", "watch send failed: delivery_id=late")
	if !sub.sess.stableChildTurnNeedsLease(context.Background()) {
		t.Fatal("the child is not the unleased stable-turn case this test needs")
	}
	// Hold the wake the deferral arms. The wake drives a leased generation
	// synchronously, and that generation presents the row: running it here would
	// measure the leased presentation instead of the unleased request this test
	// is about. Held, the row stays pending across that request, which is
	// exactly the window the projection has to cover.
	sub.sess.mu.Lock()
	previousNotify := sub.sess.notifyFunc
	sub.sess.mu.Unlock()
	var wakes atomic.Int64
	sub.sess.SetNotifyFunc(func() { wakes.Add(1) })
	t.Cleanup(func() { sub.sess.SetNotifyFunc(previousNotify) })

	// The round boundary: this is exactly what the round loop calls before each
	// request, and it is where the late notice would otherwise be written.
	sub.sess.enqueueJobNotification(late)
	sub.sess.injectLaterJobNotifications(context.Background())
	if wakes.Load() == 0 {
		t.Fatal("the deferral armed no wake: no leased generation would ever present the row")
	}

	// The notice is not on the queue (it cannot ride an unleased turn)...
	if got := queuedWatchNotices(t, sub.sess); got != 0 {
		t.Fatal("the late watch notice is still on the ordinary queue after the round-boundary write")
	}
	// ...and it is DURABLE, so a leased generation still presents it.
	fold, err := attentionfold.Read(transcriptPath(sub.sess.stateDir, sub.sess.id), sub.sess.id)
	if err != nil {
		t.Fatalf("read the child's attention fold: %v", err)
	}
	wantID := deferredWatchAttentionID(late)
	found := false
	for _, id := range fold.Order {
		if id == wantID {
			found = true
		}
	}
	if !found {
		t.Fatalf("child attention rows = %v, want the late notice under %q: it was neither carried nor deferred", fold.Order, wantID)
	}
	// And the unleased request that follows is admitted without the notice: with
	// nothing queued there is no unleased watch turn to prepare, so the request
	// proceeds and its history carries no watch reminder.
	prepared, err := sub.sess.prepareModelRequestWithError(context.Background(), 0, new(events.RoundTimings))
	history := prepared.history
	if err != nil {
		t.Fatalf("unleased request after the round-boundary write = %v, want it admitted", err)
	}
	for _, msg := range history {
		if strings.Contains(msg.Text(), wantID) || strings.Contains(msg.Text(), "job:late") {
			t.Fatal("the unleased request presents the late watch notice: the boundary write left it deliverable")
		}
	}
}

// TestDelegateResourceSupervision_MixedBatchCarriesTheCompletionAndDefersTheWatch
// pins the MIXED batch. A recovered shell completion and a deliverable watch
// notice can share a stable child's queue. The completion has no lease to inherit
// but is perfectly deliverable, so the turn must carry it; the watch notice must
// not ride along, and must not be dropped either.
//
// A gate that refuses the whole batch passes the watch half and fails here: every
// retry sees the same pair, so the completion is never delivered until some
// unrelated generation intervenes. That is the failure mode this test exists for.
func TestDelegateResourceSupervision_MixedBatchCarriesTheCompletionAndDefersTheWatch(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	// A deliverable ordinary completion beside a watch notice, both owed.
	seedOwnedDurablePending(t, sub.sess.jobManager, "job_mixed_completion", jobstore.JobShell)
	sub.sess.enqueueJobNotification(delivery.JobNotification{
		JobID:   "job_mixed_completion",
		JobType: "shell",
		Status:  "completed",
	})
	sub.sess.enqueueJobNotification(watchSendDiagnosticNotification("watch:mixed", "job:mixed", "watch send failed: delivery_id=mixed"))
	if queuedWatchNotices(t, sub.sess) != 1 || queuedOrdinaryNotices(t, sub.sess) != 1 {
		t.Fatal("the mixed batch did not land as one watch notice plus one ordinary completion")
	}
	foldBefore, err := attentionfold.Read(transcriptPath(sub.sess.stateDir, sub.sess.id), sub.sess.id)
	if err != nil {
		t.Fatalf("read the child's attention fold before the turn: %v", err)
	}

	// The unleased turn is ADMITTED: the completion is real work it owns.
	markProcessing(sub.sess)
	if !sub.sess.acceptNotificationInput(context.Background(), "unleased-mixed") {
		t.Fatal("a mixed batch was refused whole: the ordinary completion can never be delivered on any retry")
	}

	// The watch notice left the ordinary queue: it can no longer ride an unleased
	// turn.
	if got := queuedWatchNotices(t, sub.sess); got != 0 {
		t.Fatal("the watch notice is still on the ordinary queue after the mixed turn")
	}
	// And it is DURABLE, not dropped: the child's own attention fold holds a row
	// under the deferral identity this half owns. The fold is the model-visible
	// surface, so a row there is what a leased generation presents.
	foldAfter, err := attentionfold.Read(transcriptPath(sub.sess.stateDir, sub.sess.id), sub.sess.id)
	if err != nil {
		t.Fatalf("read the child's attention fold after the turn: %v", err)
	}
	if len(foldAfter.Order) <= len(foldBefore.Order) {
		t.Fatalf("child attention rows = %v, want the deferred watch notice appended (was %v)", foldAfter.Order, foldBefore.Order)
	}
	if !slices.ContainsFunc(foldAfter.Order, func(id string) bool {
		return strings.HasPrefix(id, deferredWatchAttentionPrefix)
	}) {
		t.Fatalf("child attention rows = %v, want one under the deferral identity", foldAfter.Order)
	}
}

// TestDelegateResourceSupervision_NotificationDriveIsAnUnleasedInputTurn pins
// the documented drive exception (#6797). A stable child's notification drive
// is an admitted input on the resident runtime, not a leased generation
// (docs/subagent-management/11-delegate-resource-model.md, "Notification drives
// are input turns"), and the bounds written there are what make it safe:
//
//   - the ordinary completion the drive exists to serve rides the drive turn, and
//   - the watch notice beside it does NOT, because an unleased turn withholds
//     every pending watch row and defers the notice to leased attention, which
//     then presents it and credits the presentation.
//
// This is the regression guard for the documented contract. If a later change
// gives the drive a lease of its own, the watch notice may ride the turn and
// this test's expectation has to move with the doc.
func TestDelegateResourceSupervision_NotificationDriveIsAnUnleasedInputTurn(t *testing.T) {
	adapter := &streamingAdapter{name: "openai"}
	recoverProvider(adapter)
	root, _ := newQuotaDelegateRoot(t, adapter)
	sub, _ := startQuotaDelegate(t, root)
	testwait.Until(t, "the delegate's first run finishes", func() bool { return subagentDone(sub) })

	// The structural premise: this child is a stable delegate child (it carries
	// an owning delegate id), so any turn without a lease in its context is the
	// unleased case this contract describes. The drive passes none.
	if !sub.sess.stableChildTurnNeedsLease(context.Background()) {
		t.Fatal("the child is not the unleased stable-turn case this contract describes")
	}

	// The drive quietly acknowledges the ordinary completion in one round.
	adapter.mu.Lock()
	adapter.streamScript = func(st *llm.ChanStream) {
		resp := quietYieldResponse("drive-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		st.Send(llm.StreamEvent{Type: llm.StreamEventFinish, FinishReason: &resp.Finish, Usage: &resp.Usage, Response: &resp})
	}
	adapter.mu.Unlock()

	// One deliverable completion beside one watch notice, both owed by the child.
	enqueueCompletedJobNotification(t, sub.sess, "job_drive_completion")
	const watchSentinel = "drivewatch-sentinel"
	sub.sess.enqueueJobNotification(watchSendDiagnosticNotification(
		"watch:drive", "job:drive", "watch send failed: delivery_id="+watchSentinel,
	))
	if queuedWatchNotices(t, sub.sess) != 1 || queuedOrdinaryNotices(t, sub.sess) != 1 {
		t.Fatalf("the mixed batch did not land as one watch notice plus one ordinary completion: watch=%d ordinary=%d",
			queuedWatchNotices(t, sub.sess), queuedOrdinaryNotices(t, sub.sess))
	}

	preDrive := len(adapterRequests(adapter))
	if !root.driveSubagentNotificationTurn(sub) {
		t.Fatal("the notification drive did not launch")
	}
	testwait.Until(t, "the drive delivers its ordinary completion", func() bool {
		return sub.sess.jobNotificationsDelivered() == 1 && !driving(sub)
	})

	// The drive turn carried the completion and not the watch notice. An
	// unleased turn must not present attention a leased generation has to
	// credit.
	requests := adapterRequests(adapter)
	if len(requests) <= preDrive {
		t.Fatal("the drive turn made no provider request")
	}
	driveReq := requests[preDrive : preDrive+1]
	if !requestsContain(driveReq, "job_drive_completion") {
		t.Fatal("the drive turn did not carry the queued completion")
	}
	if requestsContain(driveReq, watchSentinel) {
		t.Fatal("the drive turn presented a watch notice unleased: no generation can credit that presentation")
	}
	if got := queuedWatchNotices(t, sub.sess); got != 0 {
		t.Fatalf("watch notices still queued after the drive turn = %d, want the notice deferred", got)
	}
	fold, err := attentionfold.Read(transcriptPath(sub.sess.stateDir, sub.sess.id), sub.sess.id)
	if err != nil {
		t.Fatalf("read the child's attention fold: %v", err)
	}
	if !slices.ContainsFunc(fold.Order, func(id string) bool {
		return strings.HasPrefix(id, deferredWatchAttentionPrefix)
	}) {
		t.Fatalf("child attention rows = %v, want the watch notice deferred under %q", fold.Order, deferredWatchAttentionPrefix)
	}

	// The deferral is not a drop: a leased generation presents the notice and
	// credits the presentation. Only a leased turn covers an attention row, so
	// the consumed marker is the proof that the presentation was leased.
	testwait.Until(t, "a leased generation presents the deferred watch notice", func() bool {
		return requestsContain(adapterRequests(adapter)[preDrive:], watchSentinel)
	})
	// The store queue is the authority: a leased presentation removes the
	// deferred row, with no transcript resolution marker. Consumption lands on
	// the turn's settled finish, after the request the loop above saw.
	var pendingWatch []string
	testwait.Until(t, "the leased presentation consumes the deferred watch notice", func() bool {
		ids, err := sub.sess.pendingDelegateAttentionIDs()
		if err != nil {
			return false
		}
		pendingWatch = ids
		return !slices.ContainsFunc(ids, func(id string) bool {
			return strings.HasPrefix(id, deferredWatchAttentionPrefix)
		})
	})
	consumed := !slices.ContainsFunc(pendingWatch, func(id string) bool {
		return strings.HasPrefix(id, deferredWatchAttentionPrefix)
	})
	if !consumed {
		t.Fatalf("pending child attention = %v, want the deferred row consumed by its presentation", pendingWatch)
	}
}

// TestDelegateResourceSupervision_CommittedSendStartRollbackRedrivesDroppedWake
// pins the deferred-wake regression the id-keyed committed-send-start claim
// introduced (#940). While the claim is held a wake-edge drive refuses, so a
// child notification that arrives in the window is DROPPED: its notify runs
// driveChildIfNotStopGated, which returns early on the claim, and nothing else
// re-triggers the drive. On the hand-off path the run about to launch drains the
// child's queue, so the drop is harmless. But when the send FAILS after taking
// the claim -- here its start reservation is aborted before the commit -- no run
// is handed over, and unless the non-handoff rollback re-drives the child's
// undelivered attention the queued notification sits undriven forever.
//
// The notice is an ORDINARY terminal completion, not a watch delivery. A watch
// notice is the one payload a stable child's unleased turn must refuse (LIFE-01,
// #2340), so seeding one here would pin the drop against a drive the gate is
// required to deny. What this test pins is the rollback's re-drive, which every
// other kind of queued notification still needs, so the payload is the kind the
// gate permits: a terminal shell completion with a durable pending record, which
// is what makes it deliverable at all.
//
// This test is load-bearing for that fix: with the rollback's re-drive removed,
// the notification enqueued while the claim was held is never drained and the
// child never runs a second turn.
func TestDelegateResourceSupervision_CommittedSendStartRollbackRedrivesDroppedWake(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("drained notification") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	var mu sync.Mutex
	var claimSeen, wakeDropped bool
	updateSessionTestConfig(root, func(cfg *testConfig) {
		cfg.delegateSendStartClaimed = func(childSessionID string) {
			candidate := root.subagents.get(childSessionID)
			if candidate == nil || candidate.sess == nil {
				return
			}
			// A child notification arrives with the claim held: enqueue it and
			// fire the child's notify exactly as a real arrival would. The wake
			// edge reads the claim and refuses, leaving the queue undelivered.
			seedOwnedDurablePending(t, candidate.sess.jobManager, "job_redrive_dropped_wake", jobstore.JobShell)
			candidate.sess.enqueueJobNotification(delivery.JobNotification{
				JobID:   "job_redrive_dropped_wake",
				JobType: "shell",
				Status:  "completed",
			})
			candidate.sess.notify()
			mu.Lock()
			claimSeen = true
			wakeDropped = root.childCommittedSendStart(childSessionID) &&
				root.subagents.get(childSessionID).sess.peekNotifications() > 0
			mu.Unlock()
			// Fail the send after the claim: abort the in-flight reservation so
			// the commit below cannot hand a run over.
			abortDelegateStartReservation(root, fixture.delegateID)
		}
	})

	warmRequests := supervisionRequestCount(fixture.adapter)
	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "must not launch", 1000)
	if outcome.result.Err == nil {
		t.Fatalf("aborted committed send start = %#v, want refusal", outcome.result)
	}

	mu.Lock()
	seen, dropped := claimSeen, wakeDropped
	mu.Unlock()
	if !seen {
		t.Fatal("the committed send start claim was never observed")
	}
	if !dropped {
		t.Fatal("the claim did not leave the child's queued notification undelivered")
	}

	// The rollback's re-drive is now the only thing that can drain the queue.
	testwait.Until(t, "dropped notification redriven after the rollback", func() bool {
		return supervisionRequestCount(fixture.adapter) > warmRequests
	})
	waitForStableSupervisionRun(t, root, fixture.childID)
	if pending := sub.sess.peekNotifications(); pending != 0 {
		t.Fatalf("child notifications pending after rollback re-drive = %d, want 0", pending)
	}
	if got := supervisionRequestCount(fixture.adapter); got != warmRequests+1 {
		t.Fatalf("provider requests = %d, want warm plus one notification-drive turn", got)
	}
}

// TestDelegateResourceSupervision_CommittedSendStartRollbackRedrivesDroppedAttention
// pins the stable-delegate-attention half of the deferred-wake regression the
// id-keyed committed-send-start claim introduced (#940). Attention wakes do not
// travel the notification path: an armed attention reaches
// driveDelegateAttention through the child's notify, and the claim makes
// that return early. So attention armed while the claim is held is dropped
// exactly like a queued notification, and driveChildrenWithUndeliveredAttention
// does not see it. When the send FAILS after taking the claim -- here its start
// reservation is aborted before the commit -- no run is handed over, and unless
// the rollback also re-drives pending stable attention the armed attention sits
// undriven forever.
//
// This test is load-bearing for that fix: with the rollback's attention re-drive
// removed, the attention armed while the claim was held is never driven and the
// child never runs a second turn.
func TestDelegateResourceSupervision_CommittedSendStartRollbackRedrivesDroppedAttention(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response {
			return quietYieldResponse("attention-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	var mu sync.Mutex
	var claimSeen, wakeDropped bool
	updateSessionTestConfig(root, func(cfg *testConfig) {
		cfg.delegateSendStartClaimed = func(childSessionID string) {
			candidate := root.subagents.get(childSessionID)
			if candidate == nil || candidate.sess == nil {
				return
			}
			// A stable attention is armed with the claim held: arming notifies,
			// the child's notify runs driveDelegateAttention, and the claim
			// refuses it, leaving the attention pending and undriven.
			armStableSupervisionAttention(t, candidate, "attention:redrive-dropped-wake", "inspect before the drive is admitted")
			pending, err := candidate.sess.pendingDelegateAttentionIDs()
			if err != nil {
				t.Errorf("inspect armed attention: %v", err)
			}
			mu.Lock()
			claimSeen = true
			wakeDropped = root.childCommittedSendStart(childSessionID) && len(pending) > 0
			mu.Unlock()
			// Fail the send after the claim: abort the in-flight reservation so
			// the commit below cannot hand a run over.
			abortDelegateStartReservation(root, fixture.delegateID)
		}
	})

	warmRequests := supervisionRequestCount(fixture.adapter)
	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "must not launch", 1000)
	if outcome.result.Err == nil {
		t.Fatalf("aborted committed send start = %#v, want refusal", outcome.result)
	}

	mu.Lock()
	seen, dropped := claimSeen, wakeDropped
	mu.Unlock()
	if !seen {
		t.Fatal("the committed send start claim was never observed")
	}
	if !dropped {
		t.Fatal("the claim did not leave the armed attention undriven")
	}

	// The rollback's attention re-drive is now the only thing that can drive the
	// armed attention.
	testwait.Until(t, "dropped attention redriven after the rollback", func() bool {
		return supervisionRequestCount(fixture.adapter) > warmRequests
	})
	waitForStableSupervisionRun(t, root, fixture.childID)
	pending, err := sub.sess.pendingDelegateAttentionIDs()
	if err != nil {
		t.Fatalf("inspect pending attention after rollback re-drive: %v", err)
	}
	if len(pending) != 0 {
		t.Fatalf("child attention pending after rollback re-drive = %v, want none", pending)
	}
	if got := supervisionRequestCount(fixture.adapter); got != warmRequests+1 {
		t.Fatalf("provider requests = %d, want warm plus one attention-drive turn", got)
	}
}

// TestDelegateResourceSupervision_CommittedSendStartRollbackRedrivesBoth
// pins the ORDERING half of the deferred-wake fix (#940): when BOTH a child
// notification and armed stable attention land inside the committed-send-start
// window, the rollback's re-drive must not strand one of them. The previous
// inline order drove the notification turn first; driveSubagentNotificationTurn
// sets sub.driving synchronously before it returns, so the immediate
// driveDelegateAttention refused on that flag, and nothing retried it --
// the notification turn's own re-drive check looks only at notifications, not
// armed attention. The rollback now shares the wake edge's order
// (driveChildIfNotStopGated: stable attention FIRST, whose run drains the
// notification queue, then the notification turn), so neither stays pending.
//
// With the pre-fix order this test's final wait never sees the attention drain
// and times out: that is the load-bearing falsification.
func TestDelegateResourceSupervision_CommittedSendStartRollbackRedrivesBoth(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response {
			return quietYieldResponse("attention-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("drained notification") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	var mu sync.Mutex
	var claimSeen, bothPending bool
	updateSessionTestConfig(root, func(cfg *testConfig) {
		cfg.delegateSendStartClaimed = func(childSessionID string) {
			candidate := root.subagents.get(childSessionID)
			if candidate == nil || candidate.sess == nil {
				return
			}
			// Both kinds of dropped wake arrive with the claim held: a queued
			// child notification fires the wake edge, the armed attention fires
			// it again, and the claim refuses each.
			candidate.sess.enqueueJobNotification(delivery.JobNotification{
				Kind:   delivery.JobNotificationKindWatch,
				JobID:  "redrive-both-wake",
				Status: delivery.JobNotificationEventWatch,
			})
			candidate.sess.notify()
			armStableSupervisionAttention(t, candidate, "attention:redrive-both", "inspect before the drive is admitted")
			pending, err := candidate.sess.pendingDelegateAttentionIDs()
			if err != nil {
				t.Errorf("inspect armed attention: %v", err)
			}
			mu.Lock()
			claimSeen = true
			bothPending = root.childCommittedSendStart(childSessionID) &&
				candidate.sess.peekNotifications() > 0 && len(pending) > 0
			mu.Unlock()
			// Fail the send after the claim so the non-handoff rollback owns the
			// re-drive.
			abortDelegateStartReservation(root, fixture.delegateID)
		}
	})

	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "must not launch", 1000)
	if outcome.result.Err == nil {
		t.Fatalf("aborted committed send start = %#v, want refusal", outcome.result)
	}

	mu.Lock()
	seen, pendingBoth := claimSeen, bothPending
	mu.Unlock()
	if !seen {
		t.Fatal("the committed send start claim was never observed")
	}
	if !pendingBoth {
		t.Fatal("the claim did not leave both a notification and the armed attention pending")
	}

	// With the fix the attention is driven first and its run drains the
	// notification, so both queues empty. With the pre-fix notification-first
	// order the attention stays pending and this bounds out.
	testwait.Until(t, "attention and notification both redriven after the rollback", func() bool {
		pending, err := sub.sess.pendingDelegateAttentionIDs()
		if err != nil {
			return false
		}
		return len(pending) == 0 && sub.sess.peekNotifications() == 0
	})
	waitForStableSupervisionRun(t, root, fixture.childID)
}

// TestDelegateResourceSupervision_SendRefusedWhileChildFinalizing pins the
// delegate send admission guard (#940 review): a send must refuse busy while
// the target child's finalizer is still live, exactly as the sibling drive
// guard in driveDelegateAttention already does. `running` goes false at
// the top of the run's finalize block, before FinishGeneration moves the
// aggregate back to idle and before finalizing is cleared, so a send landing in
// that window would otherwise pass a guard that checks only running/driving,
// set driving, and start a run concurrently with the in-flight finalizer.
//
// The reachable idle+finalizing ordering has no test seam: the
// subagentAfterFinalStatePublish hook fires BEFORE FinishGeneration, so the
// aggregate still reads Running there and a send is refused by ReserveStart
// before it ever reaches this guard. This test therefore sets the finalizing
// flag on the quiescent retained child directly -- the guard under test reads
// exactly this flag under sub.mu, so the state is faithful to the race window
// even though it is installed rather than raced.
func TestDelegateResourceSupervision_SendRefusedWhileChildFinalizing(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("must not have started") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	sub.mu.Lock()
	if sub.running || sub.driving {
		sub.mu.Unlock()
		t.Fatal("retained child is not quiescent before the finalizing pin")
	}
	sub.finalizing = true
	sub.mu.Unlock()

	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "must be refused while finalizing", 0)
	sub.mu.Lock()
	sub.finalizing = false
	sub.mu.Unlock()

	if !errors.Is(outcome.result.Err, errDelegateTargetBusy) {
		t.Fatalf("send while child finalizing = %+v, want target busy", outcome.result)
	}
	if outcome.result.Action == "started" || outcome.result.Action == "steered" {
		t.Fatalf("send while child finalizing action = %q, want a busy refusal", outcome.result.Action)
	}
	waitForStableSupervisionRun(t, root, fixture.childID)
}

// abortDelegateStartReservation aborts the delegate's outstanding start
// reservation from inside a test seam, forcing the in-flight send down a
// non-handoff exit after it has taken the committed-send-start claim.
func abortDelegateStartReservation(root *Session, delegateID string) {
	c := root.delegateController
	c.mu.Lock()
	var receipt *delegateStartReservation
	for _, record := range c.reservations {
		if record != nil && record.delegateID == delegateID {
			receipt = record.receipt
			break
		}
	}
	c.mu.Unlock()
	if receipt != nil {
		_ = c.AbortStart(receipt)
	}
}

// TestDelegateResourceSupervision_CommittedSendStartContentionRefusesSecondSend
// pins the contention path on the SAME child session id: while one send for the
// delegate holds the committed-send-start window, a second send for that same
// child must refuse busy and must not launch a second run. The second send is
// issued from the first send's claim seam, so it lands with the first
// reservation outstanding and the claim held.
//
// Reachability (#940): this is the reachable contention path. The
// claimChildCommittedSendStart refusal branch in delegateRuntime.send is a
// defensive guard that no public call sequence can enter:
//   - ReserveStart refuses a second reservation for one delegateID
//     (delegate_tree_start.go "for _, existing := range c.reservations"),
//   - the run-started event moves the aggregate to PhaseRunning, so ReserveStart
//     refuses again between CommitStart and the hand-off (fold.go PhaseRunning),
//   - child session ids are minted uniquely per delegate
//     (delegate_tree_start.go ReserveCreate "identifier.MustNewSessionID"), so
//     two different delegates can never share the claim's key.
//
// The busy refusal asserted here is therefore produced by ReserveStart's
// reservation guard, not by the claim branch. The claim branch is still correct
// as defence in depth, but it cannot be driven from the public API.
func TestDelegateResourceSupervision_CommittedSendStartContentionRefusesSecondSend(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("contended send result") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	var mu sync.Mutex
	var second sendMessageResult
	var secondSeen bool
	updateSessionTestConfig(root, func(cfg *testConfig) {
		cfg.delegateSendStartClaimed = func(string) {
			mu.Lock()
			defer mu.Unlock()
			if secondSeen {
				return
			}
			secondSeen = true
			// A concurrent positive-wait send for the same child, landing with
			// the first reservation outstanding. It must refuse busy rather than
			// start a second run on this session.
			second = (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "contending send", 1000).result
		}
	})

	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "winning send", 0)
	if outcome.result.Err != nil || outcome.result.Action != "started" {
		t.Fatalf("winning send = %#v, want started", outcome.result)
	}

	mu.Lock()
	seen := secondSeen
	contended := second
	mu.Unlock()
	if !seen {
		t.Fatal("the committed send start claim was never observed")
	}
	if !errors.Is(contended.Err, errDelegateTargetBusy) {
		t.Fatalf("contending send error = %v, want target busy", contended.Err)
	}
	if contended.Action == "started" || contended.Action == "steered" {
		t.Fatalf("contending send action = %q, want a busy refusal", contended.Action)
	}
	waitForStableSupervisionRun(t, root, fixture.childID)
	// Only the warm run and the winning send's run were launched.
	if got := supervisionRequestCount(fixture.adapter); got != 2 {
		t.Fatalf("provider requests = %d, want warm plus exactly one contended winner run", got)
	}
}

// A busy child the controller can't see (here: the controller has released
// the finalization, and the child is marked driving, standing in for a drive
// in flight on an idle child) is refused before anything is committed, by
// the send's own look at the child.
func TestDelegateSendToABusyChildTheControllerCantSeeIsARefusal(t *testing.T) {
	t.Parallel()
	held := holdDelegateReleasedByTheController(t)
	defer held.release()
	// The controller no longer holds the delegate, so a refusal can only
	// come from the send's own look at the child.
	assertStartAdmitted(t, held.s.delegateController, held.delegateID, "once the controller has released the finalization")
	held.child.mu.Lock()
	held.child.driving = true
	held.child.mu.Unlock()
	defer func() {
		held.child.mu.Lock()
		held.child.driving = false
		held.child.mu.Unlock()
	}()
	before := delegateAggregateSnapshot(t, held.s.delegateController, held.delegateID)
	res := executeDelegateTool(context.Background(), held.s, "call_send", "delegate_send", map[string]any{"to": held.delegateID, "content": "Is drain ordering fine?"})
	if !res.IsError || !strings.Contains(res.Output, "target_busy") {
		t.Fatalf("a send to a busy child = %q (error %v), want a target_busy refusal", res.Output, res.IsError)
	}
	assertDelegateUnchanged(t, held.s.delegateController, held.delegateID, before, "the refused send")
}

// A send whose child turns busy after the send resolved it is refused as
// target_busy with nothing written: the send takes the child's drive guard
// before it commits its start, so no start is committed that the child then
// can't take. The hook stands in for a real racer that doesn't check the
// send's claim, such as trySetDisposeGate gating the child for disposal.
func TestDelegateSendToAChildThatTurnsBusyCommitsNothing(t *testing.T) {
	t.Parallel()
	held := holdDelegateReleasedByTheController(t)
	defer held.release()
	updateSessionTestConfig(held.s, func(cfg *testConfig) {
		cfg.delegateSendChildResolved = func(sub *subagent) {
			sub.mu.Lock()
			sub.driving = true
			sub.mu.Unlock()
		}
	})
	defer func() {
		held.child.mu.Lock()
		held.child.driving = false
		held.child.mu.Unlock()
	}()
	before := delegateAggregateSnapshot(t, held.s.delegateController, held.delegateID)
	res := executeDelegateTool(context.Background(), held.s, "call_send", "delegate_send", map[string]any{"to": held.delegateID, "content": "Is drain ordering fine?"})
	if !res.IsError || !strings.Contains(res.Output, "target_busy") {
		t.Fatalf("a send to a child that turned busy = %q (error %v), want a target_busy refusal", res.Output, res.IsError)
	}
	assertDelegateUnchanged(t, held.s.delegateController, held.delegateID, before, "the refused send")
}

// A resident child's drive guard is held from before the send commits its
// start until the run takes it over. A disposal that races the commit
// (trySetDisposeGate, which refuses only a running or driving child) is
// refused, so it can't gate a child that has just been handed a generation.
func TestDelegateSendHoldsAResidentChildsGuardThroughItsCommit(t *testing.T) {
	t.Parallel()
	held := holdDelegateReleasedByTheController(t)
	defer held.release()
	c := held.s.delegateController
	var guardTaken, probed, disposalWon atomic.Bool
	updateSessionTestConfig(held.s, func(cfg *testConfig) {
		cfg.delegateSendChildResolved = func(*subagent) { guardTaken.Store(true) }
	})
	// The controller reads its clock inside CommitStart, which is where the
	// probe races the commit.
	c.mu.Lock()
	now := c.now
	c.now = func() time.Time {
		if guardTaken.Load() && probed.CompareAndSwap(false, true) {
			if held.child.trySetDisposeGate() {
				disposalWon.Store(true)
				held.child.clearDisposeGate()
			}
		}
		return now()
	}
	c.mu.Unlock()
	res := executeDelegateTool(context.Background(), held.s, "call_send", "delegate_send", map[string]any{"to": held.delegateID, "content": "Is drain ordering fine?"})
	if !probed.Load() {
		t.Fatal("the probe never ran during the send's commit")
	}
	if disposalWon.Load() {
		t.Fatal("a disposal gated the child while the send committed its start: the send wasn't holding its drive guard")
	}
	if !sendTaken(res) {
		t.Fatalf("send = %q (error %v), want it taken", res.Output, res.IsError)
	}
}

// If a different subagent replaces the resident child between the send's
// guard and its commit, the send gives the resident's guard back before it
// guards the replacement: the resident is never left marked driving, which
// would keep every later drive off it.
func TestDelegateSendReleasesAResidentReplacedAfterItsCommit(t *testing.T) {
	t.Parallel()
	held := holdDelegateReleasedByTheController(t)
	defer held.release()
	resident := held.child
	// The replacement is busy, so the send refuses it after the commit and
	// nothing runs on either.
	replacement := &subagent{id: resident.id, sess: resident.sess, driving: true}
	manager := held.s.subagents
	var swapped atomic.Bool
	updateSessionTestConfig(held.s, func(cfg *testConfig) {
		cfg.delegateSendChildResolved = func(sub *subagent) {
			if sub == resident && swapped.CompareAndSwap(false, true) {
				manager.track(replacement)
			}
		}
	})
	// Cleanups run last-registered first: the resident goes back before the
	// session closes.
	t.Cleanup(func() {
		manager.track(resident)
	})
	executeDelegateTool(context.Background(), held.s, "call_send", "delegate_send", map[string]any{"to": held.delegateID, "content": "Is drain ordering fine?"})
	if !swapped.Load() {
		t.Fatal("the resident was never replaced")
	}
	resident.mu.Lock()
	driving := resident.driving
	resident.mu.Unlock()
	if driving {
		t.Fatal("the replaced resident was left marked driving")
	}
}

// A delegate_send that asks to wait, whose committed start a covering stop
// ends before the send hands the start to a run, is answered with the stopped
// outcome at once. Closing the start settles the generation, so the send must
// not sit out its whole max_wait waiting for an inline delivery the covering
// stop will never hand it (#3502).
func TestDelegateSendStartAStopEndedIsReportedStopped(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	// A covering stop lands in the send's committed-start window, between the
	// commit and the start-input hand-off, so the send's own BeginStartInput
	// finds the generation already Stopping.
	var stopMu sync.Mutex
	var stopErr error
	updateSessionTestConfig(root, func(cfg *testConfig) {
		cfg.delegateSendStartCommitted = func(*subagent) {
			_, _, _, err := root.delegateController.StopSubtree(rootDelegateActor(root.ID()), fixture.delegateID)
			stopMu.Lock()
			stopErr = err
			stopMu.Unlock()
		}
	})
	start := time.Now()
	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "send into a stop", 5_000)
	elapsed := time.Since(start)

	stopMu.Lock()
	err := stopErr
	stopMu.Unlock()
	if err != nil {
		t.Fatalf("stop the delegate in the send's committed-start window: %v", err)
	}
	if got := string(outcome.result.Status); got != "stopped" {
		t.Fatalf("send whose start a stop ended reported status %q, want stopped: %+v", got, outcome.result)
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("send whose start a stop ended waited %s, want it answered as soon as the start closed", elapsed)
	}
}

func TestDelegateResourceSupervision_AttentionGoalContinuationRequiresReport(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	bare := func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("bare without communicate")}
	}
	var root *Session
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response {
			started, err := root.subagents.get(fixture.childID).sess.SetGoal(context.Background(), "finish continuation work")
			if err != nil || started {
				t.Errorf("SetGoal during attention = started:%t err:%v, want deferred", started, err)
			}
			return quietYieldResponse("attention-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
		bare, bare, bare, bare,
		func(llm.Request) llm.Response { return agenttest.FinalResponse("continuation report") },
	})
	root = restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	snapshots := make(chan delegateCompletionSnapshot, 1)
	updateSessionTestConfig(sub.sess, func(cfg *testConfig) {
		cfg.subagentBeforeSettlement = captureStableCompletionSnapshot(snapshots)
	})
	armStableSupervisionAttention(t, sub, "attention:goal", "inspect before continuation")
	waitForStableSupervisionRun(t, root, fixture.childID)

	snapshot := <-snapshots
	if snapshot.requirement != children.ReportRequired || !snapshot.terminalSeen {
		t.Fatalf("attention continuation evidence = %#v, want report-required terminal", snapshot)
	}
	finished := latestDelegateControllerRunFinished(t, root.delegateController, fixture.delegateID)
	aggregate := delegateAggregateSnapshot(t, root.delegateController, fixture.delegateID)
	if finished.Disposition != delegatestore.DispositionReported || finished.DeliveryID == "" || aggregate.LatestPacket == nil || aggregate.LatestPacket.Kind != delegatestore.PacketReported {
		t.Fatalf("attention continuation finish = %#v aggregate=%#v, want reported delivery", finished, aggregate)
	}
	if got := supervisionRequestCount(fixture.adapter); got != 7 {
		t.Fatalf("provider requests = %d, want warm, attention, four continuation attempts, and recovery report", got)
	}
}

func TestDelegateResourceSupervision_AttentionNotificationRemainsNoAction(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	var root *Session
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response {
			root.subagents.get(fixture.childID).sess.enqueueJobNotification(delivery.JobNotification{
				Kind:   delivery.JobNotificationKindWatch,
				JobID:  "system-only",
				Status: delivery.JobNotificationEventWatch,
			})
			return quietYieldResponse("attention-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
		func(llm.Request) llm.Response {
			return quietYieldResponse("notification-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
	})
	root = restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	snapshots := make(chan delegateCompletionSnapshot, 1)
	updateSessionTestConfig(sub.sess, func(cfg *testConfig) {
		cfg.subagentBeforeSettlement = captureStableCompletionSnapshot(snapshots)
	})
	armStableSupervisionAttention(t, sub, "attention:notification", "inspect before notification")
	waitForStableSupervisionRun(t, root, fixture.childID)

	snapshot := <-snapshots
	if snapshot.requirement != children.AttentionOnly || snapshot.outcome != children.AttentionNoAction || snapshot.terminalSeen {
		t.Fatalf("system-only attention evidence = %#v, want attention no-action", snapshot)
	}
	finished := latestDelegateControllerRunFinished(t, root.delegateController, fixture.delegateID)
	if finished.Disposition != delegatestore.DispositionCompletedNoAction || finished.DeliveryID != "" {
		t.Fatalf("system-only attention finish = %#v, want private no-action", finished)
	}
	if got := supervisionRequestCount(fixture.adapter); got != 3 {
		t.Fatalf("provider requests = %d, want warm, attention, and notification only", got)
	}
}

func TestDelegateResourceSupervision_QuietShellAttentionCompletesNoActionWithoutSecondReport(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response {
			return quietYieldResponse("attention-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)

	shell := createDelegateShell(t, sub.sess.jobManager, "bare attention incident")
	finishDelegateShell(t, sub.sess.jobManager, shell.JobID)
	waitForStableSupervisionRun(t, root, fixture.childID)

	if got := supervisionRequestCount(fixture.adapter); got != 2 {
		t.Fatalf("provider requests = %d, want warm report plus one quiet shell-attention response", got)
	}
	stored := loadStableShellRecord(t, sub.sess.jobManager, shell.JobID)
	attentionID := job.ShellAttentionID(shell.JobID, stored.TerminalGen)
	// A quiet shell attention row is consumed in the store when a settled
	// request presents it, not by a resolution marker in the transcript.
	pendingShell, err := sub.sess.pendingDelegateAttentionIDs()
	if err != nil {
		t.Fatalf("read shell attention: %v", err)
	}
	if slices.Contains(pendingShell, attentionID) {
		t.Fatalf("shell attention %q is still queued, want consumed", attentionID)
	}

	finished := latestDelegateControllerRunFinished(t, root.delegateController, fixture.delegateID)
	aggregate := delegateAggregateSnapshot(t, root.delegateController, fixture.delegateID)
	if aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeCompleted ||
		finished.Disposition != delegatestore.DispositionCompletedNoAction || finished.Packet != nil || finished.DeliveryID != "" ||
		len(aggregate.PendingDeliveries) != 0 {
		t.Fatalf("private no-action completion = finished:%#v aggregate:%#v", finished, aggregate)
	}
	parentPending, err := attentionReader.Pending(transcriptPath(root.stateDir, root.ID()), root.ID())
	if err != nil {
		t.Fatalf("read parent attention: %v", err)
	}
	if len(parentPending) != 0 {
		t.Fatalf("parent pending attention = %#v, want no second result notification", parentPending)
	}
}

func TestDelegateResourceSupervision_ExplicitAttentionCommunicateRemainsReported(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("attention report") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	snapshots := make(chan delegateCompletionSnapshot, 1)
	updateSessionTestConfig(sub.sess, func(cfg *testConfig) {
		cfg.subagentBeforeSettlement = captureStableCompletionSnapshot(snapshots)
	})
	armStableSupervisionAttention(t, sub, "attention:reported", "report the completed work")
	waitForStableSupervisionRun(t, root, fixture.childID)
	snapshot := <-snapshots
	if !snapshot.terminalSeen || snapshot.outcome != children.NoOutcome {
		t.Fatalf("explicit attention evidence = %#v, want existing reported path", snapshot)
	}
	if got := supervisionRequestCount(fixture.adapter); got != 2 {
		t.Fatalf("provider requests = %d, want no recovery after explicit attention communicate", got)
	}
}

func TestDelegateResourceSupervision_UserRunWithoutCommunicateRemainsMissingTerminal(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	bare := func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("bare without communicate")}
	}
	for range 8 {
		fixture.adapter.appendSteps(bare)
	}
	root := restoreSupervisionRoot(t, fixture, nil)
	snapshots := make(chan delegateCompletionSnapshot, 1)
	root.cfg.testOnly.subagentBeforeSettlement = captureStableCompletionSnapshot(snapshots)
	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "inspect", 60_000)
	abortUnpersistedDelegateOutcome(t, outcome)
	snapshot := <-snapshots
	if snapshot.requirement != children.ReportRequired || snapshot.outcome != children.NoOutcome || snapshot.terminalSeen {
		t.Fatalf("user-run evidence = %#v, want report-required missing terminal", snapshot)
	}
	assertSingleRecoveryNudge(t, fixture.adapter)
}

func TestDelegateResourceSupervision_CompletionGateRecoversEveryCleanExit(t *testing.T) {
	notReportingYet := func(llm.Request) llm.Response { return llm.Response{Message: llm.Assistant("not reporting yet")} }
	t.Run("no-tool response cannot return cleanly without one bounded recovery nudge", func(t *testing.T) {
		fixture := newColdDelegateFixture(t, "")
		bare := func(llm.Request) llm.Response { return llm.Response{Message: llm.Assistant("bare response")} }
		fixture.adapter.setSteps([]func(llm.Request) llm.Response{bare, bare, bare, bare,
			func(llm.Request) llm.Response { return agenttest.FinalResponse("recovered") }})
		root := restoreSupervisionRoot(t, fixture, nil)
		outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "inspect", 60_000)
		abortUnpersistedDelegateOutcome(t, outcome)
		assertSingleRecoveryNudge(t, fixture.adapter)
	})

	t.Run("tool-bearing observer handoff cannot return cleanly without one bounded recovery nudge", func(t *testing.T) {
		fixture := newColdDelegateFixture(t, "")
		var root *Session
		fixture.adapter.setSteps([]func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				sub := root.subagents.get(fixture.childID)
				jm := sub.sess.jobManager
				receiver := root.ID()
				installWatchBelowValidation(t, jm, watch.Request{
					Target: watch.Caller,
					Events: []string{"error"},
					Send:   &watch.Send{To: receiver},
				})
				key := watchKey{VisibleSessionID: jm.sessionID, Target: watch.Caller, SendTo: receiver}
				cfg := jm.watches.Get(key)
				state := jobstore.WatchSendState{
					Key: jobstore.WatchSendKey{
						VisibleSessionID:        jm.sessionID,
						WatchTarget:             watch.Caller,
						ResolvedWatchedIdentity: watch.Caller,
						ResolvedSendTo:          receiver,
						WatchGeneration:         cfg.generation,
					},
					DeliveryID:               "delivery_observer_handoff",
					UpdateSeq:                1,
					Frame:                    "observer handoff frame",
					StableReceiver:           true,
					ReceiverSessionID:        receiver,
					SourceDelegateID:         fixture.delegateID,
					SourceDelegateGeneration: 1,
				}
				jm.recordWatchSendPending(state, watchSendDelivery{cfg: cfg, key: key, generation: cfg.generation, send: cfg.send})
				return agenttest.CommunicateResponse(false, "handoff")
			},
			func(llm.Request) llm.Response { return agenttest.FinalResponse("recovered") },
		})
		root = restoreSupervisionRoot(t, fixture, nil)
		outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "inspect", 60_000)
		abortUnpersistedDelegateOutcome(t, outcome)
		assertSingleRecoveryNudge(t, fixture.adapter)
	})

	t.Run("a reportless notification cannot return cleanly without one bounded recovery nudge", func(t *testing.T) {
		fixture := newColdDelegateFixture(t, "")
		var root *Session
		nudgeUpdate := make(chan bool, 1)
		fixture.adapter.setSteps([]func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				sub := root.subagents.get(fixture.childID)
				updateSessionTestConfig(sub.sess, func(cfg *testConfig) {
					cfg.subagentNudgeSelected = func(updated bool) { nudgeUpdate <- updated }
				})
				sub.sess.enqueueJobNotification(delivery.JobNotification{Kind: delivery.JobNotificationKindWatch, JobID: "watch-test", Status: delivery.JobNotificationEventWatch})
				return agenttest.CommunicateResponse(false, "work before notification")
			},
			func(llm.Request) llm.Response {
				return quietYieldResponse("dead-wait", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
			},
			notReportingYet, notReportingYet, notReportingYet, notReportingYet,
			func(llm.Request) llm.Response { return agenttest.FinalResponse("recovered") },
		})
		root = restoreSupervisionRoot(t, fixture, nil)
		outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "inspect", 60_000)
		abortUnpersistedDelegateOutcome(t, outcome)
		assertSingleRecoveryNudge(t, fixture.adapter)
		select {
		case updated := <-nudgeUpdate:
			if !updated {
				t.Fatal("the reminder ignored the non-terminal update across the notification turn")
			}
		default:
			t.Fatal("the recovery nudge selected no reminder")
		}
	})

	t.Run("goal-controlled cap cannot return cleanly without one bounded recovery nudge", func(t *testing.T) {
		fixture := newColdDelegateFixtureConfigured(t, "", func(descriptor *delegatestore.Descriptor) {
			descriptor.Config.MaxToolRoundsPerInput = goal.GoalTurnMaxRounds
		})
		enteredFinalBare := make(chan struct{})
		releaseFinalBare := make(chan struct{})
		bare := func(llm.Request) llm.Response {
			return llm.Response{Message: llm.Assistant("bare before continuation")}
		}
		fixture.adapter.setSteps([]func(llm.Request) llm.Response{
			bare, bare, bare,
			func(llm.Request) llm.Response {
				close(enteredFinalBare)
				<-releaseFinalBare
				return bare(llm.Request{})
			},
		})
		for range goal.GoalTurnMaxRounds {
			fixture.adapter.appendSteps(func(llm.Request) llm.Response {
				return agenttest.CommunicateResponse(false, "goal partial")
			})
		}
		fixture.adapter.appendSteps(func(llm.Request) llm.Response { return agenttest.FinalResponse("recovered") })
		root := restoreSupervisionRoot(t, fixture, nil)
		snapshots := make(chan delegateCompletionSnapshot, 1)
		root.cfg.testOnly.subagentBeforeSettlement = captureStableCompletionSnapshot(snapshots)
		started := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "continue goal", 0)
		if started.result.Err != nil {
			t.Fatalf("start goal-cap run: %v", started.result.Err)
		}
		<-enteredFinalBare
		steered := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "continue through goal-controlled cap", 0)
		if steered.result.Err != nil || steered.result.Action != "steered" {
			t.Fatalf("steer goal-cap run = %#v", steered.result)
		}
		close(releaseFinalBare)
		waitForStableSupervisionRun(t, root, fixture.childID)
		if snapshot := <-snapshots; !snapshot.terminalSeen {
			t.Fatalf("goal-cap recovery evidence = %#v, want terminal after bounded nudge", snapshot)
		}
		assertSingleRecoveryNudge(t, fixture.adapter)
	})

	t.Run("blocked hook continuation cannot return cleanly without one bounded recovery nudge", func(t *testing.T) {
		fixture := newColdDelegateFixture(t, "")
		bare := func(llm.Request) llm.Response {
			return llm.Response{Message: llm.Assistant("hook continuation without report")}
		}
		fixture.adapter.setSteps([]func(llm.Request) llm.Response{
			func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
			func(llm.Request) llm.Response {
				return quietYieldResponse("attention-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
			},
			bare, bare, bare, bare,
			func(llm.Request) llm.Response { return agenttest.FinalResponse("recovered after hook") },
		})
		root := restoreSupervisionRoot(t, fixture, nil)
		sub := warmStableSupervisionDelegate(t, root, fixture)
		sub.sess.hookRunner = stableSupervisionStopHook(`{"decision":"block","reason":"address hook feedback"}`)
		armStableSupervisionAttention(t, sub, "attention:blocked-hook", "run blocked hook")
		waitForStableSupervisionRun(t, root, fixture.childID)
		assertSingleRecoveryNudge(t, fixture.adapter)
	})

	t.Run("unblocked hook model context cannot return cleanly without one bounded recovery nudge", func(t *testing.T) {
		fixture := newColdDelegateFixture(t, "")
		fixture.adapter.setSteps([]func(llm.Request) llm.Response{
			func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
			func(llm.Request) llm.Response {
				return quietYieldResponse("attention-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
			},
			func(llm.Request) llm.Response { return agenttest.FinalResponse("recovered after context") },
		})
		root := restoreSupervisionRoot(t, fixture, nil)
		sub := warmStableSupervisionDelegate(t, root, fixture)
		sub.sess.hookRunner = stableSupervisionStopHook(`{"hookSpecificOutput":{"additionalContext":"hook model context"}}`)
		armStableSupervisionAttention(t, sub, "attention:hook-context", "run context hook")
		waitForStableSupervisionRun(t, root, fixture.childID)
		assertSingleRecoveryNudge(t, fixture.adapter)
		requests := fixture.adapter.Requests()
		if !requestMessagesContainText(requests[len(requests)-1].Messages, "hook model context") {
			t.Fatalf("recovery request omitted unblocked hook context: %#v", requests[len(requests)-1].Messages)
		}
	})

	t.Run("post-drain owner steering cannot return cleanly without one bounded recovery nudge", func(t *testing.T) {
		fixture := newColdDelegateFixture(t, "")
		var root *Session
		fixture.adapter.setSteps([]func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				sub := root.subagents.get(fixture.childID)
				sub.sess.enqueueJobNotification(delivery.JobNotification{Kind: delivery.JobNotificationKindWatch, JobID: "post-drain", Status: delivery.JobNotificationEventWatch})
				return agenttest.CommunicateResponse(false, "handoff")
			},
			func(llm.Request) llm.Response {
				return quietYieldResponse("dead-wait", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
			},
			notReportingYet, notReportingYet, notReportingYet, notReportingYet,
			func(llm.Request) llm.Response { return agenttest.FinalResponse("recovered") },
			func(llm.Request) llm.Response { return agenttest.FinalResponse("steering handled") },
		})
		root = restoreSupervisionRoot(t, fixture, nil)
		steered := false
		root.cfg.testOnly.subagentBeforeSettlement = func(sub *subagent) {
			if steered {
				return
			}
			steered = true
			plans, err := root.delegateController.Steer(context.Background(), rootDelegateActor(root.delegateRootSessionID), fixture.delegateID, "post-drain steering")
			if err != nil {
				t.Errorf("post-drain Steer: %v", err)
				return
			}
			if err := sub.sess.executeDelegateMutationPlans(plans); err != nil {
				t.Errorf("execute post-drain steering: %v", err)
			}
		}
		outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "inspect", 60_000)
		abortUnpersistedDelegateOutcome(t, outcome)
		assertSingleRecoveryNudge(t, fixture.adapter)
		requests := fixture.adapter.Requests()
		if !requestMessagesContainText(requests[len(requests)-1].Messages, "post-drain steering") {
			t.Fatalf("post-drain continuation omitted owner steering: %#v", requests[len(requests)-1].Messages)
		}
	})
}

// Unlike the before-announcement control, this holds generation 1 after its
// inline result has reached the waiter. The caller acknowledges that exact
// result before arming attention, while only the controller finalizing claim
// still fences generation 2. A passing run is a control, not a reproduction of
// the intermittent original blocked/context hook failures.
func TestDelegateResourceSupervision_PostAcknowledgementAttentionBeforeRelease(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, attentionID, hookOutput string
		bareContinuations             int
		wantRequests                  int
	}{
		{"blocked_hook", "attention:postack-blocked-hook", `{"decision":"block","reason":"address hook feedback"}`, 4, 7},
		{"unblocked_hook_context", "attention:postack-hook-context", `{"hookSpecificOutput":{"additionalContext":"hook model context"}}`, 0, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newColdDelegateFixture(t, "")
			fixture.adapter.setSteps([]func(llm.Request) llm.Response{
				func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
				func(llm.Request) llm.Response {
					return quietYieldResponse("attention-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
				},
			})
			for range tc.bareContinuations {
				fixture.adapter.appendSteps(func(llm.Request) llm.Response {
					return llm.Response{Message: llm.Assistant("hook continuation without report")}
				})
			}
			fixture.adapter.appendSteps(func(llm.Request) llm.Response { return agenttest.FinalResponse("recovered after hook") })
			root := restoreSupervisionRoot(t, fixture, nil)
			entered := make(chan delegateLease, 1)
			release := make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			// Registered after root.Close, so every failure releases the barrier
			// before cleanup tries to join the real runner.
			t.Cleanup(unblock)
			defer unblock()
			root.cfg.testOnly.subagentBeforeGenerationReleased = func(_ *subagent, lease delegateLease) {
				if lease.generation == 1 {
					entered <- lease
					<-release
				}
			}
			sub := warmStableSupervisionDelegate(t, root, fixture)
			var warmLease delegateLease
			select {
			case warmLease = <-entered:
			case <-time.After(30 * time.Second):
				t.Fatal("warm announcement never reached the pre-release barrier")
			}
			if warmLease != (delegateLease{delegateID: fixture.delegateID, generation: 1}) {
				t.Fatalf("warm barrier lease = %#v, want exact generation 1", warmLease)
			}
			warmFinish := latestDelegateControllerRunFinished(t, root.delegateController, fixture.delegateID)
			events, err := root.delegateController.store.Load()
			if err != nil {
				t.Fatalf("load warm acknowledgement: %v", err)
			}
			acknowledged := false
			for _, event := range events {
				if event.DelegateID == fixture.delegateID && event.DeliveryAcknowledged != nil && event.DeliveryAcknowledged.DeliveryID == warmFinish.DeliveryID {
					acknowledged = true
				}
			}
			if warmFinish.Generation != warmLease.generation || warmFinish.DeliveryID == "" || !acknowledged {
				t.Fatalf("warm exact delivery not durably acknowledged before attention: finish=%#v acknowledged=%t", warmFinish, acknowledged)
			}
			c := root.delegateController
			assertWarmFence := func() {
				t.Helper()
				c.mu.Lock()
				aggregate, live := c.durable[fixture.delegateID], c.live[fixture.delegateID]
				retained := live != nil && live.finalizing.Matches(warmLease, sub.sess)
				closedRun := aggregate != nil && aggregate.Generation == warmLease.generation && !aggregate.CurrentRunOpen && len(aggregate.PendingDeliveries) == 0
				c.mu.Unlock()
				sub.mu.Lock()
				childIdle := !sub.running && !sub.driving && !sub.finalizing
				warmDoneOpen := sub.done != nil && !supervision.ChannelClosed(sub.done)
				sub.mu.Unlock()
				if !retained || !closedRun || !childIdle || !warmDoneOpen {
					t.Fatalf("post-ack fence = retained:%t closedRun:%t childIdle:%t warmDoneOpen:%t", retained, closedRun, childIdle, warmDoneOpen)
				}
			}
			assertWarmFence()
			sub.sess.hookRunner = stableSupervisionStopHook(tc.hookOutput)
			armStableSupervisionAttention(t, sub, tc.attentionID, "postack-attention-sentinel")
			if !root.driveDelegateAttention(sub) {
				t.Fatal("real post-ack drive did not handle pending attention")
			}
			assertWarmFence()
			// The store row is the authority: the accepted trigger waits
			// unheld in the queue while the warm generation holds the run open.
			rows := pendingAttentionRowsForTest(t, c, fixture.delegateID)
			if len(rows) != 1 || rows[0].AttentionID != tc.attentionID || rows[0].HeldThrough != 0 {
				t.Fatalf("held generation attention rows = %#v, want the unheld trigger", rows)
			}
			unblock()
			waitForStableSupervisionRun(t, root, fixture.childID)
			assertSingleRecoveryNudge(t, fixture.adapter)
			finished := latestDelegateControllerRunFinished(t, c, fixture.delegateID)
			if finished.Generation != 2 || finished.Disposition != delegatestore.DispositionReported || finished.DeliveryID == "" {
				t.Fatalf("post-ack attention finish = %#v, want reported generation 2", finished)
			}
			rows = pendingAttentionRowsForTest(t, c, fixture.delegateID)
			if len(rows) != 0 {
				t.Fatalf("post-ack pending attention = %#v, want the presented trigger consumed", rows)
			}
			requests := fixture.adapter.Requests()
			if len(requests) != tc.wantRequests || !requestMessagesContainText(requests[1].Messages, "postack-attention-sentinel") {
				t.Fatalf("post-ack provider requests = %#v, want %d including exact attention payload", requests, tc.wantRequests)
			}
			if tc.name == "unblocked_hook_context" && !requestMessagesContainText(requests[len(requests)-1].Messages, "hook model context") {
				t.Fatalf("recovery request omitted unblocked hook context: %#v", requests[len(requests)-1].Messages)
			}
		})
	}
}

func TestDelegateResourceSupervision_AutoNudgeOccursOnceForEligibleBuiltin(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.EmptyResponse() },
		func(llm.Request) llm.Response { return agenttest.EmptyResponse() },
		func(llm.Request) llm.Response { return agenttest.EmptyResponse() },
		func(llm.Request) llm.Response { return agenttest.EmptyResponse() },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("recovered after the one nudge") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "inspect", 60_000)
	abortUnpersistedDelegateOutcome(t, outcome)
	if outcome.result.Err != nil || outcome.result.Status != jobstore.StatusCompleted || !strings.Contains(outcome.result.Output, "recovered after the one nudge") {
		t.Fatalf("nudged stable delegate = %#v", outcome.result)
	}
	if got := supervisionRequestCount(fixture.adapter); got != 5 {
		t.Fatalf("provider requests = %d, want four empty attempts plus one nudge", got)
	}
}

func TestDelegateResourceSupervision_AutoNudgeSuppressedByCancellationAndExhaustion(t *testing.T) {
	// The stop is recorded during the last empty attempt and the run's context
	// is still live, so the run ends owing a report with an error that would
	// otherwise earn a nudge.
	t.Run("cancellation", func(t *testing.T) {
		fixture := newColdDelegateFixture(t, "")
		var root *Session
		fixture.adapter.setSteps([]func(llm.Request) llm.Response{
			func(llm.Request) llm.Response { return agenttest.EmptyResponse() },
			func(llm.Request) llm.Response { return agenttest.EmptyResponse() },
			func(llm.Request) llm.Response { return agenttest.EmptyResponse() },
			func(llm.Request) llm.Response {
				sub := root.subagents.get(fixture.childID)
				sub.mu.Lock()
				sub.cancelRequested = true
				sub.mu.Unlock()
				return agenttest.EmptyResponse()
			},
			func(llm.Request) llm.Response { return agenttest.FinalResponse("nudged after the stop") },
		})
		root = restoreSupervisionRoot(t, fixture, nil)
		started := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "start", 0)
		if started.result.Err != nil {
			t.Fatalf("start stable delegate: %v", started.result.Err)
		}
		waitForStableSupervisionRun(t, root, fixture.childID)
		if got := supervisionRequestCount(fixture.adapter); got != 4 {
			t.Fatalf("cancelled provider requests = %d, want the four empty attempts and no nudge", got)
		}
	})

	t.Run("exhaustion", func(t *testing.T) {
		fixture := newColdDelegateFixtureConfigured(t, "", func(descriptor *delegatestore.Descriptor) {
			descriptor.Config.MaxToolRoundsPerInput = 1
		})
		fixture.adapter.setSteps([]func(llm.Request) llm.Response{
			func(llm.Request) llm.Response { return agenttest.CommunicateResponse(false, "continue") },
		})
		root := restoreSupervisionRoot(t, fixture, nil)
		outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "exhaust", 60_000)
		abortUnpersistedDelegateOutcome(t, outcome)
		if outcome.result.Err != nil || outcome.result.Status != jobstore.StatusExhausted {
			t.Fatalf("exhausted stable delegate = %#v", outcome.result)
		}
		if got := supervisionRequestCount(fixture.adapter); got != 1 {
			t.Fatalf("exhausted provider requests = %d, want no nudge", got)
		}
	})
}

func TestDelegateResourceSupervision_FatalFailureBeatsPendingSteer(t *testing.T) {
	fatalErr := llm.ErrorFromHTTPStatus("openai", 403, "fatal turn", nil, nil)
	entered := make(chan struct{})
	release := make(chan struct{})
	adapter := newFakeErrAdapter("openai", []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			close(entered)
			<-release
			return llm.Response{}, fatalErr
		},
		func(llm.Request) (llm.Response, error) {
			return agenttest.FinalResponse("unexpected continuation after fatal failure"), nil
		},
	})
	fixture := newColdDelegateFixture(t, "")
	client := llm.NewClient()
	client.Register(adapter)
	fixture.client = client
	root := restoreSupervisionRoot(t, fixture, nil)
	started := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "start", 0)
	if started.result.Err != nil {
		t.Fatalf("start stable delegate: %v", started.result.Err)
	}
	<-entered
	child := root.subagents.get(fixture.childID)
	if child == nil || child.sess == nil {
		t.Fatalf("stable child %q was not tracked", fixture.childID)
	}
	phaseBeforeFinish := make(chan delegatestore.Phase, 1)
	updateSessionTestConfig(child.sess, func(cfg *testConfig) {
		cfg.subagentAfterFinalStatePublish = func(got *subagent) {
			got.sess.delegateController.mu.Lock()
			aggregate := got.sess.delegateController.durable[fixture.delegateID]
			phase := aggregate.Phase
			got.sess.delegateController.mu.Unlock()
			phaseBeforeFinish <- phase
		}
	})
	steered := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "accepted before fatal failure", 0)
	if steered.result.Err != nil || steered.result.Action != "steered" {
		t.Fatalf("steer stable delegate = %#v", steered.result)
	}
	close(release)
	waitForStableSupervisionRun(t, root, fixture.childID)
	if got := len(adapter.Requests()); got != 1 {
		t.Fatalf("provider requests after fatal failure = %d, want no steering continuation", got)
	}
	if got := <-phaseBeforeFinish; got != delegatestore.PhaseRunning {
		t.Fatalf("fatal generation phase before atomic finish = %s, want running without a prepared-only state", got)
	}
	assertStableSupervisionOutcome(t, root, fixture.delegateID, delegatestore.OutcomeFailed)
}

func TestDelegateResourceSupervision_ExhaustionBeatsPendingSteer(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	fixture := newColdDelegateFixtureConfigured(t, "", func(descriptor *delegatestore.Descriptor) {
		descriptor.Config.MaxToolRoundsPerInput = 1
	})
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			close(entered)
			<-release
			return agenttest.CommunicateResponse(false, "exhaust this activation")
		},
		func(llm.Request) llm.Response {
			return agenttest.FinalResponse("unexpected continuation after exhaustion")
		},
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	started := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "start", 0)
	if started.result.Err != nil {
		t.Fatalf("start stable delegate: %v", started.result.Err)
	}
	<-entered
	steered := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "accepted before exhaustion", 0)
	if steered.result.Err != nil || steered.result.Action != "steered" {
		t.Fatalf("steer stable delegate = %#v", steered.result)
	}
	close(release)
	waitForStableSupervisionRun(t, root, fixture.childID)
	if got := supervisionRequestCount(fixture.adapter); got != 1 {
		t.Fatalf("provider requests after exhaustion = %d, want no steering continuation", got)
	}
	assertStableSupervisionOutcome(t, root, fixture.delegateID, delegatestore.OutcomeExhausted)
}

func TestDelegateResourceSupervision_CancellationBeatsPendingSteer(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	continued := make(chan struct{})
	var continuedOnce sync.Once
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{func(llm.Request) llm.Response {
		close(entered)
		<-release
		return agenttest.FinalResponse("cancelled result")
	}})
	root := restoreSupervisionRoot(t, fixture, nil)
	root.cfg.testOnly.subagentRunIteration = func(_ *subagent, iteration int) {
		if iteration > 1 {
			continuedOnce.Do(func() { close(continued) })
		}
	}
	started := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "start", 0)
	if started.result.Err != nil {
		t.Fatalf("start stable delegate: %v", started.result.Err)
	}
	<-entered
	steered := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "accepted before cancellation", 0)
	if steered.result.Err != nil || steered.result.Action != "steered" {
		t.Fatalf("steer stable delegate = %#v", steered.result)
	}
	sub := root.subagents.get(fixture.childID)
	if sub == nil {
		t.Fatal("stable child was not tracked")
	}
	sub.mu.Lock()
	sub.cancelRequested = true
	cancel := sub.cancel
	done := sub.done
	sub.mu.Unlock()
	if cancel == nil || done == nil {
		t.Fatal("stable child has no cancellable generation")
	}
	cancel()
	close(release)
	select {
	case <-done:
	case <-continued:
		root.delegateController.mu.Lock()
		root.delegateController.live[fixture.delegateID].pendingSteers = nil
		root.delegateController.mu.Unlock()
		<-done
		t.Fatal("cancelled generation entered a steering continuation")
	}
	if got := supervisionRequestCount(fixture.adapter); got != 1 {
		t.Fatalf("provider requests after cancellation = %d, want no steering continuation", got)
	}
	assertStableSupervisionOutcome(t, root, fixture.delegateID, delegatestore.OutcomeCancelled)
}

func assertStableSupervisionOutcome(t *testing.T, root *Session, delegateID string, want delegatestore.OutcomeStatus) {
	t.Helper()
	root.delegateController.mu.Lock()
	aggregate := root.delegateController.durable[delegateID]
	root.delegateController.mu.Unlock()
	if aggregate == nil || aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != want {
		t.Fatalf("stable delegate outcome = %#v, want %s", aggregate, want)
	}
}

func TestDelegateResourceSupervision_PendingSteerPrecedesAutoNudge(t *testing.T) {
	enteredFinalEmpty := make(chan struct{})
	releaseFinalEmpty := make(chan struct{})
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.EmptyResponse() },
		func(llm.Request) llm.Response { return agenttest.EmptyResponse() },
		func(llm.Request) llm.Response { return agenttest.EmptyResponse() },
		func(llm.Request) llm.Response {
			close(enteredFinalEmpty)
			<-releaseFinalEmpty
			return agenttest.EmptyResponse()
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("continued after steering") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	started := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "start", 0)
	if started.result.Err != nil {
		t.Fatalf("start stable delegate: %v", started.result.Err)
	}
	<-enteredFinalEmpty
	steered := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "priority steering", 0)
	if steered.result.Err != nil || steered.result.Action != "steered" {
		t.Fatalf("steer stable delegate = %#v", steered.result)
	}
	close(releaseFinalEmpty)
	waitForStableSupervisionRun(t, root, fixture.childID)
	requests := fixture.adapter.Requests()
	if len(requests) != 5 {
		t.Fatalf("provider requests = %d, want four empty attempts plus steering continuation", len(requests))
	}
	if requestMessagesContainText(requests[4].Messages, communicateNudge("communicate")) {
		t.Fatalf("pending steer was delayed behind auto-nudge: %#v", requests[4].Messages)
	}
	if !requestMessagesContainText(requests[4].Messages, "priority steering") {
		t.Fatalf("steering continuation omitted accepted steer: %#v", requests[4].Messages)
	}
}

func TestDelegateResourceSupervision_LateOrdinarySteerPreservesOwnedWorkForContinuation(t *testing.T) {
	enteredInitialRequest := make(chan struct{})
	releaseInitialRequest := make(chan struct{})
	ownedWorkStopped := make(chan struct{}, 1)
	stoppedBeforeContinuation := make(chan bool, 1)
	releaseContinuation := make(chan struct{})
	lateSteer := make(chan sendMessageResult, 1)
	var child *subagent
	var ownedShell *job.Run
	bare := func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("bare text without communicate")}
	}
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			close(enteredInitialRequest)
			<-releaseInitialRequest
			return bare(llm.Request{})
		},
		bare,
		bare,
		bare,
		bare,
		bare,
		bare,
		bare,
		func(llm.Request) llm.Response {
			select {
			case <-ownedWorkStopped:
				stoppedBeforeContinuation <- true
			default:
				stoppedBeforeContinuation <- false
			}
			<-releaseContinuation
			return agenttest.FinalResponse("continued after late nudge steering")
		},
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	started := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "start", 0)
	if started.result.Err != nil {
		t.Fatalf("start stable delegate: %v", started.result.Err)
	}
	<-enteredInitialRequest
	child = root.subagents.get(fixture.childID)
	if child == nil || child.sess == nil || child.sess.jobManager == nil {
		t.Fatalf("stable child %q has no managed-work runtime", fixture.childID)
	}
	ownedShell = job.NewRun(&jobstore.JobRecord{
		JobID:          "job_late_nudge_owned_shell",
		Type:           jobstore.JobShell,
		Status:         jobstore.StatusRunning,
		OwnerSessionID: child.sess.ID(),
	}, nil, nil)
	ownedShell.Signal = func() {
		ownedWorkStopped <- struct{}{}
		ownedShell.CloseDone()
	}
	ownedShell.DurableStarted = true
	child.sess.jobManager.mu.Lock()
	child.sess.jobManager.runs.Put(ownedShell)
	child.sess.jobManager.mu.Unlock()
	t.Cleanup(func() {
		child.sess.jobManager.mu.Lock()
		child.sess.jobManager.runs.Remove(ownedShell.Rec.JobID)
		child.sess.jobManager.mu.Unlock()
		ownedShell.CloseDone()
	})
	var steerOnce sync.Once
	updateSessionTestConfig(child.sess, func(cfg *testConfig) {
		cfg.subagentBeforeSettlement = func(*subagent) {
			steerOnce.Do(func() {
				lateSteer <- (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "late steering at ordinary settlement", 0).result
			})
		}
	})
	close(releaseInitialRequest)
	child.mu.Lock()
	done := child.done
	child.mu.Unlock()
	if steered := <-lateSteer; steered.Err != nil || steered.Action != "steered" {
		t.Fatalf("late ordinary steer = %#v", steered)
	}
	var stopped bool
	select {
	case stopped = <-stoppedBeforeContinuation:
		child.sess.jobManager.mu.Lock()
		child.sess.jobManager.runs.Remove(ownedShell.Rec.JobID)
		child.sess.jobManager.mu.Unlock()
		ownedShell.CloseDone()
		close(releaseContinuation)
		<-done
	case <-done:
		close(releaseContinuation)
		t.Fatal("ordinary missing-terminal path settled without honoring late steering")
	}
	if stopped {
		t.Fatal("ordinary missing-terminal path stopped owned work before honoring late steering")
	}
	requests := fixture.adapter.Requests()
	if len(requests) != 9 || !requestMessagesContainText(requests[8].Messages, "late steering at ordinary settlement") {
		t.Fatalf("late nudge continuation requests = %d, final history %#v", len(requests), requests[len(requests)-1].Messages)
	}
}

func TestDelegateResourceSupervision_LateCancellationBeatsSettlementSteer(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	continued := make(chan struct{})
	lateCancel := make(chan sendMessageResult, 1)
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			close(entered)
			<-release
			return agenttest.FinalResponse("result before late cancellation")
		},
		func(llm.Request) llm.Response {
			return agenttest.FinalResponse("unexpected continuation after late cancellation")
		},
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	started := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "start", 0)
	if started.result.Err != nil {
		t.Fatalf("start stable delegate: %v", started.result.Err)
	}
	<-entered
	child := root.subagents.get(fixture.childID)
	if child == nil || child.sess == nil {
		t.Fatalf("stable child %q was not tracked", fixture.childID)
	}
	var cancelOnce sync.Once
	updateSessionTestConfig(child.sess, func(cfg *testConfig) {
		cfg.subagentRunIteration = func(_ *subagent, iteration int) {
			if iteration > 1 {
				select {
				case <-continued:
				default:
					close(continued)
				}
			}
		}
		cfg.subagentBeforeSettlement = func(got *subagent) {
			cancelOnce.Do(func() {
				lateCancel <- (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "steer admitted at cancellation boundary", 0).result
				got.mu.Lock()
				got.cancelRequested = true
				cancel := got.cancel
				got.mu.Unlock()
				if cancel != nil {
					cancel()
				}
			})
		}
	})
	close(release)
	waitForStableSupervisionRun(t, root, fixture.childID)
	if steered := <-lateCancel; steered.Err != nil || steered.Action != "steered" {
		t.Fatalf("late cancellation steer = %#v", steered)
	}
	select {
	case <-continued:
		t.Fatal("cancellation admitted at the settlement boundary entered a steering continuation")
	default:
	}
	assertStableSupervisionOutcome(t, root, fixture.delegateID, delegatestore.OutcomeCancelled)
}
