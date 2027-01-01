package agent

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// enqueueLeftoverNotification puts an in-memory notification for jobID on the
// session's own rail, mirroring what a job that finalized during the final
// round leaves behind when the model ends the turn anyway.
func enqueueLeftoverNotification(t *testing.T, sess *Session, jobID string) {
	t.Helper()
	rec, err := sess.jobManager.loadStoredJob(jobID)
	if err != nil {
		t.Fatalf("load job store: %v", err)
	}
	if rec == nil {
		t.Fatalf("job %s not in store", jobID)
	}
	sess.enqueueJobNotification(delivery.FromRecord(rec))
}

// seedWatchSendResidue leaves the job manager in the wedged-settlement state
// the #329 hang trials showed around delegate-lane (dlg_*) watches: a stable
// watch settlement claim that nothing in this process will ever finish. It
// keeps hasPendingWatchSends true, which counts as BOTH outstanding work
// (treeHasOutstandingWork) and a live/deliverable component
// (subtreeHasLiveComponent) — so the drain neither quiesces nor ever reaches
// the stall watchdog's verdict.
func seedWatchSendResidue(t *testing.T, sess *Session) {
	t.Helper()
	jm := sess.jobManager
	// A claimed batch whose retry was settled in memory leaves the claim
	// alone: the drain's retry pass then stands down without settling it.
	residue := watch.Settlement[*watchConfig]{Config: &watchConfig{}, State: jobstore.WatchSendState{DeliveryID: "wd_drain_residue"}}
	jm.mu.Lock()
	jm.watchSends.RememberRetry(residue)
	if _, owned := jm.watchSends.ClaimRetries(); !owned {
		jm.mu.Unlock()
		t.Fatal("setup: the residue settlement claim must be taken")
	}
	jm.mu.Unlock()
	jm.forgetStableWatchSettlementRetry(residue.State)

	outstanding, err := sess.treeHasOutstandingWork()
	if err != nil || !outstanding {
		t.Fatalf("precondition: residue must count as outstanding work, got %v err=%v", outstanding, err)
	}
	live, err := sess.subtreeHasLiveComponent()
	if err != nil || !live {
		t.Fatalf("precondition: residue must suppress the stall watchdog, got live=%v err=%v", live, err)
	}
	stalled, err := sess.drainSubtreeIsStalled()
	if err != nil || stalled {
		t.Fatalf("precondition: residue must NOT read as a genuine stall, got stalled=%v err=%v", stalled, err)
	}
}

// TestTerminalDrainExitsDespiteWatchSendResidue is the #329 dead-hang
// regression (train-fasttext, count-dataset-tokens, filter-js-from-html): the
// model ended the process-ending turn, no live work remains anywhere, but
// watch-send residue keeps the drain outstanding AND keeps the stall watchdog
// suppressed — a livelock that previously held the process open until the
// harness killed it. Once the terminal communicate is accepted, residue with
// no live work behind it must be abandoned so the process can exit.
func TestTerminalDrainExitsDespiteWatchSendResidue(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("all done") })
	sess := newSession(t, withAdapter(adapter), withConfig(SessionConfig{
		TurnEndsProcess: true,
	}))

	ctx, cancel := context.WithTimeout(context.Background(), testwait.Budget(t))
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "do the task", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	seedWatchSendResidue(t, sess)

	drained, err := sess.DrainJobTree(ctx)
	if err != nil {
		t.Fatalf("DrainJobTree must exit cleanly past terminal residue, got: %v", err)
	}
	if drained != "" {
		t.Fatalf("drain result = %q, want empty (no drain turn ran)", drained)
	}
	if ctx.Err() != nil {
		t.Fatal("drain only returned because the context expired: this is the #329 hang")
	}
	if got := len(adapter.Requests()); got != 1 {
		t.Fatalf("provider calls = %d, want 1", got)
	}
}

// TestTerminalDrainKeepsFinalizingDelegateLive pins the finalize window the
// #3531 drain flakes fall through. A delegate's run clears its own
// running/finalizing flags (subagents.go, before announceFinishedGeneration)
// while the controller still holds the generation finalizing until its tail
// has announced the result. In that window the child is live work — its
// completion is about to be delivered — so the terminal-residue verdict must
// not read it as undeliverable residue and let the drain exit before the
// result is announced. holdDelegateTail pins exactly that window with no
// timing; the old inline predicate (running||finalizing||driving) reported the
// child dead and the drain abandoned the still-owed completion, printing the
// pre-drain "waiting" turn instead of the delegate's result.
func TestTerminalDrainKeepsFinalizingDelegateLive(t *testing.T) {
	held := holdDelegateTail(t, holdBeforeAnnouncement)
	held.s.acceptTerminalCommunicate()

	live, err := held.s.subtreeHasLiveTerminalDrainWork()
	if err != nil {
		t.Fatalf("subtreeHasLiveTerminalDrainWork: %v", err)
	}
	if !live {
		t.Fatal("a delegate whose run ended but whose generation is still finalizing must keep the terminal drain live: its result has not been announced yet, so reading it as residue abandons the completion and exits before it is drained (issue #3531)")
	}
}

// A drain waits out a delegate whose finished generation hasn't announced
// its result yet: the child has stopped finalizing locally, but its result
// still has to reach the parent, so the tree is not quiet.
func TestDrainCountsADelegateWhoseResultIsUnannouncedAsOutstanding(t *testing.T) {
	t.Parallel()
	held := holdDelegateTail(t, holdBeforeAnnouncement)
	defer held.release()
	outstanding, err := held.s.treeHasOutstandingWork()
	if err != nil {
		t.Fatalf("treeHasOutstandingWork: %v", err)
	}
	if !outstanding {
		t.Fatal("the tree read quiet while a finished generation's result was still unannounced")
	}
}

// TestPostTerminalNotificationTurnEmptyResponseFinishesIdle is the other half
// of the #329 sanitize-git-repo regression. A notification turn that
// legitimately runs after the terminal communicate (a live job finished during
// the drain) can meet a model that has nothing left to say — an empty
// response. The empty-response retry path must not inject "please continue"
// and resurrect a run the model already declared over: the turn finishes idle
// on the first empty response, with no retry provider call.
func TestPostTerminalNotificationTurnEmptyResponseFinishesIdle(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("the answer") }, func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant}}
	})
	sess := newSession(t, withAdapter(adapter), withConfig(SessionConfig{
		TurnEndsProcess: true,
	}))

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "do the task", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	// A fresh completion arriving AFTER the terminal communicate (live-work
	// shape): durable pending plus its queued notification.
	seedOwnedDurablePending(t, sess.jobManager, "job-late", jobstore.JobShell)
	enqueueLeftoverNotification(t, sess, "job-late")

	out, err := sess.ProcessInputKind(ctx, "", nil, EntryNotification)
	if err != nil {
		t.Fatalf("notification turn: %v", err)
	}
	if out != "" {
		t.Fatalf("notification turn result = %q, want empty", out)
	}
	if got := len(adapter.Requests()); got != 2 {
		t.Fatalf("provider calls = %d, want 2: an empty post-terminal response must finish idle, not retry", got)
	}
}

// TestNormalDrainStillWaitsOnWatchSendResidue pins the #329 design boundary:
// WITHOUT a terminal communicate (the turn ended some other way), residue is
// treated exactly as before — the drain keeps waiting for the machinery to
// convert it, and only the caller's context bounds the wait. The discard rule
// is gated on the model having explicitly ended the process-ending turn.
func TestNormalDrainStillWaitsOnWatchSendResidue(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withConfig(SessionConfig{
		TurnEndsProcess: true,
	}))
	seedWatchSendResidue(t, sess)

	ctx, cancel := context.WithCancel(context.Background())
	recheck := make(chan time.Time)
	firstKick := make(chan struct{})
	secondKick := make(chan struct{})
	releaseKick := make(chan struct{})
	var kickCount atomic.Int32
	kick := func(context.Context) error {
		switch kickCount.Add(1) {
		case 1:
			close(firstKick)
		case 2:
			close(secondKick)
			<-releaseKick
		}
		return nil
	}
	type drainResult struct {
		out string
		err error
	}
	done := make(chan drainResult, 1)
	go func() {
		out, err := sess.drainJobTreeWith(ctx, recheck, kick, sess.ProcessInputKind)
		done <- drainResult{out: out, err: err}
	}()

	<-firstKick
	// An unbuffered recheck send completes only when waitDrainWake is actually
	// parked on the drain's production select. The second kick proves the drain
	// woke and began another pass without returning.
	recheck <- agenttest.ClockStart()
	<-secondKick
	select {
	case got := <-done:
		t.Fatalf("normal drain returned after a real park while residue remained: %+v", got)
	default:
	}

	// Release every test-owned waiter, then await deterministic cleanup.
	cancel()
	close(releaseKick)
	got := <-done
	if !errors.Is(got.err, context.Canceled) {
		t.Fatalf("drain error after cancellation = %v, want context canceled", got.err)
	}
	if got.out != "" {
		t.Fatalf("drain result after cancellation = %q, want empty", got.out)
	}
}

// finalizeShell releases a controlled shell and blocks until its finalization
// has closed the job's done channel, which armFinalizedJob does only after the
// owner notification is enqueued: on return the completion is queued and the
// job has left the running map. The channel is taken before the release, so a
// finalization that outruns the lookup cannot pass for one that has not
// started. It may run on the goroutine a scripted provider step is called
// from, so a miss is reported with t.Error and false, never t.Fatal.
func finalizeShell(t *testing.T, jm *jobManager, jobID string, release func()) bool {
	t.Helper()
	done, live := shellDoneChannel(jm, jobID)
	if !live {
		t.Errorf("job %s was not running before its release", jobID)
		return false
	}
	release()
	select {
	case <-done:
		return true
	case <-time.After(30 * time.Second):
		t.Errorf("job %s never finalized", jobID)
		return false
	}
}

// requireNeverConsumed fails if the durable ledger holds a consumed
// disposition for jobID. The folded record cannot show this on its own: a
// delivered mark wins over consumed in the fold, so only the raw events prove
// the completion was never written off.
func requireNeverConsumed(t *testing.T, jm *jobManager, jobID string) {
	t.Helper()
	evs, err := jm.store.LoadEvents()
	if err != nil {
		t.Fatalf("load job events: %v", err)
	}
	for _, ev := range evs {
		if ev.JobID == jobID && ev.Kind == jobstore.EventJobNotificationConsumed {
			t.Fatalf("job %s notification was recorded consumed: %+v", jobID, ev)
		}
	}
}

var notificationJobIDPattern = regexp.MustCompile(`job_id="([^"]+)"`)

// lastMessageText returns the text of the request's final message: for a
// notification turn, the injected reminder carrying the <job-notification>
// blocks delivered by that turn.
func lastMessageText(req llm.Request) string {
	return req.Messages[len(req.Messages)-1].Text()
}

// TestOneShotDrainDeliversCompletionThatLandsDuringTheFinalAnswer is the #865
// regression. The model's final-answer request is built while a background
// job is still running; the job finalizes before the reply arrives, so the
// answer was written without it. That completion must reach the model on one
// more notification turn, whose reply is the run's answer, and the ledger must
// show it delivered, never consumed.
func TestOneShotDrainDeliversCompletionThatLandsDuringTheFinalAnswer(t *testing.T) {
	t.Parallel()
	const firstAnswer = "first answer, written before the build finished"
	const finalAnswer = "FINAL-ANSWER: the build passed"
	var sess *Session
	var jobID string
	var releaseShell func()
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
		// The final-answer request is built; finish the job before the reply
		// so the completion lands inside the answer's generation window.
		finalizeShell(t, sess.jobManager, jobID, releaseShell)
		return agenttest.FinalResponse(firstAnswer)
	}, func(llm.Request) llm.Response { return agenttest.FinalResponse(finalAnswer) })
	sess = newSession(t, withAdapter(adapter), withConfig(SessionConfig{
		TurnEndsProcess: true,
	}))
	jobID, releaseShell = startControlledBackgroundShell(t, sess, "controlled build")

	ctx := tripwireCtx(t)
	res, err := sess.ProcessInput(ctx, "build it and report", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if res != firstAnswer {
		t.Fatalf("ProcessInput result = %q, want %q", res, firstAnswer)
	}
	drained, err := sess.DrainJobTree(ctx)
	if err != nil {
		t.Fatalf("DrainJobTree: %v", err)
	}
	if drained != finalAnswer {
		t.Fatalf("drain result = %q, want %q: the reply to the turn that delivered the completion is the run's answer", drained, finalAnswer)
	}
	reqs := adapter.Requests()
	if len(reqs) != 2 {
		t.Fatalf("model calls = %d, want exactly 2: the answer, then one notification turn", len(reqs))
	}
	if requestsContain(reqs[:1], "<job-notification") {
		t.Fatal("the final-answer request already carried the completion; the window was not opened")
	}
	if last := lastMessageText(reqs[1]); !strings.Contains(last, "<job-notification") || !strings.Contains(last, jobID) {
		t.Fatalf("the notification turn did not carry the completion: %q", last)
	}
	requireNotificationState(t, sess.jobManager, jobID, jobstore.NotifyDelivered)
	requireNeverConsumed(t, sess.jobManager, jobID)
	if warnings := collectStallWarnings(sess); len(warnings) != 0 {
		t.Fatalf("want no warnings, got %+v", warnings)
	}
}

// TestOneShotDrainKeepsDrainingWhenTheDeliveredCompletionStartsMoreWork: the
// notification turn that delivers the completion the final answer missed
// starts another background job instead of answering. The drain continues as
// for any notification turn and finishes with that job's outcome as the run's
// answer. The follow-up job runs under a held launcher and finishes while the
// third request's reply is generated: a completion that lands before that
// request is built rides it, which is a different scenario.
func TestOneShotDrainKeepsDrainingWhenTheDeliveredCompletionStartsMoreWork(t *testing.T) {
	t.Parallel()
	const firstAnswer = "first answer, written before the build finished"
	const finalAnswer = "FINAL-ANSWER: both jobs done"
	var sess *Session
	var firstJobID string
	var releaseShell func()
	env := newHeldJobEnvironment(t.TempDir())
	t.Cleanup(env.releaseJob)
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
		finalizeShell(t, sess.jobManager, firstJobID, releaseShell)
		return agenttest.FinalResponse(firstAnswer)
	}, func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(llm.ToolCallData{
			ID: "second-job", Name: "shell", Type: "function",
			Arguments: json.RawMessage(`{"command":"held follow-up job","mode":"background"}`),
		})
	}, func(llm.Request) llm.Response {
		// The request carrying the tool result is built; finish the
		// follow-up job before the reply so its completion lands inside
		// this reply's generation window.
		running := sess.jobManager.runningJobIDs()
		if len(running) != 1 {
			t.Errorf("running jobs at the tool-result request = %v, want only the follow-up job", running)
			env.releaseJob()
		} else {
			finalizeShell(t, sess.jobManager, running[0], env.releaseJob)
		}
		return agenttest.FinalResponse("started a follow-up job; waiting")
	}, func(llm.Request) llm.Response { return agenttest.FinalResponse(finalAnswer) })
	sess = newSession(t, withAdapter(adapter), withEnv(env), withConfig(SessionConfig{
		TurnEndsProcess: true,
	}))
	firstJobID, releaseShell = startControlledBackgroundShell(t, sess, "controlled build")

	ctx := tripwireCtx(t)
	res, err := sess.ProcessInput(ctx, "build it and report", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if res != firstAnswer {
		t.Fatalf("ProcessInput result = %q, want %q", res, firstAnswer)
	}
	// No recheck ticks: only completion wakes drive passes, so the follow-up
	// job can never meet the undisposed-background-job announcement while it
	// is still finalizing; its wake delivers it.
	recheck := make(chan time.Time)
	drained, err := sess.drainJobTreeWith(ctx, recheck, sess.kickDriveTree, sess.ProcessInputKind)
	if err != nil {
		t.Fatalf("drain: %v", err)
	}
	if drained != finalAnswer {
		t.Fatalf("drain result = %q, want %q: the drain must finish with the follow-up job's outcome", drained, finalAnswer)
	}
	reqs := adapter.Requests()
	if len(reqs) != 4 {
		t.Fatalf("model calls = %d, want 4: answer, first completion, tool result, second completion", len(reqs))
	}
	if last := lastMessageText(reqs[1]); !strings.Contains(last, "<job-notification") || !strings.Contains(last, firstJobID) {
		t.Fatalf("request 2 did not carry the first completion: %q", last)
	}
	last := lastMessageText(reqs[3])
	match := notificationJobIDPattern.FindStringSubmatch(last)
	if !strings.Contains(last, "<job-notification") || match == nil {
		t.Fatalf("request 4 did not carry the follow-up job's completion: %q", last)
	}
	secondJobID := match[1]
	if secondJobID == firstJobID {
		t.Fatalf("request 4 re-delivered the first job %s instead of the follow-up job", firstJobID)
	}
	for _, id := range []string{firstJobID, secondJobID} {
		requireNotificationState(t, sess.jobManager, id, jobstore.NotifyDelivered)
		requireNeverConsumed(t, sess.jobManager, id)
	}
	if warnings := collectStallWarnings(sess); len(warnings) != 0 {
		t.Fatalf("want no warnings, got %+v", warnings)
	}
}

// TestOneShotDrainReturnsAfterAFinalAnswerThatSawEveryCompletion pins the
// loop's exit: the turn that produced the final answer already carried the
// completion, so nothing is unseen and the drain returns with no extra
// provider call.
func TestOneShotDrainReturnsAfterAFinalAnswerThatSawEveryCompletion(t *testing.T) {
	t.Parallel()
	const answer = "FINAL-ANSWER: the build passed"
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse(answer) })
	sess := newSession(t, withAdapter(adapter), withConfig(SessionConfig{
		TurnEndsProcess: true,
	}))
	jobID, releaseShell := startControlledBackgroundShell(t, sess, "controlled build")
	if !finalizeShell(t, sess.jobManager, jobID, releaseShell) {
		t.FailNow()
	}

	ctx := tripwireCtx(t)
	res, err := sess.ProcessInputKind(ctx, "", nil, EntryNotification)
	if err != nil {
		t.Fatalf("notification turn: %v", err)
	}
	if res != answer {
		t.Fatalf("notification turn result = %q, want %q", res, answer)
	}
	drained, err := sess.DrainJobTree(ctx)
	if err != nil {
		t.Fatalf("DrainJobTree: %v", err)
	}
	if drained != "" {
		t.Fatalf("drain result = %q, want empty: no completion was unseen, so no drain turn may run", drained)
	}
	reqs := adapter.Requests()
	if len(reqs) != 1 {
		t.Fatalf("model calls = %d, want exactly 1: the answer's turn carried the completion", len(reqs))
	}
	if last := lastMessageText(reqs[0]); !strings.Contains(last, "<job-notification") || !strings.Contains(last, jobID) {
		t.Fatalf("the answer's turn did not carry the completion: %q", last)
	}
	requireNotificationState(t, sess.jobManager, jobID, jobstore.NotifyDelivered)
	requireNeverConsumed(t, sess.jobManager, jobID)
	if warnings := collectStallWarnings(sess); len(warnings) != 0 {
		t.Fatalf("want no warnings, got %+v", warnings)
	}
}

// TestOneShotDrainDiscardsWatchFramesQueuedBeforeTheFinalAnswer: a watch frame
// (an output match the model asked for) and the job's completion both land
// during the final answer's generation. The completion is news the model never
// heard and is delivered on one extra turn; the watch frame is work the model
// already declined to wait for, so the drain discards it on entry and records
// it in a warning, never delivering it.
func TestOneShotDrainDiscardsWatchFramesQueuedBeforeTheFinalAnswer(t *testing.T) {
	t.Parallel()
	const firstAnswer = "first answer, written before the build finished"
	const finalAnswer = "FINAL-ANSWER: the build passed"
	var sess *Session
	var jobID string
	var releaseShell func()
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
		// The final-answer request is built. Fire the watch, then finish the
		// job, so both a watch frame and the completion are queued before
		// the reply.
		feedJob(sess.jobManager, jobID, []byte("READY\n"))
		finalizeShell(t, sess.jobManager, jobID, releaseShell)
		if n := sess.peekNotifications(); n < 2 {
			t.Errorf("queued notifications before the reply = %d, want the watch frame and the completion", n)
		}
		return agenttest.FinalResponse(firstAnswer)
	}, func(llm.Request) llm.Response { return agenttest.FinalResponse(finalAnswer) })
	sess = newSession(t, withAdapter(adapter), withConfig(SessionConfig{
		TurnEndsProcess: true,
	}))
	jobID, releaseShell = startControlledBackgroundShell(t, sess, "controlled build")
	watchRes := sess.reg.ExecuteCall(context.Background(), sess.env, llm.ToolCallData{
		ID: "watch-it", Name: "job_watch",
		Arguments: json.RawMessage(`{"operation":"create","source":"` + jobID + `","output_match":"READY"}`),
	})
	if watchRes.IsError {
		t.Fatalf("job_watch create: %s", watchRes.Output)
	}

	ctx := tripwireCtx(t)
	res, err := sess.ProcessInput(ctx, "build it and report", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if res != firstAnswer {
		t.Fatalf("ProcessInput result = %q, want %q", res, firstAnswer)
	}
	if early := collectStallWarnings(sess); len(early) != 0 {
		t.Fatalf("want no warnings before the drain, got %+v", early)
	}

	drained, err := sess.DrainJobTree(ctx)
	if err != nil {
		t.Fatalf("DrainJobTree: %v", err)
	}
	if drained != finalAnswer {
		t.Fatalf("drain result = %q, want %q", drained, finalAnswer)
	}
	warnings := collectStallWarnings(sess)
	if len(warnings) != 1 {
		t.Fatalf("warnings after the drain = %d, want exactly one recording the discarded watch frame: %+v", len(warnings), warnings)
	}
	if msg := warnings[0].Data.(events.WarningData).Message; !strings.Contains(msg, jobID) || !strings.Contains(msg, "watch notification") {
		t.Fatalf("discard warning must name the job and say what was dropped, got: %q", msg)
	}
	reqs := adapter.Requests()
	if len(reqs) != 2 {
		t.Fatalf("model calls = %d, want exactly 2: the answer, then one turn carrying only the completion", len(reqs))
	}
	last := lastMessageText(reqs[1])
	if !strings.Contains(last, "<job-notification") || !strings.Contains(last, jobID) {
		t.Fatalf("the notification turn did not carry the completion: %q", last)
	}
	if strings.Contains(last, `event="watch"`) {
		t.Fatalf("the notification turn delivered a watch frame queued before the final answer: %q", last)
	}
	if p := sess.peekNotifications(); p != 0 {
		t.Fatalf("queued notifications after the drain = %d, want 0", p)
	}
	requireNotificationState(t, sess.jobManager, jobID, jobstore.NotifyDelivered)
	requireNeverConsumed(t, sess.jobManager, jobID)
}

// inputRunning is the comm-level effect of one input on a session: it starts
// with a fresh communicate result, and a terminal communicate then fills it.
func inputRunning(s *Session, reply string) {
	s.mu.Lock()
	s.comm = communicateResult{}
	s.mu.Unlock()
	if reply != "" {
		s.acceptCommunicateTerminal(context.Background(), reply, reply, reply, nil)
	}
}

// drainKeepingReport runs one notification input after an earlier input of the
// same drain call accepted REPORT_A. body stands in for the later input and
// returns its housekeeping error.
func drainKeepingReport(t *testing.T, body func(*Session) error) (*Session, error) {
	t.Helper()
	s := newSession(t)
	inputRunning(s, "REPORT_A")
	process := s.keepingReport(func(context.Context, string, []ImageAttachment, EntryKind) (string, error) {
		inputRunning(s, "")
		return "", body(s)
	})
	_, err := process(context.Background(), "", nil, EntryNotification)
	return s, err
}

// One drain call can run several inputs. A report accepted by an earlier input
// of the call survives a later input that reports nothing.
func TestDrainTurnKeepsTheLatestAcceptedReport(t *testing.T) {
	t.Parallel()
	output := map[string]any{"message": "SUMMARY_B", "data": map[string]any{"generation": 2}}
	s, err := drainKeepingReport(t, func(s *Session) error {
		if !s.acceptCommunicateTerminal(context.Background(), "REPORT_B", "REPLY_B", "OUTPUT_B", output) {
			t.Fatal("report B was not accepted")
		}
		if s.acceptCommunicateTerminal(context.Background(), "LOSING_REPORT", "LOSING_REPLY", "LOSING_OUTPUT", map[string]any{"lost": true}) {
			t.Fatal("competing report was accepted")
		}
		inputRunning(s, "")
		return errBareTextWithoutResultTool
	})
	if err != nil {
		t.Fatalf("the housekeeping failure of a turn without a report propagated: %v", err)
	}
	if reply, reported := s.communicatedReply(); !reported || reply != "REPLY_B" || s.communicateOutput() != "OUTPUT_B" {
		t.Fatalf("reply=%q reported=%v output=%q, want report B restored", reply, reported, s.communicateOutput())
	}
	assertDelegateReportMessage(t, buildDelegateFinish(s, "REPLY_B", nil), "REPORT_B", output)
	assertDelegateReportMessage(t, (&subagent{sess: s}).buildDelegateFinish("REPLY_B", nil, nil), "REPORT_B", output)
}

// Only the failure of a turn that reported nothing is swallowed: an unrelated
// error joined with it still propagates.
func TestDrainTurnWithoutAReportKeepsOtherErrors(t *testing.T) {
	t.Parallel()
	journalFailure := errors.New("mutation completion journal failed")
	for name, turnErr := range map[string]error{
		"joined with a bare-text failure": errors.Join(errBareTextWithoutResultTool, journalFailure),
		"unrelated":                       journalFailure,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, err := drainKeepingReport(t, func(*Session) error { return turnErr })
			if !errors.Is(err, journalFailure) {
				t.Fatalf("error = %v, want the journal failure to propagate", err)
			}
			if s.communicateOutput() != "REPORT_A" {
				t.Fatalf("output = %q, want report A kept", s.communicateOutput())
			}
		})
	}
}

// A drain input that sent its parent an end_turn=false update and then ended
// without a report keeps that fact across the report restore, so a later
// missing-report reminder acknowledges the update instead of claiming the
// delegate never called the result tool (#3734).
func TestDrainTurnKeepsTheNonTerminalUpdateFlag(t *testing.T) {
	t.Parallel()
	s, err := drainKeepingReport(t, func(s *Session) error {
		s.mu.Lock()
		s.comm.updated = true
		s.mu.Unlock()
		return errBareTextWithoutResultTool
	})
	if err != nil {
		t.Fatalf("the housekeeping failure of a turn without a report propagated: %v", err)
	}
	if !s.communicateUpdate() {
		t.Fatal("the report restore wiped the input's non-terminal update flag")
	}
	if reply, reported := s.communicatedReply(); !reported || reply != "REPORT_A" {
		t.Fatalf("reply=%q reported=%v, want report A restored", reply, reported)
	}
}

// A queued job notification no turn has accepted yet is work the drain still
// owes the model, so it counts as outstanding and as a live component even when
// the session owns no running job.
func TestDrainTreatsAQueuedJobNotificationAsOutstandingWork(t *testing.T) {
	t.Parallel()
	s := newSession(t)

	if outstanding, err := s.treeHasOutstandingWorkBesidesOwnJobs(); err != nil || outstanding {
		t.Fatalf("idle session: outstanding = %v, err = %v; want false", outstanding, err)
	}
	if live, err := s.subtreeHasLiveComponent(); err != nil || live {
		t.Fatalf("idle session: live = %v, err = %v; want false", live, err)
	}

	s.enqueueJobNotification(delivery.FromRecord(&jobstore.JobRecord{
		JobID:          "job-queued",
		Type:           jobstore.JobShell,
		OwnerSessionID: s.id,
		Status:         jobstore.StatusCompleted,
		Reason:         "exit_zero",
		TerminalGen:    jobstore.NewTerminalGeneration(),
	}))

	if outstanding, err := s.treeHasOutstandingWorkBesidesOwnJobs(); err != nil || !outstanding {
		t.Fatalf("queued notification: outstanding = %v, err = %v; want true", outstanding, err)
	}
	if live, err := s.subtreeHasLiveComponent(); err != nil || !live {
		t.Fatalf("queued notification: live = %v, err = %v; want true", live, err)
	}
}
